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

package cnclaim

import (
	"cmp"
	"context"
	stderrors "errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-errors/errors"
	recon "github.com/matrixorigin/controller-runtime/pkg/reconciler"
	"github.com/matrixorigin/matrixone-operator/api/core/v1alpha1"
	"github.com/matrixorigin/matrixone-operator/pkg/controllers/common"
	"github.com/matrixorigin/matrixone-operator/pkg/mocli"
	logpb "github.com/matrixorigin/matrixone/pkg/pb/logservice"
	"github.com/matrixorigin/matrixone/pkg/pb/metadata"
	"github.com/openkruise/kruise-api/apps/pub"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	claimPodNameField = "spec.podName"

	waitCacheTimeout = 10 * time.Second

	retryBindInterval = 5 * time.Second

	retryPatchInterval = 15 * time.Second
)

// Actor reconciles CN Claim
type Actor struct {
	clientMgr *mocli.MORPCClientManager
	apiReader client.Reader
	sqlProbe  sqlReadyProbe

	proberOnce sync.Once
	prober     *asyncSQLProber
}

func NewActor(mgr *mocli.MORPCClientManager) *Actor {
	return &Actor{clientMgr: mgr}
}

func (r *Actor) Observe(ctx *recon.Context[*v1alpha1.CNClaim]) (recon.Action[*v1alpha1.CNClaim], error) {
	// Lost is terminal. In particular, do not race a CNClaimSet deleting a lost
	// claim by binding the claim to another Pod after its stale reference is
	// cleared. Automatic recovery, if desired, needs an explicit state transition.
	if ctx.Obj.Status.Phase == v1alpha1.CNClaimPhaseLost {
		return nil, nil
	}
	if ctx.Obj.Spec.PodName == "" {
		return r.Bind, nil
	}
	return nil, r.Sync(ctx)
}

