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

package cnpool

import (
	"context"
	"fmt"
	"k8s.io/apimachinery/pkg/labels"
	"strings"
	"time"

	"github.com/go-errors/errors"
	"github.com/go-logr/logr"
	recon "github.com/matrixorigin/controller-runtime/pkg/reconciler"
	"github.com/matrixorigin/matrixone-operator/api/core/v1alpha1"
	"github.com/matrixorigin/matrixone-operator/pkg/controllers/common"
	"github.com/matrixorigin/matrixone-operator/pkg/utils"
	kruise "github.com/openkruise/kruise-api/apps/v1alpha1"
	"golang.org/x/exp/slices"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Actor reconciles CN Pool
type Actor struct {
	Logger logr.Logger
}

func (r *Actor) Observe(ctx *recon.Context[*v1alpha1.CNPool]) (recon.Action[*v1alpha1.CNPool], error) {
	return nil, r.Sync(ctx)
}

func (r *Actor) Sync(ctx *recon.Context[*v1alpha1.CNPool]) error {
	p := ctx.Obj
	desired, err := buildCNSet(p)
	if err != nil {
		return errors.WrapPrefix(err, "erros build CNSet", 0)
	}

	ls := ownedLabels(p)
	csList := &v1alpha1.CNSetList{}
	if err := ctx.List(csList, client.InNamespace(p.Namespace), client.MatchingLabels(ls)); err != nil {
		return errors.WrapPrefix(err, "error list current sets", 0)
	}

	// A name or phase label is not proof that a Pod is unclaimed. Include
	// migration sources and claims whose pool label has not converged yet.
	claims, pendingClaims, err := poolDemand(ctx, p)
	if err != nil {
		return err
	}
	var totalPods int32
	var inspectLater bool
	maxPods := p.Spec.Strategy.ScaleStrategy.GetMaxPods()
	var current *v1alpha1.CNSet
	for i := range csList.Items {
		cs := csList.Items[i]
		if cs.UID == "" || !metav1.IsControlledBy(&cs, p) {
			return recon.ErrReSync("waiting for owned CNSet", time.Second*5)
		}
		if cs.DeletionTimestamp != nil {
			if cs.Name == desired.Name {
				return recon.ErrReSync("current CNSet is being deleted", 5*time.Second)
			}
			// A finalizing legacy set still consumes quota but cannot be updated.
			totalPods += max(cs.Spec.Replicas, cs.Status.Replicas)
			continue
		}
		if cs.Name == desired.Name {
			current = &cs
			continue
		}
		legacyReplicas, recheck, err := r.syncLegacySet(ctx, &cs, claims)
		inspectLater = inspectLater || recheck
		if err != nil {
			return errors.Wrap(err, 0)
		}
		totalPods += legacyReplicas
	}
	if err := iterateDirectLivePods(ctx, p, func(p *corev1.Pod) error {
		totalPods++
		// outdated direct pod, mark it
		if p.Labels[common.InstanceLabelKey] != desired.Name {
			ctx.Log.Info("direct pod outdated, reclaim", "pod", client.ObjectKeyFromObject(p))
			missing, err := r.reclaimLegacyCNClaim(ctx, p)
			inspectLater = inspectLater || missing
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return errors.Wrap(err, 0)
	}

	var inUse, starting int32
	var requests []string
	present := map[string]bool{}
	var live int32
	var targetCreated metav1.Time
	var idlePods []*corev1.Pod
	var terminatingPods []*corev1.Pod
	if current != nil {
		err := iterateCNSetLivePods(ctx, current, func(p *corev1.Pod) error {
			live++
			id := p.Labels["apps.kruise.io/cloneset-instance-id"]
			present[id] = true
			if _, want, ok := strings.Cut(current.Annotations[common.MigrationSlot], "/"); ok && id == want {
				targetCreated = p.CreationTimestamp
			}
			if p.Annotations[common.MigrationSlot] != "" && p.Annotations["matrixone.cloud/migration-phase"] == "creating" && slotRequest(p, claims) == "" {
				// A clock skew or a lagging claim informer may hide a valid request.
				inspectLater = true
			}
			if request := slotRequest(p, claims); request != "" {
				requests = append(requests, request)
			}
			if podInUse(p) || claims[p.Name] || p.Labels[v1alpha1.PodClaimedByLabel] != "" {
				inUse++
			} else if stalledStartup(p) {
				if p.Labels[v1alpha1.CNPodPhaseLabel] != v1alpha1.CNPodPhaseTerminating {
					p.Labels[v1alpha1.CNPodPhaseLabel] = v1alpha1.CNPodPhaseTerminating
					if err := ctx.Update(p); err != nil {
						return err
					}
				}
				terminatingPods = append(terminatingPods, p)
			} else if p.Labels[v1alpha1.CNPodPhaseLabel] == v1alpha1.CNPodPhaseUnknown {
				inspectLater = inspectLater || pendingFailure(p)
				// New pool Pods start Unknown. They count towards warm capacity but
				// cannot be selected for deletion until the store reports Idle.
				starting++
			} else if p.Labels[v1alpha1.CNPodPhaseLabel] == v1alpha1.CNPodPhaseIdle {
				idlePods = append(idlePods, p)
			} else if p.Labels[v1alpha1.CNPodPhaseLabel] == v1alpha1.CNPodPhaseTerminating {
				ctx.Log.Info("find pod still in terminating state", "pod", p.Name)
				terminatingPods = append(terminatingPods, p)
			} else {
				// Never select a malformed Pod for scale-in or let it consume
				// another Pod's warm slot.
				starting++
			}
			return nil
		})
		if err != nil {
			return errors.Wrap(err, 0)
		}
	}

	// Once published, a slot is a promise to the migrator. Changing
	// demand or unrelated Pod transitions cannot revoke that promise.
	if current != nil {
		grant := current.Annotations[common.MigrationSlot]
		_, target, _ := strings.Cut(grant, "/")
		hold, err := holdSlot(ctx, current, slices.Contains(requests, grant), present[target], live, targetCreated)
		if err != nil {
			return err
		}
		if hold {
			return recon.ErrReSync("recheck pool startup or migration slot", 5*time.Second)
		}
	}
	// Bound warm capacity by remaining quota. Never shrink a live claim to
	// make room for a spare. Starting Pods must not displace healthy idle Pods.
	available := max(maxPods-totalPods, 0)
	desiredReplicas := max(inUse, min(available, inUse+pendingClaims+p.Spec.Strategy.ScaleStrategy.MaxIdle))
	activeReplicas := inUse + int32(len(idlePods)) + starting
	// ensure and scale desired CNSet to provide enough CN pods
	err = recon.CreateOwnedOrUpdate(ctx, desired, func() error {
		// apply update, since the CNSet revision hash is not changed, this must be an inplace-update
		if (current == nil && desired.ResourceVersion != "") || (current != nil && (current.UID != desired.UID || current.ResourceVersion != desired.ResourceVersion)) {
			return recon.ErrReSync("CNSet changed during scale decision", 5*time.Second)
		}
		specReplicas := desired.Spec.Replicas
		previous := desired.Annotations[common.MigrationSlot]
		if previous != "" {
			specReplicas = max(specReplicas-1, 0)
		}
		delete(desired.Annotations, common.MigrationSlot)
		csSpec := p.Spec.Template.DeepCopy()
		syncCNSetSpec(p, csSpec)
		desired.Spec = *csSpec
		desired.Spec.Replicas = specReplicas
		// Remove both current metadata and legacy overlay markers when this
		// revision becomes current again.
		if desired.Labels == nil {
			desired.Labels = map[string]string{}
		}
		desired.Labels[v1alpha1.PoolNameLabel] = p.Name
		delete(desired.Labels, v1alpha1.PodOutdatedLabel)
		if desired.Spec.Overlay.PodLabels != nil {
			delete(desired.Spec.Overlay.PodLabels, v1alpha1.PodOutdatedLabel)
		}
		ctx.Log.Info("scale cnset", "cnset", desired.Name, "replicas", desiredReplicas, "spec replicas", specReplicas)
		// sync terminating pods to delete
		desired.Spec.PodsToDelete = podNames(terminatingPods)
		if desiredReplicas <= specReplicas {
			// Reconcile previously marked Pods even with pending demand, but
			// do not mark another idle Pod while a claim is outstanding.
			idleCount := int32(len(idlePods))
			warm := min(p.Spec.Strategy.ScaleStrategy.MaxIdle, max(available-inUse, 0))
			scaleInCount := max(idleCount-warm, 0)
			if pendingClaims > 0 {
				scaleInCount = 0
			}
			sortPodByDeletionOrder(idlePods)
			if int32(len(idlePods)) > scaleInCount {
				// pick first N to scale-in
				idlePods = idlePods[0:scaleInCount]
			}
			ctx.Log.Info("try scale-in CN Pool", "pods", len(idlePods))
			// set pod to terminating phase, optimistic lock prevents race
			var deleted []*corev1.Pod
			for i := range idlePods {
				pod := idlePods[i]
				idlePods[i].Labels[v1alpha1.CNPodPhaseLabel] = v1alpha1.CNPodPhaseTerminating
				if err := ctx.Update(idlePods[i]); err != nil {
					ctx.Log.Error(err, "error set pod terminating", "pod", idlePods[i].Name)
					continue
				}
				deleted = append(deleted, pod)
			}
			ctx.Log.Info("scale-in CN Pool complete", "deleted", len(deleted))
			// Existing marks may already be reflected in specReplicas. Keep
			// unobserved capacity and pods whose phase update failed.
			remaining := max(specReplicas-int32(len(terminatingPods)), activeReplicas) - int32(len(deleted))
			desired.Spec.Replicas = max(remaining, desiredReplicas)
			desired.Spec.PodsToDelete = append(desired.Spec.PodsToDelete, podNames(deleted)...)
		} else {
			// scale-out, if we have terminating pods left, replace them
			desired.Spec.Replicas = desiredReplicas
		}
		// A new target may have arrived before the source transitions to
		// draining. Never leave an active replica to implicit scale-in.
		if desiredReplicas > specReplicas {
			desired.Spec.Replicas = max(desired.Spec.Replicas, activeReplicas)
		}
		if len(desired.Spec.PodsToDelete) == 0 && activeReplicas > 0 && desired.Spec.Replicas == activeReplicas {
			grant := nextSlot(previous, requests, present)
			if grant != "" {
				if desired.Annotations == nil {
					desired.Annotations = map[string]string{}
				}
				desired.Annotations[common.MigrationSlot] = grant
				desired.Spec.Replicas++
				inspectLater = true
			}
		}
		return nil
	})
	if err != nil {
		return errors.Wrap(err, 0)
	}
	if inspectLater {
		return recon.ErrReSync("recheck pool startup or migration slot", 30*time.Second)
	}
	return nil
}

// A missing target must not stall normal scale-out indefinitely.
func slotRequest(p *corev1.Pod, claims map[string]bool) string {
	if !claims[p.Name] || p.UID == "" || p.Labels[v1alpha1.CNPodPhaseLabel] != v1alpha1.CNPodPhaseBound || p.Labels[v1alpha1.PodClaimedByLabel] == "" {
		return ""
	}
	id := p.Annotations["matrixone.cloud/next-instance-id"]
	key := string(p.UID) + "/" + id
	if id == "" || id == p.Labels["apps.kruise.io/cloneset-instance-id"] || p.Annotations[common.MigrationSlot] != key || p.Annotations["matrixone.cloud/migration-phase"] != "creating" {
		return ""
	}
	start, err := time.Parse(time.RFC3339, p.Annotations["matrixone.cloud/migration-phase-updated-at"])
	if err != nil || time.Since(start) < -30*time.Second || time.Since(start) >= 10*time.Minute {
		return ""
	}
	return key
}

func nextSlot(previous string, requests []string, present map[string]bool) string {
	chosen := ""
	for _, request := range requests {
		_, id, ok := strings.Cut(request, "/")
		if !ok || id == "" || present[id] {
			continue
		}
		if request == previous {
			return request
		}
		if chosen == "" || request < chosen {
			chosen = request
		}
	}
	return chosen
}

// The Pod and CloneSet informers may observe creation in either order.
// Never re-enable ordinary CloneSet scale-out while its view is still short.
func holdSlot(cli recon.KubeClient, set *v1alpha1.CNSet, requested, arrived bool, live int32, created metav1.Time) (bool, error) {
	grant := set.Annotations[common.MigrationSlot]
	if grant == "" {
		return false, nil
	}
	if !arrived {
		return requested, nil
	}
	cs := &kruise.CloneSet{}
	if err := cli.Get(types.NamespacedName{Namespace: set.Namespace, Name: set.Name + "-cn"}, cs); err != nil {
		return true, err
	}
	if cs.UID == "" || cs.DeletionTimestamp != nil || !metav1.IsControlledBy(cs, set) {
		return true, errors.New("unverified reservation owner")
	}
	if cs.Status.ObservedGeneration != cs.Generation || cs.Spec.Replicas == nil || *cs.Spec.Replicas != set.Spec.Replicas {
		return true, nil
	}
	if cs.Status.Replicas >= set.Spec.Replicas {
		return false, nil
	}
	// A different Pod may have disappeared while the target was arriving.
	// With maxUnavailable=0 Kruise cannot fill the gap. Wait out Pod watch
	// lag and require both controllers to agree on the remaining population.
	return live <= 0 || live != cs.Status.Replicas || created.IsZero() || time.Since(created.Time) < time.Minute, nil
}

func pendingFailure(p *corev1.Pod) bool {
	if p.Labels[v1alpha1.CNPodPhaseLabel] != v1alpha1.CNPodPhaseUnknown || (p.Status.Phase != corev1.PodPending && p.Status.Phase != corev1.PodRunning) {
		return false
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady && (c.Status == corev1.ConditionTrue) {
			return false
		}
	}
	for _, statuses := range [][]corev1.ContainerStatus{p.Status.InitContainerStatuses, p.Status.ContainerStatuses} {
		for _, s := range statuses {
			if w := s.State.Waiting; w != nil {
				switch w.Reason {
				case "CrashLoopBackOff", "CreateContainerConfigError", "CreateContainerError":
					return true
				case "ImagePullBackOff", "ErrImagePull":
					if p.Status.Phase == corev1.PodPending {
						return true
					}
				}
			}
		}
	}
	if p.Status.Phase == corev1.PodPending {
		for _, s := range p.Status.InitContainerStatuses {
			if x := s.State.Terminated; x != nil && x.ExitCode != 0 {
				return true
			}
		}
		for _, c := range p.Status.Conditions {
			if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason == "Unschedulable" {
				return true
			}
		}
	}
	return false
}

func stalledStartup(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady && !c.LastTransitionTime.IsZero() && time.Since(c.LastTransitionTime.Time) < 30*time.Minute {
			return false
		}
	}
	return !p.CreationTimestamp.IsZero() && time.Since(p.CreationTimestamp.Time) >= 30*time.Minute && pendingFailure(p)
}

// TODO(aylei): rethink here, operator should try it best to reuse cache
func (r *Actor) syncLegacySet(ctx *recon.Context[*v1alpha1.CNPool], cnSet *v1alpha1.CNSet, claims map[string]bool) (int32, bool, error) {
	if cnSet.Status.LabelSelector == "" {
		return cnSet.Spec.Replicas, false, recon.ErrReSync("waiting for legacy selector", 5*time.Second)
	}
	uid, rv := cnSet.UID, cnSet.ResourceVersion
	var replicas int32
	var recheck, requested, arrived bool
	var live int32
	var targetCreated metav1.Time
	grant := cnSet.Annotations[common.MigrationSlot]
	_, targetID, _ := strings.Cut(grant, "/")
	var toDelete []string
	err := iterateCNSetLivePods(ctx, cnSet, func(p *corev1.Pod) error {
		// A template change can turn the source set into a legacy set
		// between the reservation and target creation. Do not revoke an
		// outstanding grant or force its source through a second handoff.
		if grant != "" {
			live++
			if p.Labels["apps.kruise.io/cloneset-instance-id"] == targetID {
				arrived = true
				targetCreated = p.CreationTimestamp
			}
			if slotRequest(p, claims) == grant {
				requested = true
				replicas++
				return nil
			}
		}
		if pendingFailure(p) && !stalledStartup(p) && !claims[p.Name] && p.Labels[v1alpha1.PodClaimedByLabel] == "" {
			recheck = true
		}
		if podInUse(p) {
			// keep in-use CN but try reclaim the cnclaim
			missing, err := r.reclaimLegacyCNClaim(ctx, p)
			recheck = recheck || missing
			if err != nil {
				return err
			}
			replicas++
		} else if !claims[p.Name] && p.Labels[v1alpha1.PodClaimedByLabel] == "" &&
			(p.Labels[v1alpha1.CNPodPhaseLabel] == v1alpha1.CNPodPhaseIdle || p.Labels[v1alpha1.CNPodPhaseLabel] == v1alpha1.CNPodPhaseTerminating || stalledStartup(p)) {
			if p.Labels[v1alpha1.CNPodPhaseLabel] != v1alpha1.CNPodPhaseTerminating {
				// Race the claimant on the Pod's resource version, as for the current set.
				p.Labels[v1alpha1.CNPodPhaseLabel] = v1alpha1.CNPodPhaseTerminating
				if err := ctx.Update(p); err != nil {
					return err
				}
			}
			toDelete = append(toDelete, p.Name)
		} else {
			replicas++
		}
		return nil
	})
	if err != nil {
		return replicas, false, errors.Wrap(err, 0)
	}
	hold, err := holdSlot(ctx, cnSet, requested, arrived, live, targetCreated)
	if err != nil {
		return replicas, false, err
	}
	if hold {
		return cnSet.Spec.Replicas, true, nil
	}
	// clean unused CNSet
	if err := recon.CreateOwnedOrUpdate(ctx, cnSet, func() error {
		if cnSet.UID != uid || cnSet.ResourceVersion != rv {
			return recon.ErrReSync("legacy CNSet changed", time.Second*5)
		}
		delete(cnSet.Annotations, common.MigrationSlot)
		cnSet.Spec.Replicas = replicas
		cnSet.Spec.PodsToDelete = toDelete
		if cnSet.Labels == nil {
			cnSet.Labels = map[string]string{}
		}
		cnSet.Labels[v1alpha1.PoolNameLabel] = ctx.Obj.Name
		cnSet.Labels[v1alpha1.PodOutdatedLabel] = "y"
		// Lifecycle state belongs to controller metadata, not user overlay.
		if cnSet.Spec.Overlay != nil {
			delete(cnSet.Spec.Overlay.PodLabels, v1alpha1.PodOutdatedLabel)
		}
		return nil
	}); err != nil {
		return replicas, false, errors.Wrap(err, 0)
	}
	directOrphans := &corev1.PodList{}
	if err := ctx.List(directOrphans, client.InNamespace(cnSet.Namespace), client.MatchingLabels(map[string]string{
		common.InstanceLabelKey: cnSet.Name,
		v1alpha1.DirectPodLabel: "y",
	})); err != nil {
		return 0, false, errors.Wrap(err, 0)
	}
	// legacy CNSet is scaled to zero the scaling has been done, GC it
	if len(toDelete) == 0 && cnSet.Spec.Replicas == 0 && cnSet.Status.Replicas == 0 && len(directOrphans.Items) == 0 {
		if err := ctx.Delete(cnSet, client.Preconditions{UID: &cnSet.UID, ResourceVersion: &cnSet.ResourceVersion}); err != nil {
			return replicas, false, errors.Wrap(err, 0)
		}
	}
	return replicas, recheck, nil
}

func (r *Actor) reclaimLegacyCNClaim(ctx *recon.Context[*v1alpha1.CNPool], pod *corev1.Pod) (bool, error) {
	if pod.Labels[v1alpha1.CNPodPhaseLabel] != v1alpha1.CNPodPhaseBound {
		return false, nil
	}
	claimName := pod.Labels[v1alpha1.PodClaimedByLabel]
	if claimName == "" {
		return false, nil
	}
	claim := &v1alpha1.CNClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: pod.Namespace,
			Name:      claimName,
		},
	}
	if err := ctx.Get(client.ObjectKeyFromObject(claim), claim); err != nil {
		if apierrors.IsNotFound(err) {
			// A stale cache or an orphan cannot authorize deletion.
			// Keep counting this Pod against quota and let other sets progress.
			ctx.Log.Info("retaining bound legacy CN without visible claim", "pod", pod.Name, "claim", claimName)
			return true, nil
		}
		return false, errors.WrapPrefix(err, "error get claim", 0)
	}
	if claim.Spec.PodName != pod.Name || claim.Spec.SourcePod != nil {
		return false, nil
	}
	return false, ctx.PatchStatus(claim, func() error {
		claim.Status.Phase = v1alpha1.CNClaimPhaseOutdated
		return nil
	})
}

