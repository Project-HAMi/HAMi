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
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// Run with Kubernetes 1.37 envtest binaries in KUBEBUILDER_ASSETS:
//
//	go test -tags envtest ./pkg/device/remotegpu -run '^$' \
//	  -bench '^BenchmarkRemoteGPUPoolRefreshEnvtest$' -benchmem -benchtime=3x -count=3
//
// The build tag keeps the external control plane out of ordinary unit tests
// and the repository-wide benchmark target.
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
	var listCalls, listErrors atomic.Int64
	listPods = func(ctx context.Context) ([]corev1.Pod, error) {
		pods, err := apiListPods(ctx)
		listCalls.Add(1)
		if err != nil {
			listErrors.Add(1)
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
		// A resourceVersion=0 list may lag the writes it follows. Keep cache
		// convergence and fixture creation outside the measured operation.
		for {
			pods, err := apiListPods(ctx)
			if err == nil && len(pods) >= size {
				break
			}
			if ctx.Err() != nil {
				b.Fatalf("Pod list did not reach %d entries: %v", size, err)
			}
			time.Sleep(100 * time.Millisecond)
		}
		b.Run(fmt.Sprintf("pods=%d", size), func(b *testing.B) {
			b.StopTimer()
			p := newPool(DefaultLupinePort)
			p.refresh(ctx)
			if !p.podsListed || !p.reserved("gpu-bench/GPU-0") {
				b.Fatal("warm-up did not establish the expected reservation")
			}
			listCalls.Store(0)
			listErrors.Store(0)
			b.ReportAllocs()
			b.ResetTimer()
			b.StartTimer()
			for range b.N {
				// Expire only this benchmark instance's cached timestamp. This
				// invokes the unchanged production refresh path on every iteration.
				p.fetchedAt = time.Time{}
				p.refresh(ctx)
			}
			b.StopTimer()
			if got := listCalls.Load(); got != int64(b.N) {
				b.Fatalf("wanted %d Pod lists, got %d", b.N, got)
			}
			if got := listErrors.Load(); got != 0 {
				b.Fatalf("%d Pod lists failed", got)
			}
		})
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