func (r *Actor) Bind(ctx *recon.Context[*v1alpha1.CNClaim]) error {
	c := ctx.Obj
	c.Status.Phase = v1alpha1.CNClaimPhasePending
	ctx.Log.Info("start bind cn claim")

	// collect orphan CNs left by former broken reconciliation
	orphanCNs, err := common.ListPods(ctx, client.InNamespace(c.Namespace), client.MatchingLabels{
		v1alpha1.CNPodPhaseLabel:   v1alpha1.CNPodPhaseBound,
		v1alpha1.PodClaimedByLabel: c.Name,
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return errors.WrapPrefix(err, "error get potential orphan CNs", 0)
	}

	// claim CN
	claimedPod, err := r.claimCN(ctx, orphanCNs)
	if err != nil {
		if stderrors.Is(err, errSQLNotReady) {
			ctx.Log.Info("wait CN SQL service ready before binding", "reason", err.Error())
			return recon.ErrReSync("CN SQL service is not ready, wait", sqlProbeInterval)
		}
		return errors.WrapPrefix(err, "error claim idle CN", 0)
	}

	// no pod available, bound to a certain Pool (maybe we can loosen this constrain)
	if claimedPod == nil && c.Spec.PoolName == "" {
		ctx.Log.Info("no idle CN available, try to find a matching pool")
		poolList := &v1alpha1.CNPoolList{}
		if err := ctx.List(poolList, client.InNamespace(c.Namespace)); err != nil {
			return errors.WrapPrefix(err, "error get list CN pools", 0)
		}
		// TODO: multiple matching support (prioritize)
		var pool *v1alpha1.CNPool
		sl := common.MustAsSelector(c.Spec.Selector)
		for i := range poolList.Items {
			if sl.Matches(labels.Set(poolList.Items[i].Spec.PodLabels)) {
				pool = &poolList.Items[i]
				break
			}
		}
		if pool == nil {
			return recon.ErrReSync("cannot find matching pool, requeue", retryBindInterval)
		}
		c.Spec.PoolName = pool.Name
		if c.Labels == nil {
			c.Labels = map[string]string{}
		}
		c.Labels[v1alpha1.PoolNameLabel] = c.Spec.PoolName
		if err := ctx.Update(c); err != nil {
			return errors.WrapPrefix(err, "error bind claim to pool", 0)
		}
	}
	// re-bound later
	// TODO: configurable
	return recon.ErrReSync("wait pod to bound", retryBindInterval)
}

func (r *Actor) claimCN(ctx *recon.Context[*v1alpha1.CNClaim], orphans []corev1.Pod) (*corev1.Pod, error) {
	claimed, err := r.selectCN(ctx, orphans)
	if err != nil {
		return nil, errors.WrapPrefix(err, "error claim CN", 0)
	}
	// claim failed, wait
	if claimed == nil {
		return nil, nil
	}
	if err := r.syncBindPod(ctx, claimed); err != nil {
		return nil, err
	}
	return claimed, nil
}

func (r *Actor) claimReader(ctx *recon.Context[*v1alpha1.CNClaim]) client.Reader {
	if r.apiReader != nil {
		return r.apiReader
	}
	return ctx.Client
}

func (r *Actor) selectCN(ctx *recon.Context[*v1alpha1.CNClaim], orphans []corev1.Pod) (*corev1.Pod, error) {
	c := ctx.Obj

	// bound orphan CN first
	if len(orphans) > 0 {
		if len(orphans) > 1 {
			ctx.Log.Info("multiple orphan CN bound to 1 claim", "count", len(orphans), "claimName", c.Name)
		}
		for i := range orphans {
			ok, err := r.canBind(ctx, &orphans[i])
			if err != nil {
				return nil, err
			}
			if ok {
				return &orphans[i], nil
			}
		}
		return nil, nil
	}

	// ordinary case: no orphans, try claim an idle CN
	baseSelector := common.MustAsSelector(c.Spec.Selector)
	podSelector := baseSelector.Add(common.MustEqual(v1alpha1.CNPodPhaseLabel, v1alpha1.CNPodPhaseIdle))
	if c.Spec.PoolName != "" {
		podSelector = podSelector.Add(common.MustEqual(v1alpha1.PoolNameLabel, c.Spec.PoolName))
	}
	// filter out outdated CN Pod
	podSelector = podSelector.Add(common.MustNotHave(v1alpha1.PodOutdatedLabel), common.MustNotHave("matrixone.cloud/migration-requested"))
	idleCNs, err := common.ListPods(ctx, client.InNamespace(c.Namespace), client.MatchingLabelsSelector{Selector: podSelector})
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, errors.WrapPrefix(err, "error list idle Pods", 0)
	}

	if len(idleCNs) == 0 {
		return nil, nil
	}
	sortCNByPriority(c, idleCNs)
	// A returning Pod can be Idle before its previous claim has cleared
	// SourcePod. This is an exclusion, not ownership for Finalize.
	list := &v1alpha1.CNClaimList{}
	if err := r.claimReader(ctx).List(ctx, list, client.InNamespace(c.Namespace)); err != nil {
		return nil, err
	}
	reserved := map[string]bool{}
	for i := range list.Items {
		other := &list.Items[i]
		if other.Spec.SourcePod != nil {
			reserved[other.Spec.SourcePod.PodName] = true
		}
		if other.Spec.PodName != "" {
			reserved[other.Spec.PodName] = true
		}
	}
	for i := range idleCNs {
		pod := &idleCNs[i]
		if reserved[pod.Name] || pod.Labels[v1alpha1.PodClaimedByLabel] != "" || pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
			continue
		}
		ok, err := r.canBind(ctx, pod)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if err := r.ensureOwnership(ctx, pod); err != nil {
			if apierrors.IsConflict(err) {
				ctx.Log.Info("CN pod is not up to date, try next", "podName", pod.Name)
			} else {
				return nil, errors.WrapPrefix(err, "error claim Pod", 0)
			}
		} else {
			ctx.Log.Info("CN bind success", "claimed CN", pod)
			return pod, nil
		}
	}
	return nil, nil
}

