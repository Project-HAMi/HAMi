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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func TestRegisterRefreshesNvidiaTopologyScores(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "")
	oldDevices, oldClient := device.DevicesMap, client.KubeClient
	t.Cleanup(func() { device.DevicesMap, client.KubeClient = oldDevices, oldClient })
	device.DevicesMap = map[string]device.Devices{nvidia.NvidiaGPUDevice: nvidia.InitNvidiaDevice(nvidia.NvidiaConfig{ResourceCountName: "nvidia.com/gpu"})}
	client.KubeClient = fake.NewClientset()
	s := NewScheduler()
	factory := informers.NewSharedInformerFactory(client.KubeClient, time.Hour)
	s.nodeLister = factory.Core().V1().Nodes().Lister()
	s.podLister = factory.Core().V1().Pods().Lister()
	indexer := factory.Core().V1().Nodes().Informer().GetIndexer()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "topology-node", Annotations: map[string]string{
		nvidia.RegisterAnnos:        `[ {"id":"GPU-0","count":1,"type":"NVIDIA","health":true}, {"id":"GPU-1","count":1,"type":"NVIDIA","health":true} ]`,
		nvidia.RegisterGPUPairScore: `[{"uuid":"GPU-0","score":{"GPU-1":100}},{"uuid":"GPU-1","score":{"GPU-0":100}}]`,
	}}, Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("2")}}}
	require.NoError(t, indexer.Add(node))
	s.register(labels.Everything())
	cached, err := s.GetNode(node.Name)
	require.NoError(t, err)
	require.Equal(t, 100, cached.Devices[nvidia.NvidiaGPUDevice][0].DevicePairScore.Scores["GPU-1"])

	node = node.DeepCopy()
	node.Annotations[nvidia.RegisterGPUPairScore] = `[{"uuid":"GPU-0","score":{"GPU-1":10}},{"uuid":"GPU-1","score":{"GPU-0":10}}]`
	require.NoError(t, indexer.Update(node))
	for range 3 {
		s.register(labels.Everything())
	}
	cached, err = s.GetNode(node.Name)
	require.NoError(t, err)
	require.Equal(t, 10, cached.Devices[nvidia.NvidiaGPUDevice][0].DevicePairScore.Scores["GPU-1"])

	node = node.DeepCopy()
	node.Annotations[nvidia.RegisterGPUPairScore] = ""
	require.NoError(t, indexer.Update(node))
	s.register(labels.Everything())
	cached, err = s.GetNode(node.Name)
	require.NoError(t, err)
	require.Empty(t, cached.Devices[nvidia.NvidiaGPUDevice][0].DevicePairScore.Scores)

	// Restore scores before deleting the annotation to test deletion separately.
	node = node.DeepCopy()
	node.Annotations[nvidia.RegisterGPUPairScore] = `[{"uuid":"GPU-0","score":{"GPU-1":10}},{"uuid":"GPU-1","score":{"GPU-0":10}}]`
	require.NoError(t, indexer.Update(node))
	s.register(labels.Everything())
	cached, err = s.GetNode(node.Name)
	require.NoError(t, err)
	require.Equal(t, 10, cached.Devices[nvidia.NvidiaGPUDevice][0].DevicePairScore.Scores["GPU-1"])

	node = node.DeepCopy()
	delete(node.Annotations, nvidia.RegisterGPUPairScore)
	require.NoError(t, indexer.Update(node))
	s.register(labels.Everything())
	cached, err = s.GetNode(node.Name)
	require.NoError(t, err)
	require.Empty(t, cached.Devices[nvidia.NvidiaGPUDevice][0].DevicePairScore.Scores)
}

