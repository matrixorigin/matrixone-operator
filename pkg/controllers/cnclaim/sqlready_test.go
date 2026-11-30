// Copyright 2026 Matrix Origin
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
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	reconfake "github.com/matrixorigin/controller-runtime/pkg/fake"
	recon "github.com/matrixorigin/controller-runtime/pkg/reconciler"
	"github.com/matrixorigin/matrixone-operator/api/core/v1alpha1"
	"github.com/openkruise/kruise-api/apps/pub"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	. "github.com/onsi/gomega"
)

func listenLocal(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func Test_probeMySQLHandshake(t *testing.T) {
	greeting := []byte{0x4a, 0x00, 0x00, 0x00, mysqlProtocolV10, '8', '.', '0'}
	serve := func(l net.Listener, payload []byte) {
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				_, _ = c.Write(payload)
				_ = c.Close()
			}
		}()
	}

	t.Run("accepts MySQL v10 greeting", func(t *testing.T) {
		l := listenLocal(t)
		serve(l, greeting)
		NewGomegaWithT(t).Expect(probeMySQLHandshake(context.Background(), l.Addr().String())).To(Succeed())
	})

	t.Run("rejects non-greeting packet", func(t *testing.T) {
		l := listenLocal(t)
		serve(l, []byte{0x10, 0x00, 0x00, 0x00, 0xff, 0x00})
		NewGomegaWithT(t).Expect(probeMySQLHandshake(context.Background(), l.Addr().String())).NotTo(Succeed())
	})

	t.Run("listening but not accepting is not ready", func(t *testing.T) {
		// the kernel completes the TCP handshake from the backlog, but no greeting is ever sent
		l := listenLocal(t)
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		NewGomegaWithT(t).Expect(probeMySQLHandshake(ctx, l.Addr().String())).NotTo(Succeed())
	})

	t.Run("connection refused", func(t *testing.T) {
		l := listenLocal(t)
		addr := l.Addr().String()
		_ = l.Close()
		NewGomegaWithT(t).Expect(probeMySQLHandshake(context.Background(), addr)).NotTo(Succeed())
	})
}

func Test_checkSQLReady(t *testing.T) {
	g := NewGomegaWithT(t)
	_, pod := boundClaimAndPod(time.Now(), time.Now())
	addrs := make(chan string, 1)
	r := &Actor{apiReader: newFakeClient(pod), sqlProbe: func(_ context.Context, addr string) error {
		addrs <- addr
		return nil
	}}
	key, err := probeKeyForPod(pod)
	g.Expect(err).NotTo(HaveOccurred())
	check := func() error { return r.checkSQLReady(context.Background(), pod, key) }
	g.Expect(check()).To(MatchError(errSQLNotReady))
	g.Eventually(addrs).Should(Receive(Equal("10.0.0.7:6001")))
	g.Eventually(check).Should(Succeed())
}

func Test_checkSQLReadyRejectsStalePodSnapshot(t *testing.T) {
	_, cached := boundClaimAndPod(time.Now(), time.Now())
	for _, tc := range []struct {
		name    string
		replace func(*corev1.Pod)
	}{
		{"container restart", func(p *corev1.Pod) { p.Status.ContainerStatuses[0].ContainerID = "containerd://new" }},
		{"pod recreation", func(p *corev1.Pod) { p.UID = "new-uid" }},
		{"address change", func(p *corev1.Pod) { p.Status.PodIP = "10.0.0.8" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			live := cached.DeepCopy()
			tc.replace(live)
			r := &Actor{apiReader: newFakeClient(live)}
			key, err := probeKeyForPod(cached)
			g.Expect(err).NotTo(HaveOccurred())
			// An old instance greeted before the kubelet reported the change.
			r.sqlProber().results[key] = sqlProbeResult{done: time.Now()}
			g.Expect(r.checkSQLReady(context.Background(), cached, key)).To(MatchError(errSQLNotReady))
		})
	}
}

// blockingProbe returns a probe that blocks until release is closed, and counts its starts.
func blockingProbe(release <-chan struct{}, err error) (sqlReadyProbe, *atomic.Int32) {
	var started atomic.Int32
	return func(context.Context, string) error {
		started.Add(1)
		<-release
		return err
	}, &started
}

