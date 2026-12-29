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
	"context"
	stderrors "errors"
	"math/rand"
	"strings"
	"testing"
	"time"

	reconfake "github.com/matrixorigin/controller-runtime/pkg/fake"
	"github.com/matrixorigin/matrixone-operator/api/core/v1alpha1"
	"github.com/matrixorigin/matrixone-operator/pkg/controllers/common"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	. "github.com/onsi/gomega"
)

func newFakeClientBuilder(objs ...client.Object) *clientfake.ClientBuilder {
	scheme := runtime.NewScheme()
	_ = v1alpha1.SchemeBuilder.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	return clientfake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithIndex(&v1alpha1.CNClaim{}, claimPodNameField, indexClaimByPodName)
}

func newFakeClient(objs ...client.Object) client.Client {
	return newFakeClientBuilder(objs...).Build()
}

// fakeKubeClient adapts client.Client to recon.KubeClient for testing.
type fakeKubeClient struct {
	client.Client
}

func (f *fakeKubeClient) Create(obj client.Object, opts ...client.CreateOption) error {
	return f.Client.Create(context.TODO(), obj, opts...)
}
func (f *fakeKubeClient) CreateOwned(obj client.Object, opts ...client.CreateOption) error {
	return f.Client.Create(context.TODO(), obj, opts...)
}
func (f *fakeKubeClient) Get(objKey client.ObjectKey, obj client.Object) error {
	return f.Client.Get(context.TODO(), objKey, obj)
}
func (f *fakeKubeClient) Update(obj client.Object, opts ...client.UpdateOption) error {
	return f.Client.Update(context.TODO(), obj, opts...)
}
func (f *fakeKubeClient) UpdateStatus(obj client.Object, opts ...client.SubResourceUpdateOption) error {
	return f.Client.Status().Update(context.TODO(), obj, opts...)
}
func (f *fakeKubeClient) Delete(obj client.Object, opts ...client.DeleteOption) error {
	return f.Client.Delete(context.TODO(), obj, opts...)
}
func (f *fakeKubeClient) List(objList client.ObjectList, opts ...client.ListOption) error {
	return f.Client.List(context.TODO(), objList, opts...)
}
func (f *fakeKubeClient) Patch(_ client.Object, mutateFn func() error, _ ...client.PatchOption) error {
	return mutateFn()
}
func (f *fakeKubeClient) Exist(objKey client.ObjectKey, kind client.Object) (bool, error) {
	err := f.Client.Get(context.TODO(), objKey, kind)
	if err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return true, nil
}

