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
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/golang/mock/gomock"
	"github.com/matrixorigin/controller-runtime/pkg/fake"
	"github.com/matrixorigin/matrixone-operator/api/core/v1alpha1"
	"github.com/matrixorigin/matrixone-operator/pkg/utils"
	kruisev1alpha1 "github.com/openkruise/kruise-api/apps/v1alpha1"
	kruisev1 "github.com/openkruise/kruise-api/apps/v1beta1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	. "github.com/onsi/gomega"
)

func validPoolUDFWorkerPolicyForTest() *v1alpha1.UDFWorkerPolicy {
	return &v1alpha1.UDFWorkerPolicy{
		Enabled:  true,
		Topology: v1alpha1.UDFWorkerTopologyPaired,
		Launcher: v1alpha1.UDFWorkerLauncherPythonImage,
		Worker: v1alpha1.UDFWorkerSpec{
			Image: "registry.example/udf-worker@sha256:" + strings.Repeat("c", 64),
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
			}},
		},
		Client: v1alpha1.UDFClientConfig{AllowUnisolated: true},
	}
}

func TestBuildCNSetKeepsPoolLifecycleLabelsOutOfUserOverlay(t *testing.T) {
	p := &v1alpha1.CNPool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-a", Namespace: "ns"},
		Spec: v1alpha1.CNPoolSpec{
			Template: v1alpha1.CNSetSpec{
				PodSet:                 v1alpha1.PodSet{MainContainer: v1alpha1.MainContainer{Image: "matrixone@sha256:" + strings.Repeat("d", 64)}},
				ConfigThatChangeCNSpec: v1alpha1.ConfigThatChangeCNSpec{UDFWorker: validPoolUDFWorkerPolicyForTest()},
			},
		},
	}
	got, err := buildCNSet(p)
	if err != nil {
		t.Fatal(err)
	}
	if got.Labels[v1alpha1.PoolNameLabel] != p.Name {
		t.Fatalf("CNSet pool metadata label = %q, want %q", got.Labels[v1alpha1.PoolNameLabel], p.Name)
	}
	if got.Spec.Overlay != nil {
		if _, ok := got.Spec.Overlay.PodLabels[v1alpha1.CNPodPhaseLabel]; ok {
			t.Fatalf("CNSet overlay contains controller-owned phase label: %#v", got.Spec.Overlay.PodLabels)
		}
		if _, ok := got.Spec.Overlay.PodLabels[v1alpha1.PoolNameLabel]; ok {
			t.Fatalf("CNSet overlay contains controller-owned pool label: %#v", got.Spec.Overlay.PodLabels)
		}
	}
}

func Test_sortPodByDeletionOrder(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name  string
		pods  []*corev1.Pod
		order []string
	}{{
		name: "basic",
		pods: []*corev1.Pod{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "idle-new",
					Labels: map[string]string{
						v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseIdle,
					},
					CreationTimestamp: metav1.NewTime(now),
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "unknown",
					Labels: map[string]string{
						v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseUnknown,
					},
					CreationTimestamp: metav1.NewTime(now),
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "idle-old",
					Labels: map[string]string{
						v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseIdle,
					},
					CreationTimestamp: metav1.NewTime(now.Add(-time.Hour)),
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "terminating",
					Labels: map[string]string{
						v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseTerminating,
					},
					CreationTimestamp: metav1.NewTime(now),
				},
			},
		},
		order: []string{
			"terminating",
			"unknown",
			"idle-new",
			"idle-old",
		},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rand.Shuffle(len(tt.pods), func(i, j int) {
				tt.pods[i], tt.pods[j] = tt.pods[j], tt.pods[i]
			})
			sortPodByDeletionOrder(tt.pods)
			g := NewGomegaWithT(t)
			var res []string
			for _, po := range tt.pods {
				res = append(res, po.Name)
			}
			g.Expect(res).To(Equal(tt.order))
		})
	}
}

