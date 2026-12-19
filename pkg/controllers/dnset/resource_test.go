// Copyright 2025-2026 Matrix Origin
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

package dnset

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/matrixorigin/matrixone-operator/api/core/v1alpha1"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func Test_buildDNSetConfigMap(t *testing.T) {
	type args struct {
		dn               *v1alpha1.DNSet
		ls               *v1alpha1.LogSet
		reservedOrdinals []int
	}
	tests := []struct {
		name       string
		args       args
		wantConfig string
		wantErr    bool
	}{
		{
			name: "default",
			args: args{
				dn: &v1alpha1.DNSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "test",
						Name:      "test",
					},
				},
				ls: &v1alpha1.LogSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "test",
						Name:      "test",
					},
					Spec: v1alpha1.LogSetSpec{SharedStorage: v1alpha1.SharedStorageProvider{
						FileSystem: &v1alpha1.FileSystemProvider{
							Path: "/test",
						},
					}},
					Status: v1alpha1.LogSetStatus{
						Discovery: &v1alpha1.LogSetDiscovery{
							Port:    6001,
							Address: "test",
						},
					},
				},
			},
			wantConfig: `data-dir = "/var/lib/matrixone/data"
service-type = "DN"

[dn]
listen-address = "0.0.0.0:41010"
port-base = 41010

[dn.LogtailServer]
listen-address = "0.0.0.0:32003"

[dn.lockservice]
listen-address = "0.0.0.0:6003"

[[fileservice]]
backend = "DISK"
data-dir = "/var/lib/matrixone/data"
name = "LOCAL"

[[fileservice]]
backend = "DISK"
data-dir = "/test"
name = "S3"

[[fileservice]]
backend = "DISK-ETL"
data-dir = "/test"
name = "ETL"

[fileservice.cache]
memory-capacity = "1B"

[hakeeper-client]
service-addresses = []
`,
		},
		{
			name: "overrideEngineType",
			args: args{
				dn: &v1alpha1.DNSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "test",
						Name:      "test",
					},
					Spec: v1alpha1.DNSetSpec{PodSet: v1alpha1.PodSet{
						Config: &v1alpha1.TomlConfig{MP: map[string]interface{}{
							"cn": map[string]interface{}{
								"Engine": map[string]interface{}{
									"type": "distributed-tae",
								},
							},
						}},
					}},
				},
				ls: &v1alpha1.LogSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "test",
						Name:      "test",
					},
					Spec: v1alpha1.LogSetSpec{SharedStorage: v1alpha1.SharedStorageProvider{
						FileSystem: &v1alpha1.FileSystemProvider{
							Path: "/test",
						},
					}},
					Status: v1alpha1.LogSetStatus{
						Discovery: &v1alpha1.LogSetDiscovery{
							Port:    6001,
							Address: "test",
						},
					},
				},
			},
			wantConfig: `data-dir = "/var/lib/matrixone/data"
service-type = "DN"

[cn]

[cn.Engine]
type = "distributed-tae"

[dn]
listen-address = "0.0.0.0:41010"
port-base = 41010

[dn.LogtailServer]
listen-address = "0.0.0.0:32003"

[dn.lockservice]
listen-address = "0.0.0.0:6003"

[[fileservice]]
backend = "DISK"
data-dir = "/var/lib/matrixone/data"
name = "LOCAL"

[[fileservice]]
backend = "DISK"
data-dir = "/test"
name = "S3"

[[fileservice]]
backend = "DISK-ETL"
data-dir = "/test"
name = "ETL"

[fileservice.cache]
memory-capacity = "1B"

[hakeeper-client]
service-addresses = []
`,
		},
		{
			name: "2.0",
			args: args{
				dn: &v1alpha1.DNSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "test",
						Name:      "test",
					},
					Spec: v1alpha1.DNSetSpec{
						PodSet: v1alpha1.PodSet{
							MainContainer: v1alpha1.MainContainer{
								Image: "test:v2.0.0",
							},
						},
					},
				},
				ls: &v1alpha1.LogSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "test",
						Name:      "test",
					},
					Spec: v1alpha1.LogSetSpec{SharedStorage: v1alpha1.SharedStorageProvider{
						FileSystem: &v1alpha1.FileSystemProvider{
							Path: "/test",
						},
					}},
					Status: v1alpha1.LogSetStatus{
						Discovery: &v1alpha1.LogSetDiscovery{
							Port:    6001,
							Address: "test",
						},
					},
				},
			},
			wantConfig: `data-dir = "/var/lib/matrixone/data"
service-type = "DN"

[dn]
listen-address = "0.0.0.0:41010"
port-base = 41010

[dn.LogtailServer]
listen-address = "0.0.0.0:32003"

[dn.lockservice]
listen-address = "0.0.0.0:6003"

[[fileservice]]
backend = "DISK"
data-dir = "/var/lib/matrixone/data"
name = "LOCAL"

[[fileservice]]
backend = "DISK"
data-dir = "/test"
name = "S3"

[[fileservice]]
backend = "DISK-ETL"
data-dir = "/test"
name = "ETL"

[fileservice.cache]
memory-capacity = "1B"

[hakeeper-client]
discovery-address = "test:6001"
`,
		},
		{
			// regression test for #596: reservedOrdinals must be threaded through to
			// HaKeeperSvcAddrs so that service-addresses skips the failed ordinal and
			// includes the newly created replacement pod.
			name: "1.x failover skips reserved ordinal",
			args: args{
				dn: &v1alpha1.DNSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "test",
						Name:      "test",
					},
				},
				ls: &v1alpha1.LogSet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "test",
						Name:      "test",
					},
					Spec: v1alpha1.LogSetSpec{
						PodSet: v1alpha1.PodSet{Replicas: 3},
						SharedStorage: v1alpha1.SharedStorageProvider{
							FileSystem: &v1alpha1.FileSystemProvider{
								Path: "/test",
							},
						},
					},
					Status: v1alpha1.LogSetStatus{
						Discovery: &v1alpha1.LogSetDiscovery{
							Port:    6001,
							Address: "test",
						},
					},
				},
				reservedOrdinals: []int{1},
			},
			wantConfig: `data-dir = "/var/lib/matrixone/data"
service-type = "DN"

[dn]
listen-address = "0.0.0.0:41010"
port-base = 41010

[dn.LogtailServer]
listen-address = "0.0.0.0:32003"

[dn.lockservice]
listen-address = "0.0.0.0:6003"

[[fileservice]]
backend = "DISK"
data-dir = "/var/lib/matrixone/data"
name = "LOCAL"

[[fileservice]]
backend = "DISK"
data-dir = "/test"
name = "S3"

[[fileservice]]
backend = "DISK-ETL"
data-dir = "/test"
name = "ETL"

[fileservice.cache]
memory-capacity = "1B"

[hakeeper-client]
service-addresses = ["test-log-0.test-log-headless.test.svc:32001", "test-log-2.test-log-headless.test.svc:32001", "test-log-3.test-log-headless.test.svc:32001"]
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			got, configSuffix, err := buildDNSetConfigMap(tt.args.dn, tt.args.ls, tt.args.reservedOrdinals)
			if (err != nil) != tt.wantErr {
				t.Errorf("buildDNSetConfigMap() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			configKey := "config.toml"
			if configSuffix != "" {
				configKey = "config.toml-" + configSuffix
			}

			g.Expect(got.Data[configKey]).NotTo(BeNil())
			g.Expect(cmp.Diff(tt.wantConfig, got.Data[configKey])).To(BeEmpty())
		})
	}
}

func TestBuildDNSetConfigMapPreservesUserFileServiceCache(t *testing.T) {
	g := NewGomegaWithT(t)
	userConfig := v1alpha1.NewTomlConfig(nil)
	g.Expect(userConfig.UnmarshalTOML([]byte(`
