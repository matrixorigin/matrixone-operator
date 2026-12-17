// Copyright 2026 Matrix Origin
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package webhook

import (
	"context"
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/matrixorigin/matrixone-operator/api/core/v1alpha1"
)

func TestLegacyPodSetVersionValidation(t *testing.T) {
	ctx := context.Background()
	legacy := v1alpha1.PodSet{
		Replicas:      2,
		MainContainer: v1alpha1.MainContainer{Image: "example.invalid/matrixone:build-abcdef"},
	}
	logSet := v1alpha1.LogSetRef{ExternalLogSet: &v1alpha1.ExternalLogSet{HAKeeperEndpoint: "log:32001"}}

	for _, kind := range []struct {
		name      string
		validator webhook.CustomValidator
		object    func(v1alpha1.PodSet) client.Object
	}{
		{"CNSet", &cnSetValidator{}, func(spec v1alpha1.PodSet) client.Object {
			return &v1alpha1.CNSet{
				Spec: v1alpha1.CNSetSpec{PodSet: spec},
				Deps: v1alpha1.CNSetDeps{LogSetRef: logSet},
			}
		}},
		{"DNSet", &dnSetValidator{}, func(spec v1alpha1.PodSet) client.Object {
			return &v1alpha1.DNSet{
				Spec: v1alpha1.DNSetSpec{PodSet: spec},
				Deps: v1alpha1.DNSetDeps{LogSetRef: logSet},
			}
		}},
		{"WebUI", &webUIValidator{}, func(spec v1alpha1.PodSet) client.Object {
			return &v1alpha1.WebUI{Spec: v1alpha1.WebUISpec{PodSet: spec}}
		}},
	} {
		t.Run(kind.name, func(t *testing.T) {
			t.Run("new object requires a version", func(t *testing.T) {
				_, err := kind.validator.ValidateCreate(ctx, kind.object(legacy))
				assertPodSetValidationField(t, err, "spec.semanticVersion")
			})

			t.Run("legacy object can remove finalizer", func(t *testing.T) {
				old := kind.object(legacy)
				old.SetFinalizers([]string{"example.invalid/controller"})
				now := kind.object(legacy)
				_, err := kind.validator.ValidateUpdate(ctx, old, now)
				assertPodSetValidationField(t, err, "")
			})

			t.Run("reject removing the only valid version", func(t *testing.T) {
				old := legacy
				old.SemanticVersion = pointer.String("4.2.0")
				_, err := kind.validator.ValidateUpdate(ctx, kind.object(old), kind.object(legacy))
				assertPodSetValidationField(t, err, "spec.semanticVersion")
			})

			for _, tc := range []struct {
				name  string
				edit  func(*v1alpha1.PodSet)
				field string
			}{
				{"scale legacy object", func(s *v1alpha1.PodSet) { s.Replicas++ }, ""},
				{"reject new unversioned image", func(s *v1alpha1.PodSet) {
					s.Image = "example.invalid/matrixone:build-new"
				}, "spec.semanticVersion"},
				{"reject invalid version override", func(s *v1alpha1.PodSet) {
					s.SemanticVersion = pointer.String("invalid")
				}, "spec.semanticVersion"},
				{"accept explicit version", func(s *v1alpha1.PodSet) {
					s.SemanticVersion = pointer.String("4.2.0")
				}, ""},
				{"accept semantic image tag", func(s *v1alpha1.PodSet) {
					s.Image = "example.invalid/matrixone:4.2.0"
				}, ""},
				{"keep other validation", func(s *v1alpha1.PodSet) {
					s.ClusterDomain = "invalid domain"
				}, "spec.clusterDomain"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					now := legacy
					tc.edit(&now)
					_, err := kind.validator.ValidateUpdate(ctx, kind.object(legacy), kind.object(now))
					assertPodSetValidationField(t, err, tc.field)
				})
			}
		})
	}
}