func testOwner(name, kind string) []metav1.OwnerReference {
	return []metav1.OwnerReference{{Kind: kind, Name: name, UID: types.UID(name + "-id"), Controller: utils.PtrTo(true)}}
}
func testClone(name string) *kruisev1alpha1.CloneSet {
	return &kruisev1alpha1.CloneSet{ObjectMeta: metav1.ObjectMeta{Name: name + "-cn", Namespace: "test", UID: types.UID(name + "-cn-id"), OwnerReferences: testOwner(name, "CNSet")}}
}
func Test_syncLegacySet(t *testing.T) {
	s := newScheme()
	tests := []struct {
		name   string
		cnSet  *v1alpha1.CNSet
		client client.Client
		expect func(g *WithT, cli client.Client, replicas int32, err error)
	}{
		{
			name: "comprehensive",
			cnSet: &v1alpha1.CNSet{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test", UID: "test-id", OwnerReferences: testOwner("pool", "CNPool"),
					Namespace: "test",
				},
				Status: v1alpha1.CNSetStatus{
					LabelSelector: "foo=bar",
				},
			},
			client: fake.KubeClientBuilder().WithScheme(s).WithObjects(testClone("test"),
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: "unused", OwnerReferences: testOwner("test-cn", "CloneSet"),
						Namespace: "test",
						Labels: map[string]string{
							v1alpha1.PoolNameLabel: "pool", "foo": "bar",
							v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseIdle,
						},
					},
				},
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: "used", OwnerReferences: testOwner("test-cn", "CloneSet"),
						Namespace: "test",
						Labels: map[string]string{
							v1alpha1.PoolNameLabel: "pool", "foo": "bar",
							v1alpha1.CNPodPhaseLabel:   v1alpha1.CNPodPhaseBound,
							v1alpha1.PodClaimedByLabel: "test-claim",
						},
					},
				},
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "deleted",
						Namespace: "test",
						Labels: map[string]string{
							v1alpha1.PoolNameLabel: "pool", "foo": "bar",
							v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseIdle,
						},
						DeletionTimestamp: utils.PtrTo(metav1.Now()),
						Finalizers:        []string{"mock"},
					},
				},
				&v1alpha1.CNClaim{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "test",
						Name:      "test-claim",
					},
					Spec: v1alpha1.CNClaimSpec{ClaimPodRef: v1alpha1.ClaimPodRef{PodName: "used"}}, Status: v1alpha1.CNClaimStatus{
						Phase: v1alpha1.CNClaimPhaseBound,
					},
				},
			).WithStatusSubresource(&v1alpha1.CNClaim{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "test",
					Name:      "test-claim",
				},
				Status: v1alpha1.CNClaimStatus{
					Phase: v1alpha1.CNClaimPhaseBound,
				},
			}).Build(),
			expect: func(g *WithT, cli client.Client, replicas int32, err error) {
				g.Expect(err).To(BeNil())
				g.Expect(replicas).To(Equal(int32(1)))
				cnClaim := &v1alpha1.CNClaim{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "test",
						Name:      "test-claim",
					},
				}
				g.Expect(cli.Get(context.TODO(), client.ObjectKeyFromObject(cnClaim), cnClaim)).To(Succeed())
				g.Expect(cnClaim.Status.Phase).To(Equal(v1alpha1.CNClaimPhaseOutdated))
				cnSet := &v1alpha1.CNSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
					},
				}
				g.Expect(cli.Get(context.TODO(), client.ObjectKeyFromObject(cnSet), cnSet)).To(Succeed())
				g.Expect(cnSet.Spec.PodsToDelete).To(ConsistOf("unused"))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			mockCtrl := gomock.NewController(t)
			eventEmitter := fake.NewMockEventEmitter(mockCtrl)
			ctx := fake.NewContext(&v1alpha1.CNPool{}, tt.client, eventEmitter)
			r := &Actor{
				Logger: logr.Discard(),
			}
			g.Expect(tt.client.Create(context.Background(), tt.cnSet)).To(Succeed())
			res, _, err := r.syncLegacySet(ctx, tt.cnSet, nil)
			tt.expect(g, tt.client, res, err)
		})
	}
}

func newScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))
	utilruntime.Must(kruisev1.AddToScheme(scheme))
	utilruntime.Must(kruisev1alpha1.AddToScheme(scheme))

	return scheme
}