func Test_asyncSQLProber_doesNotBlockAndDedupes(t *testing.T) {
	g := NewGomegaWithT(t)
	release := make(chan struct{})
	defer close(release)
	probe, started := blockingProbe(release, nil)
	p := newAsyncSQLProber(probe, 2, time.Minute)
	key := sqlProbeKey{uid: "a", addr: "a:6001"}

	begin := time.Now()
	g.Expect(p.check(key)).To(MatchError(errSQLNotReady))
	g.Expect(p.check(key)).To(MatchError(ContainSubstring("in progress")))
	g.Expect(time.Since(begin)).To(BeNumerically("<", time.Second))
	g.Eventually(started.Load).Should(BeEquivalentTo(1))
	g.Consistently(started.Load, 100*time.Millisecond).Should(BeEquivalentTo(1))
}

func Test_asyncSQLProber_boundsConcurrency(t *testing.T) {
	g := NewGomegaWithT(t)
	release := make(chan struct{})
	defer close(release)
	probe, started := blockingProbe(release, nil)
	p := newAsyncSQLProber(probe, 1, time.Minute)

	g.Expect(p.check(sqlProbeKey{uid: "a"})).To(MatchError(errSQLNotReady))
	g.Eventually(started.Load).Should(BeEquivalentTo(1))
	g.Expect(p.check(sqlProbeKey{uid: "b"})).To(MatchError(ContainSubstring("too many probes")))
	g.Consistently(started.Load, 100*time.Millisecond).Should(BeEquivalentTo(1))
}

func Test_asyncSQLProber_results(t *testing.T) {
	t.Run("success is consumed once", func(t *testing.T) {
		g := NewGomegaWithT(t)
		release := make(chan struct{})
		probe, started := blockingProbe(release, nil)
		p := newAsyncSQLProber(probe, 1, time.Minute)
		key := sqlProbeKey{uid: "a"}
		g.Expect(p.check(key)).To(MatchError(errSQLNotReady))
		close(release)
		g.Eventually(func() error { return p.check(key) }).Should(Succeed())
		g.Expect(p.check(key)).To(MatchError(ContainSubstring("probe started")))
		g.Eventually(started.Load).Should(BeEquivalentTo(2))
	})

	t.Run("failure keeps the cause and immediately retries", func(t *testing.T) {
		g := NewGomegaWithT(t)
		release := make(chan struct{})
		close(release)
		probe, started := blockingProbe(release, stderrors.New("handshake timeout"))
		p := newAsyncSQLProber(probe, 1, time.Minute)
		key := sqlProbeKey{uid: "a"}
		g.Expect(p.check(key)).To(MatchError(errSQLNotReady))
		g.Eventually(func() int {
			p.mu.Lock()
			defer p.mu.Unlock()
			return len(p.results)
		}).Should(Equal(1))
		err := p.check(key)
		g.Expect(err).To(MatchError(errSQLNotReady))
		g.Expect(err).To(MatchError(ContainSubstring("handshake timeout")))
		g.Eventually(started.Load).Should(BeEquivalentTo(2))
	})

	t.Run("stale success is discarded", func(t *testing.T) {
		g := NewGomegaWithT(t)
		release := make(chan struct{})
		close(release)
		probe, started := blockingProbe(release, nil)
		p := newAsyncSQLProber(probe, 1, 10*time.Second)
		var mu sync.Mutex
		now := time.Now()
		p.now = func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		key := sqlProbeKey{uid: "a"}
		g.Expect(p.check(key)).To(MatchError(errSQLNotReady))
		g.Eventually(func() int {
			p.mu.Lock()
			defer p.mu.Unlock()
			return len(p.results)
		}).Should(Equal(1))
		mu.Lock()
		now = now.Add(11 * time.Second)
		mu.Unlock()
		g.Expect(p.check(key)).To(MatchError(ContainSubstring("probe started")))
		g.Eventually(started.Load).Should(BeEquivalentTo(2))
	})

	t.Run("a restarted CN does not reuse the previous result", func(t *testing.T) {
		g := NewGomegaWithT(t)
		release := make(chan struct{})
		close(release)
		probe, _ := blockingProbe(release, nil)
		p := newAsyncSQLProber(probe, 1, time.Minute)
		before := sqlProbeKey{uid: "a", containerID: "first"}
		g.Expect(p.check(before)).To(MatchError(errSQLNotReady))
		g.Eventually(func() int {
			p.mu.Lock()
			defer p.mu.Unlock()
			return len(p.results)
		}).Should(Equal(1))
		g.Expect(p.check(sqlProbeKey{uid: "a", containerID: "second"})).To(MatchError(errSQLNotReady))
	})
}

