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
	"github.com/Project-HAMi/HAMi/pkg/device/amd"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func TestRegisterAMDZeroInventoryRemovesCachedDevices(t *testing.T) {
	oldDevices, oldClient := device.DevicesMap, client.KubeClient
	oldRequest, hadRequest := device.InRequestDevices[amd.AMDDevice]
	oldSupport, hadSupport := device.SupportDevices[amd.AMDDevice]
	t.Cleanup(func() {
		device.DevicesMap, client.KubeClient = oldDevices, oldClient
		if hadRequest {
			device.InRequestDevices[amd.AMDDevice] = oldRequest
		} else {
			delete(device.InRequestDevices, amd.AMDDevice)
		}
		if hadSupport {
			device.SupportDevices[amd.AMDDevice] = oldSupport
		} else {
			delete(device.SupportDevices, amd.AMDDevice)
		}
	})
	t.Setenv("POD_NAMESPACE", "")
	device.DevicesMap = map[string]device.Devices{amd.AMDDevice: amd.InitAMDGPUDevice(amd.AMDConfig{ResourceCountName: "amd.com/gpu"})}
	client.KubeClient = fake.NewClientset()
	s := NewScheduler()
	factory := informers.NewSharedInformerFactory(client.KubeClient, time.Hour)
	s.nodeLister = factory.Core().V1().Nodes().Lister()
	s.podLister = factory.Core().V1().Pods().Lister()
	indexer := factory.Core().V1().Nodes().Informer().GetIndexer()
	const inventory = `[{"id":"GPU-0","index":0,"count":1,"devmem":8192,"devcore":100,"type":"AMD","health":true}]`
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "amd-node", Annotations: map[string]string{amd.RegisterAnnos: inventory}}, Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{"amd.com/gpu": resource.MustParse("1")}}}
	require.NoError(t, indexer.Add(node))
	s.register(labels.Everything())
	cached, err := s.GetNode(node.Name)
	require.NoError(t, err)
	require.Len(t, cached.Devices[amd.AMDDevice], 1)

	node = node.DeepCopy()
	node.Annotations[amd.RegisterAnnos] = "[]"
	require.NoError(t, indexer.Update(node))
	for range 3 {
		s.register(labels.Everything())
	}
	_, err = s.GetNode(node.Name)
	require.Error(t, err, "an explicitly empty inventory must remove the cached GPU")
	candidates := []string{node.Name}
	_, _, failed, err := s.nodesUsageFrom(&candidates, &corev1.Pod{}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, singleNodeReason(common.NodeUnregistered), failed[node.Name])

	node = node.DeepCopy()
	node.Annotations[amd.RegisterAnnos] = inventory
	require.NoError(t, indexer.Update(node))
	s.register(labels.Everything())
	cached, err = s.GetNode(node.Name)
	require.NoError(t, err)
	require.Len(t, cached.Devices[amd.AMDDevice], 1)

	// Clearing AMD inventory must leave another vendor's cached devices intact.
	other := []device.DeviceInfo{{ID: "other-gpu", DeviceVendor: "NVIDIA", Count: 1}}
	s.addNode(node.Name, &device.NodeInfo{ID: node.Name, Node: node, Devices: map[string][]device.DeviceInfo{"NVIDIA": other}})
	node = node.DeepCopy()
	node.Annotations[amd.RegisterAnnos] = "[]"
	require.NoError(t, indexer.Update(node))
	s.register(labels.Everything())
	cached, err = s.GetNode(node.Name)
	require.NoError(t, err)
	require.NotContains(t, cached.Devices, amd.AMDDevice)
	require.Equal(t, other, cached.Devices["NVIDIA"])
}