func TestScaleInAlreadyTerminating(t *testing.T) {
	for _, tc := range []struct {
		name                                                                       string
		spec, idle, terminating, bound, pending, target, wantReplicas, wantDeletes int32
	}{
		{"starting not spare", 4, 2, 2, 0, 0, 2, 4, 0},
		{"deleting legacy", 1, 0, 0, 1, 1, 1, 3, 0},
		{"saturated", 1, 0, 0, 1, 0, 1, 1, 0},
		{"over cap", 3, 1, 0, 2, 0, 2, 2, 1},
		{"migrating", 2, 1, 0, 2, 1, 0, 3, 0},
		{"partial reconcile", 10, 5, 5, 0, 0, 2, 2, 8},
		{"already accounted", 5, 5, 5, 0, 0, 2, 2, 8},
		{"old spec after all marks", 10, 2, 8, 0, 0, 2, 2, 8},
		{"keep bound", 10, 5, 3, 2, 0, 2, 4, 6},
		{"pending pauses scale in", 10, 5, 5, 0, 1, 2, 5, 5},
		{"scale out", 2, 1, 1, 0, 0, 3, 3, 1},
		{"zero idle target", 5, 3, 2, 0, 0, 0, 0, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			pool := &v1alpha1.CNPool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "test", UID: "pool-id"}}
			pool.Kind = "CNPool"
			pool.Spec.Strategy.ScaleStrategy.MaxIdle = tc.target
			if tc.name == "over cap" || tc.name == "migrating" {
				pool.Spec.Strategy.ScaleStrategy.MaxPods = utils.PtrTo(int32(2))
			}
			if tc.name == "saturated" {
				pool.Spec.Strategy.ScaleStrategy.MaxPods = utils.PtrTo(int32(1))
			}
			set, err := buildCNSet(pool)
			g.Expect(err).NotTo(HaveOccurred())
			set.Spec.Replicas = tc.spec
			set.Status.LabelSelector = "set=current"
			set.UID = types.UID(set.Name + "-id")
			set.OwnerReferences = testOwner(pool.Name, "CNPool")
			objs := []client.Object{pool, set, testClone(set.Name)}
			if tc.name == "deleting legacy" {
				old := set.DeepCopy()
				old.Name = "previous"
				old.UID = "previous"
				old.Finalizers = []string{"waiting"}
				now := metav1.Now()
				old.DeletionTimestamp = &now
				objs = append(objs, old)
			}
			for phase, n := range map[string]int32{v1alpha1.CNPodPhaseIdle: tc.idle, v1alpha1.CNPodPhaseTerminating: tc.terminating, v1alpha1.CNPodPhaseBound: tc.bound} {
				for i := int32(0); i < n; i++ {
					pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pod-%d", len(objs)), Namespace: "test", Labels: map[string]string{"set": "current", v1alpha1.CNPodPhaseLabel: phase}}}
					if tc.name == "starting not spare" && phase == v1alpha1.CNPodPhaseTerminating {
						pod.Labels[v1alpha1.CNPodPhaseLabel] = v1alpha1.CNPodPhaseUnknown
					}
					pod.Labels[v1alpha1.PoolNameLabel] = pool.Name
					pod.OwnerReferences = testOwner(set.Name+"-cn", "CloneSet")
					objs = append(objs, pod)
				}
			}
			if tc.pending > 0 {
				claim := &v1alpha1.CNClaim{ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "test", Labels: map[string]string{v1alpha1.PoolNameLabel: pool.Name}}}
				claim.Status.Phase = v1alpha1.CNClaimPhasePending
				objs = append(objs, claim)
			}
			cli := fake.KubeClientBuilder().WithScheme(newScheme()).WithObjects(objs...).Build()
			ctx := fake.NewContext(pool, cli, nil)
			actor := &Actor{Logger: logr.Discard()}
			var previous []string
			for round := 0; round < 3; round++ {
				g.Expect(actor.Sync(ctx)).To(Succeed())
				current := &v1alpha1.CNSet{}
				g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(set), current)).To(Succeed())
				g.Expect(current.Spec.Replicas).To(Equal(tc.wantReplicas))
				g.Expect(current.Spec.PodsToDelete).To(HaveLen(int(tc.wantDeletes)))
				if round > 0 {
					g.Expect(current.Spec.PodsToDelete).To(ConsistOf(previous))
				}
				previous = current.Spec.PodsToDelete
			}
		})
	}
}

