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

package webhook

import (
	"context"
	"crypto/tls"
	"fmt"
	"math/rand"
	"net"
	"path/filepath"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	admissionv1beta1 "k8s.io/api/admission/v1beta1"
	corev1 "k8s.io/api/core/v1"

	"github.com/matrixorigin/matrixone-operator/api/core/v1alpha1"

	//+kubebuilder:scaffold:imports
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

var k8sClient client.Client
var testEnv *envtest.Environment
var testEnvStarted bool
var ctx context.Context
var cancel context.CancelFunc

func TestAPIs(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "Webhook Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	ctx, cancel = context.WithCancel(context.TODO())

	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "deploy", "crds")},
		ErrorIfCRDPathMissing: false,
		WebhookInstallOptions: envtest.WebhookInstallOptions{
			Paths: []string{filepath.Join("..", "..", "deploy", "webhook")},
		},
	}

	cfg, err := testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())
	testEnvStarted = true

	scheme := runtime.NewScheme()

	By("should register schemes successfully")
	err = v1alpha1.AddToScheme(scheme)
	Expect(err).NotTo(HaveOccurred())
	err = admissionv1beta1.AddToScheme(scheme)
	Expect(err).NotTo(HaveOccurred())
	err = corev1.AddToScheme(scheme)
	Expect(err).NotTo(HaveOccurred())

	//+kubebuilder:scaffold:scheme

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())

	// start webhook server using Manager
	webhookInstallOptions := &testEnv.WebhookInstallOptions
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:             scheme,
		Host:               webhookInstallOptions.LocalServingHost,
		Port:               webhookInstallOptions.LocalServingPort,
		CertDir:            webhookInstallOptions.LocalServingCertDir,
		LeaderElection:     false,
		MetricsBindAddress: "0",
	})
	Expect(err).NotTo(HaveOccurred())
	Expect(RegisterWebhooks(mgr)).To(Succeed())

	go func() {
		err = mgr.Start(ctx)
		if err != nil {
			Expect(err).NotTo(HaveOccurred())
		}
	}()

	// wait for the webhook server to get ready
	dialer := &net.Dialer{Timeout: time.Second}
	addrPort := fmt.Sprintf("%s:%d", webhookInstallOptions.LocalServingHost, webhookInstallOptions.LocalServingPort)
	Eventually(func() error {
		// integration test codes
		/* #nosec */
		conn, err := tls.DialWithDialer(dialer, "tcp", addrPort, &tls.Config{InsecureSkipVerify: true})
		if err != nil {
			return err
		}
		conn.Close()
		return nil
	}).Should(Succeed())
})

var _ = AfterSuite(func() {
	if cancel != nil {
		cancel()
	}
	By("tearing down the test environment")
	if testEnv == nil || !testEnvStarted {
		return
	}
	err := testEnv.Stop()
	Expect(err).NotTo(HaveOccurred())
})

const charset = "abcdefghijklmnopqrstuvwxyz"

func randomStringWithCharset(length int, charset string) string {
	var seededRand = rand.New(rand.NewSource(time.Now().UnixNano()))
	b := make([]byte, length)
	for i := range b {
		b[i] = charset[seededRand.Intn(len(charset))]
	}
	return string(b)
}

// RandomString generates a random string from a subset of characters
func randomString(length int) string {
	return randomStringWithCharset(length, charset)
}

var _ = Describe("CNPool upgrade", func() {
	It("preserves a legacy template and defaults only the enabled worker", func() {
		pool := &v1alpha1.CNPool{}
		pool.Namespace = "default"
		pool.GenerateName = "legacy-"
		pool.Spec.Template.Image = "matrixone:1.2.0"
		pool.Spec.Template.SemanticVersion = ptrString("1.2.0")
		pool.Spec.Template.Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi")}
		pool.Spec.Deps.ExternalLogSet = &v1alpha1.ExternalLogSet{HAKeeperEndpoint: "log:32001"}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		defer func() { Expect(k8sClient.Delete(ctx, pool)).To(Succeed()) }()
		Expect(pool.Spec.Template.Overlay).To(BeNil())
		before := pool.Spec.Template.DeepCopy()
		pool.Annotations = map[string]string{"upgrade": "true"}
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		Expect(pool.Spec.Template).To(Equal(*before))
		pool.Spec.Template.UDFWorker = webhookTestPolicy()
		pool.Spec.Template.UDFWorker.Worker.Port = 0
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		Expect(int(pool.Spec.Template.UDFWorker.Worker.Port)).To(Equal(int(v1alpha1.ContainerUDFWorkerDefaultPort)))
		pool.Spec.Template.UDFWorker.Worker.Image = "invalid"
		Expect(k8sClient.Update(ctx, pool)).To(MatchError(ContainSubstring("spec.template.udfWorker.worker.image")))
	})
})
