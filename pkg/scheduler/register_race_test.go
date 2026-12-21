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

package scheduler

import (
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	listerscorev1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
	"github.com/Project-HAMi/HAMi/pkg/util/leaderelection"
)

// Test_register_NodeCacheConcurrency reproduces the s.nodes data race. It models a
// node whose GPU flaps between healthy and unhealthy -- the case HAMi's node health
// check exists for -- so the scheduler keeps re-registering it. register() reads
// s.nodes for that node while the informer delete callback onDelNode -> rmNode
// deletes from the same map under the manager lock. register()'s unlocked read and
// rmNode's locked delete race. Run with -race: it fails on the unsynchronised access
// and passes once the read is removed.
//
// Design notes:
//   - The register annotation is fixed and realistic except for the GPU health flag;
//     a flip changes the annotation, which is what makes CheckHealth report
//     needUpdate and drives register() back into the cache write on every cycle.
//   - Keeping one node name keeps that map key hot, so the read and the delete
//     overlap reliably instead of depending on timing luck.
//   - The lister is seeded directly through its indexer, so the informer is never
//     started and no background goroutine leaks past the test.
//   - onDelNode does extra per-call work, so several delete goroutines are needed to
//     delete often enough to overlap register()'s brief cache access.
//   - Work is bounded by an iteration count rather than a time.Sleep window.
func Test_register_NodeCacheConcurrency(t *testing.T) {
	const nodeName = "gpu-node-0"
	const rounds = 3000
	const deleters = 6

	client.KubeClient = fake.NewClientset()
	t.Cleanup(func() { client.KubeClient = nil })
	previousDevices := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = previousDevices })
	restoreDefaultTestDevices(t)
	// The test intentionally performs thousands of registrations and deletes.
	// Keep that race coverage without flooding the unit-test log.
	klog.LogToStderr(false)
	klog.SetOutput(io.Discard)
	t.Cleanup(func() {
		klog.SetOutput(os.Stderr)
		klog.LogToStderr(true)
	})

	s := NewScheduler()
	s.kubeClient = client.KubeClient
	informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.nodeLister = informerFactory.Core().V1().Nodes().Lister()
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	indexer := informerFactory.Core().V1().Nodes().Informer().GetIndexer()

	require.NoError(t, config.InitDevicesWithConfig(&config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "hami.io/gpu",
			ResourceMemoryName:           "hami.io/gpumem",
			ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
			ResourceCoreName:             "hami.io/gpucores",
			DefaultGPUNum:                1,
		},
	}))
	// This test exercises NVIDIA registration only. Keeping unrelated backends
	// out of the shared registry prevents them from reconciling the fake node.
	device.DevicesMap = map[string]device.Devices{
		nvidia.NvidiaGPUDevice: device.GetDevices()[nvidia.NvidiaGPUDevice],
	}

	// One GPU node with fixed, realistic hardware (a 40 GiB card). Only the GPU
	// health flag flips, as it would on a node with an intermittently failing GPU.
	mkNode := func(healthy bool) *corev1.Node {
		reg := fmt.Sprintf(`[{"id":"GPU-0","count":10,"devmem":40960,"devcore":100,"type":"NVIDIA","health":%t,"mode":"hami-core","numa":0,"index":0,"devicevendor":"NVIDIA"}]`, healthy)
		n := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: nodeName,
				Annotations: map[string]string{
					nvidia.RegisterAnnos: reg,
				},
			},
		}
		n.Status.Allocatable = corev1.ResourceList{"hami.io/gpu": resource.MustParse("1")}
		return n
	}
	require.NoError(t, indexer.Add(mkNode(true)))

	var wg sync.WaitGroup

	// register loop: the flapping health flips the register annotation each round, so
	// CheckHealth reports needUpdate and register() reaches the s.nodes read/write.
	// indexer.Update never errors for the default store and require/FailNow must not
	// run outside the test goroutine, so the error is ignored.
	wg.Go(func() {
		sel := labels.Everything()
		for v := 1; v <= rounds; v++ {
			_ = indexer.Update(mkNode(v%2 == 0))
			s.register(sel)
		}
	})

	// delete loop(s): the real informer delete callback removes the node from s.nodes.
	for range deleters {
		wg.Go(func() {
			for v := 1; v <= rounds; v++ {
				s.onDelNode(mkNode(true))
			}
		})
	}

	wg.Wait()
}