func TestScaleProtectsReferencedPods(t *testing.T) {
	for _, tc := range []string{"claim", "source", "missing-phase", "unknown", "foreign", "selector", "stale-owner"} {
		t.Run(tc, func(t *testing.T) {
			g := NewGomegaWithT(t)
			pool := &v1alpha1.CNPool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "test", UID: "pool-id"}}
			pool.Kind = "CNPool"
			set, err := buildCNSet(pool)
			g.Expect(err).NotTo(HaveOccurred())
			set.UID = types.UID(set.Name + "-id")
			set.OwnerReferences = testOwner(pool.Name, "CNPool")
			set.Spec.Replicas = 1
			set.Status.LabelSelector = "set in (current)"
			p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "test", OwnerReferences: testOwner(set.Name+"-cn", "CloneSet"), Labels: map[string]string{"set": "current", v1alpha1.PoolNameLabel: "pool", v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseTerminating}}}
			claim := &v1alpha1.CNClaim{ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "test"}}
			claim.Status.Phase = v1alpha1.CNClaimPhaseBound
			switch tc {
			case "claim":
				claim.Spec.PodName = p.Name
			case "source":
				claim.Spec.PodName = "target"
				claim.Spec.SourcePod = &v1alpha1.ClaimPodRef{PodName: p.Name}
			case "missing-phase":
				delete(p.Labels, v1alpha1.CNPodPhaseLabel)
			case "unknown":
				p.Labels[v1alpha1.CNPodPhaseLabel] = v1alpha1.CNPodPhaseUnknown
			case "foreign":
				p.Labels[v1alpha1.PoolNameLabel] = "different"
			case "selector":
				p.Labels["set"] = "different"
			case "stale-owner":
				p.OwnerReferences[0].UID = "other"
			}
			cli := fake.KubeClientBuilder().WithScheme(newScheme()).WithObjects(pool, set, testClone(set.Name), p, claim).Build()
			for i := 0; i < 2; i++ {
				err = (&Actor{Logger: logr.Discard()}).Sync(fake.NewContext(pool, cli, nil))
				if tc == "foreign" || tc == "stale-owner" {
					g.Expect(err).To(HaveOccurred())
				} else {
					g.Expect(err).NotTo(HaveOccurred())
				}
				got := &v1alpha1.CNSet{}
				g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(set), got)).To(Succeed())
				g.Expect(got.Spec.Replicas).To(Equal(int32(1)))
				g.Expect(got.Spec.PodsToDelete).To(BeEmpty())
			}
		})
	}
}

