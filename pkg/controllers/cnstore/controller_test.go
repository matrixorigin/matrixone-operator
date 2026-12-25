// Copyright 2026 Matrix Origin
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cnstore

import (
	"testing"
	"time"

	reconfake "github.com/matrixorigin/controller-runtime/pkg/fake"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/matrixorigin/matrixone-operator/api/core/v1alpha1"
	"github.com/matrixorigin/matrixone-operator/pkg/controllers/common"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestAnnotationChangedExcludeStatsIgnoresControllerOwnedStats(t *testing.T) {
	tests := []struct {
		name string
		key  string
		want bool
	}{
		{name: "deletion cost", key: common.DeletionCostAnno, want: false},
		{name: "store connection", key: v1alpha1.StoreConnectionAnno, want: false},
		{name: "store score", key: v1alpha1.StoreScoreAnno, want: false},
		{name: "python worker status", key: v1alpha1.UDFWorkerStatusAnno, want: false},
		{name: "external annotation", key: "example.com/change", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}
			newPod := oldPod.DeepCopy()
			newPod.Annotations[tt.key] = "updated"
			got := (annotationChangedExcludeStats{}).Update(event.UpdateEvent{
				ObjectOld: oldPod,
				ObjectNew: newPod,
			})
			if got != tt.want {
				t.Fatalf("predicate result = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDeletingCNWithUnavailableLogSet(t *testing.T) {
	for _, tc := range []struct {
		name    string
		missing bool
		age     time.Duration
		wait    bool
	}{
		{"gone", true, time.Second, false}, {"retry", false, time.Second, true}, {"expired", false, 6 * time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := v1alpha1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			if err := corev1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			deleted := metav1.NewTime(time.Now().Add(-tc.age))
			cn := &v1alpha1.CNSet{ObjectMeta: metav1.ObjectMeta{Name: "cn", Namespace: "ns", DeletionTimestamp: &deleted, Finalizers: []string{"cleanup"}}}
			cn.Deps.LogSet = &v1alpha1.LogSet{ObjectMeta: metav1.ObjectMeta{Name: "ls", Namespace: "ns"}}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "ns", DeletionTimestamp: &deleted, Finalizers: []string{common.CNDrainingFinalizer, "keep"}, Labels: map[string]string{common.ComponentLabelKey: "CNSet", common.InstanceLabelKey: "cn"}}}
			b := reconfake.KubeClientBuilder().WithScheme(scheme).WithObjects(cn, pod)
			if !tc.missing {
				b.WithObjects(cn.Deps.LogSet)
			}
			ctx := reconfake.NewContext(pod, b.Build(), nil)
			err := (&Controller{}).OnDeleted(ctx)
			if (err != nil) != tc.wait || (len(pod.Finalizers) == 2) != tc.wait {
				t.Fatalf("err %v, finalizers %v", err, pod.Finalizers)
			}
		})
	}
}
