// Copyright 2025-2026 Matrix Origin
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cnset

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/matrixorigin/matrixone-operator/api/features"
	"github.com/matrixorigin/matrixone-operator/pkg/controllers/logset"
	"github.com/matrixorigin/matrixone-operator/pkg/utils"
	"github.com/openkruise/kruise-api/apps/pub"
	kruisev1alpha1 "github.com/openkruise/kruise-api/apps/v1alpha1"
	kruise "github.com/openkruise/kruise-api/apps/v1beta1"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/go-errors/errors"
	recon "github.com/matrixorigin/controller-runtime/pkg/reconciler"
	"github.com/matrixorigin/controller-runtime/pkg/util"
	"github.com/matrixorigin/matrixone-operator/api/core/v1alpha1"
	"github.com/matrixorigin/matrixone-operator/pkg/controllers/common"
	"github.com/samber/lo"
	"go.uber.org/multierr"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// reconcile configuration
const (
	cnReadySeconds = 30

	reSyncAfter = 10 * time.Second

	cloneSetForceSpecifiedDelete = "apps.kruise.io/force-specified-delete"
)

type Actor struct {
	expiryQueue workqueue.DelayingInterface
}

// The controller initializes sources before starting its reconcile workers.
// Reuse its delaying queue so a silent CNStore cannot leave a Ready observation
// published indefinitely. The controller owns deduplication and shutdown.
func (c *Actor) startExpiryWatch(_ context.Context, _ handler.EventHandler, q workqueue.RateLimitingInterface, _ ...predicate.Predicate) error {
	c.expiryQueue = q
	return nil
}

var _ recon.Actor[*v1alpha1.CNSet] = &Actor{}

type WithResources struct {
	*Actor
	cs  *kruisev1alpha1.CloneSet
	svc *corev1.Service
}

func (c *Actor) with(cs *kruisev1alpha1.CloneSet) *WithResources {
	return &WithResources{Actor: c, cs: cs}
}