func Test_podClaimedByOthers(t *testing.T) {
	tests := []struct {
		name         string
		claims       []client.Object
		podName      string
		excludeClaim string
		want         bool
	}{
		{
			name:         "no claims exist",
			claims:       nil,
			podName:      "pod-1",
			excludeClaim: "claim-a",
			want:         false,
		},
		{
			name: "pod only claimed by self",
			claims: []client.Object{
				&v1alpha1.CNClaim{
					ObjectMeta: metav1.ObjectMeta{Name: "claim-a", Namespace: "ns"},
					Spec:       v1alpha1.CNClaimSpec{ClaimPodRef: v1alpha1.ClaimPodRef{PodName: "pod-1"}},
				},
			},
			podName:      "pod-1",
			excludeClaim: "claim-a",
			want:         false,
		},
		{
			name: "pod claimed by another claim",
			claims: []client.Object{
				&v1alpha1.CNClaim{
					ObjectMeta: metav1.ObjectMeta{Name: "claim-a", Namespace: "ns"},
					Spec:       v1alpha1.CNClaimSpec{ClaimPodRef: v1alpha1.ClaimPodRef{PodName: "pod-1"}},
				},
				&v1alpha1.CNClaim{
					ObjectMeta: metav1.ObjectMeta{Name: "claim-b", Namespace: "ns"},
					Spec:       v1alpha1.CNClaimSpec{ClaimPodRef: v1alpha1.ClaimPodRef{PodName: "pod-1"}},
				},
			},
			podName:      "pod-1",
			excludeClaim: "claim-a",
			want:         true,
		},
		{
			name: "pod not claimed by anyone",
			claims: []client.Object{
				&v1alpha1.CNClaim{
					ObjectMeta: metav1.ObjectMeta{Name: "claim-a", Namespace: "ns"},
					Spec:       v1alpha1.CNClaimSpec{ClaimPodRef: v1alpha1.ClaimPodRef{PodName: "pod-2"}},
				},
			},
			podName:      "pod-1",
			excludeClaim: "claim-a",
			want:         false,
		},
		{
			name: "claim with empty podName is ignored",
			claims: []client.Object{
				&v1alpha1.CNClaim{
					ObjectMeta: metav1.ObjectMeta{Name: "claim-pending", Namespace: "ns"},
					Spec:       v1alpha1.CNClaimSpec{},
				},
			},
			podName:      "pod-1",
			excludeClaim: "claim-a",
			want:         false,
		},
		{
			name: "deleting claim is ignored",
			claims: []client.Object{
				&v1alpha1.CNClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "claim-deleting",
						Namespace:         "ns",
						DeletionTimestamp: &metav1.Time{Time: metav1.Now().Time},
						Finalizers:        []string{"test"},
					},
					Spec: v1alpha1.CNClaimSpec{ClaimPodRef: v1alpha1.ClaimPodRef{PodName: "pod-1"}},
				},
			},
			podName:      "pod-1",
			excludeClaim: "claim-a",
			want:         false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cli := newFakeClient(tt.claims...)
			got, err := podClaimedByOthers(&fakeKubeClient{cli}, "ns", tt.podName, tt.excludeClaim)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got).To(Equal(tt.want))
		})
	}
}

func Test_buildPodClaimIndex(t *testing.T) {
	g := NewGomegaWithT(t)
	now := metav1.Now()
	cli := newFakeClient(
		&v1alpha1.CNClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "self", Namespace: "ns"},
			Spec:       v1alpha1.CNClaimSpec{ClaimPodRef: v1alpha1.ClaimPodRef{PodName: "pod-1"}},
		},
		&v1alpha1.CNClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "ns"},
			Spec:       v1alpha1.CNClaimSpec{ClaimPodRef: v1alpha1.ClaimPodRef{PodName: "pod-2"}},
		},
		&v1alpha1.CNClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "deleting", Namespace: "ns",
				DeletionTimestamp: &now, Finalizers: []string{"test"}},
			Spec: v1alpha1.CNClaimSpec{ClaimPodRef: v1alpha1.ClaimPodRef{PodName: "pod-3"}},
		},
		&v1alpha1.CNClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "ns"},
			Spec:       v1alpha1.CNClaimSpec{},
		},
	)
	index, err := buildPodClaimIndex(&fakeKubeClient{cli}, "ns", "self")
	g.Expect(err).NotTo(HaveOccurred())
	// "self" excluded, "deleting" filtered, "pending" has no podName
	g.Expect(index).To(HaveLen(1))
	g.Expect(claimNames(index["pod-2"])).To(Equal([]string{"other"}))
}