[[fileservice]]
name = "S3"

[fileservice.cache]
custom-key = "keep-me"
memory-capacity = "user-value"
`))).To(Succeed())

	memoryCacheSize := resource.MustParse("1Gi")
	dn := &v1alpha1.DNSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test",
			Name:      "test",
		},
		Spec: v1alpha1.DNSetSpec{
			PodSet: v1alpha1.PodSet{
				Config: userConfig,
			},
			SharedStorageCache: v1alpha1.SharedStorageCache{
				MemoryCacheSize: &memoryCacheSize,
			},
		},
	}
	ls := &v1alpha1.LogSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test",
			Name:      "test",
		},
		Spec: v1alpha1.LogSetSpec{
			SharedStorage: v1alpha1.SharedStorageProvider{
				S3: &v1alpha1.S3Provider{
					Path: "bucket/prefix",
				},
			},
		},
		Status: v1alpha1.LogSetStatus{
			Discovery: &v1alpha1.LogSetDiscovery{
				Port:    6001,
				Address: "test",
			},
		},
	}

	configMap, configSuffix, err := buildDNSetConfigMap(dn, ls, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(configSuffix).To(BeEmpty())
	config := configMap.Data["config.toml"]
	g.Expect(config).To(ContainSubstring(`custom-key = "keep-me"`))
	g.Expect(config).To(ContainSubstring(`memory-capacity = "1GiB"`))
	g.Expect(config).NotTo(ContainSubstring(`memory-capacity = "user-value"`))
}

func TestDNStartupDNS(t *testing.T) {
	var rendered bytes.Buffer
	if err := startScriptTpl.Execute(&rendered, model{ConfigAlias: "tn", ConfigFilePath: "/dev/null"}); err != nil {
		t.Fatal(err)
	}
	// Exercise the rendered entrypoint up to the service launch, using only
	// temporary files. Stub config editing, DNS and sleep on the test host.
	script, _, ok := strings.Cut(rendered.String(), "\nexec /mo-service ")
	if !ok {
		t.Fatal("missing service launch")
	}
	for _, tc := range []struct{ successAt, calls, code int }{
		{1, 1, 0}, {30, 30, 0}, {31, 31, 0}, {60, 60, 0}, {61, 60, 1},
	} {
		t.Run(fmt.Sprint(tc.successAt), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			const mock = `calls=0
sleeps=0
sed() { :; }
sleep() { sleeps=$((sleeps+1)); [ "$1" = 1 ]; }
nslookup() {
    calls=$((calls+1))
    [ "$1" = "tn-0.headless.test.svc" ] && [ "$calls" -eq "$sleeps" ] && [ "$calls" -eq "$success" ]
}
trap 'echo "$calls $sleeps" >&3' EXIT
exec 3>&1 >/dev/null
`
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", mock+script)
			cmd.Env = []string{
				"POD_NAME=tn-0", "HEADLESS_SERVICE_NAME=headless", "NAMESPACE=test",
				"TMPDIR=" + t.TempDir(), fmt.Sprintf("success=%d", tc.successAt),
			}
			out, err := cmd.Output()
			want := fmt.Sprintf("%d %d", tc.calls, tc.calls)
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.code || strings.TrimSpace(string(out)) != want {
				t.Fatalf("got counts %q, %v, want %d probes and sleeps with exit %d", out, err, tc.calls, tc.code)
			}
		})
	}
}