// it parks register() inside node listing so the test can change leadership
// while register() holds the scheduler lock.
type blockingNodeLister struct {
	listerscorev1.NodeLister
	entered chan struct{}
	release chan struct{}
}

func (l *blockingNodeLister) List(selector labels.Selector) ([]*corev1.Node, error) {
	close(l.entered)
	<-l.release
	return l.NodeLister.List(selector)
}

func newLeaderTestScheduler(t *testing.T) (*Scheduler, listerscorev1.NodeLister) {
	client.KubeClient = fake.NewClientset()
	t.Cleanup(func() { client.KubeClient = nil })
	previousDevices := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = previousDevices })
	restoreDefaultTestDevices(t)

	s := NewScheduler()
	s.kubeClient = client.KubeClient
	informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	nodeLister := informerFactory.Core().V1().Nodes().Lister()
	s.nodeLister = nodeLister

	require.NoError(t, config.InitDevicesWithConfig(&config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "hami.io/gpu",
			ResourceMemoryName:           "hami.io/gpumem",
			ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
			ResourceCoreName:             "hami.io/gpucores",
			DefaultGPUNum:                1,
		},
	}))
	device.DevicesMap = map[string]device.Devices{
		nvidia.NvidiaGPUDevice: device.GetDevices()[nvidia.NvidiaGPUDevice],
	}

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "gpu-node-0",
			Annotations: map[string]string{
				nvidia.RegisterAnnos: `[{"id":"GPU-0","count":10,"devmem":40960,"devcore":100,"type":"NVIDIA","health":true,"mode":"hami-core","numa":0,"index":0,"devicevendor":"NVIDIA"}]`,
			},
		},
	}
	node.Status.Allocatable = corev1.ResourceList{"hami.io/gpu": resource.MustParse("1")}
	require.NoError(t, informerFactory.Core().V1().Nodes().Informer().GetIndexer().Add(node))
	return s, nodeLister
}

// register() checks IsLeader() on entry and stores synced=true when it finishes,
// so OnStoppedLeading has to wait for it.
func Test_register_LeadershipLostDuringRegister(t *testing.T) {
	s, nodeLister := newLeaderTestScheduler(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	s.nodeLister = &blockingNodeLister{
		NodeLister: nodeLister,
		entered:    entered,
		release:    release,
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		s.register(labels.Everything())
	})
	<-entered

	stopped := make(chan struct{})
	wg.Go(func() {
		s.onStoppedLeading()
		close(stopped)
	})
	select {
	case <-stopped:
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	wg.Wait()
	require.False(t, s.IsSynced())
}

// a replica that loses the lease must stop serving the node usage snapshot it
// built as leader, because followers never run register() and the snapshot
// would be exported unchanged on /metrics.
func Test_onStoppedLeading_ClearsNodeUsage(t *testing.T) {
	s, _ := newLeaderTestScheduler(t)
	s.register(labels.Everything())
	require.True(t, s.IsSynced())
	require.Contains(t, *s.InspectAllNodesUsage(), "gpu-node-0")
	s.onStoppedLeading()
	require.False(t, s.IsSynced())
	require.Empty(t, *s.InspectAllNodesUsage())
}

// when leadership is lost because the lease expires, onStoppedLeading is
// skipped by client-go leader election. InspectAllNodesUsage and IsSynced
// must gate on IsLeader so expired leaders stop serving stale node usage
// snapshots and report unsynced.
func Test_InspectAllNodesUsage_And_IsSynced_GatedOnLeader(t *testing.T) {
	s, _ := newLeaderTestScheduler(t)
	s.register(labels.Everything())
	require.True(t, s.IsSynced())
	require.Contains(t, *s.InspectAllNodesUsage(), "gpu-node-0")

	// Simulate lease expiration where onStoppedLeading callback is NOT invoked.
	s.leaderManager = leaderelection.NewDummyLeaderManager(false)
	require.False(t, s.GetLeaderManager().IsLeader())
	require.False(t, s.IsSynced())
	require.Empty(t, *s.InspectAllNodesUsage())

	// Regaining leadership restores access to the snapshot and synced state.
	s.leaderManager = leaderelection.NewDummyLeaderManager(true)
	require.True(t, s.GetLeaderManager().IsLeader())
	require.True(t, s.IsSynced())
	require.Contains(t, *s.InspectAllNodesUsage(), "gpu-node-0")
}