func Test_Finalize_transfersLabelWhenPodClaimedByOther(t *testing.T) {
	g := NewGomegaWithT(t)
	now := metav1.Now()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-1",
			Namespace: "ns",
			Labels: map[string]string{
				v1alpha1.CNPodPhaseLabel:   v1alpha1.CNPodPhaseBound,
				v1alpha1.PodClaimedByLabel: "claim-a",
				v1alpha1.ClaimSetNameLabel: "claimset-a",
				v1alpha1.PodOwnerNameLabel: "owner-a",
				"source-only":              "old",
				"shared":                   "old",
			},
		},
	}
	claimA := &v1alpha1.CNClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "claim-a",
			Namespace:         "ns",
			DeletionTimestamp: &now,
			Finalizers:        []string{"test"},
			Labels: map[string]string{
				v1alpha1.ClaimSetNameLabel: "claimset-a",
			},
		},
		Spec: v1alpha1.CNClaimSpec{
			ClaimPodRef:         v1alpha1.ClaimPodRef{PodName: "pod-1"},
			OwnerName:           pointer.String("owner-a"),
			AdditionalPodLabels: map[string]string{"source-only": "old", "shared": "old"},
		},
	}
	claimB := &v1alpha1.CNClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "claim-b",
			Namespace: "ns",
			Labels: map[string]string{
				v1alpha1.ClaimSetNameLabel: "claimset-b",
			},
		},
		Spec: v1alpha1.CNClaimSpec{
			ClaimPodRef:         v1alpha1.ClaimPodRef{PodName: "pod-1"},
			OwnerName:           pointer.String("owner-b"),
			AdditionalPodLabels: map[string]string{"target-only": "new", "shared": "new"},
		},
		Status: v1alpha1.CNClaimStatus{Phase: v1alpha1.CNClaimPhaseBound},
	}

	cli := newFakeClient(pod, claimA, claimB)
	ctx := reconfake.NewContext(claimA, cli, nil)
	done, err := (&Actor{}).Finalize(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(done).To(BeFalse(), "ownership transfer must be confirmed by another reconciliation")

	updatedPod := &corev1.Pod{}
	g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(pod), updatedPod)).To(Succeed())
	g.Expect(updatedPod.Labels).To(HaveKeyWithValue(v1alpha1.PodClaimedByLabel, "claim-b"))
	g.Expect(updatedPod.Labels).To(HaveKeyWithValue(v1alpha1.CNPodPhaseLabel, v1alpha1.CNPodPhaseBound))
	g.Expect(updatedPod.Labels).To(HaveKeyWithValue(v1alpha1.ClaimSetNameLabel, "claimset-b"))
	g.Expect(updatedPod.Labels).To(HaveKeyWithValue(v1alpha1.PodOwnerNameLabel, "owner-b"))
	g.Expect(updatedPod.Labels).NotTo(HaveKey("source-only"))
	g.Expect(updatedPod.Labels).To(HaveKeyWithValue("target-only", "new"))
	g.Expect(updatedPod.Labels).To(HaveKeyWithValue("shared", "new"))

	done, err = (&Actor{}).Finalize(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(done).To(BeTrue())
}

func Test_transferPodOwnership_removesLabelsNotManagedByTarget(t *testing.T) {
	g := NewGomegaWithT(t)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "pod-1",
		Namespace: "ns",
		Labels: map[string]string{
			v1alpha1.CNPodPhaseLabel:   v1alpha1.CNPodPhaseBound,
			v1alpha1.PodClaimedByLabel: "claim-a",
			v1alpha1.ClaimSetNameLabel: "claimset-a",
			v1alpha1.PodOwnerNameLabel: "owner-a",
			"source-only":              "old",
		},
	}}
	from := &v1alpha1.CNClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-a", Namespace: "ns"},
		Spec: v1alpha1.CNClaimSpec{
			AdditionalPodLabels: map[string]string{"source-only": "old"},
		},
	}
	to := &v1alpha1.CNClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-b", Namespace: "ns"},
	}

	cli := newFakeClient(pod)
	storedPod := &corev1.Pod{}
	g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(pod), storedPod)).To(Succeed())
	ctx := reconfake.NewContext(from, cli, nil)
	g.Expect(transferPodOwnership(ctx, storedPod, from, to)).To(Succeed())

	updatedPod := &corev1.Pod{}
	g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(pod), updatedPod)).To(Succeed())
	g.Expect(updatedPod.Labels).To(HaveKeyWithValue(v1alpha1.PodClaimedByLabel, to.Name))
	g.Expect(updatedPod.Labels).NotTo(HaveKey(v1alpha1.ClaimSetNameLabel))
	g.Expect(updatedPod.Labels).NotTo(HaveKey(v1alpha1.PodOwnerNameLabel))
	g.Expect(updatedPod.Labels).NotTo(HaveKey("source-only"))
}