// poolDemand derives protection and pending demand from the same snapshot.
// Only demand is scoped by pool label. References must survive label drift.
func poolDemand(cli recon.KubeClient, pool *v1alpha1.CNPool) (map[string]bool, int32, error) {
	list := &v1alpha1.CNClaimList{}
	if err := cli.List(list, client.InNamespace(pool.Namespace)); err != nil {
		return nil, 0, err
	}
	used := make(map[string]bool)
	var pending int32
	for i := range list.Items {
		c := &list.Items[i]
		if c.Spec.PodName != "" {
			used[c.Spec.PodName] = true
		}
		if c.Spec.SourcePod != nil {
			used[c.Spec.SourcePod.PodName] = true
		}
		selected := false
		if c.Spec.PoolName == "" && c.Spec.Selector != nil && (c.Status.Phase == v1alpha1.CNClaimPhasePending || c.Status.Phase == "") {
			selector, err := metav1.LabelSelectorAsSelector(c.Spec.Selector)
			if err != nil {
				return nil, 0, err
			}
			selected = selector.Matches(labels.Set(pool.Spec.PodLabels))
		}
		if (selected || c.Labels[v1alpha1.PoolNameLabel] == pool.Name || c.Spec.PoolName == pool.Name) && (c.Status.Phase == v1alpha1.CNClaimPhasePending || c.Status.Phase == "") {
			pending++
		}
	}
	return used, pending, nil
}