func (c *Actor) Observe(ctx *recon.Context[*v1alpha1.CNSet]) (recon.Action[*v1alpha1.CNSet], error) {
	cn := ctx.Obj

	ctx.Log.Info("observe cnset", "name", cn.Name, "operatorVersion", cn.Spec.GetOperatorVersion())
	if err := validateUDFWorkerRendering(cn); err != nil {
		return nil, err
	}
	cs := &kruisev1alpha1.CloneSet{}
	err, foundCs := util.IsFound(ctx.Get(client.ObjectKey{Namespace: cn.Namespace, Name: setName(cn)}, cs))
	if err != nil {
		return nil, errors.WrapPrefix(err, "get cn clonset", 0)
	}
	if !foundCs {
		// Also converge a stale controller-owned NetworkPolicy when a previous
		// rollout removed the CloneSet before the CNSet object was finalized.
		if err := c.syncUDFWorkerNetworkPolicy(ctx); err != nil {
			return nil, errors.WrapPrefix(err, "sync UDF worker network policy", 0)
		}
		return c.Create, nil
	}

	if features.DefaultFeatureGate.Enabled(features.S3Reclaim) && cn.Deps.LogSet != nil {
		err = v1alpha1.AddBucketFinalizer(ctx.Context, ctx.Client, cn.Deps.LogSet.ObjectMeta, utils.MakeHashFinalizer(v1alpha1.BucketCNFinalizerPrefix, cn))
		if err != nil {
			return nil, errors.WrapPrefix(err, "add bucket finalizer", 0)
		}
	}

	svc := buildSvc(cn)
	if err := recon.CreateOwnedOrUpdate(ctx, svc, func() error {
		syncService(cn, svc)
		return nil
	}); err != nil {
		return nil, errors.WrapPrefix(err, "sync service", 0)
	}

	if err := c.syncMetricService(ctx, cs.Spec.Template.Labels); err != nil {
		return nil, errors.WrapPrefix(err, "sync metric service", 0)
	}
	// Keep the ingress baseline in place while an enabled Worker is rendered.
	// When disabling Python, deletion is intentionally deferred until after the
	// CloneSet template has converged and all old Worker Pods have disappeared.
	// This prevents a stale same-Pod Worker from being exposed during the
	// disable rollout.
	if cn.Spec.UDFWorker.IsEnabled() {
		if err := c.syncUDFWorkerNetworkPolicy(ctx); err != nil {
			return nil, errors.WrapPrefix(err, "sync UDF worker network policy", 0)
		}
	}

	// diff desired cloneset and determine whether should an update be invoked
	origin := cs.DeepCopy()
	if err := syncCloneSet(ctx, cs); err != nil {
		return nil, err
	}
	if err = ctx.Update(cs, client.DryRunAll); err != nil {
		return nil, errors.WrapPrefix(err, "dry run update cnset", 0)
	}
	if !equality.Semantic.DeepEqual(origin, cs) {
		if cn.Spec.PauseUpdate {
			ctx.Log.Info("CNSet does not reach desired state, but update is paused, only in-place update will be applied")
			inplaceMutated := origin.DeepCopy()
			inplaceMutated.Spec.ScaleStrategy = cs.Spec.ScaleStrategy
			inplaceMutated.Spec.UpdateStrategy = cs.Spec.UpdateStrategy
			inplaceMutated.Spec.Lifecycle = cs.Spec.Lifecycle
			syncPausedTemplateMeta(&inplaceMutated.Spec.Template, &cs.Spec.Template)
			inplaceMutated.Labels = cs.Labels
			inplaceMutated.Annotations = cs.Annotations
			if !equality.Semantic.DeepEqual(inplaceMutated, origin) {
				return c.with(inplaceMutated).Update, nil
			}
		} else {
			return c.with(cs).Update, nil
		}
	}
	if !cn.Spec.UDFWorker.IsEnabled() {
		if err := c.syncUDFWorkerNetworkPolicy(ctx); err != nil {
			return nil, errors.WrapPrefix(err, "remove UDF worker network policy", 0)
		}
	}
	// Status must reflect the persisted template, including during a paused rollout.
	cs = origin
	// calculate status
	var stores []v1alpha1.CNStore
	podList := &corev1.PodList{}
	err = ctx.List(podList, client.InNamespace(cn.Namespace),
		client.MatchingLabels(common.SubResourceLabels(cn)))
	if err != nil {
		return nil, errors.WrapPrefix(err, "list cn pods", 0)
	}
	livePods := map[string]bool{}
	for _, pod := range podList.Items {
		uid := v1alpha1.GetCNPodUUID(&pod)
		cnState := pod.Annotations[common.CNStateAnno]
		if cnState == "" {
			cnState = v1alpha1.CNStoreStateUnknown
		}
		stores = append(stores, v1alpha1.CNStore{
			UUID:    uid,
			PodName: pod.Name,
			State:   cnState,
		})
		livePods[pod.Name] = true
	}
	cn.Status.Stores = stores
	cn.Status.Replicas = cs.Status.Replicas
	cn.Status.ReadyReplicas = cs.Status.ReadyReplicas
	cn.Status.LabelSelector = cs.Status.LabelSelector
	configReady, err := c.udfWorkerConfigReady(ctx, cs)
	if err != nil {
		return nil, errors.WrapPrefix(err, "check UDF worker config", 0)
	}
	expires := syncUDFWorkerStatusWithPods(cn, cs, podList.Items, configReady)
	if c.expiryQueue != nil && !expires.IsZero() {
		c.expiryQueue.AddAfter(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cn)}, time.Until(expires))
	}
	// sync status from cloneset
	if cs.Status.ReadyReplicas >= cn.Spec.Replicas {
		setReady(cn)
	} else {
		setNotReady(cn)
	}

	if features.DefaultFeatureGate.Enabled(features.S3Reclaim) && cn.Deps.LogSet != nil {
		if cs.Status.ReadyReplicas > 0 {
			err = v1alpha1.SyncBucketEverRunningAnn(ctx.Context, ctx.Client, cn.Deps.LogSet.ObjectMeta)
			if err != nil {
				return nil, errors.WrapPrefix(err, "set bucket ever running ann", 0)
			}
		}
	}
	if cn.Spec.Replicas != *cs.Spec.Replicas || cn.Annotations[common.MigrationSlot] != cs.Annotations[common.MigrationSlot] ||
		!equality.Semantic.DeepEqual(cn.Spec.PodsToDelete, cs.Spec.ScaleStrategy.PodsToDelete) {
		return c.with(cs).Scale, nil
	}

	if cn.Spec.CacheVolume != nil {
		if err := common.SyncCloneSetVolumeSize(ctx, cn, cn.Spec.CacheVolume.Size, cs); err != nil {
			return nil, errors.WrapPrefix(err, "sync volume size", 0)
		}
	}

	if recon.IsReady(&cn.Status.ConditionalStatus) {
		cn.Status.Host = fmt.Sprintf("%s.%s", svc.Name, svc.Namespace)
		cn.Status.Port = int(CNSQLPort)
		if cs.Status.UpdatedReadyReplicas >= cn.Spec.Replicas {
			// CN ready and updated, reconciliation complete
			return nil, nil
		}
	}

	return nil, recon.ErrReSync("cnset is not ready or synced", reSyncAfter)
}