func Test_transferPodOwnership_rejectsPythonEnabledPod(t *testing.T) {
	storedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "python-cn",
			Namespace: "default",
			Labels: map[string]string{
				v1alpha1.UDFWorkerEnabledLabel: v1alpha1.UDFWorkerEnabledValue,
			},
		},
	}
	from := &v1alpha1.CNClaim{ObjectMeta: metav1.ObjectMeta{Name: "from", Namespace: "default"}}
	to := &v1alpha1.CNClaim{ObjectMeta: metav1.ObjectMeta{Name: "to", Namespace: "default"}}
	cli := newFakeClient(storedPod)
	if err := transferPodOwnership(&fakeKubeClient{cli}, storedPod, from, to); err == nil || !strings.Contains(err.Error(), "Python-enabled") {
		t.Fatalf("transferPodOwnership error = %v, want Python-enabled rejection", err)
	}
}

func TestIsUDFWorkerPod(t *testing.T) {
	if !isUDFWorkerPod(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
		v1alpha1.UDFWorkerEnabledLabel: v1alpha1.UDFWorkerEnabledValue,
	}}}) {
		t.Fatal("Python-enabled marker was not recognized")
	}
	if isUDFWorkerPod(&corev1.Pod{}) {
		t.Fatal("unmarked Pod was treated as Python-enabled")
	}
	if !isUDFWorkerPod(&corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: v1alpha1.ContainerUDFWorker}}}}) {
		t.Fatal("Worker container was not treated as Python-enabled after marker removal")
	}
}

func TestActorIsUDFWorkerPodFallsBackToCNSetPolicy(t *testing.T) {
	policy := &v1alpha1.UDFWorkerPolicy{Enabled: true}
	cn := &v1alpha1.CNSet{
		ObjectMeta: metav1.ObjectMeta{Name: "cn", Namespace: "ns"},
		Spec:       v1alpha1.CNSetSpec{ConfigThatChangeCNSpec: v1alpha1.ConfigThatChangeCNSpec{UDFWorker: policy}},
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "pod",
		Namespace: "ns",
		Labels: map[string]string{
			common.InstanceLabelKey: cn.Name,
		},
	}}
	claim := &v1alpha1.CNClaim{ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "ns"}}
	cli := newFakeClient(cn)
	ctx := reconfake.NewContext(claim, cli, nil)
	got, err := (&Actor{}).isUDFWorkerPod(ctx, pod)
	if err != nil {
		t.Fatal(err)
	}
	if !got {
		t.Fatal("CNSet policy should identify an unmarked Python-enabled Pod")
	}
}

func Test_Finalize_rejectsAmbiguousOwnershipTransfer(t *testing.T) {
	g := NewGomegaWithT(t)
	now := metav1.Now()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "pod-1",
		Namespace: "ns",
		Labels: map[string]string{
			v1alpha1.CNPodPhaseLabel:   v1alpha1.CNPodPhaseBound,
			v1alpha1.PodClaimedByLabel: "claim-a",
		},
	}}
	claimA := &v1alpha1.CNClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "claim-a",
			Namespace:         "ns",
			DeletionTimestamp: &now,
			Finalizers:        []string{"test"},
		},
		Spec: v1alpha1.CNClaimSpec{ClaimPodRef: v1alpha1.ClaimPodRef{PodName: pod.Name}},
	}
	claimB := &v1alpha1.CNClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-b", Namespace: "ns"},
		Spec:       v1alpha1.CNClaimSpec{ClaimPodRef: v1alpha1.ClaimPodRef{PodName: pod.Name}},
	}
	claimC := &v1alpha1.CNClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-c", Namespace: "ns"},
		Spec:       v1alpha1.CNClaimSpec{ClaimPodRef: v1alpha1.ClaimPodRef{PodName: pod.Name}},
	}

	cli := newFakeClient(pod, claimA, claimB, claimC)
	ctx := reconfake.NewContext(claimA, cli, nil)
	done, err := (&Actor{}).Finalize(ctx)
	g.Expect(done).To(BeFalse())
	g.Expect(err).To(MatchError(ContainSubstring("multiple CNClaims reference it: [claim-b claim-c]")))

	updatedPod := &corev1.Pod{}
	g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(pod), updatedPod)).To(Succeed())
	g.Expect(updatedPod.Labels).To(HaveKeyWithValue(v1alpha1.PodClaimedByLabel, claimA.Name))
}