// iterateCNSetLivePods iterates all live Pods of the given CNSet, Pods that have been deleted will be skipped
func iterateCNSetLivePods(cli recon.KubeClient, cnSet *v1alpha1.CNSet, fn func(p *corev1.Pod) error) error {
	if cnSet.Status.LabelSelector == "" {
		return nil
	}
	ls, err := metav1.ParseToLabelSelector(cnSet.Status.LabelSelector)
	if err != nil {
		return errors.Wrap(err, 0)
	}
	selector, err := metav1.LabelSelectorAsSelector(ls)
	if err != nil {
		return err
	}
	if selector.Empty() {
		return errors.New("empty CN selector")
	}
	podList := &corev1.PodList{}
	if err := cli.List(podList, client.InNamespace(cnSet.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return errors.Wrap(err, 0)
	}
	var clone *kruise.CloneSet
	for i := range podList.Items {
		p := &podList.Items[i]
		// Match Kruise IsPodActive for both capacity and PodsToDelete.
		// Kruise drops terminal names from its delete list; writing them
		// back would also keep the next reservation from being granted.
		if p.DeletionTimestamp != nil || p.Status.Phase == corev1.PodFailed || p.Status.Phase == corev1.PodSucceeded || p.Labels[v1alpha1.DirectPodLabel] != "" {
			continue
		}
		if clone == nil {
			clone = &kruise.CloneSet{}
			if err := cli.Get(types.NamespacedName{Namespace: cnSet.Namespace, Name: cnSet.Name + "-cn"}, clone); err != nil {
				return err
			}
			if clone.UID == "" || clone.DeletionTimestamp != nil || !metav1.IsControlledBy(clone, cnSet) {
				return errors.New("unverified CloneSet owner")
			}
		}
		pool := metav1.GetControllerOf(cnSet)
		if pool == nil || p.Labels[v1alpha1.PoolNameLabel] != pool.Name || !metav1.IsControlledBy(p, clone) {
			return errors.New("inconsistent pool Pod owner")
		}
		if err := fn(p); err != nil {
			return err
		}
	}
	return nil
}

func iterateDirectLivePods(cli recon.KubeClient, pool *v1alpha1.CNPool, fn func(p *corev1.Pod) error) error {
	podList := &corev1.PodList{}
	if err := cli.List(podList, client.InNamespace(pool.Namespace), client.MatchingLabels(map[string]string{
		v1alpha1.PoolNameLabel:  pool.Name,
		v1alpha1.DirectPodLabel: "y",
	})); err != nil {
		return errors.Wrap(err, 0)
	}
	for i := range podList.Items {
		p := &podList.Items[i]
		if p.DeletionTimestamp != nil {
			// Pod deleted, skip
			continue
		}
		if err := fn(p); err != nil {
			return err
		}
	}
	return nil
}

func buildCNSet(p *v1alpha1.CNPool) (*v1alpha1.CNSet, error) {
	if err := p.Spec.Template.ValidateUDFWorkerConfiguration(); err != nil {
		return nil, errors.WrapPrefix(err, "invalid Python UDF worker policy", 0)
	}
	if policy := p.Spec.Template.UDFWorker; policy != nil && policy.Enabled {
		if err := common.ValidateUDFWorkerPodOverlay(p.Spec.Template.Overlay); err != nil {
			return nil, errors.WrapPrefix(err, "invalid Python UDF worker overlay", 0)
		}
		for key := range p.Spec.PodLabels {
			if common.IsUDFWorkerControllerOwnedPodLabel(key) {
				return nil, errors.Errorf("PythonEnabledCNPoolDisallowsControllerOwnedPodLabel: %s", key)
			}
		}
	}
	csSpec := p.Spec.Template.DeepCopy()
	syncCNSetSpec(p, csSpec)
	// generate the controller revision hash
	hash, err := generateRevisionHash(csSpec)
	if err != nil {
		return nil, errors.WrapPrefix(err, "error generating hash", 0)
	}
	name := fmt.Sprintf("%s-%s", p.Name, hash)

	labels := ownedLabels(p)
	// Keep pool ownership in CNSet metadata. The CNSet controller projects the
	// pool name and initial phase onto Pod labels after applying the user
	// overlay, so the generated CNSet does not have to carry controller-owned
	// lifecycle labels inside the user-facing Overlay. This lets the CNSet
	// admission boundary distinguish user input from pool-controller state.
	labels[v1alpha1.PoolNameLabel] = p.Name
	labels[appsv1.ControllerRevisionHashLabelKey] = hash
	cs := &v1alpha1.CNSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: p.Namespace,
			Labels:    labels,
		},
		Spec: *csSpec,
		Deps: p.Spec.Deps,
	}
	return cs, nil
}