func (c *Actor) udfWorkerConfigReady(ctx *recon.Context[*v1alpha1.CNSet], cs *kruisev1alpha1.CloneSet) (bool, error) {
	if ctx.Obj.Spec.UDFWorker == nil || !ctx.Obj.Spec.UDFWorker.Enabled || cs == nil ||
		cs.Status.ObservedGeneration < cs.Generation || cs.Status.ReadyReplicas < ctx.Obj.Spec.Replicas || cs.Status.UpdatedReadyReplicas < ctx.Obj.Spec.Replicas {
		return false, nil
	}
	if !hasAuthoritativeUDFWorker(ctx.Obj.Spec.UDFWorker, cs) {
		return false, nil
	}
	configSuffix := ""
	if v1alpha1.GateInplaceConfigmapUpdate.Enabled(ctx.Obj.Spec.GetOperatorVersion()) {
		configSuffix = cs.Spec.Template.Annotations[common.ConfigSuffixAnno]
		if configSuffix == "" {
			return false, nil
		}
	}
	for _, volume := range cs.Spec.Template.Spec.Volumes {
		if volume.Name != common.ConfigVolume || volume.ConfigMap == nil || volume.ConfigMap.Name == "" {
			continue
		}
		cm := &corev1.ConfigMap{}
		if err := ctx.Get(client.ObjectKey{Namespace: ctx.Obj.Namespace, Name: volume.ConfigMap.Name}, cm); err != nil {
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}
		if !metav1.IsControlledBy(cm, ctx.Obj) {
			return false, nil
		}
		configKey := common.ConfigFile
		if configSuffix != "" {
			configKey = fmt.Sprintf("%s-%s", common.ConfigFile, configSuffix)
		}
		return hasExpectedUDFWorkerConfig(cm, configKey, ctx.Obj.Spec.UDFWorker), nil
	}
	return false, nil
}

// syncMetricService reconciles a dedicated ClusterIP Service exposing the CN metrics port,
// so that Service-based Prometheus discovery (e.g. ServiceMonitor matching on port name
// "metric") can find CN targets the same way it already does for DN/Log (issue #600).
func (c *Actor) syncMetricService(ctx *recon.Context[*v1alpha1.CNSet], podSelector map[string]string) error {
	cn := ctx.Obj
	labels := common.SubResourceLabels(cn)
	// ServiceMonitor selects the Service by component, while the Service itself
	// must select the labels of the existing CloneSet Pods. Keep these concerns
	// separate so an incomplete TypeMeta cannot disconnect metrics endpoints.
	labels[common.ComponentLabelKey] = "CNSet"
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: cn.Namespace,
			Name:      metricSvcName(cn),
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			Selector: podSelector,
		},
	}
	return recon.CreateOwnedOrUpdate(ctx, svc, func() error {
		if owner := metav1.GetControllerOf(svc); owner != nil && !metav1.IsControlledBy(svc, cn) {
			// A metrics-only name collision must not block CN scale, rollout, or
			// configuration reconciliation. Do not mutate or steal a Service that
			// is controlled by another object.
			ctx.Log.Info("skip CN metrics Service owned by another controller",
				"service", client.ObjectKeyFromObject(svc), "owner", owner)
			return nil
		}
		// The Service spec is controller-managed; unrelated labels and
		// annotations remain user-managed and are preserved.
		if svc.Labels == nil {
			svc.Labels = map[string]string{}
		}
		for key, value := range labels {
			svc.Labels[key] = value
		}
		svc.Spec.Selector = podSelector
		svc.Spec.Type = corev1.ServiceTypeClusterIP
		svc.Spec.Ports = []corev1.ServicePort{{
			Name: "metric",
			Port: int32(common.MetricsPort),
		}}
		if err := controllerutil.SetControllerReference(cn, svc, ctx.Client.Scheme()); err != nil {
			return err
		}
		if cn.Spec.PromDiscoveredByService() {
			if svc.Annotations == nil {
				svc.Annotations = map[string]string{}
			}
			svc.Annotations[common.PrometheusScrapeAnno] = "true"
			svc.Annotations[common.PrometheusPortAnno] = strconv.Itoa(common.MetricsPort)
		} else {
			delete(svc.Annotations, common.PrometheusScrapeAnno)
			delete(svc.Annotations, common.PrometheusPortAnno)
		}
		return nil
	})
}