func Test_Finalize_waitsForTargetClaimToBecomeReady(t *testing.T) {
	g := NewGomegaWithT(t)
	now := metav1.Now()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "pod-1",
		Namespace: "ns",
		Labels: map[string]string{
			v1alpha1.CNPodPhaseLabel:   v1alpha1.CNPodPhaseBound,
			v1alpha1.PodClaimedByLabel: "claim-a",
		},
	}}
	claimA := &v1alpha1.CNClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "claim-a",
			Namespace:         "ns",
			DeletionTimestamp: &now,
			Finalizers:        []string{"test"},
		},
		Spec: v1alpha1.CNClaimSpec{ClaimPodRef: v1alpha1.ClaimPodRef{PodName: pod.Name}},
	}
	claimB := &v1alpha1.CNClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-b", Namespace: "ns"},
		Spec:       v1alpha1.CNClaimSpec{ClaimPodRef: v1alpha1.ClaimPodRef{PodName: pod.Name}},
		Status:     v1alpha1.CNClaimStatus{Phase: v1alpha1.CNClaimPhasePending},
	}

	cli := newFakeClient(pod, claimA, claimB)
	ctx := reconfake.NewContext(claimA, cli, nil)
	done, err := (&Actor{}).Finalize(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(done).To(BeFalse())

	updatedPod := &corev1.Pod{}
	g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(pod), updatedPod)).To(Succeed())
	g.Expect(updatedPod.Labels).To(HaveKeyWithValue(v1alpha1.PodClaimedByLabel, claimA.Name))
}

func Test_Sync_clearsSpecOnPodNotFound(t *testing.T) {
	g := NewGomegaWithT(t)

	// Setup: claim references a pod that doesn't exist
	claim := &v1alpha1.CNClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "claim-lost",
			Namespace: "ns",
		},
		Spec: v1alpha1.CNClaimSpec{
			ClaimPodRef: v1alpha1.ClaimPodRef{
				PodName:  "pod-deleted",
				NodeName: "node-1",
			},
		},
		Status: v1alpha1.CNClaimStatus{
			Phase: v1alpha1.CNClaimPhaseBound,
		},
	}

	cli := newFakeClient(claim)
	storedClaim := &v1alpha1.CNClaim{}
	g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(claim), storedClaim)).To(Succeed())
	ctx := reconfake.NewContext(storedClaim, cli, nil)
	g.Expect((&Actor{}).Sync(ctx)).To(Succeed())

	updatedClaim := &v1alpha1.CNClaim{}
	g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(claim), updatedClaim)).To(Succeed())
	g.Expect(updatedClaim.Spec.PodName).To(BeEmpty())
	g.Expect(updatedClaim.Spec.NodeName).To(BeEmpty())
	g.Expect(ctx.Obj.Status.Phase).To(Equal(v1alpha1.CNClaimPhaseLost))
}

func Test_Observe_doesNotRebindLostClaim(t *testing.T) {
	g := NewGomegaWithT(t)
	claim := &v1alpha1.CNClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-lost", Namespace: "ns"},
		Status:     v1alpha1.CNClaimStatus{Phase: v1alpha1.CNClaimPhaseLost},
	}
	ctx := reconfake.NewContext(claim, newFakeClient(claim), nil)

	action, err := (&Actor{}).Observe(ctx)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(action).To(BeNil())
}

func Test_Sync_returnsPodGetError(t *testing.T) {
	g := NewGomegaWithT(t)
	getErr := stderrors.New("transient Pod read failure")
	claim := &v1alpha1.CNClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "ns"},
		Spec:       v1alpha1.CNClaimSpec{ClaimPodRef: v1alpha1.ClaimPodRef{PodName: "pod"}},
	}
	cli := newFakeClientBuilder(claim).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return getErr
		},
	}).Build()
	ctx := reconfake.NewContext(claim, cli, nil)

	err := (&Actor{}).Sync(ctx)
	g.Expect(err).To(MatchError(And(ContainSubstring("error get claimed Pod"), ContainSubstring(getErr.Error()))))
	g.Expect(claim.Spec.PodName).To(Equal("pod"))
}