func TestMigrationSlot(t *testing.T) {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "source", Name: "old", Labels: map[string]string{v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseBound, v1alpha1.PodClaimedByLabel: "claim"}, Annotations: map[string]string{
		"matrixone.cloud/migration-slot": "source/id", "matrixone.cloud/next-instance-id": "id", "matrixone.cloud/migration-phase": "creating", "matrixone.cloud/migration-phase-updated-at": time.Now().Add(-time.Minute).Format(time.RFC3339)}}}
	claims := map[string]bool{"old": true}
	request := slotRequest(p, claims)
	if request != "source/id" || nextSlot(request, []string{"other/new", request}, nil) != request {
		t.Fatal("existing slot lost")
	}
	if nextSlot(request, []string{request}, map[string]bool{"id": true}) != "" {
		t.Fatal("held after target arrived")
	}
	p.Annotations["matrixone.cloud/migration-phase-updated-at"] = time.Now().Add(2 * time.Second).Format(time.RFC3339)
	if slotRequest(p, claims) != request {
		t.Fatal("small clock skew lost request")
	}
	p.Annotations["matrixone.cloud/migration-phase-updated-at"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
	if slotRequest(p, claims) != "" {
		t.Fatal("expired request accepted")
	}
}
func TestMigrationCapacityHandoff(t *testing.T) {
	g := NewGomegaWithT(t)
	pool := &v1alpha1.CNPool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "test", UID: "pool-id"}}
	pool.Kind = "CNPool"
	pool.Spec.Strategy.ScaleStrategy.MaxPods = utils.PtrTo(int32(3))
	set, err := buildCNSet(pool)
	g.Expect(err).NotTo(HaveOccurred())
	set.UID = types.UID(set.Name + "-id")
	set.OwnerReferences = testOwner(pool.Name, "CNPool")
	set.Spec.Replicas = 1
	set.Status.LabelSelector = "set=current"
	const slot = "matrixone.cloud/migration-slot"
	const instance = "apps.kruise.io/cloneset-instance-id"
	source := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "src", UID: "source", Namespace: "test", OwnerReferences: testOwner(set.Name+"-cn", "CloneSet"),
		Labels: map[string]string{"set": "current", instance: "old", v1alpha1.PoolNameLabel: "pool",
			v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseBound, v1alpha1.PodClaimedByLabel: "claim"},
		Annotations: map[string]string{slot: "source/new", "matrixone.cloud/next-instance-id": "new",
			"matrixone.cloud/migration-phase": "creating", "matrixone.cloud/migration-phase-updated-at": time.Now().Add(-time.Minute).Format(time.RFC3339)},
	}}
	claim := &v1alpha1.CNClaim{ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "test"}}
	claim.Status.Phase = v1alpha1.CNClaimPhaseBound
	claim.Spec.PodName, claim.Spec.PoolName = source.Name, pool.Name
	// A failed peer may linger indefinitely even after Kruise replaces it.
	// Its name must not block the next grant or be sent to PodsToDelete.
	failed := source.DeepCopy()
	failed.Name, failed.UID, failed.Status.Phase = "failed", "failed", corev1.PodFailed
	failed.Annotations = nil
	failed.Labels[instance] = "failed"
	failed.Labels[v1alpha1.CNPodPhaseLabel] = v1alpha1.CNPodPhaseIdle
	delete(failed.Labels, v1alpha1.PodClaimedByLabel)
	cli := fake.KubeClientBuilder().WithScheme(newScheme()).WithObjects(pool, set, testClone(set.Name), source, claim, failed).Build()
	syncPool := func(grant string) {
		t.Helper()
		err := (&Actor{Logger: logr.Discard()}).Sync(fake.NewContext(pool, cli, nil))
		if grant == "" {
			g.Expect(err).NotTo(HaveOccurred())
		} else {
			g.Expect(err).To(MatchError(ContainSubstring("recheck pool startup or migration slot")))
		}
		current := &v1alpha1.CNSet{}
		g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(set), current)).To(Succeed())
		g.Expect(current.Annotations[slot]).To(Equal(grant))
		g.Expect(current.Spec.Replicas).To(Equal(int32(2)))
		g.Expect(current.Spec.PodsToDelete).To(BeEmpty())
	}
	syncPool("source/new")
	pending := &v1alpha1.CNClaim{ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: "test"}}
	pending.Spec.PoolName = pool.Name
	pending.Status.Phase = v1alpha1.CNClaimPhasePending
	g.Expect(cli.Create(context.Background(), pending)).To(Succeed())
	syncPool("source/new")
	g.Expect(cli.Delete(context.Background(), pending)).To(Succeed())
	peer := source.DeepCopy()
	peer.Name = "peer"
	peer.UID = "peer"
	peer.ResourceVersion = ""
	peer.Annotations = nil
	delete(peer.Labels, v1alpha1.PodClaimedByLabel)
	peer.Labels[instance] = "peer"
	peer.Labels[v1alpha1.CNPodPhaseLabel] = v1alpha1.CNPodPhaseTerminating
	g.Expect(cli.Create(context.Background(), peer)).To(Succeed())
	syncPool("source/new")
	g.Expect(cli.Delete(context.Background(), peer)).To(Succeed())
	syncPool("source/new")
	// Changing the pool template while a grant is outstanding must not
	// revoke the slot before the migration target is created.
	legacy := &v1alpha1.CNSet{}
	g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(set), legacy)).To(Succeed())
	actor := &Actor{Logger: logr.Discard()}
	n, again, err := actor.syncLegacySet(fake.NewContext(pool, cli, nil), legacy, map[string]bool{"src": true})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(again).To(BeTrue())
	g.Expect(n).To(Equal(int32(2)))
	target := source.DeepCopy()
	target.Name, target.UID, target.Labels[instance] = "dest", "target", "new"
	target.Annotations = nil
	target.ResourceVersion = ""
	g.Expect(cli.Create(context.Background(), target)).To(Succeed())
	syncPool("source/new")
	cs := testClone(set.Name)
	g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(cs), cs)).To(Succeed())
	cs.Spec.Replicas = utils.PtrTo(int32(2))
	cs.Status.Replicas = 2
	cs.Status.ObservedGeneration = cs.Generation
	g.Expect(cli.Update(context.Background(), cs)).To(Succeed())
	syncPool("")
	syncPool("")
}