func (c *WithResources) Scale(ctx *recon.Context[*v1alpha1.CNSet]) error {
	return ctx.Patch(c.cs, func() error {
		scaleSet(ctx.Obj, c.cs)
		return nil
	})
}

func (c *WithResources) Update(ctx *recon.Context[*v1alpha1.CNSet]) error {
	return ctx.Update(c.cs)
}

func (c *Actor) Finalize(ctx *recon.Context[*v1alpha1.CNSet]) (bool, error) {
	cn := ctx.Obj

	if cn.Spec.GetTerminationPolicy() == v1alpha1.CNSetTerminationPolicyDrain {
		if done, err := waitAllCNDrained(ctx); err != nil || !done {
			return false, err
		}
	}
	objs := []client.Object{&kruisev1alpha1.CloneSet{ObjectMeta: metav1.ObjectMeta{
		Name: setName(cn),
	}}, &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: svcName(cn),
	}}, &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: metricSvcName(cn),
	}}}
	for _, obj := range objs {
		obj.SetNamespace(cn.Namespace)
		if err := util.Ignore(apierrors.IsNotFound, ctx.Delete(obj)); err != nil {
			return false, err
		}
	}
	for _, obj := range objs {
		exist, err := ctx.Exist(client.ObjectKeyFromObject(obj), obj)
		if err != nil {
			return false, err
		}
		if exist {
			return false, nil
		}
	}
	// Only the legacy isolation anchor depends on the last live Pod.
	np := &networkingv1.NetworkPolicy{}
	if exists, err := ctx.Exist(client.ObjectKey{Namespace: cn.Namespace, Name: udfWorkerNetworkPolicyName(cn)}, np); err != nil {
		return false, err
	} else if exists && metav1.IsControlledBy(np, cn) {
		if live, err := c.hasLiveCNPods(ctx); err != nil || live {
			return false, err
		}
		if err := deleteOwnedUDFWorkerNetworkPolicy(ctx); err != nil {
			return false, err
		}
		if exists, err := ctx.Exist(client.ObjectKeyFromObject(np), np); err != nil || exists {
			return false, err
		}
	}
	if features.DefaultFeatureGate.Enabled(features.S3Reclaim) && cn.Deps.LogSet != nil {
		err := v1alpha1.RemoveBucketFinalizer(ctx.Context, ctx.Client, cn.Deps.LogSet.ObjectMeta, utils.MakeHashFinalizer(v1alpha1.BucketCNFinalizerPrefix, cn))
		if err != nil {
			return false, err
		}
	}
	return true, nil
}

func waitAllCNDrained(ctx *recon.Context[*v1alpha1.CNSet]) (bool, error) {
	cn := ctx.Obj
	// scale CNSet to zero and then delete the CNSet to ensure gracefulness
	cs := &kruisev1alpha1.CloneSet{ObjectMeta: metav1.ObjectMeta{
		Namespace: cn.Namespace,
		Name:      setName(cn),
	}}
	if err := ctx.Get(client.ObjectKeyFromObject(cs), cs); err != nil {
		if apierrors.IsNotFound(err) {
			// cloneset had been deleted, skip
			return true, nil
		}
		return false, errors.WrapPrefix(err, "error get cloneset", 0)
	}
	if err := ctx.Patch(cs, func() error {
		cs.Spec.Replicas = pointer.Int32(0)
		return nil
	}); err != nil {
		return false, errors.WrapPrefix(err, "error scale cloneset to 0", 0)
	}
	if cs.Status.Replicas > 0 {
		ctx.Log.V(4).Info("waiting for CNSet to be scaled to 0", "replicas", cs.Status.Replicas)
		return false, nil
	}
	return true, nil
}