func syncCNSetSpec(p *v1alpha1.CNPool, csSpec *v1alpha1.CNSetSpec) {
	// override fields that managed by Pool, we expect the webhook will reject these fields if
	// they are set by user, so that this process would not silently change users' expectation.
	csSpec.PodManagementPolicy = pointer.String(v1alpha1.PodManagementPolicyPooling)
	if v1alpha1.GateInplacePoolRollingUpdate.Enabled(p.Spec.Template.GetOperatorVersion()) {
		csSpec.PauseUpdate = false
	} else {
		// pause update, cn pool don't rolling-update a single set, instead, we roll-out new sets if spec changes
		csSpec.PauseUpdate = true
	}
	csSpec.ScalingConfig.StoreDrainEnabled = pointer.Bool(true)
	csSpec.Labels = nil
	csSpec.PodSet.Replicas = 0
	csSpec.ServiceType = ""
	csSpec.ServiceAnnotations = nil
	csSpec.NodePort = nil
	// don't create surge pod when in-place mutate the underlying CNSet (e.g. mutate annotations)
	csSpec.UpdateStrategy.MaxSurge = utils.PtrTo(intstr.FromInt(0))
	csSpec.UpdateStrategy.MaxUnavailable = utils.PtrTo(intstr.FromInt(1))
	if csSpec.Overlay == nil {
		csSpec.Overlay = &v1alpha1.Overlay{}
	}
	if csSpec.Overlay.PodLabels == nil {
		csSpec.Overlay.PodLabels = map[string]string{}
	}
	for k, v := range p.Spec.PodLabels {
		csSpec.Overlay.PodLabels[k] = v
	}
}