func Test_migrate_returnsSourcePodGetError(t *testing.T) {
	g := NewGomegaWithT(t)
	getErr := stderrors.New("transient source Pod read failure")
	claim := &v1alpha1.CNClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "ns"},
		Spec: v1alpha1.CNClaimSpec{
			ClaimPodRef: v1alpha1.ClaimPodRef{PodName: "target"},
			SourcePod:   &v1alpha1.ClaimPodRef{PodName: "source"},
		},
	}
	cli := newFakeClientBuilder(claim).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return getErr
		},
	}).Build()
	ctx := reconfake.NewContext(claim, cli, nil)

	err := (&Actor{}).migrate(ctx)
	g.Expect(err).To(MatchError(And(ContainSubstring("error get source Pod"), ContainSubstring(getErr.Error()))))
}

func Test_watchPodChangeFn_enqueuesClaimBySpecPodName(t *testing.T) {
	g := NewGomegaWithT(t)

	// Setup: pod with NO claimed-by label, but a CNClaim references it via spec.podName
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-1",
			Namespace: "ns",
			Labels:    map[string]string{},
		},
	}
	claim := &v1alpha1.CNClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "claim-refs-pod",
			Namespace: "ns",
		},
		Spec: v1alpha1.CNClaimSpec{
			ClaimPodRef: v1alpha1.ClaimPodRef{PodName: "pod-1"},
		},
	}

	cli := newFakeClient(pod, claim)

	requests := requestsForPod(context.Background(), cli, pod)
	g.Expect(requests).To(HaveLen(1))
	g.Expect(requests[0].Name).To(Equal("claim-refs-pod"))

	// The label and field-index paths may identify the same claim; only enqueue it once.
	pod.Labels[v1alpha1.PodClaimedByLabel] = claim.Name
	requests = requestsForPod(context.Background(), cli, pod)
	g.Expect(requests).To(HaveLen(1))
	g.Expect(requests[0].Name).To(Equal("claim-refs-pod"))
}

func Test_containsRequest(t *testing.T) {
	g := NewGomegaWithT(t)
	reqs := []reconcile.Request{
		{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "claim-a"}},
		{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "claim-b"}},
	}
	g.Expect(containsRequest(reqs, reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: "ns", Name: "claim-a"},
	})).To(BeTrue())
	g.Expect(containsRequest(reqs, reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: "ns", Name: "claim-c"},
	})).To(BeFalse())
	g.Expect(containsRequest(nil, reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: "ns", Name: "claim-a"},
	})).To(BeFalse())
}

func Test_sortCNByPriority(t *testing.T) {
	tests := []struct {
		name  string
		c     *v1alpha1.CNClaim
		pods  []corev1.Pod
		order []string
	}{{
		name: "basic",
		c: &v1alpha1.CNClaim{
			Spec: v1alpha1.CNClaimSpec{
				OwnerName: pointer.String("set1"),
			},
		},
		pods: []corev1.Pod{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "not-claimed-but-older",
					Labels: map[string]string{
						v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseIdle,
					},
					CreationTimestamp: metav1.Unix(0, 0),
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "previously-claimed",
					Labels: map[string]string{
						v1alpha1.CNPodPhaseLabel:   v1alpha1.CNPodPhaseIdle,
						v1alpha1.PodLastOwnerLabel: "set1",
					},
					CreationTimestamp: metav1.Unix(10, 0),
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "previously-claimed-by-other-set",
					Labels: map[string]string{
						v1alpha1.CNPodPhaseLabel:   v1alpha1.CNPodPhaseIdle,
						v1alpha1.PodLastOwnerLabel: "set2",
					},
					CreationTimestamp: metav1.Unix(10, 0),
				},
			},
		},
		order: []string{
			"previously-claimed",
			"not-claimed-but-older",
			"previously-claimed-by-other-set",
		},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rand.Shuffle(len(tt.pods), func(i, j int) {
				tt.pods[i], tt.pods[j] = tt.pods[j], tt.pods[i]
			})
			sortCNByPriority(tt.c, tt.pods)
			g := NewGomegaWithT(t)
			var res []string
			for _, po := range tt.pods {
				res = append(res, po.Name)
			}
			g.Expect(res).To(Equal(tt.order))
		})
	}
}