func (c *Actor) Create(ctx *recon.Context[*v1alpha1.CNSet]) error {
	cn := ctx.Obj

	// headless svc for pod dns resolution
	hSvc := buildHeadlessSvc(cn)
	cnSet := buildCNSet(cn, hSvc)
	svc := buildSvc(cn)
	scaleSet(cn, cnSet)
	if err := syncCloneSet(ctx, cnSet); err != nil {
		return errors.WrapPrefix(err, "sync clone set", 0)
	}
	syncPersistentVolumeClaim(cn, cnSet)
	// Render and persist the complete CN template before creating the
	// controller-owned NetworkPolicy. syncCloneSet only prepares the template
	// and ConfigMap; no worker Pod can start before the CloneSet is created, so
	// this ordering avoids leaving a policy behind when rendering fails while
	// still establishing the policy before the first Python-enabled Pod.
	if err := c.syncUDFWorkerNetworkPolicy(ctx); err != nil {
		return errors.WrapPrefix(err, "sync UDF worker network policy", 0)
	}

	// create all resources
	objects := []client.Object{
		hSvc,
		svc,
		cnSet,
	}
	err := lo.Reduce[client.Object, error](objects, func(errs error, o client.Object, _ int) error {
		err := ctx.CreateOwned(o)
		return multierr.Append(errs, util.Ignore(apierrors.IsAlreadyExists, err))
	}, nil)
	if err != nil {
		return errors.WrapPrefix(err, "create cn service", 0)
	}

	return nil
}

func (c *Actor) Reconcile(mgr manager.Manager) error {
	err := recon.Setup[*v1alpha1.CNSet](&v1alpha1.CNSet{}, "cnset", mgr, c,
		recon.WithBuildFn(func(b *builder.Builder) {
			b.WatchesRawSource(source.Func(c.startExpiryWatch), &handler.EnqueueRequestForObject{}).
				Owns(&kruisev1alpha1.CloneSet{}).
				Owns(&corev1.Service{}).
				Owns(&networkingv1.NetworkPolicy{}).
				Watches(&kruise.StatefulSet{}, handler.EnqueueRequestsFromMapFunc(requestsForLogSetStatefulSet(mgr.GetClient())),
					builder.WithPredicates(common.LogSetReserveOrdinalsChangedPredicate())).
				Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(requestsForCNSetPod),
					builder.WithPredicates(cnPodPredicate()))
		}))
	if err != nil {
		return err
	}

	return nil
}

// Keep lifecycle and pool metadata moving during a paused rollout, but
// never stamp a pending worker or config identity onto the installed PodSpec.
func syncPausedTemplateMeta(current, desired *corev1.PodTemplateSpec) {
	labels, annotations := maps.Clone(desired.Labels), maps.Clone(desired.Annotations)
	if !equality.Semantic.DeepEqual(current.Spec, desired.Spec) {
		preserve := func(dst, src map[string]string, key string) map[string]string {
			if v, ok := src[key]; ok {
				if dst == nil {
					dst = map[string]string{}
				}
				dst[key] = v
			} else {
				delete(dst, key)
			}
			return dst
		}
		labels = preserve(labels, current.Labels, v1alpha1.UDFWorkerEnabledLabel)
		for _, k := range []string{v1alpha1.UDFWorkerGenerationAnno, common.ConfigSuffixAnno} {
			annotations = preserve(annotations, current.Annotations, k)
		}
	}
	current.Labels, current.Annotations = labels, annotations
}