func generateRevisionHash(cn *v1alpha1.CNSetSpec) (string, error) {
	tpl := &v1alpha1.CNSetSpec{}
	tpl.PodSet = *cn.PodSet.DeepCopy()
	tpl.ConfigThatChangeCNSpec = *cn.ConfigThatChangeCNSpec.DeepCopy()
	// special case: PodMeta can be in-place updated without restarting container
	tpl.PodSet.Overlay.PodLabels = nil
	tpl.PodSet.Overlay.PodAnnotations = nil
	if v1alpha1.GateInplacePoolRollingUpdate.Enabled(cn.GetOperatorVersion()) {
		// in-place update image and config
		tpl.PodSet.Image = ""
		tpl.PodSet.Config = nil
	}
	return common.HashControllerRevision(tpl)
}

func (r *Actor) Finalize(ctx *recon.Context[*v1alpha1.CNPool]) (bool, error) {

	ls := ownedLabels(ctx.Obj)
	if err := ctx.Client.DeleteAllOf(ctx, &v1alpha1.CNSet{}, client.InNamespace(ctx.Obj.Namespace), client.MatchingLabels(ls)); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, errors.Wrap(err, 0)
	}
	csList := &v1alpha1.CNSetList{}
	if err := ctx.List(csList, client.InNamespace(ctx.Obj.Namespace), client.MatchingLabels(ls)); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, errors.Wrap(err, 0)
	}
	return len(csList.Items) < 1, nil
}

