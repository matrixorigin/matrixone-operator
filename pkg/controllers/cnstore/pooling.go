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

package cnstore

import (
	"context"
	"time"

	"github.com/go-errors/errors"
	recon "github.com/matrixorigin/controller-runtime/pkg/reconciler"
	"github.com/matrixorigin/matrixone-operator/api/core/v1alpha1"
	"github.com/matrixorigin/matrixone-operator/pkg/controllers/common"
	"github.com/matrixorigin/matrixone-operator/pkg/mocli"
	"github.com/openkruise/kruise-api/apps/pub"
	corev1 "k8s.io/api/core/v1"
)

func (c *withCNSet) poolingCNReconcile(ctx *recon.Context[*corev1.Pod]) error {
	pod := ctx.Obj
	uid := v1alpha1.GetCNPodUUID(pod)

	var ready bool
	if err := c.withMOClientSet(ctx, func(_ context.Context, h *mocli.ClientSet) error {
		_, ready = h.StoreCache.GetCN(uid)
		return nil
	}); err != nil {
		return errors.WrapPrefix(err, "error call hakeeper", 0)
	}

	switch pod.Labels[v1alpha1.CNPodPhaseLabel] {
	case v1alpha1.CNPodPhaseDraining:
		// Python-enabled Pods cannot be returned to Idle. The CN process,
		// Gateway ledger and worker heap share this Pod and would otherwise
		// cross the next claim owner. Keep this check before the legacy
		// ReclaimedAt fast path, which historically returned old Pods to Idle.
		if c.pythonUDFEnabled(pod) {
			ctx.Log.Info("evict Python-enabled CN Pod instead of pooling it")
			return evictPoolPodGracefully(ctx, pod)
		}
		// recycle the pod
		timeStr, ok := pod.Annotations[common.ReclaimedAt]
		if !ok {
			// legacy pod, simply return it to the pool
			return c.patchPhase(ctx, v1alpha1.CNPodPhaseIdle)
		}
		parsed, err := time.Parse(time.RFC3339, timeStr)
		if err != nil {
			return errors.Wrap(err, 0)
		}
		if time.Since(parsed) > c.cn.Spec.ScalingConfig.GetStoreDrainTimeout() {
			score, _ := common.GetStoreScore(pod)
			ctx.Log.Info("pool reclaim timeout, requesting graceful eviction",
				"elapsed", time.Since(parsed), "timeout", c.cn.Spec.ScalingConfig.GetStoreDrainTimeout(),
				"lastObservation", drainObservation(score))
			// handle graceful logic in OnPreparingStop()
			return evictPoolPodGracefully(ctx, pod)
		}
		if time.Since(parsed) > storeDrainTakesLongDuration {
			c.diagnosisDraining(ctx, uid, "pool reclaim", time.Since(parsed), c.cn.Spec.ScalingConfig.GetStoreDrainTimeout())
		}
		if time.Since(parsed) < c.cn.Spec.ScalingConfig.GetMinDelayDuration() {
			return recon.ErrReSync("wait min delay duration", retryInterval)
		}
		storeConnection, err := common.GetStoreScore(pod)
		if err != nil {
			return errors.WrapPrefix(err, "error get store connection count", 0)
		}
		if storeConnection.IsSafeToReclaim() {
			if _, ok := pod.Annotations[v1alpha1.DeleteOnReclaimAnno]; ok {
				ctx.Log.Info("evict pod since deleteOnReclaim is set")
				return evictPoolPodGracefully(ctx, pod)
			}
			// #3971: do not reuse direct pod
			if _, ok := pod.Labels[v1alpha1.DirectPodLabel]; ok {
				ctx.Log.Info("evict direct pod on reclaim")
				return evictPoolPodGracefully(ctx, pod)
			}
			return ctx.Patch(pod, func() error {
				delete(pod.Annotations, common.ReclaimedAt)
				pod.Labels[v1alpha1.CNPodPhaseLabel] = v1alpha1.CNPodPhaseIdle
				return nil
			})
		}
		return recon.ErrReSync("store is still draining", retryInterval)
	case v1alpha1.CNPodPhaseBound, v1alpha1.CNPodPhaseIdle:
		return c.patchCNReadiness(ctx, corev1.ConditionTrue, messageCNStoreReady)
	case v1alpha1.CNPodPhaseUnknown:
		if ready {
			err := ctx.Patch(pod, func() error {
				pod.Labels[v1alpha1.CNPodPhaseLabel] = v1alpha1.CNPodPhaseIdle
				return nil
			})
			if err != nil {
				return errors.WrapPrefix(err, "error patch CN phase idle", 0)
			}
			return c.patchCNReadiness(ctx, corev1.ConditionTrue, messageCNStoreReady)
		}
		ctx.Log.V(4).Info("CN Pod not ready")
		return c.patchCNReadiness(ctx, corev1.ConditionFalse, messageCNStoreNotRegistered)
	case v1alpha1.CNPodPhaseTerminating:
		return nil
	default:
		return errors.Errorf("unkown CN phase %s", pod.Labels[v1alpha1.CNPodPhaseLabel])
	}
}

// pythonUDFEnabled treats the Pod marker as an optimization, not as the
// source of truth. The CNSet policy is controller-owned and remains available
// through the resolved withCNSet even if a stale Pod update removed the
// marker. This keeps a Python-enabled Pod out of the Idle pool on every
// reclaim path, including the legacy missing-ReclaimedAt fast path.
func (c *withCNSet) pythonUDFEnabled(pod *corev1.Pod) bool {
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
	return c.cn != nil && c.cn.Spec.UDFWorker.IsEnabled()
}

func (c *withCNSet) patchPhase(ctx *recon.Context[*corev1.Pod], phase string) error {
	err := ctx.Patch(ctx.Obj, func() error {
		ctx.Obj.Labels[v1alpha1.CNPodPhaseLabel] = phase
		return nil
	})
	if err != nil {
		return errors.WrapPrefix(err, "error patch CN phase idle", 0)
	}
	return nil
}

func evictPoolPodGracefully(ctx *recon.Context[*corev1.Pod], pod *corev1.Pod) error {
	p := pod.DeepCopy()
	if err := ctx.Patch(p, func() error {
		if p.Labels == nil {
			p.Labels = map[string]string{}
		}
		// fix: specified-delete a Pod from cloneset is not safe for pooling, all scale-in should
		// be triggered by pool-manager. So we set the phase Terminating to let pool make the
		// scale-in decision
		p.Labels[v1alpha1.CNPodPhaseLabel] = v1alpha1.CNPodPhaseTerminating
		if p.Labels[v1alpha1.DirectPodLabel] != "" {
			p.Labels[pub.LifecycleStateKey] = string(pub.LifecycleStatePreparingDelete)
		}
		return nil
	}); err != nil {
		return errors.Wrap(err, 0)
	}
	return nil
}