func cnPodPredicate() predicate.Funcs {
	p := predicate.NewPredicateFuncs(isCNSetPod)
	p.UpdateFunc = func(e event.UpdateEvent) bool {
		a, b := isCNSetPod(e.ObjectOld), isCNSetPod(e.ObjectNew)
		if !a || !b {
			return a != b
		}
		old, cur := e.ObjectOld.(*corev1.Pod), e.ObjectNew.(*corev1.Pod)
		if old.UID != cur.UID || old.Status.Phase != cur.Status.Phase || !old.DeletionTimestamp.Equal(cur.DeletionTimestamp) ||
			!equality.Semantic.DeepEqual(old.Status.ContainerStatuses, cur.Status.ContainerStatuses) ||
			!equality.Semantic.DeepEqual(old.Finalizers, cur.Finalizers) {
			return true
		}
		for _, k := range []string{common.InstanceLabelKey, v1alpha1.UDFWorkerEnabledLabel, common.CNUUIDLabelKey} {
			if old.Labels[k] != cur.Labels[k] {
				return true
			}
		}
		for _, k := range []string{common.CNStateAnno, v1alpha1.UDFWorkerGenerationAnno} {
			if old.Annotations[k] != cur.Annotations[k] {
				return true
			}
		}
		before, after := old.Annotations[v1alpha1.UDFWorkerStatusAnno], cur.Annotations[v1alpha1.UDFWorkerStatusAnno]
		if before == after {
			return false
		}
		// Expiry is checked independently by the delayed queue.
		var x, y v1alpha1.UDFWorkerPodStatus
		if len(before) > v1alpha1.UDFWorkerStatusMaxAnnotationBytes || len(after) > v1alpha1.UDFWorkerStatusMaxAnnotationBytes {
			return true
		}
		if json.Unmarshal([]byte(before), &x) != nil || json.Unmarshal([]byte(after), &y) != nil {
			return true
		}
		for _, stamp := range []metav1.Time{x.ObservedAt, y.ObservedAt} {
			if age := time.Since(stamp.Time); age >= udfWorkerStatusMaxAge || age < -udfWorkerStatusMaxFutureSkew {
				return true
			}
		}
		if workerProcessesMatchObservation(old, x.ObservedAt.Time) != workerProcessesMatchObservation(cur, y.ObservedAt.Time) {
			return true
		}
		x.ObservedAt = y.ObservedAt
		return !equality.Semantic.DeepEqual(x, y)
	}
	return p
}

func isCNSetPod(object client.Object) bool {
	pod, ok := object.(*corev1.Pod)
	if !ok || pod.Labels == nil {
		return false
	}
	return pod.Labels[common.ComponentLabelKey] == "CNSet" &&
		pod.Labels[common.InstanceLabelKey] != ""
}

func requestsForCNSetPod(_ context.Context, object client.Object) []reconcile.Request {
	if !isCNSetPod(object) {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{
		Namespace: object.GetNamespace(),
		Name:      object.GetLabels()[common.InstanceLabelKey],
	}}}
}

