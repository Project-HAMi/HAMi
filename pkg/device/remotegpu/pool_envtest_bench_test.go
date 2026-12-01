//go:build envtest

/*
Copyright 2026 The HAMi Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package remotegpu

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// Run with Kubernetes 1.37 envtest binaries in KUBEBUILDER_ASSETS:
//
//	go test -tags envtest ./pkg/device/remotegpu -run '^$' \
//	  -bench '^BenchmarkRemoteGPUPoolRefreshEnvtest$' -benchmem -benchtime=3x -count=3
//
// The benchmark compares the former direct Pod API list with the scheduler's
// cache-backed forced refresh. Fixture creation and informer synchronization
// are excluded from timed refreshes; post-creation convergence is logged.
func BenchmarkRemoteGPUPoolRefreshEnvtest(b *testing.B) {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		b.Skip("set KUBEBUILDER_ASSETS to Kubernetes 1.37 envtest binaries")
	}

	b.StopTimer()
	environment := &envtest.Environment{
		BinaryAssetsDirectory:    assets,
		ControlPlaneStartTimeout: time.Minute,
		ControlPlaneStopTimeout:  time.Minute,
	}
	config, err := environment.Start()
	if err != nil {
		b.Fatalf("start envtest: %v", err)
	}
	defer func() {
		if err := environment.Stop(); err != nil {
			b.Errorf("stop envtest: %v", err)
		}
	}()
	config.QPS, config.Burst = 500, 1000
	kubeClient, err := kubernetes.NewForConfig(config)
	if err != nil {
		b.Fatalf("create Kubernetes client: %v", err)
	}

	previousClient := client.KubeClient
	previousNodes, previousPods, previousBusy := listLupineNodes, listPods, fetchBusyDevices
	client.KubeClient = kubeClient
	listLupineNodes = apiListLupineNodes
	var podListCalls, podListErrors atomic.Int64
	listPods = func(ctx context.Context) ([]corev1.Pod, error) {
		pods, err := apiListPods(ctx)
		podListCalls.Add(1)
		if err != nil {
			podListErrors.Add(1)
		}
		return pods, err
	}
	fetchBusyDevices = func(context.Context, string) (map[string][]string, error) {
		return map[string][]string{}, nil
	}
	defer func() {
		client.KubeClient = previousClient
		listLupineNodes, listPods, fetchBusyDevices = previousNodes, previousPods, previousBusy
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if _, err := kubeClient.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "hami-bench"},
	}, metav1.CreateOptions{}); err != nil {
		b.Fatalf("create namespace: %v", err)
	}
	serverGPUs := make([]*device.DeviceInfo, 8)
	for i := range serverGPUs {
		serverGPUs[i] = gpu(fmt.Sprintf("GPU-%d", i), 40000)
	}
	server := lupineNode("gpu-bench", "127.0.0.1", "", serverGPUs)
	createdServer, err := kubeClient.CoreV1().Nodes().Create(ctx, &server, metav1.CreateOptions{})
	if err != nil {
		b.Fatalf("create Lupine node: %v", err)
	}
	createdServer.Status = server.Status
	if _, err := kubeClient.CoreV1().Nodes().UpdateStatus(ctx, createdServer, metav1.UpdateOptions{}); err != nil {
		b.Fatalf("mark Lupine node ready: %v", err)
	}

	factory := informers.NewSharedInformerFactory(kubeClient, time.Hour)
	podInformer := factory.Core().V1().Pods().Informer()
	podLister := factory.Core().V1().Pods().Lister()
	stop := make(chan struct{})
	defer close(stop)
	factory.Start(stop)
	if !cache.WaitForCacheSync(stop, podInformer.HasSynced) {
		b.Fatal("sync scheduler Pod informer")
	}

	created := 0
	for _, size := range []int{1000, 5000, 10000} {
		for created < size {
			pod := benchmarkRemoteGPUPod(created)
			stored, err := kubeClient.CoreV1().Pods("hami-bench").Create(ctx, &pod, metav1.CreateOptions{})
			if err != nil {
				b.Fatalf("create Pod %d: %v", created, err)
			}
			if created >= 8 && created < 24 {
				phase := corev1.PodSucceeded
				if created >= 16 {
					phase = corev1.PodFailed
				}
				stored.Status.Phase = phase
				if _, err := kubeClient.CoreV1().Pods("hami-bench").UpdateStatus(ctx, stored, metav1.UpdateOptions{}); err != nil {
					b.Fatalf("set Pod %d phase: %v", created, err)
				}
			}
			created++
		}
		syncStarted := time.Now()
		waitForBenchmarkPods(b, ctx, podLister, size)
		b.Logf("informer cache convergence for %d Pods: %s (excluded from refresh timing)", size, time.Since(syncStarted))

		b.Run(fmt.Sprintf("pods=%d/api-list", size), func(b *testing.B) {
			benchmarkPoolRefresh(b, ctx, newPool(DefaultLupinePort), &podListCalls, &podListErrors, true)
		})
		b.Run(fmt.Sprintf("pods=%d/informer-cache", size), func(b *testing.B) {
			p := newPool(DefaultLupinePort)
			p.setPodLister(podLister, podInformer.HasSynced)
			benchmarkPoolRefresh(b, ctx, p, &podListCalls, &podListErrors, false)
		})
	}
}

func waitForBenchmarkPods(b *testing.B, ctx context.Context, lister interface {
	List(selector labels.Selector) ([]*corev1.Pod, error)
}, size int) {
	b.Helper()
	deadline := time.NewTimer(time.Minute)
	defer deadline.Stop()
	for {
		pods, err := lister.List(labels.Everything())
		if err == nil && len(pods) == size {
			apiPods, listErr := apiListPods(ctx)
			if listErr == nil && len(apiPods) == size {
				return
			}
			err = listErr
		}
		select {
		case <-ctx.Done():
			b.Fatalf("Pod informer did not reach %d entries: %v", size, ctx.Err())
		case <-deadline.C:
			b.Fatalf("Pod informer did not reach %d entries: %v", size, err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func benchmarkPoolRefresh(b *testing.B, ctx context.Context, p *pool, podListCalls, podListErrors *atomic.Int64, directList bool) {
	b.StopTimer()
	p.refresh(ctx)
	if !p.podsListed || !p.reserved("gpu-bench/GPU-0") {
		b.Fatal("warm-up did not establish the expected reservation")
	}
	podListCalls.Store(0)
	podListErrors.Store(0)
	b.ReportAllocs()
	b.ResetTimer()
	b.StartTimer()
	for range b.N {
		p.mu.Lock()
		// Model repeated contended retries after the existing rate limit has
		// elapsed, without including the one-second wait in each measurement.
		p.forcedAt = time.Time{}
		p.mu.Unlock()
		p.refreshNow(ctx)
	}
	b.StopTimer()
	if got := podListErrors.Load(); got != 0 {
		b.Fatalf("%d Pod lists failed", got)
	}
	want := int64(0)
	if directList {
		want = int64(b.N)
	}
	if got := podListCalls.Load(); got != want {
		b.Fatalf("wanted %d direct Pod lists, got %d", want, got)
	}
}

func benchmarkRemoteGPUPod(i int) corev1.Pod {
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("bench-%05d", i), Namespace: "hami-bench"},
		Spec: corev1.PodSpec{
			NodeName:   "cpu-client",
			Containers: []corev1.Container{{Name: "work", Image: "registry.k8s.io/pause:3.10"}},
		},
	}
	if i < 32 {
		pod.Annotations = map[string]string{AllocatedAnnos: device.EncodePodSingleDevice(device.PodSingleDevice{{{
			UUID: fmt.Sprintf("gpu-bench/GPU-%d", i%8), Type: RemoteGPUCommonWord,
		}}})}
		if i >= 24 {
			pod.Spec.NodeName = ""
		}
	}
	return pod
}