func Test_Sync_doesNotBlockOnHangingProbe(t *testing.T) {
	g := NewGomegaWithT(t)
	claim := &v1alpha1.CNClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "ns"},
		Spec:       v1alpha1.CNClaimSpec{ClaimPodRef: v1alpha1.ClaimPodRef{PodName: "cn-0"}},
		Status:     v1alpha1.CNClaimStatus{Phase: v1alpha1.CNClaimPhasePending},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "pod-a",
			Name:      "cn-0",
			Namespace: "ns",
			Labels:    map[string]string{pub.LifecycleStateKey: string(pub.LifecycleStateNormal)},
		},
		Status: corev1.PodStatus{PodIP: "10.0.0.7", ContainerStatuses: runningMainContainer(time.Now())},
	}
	ctx := reconfake.NewContext(claim, newFakeClient(claim, pod), nil)
	release := make(chan struct{})
	defer close(release)
	probe, started := blockingProbe(release, nil)
	r := &Actor{sqlProbe: probe}

	for i := 0; i < 3; i++ {
		begin := time.Now()
		var rs *recon.ReSync
		g.Expect(stderrors.As(r.Sync(ctx), &rs)).To(BeTrue())
		g.Expect(rs.RequeueAfter).To(Equal(sqlProbeInterval))
		g.Expect(time.Since(begin)).To(BeNumerically("<", time.Second))
	}
	g.Eventually(started.Load).Should(BeEquivalentTo(1))
	g.Expect(claim.Status.Phase).To(Equal(v1alpha1.CNClaimPhasePending))
}

func Test_Sync_waitsForSQLReadyBeforePublishingWorking(t *testing.T) {
	g := NewGomegaWithT(t)
	claim := &v1alpha1.CNClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "ns"},
		Spec:       v1alpha1.CNClaimSpec{ClaimPodRef: v1alpha1.ClaimPodRef{PodName: "cn-0"}},
		Status:     v1alpha1.CNClaimStatus{Phase: v1alpha1.CNClaimPhasePending},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "pod-a",
			Name:      "cn-0",
			Namespace: "ns",
			Labels:    map[string]string{pub.LifecycleStateKey: string(pub.LifecycleStateNormal)},
		},
		Status: corev1.PodStatus{PodIP: "10.0.0.7", ContainerStatuses: runningMainContainer(time.Now())},
	}
	cli := newFakeClient(claim, pod)
	ctx := reconfake.NewContext(claim, cli, nil)

	// a nil clientMgr would fail patchStore, so reaching it would not yield the SQL wait requeue below
	r := &Actor{sqlProbe: func(context.Context, string) error { return stderrors.New("handshake timeout") }}
	err := r.Sync(ctx)
	var rs *recon.ReSync
	g.Expect(stderrors.As(err, &rs)).To(BeTrue())
	g.Expect(rs.RequeueAfter).To(Equal(sqlProbeInterval))
	g.Expect(claim.Status.Phase).To(Equal(v1alpha1.CNClaimPhasePending))
}

func runningMainContainer(started time.Time) []corev1.ContainerStatus {
	return []corev1.ContainerStatus{{
		ContainerID: "containerd://first",
		Name:        v1alpha1.ContainerMain,
		State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(started)}},
	}}
}

func Test_probeKeyRequiresRunningMainContainer(t *testing.T) {
	_, pod := boundClaimAndPod(time.Now(), time.Now())
	for _, tc := range []struct {
		name   string
		change func(*corev1.Pod)
	}{
		{"no UID", func(p *corev1.Pod) { p.UID = "" }},
		{"no IP", func(p *corev1.Pod) { p.Status.PodIP = "" }},
		{"no main container", func(p *corev1.Pod) { p.Status.ContainerStatuses[0].Name = "sidecar" }},
		{"container not running", func(p *corev1.Pod) { p.Status.ContainerStatuses[0].State.Running = nil }},
		{"no container ID", func(p *corev1.Pod) { p.Status.ContainerStatuses[0].ContainerID = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := pod.DeepCopy()
			tc.change(current)
			_, err := probeKeyForPod(current)
			NewGomegaWithT(t).Expect(err).To(MatchError(errSQLNotReady))
		})
	}
}