func TestRecheckLegacyStartup(t *testing.T) {
	g := NewGomegaWithT(t)
	pool := &v1alpha1.CNPool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "test", UID: "pool-id"}}
	pool.Kind = "CNPool"
	set, err := buildCNSet(pool)
	g.Expect(err).NotTo(HaveOccurred())
	set.Name, set.UID = "legacy", "legacy-id"
	set.OwnerReferences = testOwner(pool.Name, "CNPool")
	set.Spec.Replicas = 1
	set.Status.LabelSelector = "set=legacy"
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "boot", Namespace: "test", OwnerReferences: testOwner(set.Name+"-cn", "CloneSet"),
		CreationTimestamp: metav1.Now(), Labels: map[string]string{"set": "legacy", v1alpha1.PoolNameLabel: "pool", v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseUnknown},
	}}
	pod.Status.Phase = corev1.PodPending
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable"}}
	cli := fake.KubeClientBuilder().WithScheme(newScheme()).WithObjects(pool, set, testClone(set.Name), pod).Build()
	err = (&Actor{Logger: logr.Discard()}).Sync(fake.NewContext(pool, cli, nil))
	g.Expect(err).To(MatchError(ContainSubstring("recheck pool startup or migration slot")))
	current := &v1alpha1.CNSet{}
	g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(set), current)).To(Succeed())
	g.Expect(current.Spec.Replicas).To(Equal(int32(1)))
	g.Expect(current.Spec.PodsToDelete).To(BeEmpty())
}

func TestSlowAndStalledStartup(t *testing.T) {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.Now(), Labels: map[string]string{v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseUnknown}}}
	p.Status.Phase = corev1.PodPending
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}
	if stalledStartup(p) {
		t.Fatal("fresh pod reclaimed")
	}
	p.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	if !stalledStartup(p) {
		t.Fatal("stalled pull never reclaimed")
	}
	p.Status.Phase = corev1.PodRunning
	if stalledStartup(p) {
		t.Fatal("running pod reclaimed")
	}
}

func TestStalledContainerFailures(t *testing.T) {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Hour)), Labels: map[string]string{v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseUnknown}}}
	p.Status.Phase = corev1.PodRunning
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}
	if !stalledStartup(p) {
		t.Fatal("crashloop ignored")
	}
	p.Status.Phase = corev1.PodPending
	p.Status.InitContainerStatuses = p.Status.ContainerStatuses
	p.Status.ContainerStatuses = nil
	if !stalledStartup(p) {
		t.Fatal("init failure ignored")
	}
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.Now()}}
	if stalledStartup(p) {
		t.Fatal("recent transition")
	}
}
func TestPendingClaimSelectsPodLabels(t *testing.T) {
	pool := &v1alpha1.CNPool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "test"}}
	pool.Spec.PodLabels = map[string]string{"profile": "selected"}
	cl := &v1alpha1.CNClaim{ObjectMeta: metav1.ObjectMeta{Name: "cl", Namespace: "test"}}
	cl.Status.Phase = v1alpha1.CNClaimPhasePending
	cl.Spec.Selector = &metav1.LabelSelector{MatchLabels: pool.Spec.PodLabels}
	cli := fake.KubeClientBuilder().WithScheme(newScheme()).WithObjects(cl).Build()
	_, n, err := poolDemand(fake.NewContext(pool, cli, nil), pool)
	if err != nil || n != 1 {
		t.Fatal(n, err)
	}
}

func TestSlotAfterPeerLoss(t *testing.T) {
	g := NewGomegaWithT(t)
	set := &v1alpha1.CNSet{ObjectMeta: metav1.ObjectMeta{Name: "current", Namespace: "test", UID: "current-id", Annotations: map[string]string{"matrixone.cloud/migration-slot": "src/dst"}}}
	set.Spec.Replicas = 5
	cs := testClone(set.Name)
	cs.Spec.Replicas = utils.PtrTo(int32(5))
	cs.Generation = 2
	cs.Status.ObservedGeneration = 2
	cs.Status.Replicas = 4
	check := func(live int32, age time.Duration, hold bool) {
		cli := fake.KubeClientBuilder().WithScheme(newScheme()).WithObjects(cs).Build()
		for _, requested := range []bool{false, true} {
			got, err := holdSlot(fake.NewContext(set, cli, nil), set, requested, true, live, metav1.NewTime(time.Now().Add(-age)))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got).To(Equal(hold))
		}
	}
	check(4, time.Second, true)
	check(5, time.Hour, true)
	check(3, time.Hour, true)
	check(4, time.Minute, false)
	cs.Status.ObservedGeneration = 1
	check(4, time.Hour, true)
}