func (r *Actor) canBind(ctx *recon.Context[*v1alpha1.CNClaim], pod *corev1.Pod) (bool, error) {
	phase := pod.Labels[v1alpha1.CNPodPhaseLabel]
	_, reclaim := pod.Annotations[v1alpha1.DeleteOnReclaimAnno]
	if reclaim || pod.DeletionTimestamp != nil || phase == v1alpha1.CNPodPhaseDraining || phase == v1alpha1.CNPodPhaseTerminating || pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
		return false, nil
	}
	python, err := r.isUDFWorkerPod(ctx, pod)
	if err != nil {
		return false, err
	}
	if !python {
		return true, nil
	}
	owner := pod.Labels[v1alpha1.PodClaimedByLabel]
	_, used := pod.Labels[v1alpha1.PodLastOwnerLabel]
	_, outdated := pod.Labels[v1alpha1.PodOutdatedLabel]
	return !used && common.UDFWorkerReady(pod) && (owner == ctx.Obj.Name || (owner == "" && phase == v1alpha1.CNPodPhaseIdle && !outdated)), nil
}

func (r *Actor) ensureOwnership(ctx *recon.Context[*v1alpha1.CNClaim], pod *corev1.Pod) error {
	c := ctx.Obj
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	if c.Spec.AdditionalPodLabels != nil {
		for k, v := range c.Spec.AdditionalPodLabels {
			if !common.IsUDFWorkerControllerOwnedPodLabel(k) {
				pod.Labels[k] = v
			}
		}
	}
	pod.Labels[v1alpha1.CNPodPhaseLabel] = v1alpha1.CNPodPhaseBound
	pod.Labels[v1alpha1.PodClaimedByLabel] = c.Name
	// pod belongs to a ClaimSet
	csName := c.Labels[v1alpha1.ClaimSetNameLabel]
	if csName != "" {
		pod.Labels[v1alpha1.ClaimSetNameLabel] = csName
	}
	if c.Spec.OwnerName != nil {
		pod.Labels[v1alpha1.PodOwnerNameLabel] = *c.Spec.OwnerName
	}
	// atomic operation with optimistic concurrency control, succeed means claimed
	if err := ctx.Update(pod); err != nil {
		return err
	}
	return nil
}

func (r *Actor) syncBindPod(ctx *recon.Context[*v1alpha1.CNClaim], pod *corev1.Pod) error {
	_, directPod := pod.Labels[v1alpha1.DirectPodLabel]
	if !directPod && pod.Labels[pub.LifecycleStateKey] != string(pub.LifecycleStateNormal) {
		// pod is not in normal state, skip binding and wait underlying operation to complete
		return recon.ErrReSync("pod is not in normal state, wait", retryPatchInterval)
	}
	c := ctx.Obj
	key, err := probeKeyForPod(pod)
	if err != nil {
		return err
	}
	previous := c.Status.Store
	probed := previous.BoundTime == nil || previous.VerifiedPodUID != key.uid || previous.VerifiedContainerID != key.containerID
	if probed {
		// do not publish Working (and thus make the CN routable by proxy) before the CN can serve SQL
		if err := r.checkSQLReady(ctx, pod, key); err != nil {
			return err
		}
	}
	// alter CN label and working state
	store, err := r.patchStore(ctx, pod, logpb.CNStateLabel{
		State:  metadata.WorkState_Working,
		Labels: common.ToStoreLabels(c.Spec.CNLabels),
	})
	if err != nil {
		return errors.Wrap(err, 0)
	}
	if err := ctx.Patch(c, func() error {
		c.Spec.PodName = pod.Name
		c.Spec.NodeName = pod.Spec.NodeName
		c.Spec.PoolName = pod.Labels[v1alpha1.PoolNameLabel]
		if c.Labels == nil {
			c.Labels = map[string]string{}
		}
		c.Labels[v1alpha1.PoolNameLabel] = c.Spec.PoolName
		return nil
	}); err != nil {
		return errors.WrapPrefix(err, "error update claim spec", 0)
	}
	if c.Status.BoundTime == nil {
		c.Status.BoundTime = &metav1.Time{Time: time.Now()}
	}
	if c.Status.Phase == "" || c.Status.Phase == v1alpha1.CNClaimPhasePending {
		c.Status.Phase = v1alpha1.CNClaimPhaseBound
	}
	newStore := toStoreStatus(store, pod)
	newStore.VerifiedPodUID = key.uid
	newStore.VerifiedContainerID = key.containerID
	if probed {
		// Restart the migration propagation delay when publishing a newly verified instance.
		newStore.BoundTime = &metav1.Time{Time: time.Now()}
	} else {
		newStore.BoundTime = c.Status.Store.BoundTime
	}
	c.Status.Store = newStore
	if err := ctx.UpdateStatus(c); err != nil {
		return errors.WrapPrefix(err, "error update claim status", 0)
	}
	return nil
}