// TestRegisterTopologyRefreshAffectsPlacement exercises the scheduler's real
// topology selection against the cached inventory, including recovery from a
// failed refresh while the registration annotation is invalid.
func TestRegisterTopologyRefreshAffectsPlacement(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "")
	oldDevices, oldClient := device.DevicesMap, client.KubeClient
	t.Cleanup(func() { device.DevicesMap, client.KubeClient = oldDevices, oldClient })
	nv := nvidia.InitNvidiaDevice(nvidia.NvidiaConfig{ResourceCountName: "nvidia.com/gpu"})
	device.DevicesMap = map[string]device.Devices{nvidia.NvidiaGPUDevice: nv}
	client.KubeClient = fake.NewClientset()
	s := NewScheduler()
	factory := informers.NewSharedInformerFactory(client.KubeClient, time.Hour)
	s.nodeLister = factory.Core().V1().Nodes().Lister()
	s.podLister = factory.Core().V1().Pods().Lister()
	indexer := factory.Core().V1().Nodes().Informer().GetIndexer()
	inventory := `[ {"id":"GPU-0","count":1,"devmem":8192,"devcore":100,"type":"NVIDIA","health":true}, {"id":"GPU-1","count":1,"devmem":8192,"devcore":100,"type":"NVIDIA","health":true}, {"id":"GPU-2","count":1,"devmem":8192,"devcore":100,"type":"NVIDIA","health":true} ]`
	scoresA := `[{"uuid":"GPU-0","score":{"GPU-1":200,"GPU-2":100}},{"uuid":"GPU-1","score":{"GPU-0":200,"GPU-2":10}},{"uuid":"GPU-2","score":{"GPU-0":100,"GPU-1":10}}]`
	scoresB := `[{"uuid":"GPU-0","score":{"GPU-1":100,"GPU-2":200}},{"uuid":"GPU-1","score":{"GPU-0":100,"GPU-2":10}},{"uuid":"GPU-2","score":{"GPU-0":200,"GPU-1":10}}]`
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "topology-placement", Annotations: map[string]string{nvidia.RegisterAnnos: inventory, nvidia.RegisterGPUPairScore: scoresA}}, Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("3")}}}
	require.NoError(t, indexer.Add(node))
	usage := []*device.DeviceUsage{
		{ID: "GPU-0", Index: 0, Count: 1, Totalmem: 8192, Totalcore: 100, Type: nvidia.NvidiaGPUDevice, Health: true},
		{ID: "GPU-1", Index: 1, Count: 1, Totalmem: 8192, Totalcore: 100, Type: nvidia.NvidiaGPUDevice, Health: true},
		{ID: "GPU-2", Index: 2, Count: 1, Totalmem: 8192, Totalcore: 100, Type: nvidia.NvidiaGPUDevice, Health: true},
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{util.GPUSchedulerPolicyAnnotationKey: util.GPUSchedulerPolicyTopology.String()}}}
	choose := func(want ...string) {
		t.Helper()
		cached, err := s.GetNode(node.Name)
		require.NoError(t, err)
		fit, result, reason := nv.Fit(usage, device.ContainerDeviceRequest{Nums: 2, Memreq: 100, Coresreq: 10, Type: nvidia.NvidiaGPUDevice}, pod, cached, &device.PodDevices{})
		require.True(t, fit, reason)
		var ids []string
		for _, d := range result[nvidia.NvidiaGPUDevice] {
			ids = append(ids, d.UUID)
		}
		require.ElementsMatch(t, want, ids)
	}
	s.register(labels.Everything())
	choose("GPU-0", "GPU-1")
	node = node.DeepCopy()
	node.Annotations[nvidia.RegisterGPUPairScore] = scoresB
	require.NoError(t, indexer.Update(node))
	s.register(labels.Everything())
	choose("GPU-0", "GPU-2")
	// A new score observed alongside malformed inventory fails to refresh. Once
	// inventory is repaired, CheckHealth must request another refresh even though
	// the score annotation itself has not changed.
	node = node.DeepCopy()
	node.Annotations[nvidia.RegisterAnnos] = "invalid"
	node.Annotations[nvidia.RegisterGPUPairScore] = scoresA
	require.NoError(t, indexer.Update(node))
	s.register(labels.Everything())
	choose("GPU-0", "GPU-2")
	node = node.DeepCopy()
	node.Annotations[nvidia.RegisterAnnos] = inventory
	require.NoError(t, indexer.Update(node))
	s.register(labels.Everything())
	choose("GPU-0", "GPU-1")
}