func ownedLabels(p *v1alpha1.CNPool) map[string]string {
	return map[string]string{
		common.LabelManagedBy: fmt.Sprintf("%s-%s", p.Kind, p.Name),
		common.LabelOwnerUID:  string(p.UID),
	}
}

func podInUse(pod *corev1.Pod) bool {
	return pod.Labels[v1alpha1.CNPodPhaseLabel] == v1alpha1.CNPodPhaseBound ||
		pod.Labels[v1alpha1.CNPodPhaseLabel] == v1alpha1.CNPodPhaseDraining
}

// sortPodByDeletionOrder sort the pool pods to be deleted
func sortPodByDeletionOrder(pods []*corev1.Pod) {
	slices.SortFunc(pods, deletionOrder)
}

func deletionOrder(a, b *corev1.Pod) int {
	c := deletionCost(a) - deletionCost(b)
	if c == 0 {
		// if two pods have same deletion cost, delete the newly created one first
		return -int(a.CreationTimestamp.Sub(b.CreationTimestamp.Time).Seconds())
	}
	return c
}

func deletionCost(pod *corev1.Pod) int {
	score := 0
	switch pod.Labels[v1alpha1.CNPodPhaseLabel] {
	case v1alpha1.CNPodPhaseTerminating:
		score += 0
	case "", v1alpha1.CNPodPhaseUnknown:
		score += 1 << 8
	case v1alpha1.CNPodPhaseIdle:
		score += 1 << 9
	default:
		score += 1 << 10
	}
	// scale un-used pod first in same phase
	if pod.Labels[v1alpha1.PodClaimedByLabel] != "" {
		score++
	}
	return score
}

