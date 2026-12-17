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
	"github.com/Project-HAMi/HAMi/pkg/device/biren"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// Biren reads health through device.CheckHealth, like Hygon, Vastai, Ascend
// and Kunlun: allocatable stays positive while the device plugin reports an
// empty inventory, so only GetNodeDevices can clear the cached cards.
func TestRegisterBirenEmptyInventoryRemovesCachedDevices(t *testing.T) {
	oldDevices, oldClient := device.DevicesMap, client.KubeClient
	oldRequest, hadRequest := device.InRequestDevices[biren.BirenCommonWord]
	oldSupport, hadSupport := device.SupportDevices[biren.BirenCommonWord]
	t.Cleanup(func() {
		device.ForgetRegisteredDevices(biren.BirenCommonWord, "biren-node")
		device.DevicesMap, client.KubeClient = oldDevices, oldClient
		if hadRequest {
			device.InRequestDevices[biren.BirenCommonWord] = oldRequest
		} else {
			delete(device.InRequestDevices, biren.BirenCommonWord)
		}
		if hadSupport {
			device.SupportDevices[biren.BirenCommonWord] = oldSupport
		} else {
			delete(device.SupportDevices, biren.BirenCommonWord)
		}
	})
	t.Setenv("POD_NAMESPACE", "")
	device.DevicesMap = map[string]device.Devices{
		biren.BirenCommonWord: biren.InitBirenDevice(biren.BirenConfig{ResourceCountName: "birentech.com/gpu"}),
	}
	client.KubeClient = fake.NewClientset()
	device.ForgetRegisteredDevices(biren.BirenCommonWord, "biren-node")
	s := NewScheduler()
	factory := informers.NewSharedInformerFactory(client.KubeClient, time.Hour)
	s.nodeLister = factory.Core().V1().Nodes().Lister()
	s.podLister = factory.Core().V1().Pods().Lister()
	indexer := factory.Core().V1().Nodes().Informer().GetIndexer()
	const inventory = `[{"id":"BR-0","index":0,"count":1,"devmem":65536,"devcore":100,"type":"Biren","health":true}]`
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "biren-node", Annotations: map[string]string{biren.RegisterAnnos: inventory}},
		Status:     corev1.NodeStatus{Allocatable: corev1.ResourceList{"birentech.com/gpu": resource.MustParse("1")}},
	}
	require.NoError(t, indexer.Add(node))
	s.register(labels.Everything())
	cached, err := s.GetNode(node.Name)
	require.NoError(t, err)
	require.Len(t, cached.Devices[biren.BirenCommonWord], 1)

	node = node.DeepCopy()
	node.Annotations[biren.RegisterAnnos] = "[]"
	require.NoError(t, indexer.Update(node))
	for range 3 {
		s.register(labels.Everything())
	}
	_, err = s.GetNode(node.Name)
	require.Error(t, err, "an explicitly empty inventory must remove the cached GPU")

	node = node.DeepCopy()
	node.Annotations[biren.RegisterAnnos] = inventory
	require.NoError(t, indexer.Update(node))
	s.register(labels.Everything())
	cached, err = s.GetNode(node.Name)
	require.NoError(t, err)
	require.Len(t, cached.Devices[biren.BirenCommonWord], 1)
}
