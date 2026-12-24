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
	"github.com/Project-HAMi/HAMi/pkg/device/hygon"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func TestRegisterHygonEmptyInventoryRemovesCachedDevices(t *testing.T) {
	oldDevices, oldClient, oldCount := device.DevicesMap, client.KubeClient, hygon.HygonResourceCount
	t.Cleanup(func() {
		device.DevicesMap, client.KubeClient, hygon.HygonResourceCount = oldDevices, oldClient, oldCount
		device.ForgetRegisteredDevices(hygon.HygonHCUDevice, "hygon-node")
	})
	t.Setenv("POD_NAMESPACE", "")
	device.DevicesMap = map[string]device.Devices{hygon.HygonHCUDevice: &hygon.HCUDevices{}}
	hygon.HygonResourceCount = "hygon.com/hcunum"
	client.KubeClient = fake.NewClientset()
	s := NewScheduler()
	factory := informers.NewSharedInformerFactory(client.KubeClient, time.Hour)
	s.nodeLister = factory.Core().V1().Nodes().Lister()
	s.podLister = factory.Core().V1().Pods().Lister()
	indexer := factory.Core().V1().Nodes().Informer().GetIndexer()
	register := func(inventory string) error {
		require.NoError(t, indexer.Add(&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "hygon-node", Annotations: map[string]string{hygon.RegisterAnnos: inventory}},
			Status:     corev1.NodeStatus{Allocatable: corev1.ResourceList{"hygon.com/hcunum": resource.MustParse("1")}},
		}))
		s.register(labels.Everything())
		_, err := s.GetNode("hygon-node")
		return err
	}
	const inventory = "HCU-0,1,8192,100,HCU,0,true,0,hami-core:"

	require.NoError(t, register(inventory))
	require.NoError(t, register(" "), "a malformed inventory must keep the cached HCU")
	require.Error(t, register(""), "an empty inventory must remove the cached HCU")
	require.NoError(t, register(inventory), "the HCU must come back")
}