func boundClaimAndPod(started time.Time, bound time.Time) (*v1alpha1.CNClaim, *corev1.Pod) {
	claim := &v1alpha1.CNClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "ns"},
		Spec:       v1alpha1.CNClaimSpec{ClaimPodRef: v1alpha1.ClaimPodRef{PodName: "cn-0"}},
		Status: v1alpha1.CNClaimStatus{
			Phase: v1alpha1.CNClaimPhaseBound,
			Store: v1alpha1.CNStoreStatus{PodName: "cn-0", VerifiedPodUID: "pod-a", VerifiedContainerID: "containerd://first", BoundTime: &metav1.Time{Time: bound}},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "pod-a",
			Name:      "cn-0",
			Namespace: "ns",
			Labels:    map[string]string{pub.LifecycleStateKey: string(pub.LifecycleStateNormal)},
		},
		Status: corev1.PodStatus{PodIP: "10.0.0.7", ContainerStatuses: runningMainContainer(started)},
	}
	return claim, pod
}

func Test_Sync_probesLegacyClaimWithoutVerifiedIdentity(t *testing.T) {
	g := NewGomegaWithT(t)
	bound := time.Now().Add(-time.Hour).Truncate(time.Second)
	claim, pod := boundClaimAndPod(bound.Add(-time.Minute), bound)
	claim.Status.Store.VerifiedPodUID = ""
	claim.Status.Store.VerifiedContainerID = ""
	ctx := reconfake.NewContext(claim, newFakeClient(claim, pod), nil)

	r := &Actor{sqlProbe: func(context.Context, string) error { return stderrors.New("handshake timeout") }}
	var rs *recon.ReSync
	g.Expect(stderrors.As(r.Sync(ctx), &rs)).To(BeTrue())
	g.Expect(rs.RequeueAfter).To(Equal(sqlProbeInterval))
}

// The kubelet can report the replacement process after the claim has recorded
// its bind time, even though the replacement started before that write.
func Test_Sync_reprobesWhenRestartPredatesBindWrite(t *testing.T) {
	g := NewGomegaWithT(t)
	bound := time.Unix(1003, 0)
	claim, pod := boundClaimAndPod(time.Unix(1001, 0), bound)
	pod.Status.ContainerStatuses[0].ContainerID = "containerd://replacement"
	ctx := reconfake.NewContext(claim, newFakeClient(claim, pod), nil)
	attempts := make(chan struct{}, 1)
	r := &Actor{sqlProbe: func(context.Context, string) error {
		attempts <- struct{}{}
		return stderrors.New("bootstrapping")
	}}
	var rs *recon.ReSync
	g.Expect(stderrors.As(r.Sync(ctx), &rs)).To(BeTrue())
	g.Expect(rs.RequeueAfter).To(Equal(sqlProbeInterval))
	g.Eventually(attempts).Should(Receive())
}

func Test_Sync_skipsProbeForVerifiedCN(t *testing.T) {
	g := NewGomegaWithT(t)
	bound := time.Now().Add(-time.Hour).Truncate(time.Second)
	claim, pod := boundClaimAndPod(bound.Add(-time.Minute), bound)
	ctx := reconfake.NewContext(claim, newFakeClient(claim, pod), nil)

	r := &Actor{}
	// The missing CNSet makes patchStore return the normal patch retry. A
	// probe would instead initialize the prober and take the SQL wait path.
	var rs *recon.ReSync
	g.Expect(stderrors.As(r.Sync(ctx), &rs)).To(BeTrue())
	g.Expect(rs.RequeueAfter).To(Equal(retryPatchInterval))
	g.Expect(r.prober).To(BeNil())
}

func Test_Bind_waitsForSQLReady(t *testing.T) {
	g := NewGomegaWithT(t)
	claim := &v1alpha1.CNClaim{ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "ns"}}
	orphan := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "pod-a",
			Name:      "cn-0",
			Namespace: "ns",
			Labels: map[string]string{
				pub.LifecycleStateKey:      string(pub.LifecycleStateNormal),
				v1alpha1.CNPodPhaseLabel:   v1alpha1.CNPodPhaseBound,
				v1alpha1.PodClaimedByLabel: claim.Name,
			},
		},
		Status: corev1.PodStatus{PodIP: "10.0.0.7", ContainerStatuses: runningMainContainer(time.Now())},
	}
	ctx := reconfake.NewContext(claim, newFakeClient(claim, orphan), nil)

	r := &Actor{sqlProbe: func(context.Context, string) error { return stderrors.New("handshake timeout") }}
	var rs *recon.ReSync
	g.Expect(stderrors.As(r.Bind(ctx), &rs)).To(BeTrue())
	g.Expect(rs.RequeueAfter).To(Equal(sqlProbeInterval))
	g.Expect(claim.Spec.PodName).To(BeEmpty())
	g.Expect(claim.Status.Phase).To(Equal(v1alpha1.CNClaimPhasePending))
}