func requestsForLogSetStatefulSet(reader client.Reader) handler.MapFunc {
	return func(ctx context.Context, object client.Object) []reconcile.Request {
		owner, ok := common.LogSetStatefulSetOwner(object)
		if !ok {
			return nil
		}

		sets := &v1alpha1.CNSetList{}
		if err := reader.List(ctx, sets); err != nil {
			log.FromContext(ctx).Error(err, "list CNSets for LogSet StatefulSet", "statefulset", client.ObjectKeyFromObject(object))
			return nil
		}

		requests := make([]reconcile.Request, 0, len(sets.Items))
		for i := range sets.Items {
			set := &sets.Items[i]
			if common.ReferencesLogSet(set.Deps.LogSetRef, set.Namespace, owner) {
				requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(set)})
			}
		}
		return requests
	}
}
func syncCloneSet(ctx *recon.Context[*v1alpha1.CNSet], cs *kruisev1alpha1.CloneSet) error {
	cn := ctx.Obj
	pooling := cn.Spec.PodManagementPolicy != nil && *cn.Spec.PodManagementPolicy == v1alpha1.PodManagementPolicyPooling
	cs.Spec.UpdateStrategy.Type = kruisev1alpha1.InPlaceIfPossibleCloneSetUpdateStrategyType
	if pooling {
		cs.Spec.UpdateStrategy.Type = kruisev1alpha1.InPlaceOnlyCloneSetUpdateStrategyType
	}
	cs.Spec.UpdateStrategy.MaxUnavailable = cn.Spec.UpdateStrategy.MaxUnavailable
	cs.Spec.UpdateStrategy.MaxSurge = cn.Spec.UpdateStrategy.MaxSurge
	cs.Spec.MinReadySeconds = cnReadySeconds

	// scale-out without maxUnavailable limit to avoid unavailable pod abort the fail-over
	cs.Spec.ScaleStrategy.DisablePVCReuse = !cn.Spec.GetReusePVC()
	if cs.Annotations[common.MigrationSlot] == "" {
		cs.Spec.ScaleStrategy.MaxUnavailable = nil
	}
	if cs.Spec.Lifecycle == nil {
		cs.Spec.Lifecycle = &pub.Lifecycle{}
	}
	cs.Spec.Lifecycle.PreDelete = &pub.LifecycleHook{
		FinalizersHandler: []string{
			common.CNDrainingFinalizer,
		},
		MarkPodNotReady: true,
	}
	cs.Spec.Lifecycle.InPlaceUpdate = &pub.LifecycleHook{
		FinalizersHandler: []string{
			common.CNDrainingFinalizer,
		},
		// there is a bug the kruise cannot patch pod readiness after in-place update,
		// so we cannot MarkPodNotReady in this case, instead, we mark the pod as not ready
		// through our cn-store readiness-gate.
		MarkPodNotReady: false,
	}

	if err := syncPodMeta(ctx.Obj, cs); err != nil {
		return errors.WrapPrefix(err, "sync pod meta", 0)
	}
	if ctx.Dep != nil {
		if err := syncPodSpec(ctx.Obj, cs, ctx.Dep.Deps.LogSet.Spec.SharedStorage); err != nil {
			return err
		}
	}
	if pooling {
		if cs.Annotations == nil {
			cs.Annotations = map[string]string{}
		}
		cs.Annotations[cloneSetForceSpecifiedDelete] = "y"
		if v1alpha1.GateInplacePoolRollingUpdate.Enabled(cn.Spec.GetOperatorVersion()) {
			if cs.Spec.Template.Annotations == nil {
				cs.Spec.Template.Annotations = map[string]string{}
			}
			cs.Spec.Template.Annotations[v1alpha1.InPlacePoolRollingAnnoKey] = "y"
		}
	}

	// reservedOrdinals is only used in the service-addresses branch of buildCNSetConfigMap.
	// When MOFeatureDiscoveryFixed is enabled the branch is never reached, so skip the
	// extra STS GET to avoid an unnecessary dependency and potential requeue on transient errors.
	var reservedOrdinals []int
	if sv, ok := cn.Spec.GetSemVer(); !ok || !v1alpha1.HasMOFeature(*sv, v1alpha1.MOFeatureDiscoveryFixed) {
		var err error
		if reservedOrdinals, err = fetchLogSetReservedOrdinals(ctx, ctx.Dep.Deps.LogSet); err != nil {
			return errors.WrapPrefix(err, "fetch logset reserved ordinals", 0)
		}
	}

	cm, configSuffix, err := buildCNSetConfigMap(ctx.Obj, ctx.Dep.Deps.LogSet, reservedOrdinals)
	if err != nil {
		return err
	}
	if err := ensureUDFWorkerConfigOwnership(ctx, cm); err != nil {
		return err
	}
	if v1alpha1.GateInplaceConfigmapUpdate.Enabled(cn.Spec.GetOperatorVersion()) {
		cs.Spec.Template.Annotations[common.ConfigSuffixAnno] = configSuffix
	}
	return common.SyncConfigMap(ctx, &cs.Spec.Template.Spec, cm, cn.Spec.GetOperatorVersion())
}