func (r *Actor) Start(mgr manager.Manager) error {
	return recon.Setup[*v1alpha1.CNPool](&v1alpha1.CNPool{}, "cn-pool-manager", mgr, r, recon.WithBuildFn(func(b *builder.Builder) {
		b.Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, object client.Object) []reconcile.Request {
			pod, ok := object.(*corev1.Pod)
			if !ok {
				return nil
			}
			poolName, ok := pod.Labels[v1alpha1.PoolNameLabel]
			if !ok {
				return nil
			}
			return []reconcile.Request{{
				NamespacedName: types.NamespacedName{
					Namespace: pod.Namespace,
					Name:      poolName,
				},
			}}
		}))
		b.Watches(&v1alpha1.CNClaim{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, object client.Object) []reconcile.Request {
			claim, ok := object.(*v1alpha1.CNClaim)
			if !ok {
				return nil
			}
			if claim.Spec.PoolName == "" {
				return nil
			}
			return []reconcile.Request{{
				NamespacedName: types.NamespacedName{
					Namespace: claim.Namespace,
					Name:      claim.Spec.PoolName,
				},
			}}
		}))
		b.Owns(&v1alpha1.CNSet{})
	}))
}
func podNames(pods []*corev1.Pod) []string {
	var ss []string
	for _, pod := range pods {
		ss = append(ss, pod.Name)
	}
	return ss
}