func TestReconcileSlotAfterSourceLoss(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		g := NewGomegaWithT(t)
		pool := &v1alpha1.CNPool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "test", UID: "pool-id"}}
		pool.Kind = "CNPool"
		pool.Spec.Strategy.ScaleStrategy.MaxPods = utils.PtrTo(int32(4))
		set, err := buildCNSet(pool)
		g.Expect(err).NotTo(HaveOccurred())
		set.UID = types.UID(set.Name + "-id")
		set.OwnerReferences = testOwner(pool.Name, "CNPool")
		const slot = "matrixone.cloud/migration-slot"
		set.Annotations = map[string]string{slot: "source/new"}
		set.Spec.Replicas = 2
		set.Status.LabelSelector = "set=current"
		cs := testClone(set.Name)
		cs.Spec.Replicas = utils.PtrTo(int32(2))
		cs.Status.Replicas = 1
		target := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: "new", Namespace: "test", UID: "target", OwnerReferences: testOwner(cs.Name, "CloneSet"),
			CreationTimestamp: metav1.NewTime(time.Now().Add(-2 * time.Minute)),
			Labels:            map[string]string{"set": "current", "apps.kruise.io/cloneset-instance-id": "new", v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseBound, v1alpha1.PoolNameLabel: "pool", v1alpha1.PodClaimedByLabel: "claim"},
		}}
		claim := &v1alpha1.CNClaim{ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "test"}}
		claim.Spec.PodName, claim.Spec.PoolName = target.Name, pool.Name
		claim.Status.Phase = v1alpha1.CNClaimPhaseBound
		pending := &v1alpha1.CNClaim{ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "test"}}
		pending.Spec.PoolName = pool.Name
		pending.Status.Phase = v1alpha1.CNClaimPhasePending
		objects := []client.Object{pool, set, cs, target, claim, pending}
		// Inactive peers still exist in the Pod cache. Kruise counts
		// neither and discards their names from PodsToDelete.
		for _, phase := range []corev1.PodPhase{corev1.PodFailed, corev1.PodSucceeded} {
			peer := target.DeepCopy()
			peer.Name = "peer-" + string(phase)
			peer.UID = types.UID(peer.Name)
			peer.Status.Phase = phase
			peer.Labels["apps.kruise.io/cloneset-instance-id"] = peer.Name
			peer.Labels[v1alpha1.CNPodPhaseLabel] = v1alpha1.CNPodPhaseIdle
			delete(peer.Labels, v1alpha1.PodClaimedByLabel)
			objects = append(objects, peer)
		}
		cli := fake.KubeClientBuilder().WithScheme(newScheme()).WithObjects(objects...).WithStatusSubresource(claim).Build()
		actor := &Actor{Logger: logr.Discard()}
		ctx := fake.NewContext(pool, cli, nil)
		if legacy {
			g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(set), set)).To(Succeed())
			_, _, err = actor.syncLegacySet(ctx, set, map[string]bool{"new": true})
		} else {
			err = actor.Sync(ctx)
		}
		g.Expect(err).NotTo(HaveOccurred())
		got := &v1alpha1.CNSet{}
		g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(set), got)).To(Succeed())
		g.Expect(got.Annotations[slot]).To(BeEmpty())
		g.Expect(got.Spec.PodsToDelete).To(BeEmpty())
		if legacy {
			g.Expect(got.Spec.Replicas).To(Equal(int32(1)))
		} else {
			g.Expect(got.Spec.Replicas).To(Equal(int32(2)))
		}
	}
}