func (r *Actor) Sync(ctx *recon.Context[*v1alpha1.CNClaim]) error {
	c := ctx.Obj
	pod := &corev1.Pod{}
	err := ctx.Get(types.NamespacedName{Namespace: c.Namespace, Name: c.Spec.PodName}, pod)
	if err != nil {
		if apierrors.IsNotFound(err) {
			if c.Status.BoundTime != nil && time.Since(c.Status.BoundTime.Time) < waitCacheTimeout {
				return recon.ErrReSync("pod status may be not update to date, wait", waitCacheTimeout)
			}
			if err := ctx.Patch(c, func() error {
				c.Spec.PodName = ""
				c.Spec.NodeName = ""
				return nil
			}); err != nil {
				return errors.WrapPrefix(err, "error clearing lost claim spec", 0)
			}
			// Patch refreshes c with the API response, including the previously
			// persisted status, so set Lost only after the spec patch completes.
			c.Status.Phase = v1alpha1.CNClaimPhaseLost
			return nil
		}
		return errors.WrapPrefix(err, "error get claimed Pod", 0)
	}
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodUnknown {
		c.Status.Phase = v1alpha1.CNClaimPhaseLost
		return nil
	}
	ok, err := r.canBind(ctx, pod)
	if err != nil {
		return err
	}
	if !ok {
		return recon.ErrReSync("CN Pod unavailable for binding", retryPatchInterval)
	}
	if err := r.ensureOwnership(ctx, pod); err != nil {
		return errors.Wrap(err, 0)
	}
	if err := r.syncBindPod(ctx, pod); err != nil {
		if stderrors.Is(err, errSQLNotReady) {
			ctx.Log.Info("wait CN SQL service ready before binding", "podName", pod.Name, "reason", err.Error())
			return recon.ErrReSync("CN SQL service is not ready, wait", sqlProbeInterval)
		}
		ctx.Log.Info("error keep bound CN working", "error", err)
		return recon.ErrReSync("error keep bound CN working", retryPatchInterval)
	}
	// migrate
	if c.Spec.SourcePod != nil {
		if err := r.migrate(ctx); err != nil {
			return err
		}
	}
	return nil
}

type reclaimOpts func(*corev1.Pod)

func deleteOnReclaim(p *corev1.Pod) {
	if p.Annotations == nil {
		p.Annotations = map[string]string{}
	}
	p.Annotations[v1alpha1.DeleteOnReclaimAnno] = "y"
}

