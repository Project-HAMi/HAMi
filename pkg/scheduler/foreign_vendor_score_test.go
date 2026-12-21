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
	"maps"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/metax"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

func TestNodeScoringIgnoresUnrequestedVendor(t *testing.T) {
	t.Setenv("ENABLE_TOPOLOGY_SCORE", "false")
	restoreDefaultTestDevices(t)
	oldDevices, oldInRequest, oldSupport := device.DevicesMap, device.InRequestDevices, device.SupportDevices
	oldHandshake, oldResource := util.HandshakeAnnos, metax.MetaxResourceCount
	t.Cleanup(func() {
		device.DevicesMap, device.InRequestDevices, device.SupportDevices = oldDevices, oldInRequest, oldSupport
		util.HandshakeAnnos, metax.MetaxResourceCount = oldHandshake, oldResource
	})
	device.InRequestDevices = maps.Clone(oldInRequest)
	device.SupportDevices = maps.Clone(oldSupport)
	util.HandshakeAnnos = maps.Clone(oldHandshake)
	device.DevicesMap = map[string]device.Devices{
		nvidia.NvidiaGPUDevice: nvidia.InitNvidiaDevice(nvidia.NvidiaConfig{ResourceCountName: "hami.io/gpu", ResourceMemoryName: "hami.io/gpumem", ResourceMemoryPercentageName: "hami.io/gpumem-percentage", ResourceCoreName: "hami.io/gpucores", DefaultGPUNum: 1}),
		metax.MetaxGPUDevice:   metax.InitMetaxDevice(metax.MetaxConfig{ResourceCountName: "metax-tech.com/gpu"}),
	}
	s := NewScheduler()
	t.Cleanup(s.Stop)
	s.kubeClient = fake.NewClientset()
	informers := informers.NewSharedInformerFactoryWithOptions(s.kubeClient, time.Hour)
	s.nodeLister = informers.Core().V1().Nodes().Lister()
	s.podLister = informers.Core().V1().Pods().Lister()
	indexer := informers.Core().V1().Nodes().Informer().GetIndexer()
	suffix := uuid.NewString()
	mixed, nvidiaOnly := "mixed-"+suffix, "nvidia-only-"+suffix
	t.Cleanup(func() {
		device.ForgetRegisteredDevices(metax.MetaxGPUDevice, mixed)
		device.ForgetRegisteredDevices(metax.MetaxGPUDevice, nvidiaOnly)
	})
	gpuIDs := map[string]string{mixed: "GPU-e290caca-2f0c-9582-acab-67a142b61ffa", nvidiaOnly: "GPU-11111111-2222-3333-4444-555555555555"}
	for _, name := range []string{mixed, nvidiaOnly} {
		n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{nvidia.RegisterAnnos: `[{"id":"` + gpuIDs[name] + `","count":10,"devmem":8192,"devcore":100,"type":"NVIDIA-Tesla T4","health":true,"mode":"hami-core"}]`}}, Status: corev1.NodeStatus{Capacity: corev1.ResourceList{"hami.io/gpu": resource.MustParse("10")}, Allocatable: corev1.ResourceList{"hami.io/gpu": resource.MustParse("10")}}}
		if name == mixed {
			n.Status.Capacity["metax-tech.com/gpu"] = resource.MustParse("2")
			n.Status.Allocatable["metax-tech.com/gpu"] = resource.MustParse("2")
			// The MetaX plugin documents topology maps keyed by positive GPU counts.
			n.Annotations[metax.MetaxAnnotationLoss] = `{"1":40,"2":0}`
			n.Annotations[metax.MetaxAnnotationScore] = `{"1":0,"2":40}`
		}
		require.NoError(t, indexer.Add(n))
	}
	s.register(labels.Everything())
	for _, name := range []string{mixed, nvidiaOnly} {
		_, err := s.GetNode(name)
		require.NoError(t, err)
	}
	existing := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "existing", Namespace: "default", UID: "existing"}}
	require.True(t, s.podManager.AddPod(existing, nvidiaOnly, device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: gpuIDs[nvidiaOnly], Type: nvidia.NvidiaGPUDevice, Usedmem: 1024, Usedcores: 10}}}}))
	pod := makeGPUPod("new", "default", "", 1)
	pod.Annotations = map[string]string{util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicyBinpack.String()}
	requests, err := device.Resourcereqs(pod)
	require.NoError(t, err)
	names := []string{mixed, nvidiaOnly}
	nodes, _, failed, err := s.getNodesUsage(&names, pod)
	require.NoError(t, err)
	scores, err := s.calcScoreWithOptions(nodes, requests, pod, failed, false, true)
	require.NoError(t, err)
	require.Len(t, scores.NodeList, 2)
	sort.Sort(scores)
	require.Equal(t, nvidiaOnly, scores.NodeList[len(scores.NodeList)-1].NodeID, "binpack should prefer the node with the occupied NVIDIA card")
}
