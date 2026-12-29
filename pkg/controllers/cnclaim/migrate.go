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
	"fmt"
	"time"

	"github.com/go-errors/errors"
	recon "github.com/matrixorigin/controller-runtime/pkg/reconciler"
	"github.com/matrixorigin/matrixone-operator/api/core/v1alpha1"
	"github.com/matrixorigin/matrixone-operator/pkg/controllers/common"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	propagationDelay = 15 * time.Second

	migrationResyncInterval = 10 * time.Second
)

func (r *Actor) migrate(ctx *recon.Context[*v1alpha1.CNClaim]) error {
	c := ctx.Obj
	if c.Spec.SourcePod == nil {
		return r.completeMigration(ctx)
	}
	ctx.Log.Info("migrate claimed pod", "source", c.Spec.SourcePod.PodName, "target", c.Spec.PodName)
	source := &corev1.Pod{}
	if err := ctx.Get(types.NamespacedName{Namespace: c.Namespace, Name: c.Spec.SourcePod.PodName}, source); err != nil {
		if apierrors.IsNotFound(err) {
			return r.completeMigration(ctx)
		}
		return errors.WrapPrefix(err, "error get source Pod", 0)
	}
	if c.Status.Store.BoundTime == nil {
		return errors.New(fmt.Sprintf("claim store %s/%s bound time is nil", c.Namespace, c.Name))
	}
	if time.Since(c.Status.Store.BoundTime.Time) < propagationDelay {
		return recon.ErrReSync("target pod is not ready to accept traffic, delay", propagationDelay)
	}
	switch source.Labels[v1alpha1.CNPodPhaseLabel] {
	case v1alpha1.CNPodPhaseDraining:
		if err := r.reportProgress(ctx, source); err != nil {
			return err
		}
		return recon.ErrReSync("source pod is still draining, requeue", migrationResyncInterval)
	case v1alpha1.CNPodPhaseBound:
		// A previous release may already have rebound this name. Verify
		// ownership before the HAKeeper RPC, not just at Pod patch time.
		released, err := r.sourceReassigned(ctx, source)
		if err != nil {
			return err
		}
		if released {
			return r.completeMigration(ctx)
		}
		ctx.Log.Info("start draining source pod", "pod", source.Name)
		if err := r.reclaimCN(ctx, source); err != nil {
			return err
		}
		if err := r.reportProgress(ctx, source); err != nil {
			return err
		}
		return recon.ErrReSync("source pod start draining, requeue", migrationResyncInterval)
	case v1alpha1.CNPodPhaseTerminating, v1alpha1.CNPodPhaseIdle:
		return r.completeMigration(ctx)
	default:
		return errors.Errorf("unknown pod phase: %s", source.Labels[v1alpha1.CNPodPhaseLabel])
	}
}

func (r *Actor) reportProgress(ctx *recon.Context[*v1alpha1.CNClaim], source *corev1.Pod) error {
	c := ctx.Obj
	score, err := common.GetStoreScore(source)
	if err != nil {
		return err
	}
	if err := ctx.PatchStatus(c, func() error {
		c.Status.Migrate = &v1alpha1.MigrateStatus{
			Source: v1alpha1.Workload{
				Connections: score.SessionCount,
				Pipelines:   score.PipelineCount,
				Replicas:    score.ReplicaCount,
			},
		}
		return nil
	}); err != nil {
		return err
	}
	return nil
}

func (r *Actor) completeMigration(ctx *recon.Context[*v1alpha1.CNClaim]) error {
	c := ctx.Obj
	c.Status.Migrate = nil
	if err := ctx.UpdateStatus(c); err != nil {
		return errors.Wrap(err, 0)
	}
	c.Spec.SourcePod = nil
	if err := ctx.Update(c); err != nil {
		return errors.Wrap(err, 0)
	}
	return nil
}

func (r *Actor) sourceReassigned(ctx *recon.Context[*v1alpha1.CNClaim], source *corev1.Pod) (bool, error) {
	c := ctx.Obj
	reader := r.claimReader(ctx)
	claims := &v1alpha1.CNClaimList{}
	if err := reader.List(ctx, claims, client.InNamespace(c.Namespace)); err != nil {
		return false, err
	}
	current, transferred := false, false
	for i := range claims.Items {
		holder := &claims.Items[i]
		if holder.Name == c.Name {
			current = holder.UID == c.UID && holder.ResourceVersion == c.ResourceVersion && holder.DeletionTimestamp == nil &&
				holder.Spec.SourcePod != nil && holder.Spec.SourcePod.PodName == source.Name && holder.Spec.PodName != source.Name
			continue
		}
		if holder.Spec.PodName == source.Name {
			if transferred || holder.DeletionTimestamp != nil || source.Labels[v1alpha1.PodClaimedByLabel] != holder.Name {
				return false, errors.New("ambiguous migration source ownership")
			}
			transferred = true
		}
		if holder.Spec.SourcePod != nil && holder.Spec.SourcePod.PodName == source.Name {
			return false, errors.New("multiple migrations reference source")
		}
	}
	live := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(source), live); err != nil {
		return false, err
	}
	if !current || source.UID == "" || source.UID != live.UID || source.ResourceVersion != live.ResourceVersion || live.DeletionTimestamp != nil {
		return false, recon.ErrReSync("migration source changed", migrationResyncInterval)
	}
	if !transferred && live.Labels[v1alpha1.PodClaimedByLabel] != c.Name {
		return false, recon.ErrReSync("waiting for migration source owner", migrationResyncInterval)
	}
	return transferred, nil
}