func (r *Actor) reclaimCN(ctx *recon.Context[*v1alpha1.CNClaim], pod *corev1.Pod, opts ...reclaimOpts) error {
	c := ctx.Obj
	// A Python-enabled Pod contains the CN process, Gateway state and worker
	// process in one Pod. It must never enter the idle pool or cross a claim
	// owner with label-only transfer. Kubernetes has no safe single-container
	// restart primitive here, so force the existing eviction path.
	pythonEnabled, err := r.isUDFWorkerPod(ctx, pod)
	if err != nil {
		return errors.WrapPrefix(err, "error determine Python-enabled CN Pod", 0)
	}
	if pythonEnabled {
		opts = append(opts, deleteOnReclaim)
	}
	_, err = r.patchStore(ctx, pod, logpb.CNStateLabel{
		State: metadata.WorkState_Draining,
	})
	if err != nil {
		// #3177: skip if CN is not found
		if !strings.Contains(err.Error(), "does not exist") {
			return errors.Wrap(err, 0)
		}
	}
	// set the CN Pod to draining phase and let the draining process handle recycling
	if err := ctx.Patch(pod, func() error {
		pod.Labels[v1alpha1.CNPodPhaseLabel] = v1alpha1.CNPodPhaseDraining
		delete(pod.Labels, v1alpha1.PodClaimedByLabel)
		if v, ok := pod.Labels[v1alpha1.PodOwnerNameLabel]; ok {
			// remove owner label, record last-owner label
			delete(pod.Labels, v1alpha1.PodOwnerNameLabel)
			pod.Labels[v1alpha1.PodLastOwnerLabel] = v
		}
		if c.Spec.AdditionalPodLabels != nil {
			for k := range c.Spec.AdditionalPodLabels {
				if !common.IsUDFWorkerControllerOwnedPodLabel(k) {
					delete(pod.Labels, k)
				}
			}
		}
		if pod.Annotations == nil {
			pod.Annotations = map[string]string{}
		}
		pod.Annotations[common.ReclaimedAt] = time.Now().Format(time.RFC3339)
		for _, opt := range opts {
			opt(pod)
		}
		return nil
	}); err != nil {
		return errors.Wrap(err, 0)
	}
	return nil
}