func ensureUDFWorkerConfigOwnership(ctx *recon.Context[*v1alpha1.CNSet], desired *corev1.ConfigMap) error {
	if ctx.Obj.Spec.UDFWorker == nil || !ctx.Obj.Spec.UDFWorker.Enabled || desired == nil {
		return nil
	}
	current := &corev1.ConfigMap{}
	name := desired.Name
	if !v1alpha1.GateInplaceConfigmapUpdate.Enabled(ctx.Obj.Spec.GetOperatorVersion()) {
		var err error
		name, err = common.LegacyConfigMapName(desired)
		if err != nil {
			return err
		}
	}
	key := client.ObjectKey{Namespace: desired.Namespace, Name: name}
	if err := ctx.Get(key, current); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	// Older in-place updates dropped owner references. Only repair a
	// matching ConfigMap already mounted by this CNSet's own CloneSet.
	if len(current.OwnerReferences) == 0 && current.DeletionTimestamp == nil && v1alpha1.GateInplaceConfigmapUpdate.Enabled(ctx.Obj.Spec.GetOperatorVersion()) && labels.SelectorFromSet(common.SubResourceLabels(ctx.Obj)).Matches(labels.Set(current.Labels)) {
		cs := &kruisev1alpha1.CloneSet{}
		if err := ctx.Get(client.ObjectKey{Namespace: ctx.Obj.Namespace, Name: setName(ctx.Obj)}, cs); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if metav1.IsControlledBy(cs, ctx.Obj) && cs.DeletionTimestamp == nil {
			for _, v := range cs.Spec.Template.Spec.Volumes {
				if v.Name == common.ConfigVolume && v.ConfigMap != nil && v.ConfigMap.Name == current.Name {
					if err := controllerutil.SetControllerReference(ctx.Obj, current, ctx.Client.Scheme()); err != nil {
						return err
					}
					if err := ctx.Update(current); err != nil {
						return err
					}
					// Wait for the informer to reflect ownership before replacing data.
					return recon.ErrReSync("repaired CN config ownership", time.Second)
				}
			}
		}
	}
	if !metav1.IsControlledBy(current, ctx.Obj) {
		return errors.Errorf("UDFWorkerConfigMapNameConflict: %s/%s is not controlled by CNSet %s", current.Namespace, current.Name, ctx.Obj.Name)
	}
	return nil
}

func deleteOwnedUDFWorkerNetworkPolicy(ctx *recon.Context[*v1alpha1.CNSet]) error {
	current := &networkingv1.NetworkPolicy{}
	key := client.ObjectKey{Namespace: ctx.Obj.Namespace, Name: udfWorkerNetworkPolicyName(ctx.Obj)}
	if err := ctx.Get(key, current); err != nil {
		return util.Ignore(apierrors.IsNotFound, err)
	}
	if !metav1.IsControlledBy(current, ctx.Obj) {
		// A deterministic name collision must never allow the CNSet controller
		// to delete a policy it did not create. Platform policies stay untouched.
		ctx.Log.Info("leave unowned UDF worker NetworkPolicy in place", "networkPolicy", key)
		return nil
	}
	return util.Ignore(apierrors.IsNotFound, ctx.Delete(current, client.Preconditions{UID: &current.UID, ResourceVersion: &current.ResourceVersion}))
}

// fetchLogSetReservedOrdinals fetches the kruise StatefulSet that backs the given LogSet and
// returns its spec.reserveOrdinals list. This allows CN config builders to generate
// accurate service-addresses that skip ordinal holes created during LogService failover (#596).
//
// Any error (including "not found") is propagated to the caller instead of being swallowed:
// by the time CN builds its ConfigMap, ls.Status.Discovery is already required to be set,
// which implies the LogSet (and its StatefulSet) must exist. Silently falling back to "no
// holes" on a transient read error could regenerate a service-addresses list that still
// points at a dead ordinal, defeating the purpose of this fix. Reconcile should simply retry.
func fetchLogSetReservedOrdinals(ctx *recon.Context[*v1alpha1.CNSet], ls *v1alpha1.LogSet) ([]int, error) {
	if ls == nil {
		return nil, nil
	}
	sts := &kruise.StatefulSet{}
	if err := ctx.Get(client.ObjectKey{Namespace: ls.Namespace, Name: logset.LogSetStsName(ls)}, sts); err != nil {
		return nil, err
	}
	return sts.Spec.ReserveOrdinals, nil
}

func setReady(cn *v1alpha1.CNSet) {
	cn.Status.SetCondition(metav1.Condition{
		Type:    recon.ConditionTypeReady,
		Status:  metav1.ConditionTrue,
		Message: "cn stores ready",
	})
}

func setNotReady(cn *v1alpha1.CNSet) {
	cn.Status.SetCondition(metav1.Condition{
		Type:    recon.ConditionTypeReady,
		Status:  metav1.ConditionFalse,
		Reason:  common.ReasonNoEnoughReadyStores,
		Message: "cn stores not ready",
	})
}