func assertPodSetValidationField(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" {
		if err != nil {
			t.Fatalf("unexpected validation error: %v", err)
		}
		return
	}
	var status *apierrors.StatusError
	if !errors.As(err, &status) || status.ErrStatus.Details == nil {
		t.Fatalf("expected validation error for %s, got %v", want, err)
	}
	for _, cause := range status.ErrStatus.Details.Causes {
		if cause.Field == want {
			return
		}
	}
	t.Fatalf("expected validation error for %s, got %v", want, err)
}

func TestMatrixOneClusterPodSetVersionValidation(t *testing.T) {
	ctx := context.Background()
	validator := &matrixOneClusterValidator{
		cn: &cnSetValidator{}, dn: &dnSetValidator{}, logService: &logSetValidator{},
	}
	cluster := &v1alpha1.MatrixOneCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mo"},
		Spec: v1alpha1.MatrixOneClusterSpec{
			ImageRepository: "example.invalid/matrixone",
			Version:         "4.2.9",
			TN:              &v1alpha1.DNSetSpec{},
			TP:              &v1alpha1.CNSetSpec{},
			LogService: v1alpha1.LogSetSpec{
				Volume: v1alpha1.Volume{Size: resource.MustParse("10Gi")},
				SharedStorage: v1alpha1.SharedStorageProvider{
					FileSystem: &v1alpha1.FileSystemProvider{Path: "/data"},
				},
			},
		},
	}
	(&logSetDefaulter{}).DefaultSpec(&cluster.Spec.LogService)
	legacy := cluster.DeepCopy()
	legacy.Spec.Version = "commit-abcdef"

	t.Run("legacy create warns before reconciliation", func(t *testing.T) {
		warnings, err := validator.ValidateCreate(ctx, legacy)
		assertPodSetValidationField(t, err, "")
		if !strings.Contains(strings.Join(warnings, "\n"), "spec.tp.semanticVersion") {
			t.Fatalf("expected a warning for the effective TP version, got %v", warnings)
		}
	})
	for _, tc := range []struct {
		name  string
		old   *v1alpha1.MatrixOneCluster
		edit  func(*v1alpha1.MatrixOneClusterSpec)
		field string
	}{
		{"reject commit tag inherited from cluster", cluster, func(s *v1alpha1.MatrixOneClusterSpec) {
			s.Version = "commit-fedcba"
		}, "spec.tp.semanticVersion"},
		{"reject invalid TN image override", cluster, func(s *v1alpha1.MatrixOneClusterSpec) {
			s.TN.Image = "example.invalid/matrixone:commit-fedcba"
		}, "spec.tn.semanticVersion"},
		{"accept commit tag with global version", cluster, func(s *v1alpha1.MatrixOneClusterSpec) {
			s.Version = "commit-fedcba"
			s.SemanticVersion = pointer.String("4.2.9")
		}, ""},
		{"reject invalid component override despite global version", cluster, func(s *v1alpha1.MatrixOneClusterSpec) {
			s.SemanticVersion = pointer.String("4.2.9")
			s.TP.SemanticVersion = pointer.String("unknown")
		}, "spec.tp.semanticVersion"},
		{"accept unrelated legacy update", legacy, func(s *v1alpha1.MatrixOneClusterSpec) {
			s.TP.Replicas++
		}, ""},
		{"reject invalid version of a new CN group", legacy, func(s *v1alpha1.MatrixOneClusterSpec) {
			s.CNGroups = []v1alpha1.CNGroup{{Name: "analytics"}}
		}, "spec.cnGroups[0].semanticVersion"},
		{"allow the same legacy CN to move from TP to a group", legacy, func(s *v1alpha1.MatrixOneClusterSpec) {
			s.CNGroups = []v1alpha1.CNGroup{{Name: "tp", CNSetSpec: *s.TP}}
			s.TP = nil
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated := tc.old.DeepCopy()
			tc.edit(&updated.Spec)
			_, err := validator.ValidateUpdate(ctx, tc.old, updated)
			assertPodSetValidationField(t, err, tc.field)
		})
	}
}