func (r *Actor) Finalize(ctx *recon.Context[*v1alpha1.CNClaim]) (bool, error) {
	ctx.Log.Info("finalize CNClaim")
	c := ctx.Obj
	ownedCNs, err := common.ListPods(ctx, client.InNamespace(c.Namespace), client.MatchingLabels{
		v1alpha1.CNPodPhaseLabel:   v1alpha1.CNPodPhaseBound,
		v1alpha1.PodClaimedByLabel: c.Name,
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return false, errors.WrapPrefix(err, "error get owned CNs", 0)
	}
	if len(ownedCNs) == 0 {
		return true, nil
	}
	// Build an index once for every Pod reference held by other CNClaims.
	claimIndex, err := buildPodClaimIndex(ctx, c.Namespace, c.Name)
	if err != nil {
		return false, errors.WrapPrefix(err, "error building pod claim index", 0)
	}
	for i := range ownedCNs {
		cn := ownedCNs[i]
		pythonEnabled, err := r.isUDFWorkerPod(ctx, &cn)
		if err != nil {
			return false, errors.WrapPrefix(err, "error determine Python-enabled CN Pod", 0)
		}
		if pythonEnabled {
			ctx.Log.Info("reclaim Python-enabled CN Pod instead of transferring ownership", "pod", cn.Name)
			if err := r.reclaimCN(ctx, &cn); err != nil {
				return false, err
			}
			continue
		}
		holders := claimIndex[cn.Name]
		if len(holders) > 1 {
			return false, errors.Errorf("cannot transfer pod %s ownership: multiple CNClaims reference it: %v", cn.Name, claimNames(holders))
		}
		// If another CNClaim references this pod via spec.podName, transfer all
		// claim-managed Pod labels directly. Removing only claimed-by would leave
		// stale ownership metadata, and label-only changes do not trigger this
		// controller to let the surviving claim repair them later.
		if len(holders) == 1 {
			holder := &holders[0]
			if !holder.IsReady() {
				ctx.Log.Info("wait for target CNClaim before transferring pod ownership", "pod", cn.Name, "holder", holder.Name, "phase", holder.Status.Phase)
				return false, nil
			}
			ctx.Log.Info("transfer pod ownership to other CNClaim", "pod", cn.Name, "holder", holder.Name)
			if err := transferPodOwnership(ctx, &cn, c, holder); err != nil {
				return false, errors.WrapPrefix(err, "error transferring pod ownership", 0)
			}
			continue
		}
		ctx.Log.Info("finalize CNClaim, reclaim bound CN", "cn", cn.Name)
		if err := r.reclaimCN(ctx, &cn); err != nil {
			return false, err
		}
	}
	// Keep the finalizer for one more reconciliation so the cached Pod list can
	// confirm that no Bound Pod is still labelled as owned by this claim.
	return false, nil
}

func transferPodOwnership(
	cli recon.KubeClient,
	pod *corev1.Pod,
	from, to *v1alpha1.CNClaim,
) error {
	if isUDFWorkerPod(pod) {
		return errors.Errorf("cannot transfer Python-enabled Pod %s across CNClaim owners; reclaim it", pod.Name)
	}
	return cli.Patch(pod, func() error {
		if pod.Labels == nil {
			pod.Labels = map[string]string{}
		}

		for key := range from.Spec.AdditionalPodLabels {
			if !common.IsUDFWorkerControllerOwnedPodLabel(key) {
				delete(pod.Labels, key)
			}
		}
		for key, value := range to.Spec.AdditionalPodLabels {
			if !common.IsUDFWorkerControllerOwnedPodLabel(key) {
				pod.Labels[key] = value
			}
		}

		pod.Labels[v1alpha1.CNPodPhaseLabel] = v1alpha1.CNPodPhaseBound
		pod.Labels[v1alpha1.PodClaimedByLabel] = to.Name
		if claimSetName := to.Labels[v1alpha1.ClaimSetNameLabel]; claimSetName != "" {
			pod.Labels[v1alpha1.ClaimSetNameLabel] = claimSetName
		} else {
			delete(pod.Labels, v1alpha1.ClaimSetNameLabel)
		}
		if to.Spec.OwnerName != nil {
			pod.Labels[v1alpha1.PodOwnerNameLabel] = *to.Spec.OwnerName
		} else {
			delete(pod.Labels, v1alpha1.PodOwnerNameLabel)
		}
		return nil
	})
}

func isUDFWorkerPod(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	if pod.Labels[v1alpha1.UDFWorkerEnabledLabel] == v1alpha1.UDFWorkerEnabledValue {
		return true
	}
	for _, container := range pod.Spec.Containers {
		if container.Name == v1alpha1.ContainerUDFWorker {
			return true
		}
	}
	return false
}

// isUDFWorkerPod combines the rendered marker with the effective CNSet policy.
// The marker is the fast path, but it is mutable Pod metadata; relying on it
// alone would let a stale or manually edited marker send a Python-enabled Pod
// through label-only claim transfer or the idle pool. A CN Pod with a missing
// marker is resolved back to its CNSet before any ownership-changing action.
func (r *Actor) isUDFWorkerPod(ctx *recon.Context[*v1alpha1.CNClaim], pod *corev1.Pod) (bool, error) {
	if isUDFWorkerPod(pod) {
		return true, nil
	}
	if pod == nil {
		return false, nil
	}
	if component := pod.Labels[common.ComponentLabelKey]; component != "" && component != "CNSet" {
		return false, nil
	}
	// The marker and component label are mutable Pod metadata. Resolve the
	// CNSet from the controller-owned instance identity as well, so removing a
	// marker or component label cannot turn an enabled Pod into an ordinary pool
	// Pod. A missing CNSet is treated as no longer Python-enabled; any other read
	// error is returned so the claim does not proceed on incomplete ownership
	// evidence.
	instanceName := pod.Labels[common.InstanceLabelKey]
	if instanceName == "" {
		return false, nil
	}
	cn := &v1alpha1.CNSet{}
	if err := ctx.Get(client.ObjectKey{Namespace: pod.Namespace, Name: instanceName}, cn); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return cn.Spec.UDFWorker.IsEnabled(), nil
}

// podClaimedByOthers checks if the given pod is referenced by any CNClaim's
// spec.podName other than excludeClaim in the same namespace.
// It skips CNClaims that are being deleted (DeletionTimestamp != nil).
func podClaimedByOthers(cli recon.KubeClient, namespace, podName, excludeClaim string) (bool, error) {
	claimList := &v1alpha1.CNClaimList{}
	if err := cli.List(claimList, client.InNamespace(namespace)); err != nil {
		return false, err
	}
	for i := range claimList.Items {
		claim := &claimList.Items[i]
		if claim.Name == excludeClaim || claim.DeletionTimestamp != nil {
			continue
		}
		if claim.Spec.PodName == podName {
			return true, nil
		}
	}
	return false, nil
}

// buildPodClaimIndex lists all CNClaims in the namespace and returns a map
// from podName to the CNClaims that reference it, excluding the given claim
// and CNClaims that are being deleted. Keeping every claimant lets callers
// detect an ambiguous ownership transfer instead of choosing one arbitrarily.
func buildPodClaimIndex(cli recon.KubeClient, namespace, excludeClaim string) (map[string][]v1alpha1.CNClaim, error) {
	claimList := &v1alpha1.CNClaimList{}
	if err := cli.List(claimList, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	index := make(map[string][]v1alpha1.CNClaim, len(claimList.Items))
	for i := range claimList.Items {
		claim := &claimList.Items[i]
		if claim.Name == excludeClaim || claim.DeletionTimestamp != nil || claim.Spec.PodName == "" {
			continue
		}
		index[claim.Spec.PodName] = append(index[claim.Spec.PodName], *claim)
	}
	return index, nil
}

func claimNames(claims []v1alpha1.CNClaim) []string {
	names := make([]string, 0, len(claims))
	for i := range claims {
		names = append(names, claims[i].Name)
	}
	slices.Sort(names)
	return names
}

func (r *Actor) patchStore(ctx *recon.Context[*v1alpha1.CNClaim], pod *corev1.Pod, req logpb.CNStateLabel) (*metadata.CNService, error) {
	cs, err := common.ResolveCNSet(ctx, pod)
	if err != nil {
		return nil, errors.WrapPrefix(err, "error resolve CNSet", 0)
	}
	ls, err := common.ResolveLogSet(ctx, cs)
	if err != nil {
		return nil, errors.WrapPrefix(err, "error resolve LogSet", 0)
	}
	hc, err := r.clientMgr.GetClient(ls)
	if err != nil {
		return nil, errors.WrapPrefix(err, "error get HAKeeper client", 0)
	}
	timeout, cancel := context.WithTimeout(ctx, mocli.DefaultRPCTimeout)
	defer cancel()
	uid := v1alpha1.GetCNPodUUID(pod)
	req.UUID = uid
	err = hc.Client.PatchCNStore(timeout, req)
	if err != nil {
		return nil, err
	}
	cn, ok := hc.StoreCache.GetCN(uid)
	if !ok {
		return nil, errors.Errorf("store not found in cache: %s", uid)
	}
	// the cache may be stale, update it locally
	cn.Labels = req.Labels
	cn.WorkState = req.State
	if req.Labels == nil {
		// PatchStore with nil/empty label is a no-op, an extra update should be filed in such case
		if err := hc.Client.UpdateCNLabel(timeout, logpb.CNStoreLabel{
			UUID:   uid,
			Labels: nil,
		}); err != nil {
			return nil, errors.Wrap(err, 0)
		}
		cn.Labels = nil
	}
	return &cn, nil
}

func (r *Actor) Start(mgr manager.Manager) error {
	r.apiReader = mgr.GetAPIReader()
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &v1alpha1.CNClaim{}, claimPodNameField, indexClaimByPodName); err != nil {
		return errors.WrapPrefix(err, "error indexing CNClaims by pod name", 0)
	}
	return recon.Setup(&v1alpha1.CNClaim{}, "cn-claim-manager", mgr, r,
		recon.WithPredicate(predicate.ResourceVersionChangedPredicate{}),
		recon.WithBuildFn(watchPodChangeFn(mgr.GetClient())),
	)
}

func watchPodChangeFn(cli client.Reader) func(*builder.Builder) {
	return func(b *builder.Builder) {
		b.Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, object client.Object) []reconcile.Request {
			pod, ok := object.(*corev1.Pod)
			if !ok {
				return nil
			}
			return requestsForPod(ctx, cli, pod)
		}), builder.WithPredicates(common.PodStatusChangedPredicate{}))
	}
}