func TestOrphanKeepsLegacyQuotaWithoutBlockingCurrent(t *testing.T) {
	g := NewGomegaWithT(t)
	pool := &v1alpha1.CNPool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "test", UID: "pool-id"}}
	pool.Kind = "CNPool"
	pool.Spec.Strategy.ScaleStrategy.MaxPods = utils.PtrTo(int32(2))
	current, err := buildCNSet(pool)
	g.Expect(err).NotTo(HaveOccurred())
	old := current.DeepCopy()
	old.Name = "previous"
	old.UID = "previous-id"
	old.OwnerReferences = testOwner(pool.Name, "CNPool")
	old.Status.LabelSelector = "set=old"
	old.Status.Replicas = 1
	old.Spec.Replicas = 1
	cs := testClone(old.Name)
	orphan := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "dst", UID: "dst", Namespace: "test", OwnerReferences: testOwner(cs.Name, "CloneSet"), Labels: map[string]string{"set": "old", v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseBound, v1alpha1.PodClaimedByLabel: "gone", v1alpha1.PoolNameLabel: pool.Name}}}
	pending := &v1alpha1.CNClaim{ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "test"}}
	pending.Spec.PoolName = pool.Name
	pending.Status.Phase = v1alpha1.CNClaimPhasePending
	pool.Spec.Strategy.ScaleStrategy.MaxIdle = 1
	cli := fake.KubeClientBuilder().WithScheme(newScheme()).WithObjects(pool, old, cs, orphan, pending).Build()
	ctx := fake.NewContext(pool, cli, nil)
	err = (&Actor{}).Sync(ctx)
	g.Expect(err).To(MatchError(ContainSubstring("recheck pool")))
	for _, set := range []*v1alpha1.CNSet{old, current} {
		g.Expect(ctx.Get(client.ObjectKeyFromObject(set), set)).To(Succeed())
		g.Expect(set.Spec.Replicas).To(Equal(int32(1)))
		g.Expect(set.Spec.PodsToDelete).To(BeEmpty())
	}
}

func TestUpgradePoolAtCapacity(t *testing.T) {
	p := &v1alpha1.CNPool{ObjectMeta: metav1.ObjectMeta{Name: "legacy", Namespace: "ns", UID: "pool-uid"}}
	p.Spec.Template.Image = "matrixone:1.2.0"
	p.Spec.Strategy.ScaleStrategy.MaxIdle = 2
	p.Spec.Strategy.ScaleStrategy.MaxPods = utils.PtrTo(int32(1))
	cs, err := buildCNSet(p)
	if err != nil {
		t.Fatal(err)
	}
	// Revision produced by the pre-UDF controller with this template.
	if cs.Name != "legacy-74c6dbdbd9" {
		t.Fatalf("unexpected upgrade rollout: %s", cs.Name)
	}
	delete(cs.Labels, v1alpha1.PoolNameLabel)
	cs.UID = types.UID(cs.Name + "-id")
	cs.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(p, v1alpha1.GroupVersion.WithKind("CNPool"))}
	cs.Spec.Overlay.PodLabels[v1alpha1.PoolNameLabel] = p.Name
	cs.Status.LabelSelector = "set=old"
	cs.Spec.Replicas = 2
	clone := testClone(cs.Name)
	clone.Namespace = p.Namespace
	pod := func(name, phase string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: p.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(clone, v1alpha1.GroupVersion.WithKind("CloneSet"))},
			Labels:          map[string]string{"set": "old", v1alpha1.PoolNameLabel: p.Name, v1alpha1.CNPodPhaseLabel: phase},
		}}
	}
	cli := fake.KubeClientBuilder().WithScheme(newScheme()).WithObjects(p, cs, clone, pod("healthy", v1alpha1.CNPodPhaseIdle), pod("old", v1alpha1.CNPodPhaseTerminating)).Build()
	ctx := fake.NewContext(p, cli, nil)
	if err := (&Actor{}).Sync(ctx); err != nil {
		t.Fatalf("reconcile pool at capacity: %v", err)
	}
	if err := cli.Get(ctx, client.ObjectKeyFromObject(cs), cs); err != nil {
		t.Fatal(err)
	}
	if cs.Labels[v1alpha1.PoolNameLabel] != p.Name || cs.Spec.Replicas != 1 || len(cs.Spec.PodsToDelete) != 1 || cs.Spec.PodsToDelete[0] != "old" {
		t.Fatalf("pool labels %v, replicas %d, deletions %v", cs.Labels, cs.Spec.Replicas, cs.Spec.PodsToDelete)
	}
}