func TestReturningSourceCannotBeRebound(t *testing.T) {
	for _, tc := range []string{"source", "marked", "released"} {
		t.Run(tc, func(t *testing.T) {
			g := NewGomegaWithT(t)
			old := &v1alpha1.CNClaim{ObjectMeta: metav1.ObjectMeta{Name: "old", Namespace: "test"}}
			old.Spec.PodName = "dst"
			c := &v1alpha1.CNClaim{ObjectMeta: metav1.ObjectMeta{Name: "fresh", Namespace: "test"}}
			c.Spec.PoolName = "pool"
			c.Spec.Selector = &metav1.LabelSelector{}
			p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "src", UID: "src", Namespace: "test", Labels: map[string]string{v1alpha1.PoolNameLabel: "pool", v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseIdle}}}
			if tc == "source" {
				old.Spec.SourcePod = &v1alpha1.ClaimPodRef{PodName: p.Name}
			}
			if tc == "marked" {
				p.Labels["matrixone.cloud/migration-requested"] = "y"
			}
			cli := newFakeClient(old, c, p)
			got, err := (&Actor{}).selectCN(reconfake.NewContext(c, cli, nil), nil)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got != nil).To(Equal(tc == "released"))
		})
	}
}
func TestReboundSourceIsNotDrainedByPreviousOwner(t *testing.T) {
	g := NewGomegaWithT(t)
	stamp := metav1.NewTime(time.Now().Add(-time.Hour))
	old := &v1alpha1.CNClaim{ObjectMeta: metav1.ObjectMeta{Name: "old", UID: "old", Namespace: "test"}}
	old.Spec.PodName = "dst"
	old.Spec.SourcePod = &v1alpha1.ClaimPodRef{PodName: "src"}
	old.Status.Store.BoundTime = &stamp
	fresh := &v1alpha1.CNClaim{ObjectMeta: metav1.ObjectMeta{Name: "fresh", UID: "fresh", Namespace: "test"}}
	fresh.Spec.PodName = "src"
	src := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "src", UID: "src", Namespace: "test", Labels: map[string]string{v1alpha1.PodClaimedByLabel: fresh.Name, v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseBound}}}
	cli := newFakeClientBuilder(old, fresh, src).WithStatusSubresource(old).Build()
	ctx := reconfake.NewContext(old, cli, nil)
	g.Expect(ctx.Get(client.ObjectKeyFromObject(old), old)).To(Succeed())
	g.Expect((&Actor{apiReader: cli}).migrate(ctx)).To(Succeed())
	g.Expect(ctx.Get(client.ObjectKeyFromObject(old), old)).To(Succeed())
	g.Expect(old.Spec.SourcePod).To(BeNil())
	g.Expect(ctx.Get(client.ObjectKeyFromObject(src), src)).To(Succeed())
	g.Expect(src.Labels[v1alpha1.PodClaimedByLabel]).To(Equal("fresh"))
	g.Expect(src.Labels[v1alpha1.CNPodPhaseLabel]).To(Equal(v1alpha1.CNPodPhaseBound))
}