func indexClaimByPodName(object client.Object) []string {
	claim, ok := object.(*v1alpha1.CNClaim)
	if !ok || claim.Spec.PodName == "" {
		return nil
	}
	return []string{claim.Spec.PodName}
}

func requestsForPod(ctx context.Context, cli client.Reader, pod *corev1.Pod) []reconcile.Request {
	var requests []reconcile.Request
	if claimName, ok := pod.Labels[v1alpha1.PodClaimedByLabel]; ok && claimName != "" {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: pod.Namespace,
				Name:      claimName,
			},
		})
	}

	claimList := &v1alpha1.CNClaimList{}
	if err := cli.List(ctx, claimList,
		client.InNamespace(pod.Namespace),
		client.MatchingFields{claimPodNameField: pod.Name}); err != nil {
		ctrllog.FromContext(ctx).Error(err, "error listing CNClaims for Pod event", "pod", pod.Name)
		return requests
	}
	for i := range claimList.Items {
		req := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: pod.Namespace,
				Name:      claimList.Items[i].Name,
			},
		}
		if !containsRequest(requests, req) {
			requests = append(requests, req)
		}
	}
	return requests
}

func containsRequest(reqs []reconcile.Request, req reconcile.Request) bool {
	for _, r := range reqs {
		if r.NamespacedName == req.NamespacedName {
			return true
		}
	}
	return false
}

func toStoreStatus(cn *metadata.CNService, pod *corev1.Pod) v1alpha1.CNStoreStatus {
	var ls []v1alpha1.CNLabel
	for k, v := range cn.Labels {
		ls = append(ls, v1alpha1.CNLabel{
			Key:    k,
			Values: v.Labels,
		})
	}
	slices.SortFunc(ls, func(a, b v1alpha1.CNLabel) int {
		return cmp.Compare(a.Key, b.Key)
	})
	return v1alpha1.CNStoreStatus{
		ServiceID:              cn.ServiceID,
		LockServiceAddress:     cn.LockServiceAddress,
		PipelineServiceAddress: cn.PipelineServiceAddress,
		SQLAddress:             cn.SQLAddress,
		QueryAddress:           cn.QueryAddress,
		WorkState:              int32(cn.WorkState),
		Labels:                 ls,
		PodName:                pod.Name,
	}
}

func sortCNByPriority(c *v1alpha1.CNClaim, pods []corev1.Pod) {
	slices.SortFunc(pods, priorityFunc(c))
}

func priorityFunc(c *v1alpha1.CNClaim) func(a, b corev1.Pod) int {
	return func(a, b corev1.Pod) int {
		// 1. claim the previously used pod first
		ownedA := previouslyOwned(c, a)
		ownedB := previouslyOwned(c, b)
		if ownedA != ownedB {
			return ownedA - ownedB
		}

		// 2. then we prefer older pod
		return a.CreationTimestamp.Second() - b.CreationTimestamp.Second()
	}
}

func previouslyOwned(c *v1alpha1.CNClaim, p corev1.Pod) int {
	if c.Spec.OwnerName != nil && p.Labels[v1alpha1.PodLastOwnerLabel] == *c.Spec.OwnerName {
		return 0
	}
	return 1
}