func TestSourceDrainRequiresLiveOwnership(t *testing.T) {
	g := NewGomegaWithT(t)
	c := &v1alpha1.CNClaim{ObjectMeta: metav1.ObjectMeta{Name: "owner", UID: "owner", Namespace: "test"}}
	c.Spec.PodName = "dst"
	c.Spec.SourcePod = &v1alpha1.ClaimPodRef{PodName: "src"}
	src := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "src", UID: "src", Namespace: "test", Labels: map[string]string{v1alpha1.PodClaimedByLabel: c.Name, v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseBound}}}
	cli := newFakeClient(c, src)
	ctx := reconfake.NewContext(c, cli, nil)
	g.Expect(ctx.Get(client.ObjectKeyFromObject(c), c)).To(Succeed())
	g.Expect(ctx.Get(client.ObjectKeyFromObject(src), src)).To(Succeed())
	actor := &Actor{apiReader: cli}
	released, err := actor.sourceReassigned(ctx, src)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(released).To(BeFalse())
	stale := src.DeepCopy()
	src.Labels[v1alpha1.PodClaimedByLabel] = "other"
	g.Expect(ctx.Update(src)).To(Succeed())
	_, err = actor.sourceReassigned(ctx, stale)
	g.Expect(err).To(HaveOccurred())
	_, err = actor.sourceReassigned(ctx, src)
	g.Expect(err).To(HaveOccurred())
}

func TestPythonWorkerSourceReservations(t *testing.T) {
	for _, tc := range []string{"source", "marked", "released", "worker-not-ready"} {
		t.Run(tc, func(t *testing.T) {
			g := NewGomegaWithT(t)
			old := &v1alpha1.CNClaim{ObjectMeta: metav1.ObjectMeta{Name: "old", Namespace: "test"}}
			old.Spec.PodName = "dst"
			claim := &v1alpha1.CNClaim{ObjectMeta: metav1.ObjectMeta{Name: "fresh", Namespace: "test"}}
			claim.Spec.PoolName = "pool"
			claim.Spec.Selector = &metav1.LabelSelector{}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "src", UID: "src", Namespace: "test", Labels: map[string]string{
				v1alpha1.PoolNameLabel: "pool", v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseIdle,
				v1alpha1.UDFWorkerEnabledLabel: v1alpha1.UDFWorkerEnabledValue,
			}}}
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: v1alpha1.ContainerUDFWorker, Ready: tc != "worker-not-ready", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
			if tc == "source" {
				old.Spec.SourcePod = &v1alpha1.ClaimPodRef{PodName: pod.Name}
			}
			if tc == "marked" {
				pod.Labels["matrixone.cloud/migration-requested"] = "y"
			}
			cli := newFakeClient(old, claim, pod)
			got, err := (&Actor{}).selectCN(reconfake.NewContext(claim, cli, nil), nil)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got != nil).To(Equal(tc == "released"))
		})
	}
}

func TestNamedPythonPodBinding(t *testing.T) {
	claim := &v1alpha1.CNClaim{}
	claim.Name = "new"
	ctx := reconfake.NewContext(claim, newFakeClient(claim), nil)
	pod := &corev1.Pod{}
	pod.Labels = map[string]string{v1alpha1.UDFWorkerEnabledLabel: v1alpha1.UDFWorkerEnabledValue, v1alpha1.CNPodPhaseLabel: v1alpha1.CNPodPhaseIdle}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: v1alpha1.ContainerUDFWorker, Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	for _, tc := range []struct {
		name   string
		mutate func(*corev1.Pod)
		want   bool
	}{
		{"fresh", func(*corev1.Pod) {}, true},
		{"bound", func(p *corev1.Pod) { p.Labels[v1alpha1.PodClaimedByLabel] = "old" }, false},
		{"used", func(p *corev1.Pod) { p.Labels[v1alpha1.PodLastOwnerLabel] = "" }, false},
		{"reclaim", func(p *corev1.Pod) { p.Annotations = map[string]string{v1alpha1.DeleteOnReclaimAnno: "y"} }, false},
		{"draining", func(p *corev1.Pod) { p.Labels[v1alpha1.CNPodPhaseLabel] = v1alpha1.CNPodPhaseDraining }, false},
		{"starting", func(p *corev1.Pod) { p.Status.ContainerStatuses[0].Ready = false }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := pod.DeepCopy()
			tc.mutate(p)
			ok, err := (&Actor{}).canBind(ctx, p)
			if err != nil || ok != tc.want {
				t.Fatalf("canBind=%t, err=%v", ok, err)
			}
		})
	}
}
