/*
Copyright 2024 The HAMi Authors.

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
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/expfmt"
	"github.com/stretchr/testify/require"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/awsneuron"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/hygon"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/device/tecorigin"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
	"github.com/Project-HAMi/HAMi/pkg/util/leaderelection"
	nodelockutil "github.com/Project-HAMi/HAMi/pkg/util/nodelock"
)

func Test_getNodesUsage(t *testing.T) {
	nodeMage := newNodeManager()
	nodeMage.addNode("node1", &device.NodeInfo{
		ID: "node1",
		Node: &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node1",
			},
		},
		Devices: map[string][]device.DeviceInfo{
			nvidia.NvidiaGPUDevice: {{
				ID:      "GPU0",
				Index:   0,
				Count:   10,
				Devmem:  1024,
				Devcore: 100,
				Numa:    1,
				Mode:    "hami",
				Health:  true,
			},
				{
					ID:      "GPU1",
					Index:   1,
					Count:   10,
					Devmem:  1024,
					Devcore: 100,
					Numa:    1,
					Mode:    "hami",
					Health:  true,
				}},
		},
	})
	podDevces := device.PodDevices{
		"NVIDIA": device.PodSingleDevice{
			[]device.ContainerDevice{
				{
					Idx:       0,
					UUID:      "GPU0",
					Usedmem:   100,
					Usedcores: 10,
				},
			},
		},
	}
	podMap := device.NewPodManager()
	podMap.AddPod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "1111",
			Name:      "test1",
			Namespace: "default",
		},
	}, "node1", podDevces)
	podMap.AddPod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "2222",
			Name:      "test2",
			Namespace: "default",
		},
	}, "node1", podDevces)
	s := Scheduler{
		nodeManager: nodeMage,
		podManager:  podMap,
	}
	nodes := make([]string, 0)
	nodes = append(nodes, "node1")
	cachenodeMap, _, _, err := s.getNodesUsage(&nodes, nil)
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, len(*cachenodeMap), 1)
	v, ok := (*cachenodeMap)["node1"]
	assert.Equal(t, ok, true)
	assert.Equal(t, len(v.Devices.DeviceLists), 2)
	assert.Equal(t, v.Devices.DeviceLists[0].Device.Used, int64(2))
	assert.Equal(t, v.Devices.DeviceLists[0].Device.Usedmem, int64(200))
	assert.Equal(t, v.Devices.DeviceLists[0].Device.Usedcores, int64(20))
}

func Test_getNodesUsage_ReplaysAWSNeuronCoreMasks(t *testing.T) {
	previous := device.DevicesMap
	device.DevicesMap = map[string]device.Devices{
		awsneuron.AWSNeuronDevice: awsneuron.InitAWSNeuronDevice(awsneuron.AWSNeuronConfig{
			ResourceCountName: "aws.amazon.com/neuron",
			ResourceCoreName:  "aws.amazon.com/neuroncore",
		}),
	}
	t.Cleanup(func() { device.DevicesMap = previous })
	nodes := newNodeManager()
	nodes.addNode("node1", &device.NodeInfo{
		ID: "node1", Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}},
		Devices: map[string][]device.DeviceInfo{awsneuron.AWSNeuronDevice: {{
			ID: "node1-AWSNeuron-0", Type: awsneuron.AWSNeuronDevice,
			Count: 4, Devcore: 15, Health: true,
		}}},
	})
	pods := device.NewPodManager()
	for i, mask := range []int64{1, 2} {
		pods.AddPod(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			UID:  types.UID(fmt.Sprintf("neuron-%d", i)),
			Name: fmt.Sprintf("neuron-%d", i), Namespace: "default",
		}}, "node1", device.PodDevices{awsneuron.AWSNeuronDevice: {{
			{UUID: "node1-AWSNeuron-0", Type: awsneuron.AWSNeuronDevice, Usedcores: mask},
		}}})
	}
	s := Scheduler{nodeManager: nodes, podManager: pods}
	nodeNames := []string{"node1"}
	usage, _, _, err := s.getNodesUsage(&nodeNames, nil)
	require.NoError(t, err)
	assert.Equal(t, (*usage)["node1"].Devices.DeviceLists[0].Device.Usedcores, int64(3))
}

// Regression: ListNodes() silently skips nodes whose Node field is nil, while GetNode()
// does not apply that same filter and returns success. Before the fix, getNodesUsage()
// blindly assigned cachenodeMap[id] = overallnodeMap[id] for every node GetNode() accepted,
// so a node present in nodeManager but absent from the ListNodes() snapshot produced a nil
// *NodeUsage entry with no corresponding failedNodes record. That nil is later dereferenced
// unconditionally by calcScoreWithOptions (viewStatus(*node)), panicking the scheduler.
func Test_getNodesUsage_NodeMissingFromSnapshotIsNotCachedAsNil(t *testing.T) {
	nodeMage := newNodeManager()
	nodeMage.addNode("node1", &device.NodeInfo{
		ID:   "node1",
		Node: nil,
		Devices: map[string][]device.DeviceInfo{
			nvidia.NvidiaGPUDevice: {{
				ID:      "GPU0",
				Index:   0,
				Count:   10,
				Devmem:  1024,
				Devcore: 100,
				Numa:    1,
				Mode:    "hami",
				Health:  true,
			}},
		},
	})
	podMap := device.NewPodManager()
	s := Scheduler{
		nodeManager: nodeMage,
		podManager:  podMap,
	}
	nodes := []string{"node1"}
	cachenodeMap, _, failedNodes, err := s.getNodesUsage(&nodes, nil)
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, 0, len(*cachenodeMap))
	v, present := (*cachenodeMap)["node1"]
	assert.Assert(t, !present, "node1 must not be cached at all, got %v", v)
	_, failed := failedNodes["node1"]
	assert.Assert(t, failed, "node1 should be recorded as a failed node")
}

func Test_getNodesUsage_StalePodDeviceAllocation(t *testing.T) {
	t.Run("StaleOnly", func(t *testing.T) {
		nodeMage := newNodeManager()
		nodeMage.addNode("node1", &device.NodeInfo{
			ID: "node1",
			Node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "node1"},
			},
			Devices: map[string][]device.DeviceInfo{
				nvidia.NvidiaGPUDevice: {
					{
						ID:      "GPU-B",
						Index:   1,
						Count:   10,
						Devmem:  1024,
						Devcore: 100,
						Numa:    1,
						Mode:    "hami",
						Health:  true,
					},
				},
			},
		})
		podDevicesStale := device.PodDevices{
			"NVIDIA": device.PodSingleDevice{
				[]device.ContainerDevice{
					{Idx: 0, UUID: "GPU-A", Usedmem: 100, Usedcores: 10},
				},
			},
		}
		podMap := device.NewPodManager()
		podMap.AddPod(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{UID: "1111", Name: "stale-pod", Namespace: "default"},
		}, "node1", podDevicesStale)

		s := Scheduler{nodeManager: nodeMage, podManager: podMap}
		nodes := []string{"node1"}
		cachenodeMap, _, _, err := s.getNodesUsage(&nodes, nil)
		assert.NilError(t, err)
		v := (*cachenodeMap)["node1"]
		dev := v.Devices.DeviceLists[0].Device
		assert.Equal(t, "GPU-B", dev.ID)
		assert.Equal(t, int64(0), dev.Used)
		// A stale UUID must not poison unrelated healthy devices.
		// Health is per-device (checked individually in every vendor Fit loop).
		// Existing HAMi precedent: unknown-node pods are silently skipped with no
		// health change. The stale-UUID case follows the same minimal blast radius.
		assert.Assert(t, dev.Health, "stale UUID must not mark unrelated devices unhealthy")
	})

	t.Run("ValidOnly", func(t *testing.T) {
		nodeMage := newNodeManager()
		nodeMage.addNode("node1", &device.NodeInfo{
			ID: "node1",
			Node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "node1"},
			},
			Devices: map[string][]device.DeviceInfo{
				nvidia.NvidiaGPUDevice: {
					{
						ID:      "GPU-B",
						Index:   1,
						Count:   10,
						Devmem:  1024,
						Devcore: 100,
						Numa:    1,
						Mode:    "hami",
						Health:  true,
					},
				},
			},
		})
		podDevicesValid := device.PodDevices{
			"NVIDIA": device.PodSingleDevice{
				[]device.ContainerDevice{
					{Idx: 0, UUID: "GPU-B", Usedmem: 200, Usedcores: 20},
				},
			},
		}
		podMap := device.NewPodManager()
		podMap.AddPod(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{UID: "2222", Name: "valid-pod", Namespace: "default"},
		}, "node1", podDevicesValid)

		s := Scheduler{nodeManager: nodeMage, podManager: podMap}
		nodes := []string{"node1"}
		cachenodeMap, _, _, err := s.getNodesUsage(&nodes, nil)
		assert.NilError(t, err)
		v := (*cachenodeMap)["node1"]
		dev := v.Devices.DeviceLists[0].Device
		assert.Equal(t, "GPU-B", dev.ID)
		assert.Equal(t, int64(1), dev.Used)
		assert.Equal(t, int64(200), dev.Usedmem)
		assert.Equal(t, int64(20), dev.Usedcores)
		assert.Assert(t, dev.Health, "device health should be true for valid allocation")
	})

	t.Run("MixedStaleAndValid", func(t *testing.T) {
		nodeMage := newNodeManager()
		nodeMage.addNode("node1", &device.NodeInfo{
			ID: "node1",
			Node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "node1"},
			},
			Devices: map[string][]device.DeviceInfo{
				nvidia.NvidiaGPUDevice: {
					{
						ID:      "GPU-B",
						Index:   1,
						Count:   10,
						Devmem:  1024,
						Devcore: 100,
						Numa:    1,
						Mode:    "hami",
						Health:  true,
					},
				},
			},
		})
		podDevicesStale := device.PodDevices{
			"NVIDIA": device.PodSingleDevice{
				[]device.ContainerDevice{
					{Idx: 0, UUID: "GPU-A", Usedmem: 100, Usedcores: 10},
				},
			},
		}
		podDevicesValid := device.PodDevices{
			"NVIDIA": device.PodSingleDevice{
				[]device.ContainerDevice{
					{Idx: 0, UUID: "GPU-B", Usedmem: 200, Usedcores: 20},
				},
			},
		}
		podMap := device.NewPodManager()
		podMap.AddPod(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{UID: "1111", Name: "stale-pod", Namespace: "default"},
		}, "node1", podDevicesStale)
		podMap.AddPod(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{UID: "2222", Name: "valid-pod", Namespace: "default"},
		}, "node1", podDevicesValid)

		s := Scheduler{nodeManager: nodeMage, podManager: podMap}
		nodes := []string{"node1"}
		cachenodeMap, _, _, err := s.getNodesUsage(&nodes, nil)
		assert.NilError(t, err)
		v := (*cachenodeMap)["node1"]
		dev := v.Devices.DeviceLists[0].Device
		assert.Equal(t, "GPU-B", dev.ID)
		assert.Equal(t, int64(1), dev.Used)
		assert.Equal(t, int64(200), dev.Usedmem)
		assert.Equal(t, int64(20), dev.Usedcores)
		// GPU-B matched a valid allocation and must stay healthy.
		// The stale GPU-A reference from another pod must not contaminate GPU-B.
		assert.Assert(t, dev.Health, "stale UUID from another pod must not mark the valid device unhealthy")
	})

	// MultipleDevices explicitly documents and prevents regression to node-wide
	// health poisoning: two healthy GPUs on the node, one pod with a stale UUID.
	// Neither GPU should become unhealthy.
	t.Run("MultipleDevices", func(t *testing.T) {
		nodeMage := newNodeManager()
		nodeMage.addNode("node1", &device.NodeInfo{
			ID: "node1",
			Node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "node1"},
			},
			Devices: map[string][]device.DeviceInfo{
				nvidia.NvidiaGPUDevice: {
					{
						ID:      "GPU-A",
						Index:   0,
						Count:   10,
						Devmem:  1024,
						Devcore: 100,
						Numa:    0,
						Mode:    "hami",
						Health:  true,
					},
					{
						ID:      "GPU-B",
						Index:   1,
						Count:   10,
						Devmem:  1024,
						Devcore: 100,
						Numa:    0,
						Mode:    "hami",
						Health:  true,
					},
				},
			},
		})
		// The pod references GPU-GHOST which does not exist in the node inventory.
		podDevicesStale := device.PodDevices{
			"NVIDIA": device.PodSingleDevice{
				[]device.ContainerDevice{
					{Idx: 0, UUID: "GPU-GHOST", Usedmem: 512, Usedcores: 50},
				},
			},
		}
		podMap := device.NewPodManager()
		podMap.AddPod(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{UID: "3333", Name: "ghost-pod", Namespace: "default"},
		}, "node1", podDevicesStale)

		s := Scheduler{nodeManager: nodeMage, podManager: podMap}
		nodes := []string{"node1"}
		cachenodeMap, _, _, err := s.getNodesUsage(&nodes, nil)
		assert.NilError(t, err)
		v := (*cachenodeMap)["node1"]
		assert.Equal(t, 2, len(v.Devices.DeviceLists))
		for _, dl := range v.Devices.DeviceLists {
			d := dl.Device
			// Neither GPU-A nor GPU-B should have had their health changed.
			// Regressing to the old for-loop would set both to false here.
			assert.Assert(t, d.Health,
				"device %s must remain healthy: a stale UUID must not trigger node-wide health poisoning", d.ID)
			// The stale UUID was not matched, so no usage should be counted.
			assert.Equal(t, int64(0), d.Used)
		}
	})
}

// test case matrix
/**
| node policy|  gpu policy| node num | per node device | pod use device | device use info           | result       |
|------------|------------|----------|-----------------|----------------|---------------------------|--------------|
| binpack    |  binpack	  | 2        |  2              |  1             ｜device1: 25%,device4: 75% ｜ node2-device4|
| binpack    |  spread	  | 2        |  2              |  1             ｜device1: 25%,device4: 75% ｜ node2-device3|
| spread     |  binpack	  | 2        |  2              |  1             ｜device1: 25%,device4: 75% ｜ node1-device1|
| spread     |  spread	  | 2        |  2              |  1             ｜device1: 25%,device4: 75% ｜ node1-device2|
test case matrix.
*/
func Test_Filter(t *testing.T) {
	s := NewScheduler()
	t.Cleanup(func() { close(s.stopCh) })
	client.KubeClient = fake.NewClientset()
	s.kubeClient = client.KubeClient
	informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour*1)
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	informer := informerFactory.Core().V1().Pods().Informer()
	informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    s.onAddPod,
		UpdateFunc: s.onUpdatePod,
		DeleteFunc: s.onDelPod,
	})
	informerFactory.Start(s.stopCh)
	informerFactory.WaitForCacheSync(s.stopCh)
	s.addAllEventHandlers()
	sConfig := &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "hami.io/gpu",
			ResourceMemoryName:           "hami.io/gpumem",
			ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
			ResourceCoreName:             "hami.io/gpucores",
			DefaultMemory:                0,
			DefaultCores:                 0,
			DefaultGPUNum:                1,
		},
	}

	if err := config.InitDevicesWithConfig(sConfig); err != nil {
		klog.Fatalf("Failed to initialize devices with config: %v", err)
	}
	pod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod1",
			UID:  "uuid1",
			Annotations: map[string]string{
				util.DeviceBindPhase: util.DeviceBindSuccess,
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "node1",
			Containers: []corev1.Container{
				{
					Name:  "gpu-burn",
					Image: "chrstnhntschl/gpu_burn",
					Args:  []string{"6000"},
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"hami.io/gpu":      *resource.NewQuantity(1, resource.BinarySI),
							"hami.io/gpucores": *resource.NewQuantity(25, resource.BinarySI),
							"hami.io/gpumem":   *resource.NewQuantity(2000, resource.BinarySI),
						},
					},
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodSucceeded,
		},
	}
	pod2 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod2",
			UID:  "uuid2",
			Annotations: map[string]string{
				util.DeviceBindPhase: util.DeviceBindSuccess,
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "node2",
			Containers: []corev1.Container{
				{
					Name:  "gpu-burn",
					Image: "chrstnhntschl/gpu_burn",
					Args:  []string{"6000"},
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"hami.io/gpu":      *resource.NewQuantity(1, resource.BinarySI),
							"hami.io/gpucores": *resource.NewQuantity(75, resource.BinarySI),
							"hami.io/gpumem":   *resource.NewQuantity(6000, resource.BinarySI),
						},
					},
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodSucceeded,
		},
	}
	pod3 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod3",
			UID:  "uuid3",
		},
		Spec: corev1.PodSpec{
			NodeName: "node2",
			Containers: []corev1.Container{
				{
					Name:  "gpu-burn",
					Image: "chrstnhntschl/gpu_burn",
					Args:  []string{"6000"},
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{},
					},
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodSucceeded,
		},
	}
	client.KubeClient.CoreV1().Pods(pod1.Namespace).Create(context.Background(), pod1, metav1.CreateOptions{})
	client.KubeClient.CoreV1().Pods(pod2.Namespace).Create(context.Background(), pod2, metav1.CreateOptions{})
	client.KubeClient.CoreV1().Pods(pod3.Namespace).Create(context.Background(), pod3, metav1.CreateOptions{})

	initNode := func() {
		nodes, _ := s.ListNodes()
		for index := range nodes {
			s.rmNodeDevices(index, nvidia.NvidiaGPUDevice)
		}
		pods, _ := s.podManager.ListPodsUID()
		for index := range pods {
			s.podManager.DelPod(pods[index])
		}

		s.addNode("node1", &device.NodeInfo{
			ID:   "node1",
			Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}},
			Devices: map[string][]device.DeviceInfo{
				nvidia.NvidiaGPUDevice: {{
					ID:           "device1",
					Index:        0,
					Count:        10,
					Devmem:       8000,
					Devcore:      100,
					Numa:         0,
					Mode:         "hami",
					Type:         nvidia.NvidiaGPUDevice,
					Health:       true,
					DeviceVendor: nvidia.NvidiaGPUDevice,
				},
					{
						ID:           "device2",
						Index:        1,
						Count:        10,
						Devmem:       8000,
						Devcore:      100,
						Numa:         0,
						Type:         nvidia.NvidiaGPUDevice,
						Health:       true,
						DeviceVendor: nvidia.NvidiaGPUDevice,
					}},
			},
		})
		s.addNode("node2", &device.NodeInfo{
			ID:   "node2",
			Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node2"}},
			Devices: map[string][]device.DeviceInfo{
				nvidia.NvidiaGPUDevice: {{
					ID:           "device3",
					Index:        0,
					Count:        10,
					Devmem:       8000,
					Devcore:      100,
					Numa:         0,
					Mode:         "hami",
					Type:         nvidia.NvidiaGPUDevice,
					Health:       true,
					DeviceVendor: nvidia.NvidiaGPUDevice,
				},
					{
						ID:           "device4",
						Index:        1,
						Count:        10,
						Devmem:       8000,
						Devcore:      100,
						Numa:         0,
						Type:         nvidia.NvidiaGPUDevice,
						Health:       true,
						DeviceVendor: nvidia.NvidiaGPUDevice,
					}},
			},
		})
		s.podManager.AddPod(pod1, "node1", device.PodDevices{
			nvidia.NvidiaGPUDevice: device.PodSingleDevice{
				{
					{
						Idx:       0,
						UUID:      "device1",
						Type:      nvidia.NvidiaGPUDevice,
						Usedmem:   2000,
						Usedcores: 25,
					},
				},
			},
		})
		s.podManager.AddPod(pod2, "node2", device.PodDevices{
			nvidia.NvidiaGPUDevice: device.PodSingleDevice{
				{
					{
						Idx:       0,
						UUID:      "device4",
						Type:      nvidia.NvidiaGPUDevice,
						Usedmem:   6000,
						Usedcores: 75,
					},
				},
			},
		})
	}

	tests := []struct {
		name                       string
		args                       extenderv1.ExtenderArgs
		want                       *extenderv1.ExtenderFilterResult
		wantPodAnnotationDeviceIDs []string
		wantErr                    error
	}{
		{
			name: "node use binpack gpu use binpack policy",
			args: extenderv1.ExtenderArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test1",
						UID:  "test1-uid1",
						Annotations: map[string]string{
							util.GPUSchedulerPolicyAnnotationKey:  util.GPUSchedulerPolicyBinpack.String(),
							util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicyBinpack.String(),
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "gpu-burn",
								Image: "chrstnhntschl/gpu_burn",
								Args:  []string{"6000"},
								Resources: corev1.ResourceRequirements{
									Limits: corev1.ResourceList{
										"hami.io/gpu":      *resource.NewQuantity(1, resource.BinarySI),
										"hami.io/gpucores": *resource.NewQuantity(20, resource.BinarySI),
										"hami.io/gpumem":   *resource.NewQuantity(1000, resource.BinarySI),
									},
								},
							},
						},
					},
				},
				NodeNames: &[]string{"node1", "node2"},
			},
			wantErr: nil,
			want: &extenderv1.ExtenderFilterResult{
				NodeNames: &[]string{"node2"},
			},
			wantPodAnnotationDeviceIDs: []string{"device4"},
		},
		{
			name: "pod with init containers fits correctly using max resource logic (Binpack)",
			args: extenderv1.ExtenderArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-init-containers",
						UID:  "test-init-uid",
						Annotations: map[string]string{
							util.GPUSchedulerPolicyAnnotationKey:  util.GPUSchedulerPolicyBinpack.String(),
							util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicyBinpack.String(),
						},
					},
					Spec: corev1.PodSpec{
						InitContainers: []corev1.Container{
							{
								Name:  "init-1",
								Image: "busybox",
								Resources: corev1.ResourceRequirements{
									Limits: corev1.ResourceList{
										"hami.io/gpu":      *resource.NewQuantity(1, resource.BinarySI),
										"hami.io/gpucores": *resource.NewQuantity(20, resource.BinarySI),
										"hami.io/gpumem":   *resource.NewQuantity(5000, resource.BinarySI),
									},
								},
							},
						},
						Containers: []corev1.Container{
							{
								Name:  "app-1",
								Image: "chrstnhntschl/gpu_burn",
								Resources: corev1.ResourceRequirements{
									Limits: corev1.ResourceList{
										"hami.io/gpu":      *resource.NewQuantity(1, resource.BinarySI),
										"hami.io/gpucores": *resource.NewQuantity(20, resource.BinarySI),
										"hami.io/gpumem":   *resource.NewQuantity(4000, resource.BinarySI),
									},
								},
							},
						},
					},
				},
				NodeNames: &[]string{"node1", "node2"},
			},
			wantErr: nil,
			want: &extenderv1.ExtenderFilterResult{
				NodeNames: &[]string{"node2"},
			},
			wantPodAnnotationDeviceIDs: []string{"device3"},
		},
		{
			name: "node use binpack gpu use spread policy",
			args: extenderv1.ExtenderArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test2",
						UID:  "test2-uid2",
						Annotations: map[string]string{
							util.GPUSchedulerPolicyAnnotationKey:  util.GPUSchedulerPolicySpread.String(),
							util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicyBinpack.String(),
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "gpu-burn",
								Image: "chrstnhntschl/gpu_burn",
								Args:  []string{"6000"},
								Resources: corev1.ResourceRequirements{
									Limits: corev1.ResourceList{
										"hami.io/gpu":      *resource.NewQuantity(1, resource.BinarySI),
										"hami.io/gpucores": *resource.NewQuantity(20, resource.BinarySI),
										"hami.io/gpumem":   *resource.NewQuantity(1000, resource.BinarySI),
									},
								},
							},
						},
					},
				},
				NodeNames: &[]string{"node1", "node2"},
			},
			wantErr: nil,
			want: &extenderv1.ExtenderFilterResult{
				NodeNames: &[]string{"node2"},
			},
			wantPodAnnotationDeviceIDs: []string{"device3", "device4"}, // Both are acceptable due to tie
		},
		{
			name: "node use spread gpu use binpack policy",
			args: extenderv1.ExtenderArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test3",
						UID:  "test3-uid3",
						Annotations: map[string]string{
							util.GPUSchedulerPolicyAnnotationKey:  util.GPUSchedulerPolicyBinpack.String(),
							util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicySpread.String(),
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "gpu-burn",
								Image: "chrstnhntschl/gpu_burn",
								Args:  []string{"6000"},
								Resources: corev1.ResourceRequirements{
									Limits: corev1.ResourceList{
										"hami.io/gpu":      *resource.NewQuantity(1, resource.BinarySI),
										"hami.io/gpucores": *resource.NewQuantity(20, resource.BinarySI),
										"hami.io/gpumem":   *resource.NewQuantity(1000, resource.BinarySI),
									},
								},
							},
						},
					},
				},
				NodeNames: &[]string{"node1", "node2"},
			},
			wantErr: nil,
			want: &extenderv1.ExtenderFilterResult{
				NodeNames: &[]string{"node1"},
			},
			wantPodAnnotationDeviceIDs: []string{"device1"},
		},
		{
			name: "node use spread gpu use spread policy",
			args: extenderv1.ExtenderArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test4",
						UID:  "test4-uid4",
						Annotations: map[string]string{
							util.GPUSchedulerPolicyAnnotationKey:  util.GPUSchedulerPolicySpread.String(),
							util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicySpread.String(),
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "gpu-burn",
								Image: "chrstnhntschl/gpu_burn",
								Args:  []string{"6000"},
								Resources: corev1.ResourceRequirements{
									Limits: corev1.ResourceList{
										"hami.io/gpu":      *resource.NewQuantity(1, resource.BinarySI),
										"hami.io/gpucores": *resource.NewQuantity(20, resource.BinarySI),
										"hami.io/gpumem":   *resource.NewQuantity(1000, resource.BinarySI),
									},
								},
							},
						},
					},
				},
				NodeNames: &[]string{"node1", "node2"},
			},
			wantErr: nil,
			want: &extenderv1.ExtenderFilterResult{
				NodeNames: &[]string{"node1"},
			},
			wantPodAnnotationDeviceIDs: []string{"device2"},
		},
	}

	successfulFilters := 0
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			initNode()
			client.KubeClient.CoreV1().Pods(test.args.Pod.Namespace).Create(context.Background(), test.args.Pod, metav1.CreateOptions{})
			got, gotErr := s.Filter(test.args)
			assert.DeepEqual(t, test.wantErr, gotErr)
			assert.DeepEqual(t, test.want, got)
			getPod, _ := client.KubeClient.CoreV1().Pods(test.args.Pod.Namespace).Get(context.Background(), test.args.Pod.Name, metav1.GetOptions{})
			podDevices, _ := device.DecodePodDevices(device.SupportDevices, getPod.Annotations)

			actualUUID := podDevices["NVIDIA"][0][0].UUID

			if !slices.Contains(test.wantPodAnnotationDeviceIDs, actualUUID) {
				t.Errorf("expected one of %v, got %s", test.wantPodAnnotationDeviceIDs, actualUUID)
			}
			successfulFilters++
			require.NoError(t, promtestutil.CollectAndCompare(s.GetAllocationMetrics(), strings.NewReader(fmt.Sprintf(`
# HELP hami_scheduler_allocations_total Successful HAMi device allocations.
# TYPE hami_scheduler_allocations_total counter
hami_scheduler_allocations_total{device_type="NVIDIA",failure_reason="none",phase="filter"} %d
`, successfulFilters)), "hami_scheduler_allocations_total"))
		})
	}
}

func TestSchedulerOnDelQuotaClearsLimitFromTombstone(t *testing.T) {
	const namespace = "quota-tombstone-test"

	s := NewScheduler()

	nvidiaDevice, ok := device.GetDevices()[nvidia.NvidiaGPUDevice]
	require.True(t, ok, "NVIDIA device should be registered")

	resourceName := nvidiaDevice.GetResourceNames().ResourceMemoryName
	require.NotEmpty(t, resourceName, "NVIDIA memory resource name should not be empty")

	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gpu-quota",
			Namespace: namespace,
		},
		Spec: corev1.ResourceQuotaSpec{
			Hard: corev1.ResourceList{
				corev1.ResourceName("limits." + resourceName): *resource.NewQuantity(1024, resource.BinarySI),
			},
		},
	}

	s.onAddQuota(quota)
	t.Cleanup(func() {
		s.onDelQuota(quota)
	})

	quotas := s.quotaManager.GetResourceQuota()
	namespaceQuota, ok := quotas[namespace]
	require.True(t, ok)
	require.Equal(t, int64(1024), (*namespaceQuota)[resourceName].Limit)

	s.onDelQuota(cache.DeletedFinalStateUnknown{
		Key: namespace + "/" + quota.Name,
		Obj: quota,
	})

	quotas = s.quotaManager.GetResourceQuota()
	namespaceQuota, ok = quotas[namespace]
	require.True(t, ok)
	require.Equal(t, int64(0), (*namespaceQuota)[resourceName].Limit)
}

func TestSchedulerOnDelQuotaIgnoresInvalidObjects(t *testing.T) {
	const namespace = "invalid-quota-delete-test"

	s := NewScheduler()

	nvidiaDevice, ok := device.GetDevices()[nvidia.NvidiaGPUDevice]
	require.True(t, ok, "NVIDIA device should be registered")

	resourceName := nvidiaDevice.GetResourceNames().ResourceMemoryName
	require.NotEmpty(t, resourceName)

	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gpu-quota",
			Namespace: namespace,
		},
		Spec: corev1.ResourceQuotaSpec{
			Hard: corev1.ResourceList{
				corev1.ResourceName("limits." + resourceName): *resource.NewQuantity(1024, resource.BinarySI),
			},
		},
	}

	s.onAddQuota(quota)
	t.Cleanup(func() {
		s.onDelQuota(quota)
	})

	quotas := s.quotaManager.GetResourceQuota()
	namespaceQuota, ok := quotas[namespace]
	require.True(t, ok)
	expectedLimit := (*namespaceQuota)[resourceName].Limit

	tests := []struct {
		name string
		obj  any
	}{
		{
			name: "tombstone containing non-quota object",
			obj: cache.DeletedFinalStateUnknown{
				Key: "test/invalid",
				Obj: struct{}{},
			},
		},
		{
			name: "unknown delete object",
			obj:  struct{}{},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.NotPanics(t, func() {
				s.onDelQuota(test.obj)
			})

			currentQuotas := s.quotaManager.GetResourceQuota()
			currentNamespaceQuota, ok := currentQuotas[namespace]
			require.True(t, ok)
			require.Equal(t, expectedLimit, (*currentNamespaceQuota)[resourceName].Limit)
		})
	}
}

func TestSchedulerOnDelNodeCleansLockDirectNode(t *testing.T) {
	nodelockutil.ResetNodeLocksForTest()
	t.Cleanup(nodelockutil.ResetNodeLocksForTest)
	const nodeName = "node-direct"
	nodelockutil.EnsureNodeLockForTest(nodeName)
	require.Equal(t, 1, nodelockutil.NodeLockCountForTest())

	s := NewScheduler()
	select {
	case <-s.nodeNotify:
	default:
	}

	s.onDelNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}})

	select {
	case <-s.nodeNotify:
	case <-time.After(time.Second):
		t.Fatal("expected node notification on delete")
	}

	require.Equal(t, 0, nodelockutil.NodeLockCountForTest())
}

func TestSchedulerOnDelNodeCleansLockFromTombstone(t *testing.T) {
	nodelockutil.ResetNodeLocksForTest()
	t.Cleanup(nodelockutil.ResetNodeLocksForTest)
	const nodeName = "node-tomb"
	nodelockutil.EnsureNodeLockForTest(nodeName)
	require.Equal(t, 1, nodelockutil.NodeLockCountForTest())

	s := NewScheduler()

	s.onDelNode(cache.DeletedFinalStateUnknown{Obj: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}})

	select {
	case <-s.nodeNotify:
	case <-time.After(time.Second):
		t.Fatal("expected node notification from tombstone delete")
	}

	require.Equal(t, 0, nodelockutil.NodeLockCountForTest())
}

func TestSchedulerOnDelNodeIgnoresNonNodeObjects(t *testing.T) {
	nodelockutil.ResetNodeLocksForTest()
	t.Cleanup(nodelockutil.ResetNodeLocksForTest)
	nodelockutil.EnsureNodeLockForTest("keep-node")
	initial := nodelockutil.NodeLockCountForTest()

	s := NewScheduler()

	s.onDelNode(cache.DeletedFinalStateUnknown{Obj: struct{}{}})
	select {
	case <-s.nodeNotify:
	case <-time.After(time.Second):
		t.Fatal("expected notification for tombstone with non-node")
	}

	s.onDelNode(struct{}{})
	select {
	case <-s.nodeNotify:
	case <-time.After(time.Second):
		t.Fatal("expected notification for unknown object delete")
	}

	require.Equal(t, initial, nodelockutil.NodeLockCountForTest())
}

// Test_register_RemovesObsoleteHandshake checks that register() deletes the
// handshake annotations an older scheduler left behind, including on a node
// that has none of the device in question.
func Test_register_RemovesObsoleteHandshake(t *testing.T) {
	previousDevices := device.DevicesMap
	previousHygon := [3]string{hygon.HygonResourceCount, hygon.HygonResourceMemory, hygon.HygonResourceCores}
	t.Cleanup(func() {
		device.DevicesMap = previousDevices
		hygon.HygonResourceCount, hygon.HygonResourceMemory, hygon.HygonResourceCores = previousHygon[0], previousHygon[1], previousHygon[2]
	})
	device.DevicesMap = map[string]device.Devices{
		nvidia.NvidiaGPUDevice: nvidia.InitNvidiaDevice(nvidia.NvidiaConfig{ResourceCountName: "nvidia.com/gpu"}),
		hygon.HygonHCUDevice:   hygon.InitHCUDevice(hygon.HygonConfig{ResourcePrefix: "hcu"}),
	}

	client.KubeClient = fake.NewClientset()
	s := NewScheduler()
	s.kubeClient = client.KubeClient
	informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.nodeLister = informerFactory.Core().V1().Nodes().Lister()
	s.podLister = informerFactory.Core().V1().Pods().Lister()

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node",
			Annotations: map[string]string{
				"hami.io/node-handshake":     "Requesting_2025-06-13 09:07:40",
				"hami.io/node-handshake-hcu": "Requesting_2025-06-13 09:07:40",
			},
		},
	}
	_, err := client.KubeClient.CoreV1().Nodes().Create(context.TODO(), node, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, informerFactory.Core().V1().Nodes().Informer().GetIndexer().Add(node))

	s.register(labels.Everything())

	got, err := client.KubeClient.CoreV1().Nodes().Get(context.TODO(), "node", metav1.GetOptions{})
	require.NoError(t, err)
	for _, key := range []string{"hami.io/node-handshake", "hami.io/node-handshake-hcu"} {
		_, ok := got.Annotations[key]
		require.False(t, ok, "annotation %s should have been removed", key)
	}
}

func Test_register_RegistersTecoriginNode(t *testing.T) {
	// Regression test: the tecorigin backend used to report "no update needed"
	// for every healthy node, so register() skipped addNode and Filter answered
	// "node unregistered" for every pod requesting tecorigin.com/gpucore.
	previousDevices := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = previousDevices })
	device.DevicesMap = map[string]device.Devices{
		tecorigin.TecoDevice: tecorigin.InitTecoDevice(tecorigin.TecoConfig{ResourceCountName: "tecorigin.com/gpucore"}),
	}

	client.KubeClient = fake.NewClientset()
	s := NewScheduler()
	s.kubeClient = client.KubeClient
	informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.nodeLister = informerFactory.Core().V1().Nodes().Lister()
	s.podLister = informerFactory.Core().V1().Pods().Lister()

	// The node annotation is HAMi's node-device CSV; register() must read it and
	// put the node in the cache, otherwise Filter reports "node unregistered".
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "teco-register-node",
			Annotations: map[string]string{
				"hami.io/node-tecorigin-register": "SN123432552,4,15296,15,Tecorigin,0,true,0,hami-core:",
			},
		},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				"tecorigin.com/gpucore": resource.MustParse("4"),
			},
		},
	}
	_, err := client.KubeClient.CoreV1().Nodes().Create(context.TODO(), node, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, informerFactory.Core().V1().Nodes().Informer().GetIndexer().Add(node))

	s.register(labels.Everything())

	got, err := s.GetNode("teco-register-node")
	require.NoError(t, err, "node must be in the scheduler cache, otherwise Filter reports node unregistered")
	require.Contains(t, got.Devices, tecorigin.TecoCommonWord)
	require.Len(t, got.Devices[tecorigin.TecoCommonWord], 1)
	require.Equal(t, "SN123432552", got.Devices[tecorigin.TecoCommonWord][0].ID)
	require.Equal(t, int64(0b1111), got.Devices[tecorigin.TecoCommonWord][0].Devcore)
}

func Test_register_InitsOutcomeMetricsForNodeDevices(t *testing.T) {
	previousDevices := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = previousDevices })
	device.DevicesMap = map[string]device.Devices{
		nvidia.NvidiaGPUDevice: nvidia.InitNvidiaDevice(nvidia.NvidiaConfig{}),
		tecorigin.TecoDevice:   tecorigin.InitTecoDevice(tecorigin.TecoConfig{ResourceCountName: "tecorigin.com/gpucore"}),
	}

	client.KubeClient = fake.NewClientset()
	s := NewScheduler()
	s.kubeClient = client.KubeClient
	informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.nodeLister = informerFactory.Core().V1().Nodes().Lister()
	s.podLister = informerFactory.Core().V1().Pods().Lister()

	// The node only has Tecorigin devices.
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "teco-metrics-node",
			Annotations: map[string]string{
				"hami.io/node-tecorigin-register": "SN123432552,4,15296,15,Tecorigin,0,true,0,hami-core:",
			},
		},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				"tecorigin.com/gpucore": resource.MustParse("4"),
			},
		},
	}
	_, err := client.KubeClient.CoreV1().Nodes().Create(context.TODO(), node, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, informerFactory.Core().V1().Nodes().Informer().GetIndexer().Add(node))

	s.register(labels.Everything())

	require.Equal(t, 3, promtestutil.CollectAndCount(s.GetAllocationMetrics(), "hami_scheduler_allocations_total"))
	require.Equal(t, 30, promtestutil.CollectAndCount(s.GetAllocationMetrics(), "hami_scheduler_allocation_failures_total"))
	require.NoError(t, promtestutil.CollectAndCompare(s.GetAllocationMetrics(), strings.NewReader(`
# HELP hami_scheduler_allocations_total Successful HAMi device allocations.
# TYPE hami_scheduler_allocations_total counter
hami_scheduler_allocations_total{device_type="Tecorigin",failure_reason="none",phase="allocate"} 0
hami_scheduler_allocations_total{device_type="Tecorigin",failure_reason="none",phase="bind"} 0
hami_scheduler_allocations_total{device_type="Tecorigin",failure_reason="none",phase="filter"} 0
`), "hami_scheduler_allocations_total"))
}

func Test_RegisterFromNodeAnnotations_NIL(t *testing.T) {
	// Define a helper function to create a scheduler with a node that has nil annotations.
	createSchedulerWithNilAnnotations := func() *Scheduler {
		s := NewScheduler()
		s.stopCh = make(chan struct{})
		s.nodeNotify = make(chan struct{})

		client.KubeClient = fake.NewClientset()
		s.kubeClient = client.KubeClient

		informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
		s.nodeLister = informerFactory.Core().V1().Nodes().Lister()

		// Create a node without annotations (nil annotations)
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-nil-annotations",
			},
		}

		// Create the node and add it to the indexer
		_, err := s.kubeClient.CoreV1().Nodes().Create(context.TODO(), node, metav1.CreateOptions{})
		if err != nil {
			t.Fatalf("failed to create node: %v", err)
		}
		err = informerFactory.Core().V1().Nodes().Informer().GetIndexer().Add(node)
		if err != nil {
			t.Fatalf("failed to add node to indexer: %v", err)
		}

		// Start informer factory to sync cache
		informerFactory.Start(s.stopCh)

		// Check if cache sync was successful
		_ = informerFactory.WaitForCacheSync(s.stopCh)

		return s
	}

	tests := []struct {
		name      string
		Scheduler *Scheduler
		want      func(*corev1.Node) bool
	}{
		{
			name:      "test nil annotations handling",
			Scheduler: createSchedulerWithNilAnnotations(),
			want: func(node *corev1.Node) bool {
				if node == nil {
					t.Errorf("node is nil")
					return false
				}

				// The scheduler no longer writes handshake annotations, so a
				// node that had none must still have none.
				for _, key := range []string{"hami.io/node-handshake", "hami.io/node-handshake-hcu"} {
					if value, ok := node.Annotations[key]; ok {
						t.Errorf("unexpected annotation %s=%q", key, value)
						return false
					}
				}
				return true
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("Recovered from panic: %v", r)
				}
			}()

			// Ensure scheduler starts before running the test
			time.AfterFunc(5*time.Second, func() {
				close(test.Scheduler.stopCh)
			})

			// Notify node annotations after a short delay to ensure scheduler is ready
			go func() {
				time.Sleep(100 * time.Millisecond) // Give some time for scheduler to start
				test.Scheduler.nodeNotify <- struct{}{}
			}()

			// Invoke the method to test
			test.Scheduler.RegisterFromNodeAnnotations()

			// Get the node to verify annotations
			node, err := test.Scheduler.kubeClient.CoreV1().Nodes().Get(context.TODO(), "node-nil-annotations", metav1.GetOptions{})
			require.NoError(t, err) // Use require to fail fast on error
			require.NotNil(t, node) // Ensure node is not nil

			// Verify the annotations
			if !test.want(node) {
				t.Errorf("annotations validation failed")
			}
		})
	}
}

type registerMockDevice struct {
	nodeDevices        []*device.DeviceInfo
	getNodeErr         error
	getNodeDevicesFunc func(node corev1.Node) ([]*device.DeviceInfo, error)
	health             bool
	needUpdate         bool
	nodeCleanedUp      int
}

func (m *registerMockDevice) CommonWord() string { return "mock-vendor" }
func (m *registerMockDevice) MutateAdmission(_ *corev1.Container, _ *corev1.Pod) (bool, error) {
	return false, nil
}
func (m *registerMockDevice) CheckHealth(_ string, _ *corev1.Node) (bool, bool) {
	return m.health, m.needUpdate
}
func (m *registerMockDevice) NodeCleanUp(_ string) error {
	m.nodeCleanedUp++
	return nil
}
func (m *registerMockDevice) GetResourceNames() device.ResourceNames { return device.ResourceNames{} }
func (m *registerMockDevice) GetNodeDevices(node corev1.Node) ([]*device.DeviceInfo, error) {
	if m.getNodeDevicesFunc != nil {
		return m.getNodeDevicesFunc(node)
	}
	return m.nodeDevices, m.getNodeErr
}
func (m *registerMockDevice) LockNode(_ *corev1.Node, _ *corev1.Pod) error        { return nil }
func (m *registerMockDevice) ReleaseNodeLock(_ *corev1.Node, _ *corev1.Pod) error { return nil }
func (m *registerMockDevice) GenerateResourceRequests(_ *corev1.Container) (device.ContainerDeviceRequest, error) {
	return device.ContainerDeviceRequest{}, nil
}
func (m *registerMockDevice) PatchAnnotations(_ *corev1.Pod, _ *map[string]string, _ device.PodDevices) map[string]string {
	return nil
}
func (m *registerMockDevice) ScoreNode(_ *corev1.Node, _ device.PodSingleDevice, _ []*device.DeviceUsage, _ string) float32 {
	return 0
}
func (m *registerMockDevice) AddResourceUsage(_ *corev1.Pod, _ *device.DeviceUsage, _ *device.ContainerDevice) error {
	return nil
}
func (m *registerMockDevice) Fit(_ []*device.DeviceUsage, _ device.ContainerDeviceRequest, _ *corev1.Pod, _ *device.NodeInfo, _ *device.PodDevices) (bool, map[string]device.ContainerDevices, string) {
	return false, nil, ""
}

func TestRegisterSkipsCleanupForUntrackedVendor(t *testing.T) {
	oldDevicesMap := device.DevicesMap
	defer func() { device.DevicesMap = oldDevicesMap }()

	mockDev := &registerMockDevice{
		nodeDevices: []*device.DeviceInfo{},
		health:      false,
		needUpdate:  true,
	}
	device.DevicesMap = map[string]device.Devices{
		"mock-vendor": mockDev,
	}

	s := NewScheduler()
	s.stopCh = make(chan struct{})
	t.Cleanup(func() { close(s.stopCh) })
	client.KubeClient = fake.NewClientset()
	s.kubeClient = client.KubeClient

	t.Setenv("POD_NAMESPACE", "default")
	t.Setenv("POD_NAME", "scheduler-0")

	informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	s.nodeLister = informerFactory.Core().V1().Nodes().Lister()

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-1",
		},
	}
	_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
	require.NoError(t, err)
	err = informerFactory.Core().V1().Nodes().Informer().GetIndexer().Add(node)
	require.NoError(t, err)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scheduler-0",
			Namespace: "default",
			Labels: map[string]string{
				util.HAMiComponentLabel: util.HAMiComponentScheduler,
			},
		},
	}
	_, err = client.KubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)
	err = informerFactory.Core().V1().Pods().Informer().GetIndexer().Add(pod)
	require.NoError(t, err)

	informerFactory.Start(s.stopCh)
	informerFactory.WaitForCacheSync(s.stopCh)

	s.addNode("node-1", &device.NodeInfo{
		ID:   "node-1",
		Node: node.DeepCopy(),
		Devices: map[string][]device.DeviceInfo{
			nvidia.NvidiaGPUDevice: {{
				ID:           "GPU-0",
				Index:        0,
				Count:        1,
				Devmem:       1024,
				Devcore:      100,
				Type:         nvidia.NvidiaGPUDevice,
				Health:       true,
				DeviceVendor: nvidia.NvidiaGPUDevice,
			}},
		},
	})

	atomic.StoreUint32(&s.started, 1)
	s.register(labels.Everything())

	assert.Equal(t, mockDev.nodeCleanedUp, 0)

	nodeInfo, err := s.GetNode("node-1")
	require.NoError(t, err)
	_, ok := nodeInfo.Devices[nvidia.NvidiaGPUDevice]
	assert.Equal(t, ok, true)
	_, ok = nodeInfo.Devices["mock-vendor"]
	assert.Equal(t, ok, false)
}

func TestRegisterHealthReconciliationOnDiscoveryError_Unhealthy(t *testing.T) {
	oldDevicesMap := device.DevicesMap
	defer func() { device.DevicesMap = oldDevicesMap }()

	mockDev := &registerMockDevice{
		nodeDevices: nil,
		getNodeErr:  errors.New("device discovery error"),
		health:      false,
		needUpdate:  false,
	}
	device.DevicesMap = map[string]device.Devices{
		"mock-vendor": mockDev,
	}

	s := NewScheduler()
	s.stopCh = make(chan struct{})
	t.Cleanup(func() { close(s.stopCh) })
	client.KubeClient = fake.NewClientset()
	s.kubeClient = client.KubeClient

	t.Setenv("POD_NAMESPACE", "default")
	t.Setenv("POD_NAME", "scheduler-0")

	informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	s.nodeLister = informerFactory.Core().V1().Nodes().Lister()

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-1",
		},
	}
	_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
	require.NoError(t, err)
	err = informerFactory.Core().V1().Nodes().Informer().GetIndexer().Add(node)
	require.NoError(t, err)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scheduler-0",
			Namespace: "default",
			Labels: map[string]string{
				util.HAMiComponentLabel: util.HAMiComponentScheduler,
			},
		},
	}
	_, err = client.KubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)
	err = informerFactory.Core().V1().Pods().Informer().GetIndexer().Add(pod)
	require.NoError(t, err)

	informerFactory.Start(s.stopCh)
	informerFactory.WaitForCacheSync(s.stopCh)

	// Pre-populate scheduler cache with mock-vendor device
	s.addNode("node-1", &device.NodeInfo{
		ID:   "node-1",
		Node: node.DeepCopy(),
		Devices: map[string][]device.DeviceInfo{
			"mock-vendor": {{
				ID:           "MOCK-0",
				Index:        0,
				Count:        1,
				Devmem:       1024,
				Devcore:      100,
				Type:         "mock-vendor",
				Health:       true,
				DeviceVendor: "mock-vendor",
			}},
		},
	})

	atomic.StoreUint32(&s.started, 1)
	s.register(labels.Everything())

	assert.Equal(t, 1, mockDev.nodeCleanedUp, "NodeCleanUp should be invoked when device is unhealthy even on discovery error")

	// mock-vendor was the only vendor on node-1; rmNodeDevices deletes the node
	// entry entirely when no vendors remain. GetNode must return an error.
	_, err = s.GetNode("node-1")
	assert.ErrorContains(t, err, "not found", "node-1 should be removed from scheduler cache after last vendor cleanup")
}

func TestRegisterHealthReconciliationOnDiscoveryError_Healthy(t *testing.T) {
	oldDevicesMap := device.DevicesMap
	defer func() { device.DevicesMap = oldDevicesMap }()

	mockDev := &registerMockDevice{
		nodeDevices: nil,
		getNodeErr:  errors.New("transient discovery error"),
		health:      true,
		needUpdate:  false,
	}
	device.DevicesMap = map[string]device.Devices{
		"mock-vendor": mockDev,
	}

	s := NewScheduler()
	s.stopCh = make(chan struct{})
	t.Cleanup(func() { close(s.stopCh) })
	client.KubeClient = fake.NewClientset()
	s.kubeClient = client.KubeClient

	t.Setenv("POD_NAMESPACE", "default")
	t.Setenv("POD_NAME", "scheduler-0")

	informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	s.nodeLister = informerFactory.Core().V1().Nodes().Lister()

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-1",
		},
	}
	_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
	require.NoError(t, err)
	err = informerFactory.Core().V1().Nodes().Informer().GetIndexer().Add(node)
	require.NoError(t, err)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scheduler-0",
			Namespace: "default",
			Labels: map[string]string{
				util.HAMiComponentLabel: util.HAMiComponentScheduler,
			},
		},
	}
	_, err = client.KubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)
	err = informerFactory.Core().V1().Pods().Informer().GetIndexer().Add(pod)
	require.NoError(t, err)

	informerFactory.Start(s.stopCh)
	informerFactory.WaitForCacheSync(s.stopCh)

	// Pre-populate scheduler cache with mock-vendor device
	s.addNode("node-1", &device.NodeInfo{
		ID:   "node-1",
		Node: node.DeepCopy(),
		Devices: map[string][]device.DeviceInfo{
			"mock-vendor": {{
				ID:           "MOCK-0",
				Index:        0,
				Count:        1,
				Devmem:       1024,
				Devcore:      100,
				Type:         "mock-vendor",
				Health:       true,
				DeviceVendor: "mock-vendor",
			}},
		},
	})

	atomic.StoreUint32(&s.started, 1)
	s.register(labels.Everything())

	assert.Equal(t, 0, mockDev.nodeCleanedUp, "NodeCleanUp should NOT be invoked when device is healthy")

	nodeInfo, err := s.GetNode("node-1")
	require.NoError(t, err)
	_, ok := nodeInfo.Devices["mock-vendor"]
	assert.Equal(t, true, ok, "healthy mock-vendor device should be preserved in scheduler cache despite discovery error")
}

func TestRegisterHealthReconciliationOnDiscoveryError_HeterogeneousNode(t *testing.T) {
	oldDevicesMap := device.DevicesMap
	defer func() { device.DevicesMap = oldDevicesMap }()

	devHealthy := &registerMockDevice{
		nodeDevices: []*device.DeviceInfo{{
			ID:           "HEALTHY-0",
			Index:        0,
			Count:        1,
			Devmem:       1024,
			Devcore:      100,
			Type:         "vendor-healthy",
			Health:       true,
			DeviceVendor: "vendor-healthy",
		}},
		getNodeErr: nil,
		health:     true,
		needUpdate: true,
	}
	devUnhealthyErr := &registerMockDevice{
		nodeDevices: nil,
		getNodeErr:  errors.New("discovery error for vendor-unhealthy"),
		health:      false,
		needUpdate:  false,
	}
	devHealthyErr := &registerMockDevice{
		nodeDevices: nil,
		getNodeErr:  errors.New("transient error for vendor-healthy-err"),
		health:      true,
		needUpdate:  false,
	}

	device.DevicesMap = map[string]device.Devices{
		"vendor-healthy":       devHealthy,
		"vendor-unhealthy-err": devUnhealthyErr,
		"vendor-healthy-err":   devHealthyErr,
	}

	s := NewScheduler()
	s.stopCh = make(chan struct{})
	t.Cleanup(func() { close(s.stopCh) })
	client.KubeClient = fake.NewClientset()
	s.kubeClient = client.KubeClient

	t.Setenv("POD_NAMESPACE", "default")
	t.Setenv("POD_NAME", "scheduler-0")

	informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	s.nodeLister = informerFactory.Core().V1().Nodes().Lister()

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-hetero",
		},
	}
	_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
	require.NoError(t, err)
	err = informerFactory.Core().V1().Nodes().Informer().GetIndexer().Add(node)
	require.NoError(t, err)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scheduler-0",
			Namespace: "default",
			Labels: map[string]string{
				util.HAMiComponentLabel: util.HAMiComponentScheduler,
			},
		},
	}
	_, err = client.KubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)
	err = informerFactory.Core().V1().Pods().Informer().GetIndexer().Add(pod)
	require.NoError(t, err)

	informerFactory.Start(s.stopCh)
	informerFactory.WaitForCacheSync(s.stopCh)

	// Pre-populate scheduler cache with all three vendors
	s.addNode("node-hetero", &device.NodeInfo{
		ID:   "node-hetero",
		Node: node.DeepCopy(),
		Devices: map[string][]device.DeviceInfo{
			"vendor-healthy": {{
				ID:           "HEALTHY-0",
				Index:        0,
				Count:        1,
				Devmem:       1024,
				Devcore:      100,
				Type:         "vendor-healthy",
				Health:       true,
				DeviceVendor: "vendor-healthy",
			}},
			"vendor-unhealthy-err": {{
				ID:           "UNHEALTHY-0",
				Index:        0,
				Count:        1,
				Devmem:       1024,
				Devcore:      100,
				Type:         "vendor-unhealthy-err",
				Health:       true,
				DeviceVendor: "vendor-unhealthy-err",
			}},
			"vendor-healthy-err": {{
				ID:           "HEALTHY-ERR-0",
				Index:        0,
				Count:        1,
				Devmem:       1024,
				Devcore:      100,
				Type:         "vendor-healthy-err",
				Health:       true,
				DeviceVendor: "vendor-healthy-err",
			}},
		},
	})

	atomic.StoreUint32(&s.started, 1)
	s.register(labels.Everything())

	assert.Equal(t, 0, devHealthy.nodeCleanedUp)
	assert.Equal(t, 1, devUnhealthyErr.nodeCleanedUp)
	assert.Equal(t, 0, devHealthyErr.nodeCleanedUp)

	nodeInfo, err := s.GetNode("node-hetero")
	require.NoError(t, err)

	_, hasHealthy := nodeInfo.Devices["vendor-healthy"]
	assert.Equal(t, true, hasHealthy, "healthy vendor should remain")

	_, hasUnhealthyErr := nodeInfo.Devices["vendor-unhealthy-err"]
	assert.Equal(t, false, hasUnhealthyErr, "unhealthy vendor should be cleaned up")

	_, hasHealthyErr := nodeInfo.Devices["vendor-healthy-err"]
	assert.Equal(t, true, hasHealthyErr, "healthy-err vendor should be preserved")
}

func TestRegisterHealthReconciliationOnDiscoveryError_Recovery(t *testing.T) {
	oldDevicesMap := device.DevicesMap
	defer func() { device.DevicesMap = oldDevicesMap }()

	mockDev := &registerMockDevice{
		nodeDevices: nil,
		getNodeErr:  errors.New("transient discovery error"),
		health:      true,
		needUpdate:  false,
	}
	device.DevicesMap = map[string]device.Devices{
		"mock-vendor": mockDev,
	}

	s := NewScheduler()
	s.stopCh = make(chan struct{})
	t.Cleanup(func() { close(s.stopCh) })
	client.KubeClient = fake.NewClientset()
	s.kubeClient = client.KubeClient

	t.Setenv("POD_NAMESPACE", "default")
	t.Setenv("POD_NAME", "scheduler-0")

	informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	s.nodeLister = informerFactory.Core().V1().Nodes().Lister()

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-recovery",
		},
	}
	_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
	require.NoError(t, err)
	err = informerFactory.Core().V1().Nodes().Informer().GetIndexer().Add(node)
	require.NoError(t, err)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scheduler-0",
			Namespace: "default",
			Labels: map[string]string{
				util.HAMiComponentLabel: util.HAMiComponentScheduler,
			},
		},
	}
	_, err = client.KubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)
	err = informerFactory.Core().V1().Pods().Informer().GetIndexer().Add(pod)
	require.NoError(t, err)

	informerFactory.Start(s.stopCh)
	informerFactory.WaitForCacheSync(s.stopCh)

	// Pre-populate scheduler cache with initial mock-vendor device (MOCK-0)
	s.addNode("node-recovery", &device.NodeInfo{
		ID:   "node-recovery",
		Node: node.DeepCopy(),
		Devices: map[string][]device.DeviceInfo{
			"mock-vendor": {{
				ID:           "MOCK-0",
				Index:        0,
				Count:        1,
				Devmem:       1024,
				Devcore:      100,
				Type:         "mock-vendor",
				Health:       true,
				DeviceVendor: "mock-vendor",
			}},
		},
	})

	atomic.StoreUint32(&s.started, 1)

	// Cycle 1: Transient discovery error occurs when fetching node devices.
	s.register(labels.Everything())

	// Verify Cycle 1 semantics:
	// - NodeCleanUp was NOT called because device is healthy.
	// - Transient error did NOT trigger zero-device cleanup.
	// - Cached MOCK-0 device is preserved in scheduler cache.
	assert.Equal(t, 0, mockDev.nodeCleanedUp, "NodeCleanUp should NOT be called during transient discovery error")
	nodeInfo, err := s.GetNode("node-recovery")
	require.NoError(t, err)
	cachedDevs, ok := nodeInfo.Devices["mock-vendor"]
	assert.Equal(t, true, ok, "cached mock-vendor devices should be preserved despite transient discovery error")
	require.Len(t, cachedDevs, 1)
	assert.Equal(t, "MOCK-0", cachedDevs[0].ID, "cached device ID MOCK-0 should remain unchanged")

	// Cycle 2: Vendor recovers — GetNodeDevices succeeds and returns updated device (MOCK-RECOVERED).
	mockDev.getNodeErr = nil
	mockDev.nodeDevices = []*device.DeviceInfo{{
		ID:           "MOCK-RECOVERED",
		Index:        0,
		Count:        1,
		Devmem:       2048,
		Devcore:      100,
		Type:         "mock-vendor",
		Health:       true,
		DeviceVendor: "mock-vendor",
	}}
	mockDev.health = true
	mockDev.needUpdate = true

	s.register(labels.Everything())

	// Verify Cycle 2 recovery semantics:
	// - Device state correctly recovers and updates in scheduler cache.
	// - Old MOCK-0 state is updated to MOCK-RECOVERED.
	nodeInfo, err = s.GetNode("node-recovery")
	require.NoError(t, err)
	cachedDevs, ok = nodeInfo.Devices["mock-vendor"]
	assert.Equal(t, true, ok, "mock-vendor devices should be present after recovery")
	require.Len(t, cachedDevs, 1)
	// Cycle 3: Vendor subsequently reports zero devices successfully.
	// Verify zero-device cleanup removes stale cached vendor entry (scheduler.go:509-516).
	mockDev.getNodeErr = nil
	mockDev.nodeDevices = []*device.DeviceInfo{}

	s.register(labels.Everything())

	// Verify Cycle 3 zero-device semantics:
	// - NodeCleanUp is NOT called because device is healthy.
	// - Stale vendor cache entry is removed via rmNodeDevices.
	assert.Equal(t, 0, mockDev.nodeCleanedUp, "NodeCleanUp must NOT be invoked when vendor reports zero devices with no error")
	_, getErr := s.GetNode("node-recovery")
	assert.ErrorContains(t, getErr, "not found", "stale vendor entry should be removed when vendor reports zero devices")
}

func Test_register_StaleDeviceVendorRemoval(t *testing.T) {
	oldDevicesMap := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = oldDevicesMap })

	vendorA := &registerMockDevice{
		getNodeDevicesFunc: func(node corev1.Node) ([]*device.DeviceInfo, error) {
			if node.Name == "node-1" {
				return []*device.DeviceInfo{
					{
						ID:           "gpu-1",
						DeviceVendor: "vendor-A",
						Health:       true,
					},
				}, nil
			}
			return nil, nil
		},
		health:     true,
		needUpdate: true,
	}
	vendorB := &registerMockDevice{
		nodeDevices: []*device.DeviceInfo{},
		health:      true,
		needUpdate:  true,
	}
	vendorC := &registerMockDevice{
		getNodeDevicesFunc: func(node corev1.Node) ([]*device.DeviceInfo, error) {
			if node.Name == "node-1" {
				return []*device.DeviceInfo{
					{
						ID:           "gpu-3",
						DeviceVendor: "vendor-C",
						Health:       true,
					},
				}, nil
			}
			return nil, nil
		},
		health:     true,
		needUpdate: true,
	}
	vendorD := &registerMockDevice{
		nodeDevices: []*device.DeviceInfo{},
		health:      true,
		needUpdate:  true,
	}

	device.DevicesMap = map[string]device.Devices{
		"vendor-A": vendorA,
		"vendor-B": vendorB,
		"vendor-C": vendorC,
		"vendor-D": vendorD,
	}

	s := NewScheduler()
	s.stopCh = make(chan struct{})
	t.Cleanup(func() { close(s.stopCh) })

	oldKubeClient := client.KubeClient
	client.KubeClient = fake.NewClientset()
	t.Cleanup(func() { client.KubeClient = oldKubeClient })
	s.kubeClient = client.KubeClient

	t.Setenv("POD_NAMESPACE", "default")
	t.Setenv("POD_NAME", "scheduler-0")

	informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	s.nodeLister = informerFactory.Core().V1().Nodes().Lister()

	// node-1: present in k8s indexer and pre-populated in scheduler cache
	node1 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-1",
		},
	}
	_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node1, metav1.CreateOptions{})
	require.NoError(t, err)
	err = informerFactory.Core().V1().Nodes().Informer().GetIndexer().Add(node1)
	require.NoError(t, err)

	// node-absent: present in k8s indexer but absent from scheduler cache (exercises GetNode() error branch)
	nodeAbsent := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-absent",
		},
	}
	_, err = client.KubeClient.CoreV1().Nodes().Create(context.Background(), nodeAbsent, metav1.CreateOptions{})
	require.NoError(t, err)
	err = informerFactory.Core().V1().Nodes().Informer().GetIndexer().Add(nodeAbsent)
	require.NoError(t, err)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scheduler-0",
			Namespace: "default",
			Labels: map[string]string{
				util.HAMiComponentLabel: util.HAMiComponentScheduler,
			},
		},
	}
	_, err = client.KubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)
	err = informerFactory.Core().V1().Pods().Informer().GetIndexer().Add(pod)
	require.NoError(t, err)

	informerFactory.Start(s.stopCh)
	informerFactory.WaitForCacheSync(s.stopCh)

	// Initial cache state: node-1 has vendor-A, vendor-B, and vendor-C (vendor-D is untracked)
	s.addNode("node-1", &device.NodeInfo{
		ID:   "node-1",
		Node: node1.DeepCopy(),
		Devices: map[string][]device.DeviceInfo{
			"vendor-A": {{
				ID:           "gpu-1",
				DeviceVendor: "vendor-A",
				Health:       true,
			}},
			"vendor-B": {{
				ID:           "gpu-2",
				DeviceVendor: "vendor-B",
				Health:       true,
			}},
			"vendor-C": {{
				ID:           "gpu-3",
				DeviceVendor: "vendor-C",
				Health:       true,
			}},
		},
	})

	// Verify initial state has vendor-A, vendor-B, and vendor-C, but not vendor-D
	nodeInfo, err := s.GetNode("node-1")
	require.NoError(t, err)
	require.Contains(t, nodeInfo.Devices, "vendor-A")
	require.Contains(t, nodeInfo.Devices, "vendor-B")
	require.Contains(t, nodeInfo.Devices, "vendor-C")
	require.NotContains(t, nodeInfo.Devices, "vendor-D")

	atomic.StoreUint32(&s.started, 1)

	// Execute register cycle:
	// - For node-1: vendor-B (0 devices) is removed from cache (exercises ok == true branch);
	//   vendor-D (0 devices) is not in cache (exercises ok == false branch).
	// - For node-absent: node is absent from scheduler cache (exercises GetNode error branch).
	s.register(labels.Everything())

	// Expect vendor-B to be removed from node-1 cache, while vendor-A and vendor-C remain
	nodeInfo, err = s.GetNode("node-1")
	require.NoError(t, err)
	_, hasVendorA := nodeInfo.Devices["vendor-A"]
	_, hasVendorB := nodeInfo.Devices["vendor-B"]
	_, hasVendorC := nodeInfo.Devices["vendor-C"]
	assert.Equal(t, hasVendorA, true, "vendor-A should remain in node cache")
	assert.Equal(t, hasVendorB, false, "stale vendor-B should be removed from node cache")
	assert.Equal(t, hasVendorC, true, "vendor-C should remain in node cache")

	// Confirm node-absent was never added to scheduler cache
	_, err = s.GetNode("node-absent")
	require.Error(t, err)
}

func Test_ResourceQuota(t *testing.T) {
	s := NewScheduler()
	t.Cleanup(func() { close(s.stopCh) })
	client.KubeClient = fake.NewClientset()
	s.kubeClient = client.KubeClient
	informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour*1)
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	informer := informerFactory.Core().V1().Pods().Informer()
	informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    s.onAddPod,
		UpdateFunc: s.onUpdatePod,
		DeleteFunc: s.onDelPod,
	})
	informerFactory.Start(s.stopCh)
	informerFactory.WaitForCacheSync(s.stopCh)
	s.addAllEventHandlers()
	sConfig := &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "hami.io/gpu",
			ResourceMemoryName:           "hami.io/gpumem",
			ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
			ResourceCoreName:             "hami.io/gpucores",
			DefaultMemory:                0,
			DefaultCores:                 0,
			DefaultGPUNum:                1,
		},
	}

	if err := config.InitDevicesWithConfig(sConfig); err != nil {
		klog.Fatalf("Failed to initialize devices with config: %v", err)
	}

	initNode := func() {
		nodes, _ := s.ListNodes()
		for index := range nodes {
			s.rmNodeDevices(index, nvidia.NvidiaGPUDevice)
		}
		pods, _ := s.podManager.ListPodsUID()
		for index := range pods {
			s.podManager.DelPod(pods[index])
		}

		s.addNode("node1", &device.NodeInfo{
			ID:   "node1",
			Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}},
			Devices: map[string][]device.DeviceInfo{
				nvidia.NvidiaGPUDevice: {{
					ID:           "device1",
					Index:        0,
					Count:        10,
					Devmem:       2000,
					Devcore:      100,
					Numa:         0,
					Mode:         "hami",
					Type:         nvidia.NvidiaGPUDevice,
					Health:       true,
					DeviceVendor: nvidia.NvidiaGPUDevice,
				},
					{
						ID:           "device2",
						Index:        1,
						Count:        10,
						Devmem:       8000,
						Devcore:      100,
						Numa:         0,
						Mode:         "hami",
						Type:         nvidia.NvidiaGPUDevice,
						Health:       true,
						DeviceVendor: nvidia.NvidiaGPUDevice,
					},
					{
						ID:      "device3",
						Index:   0,
						Count:   10,
						Devmem:  4000,
						Devcore: 100,
						Numa:    0,
						Mode:    "hami",
						Type:    nvidia.NvidiaGPUDevice,
						Health:  true,
					},
					{
						ID:      "device4",
						Index:   1,
						Count:   10,
						Devmem:  6000,
						Devcore: 100,
						Numa:    0,
						Type:    nvidia.NvidiaGPUDevice,
						Health:  true,
					}},
			},
		})
	}

	tests := []struct {
		name    string
		args    extenderv1.ExtenderArgs
		quota   corev1.ResourceQuota
		want    *extenderv1.ExtenderFilterResult
		wantErr error
	}{
		{
			name: "multi device Resourcequota pass",
			args: extenderv1.ExtenderArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test1",
						UID:       "test1-uid1",
						Namespace: "default",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "gpu-burn",
								Image: "chrstnhntschl/gpu_burn",
								Args:  []string{"6000"},
								Resources: corev1.ResourceRequirements{
									Limits: corev1.ResourceList{
										"hami.io/gpu":      *resource.NewQuantity(2, resource.BinarySI),
										"hami.io/gpucores": *resource.NewQuantity(100, resource.BinarySI),
										"hami.io/gpumem":   *resource.NewQuantity(2000, resource.BinarySI),
									},
								},
							},
						},
					},
				},
				NodeNames: &[]string{"node1"},
			},
			quota: corev1.ResourceQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-quota",
					Namespace: "default",
				},
				Spec: corev1.ResourceQuotaSpec{
					Hard: corev1.ResourceList{
						"limits.hami.io/gpucores": *resource.NewQuantity(200, resource.BinarySI),
						"limits.hami.io/gpumem":   *resource.NewQuantity(4000, resource.BinarySI),
					},
				},
			},
			wantErr: nil,
			want: &extenderv1.ExtenderFilterResult{
				NodeNames: &[]string{"node1"},
			},
		},
		{
			name: "multi device Resourcequota deny",
			args: extenderv1.ExtenderArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test2",
						UID:       "test2-uid2",
						Namespace: "default",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "gpu-burn",
								Image: "chrstnhntschl/gpu_burn",
								Args:  []string{"6000"},
								Resources: corev1.ResourceRequirements{
									Limits: corev1.ResourceList{
										"hami.io/gpu":      *resource.NewQuantity(2, resource.BinarySI),
										"hami.io/gpucores": *resource.NewQuantity(60, resource.BinarySI),
										"hami.io/gpumem":   *resource.NewQuantity(3000, resource.BinarySI),
									},
								},
							},
						},
					},
				},
				NodeNames: &[]string{"node1"},
			},
			quota: corev1.ResourceQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-quota",
					Namespace: "default",
				},
				Spec: corev1.ResourceQuotaSpec{
					Hard: corev1.ResourceList{
						"limits.hami.io/gpucores": *resource.NewQuantity(200, resource.BinarySI),
						"limits.hami.io/gpumem":   *resource.NewQuantity(4000, resource.BinarySI),
					},
				},
			},
			wantErr: nil,
			want: &extenderv1.ExtenderFilterResult{
				FailedNodes: map[string]string{
					"node1": "1/4 AllocatedCardsInsufficientRequest, 3/4 ResourceQuotaNotFit",
				},
			},
		},
		{
			name: "unspecified device Resourcequota pass",
			args: extenderv1.ExtenderArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test3",
						UID:       "test3-uid3",
						Namespace: "default",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "gpu-burn",
								Image: "chrstnhntschl/gpu_burn",
								Args:  []string{"6000"},
								Resources: corev1.ResourceRequirements{
									Limits: corev1.ResourceList{
										"hami.io/gpu": *resource.NewQuantity(1, resource.BinarySI),
									},
								},
							},
						},
					},
				},
				NodeNames: &[]string{"node1"},
			},
			quota: corev1.ResourceQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-quota",
					Namespace: "default",
				},
				Spec: corev1.ResourceQuotaSpec{
					Hard: corev1.ResourceList{
						"limits.hami.io/gpucores": *resource.NewQuantity(100, resource.BinarySI),
						"limits.hami.io/gpumem":   *resource.NewQuantity(2000, resource.BinarySI),
					},
				},
			},
			wantErr: nil,
			want: &extenderv1.ExtenderFilterResult{
				NodeNames: &[]string{"node1"},
			},
		},
		{
			name: "unspecified device Resourcequota deny",
			args: extenderv1.ExtenderArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test4",
						UID:       "test4-uid4",
						Namespace: "default",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "gpu-burn",
								Image: "chrstnhntschl/gpu_burn",
								Args:  []string{"6000"},
								Resources: corev1.ResourceRequirements{
									Limits: corev1.ResourceList{
										"hami.io/gpu": *resource.NewQuantity(1, resource.BinarySI),
									},
								},
							},
						},
					},
				},
				NodeNames: &[]string{"node1"},
			},
			quota: corev1.ResourceQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-quota",
					Namespace: "default",
				},
				Spec: corev1.ResourceQuotaSpec{
					Hard: corev1.ResourceList{
						"limits.hami.io/gpucores": *resource.NewQuantity(100, resource.BinarySI),
						"limits.hami.io/gpumem":   *resource.NewQuantity(1500, resource.BinarySI),
					},
				},
			},
			wantErr: nil,
			want: &extenderv1.ExtenderFilterResult{
				FailedNodes: map[string]string{
					"node1": "4/4 ResourceQuotaNotFit",
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s.onAddQuota(&test.quota)
			initNode()
			client.KubeClient.CoreV1().Pods(test.args.Pod.Namespace).Create(context.Background(), test.args.Pod, metav1.CreateOptions{})
			got, gotErr := s.Filter(test.args)
			client.KubeClient.CoreV1().Pods(test.args.Pod.Namespace).Delete(context.Background(), test.args.Pod.Name, metav1.DeleteOptions{})
			// wait for pod deletion to be processed by the informer
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 2*time.Second, true, func(ctx context.Context) (bool, error) {
				_, ok := s.podManager.GetPod(test.args.Pod)
				return !ok, nil
			})
			require.NoError(t, err, "timed out waiting for pod to be deleted from pod manager")
			s.onDelQuota(&test.quota)
			assert.DeepEqual(t, test.wantErr, gotErr)
			assert.DeepEqual(t, test.want, got)
		})
	}
}

func Test_ListNodes_Concurrent(t *testing.T) {
	t.Parallel()

	m := newNodeManager()
	stopCh := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)
		i := 0
		for {
			select {
			case <-stopCh:
				return
			default:
				nodeID := fmt.Sprintf("node-%d", i%100)
				m.addNode(nodeID,
					&device.NodeInfo{
						ID:   nodeID,
						Node: &corev1.Node{},
						Devices: map[string][]device.DeviceInfo{
							nvidia.NvidiaGPUDevice: {
								{
									ID:           "gpu-1",
									DeviceVendor: "NVIDIA",
								},
							},
						},
					},
				)
				i++
			}
		}
	}()

	for range 5000 {
		nodes, _ := m.ListNodes()
		for k, v := range nodes {
			_ = k
			_ = v
		}
	}

	close(stopCh)
	<-done
}

func Test_Filter_EvictsStaleEntry(t *testing.T) {
	require.NoError(t, config.InitDevicesWithConfig(&config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName: "hami.io/gpu", ResourceMemoryName: "hami.io/gpumem",
			ResourceCoreName: "hami.io/gpucores", DefaultGPUNum: 1,
		},
	}))
	s := NewScheduler()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: "uid-s2", Name: "stale", Namespace: "ns-evict"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "c",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"hami.io/gpu":    *resource.NewQuantity(1, resource.BinarySI),
				"hami.io/gpumem": *resource.NewQuantity(500, resource.BinarySI),
			}},
		}}},
	}
	devs := device.PodDevices{
		nvidia.NvidiaGPUDevice: device.PodSingleDevice{{device.ContainerDevice{Usedmem: 500, Usedcores: 10}}},
	}
	s.podManager.AddPod(pod, "node1", devs)
	s.quotaManager.AddUsage(pod, devs)
	seedPods(t, s, pod)
	result, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &[]string{}})
	require.NoError(t, err)
	require.Empty(t, result.NodeNames)
	require.NoError(t, promtestutil.CollectAndCompare(s.GetAllocationMetrics(), strings.NewReader(withInitialAllocationFailures(`
# HELP hami_scheduler_allocation_failures_total HAMi device allocation failures.
# TYPE hami_scheduler_allocation_failures_total counter
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="no_fit",phase="filter"} 1
`)), "hami_scheduler_allocation_failures_total"))
	_, inCache := s.podManager.GetPod(pod)
	assert.Equal(t, false, inCache)
	for _, v := range *s.quotaManager.GetResourceQuota()[pod.Namespace] {
		assert.Equal(t, int64(0), v.Used)
	}
}

func TestFilterUsesTemplateNodesWithoutSideEffects(t *testing.T) {
	s := NewScheduler()
	client.KubeClient = fake.NewSimpleClientset()
	s.kubeClient = client.KubeClient
	s.podLister = informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour).Core().V1().Pods().Lister()

	sConfig := &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "hami.io/gpu",
			ResourceMemoryName:           "hami.io/gpumem",
			ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
			ResourceCoreName:             "hami.io/gpucores",
			DefaultGPUNum:                1,
		},
	}
	require.NoError(t, config.InitDevicesWithConfig(sConfig))
	config.NodeSchedulerPolicy = "binpack"

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "template-pod",
			Namespace: "default",
			UID:       types.UID("template-pod-uid"),
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "worker",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"hami.io/gpu":      *resource.NewQuantity(1, resource.BinarySI),
						"hami.io/gpucores": *resource.NewQuantity(20, resource.BinarySI),
						"hami.io/gpumem":   *resource.NewQuantity(1024, resource.BinarySI),
					},
				},
			}},
		},
	}
	_, err := client.KubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	templateNode := corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "template-node-a",
			Annotations: map[string]string{
				nvidia.RegisterAnnos: `[{"id":"GPU-0","count":10,"devmem":8192,"devcore":100,"type":"NVIDIA-A100","numa":0,"health":true,"index":0,"mode":"hami-core"}]`,
			},
		},
	}

	res, err := s.Filter(extenderv1.ExtenderArgs{
		Pod:   pod,
		Nodes: &corev1.NodeList{Items: []corev1.Node{templateNode}},
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Nil(t, res.NodeNames)
	require.NotNil(t, res.Nodes)
	require.Len(t, res.Nodes.Items, 1)
	require.Equal(t, "template-node-a", res.Nodes.Items[0].Name)

	cachedPod, ok := s.podManager.GetPod(pod)
	require.False(t, ok)
	require.Nil(t, cachedPod)

	updatedPod, err := client.KubeClient.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, updatedPod.Annotations[util.AssignedNodeAnnotations])
	require.Empty(t, updatedPod.Annotations[util.AssignedTimeAnnotations])
}

func TestFilterTemplateNodesDoesNotTouchSchedulingCaches(t *testing.T) {
	s := NewScheduler()
	client.KubeClient = fake.NewSimpleClientset()
	s.kubeClient = client.KubeClient
	s.podLister = informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour).Core().V1().Pods().Lister()
	s.quotaManager.Quotas = map[string]*device.DeviceQuota{}

	sConfig := &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "hami.io/gpu",
			ResourceMemoryName:           "hami.io/gpumem",
			ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
			ResourceCoreName:             "hami.io/gpucores",
			DefaultGPUNum:                1,
		},
	}
	require.NoError(t, config.InitDevicesWithConfig(sConfig))

	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gpu-quota",
			Namespace: "default",
		},
		Spec: corev1.ResourceQuotaSpec{
			Hard: corev1.ResourceList{
				"limits.hami.io/gpucores": *resource.NewQuantity(1000, resource.BinarySI),
				"limits.hami.io/gpumem":   *resource.NewQuantity(65536, resource.BinarySI),
			},
		},
	}
	s.onAddQuota(quota)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "template-pod-cache",
			Namespace: "default",
			UID:       types.UID("template-pod-cache-uid"),
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "worker",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"hami.io/gpu":      *resource.NewQuantity(1, resource.BinarySI),
						"hami.io/gpucores": *resource.NewQuantity(30, resource.BinarySI),
						"hami.io/gpumem":   *resource.NewQuantity(2048, resource.BinarySI),
					},
				},
			}},
		},
	}
	_, err := client.KubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	templateNode := corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "template-node-b",
			Annotations: map[string]string{
				nvidia.RegisterAnnos: `[{"id":"GPU-1","count":10,"devmem":8192,"devcore":100,"type":"NVIDIA-A100","numa":0,"health":true,"index":1,"mode":"hami-core"}]`,
			},
		},
	}

	_, err = s.Filter(extenderv1.ExtenderArgs{
		Pod:   pod,
		Nodes: &corev1.NodeList{Items: []corev1.Node{templateNode}},
	})
	require.NoError(t, err)

	pods, err := s.podManager.ListPodsUID()
	require.NoError(t, err)
	require.Empty(t, pods)

	quotas := s.quotaManager.GetResourceQuota()
	require.Contains(t, quotas, "default")
	require.NotNil(t, quotas["default"])
	require.Equal(t, int64(0), (*quotas["default"])["hami.io/gpucores"].Used)
	require.Equal(t, int64(0), (*quotas["default"])["hami.io/gpumem"].Used)
}

func TestFilterTemplateNodesReturnsDetailedFailureReason(t *testing.T) {
	s := NewScheduler()
	client.KubeClient = fake.NewSimpleClientset()
	s.kubeClient = client.KubeClient
	s.podLister = informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour).Core().V1().Pods().Lister()

	sConfig := &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "hami.io/gpu",
			ResourceMemoryName:           "hami.io/gpumem",
			ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
			ResourceCoreName:             "hami.io/gpucores",
			DefaultGPUNum:                1,
		},
	}
	require.NoError(t, config.InitDevicesWithConfig(sConfig))

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "template-pod-unfit",
			Namespace: "default",
			UID:       types.UID("template-pod-unfit-uid"),
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "worker",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"hami.io/gpu":      *resource.NewQuantity(1, resource.BinarySI),
						"hami.io/gpucores": *resource.NewQuantity(20, resource.BinarySI),
						"hami.io/gpumem":   *resource.NewQuantity(16384, resource.BinarySI),
					},
				},
			}},
		},
	}

	templateNode := corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "template-node-unfit",
			Annotations: map[string]string{
				nvidia.RegisterAnnos: `[{"id":"GPU-0","count":10,"devmem":8192,"devcore":100,"type":"NVIDIA-A100","numa":0,"health":true,"index":0,"mode":"hami-core"}]`,
			},
		},
	}

	res, err := s.Filter(extenderv1.ExtenderArgs{
		Pod:   pod,
		Nodes: &corev1.NodeList{Items: []corev1.Node{templateNode}},
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Nil(t, res.Nodes)
	require.Contains(t, res.FailedNodes, "template-node-unfit")
	require.Contains(t, res.FailedNodes["template-node-unfit"], common.CardInsufficientMemory)
}

func TestFilterTemplateNodesMissingRegisterAnnotation(t *testing.T) {
	s := NewScheduler()
	client.KubeClient = fake.NewSimpleClientset()
	s.kubeClient = client.KubeClient
	s.podLister = informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour).Core().V1().Pods().Lister()

	sConfig := &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "hami.io/gpu",
			ResourceMemoryName:           "hami.io/gpumem",
			ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
			ResourceCoreName:             "hami.io/gpucores",
			DefaultGPUNum:                1,
		},
	}
	require.NoError(t, config.InitDevicesWithConfig(sConfig))

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "template-pod-cold-zero",
			Namespace: "default",
			UID:       types.UID("template-pod-cold-zero-uid"),
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "worker",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"hami.io/gpu": *resource.NewQuantity(1, resource.BinarySI),
					},
				},
			}},
		},
	}

	res, err := s.Filter(extenderv1.ExtenderArgs{
		Pod: pod,
		Nodes: &corev1.NodeList{Items: []corev1.Node{{
			ObjectMeta: metav1.ObjectMeta{Name: "template-node-cold-zero"},
		}}},
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Nil(t, res.Nodes)
	require.Equal(t, "node unregistered", res.FailedNodes["template-node-cold-zero"])
}

func Test_SchedulerTerminatingPodRetainsCache(t *testing.T) {
	s := NewScheduler()

	podDevces := device.PodDevices{
		nvidia.NvidiaGPUDevice: device.PodSingleDevice{
			[]device.ContainerDevice{
				{Idx: 0, UUID: "GPU0", Type: nvidia.NvidiaGPUDevice, Usedmem: 1000, Usedcores: 10},
			},
		},
	}

	basePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "1368-test-uid",
			Name:      "test-terminating-pod",
			Namespace: "default",
			Annotations: map[string]string{
				util.AssignedNodeAnnotations: "node1",
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	encodedAnnotations := device.EncodePodDevices(device.SupportDevices, podDevces)
	maps.Copy(basePod.Annotations, encodedAnnotations)
	s.onAddPod(basePod)

	_, ok := s.podManager.GetPod(basePod)
	assert.Equal(t, true, ok, "Pod should be in cache after initial addition")

	terminatingPod := basePod.DeepCopy()
	now := metav1.Now()
	terminatingPod.DeletionTimestamp = &now

	s.onAddPod(terminatingPod)

	_, ok = s.podManager.GetPod(terminatingPod)
	assert.Equal(t, true, ok, "BUGFIX #1368: Pod should STILL be in cache while terminating (DeletionTimestamp != nil)")

	terminatedPod := terminatingPod.DeepCopy()
	terminatedPod.Status.Phase = corev1.PodSucceeded

	s.onAddPod(terminatedPod)

	_, ok = s.podManager.GetPod(terminatedPod)
	assert.Equal(t, false, ok, "Pod should be removed from cache after reaching a terminal phase (Succeeded/Failed)")
}
func Test_onUpdatePod_InitContainerShrink(t *testing.T) {
	s := NewScheduler()
	sConfig := &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "hami.io/gpu",
			ResourceMemoryName:           "hami.io/gpumem",
			ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
			ResourceCoreName:             "hami.io/gpucores",
			DefaultMemory:                0,
			DefaultCores:                 0,
			DefaultGPUNum:                1,
		},
	}
	if err := config.InitDevicesWithConfig(sConfig); err != nil {
		t.Fatalf("Failed to initialize devices with config: %v", err)
	}
	client.KubeClient = fake.NewClientset()
	s.kubeClient = client.KubeClient
	informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	informer := informerFactory.Core().V1().Pods().Informer()
	informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    s.onAddPod,
		UpdateFunc: s.onUpdatePod,
		DeleteFunc: s.onDelPod,
	})
	informerFactory.Start(s.stopCh)
	informerFactory.WaitForCacheSync(s.stopCh)
	s.addAllEventHandlers()

	// Setup a pod with one init container (20Gi mem, 10 cores) and one app container (10Gi mem, 5 cores).
	// Effective = max(20,10)=20Gi mem, max(10,5)=10 cores.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "shrink-uid",
			Name:      "test-shrink",
			Namespace: "default",
			Annotations: map[string]string{
				util.AssignedNodeAnnotations: "node1",
			},
		},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{
				Name:  "init",
				Image: "busybox",
			}},
			Containers: []corev1.Container{{
				Name:  "app",
				Image: "app",
			}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
		},
	}

	rawDevices := device.PodDevices{
		nvidia.NvidiaGPUDevice: device.PodSingleDevice{
			// Init container (index 0)
			{{
				Idx: 0, UUID: "GPU0", Type: nvidia.NvidiaGPUDevice, Usedmem: 20000, Usedcores: 10,
			}},
			// App container (index 1)
			{{
				Idx: 0, UUID: "GPU0", Type: nvidia.NvidiaGPUDevice, Usedmem: 10000, Usedcores: 5,
			}},
		},
	}
	encoded := device.EncodePodDevices(device.SupportDevices, rawDevices)
	maps.Copy(pod.Annotations, encoded)

	s.onAddPod(pod)

	pi, ok := s.podManager.GetPod(pod)
	require.True(t, ok)
	require.Len(t, pi.Devices[nvidia.NvidiaGPUDevice], 1)
	require.Len(t, pi.Devices[nvidia.NvidiaGPUDevice][0], 1)
	assert.Equal(t, int64(20000), pi.Devices[nvidia.NvidiaGPUDevice][0][0].Usedmem)
	assert.Equal(t, int64(10), pi.Devices[nvidia.NvidiaGPUDevice][0][0].Usedcores)

	updatedPod := pod.DeepCopy()
	updatedPod.Status.InitContainerStatuses = []corev1.ContainerStatus{
		{
			Name: "init",
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: 0},
			},
		},
	}

	s.onUpdatePod(pod, updatedPod)

	piAfter, ok := s.podManager.GetPod(updatedPod)
	require.True(t, ok)
	assert.Assert(t, piAfter.InitContainerResourceReleased)
	assert.Equal(t, int64(10000), piAfter.Devices[nvidia.NvidiaGPUDevice][0][0].Usedmem)
	assert.Equal(t, int64(5), piAfter.Devices[nvidia.NvidiaGPUDevice][0][0].Usedcores)

	quotas := s.quotaManager.GetResourceQuota()
	require.Contains(t, quotas, "default")
	memQuota := (*quotas["default"])["hami.io/gpumem"]
	coresQuota := (*quotas["default"])["hami.io/gpucores"]
	require.NotNil(t, memQuota)
	require.NotNil(t, coresQuota)
	assert.Equal(t, int64(10000), memQuota.Used)
	assert.Equal(t, int64(5), coresQuota.Used)
}

func Test_onUpdatePod_CountsAllocateResult(t *testing.T) {
	podWithPhase := func(phase string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID: "uid-allocate", Name: "pod-allocate", Namespace: "allocate-metrics",
				Annotations: map[string]string{util.DeviceBindPhase: phase},
			},
		}
	}
	tests := []struct {
		name      string
		oldPhase  string
		newPhase  string
		isLeader  bool
		notCached bool
		newStatus corev1.PodPhase
		want      string
	}{
		{
			name: "allocating to success", oldPhase: util.DeviceBindAllocating, newPhase: util.DeviceBindSuccess, isLeader: true,
			want: `
# HELP hami_scheduler_allocations_total Successful HAMi device allocations.
# TYPE hami_scheduler_allocations_total counter
hami_scheduler_allocations_total{device_type="NVIDIA",failure_reason="none",phase="allocate"} 1
`,
		},
		{
			name: "allocating to failed", oldPhase: util.DeviceBindAllocating, newPhase: util.DeviceBindFailed, isLeader: true,
			want: `
# HELP hami_scheduler_allocation_failures_total HAMi device allocation failures.
# TYPE hami_scheduler_allocation_failures_total counter
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="device_plugin",phase="allocate"} 1
`,
		},
		{name: "already success", oldPhase: util.DeviceBindSuccess, newPhase: util.DeviceBindSuccess, isLeader: true},
		{name: "still allocating", oldPhase: util.DeviceBindAllocating, newPhase: util.DeviceBindAllocating, isLeader: true},
		{name: "not leader", oldPhase: util.DeviceBindAllocating, newPhase: util.DeviceBindSuccess, isLeader: false},
		{
			name: "pod not cached", oldPhase: util.DeviceBindAllocating, newPhase: util.DeviceBindSuccess, isLeader: true, notCached: true,
			want: `
# HELP hami_scheduler_allocations_total Successful HAMi device allocations.
# TYPE hami_scheduler_allocations_total counter
hami_scheduler_allocations_total{device_type="unknown",failure_reason="none",phase="allocate"} 1
`,
		},
		{
			name: "failed in the same update as pod failure", oldPhase: util.DeviceBindAllocating, newPhase: util.DeviceBindFailed, isLeader: true, newStatus: corev1.PodFailed,
			want: `
# HELP hami_scheduler_allocation_failures_total HAMi device allocation failures.
# TYPE hami_scheduler_allocation_failures_total counter
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="device_plugin",phase="allocate"} 1
`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := NewScheduler()
			s.leaderManager = leaderelection.NewDummyLeaderManager(test.isLeader)
			oldPod := podWithPhase(test.oldPhase)
			if !test.notCached {
				s.podManager.AddPod(oldPod, "node1", device.PodDevices{
					nvidia.NvidiaGPUDevice: device.PodSingleDevice{{device.ContainerDevice{Usedmem: 500}}},
				})
			}
			newPod := podWithPhase(test.newPhase)
			newPod.Status.Phase = test.newStatus

			s.onUpdatePod(oldPod, newPod)

			require.NoError(t, promtestutil.CollectAndCompare(s.GetAllocationMetrics(), strings.NewReader(withInitialAllocationFailures(test.want)),
				"hami_scheduler_allocations_total", "hami_scheduler_allocation_failures_total"))
		})
	}
}

func Test_allocationDuration(t *testing.T) {
	now := time.Unix(1716199327, 500_000_000)
	tests := []struct {
		name        string
		annotations map[string]string
		want        float64
		wantOK      bool
	}{
		{name: "valid bind-time", annotations: map[string]string{util.BindTimeAnnotations: "1716199325"}, want: 2.5, wantOK: true},
		{name: "missing bind-time"},
		{name: "malformed bind-time", annotations: map[string]string{util.BindTimeAnnotations: "2024-01-01T00:00:00Z"}},
		{name: "bind-time in the future", annotations: map[string]string{util.BindTimeAnnotations: "1716199330"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: test.annotations}}
			got, ok := allocationDuration(pod, now)
			require.Equal(t, test.wantOK, ok)
			require.InDelta(t, test.want, got, 1e-9)
		})
	}
}

func Test_onUpdatePod_ObservesAllocationDuration(t *testing.T) {
	bindTime := fmt.Sprint(time.Now().Add(-15 * time.Second).Unix())
	tests := []struct {
		name        string
		newPhase    string
		annotations map[string]string
		want        int
	}{
		{name: "success with bind-time", newPhase: util.DeviceBindSuccess, annotations: map[string]string{util.BindTimeAnnotations: bindTime}, want: 1},
		{name: "success without bind-time", newPhase: util.DeviceBindSuccess, want: 0},
		{name: "failed with bind-time", newPhase: util.DeviceBindFailed, annotations: map[string]string{util.BindTimeAnnotations: bindTime}, want: 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := NewScheduler()
			s.leaderManager = leaderelection.NewDummyLeaderManager(true)
			oldPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				UID: "uid-duration", Name: "pod-duration", Namespace: "allocate-metrics",
				Annotations: map[string]string{util.DeviceBindPhase: util.DeviceBindAllocating},
			}}
			s.podManager.AddPod(oldPod, "node1", device.PodDevices{
				nvidia.NvidiaGPUDevice:         device.PodSingleDevice{{device.ContainerDevice{Usedmem: 500}}},
				"NVIDIA-NVIDIA A100-SXM4-40GB": device.PodSingleDevice{{}},
			})
			newPod := oldPod.DeepCopy()
			newPod.Annotations = map[string]string{util.DeviceBindPhase: test.newPhase}
			maps.Copy(newPod.Annotations, test.annotations)

			s.onUpdatePod(oldPod, newPod)

			require.Equal(t, test.want, promtestutil.CollectAndCount(s.GetAllocationMetrics(), "hami_scheduler_allocation_duration_seconds"))
			if test.want > 0 {
				out, err := promtestutil.CollectAndFormat(s.GetAllocationMetrics(), expfmt.TypeTextPlain, "hami_scheduler_allocation_duration_seconds")
				require.NoError(t, err)
				require.Contains(t, string(out), `hami_scheduler_allocation_duration_seconds_count{device_type="NVIDIA"} 1`)
			}
		})
	}
}

func Test_observeAllocateTimeouts(t *testing.T) {
	now := time.Unix(1716199327, 0)
	pastTimeout := fmt.Sprint(now.Add(-nodelockutil.NodeLockTimeout - time.Second).Unix())
	atTimeout := fmt.Sprint(now.Add(-nodelockutil.NodeLockTimeout).Unix())
	tests := []struct {
		name      string
		podPhase  corev1.PodPhase
		bindPhase string
		bindTime  string
		isLeader  bool
		unbound   bool
		started   bool
		want      string
	}{
		{
			name: "stuck past the timeout", podPhase: corev1.PodPending, bindPhase: util.DeviceBindAllocating, bindTime: pastTimeout, isLeader: true,
			want: `
# HELP hami_scheduler_allocation_failures_total HAMi device allocation failures.
# TYPE hami_scheduler_allocation_failures_total counter
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="timeout",phase="allocate"} 1
`,
		},
		{name: "at the timeout", podPhase: corev1.PodPending, bindPhase: util.DeviceBindAllocating, bindTime: atTimeout, isLeader: true},
		{name: "no longer pending", podPhase: corev1.PodRunning, bindPhase: util.DeviceBindAllocating, bindTime: pastTimeout, isLeader: true},
		{name: "already success", podPhase: corev1.PodPending, bindPhase: util.DeviceBindSuccess, bindTime: pastTimeout, isLeader: true},
		{name: "missing bind-time", podPhase: corev1.PodPending, bindPhase: util.DeviceBindAllocating, isLeader: true},
		{name: "not leader", podPhase: corev1.PodPending, bindPhase: util.DeviceBindAllocating, bindTime: pastTimeout, isLeader: false},
		{name: "bind failed, no node", podPhase: corev1.PodPending, bindPhase: util.DeviceBindAllocating, bindTime: pastTimeout, isLeader: true, unbound: true},
		{name: "started by kubelet", podPhase: corev1.PodPending, bindPhase: util.DeviceBindAllocating, bindTime: pastTimeout, isLeader: true, started: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID: "uid-timeout", Name: "pod-timeout", Namespace: "allocate-metrics",
					Annotations: map[string]string{util.DeviceBindPhase: test.bindPhase},
				},
				Spec:   corev1.PodSpec{NodeName: "node1"},
				Status: corev1.PodStatus{Phase: test.podPhase},
			}
			if test.bindTime != "" {
				pod.Annotations[util.BindTimeAnnotations] = test.bindTime
			}
			if test.unbound {
				pod.Spec.NodeName = ""
			}
			if test.started {
				pod.Status.StartTime = &metav1.Time{Time: now}
			}
			s := NewScheduler()
			s.leaderManager = leaderelection.NewDummyLeaderManager(test.isLeader)
			informerFactory := informers.NewSharedInformerFactoryWithOptions(fake.NewClientset(), time.Hour)
			s.podLister = informerFactory.Core().V1().Pods().Lister()
			require.NoError(t, informerFactory.Core().V1().Pods().Informer().GetIndexer().Add(pod))
			s.podManager.AddPod(pod, "node1", device.PodDevices{
				nvidia.NvidiaGPUDevice: device.PodSingleDevice{{device.ContainerDevice{Usedmem: 500}}},
			})

			s.observeAllocateTimeouts(now)

			require.NoError(t, promtestutil.CollectAndCompare(s.GetAllocationMetrics(), strings.NewReader(withInitialAllocationFailures(test.want)),
				"hami_scheduler_allocation_failures_total"))
		})
	}
}

func Test_observeAllocateTimeouts_CountsEachBindOnce(t *testing.T) {
	now := time.Unix(1716199327, 0)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID: "uid-timeout", Name: "pod-timeout", Namespace: "allocate-metrics",
			Annotations: map[string]string{
				util.DeviceBindPhase:     util.DeviceBindAllocating,
				util.BindTimeAnnotations: fmt.Sprint(now.Add(-nodelockutil.NodeLockTimeout - time.Second).Unix()),
			},
		},
		Spec:   corev1.PodSpec{NodeName: "node1"},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
	s := NewScheduler()
	s.leaderManager = leaderelection.NewDummyLeaderManager(true)
	informerFactory := informers.NewSharedInformerFactoryWithOptions(fake.NewClientset(), time.Hour)
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	indexer := informerFactory.Core().V1().Pods().Informer().GetIndexer()
	require.NoError(t, indexer.Add(pod))
	requireTimeouts := func(n int) {
		t.Helper()
		want := fmt.Sprintf(`
# HELP hami_scheduler_allocation_failures_total HAMi device allocation failures.
# TYPE hami_scheduler_allocation_failures_total counter
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="timeout",phase="allocate"} %d
`, n)
		require.NoError(t, promtestutil.CollectAndCompare(s.GetAllocationMetrics(), strings.NewReader(withInitialAllocationFailures(want)),
			"hami_scheduler_allocation_failures_total"))
	}

	s.observeAllocateTimeouts(now)
	requireTimeouts(1)

	// An update that keeps the pod allocating, like an eviction, keeps the mark.
	evicted := pod.DeepCopy()
	evicted.Status.Conditions = []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue}}
	require.NoError(t, indexer.Update(evicted))
	s.onUpdatePod(pod, evicted)

	// The next scan sees the same bind.
	s.observeAllocateTimeouts(now.Add(15 * time.Second))
	requireTimeouts(1)

	// A new bind gets a new bind-time and can time out again.
	rebound := pod.DeepCopy()
	rebound.Annotations[util.BindTimeAnnotations] = fmt.Sprint(now.Unix())
	require.NoError(t, indexer.Update(rebound))
	s.observeAllocateTimeouts(now.Add(nodelockutil.NodeLockTimeout + time.Second))
	requireTimeouts(2)
}

func Test_WatchAllocateTimeouts(t *testing.T) {
	old := allocateTimeoutInterval
	allocateTimeoutInterval = time.Millisecond
	t.Cleanup(func() { allocateTimeoutInterval = old })

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID: "uid-timeout", Name: "pod-timeout", Namespace: "allocate-metrics",
			Annotations: map[string]string{
				util.DeviceBindPhase:     util.DeviceBindAllocating,
				util.BindTimeAnnotations: fmt.Sprint(time.Now().Add(-nodelockutil.NodeLockTimeout - time.Minute).Unix()),
			},
		},
		Spec:   corev1.PodSpec{NodeName: "node1"},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
	s := NewScheduler()
	s.leaderManager = leaderelection.NewDummyLeaderManager(true)
	informerFactory := informers.NewSharedInformerFactoryWithOptions(fake.NewClientset(), time.Hour)
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	require.NoError(t, informerFactory.Core().V1().Pods().Informer().GetIndexer().Add(pod))
	counted := func() bool {
		return promtestutil.CollectAndCompare(s.GetAllocationMetrics(), strings.NewReader(withInitialAllocationFailures(`
# HELP hami_scheduler_allocation_failures_total HAMi device allocation failures.
# TYPE hami_scheduler_allocation_failures_total counter
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="timeout",phase="allocate"} 1
`)), "hami_scheduler_allocation_failures_total") == nil
	}

	done := make(chan struct{})
	go func() {
		s.WatchAllocateTimeouts()
		close(done)
	}()

	// Not started yet: ticks are skipped.
	require.Never(t, counted, 20*time.Millisecond, time.Millisecond)

	atomic.StoreUint32(&s.started, 1)
	require.Eventually(t, counted, time.Second, time.Millisecond)

	close(s.stopCh)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("WatchAllocateTimeouts did not stop")
	}
}

func Test_markAllocateTimeout_ReadsCurrentPod(t *testing.T) {
	listed := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID: "uid-timeout", Name: "pod-timeout", Namespace: "allocate-metrics",
			Annotations: map[string]string{
				util.DeviceBindPhase:     util.DeviceBindAllocating,
				util.BindTimeAnnotations: "1716199327",
			},
		},
		Spec:   corev1.PodSpec{NodeName: "node1"},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
	succeeded := listed.DeepCopy()
	succeeded.Annotations[util.DeviceBindPhase] = util.DeviceBindSuccess
	failed := listed.DeepCopy()
	failed.Status.Phase = corev1.PodFailed
	rebound := listed.DeepCopy()
	rebound.Annotations[util.BindTimeAnnotations] = "1716199400"
	tests := []struct {
		name   string
		cached *corev1.Pod
		want   bool
	}{
		{name: "still allocating", cached: listed, want: true},
		{name: "already succeeded", cached: succeeded, want: false},
		{name: "no longer pending", cached: failed, want: false},
		{name: "re-bound", cached: rebound, want: false},
		{name: "deleted", cached: nil, want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := NewScheduler()
			informerFactory := informers.NewSharedInformerFactoryWithOptions(fake.NewClientset(), time.Hour)
			s.podLister = informerFactory.Core().V1().Pods().Lister()
			if test.cached != nil {
				require.NoError(t, informerFactory.Core().V1().Pods().Informer().GetIndexer().Add(test.cached))
			}

			require.Equal(t, test.want, s.markAllocateTimeout(listed))
			_, marked := s.timedOutPods[listed.UID]
			require.Equal(t, test.want, marked)
		})
	}
}

func Test_onUpdatePod_SkipsResultAfterTimeout(t *testing.T) {
	timedOutBind := fmt.Sprint(time.Now().Add(-nodelockutil.NodeLockTimeout - time.Minute).Unix())
	newBind := fmt.Sprint(time.Now().Add(-15 * time.Second).Unix())
	tests := []struct {
		name         string
		newPhase     string
		bindTime     string
		newUID       types.UID
		want         string
		wantDuration int
	}{
		{name: "success after timeout", newPhase: util.DeviceBindSuccess, bindTime: timedOutBind},
		{name: "failed after timeout", newPhase: util.DeviceBindFailed, bindTime: timedOutBind},
		{name: "replaced by a new pod", newPhase: util.DeviceBindSuccess, bindTime: newBind, newUID: "uid-new"},
		{
			name: "success of a new bind", newPhase: util.DeviceBindSuccess, bindTime: newBind, wantDuration: 1,
			want: `
# HELP hami_scheduler_allocations_total Successful HAMi device allocations.
# TYPE hami_scheduler_allocations_total counter
hami_scheduler_allocations_total{device_type="NVIDIA",failure_reason="none",phase="allocate"} 1
`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := NewScheduler()
			s.leaderManager = leaderelection.NewDummyLeaderManager(true)
			timedOut := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				UID: "uid-late", Name: "pod-late", Namespace: "allocate-metrics",
				Annotations: map[string]string{
					util.DeviceBindPhase:     util.DeviceBindAllocating,
					util.BindTimeAnnotations: timedOutBind,
				},
			}}
			s.timedOutPods = map[types.UID]string{timedOut.UID: timedOutBind}
			oldPod := timedOut.DeepCopy()
			oldPod.Annotations[util.BindTimeAnnotations] = test.bindTime
			s.podManager.AddPod(oldPod, "node1", device.PodDevices{
				nvidia.NvidiaGPUDevice: device.PodSingleDevice{{device.ContainerDevice{Usedmem: 500}}},
			})
			newPod := oldPod.DeepCopy()
			newPod.Annotations[util.DeviceBindPhase] = test.newPhase
			if test.newUID != "" {
				newPod.UID = test.newUID
			}

			s.onUpdatePod(oldPod, newPod)

			require.NoError(t, promtestutil.CollectAndCompare(s.GetAllocationMetrics(), strings.NewReader(withInitialAllocationFailures(test.want)),
				"hami_scheduler_allocations_total", "hami_scheduler_allocation_failures_total"))
			require.Equal(t, test.wantDuration, promtestutil.CollectAndCount(s.GetAllocationMetrics(), "hami_scheduler_allocation_duration_seconds"))
			require.Empty(t, s.timedOutPods)
		})
	}
}

func Test_onDelPod_ClearsAllocateTimeout(t *testing.T) {
	timedOut := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		UID: "uid-deleted", Name: "pod-deleted", Namespace: "allocate-metrics",
		Annotations: map[string]string{
			util.DeviceBindPhase:     util.DeviceBindAllocating,
			util.BindTimeAnnotations: "1716199327",
		},
	}}
	tests := []struct {
		name string
		obj  any
	}{
		{name: "pod", obj: timedOut},
		{name: "tombstone with incomplete pod", obj: cache.DeletedFinalStateUnknown{
			Key: "allocate-metrics/pod-deleted",
			Obj: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "uid-deleted", Name: "pod-deleted", Namespace: "allocate-metrics"}},
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := NewScheduler()
			s.timedOutPods = map[types.UID]string{timedOut.UID: "1716199327"}

			s.onDelPod(test.obj)

			require.Empty(t, s.timedOutPods)
		})
	}
}

func Test_getNodesUsage_WithInitContainers(t *testing.T) {
	nodeMage := newNodeManager()
	nodeMage.addNode("node1", &device.NodeInfo{
		ID: "node1", Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}},
		Devices: map[string][]device.DeviceInfo{
			nvidia.NvidiaGPUDevice: {{
				ID: "GPU0", Index: 0, Count: 10, Devmem: 102400, Devcore: 100,
				Numa: 1, Mode: "hami", Health: true,
			}},
		},
	})
	podMap := device.NewPodManager()
	// Create a pod with init container (mem 20000, cores 10) and app (mem 10000, cores 5)
	// Collapsed usage = peak (20000,10)
	collapsed := device.CollapseInitContainerUsage(
		&corev1.Pod{
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{Name: "init"}},
				Containers:     []corev1.Container{{Name: "app"}},
			},
		},
		device.PodDevices{
			nvidia.NvidiaGPUDevice: device.PodSingleDevice{
				{{Idx: 0, UUID: "GPU0", Usedmem: 20000, Usedcores: 10}},
				{{Idx: 0, UUID: "GPU0", Usedmem: 10000, Usedcores: 5}},
			},
		},
	)
	podMap.AddPod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: "initpod", Name: "initpod", Namespace: "default"},
	}, "node1", collapsed)

	s := Scheduler{nodeManager: nodeMage, podManager: podMap}
	nodes := []string{"node1"}
	cachenodeMap, _, _, err := s.getNodesUsage(&nodes, nil)
	require.NoError(t, err)
	v := (*cachenodeMap)["node1"]
	assert.Equal(t, int64(1), v.Devices.DeviceLists[0].Device.Used)
	assert.Equal(t, int64(20000), v.Devices.DeviceLists[0].Device.Usedmem) // peak, not sum
	assert.Equal(t, int64(10), v.Devices.DeviceLists[0].Device.Usedcores)
}

func Test_getNodesUsage_WithMultipleAppContainersSharingDevice(t *testing.T) {
	nodeMage := newNodeManager()
	nodeMage.addNode("node1", &device.NodeInfo{
		ID: "node1", Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}},
		Devices: map[string][]device.DeviceInfo{
			nvidia.NvidiaGPUDevice: {{
				ID: "GPU0", Index: 0, Count: 10, Devmem: 102400, Devcore: 100,
				Numa: 1, Mode: "hami", Health: true,
			}},
		},
	})
	podMap := device.NewPodManager()
	collapsed := device.CollapseInitContainerUsage(
		&corev1.Pod{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app0"}, {Name: "app1"}},
		}},
		device.PodDevices{
			nvidia.NvidiaGPUDevice: device.PodSingleDevice{
				{{Idx: 0, UUID: "GPU0", Usedmem: 10000, Usedcores: 5}},
				{{Idx: 0, UUID: "GPU0", Usedmem: 10000, Usedcores: 5}},
			},
		},
	)
	podMap.AddPod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: "apppod", Name: "apppod", Namespace: "default"},
	}, "node1", collapsed)

	s := Scheduler{nodeManager: nodeMage, podManager: podMap}
	nodes := []string{"node1"}
	cachenodeMap, _, _, err := s.getNodesUsage(&nodes, nil)
	require.NoError(t, err)
	v := (*cachenodeMap)["node1"]
	assert.Equal(t, int64(2), v.Devices.DeviceLists[0].Device.Used)
}

func Test_onAddPod_BadDeviceAnnotation(t *testing.T) {
	device.SupportDevices["TEST"] = "hami.io/test-allocated"
	t.Cleanup(func() { delete(device.SupportDevices, "TEST") })
	s := NewScheduler()
	t.Cleanup(func() { close(s.stopCh) })
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "bad-anno-uid",
			Name:      "bad-anno-pod",
			Namespace: "default",
			Annotations: map[string]string{
				util.AssignedNodeAnnotations: "node1",
				"hami.io/test-allocated":     "uuid,type,100:;",
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	s.onAddPod(pod)
	_, ok := s.podManager.GetPod(pod)
	assert.Equal(t, false, ok)
}

func Test_Bind_DelPodOnGetPodFailure(t *testing.T) {
	t.Parallel()

	podUID := types.UID("test-uid-1")
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			UID:       podUID,
		},
	}

	s := NewScheduler()
	t.Cleanup(func() { close(s.stopCh) })
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	s.eventRecorder = record.NewBroadcaster().NewRecorder(scheme, corev1.EventSource{})
	client.KubeClient = fake.NewSimpleClientset()
	s.kubeClient = client.KubeClient
	informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour*1)
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	informerFactory.Start(s.stopCh)
	informerFactory.WaitForCacheSync(s.stopCh)

	s.podManager.AddPod(pod, "node1", nil)

	podsBefore, _ := s.podManager.ListPodsUID()
	require.Len(t, podsBefore, 1)
	require.Equal(t, podUID, podsBefore[0].UID)

	args := extenderv1.ExtenderBindingArgs{
		PodName:      pod.Name,
		PodNamespace: pod.Namespace,
		PodUID:       podUID,
		Node:         "node1",
	}
	_, err := s.Bind(args)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not found")

	podsAfter, _ := s.podManager.ListPodsUID()
	require.Empty(t, podsAfter)
	require.NoError(t, promtestutil.CollectAndCompare(s.GetAllocationMetrics(), strings.NewReader(withInitialAllocationFailures(`
# HELP hami_scheduler_allocation_failures_total HAMi device allocation failures.
# TYPE hami_scheduler_allocation_failures_total counter
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="lookup",phase="bind"} 1
`)), "hami_scheduler_allocation_failures_total"))
}

func Test_Bind_DelPodOnGetNodeFailure(t *testing.T) {
	t.Parallel()

	podUID := types.UID("test-uid-2")
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod-nodefail",
			Namespace: "default",
			UID:       podUID,
		},
	}

	s := NewScheduler()
	t.Cleanup(func() { close(s.stopCh) })
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	s.eventRecorder = record.NewBroadcaster().NewRecorder(scheme, corev1.EventSource{})

	fakeClient := fake.NewSimpleClientset()
	s.kubeClient = fakeClient

	_, err := fakeClient.CoreV1().Pods(pod.Namespace).Create(
		context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	informerFactory := informers.NewSharedInformerFactoryWithOptions(fakeClient, time.Hour*1)

	err = informerFactory.Core().V1().Pods().Informer().GetIndexer().Add(pod)
	require.NoError(t, err)
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	s.nodeLister = informerFactory.Core().V1().Nodes().Lister()
	informerFactory.Start(s.stopCh)
	informerFactory.WaitForCacheSync(s.stopCh)

	s.podManager.AddPod(pod, "non-existent-node", nil)

	podsBefore, _ := s.podManager.ListPodsUID()
	require.Len(t, podsBefore, 1)
	require.Equal(t, podUID, podsBefore[0].UID)

	args := extenderv1.ExtenderBindingArgs{
		PodName:      pod.Name,
		PodNamespace: pod.Namespace,
		PodUID:       podUID,
		Node:         "non-existent-node",
	}
	res, err := s.Bind(args)

	require.NoError(t, err)
	require.Contains(t, res.Error, "not found")

	podsAfter, _ := s.podManager.ListPodsUID()
	require.Empty(t, podsAfter)
	require.NoError(t, promtestutil.CollectAndCompare(s.GetAllocationMetrics(), strings.NewReader(withInitialAllocationFailures(`
# HELP hami_scheduler_allocation_failures_total HAMi device allocation failures.
# TYPE hami_scheduler_allocation_failures_total counter
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="lookup",phase="bind"} 1
`)), "hami_scheduler_allocation_failures_total"))
}

type bindLockMockDevice struct {
	registerMockDevice
	lockErr      error
	lockErrOnce  bool
	lockCalls    atomic.Int32
	releaseCalls atomic.Int32
}

func (m *bindLockMockDevice) CommonWord() string { return "bind-lock-mock" }
func (m *bindLockMockDevice) LockNode(_ *corev1.Node, _ *corev1.Pod) error {
	n := m.lockCalls.Add(1)
	if m.lockErr != nil && (!m.lockErrOnce || n == 1) {
		return m.lockErr
	}
	return nil
}
func (m *bindLockMockDevice) ReleaseNodeLock(_ *corev1.Node, _ *corev1.Pod) error {
	m.releaseCalls.Add(1)
	return nil
}

var errContention = fmt.Errorf("contended: %w", nodelockutil.ErrNodeLockContention)

func setupBindLockRetryTest(t *testing.T, retryTimeout time.Duration, pod *corev1.Pod, mock *bindLockMockDevice) (*Scheduler, extenderv1.ExtenderBindingArgs, func()) {
	t.Helper()

	oldRetry := config.NodeLockRetryTimeout
	config.NodeLockRetryTimeout = retryTimeout
	oldDevicesMap := device.DevicesMap
	device.DevicesMap = map[string]device.Devices{"bind-lock-mock": mock}

	s := NewScheduler()
	cleanup := func() {
		config.NodeLockRetryTimeout = oldRetry
		device.DevicesMap = oldDevicesMap
		close(s.stopCh)
	}
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	s.eventRecorder = record.NewBroadcaster().NewRecorder(scheme, corev1.EventSource{})

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}
	fakeClient := fake.NewSimpleClientset(pod, node)
	s.kubeClient = fakeClient
	client.KubeClient = fakeClient

	informerFactory := informers.NewSharedInformerFactoryWithOptions(fakeClient, time.Hour)
	require.NoError(t, informerFactory.Core().V1().Pods().Informer().GetIndexer().Add(pod))
	require.NoError(t, informerFactory.Core().V1().Nodes().Informer().GetIndexer().Add(node))
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	s.nodeLister = informerFactory.Core().V1().Nodes().Lister()
	informerFactory.Start(s.stopCh)
	informerFactory.WaitForCacheSync(s.stopCh)

	args := extenderv1.ExtenderBindingArgs{
		PodName: pod.Name, PodNamespace: pod.Namespace, PodUID: pod.UID, Node: "node1",
	}
	return s, args, cleanup
}

func Test_Bind_NonPodGroupPodDoesNotRetry(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-nogroup", Namespace: "default", UID: types.UID("uid-nogroup"),
		},
	}
	mock := &bindLockMockDevice{lockErr: errContention, lockErrOnce: true}
	s, args, cleanup := setupBindLockRetryTest(t, 5*time.Second, pod, mock)
	defer cleanup()

	res, err := s.Bind(args)
	require.NoError(t, err)
	require.Contains(t, res.Error, "node lock contention")
	require.Equal(t, int32(1), mock.lockCalls.Load(),
		"non-PodGroup pod must not retry LockNode")
	require.NoError(t, promtestutil.CollectAndCompare(s.GetAllocationMetrics(), strings.NewReader(withInitialAllocationFailures(`
# HELP hami_scheduler_allocation_failures_total HAMi device allocation failures.
# TYPE hami_scheduler_allocation_failures_total counter
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="lock",phase="bind"} 1
# HELP hami_scheduler_bind_rollbacks_total HAMi bind operations that released a reservation after failure.
# TYPE hami_scheduler_bind_rollbacks_total counter
hami_scheduler_bind_rollbacks_total{device_type="mixed",failure_reason="annotation_patch",phase="bind"} 0
hami_scheduler_bind_rollbacks_total{device_type="mixed",failure_reason="bind",phase="bind"} 0
hami_scheduler_bind_rollbacks_total{device_type="mixed",failure_reason="lock",phase="bind"} 0
hami_scheduler_bind_rollbacks_total{device_type="unknown",failure_reason="annotation_patch",phase="bind"} 0
hami_scheduler_bind_rollbacks_total{device_type="unknown",failure_reason="bind",phase="bind"} 0
hami_scheduler_bind_rollbacks_total{device_type="unknown",failure_reason="lock",phase="bind"} 1
`)), "hami_scheduler_allocation_failures_total", "hami_scheduler_bind_rollbacks_total"))
}

func Test_Bind_SuccessCountsAllocation(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-bind-ok", Namespace: "default", UID: types.UID("uid-bind-ok"),
		},
	}
	mock := &bindLockMockDevice{}
	s, args, cleanup := setupBindLockRetryTest(t, 5*time.Second, pod, mock)
	defer cleanup()

	res, err := s.Bind(args)
	require.NoError(t, err)
	require.Empty(t, res.Error)
	require.NoError(t, promtestutil.CollectAndCompare(s.GetAllocationMetrics(), strings.NewReader(withInitialAllocationFailures(`
# HELP hami_scheduler_allocations_total Successful HAMi device allocations.
# TYPE hami_scheduler_allocations_total counter
hami_scheduler_allocations_total{device_type="unknown",failure_reason="none",phase="bind"} 1
`)), "hami_scheduler_allocations_total", "hami_scheduler_allocation_failures_total"))
}

func Test_Bind_PodGroupPodRetriesOnContention(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-gang", Namespace: "default", UID: types.UID("uid-gang"),
			Labels: map[string]string{util.PodGroupLabel: "my-training-job"},
		},
	}
	mock := &bindLockMockDevice{lockErr: errContention, lockErrOnce: true}
	s, args, cleanup := setupBindLockRetryTest(t, 2*time.Second, pod, mock)
	defer cleanup()

	s.Bind(args)
	require.GreaterOrEqual(t, mock.lockCalls.Load(), int32(2),
		"expected at least 2 LockNode calls (initial + retry)")
}

func Test_Bind_PodGroupPodContendsUntilTimeout(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-timeout", Namespace: "default", UID: types.UID("uid-timeout"),
			Labels: map[string]string{util.PodGroupLabel: "my-training-job"},
		},
	}
	mock := &bindLockMockDevice{lockErr: errContention}
	s, args, cleanup := setupBindLockRetryTest(t, 300*time.Millisecond, pod, mock)
	defer cleanup()

	res, err := s.Bind(args)
	require.NoError(t, err)
	require.Contains(t, res.Error, "node lock contention",
		"timeout error should wrap ErrNodeLockContention for observability")
	require.GreaterOrEqual(t, mock.releaseCalls.Load(), int32(1),
		"expected ReleaseNodeLock to be called at least once on timeout path")
}

func Test_Bind_PodGroupPodNonContentionErrorDoesNotRetry(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-other-err", Namespace: "default", UID: types.UID("uid-other-err"),
			Labels: map[string]string{util.PodGroupLabel: "my-training-job"},
		},
	}
	mock := &bindLockMockDevice{lockErr: fmt.Errorf("apiserver 500"), lockErrOnce: true}
	s, args, cleanup := setupBindLockRetryTest(t, 5*time.Second, pod, mock)
	defer cleanup()

	res, err := s.Bind(args)
	require.NoError(t, err)
	require.Contains(t, res.Error, "apiserver 500")
	require.Equal(t, int32(1), mock.lockCalls.Load(),
		"non-contention error must not trigger retry")
}

func Test_BindWithContext_CancelsDuringNodeLockRetry(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-cancel", Namespace: "default", UID: types.UID("uid-cancel"),
			Labels: map[string]string{util.PodGroupLabel: "my-training-job"},
		},
	}
	mock := &bindLockMockDevice{lockErr: errContention}
	s, args, cleanup := setupBindLockRetryTest(t, 10*time.Second, pod, mock)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	res, err := s.BindWithContext(ctx, args)
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.Contains(t, res.Error, "canceled")
	require.Less(t, elapsed, 2*time.Second, "canceled Bind must not wait for full NodeLockRetryTimeout")
}

func Test_Bind_RejectsRescheduledPodAfterNodeLockWait(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-rescheduled", Namespace: "default", UID: types.UID("uid-rescheduled"),
			Labels:      map[string]string{util.PodGroupLabel: "my-training-job"},
			Annotations: map[string]string{util.AssignedNodeAnnotations: "node1"},
		},
	}
	var lockAttempt atomic.Int32
	mock := &bindLockMockDevice{}
	s, args, cleanup := setupBindLockRetryTest(t, 3*time.Second, pod, mock)
	defer cleanup()

	customMock := &transactionMockDevice{
		name: "bind-lock-mock",
		lockErrFunc: func(attempt int64) error {
			if attempt == 1 {
				lockAttempt.Add(1)
				return errContention
			}
			return nil
		},
	}
	device.DevicesMap["bind-lock-mock"] = customMock
	s.podManager.AddPod(pod, "node1", device.PodDevices{})

	bindBound := atomic.Bool{}
	s.kubeClient.(*fake.Clientset).PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() == "binding" {
			bindBound.Store(true)
		}
		return false, nil, nil
	})

	done := make(chan struct {
		res *extenderv1.ExtenderBindingResult
		err error
	}, 1)
	go func() {
		res, err := s.Bind(args)
		done <- struct {
			res *extenderv1.ExtenderBindingResult
			err error
		}{res, err}
	}()

	require.Eventually(t, func() bool { return lockAttempt.Load() >= 1 }, time.Second, 10*time.Millisecond)

	s.allocLock.Lock()
	s.podManager.DelPod(pod)
	s.podManager.AddPod(pod, "node2", device.PodDevices{})
	s.allocLock.Unlock()
	_, err := s.kubeClient.CoreV1().Pods(pod.Namespace).Patch(
		context.Background(), pod.Name, types.MergePatchType,
		[]byte(`{"metadata":{"annotations":{"`+util.AssignedNodeAnnotations+`":"node2"}}}`),
		metav1.PatchOptions{},
	)
	require.NoError(t, err)

	got := <-done
	require.NoError(t, got.err)
	require.Contains(t, got.res.Error, "node2")
	require.False(t, bindBound.Load(), "stale Bind must not bind pod to node1 after reschedule to node2")
	require.GreaterOrEqual(t, customMock.releaseCalls.Load(), int32(1), "node1 lock must be released")

	pi, reserved := s.podManager.GetPod(pod)
	require.True(t, reserved)
	require.Equal(t, "node2", pi.NodeID)
}

func Test_Bind_RejectsReleasedReservationAfterNodeLockWait(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-released", Namespace: "default", UID: types.UID("uid-released"),
			Labels:      map[string]string{util.PodGroupLabel: "my-training-job"},
			Annotations: map[string]string{util.AssignedNodeAnnotations: "node1", util.AssignedTimeAnnotations: "100"},
		},
	}
	var lockAttempt atomic.Int32
	mock := &bindLockMockDevice{}
	s, args, cleanup := setupBindLockRetryTest(t, 3*time.Second, pod, mock)
	defer cleanup()

	customMock := &transactionMockDevice{
		name: "bind-lock-mock",
		lockErrFunc: func(attempt int64) error {
			if attempt == 1 {
				lockAttempt.Add(1)
				return errContention
			}
			return nil
		},
	}
	device.DevicesMap["bind-lock-mock"] = customMock
	s.podManager.AddPod(pod, "node1", device.PodDevices{})

	done := make(chan *extenderv1.ExtenderBindingResult, 1)
	go func() {
		res, err := s.Bind(args)
		require.NoError(t, err)
		done <- res
	}()

	require.Eventually(t, func() bool { return lockAttempt.Load() >= 1 }, time.Second, 10*time.Millisecond)

	s.allocLock.Lock()
	s.podManager.DelPod(pod)
	s.markReservationReleased(pod.UID, reservationKey(pod))
	s.allocLock.Unlock()

	res := <-done
	require.Contains(t, res.Error, "already released")
	require.GreaterOrEqual(t, customMock.releaseCalls.Load(), int32(1))
}

func Test_Bind_RejectsClearedReservationAfterNodeLockWait(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-cleared", Namespace: "default", UID: types.UID("uid-cleared"),
			Labels: map[string]string{util.PodGroupLabel: "my-training-job"},
			Annotations: map[string]string{
				util.AssignedNodeAnnotations: "node1",
				util.AssignedTimeAnnotations: "100",
				util.AllocationIDAnnotation:  "alloc-1",
			},
		},
	}
	var lockAttempt atomic.Int32
	mock := &bindLockMockDevice{}
	s, args, cleanup := setupBindLockRetryTest(t, 3*time.Second, pod, mock)
	defer cleanup()

	customMock := &transactionMockDevice{
		name: "bind-lock-mock",
		lockErrFunc: func(attempt int64) error {
			if attempt == 1 {
				lockAttempt.Add(1)
				return errContention
			}
			return nil
		},
	}
	device.DevicesMap["bind-lock-mock"] = customMock
	s.podManager.AddPod(pod, "node1", device.PodDevices{})

	bindBound := atomic.Bool{}
	s.kubeClient.(*fake.Clientset).PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() == "binding" {
			bindBound.Store(true)
		}
		return false, nil, nil
	})

	done := make(chan *extenderv1.ExtenderBindingResult, 1)
	go func() {
		res, err := s.Bind(args)
		require.NoError(t, err)
		done <- res
	}()

	require.Eventually(t, func() bool { return lockAttempt.Load() >= 1 }, time.Second, 10*time.Millisecond)

	// Simulate releaseOnSchedulingFailureLocked + clearReleasedAllocation having
	// removed the pod from podManager and stripped its annotations from the API server.
	s.allocLock.Lock()
	s.podManager.DelPod(pod)
	s.allocLock.Unlock()
	_, err := s.kubeClient.CoreV1().Pods(pod.Namespace).Patch(
		context.Background(), pod.Name, types.MergePatchType,
		[]byte(`{"metadata":{"annotations":{"`+util.AssignedNodeAnnotations+`":null,"`+util.AssignedTimeAnnotations+`":null,"`+util.AllocationIDAnnotation+`":null}}}`),
		metav1.PatchOptions{},
	)
	require.NoError(t, err)

	res := <-done
	require.Contains(t, res.Error, "already released")
	require.False(t, bindBound.Load(), "stale Bind must not bind pod after reservation annotations were cleared")
	require.GreaterOrEqual(t, customMock.releaseCalls.Load(), int32(1))
}

type transactionMockDevice struct {
	registerMockDevice
	name         string
	lockErr      error
	lockErrFunc  func(attempt int64) error // optional dynamic lock error generator
	releaseErr   error                     // returned by ReleaseNodeLock; exercises rollback error branch
	lockCalls    atomic.Int32
	releaseCalls atomic.Int32

	// events records the sequence of "lock:<name>" and "release:<name>" calls.
	// The pointer is shared across all devices in a test so ordering is global.
	events *[]string
	mu     sync.Mutex
}

func (m *transactionMockDevice) CommonWord() string { return m.name }
func (m *transactionMockDevice) LockNode(_ *corev1.Node, _ *corev1.Pod) error {
	attempt := m.lockCalls.Add(1)
	if m.events != nil {
		m.mu.Lock()
		*m.events = append(*m.events, "lock:"+m.name)
		m.mu.Unlock()
	}
	if m.lockErrFunc != nil {
		return m.lockErrFunc(int64(attempt))
	}
	return m.lockErr
}
func (m *transactionMockDevice) ReleaseNodeLock(_ *corev1.Node, _ *corev1.Pod) error {
	m.releaseCalls.Add(1)
	if m.events != nil {
		m.mu.Lock()
		*m.events = append(*m.events, "release:"+m.name)
		m.mu.Unlock()
	}
	return m.releaseErr
}

func Test_lockAllDevices_Transactional(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"}}
	errMockFailed := fmt.Errorf("mock lock failed")

	t.Run("AllLocksSucceed", func(t *testing.T) {
		oldDevicesMap := device.DevicesMap
		defer func() { device.DevicesMap = oldDevicesMap }()

		dev1 := &transactionMockDevice{name: "backend1"}
		dev2 := &transactionMockDevice{name: "backend2"}
		dev3 := &transactionMockDevice{name: "backend3"}
		device.DevicesMap = map[string]device.Devices{
			"backend1": dev1,
			"backend2": dev2,
			"backend3": dev3,
		}

		s := Scheduler{}
		err := s.lockAllDevices(node, pod)
		assert.NilError(t, err)
		assert.Equal(t, dev1.lockCalls.Load(), int32(1))
		assert.Equal(t, dev2.lockCalls.Load(), int32(1))
		assert.Equal(t, dev3.lockCalls.Load(), int32(1))
		assert.Equal(t, dev1.releaseCalls.Load(), int32(0))
		assert.Equal(t, dev2.releaseCalls.Load(), int32(0))
		assert.Equal(t, dev3.releaseCalls.Load(), int32(0))
	})

	t.Run("FirstBackendFails", func(t *testing.T) {
		oldDevicesMap := device.DevicesMap
		defer func() { device.DevicesMap = oldDevicesMap }()

		dev1 := &transactionMockDevice{name: "backend1", lockErr: errMockFailed}
		dev2 := &transactionMockDevice{name: "backend2"}
		dev3 := &transactionMockDevice{name: "backend3"}
		device.DevicesMap = map[string]device.Devices{
			"backend1": dev1,
			"backend2": dev2,
			"backend3": dev3,
		}

		s := Scheduler{}
		err := s.lockAllDevices(node, pod)
		assert.ErrorIs(t, err, errMockFailed)
		assert.Equal(t, dev1.lockCalls.Load(), int32(1))
		assert.Equal(t, dev2.lockCalls.Load(), int32(0))
		assert.Equal(t, dev3.lockCalls.Load(), int32(0))
		assert.Equal(t, dev1.releaseCalls.Load(), int32(0))
		assert.Equal(t, dev2.releaseCalls.Load(), int32(0))
		assert.Equal(t, dev3.releaseCalls.Load(), int32(0))
	})

	// LastBackendFails: backend1 and backend2 both acquire locks, backend3 fails.
	// This verifies:
	//   - backend1 and backend2 are each released exactly once.
	//   - backend3 is NOT released.
	//   - rollback is in reverse acquisition order: release:backend2 before release:backend1.
	t.Run("LastBackendFails", func(t *testing.T) {
		oldDevicesMap := device.DevicesMap
		defer func() { device.DevicesMap = oldDevicesMap }()

		events := &[]string{}
		dev1 := &transactionMockDevice{name: "backend1", events: events}
		dev2 := &transactionMockDevice{name: "backend2", events: events}
		dev3 := &transactionMockDevice{name: "backend3", lockErr: errMockFailed, events: events}
		device.DevicesMap = map[string]device.Devices{
			"backend1": dev1,
			"backend2": dev2,
			"backend3": dev3,
		}

		s := Scheduler{}
		err := s.lockAllDevices(node, pod)
		assert.ErrorIs(t, err, errMockFailed)

		// Call counts
		assert.Equal(t, dev1.lockCalls.Load(), int32(1))
		assert.Equal(t, dev2.lockCalls.Load(), int32(1))
		assert.Equal(t, dev3.lockCalls.Load(), int32(1))
		assert.Equal(t, dev1.releaseCalls.Load(), int32(1))
		assert.Equal(t, dev2.releaseCalls.Load(), int32(1))
		assert.Equal(t, dev3.releaseCalls.Load(), int32(0))

		// Verify event order: lock1, lock2, lock3(fail), release2, release1
		assert.DeepEqual(t, *events, []string{
			"lock:backend1",
			"lock:backend2",
			"lock:backend3",
			"release:backend2",
			"release:backend1",
		})
	})

	// SubsequentAttemptSucceedsAfterRollback: confirms that after a failed+rollback attempt,
	// a subsequent lockAllDevices() call with the failure cleared succeeds cleanly.
	t.Run("SubsequentAttemptSucceedsAfterRollback", func(t *testing.T) {
		oldDevicesMap := device.DevicesMap
		defer func() { device.DevicesMap = oldDevicesMap }()

		dev1 := &transactionMockDevice{name: "backend1"}
		dev2 := &transactionMockDevice{name: "backend2"}
		dev3 := &transactionMockDevice{name: "backend3", lockErr: errMockFailed}
		device.DevicesMap = map[string]device.Devices{
			"backend1": dev1,
			"backend2": dev2,
			"backend3": dev3,
		}

		s := Scheduler{}

		// First attempt: backend3 fails → rollback
		err := s.lockAllDevices(node, pod)
		assert.ErrorIs(t, err, errMockFailed)
		assert.Equal(t, dev1.releaseCalls.Load(), int32(1))
		assert.Equal(t, dev2.releaseCalls.Load(), int32(1))
		assert.Equal(t, dev3.releaseCalls.Load(), int32(0))

		// Clear the failure for backend3
		dev3.lockErr = nil

		// Second attempt: all succeed
		err = s.lockAllDevices(node, pod)
		assert.NilError(t, err)
		assert.Equal(t, dev1.lockCalls.Load(), int32(2))
		assert.Equal(t, dev2.lockCalls.Load(), int32(2))
		assert.Equal(t, dev3.lockCalls.Load(), int32(2))
		// No additional releases
		assert.Equal(t, dev1.releaseCalls.Load(), int32(1))
		assert.Equal(t, dev2.releaseCalls.Load(), int32(1))
		assert.Equal(t, dev3.releaseCalls.Load(), int32(0))
	})

	// RollbackReleaseError: backend1 and backend2 acquire locks, backend3's LockNode fails.
	// During rollback, backend2's ReleaseNodeLock returns an error, but rollback continues
	// and backend1's ReleaseNodeLock is still executed.
	// Verifies:
	//   - backend1: LockNode succeeds (1), ReleaseNodeLock succeeds (1).
	//   - backend2: LockNode succeeds (1), ReleaseNodeLock returns a release error (1).
	//   - backend3: LockNode fails with errMockFailed (1), ReleaseNodeLock is NOT called (0).
	//   - Rollback continues despite backend2's release error.
	//   - The original LockNode error from backend3 is returned (not overwritten by backend2's release error).
	t.Run("RollbackReleaseError", func(t *testing.T) {
		oldDevicesMap := device.DevicesMap
		defer func() { device.DevicesMap = oldDevicesMap }()

		errRelease := fmt.Errorf("mock release failed")
		events := &[]string{}
		dev1 := &transactionMockDevice{name: "backend1", events: events}
		dev2 := &transactionMockDevice{name: "backend2", releaseErr: errRelease, events: events}
		dev3 := &transactionMockDevice{name: "backend3", lockErr: errMockFailed, events: events}
		device.DevicesMap = map[string]device.Devices{
			"backend1": dev1,
			"backend2": dev2,
			"backend3": dev3,
		}

		s := Scheduler{}
		err := s.lockAllDevices(node, pod)

		// Original LockNode error from backend3 must be returned, not backend2's release error.
		assert.ErrorIs(t, err, errMockFailed)

		// Call count assertions:
		assert.Equal(t, dev1.lockCalls.Load(), int32(1))
		assert.Equal(t, dev1.releaseCalls.Load(), int32(1))
		assert.Equal(t, dev2.lockCalls.Load(), int32(1))
		assert.Equal(t, dev2.releaseCalls.Load(), int32(1))
		assert.Equal(t, dev3.lockCalls.Load(), int32(1))
		assert.Equal(t, dev3.releaseCalls.Load(), int32(0))

		// Verify event sequence: lock1, lock2, lock3(fail), release2(err), release1
		assert.DeepEqual(t, *events, []string{
			"lock:backend1",
			"lock:backend2",
			"lock:backend3",
			"release:backend2",
			"release:backend1",
		})
	})

	// AcquireNodeLocks_RetryLoop_ReleaseCount: exercises the REAL acquireNodeLocks() retry loop
	// when a podgroup member encounters node-lock contention on attempt 1 and succeeds on attempt 2.
	// Verifies:
	//   - backend1 is locked on attempt 1, then backend2 returns nodelockutil.ErrNodeLockContention.
	//   - rollback in lockAllDevices() releases backend1 exactly once for attempt 1 (release:backend1).
	//   - acquireNodeLocks() catches contention error and enters retry loop.
	//   - on attempt 2, backend1 and backend2 both lock successfully.
	//   - acquireNodeLocks() returns nil.
	//   - total release count for backend1 is 1 (no duplicate releases from acquireNodeLocks).
	//   - total release count for backend2 is 0.
	t.Run("AcquireNodeLocks_RetryLoop_ReleaseCount", func(t *testing.T) {
		oldDevicesMap := device.DevicesMap
		defer func() { device.DevicesMap = oldDevicesMap }()

		oldTimeout := config.NodeLockRetryTimeout
		config.NodeLockRetryTimeout = 5 * time.Second
		defer func() { config.NodeLockRetryTimeout = oldTimeout }()

		pgPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pod1",
				Namespace: "default",
				Labels:    map[string]string{util.PodGroupLabel: "pg1"},
			},
		}

		events := &[]string{}
		dev1 := &transactionMockDevice{name: "backend1", events: events}
		dev2 := &transactionMockDevice{
			name:   "backend2",
			events: events,
			lockErrFunc: func(attempt int64) error {
				if attempt == 1 {
					return nodelockutil.ErrNodeLockContention
				}
				return nil
			},
		}
		device.DevicesMap = map[string]device.Devices{
			"backend1": dev1,
			"backend2": dev2,
		}

		s := Scheduler{}
		err := s.acquireNodeLocks(node, pgPod)

		// Verification:
		// 1. acquireNodeLocks() returns nil (second attempt succeeded)
		assert.NilError(t, err)

		// 2. Call counts: both backends locked twice (attempt 1 & attempt 2)
		assert.Equal(t, dev1.lockCalls.Load(), int32(2))
		assert.Equal(t, dev2.lockCalls.Load(), int32(2))

		// 3. Release counts: backend1 released EXACTLY ONCE (during attempt 1 rollback).
		//    backend2 NEVER released (failed attempt 1 before lock was acquired, succeeded attempt 2).
		//    NO duplicate release was issued by acquireNodeLocks().
		assert.Equal(t, dev1.releaseCalls.Load(), int32(1))
		assert.Equal(t, dev2.releaseCalls.Load(), int32(0))

		// 4. Exact sequence of events across the real retry loop:
		//    Attempt 1: lock1, lock2(fail -> contention) -> release1 (rollback)
		//    Attempt 2: lock1, lock2(succeed)
		assert.DeepEqual(t, *events, []string{
			"lock:backend1",
			"lock:backend2",
			"release:backend1",
			"lock:backend1",
			"lock:backend2",
		})
	})
}

func TestSchedulerIsSynced(t *testing.T) {
	s := &Scheduler{}
	assert.Equal(t, false, s.IsSynced())

	s.synced.Store(true)

	assert.Equal(t, true, s.IsSynced())
}

// failingNodeLister is a NodeLister whose List always fails, used to exercise
// the list-error branch of register.
type failingNodeLister struct{ err error }

func (l failingNodeLister) List(labels.Selector) ([]*corev1.Node, error) { return nil, l.err }
func (l failingNodeLister) Get(string) (*corev1.Node, error)             { return nil, l.err }

// Test_register_LastSyncSuccessTime verifies that a successful sync records the
// time and a failed sync keeps the previous value.
func Test_register_LastSyncSuccessTime(t *testing.T) {
	oldDevicesMap := device.DevicesMap
	device.DevicesMap = map[string]device.Devices{}
	t.Cleanup(func() { device.DevicesMap = oldDevicesMap })

	s := NewScheduler()
	t.Cleanup(func() { close(s.stopCh) })

	oldKubeClient := client.KubeClient
	client.KubeClient = fake.NewClientset()
	t.Cleanup(func() { client.KubeClient = oldKubeClient })
	s.kubeClient = client.KubeClient

	informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	s.nodeLister = informerFactory.Core().V1().Nodes().Lister()

	assert.Equal(t, int64(0), s.LastSyncSuccessTime())

	before := time.Now().Unix()
	s.register(labels.Everything())
	assert.Assert(t, s.LastSyncSuccessTime() >= before)

	s.lastSyncSuccessTime.Store(1)
	s.nodeLister = failingNodeLister{err: errors.New("list failed")}
	s.register(labels.Everything())
	assert.Equal(t, int64(1), s.LastSyncSuccessTime())
}

// Test_register_OverviewIncludesCachedNodesOutsideSelector covers a cached node
// that stops matching the registration selector. The selector controls which
// nodes are refreshed, but overviewstatus must continue to include the entire
// registered-node cache for metrics.
func Test_register_OverviewIncludesCachedNodesOutsideSelector(t *testing.T) {
	oldDevicesMap := device.DevicesMap
	device.DevicesMap = map[string]device.Devices{}
	t.Cleanup(func() { device.DevicesMap = oldDevicesMap })

	s := NewScheduler()
	t.Cleanup(func() { close(s.stopCh) })

	oldKubeClient := client.KubeClient
	client.KubeClient = fake.NewClientset()
	t.Cleanup(func() { client.KubeClient = oldKubeClient })
	s.kubeClient = client.KubeClient

	informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	s.nodeLister = informerFactory.Core().V1().Nodes().Lister()

	selectedNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "node-a",
		Labels: map[string]string{"registration": "enabled"},
	}}
	unselectedNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-b"}}
	nodeIndexer := informerFactory.Core().V1().Nodes().Informer().GetIndexer()
	require.NoError(t, nodeIndexer.Add(selectedNode))
	require.NoError(t, nodeIndexer.Add(unselectedNode))

	s.addNode(selectedNode.Name, testNodeInfo(selectedNode.Name, 1))
	s.addNode(unselectedNode.Name, testNodeInfo(unselectedNode.Name, 1))

	s.register(labels.SelectorFromSet(labels.Set{"registration": "enabled"}))

	overview := *s.InspectAllNodesUsage()
	require.Len(t, overview, 2)
	assert.Assert(t, overview["node-a"] != nil)
	assert.Assert(t, overview["node-b"] != nil)
}

// TestFilterInvalidDeviceRequestFailsClosed makes sure a pod whose container
// declares a HAMi device resource with an invalid value is rejected by the
// filter instead of being treated as device-less and bound without any GPU.
func TestFilterInvalidDeviceRequestFailsClosed(t *testing.T) {
	require.NoError(t, config.InitDevicesWithConfig(&config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName: "hami.io/gpu", ResourceMemoryName: "hami.io/gpumem",
			ResourceCoreName: "hami.io/gpucores", DefaultGPUNum: 1,
		},
	}))
	s := NewScheduler()
	client.KubeClient = fake.NewClientset()
	s.kubeClient = client.KubeClient
	s.podLister = informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour).Core().V1().Pods().Lister()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: "uid-ic", Name: "invalid-cores", Namespace: "ns-invalid"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "c",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"hami.io/gpu":      *resource.NewQuantity(1, resource.BinarySI),
				"hami.io/gpucores": *resource.NewQuantity(150, resource.BinarySI),
			}},
		}}},
	}
	_, err := client.KubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)
	nodeNames := []string{"node1"}
	res, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &nodeNames})
	require.Error(t, err)
	assert.ErrorContains(t, err, "out of range")
	assert.Assert(t, res != nil)
	assert.Equal(t, res.Error, err.Error())
	// No node may survive: the pod must not be schedulable as device-less.
	assert.Assert(t, res.Nodes == nil && res.NodeNames == nil)
}

// Test_register_PrintedLogPrunedOnNodeDelete covers the printedLog bookkeeping
// across a node's full lifecycle. The map used to be a loop-local in
// RegisterFromNodeAnnotations, so onDelNode could not reach it: entries
// accumulated for every node name ever seen, and a node recreated under an old
// name was logged at V(5) as "updated" instead of at info level as "added".
func Test_register_PrintedLogPrunedOnNodeDelete(t *testing.T) {
	oldDevicesMap := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = oldDevicesMap })

	device.DevicesMap = map[string]device.Devices{
		"mock-vendor": &registerMockDevice{
			nodeDevices: []*device.DeviceInfo{{
				ID:           "gpu-1",
				DeviceVendor: "mock-vendor",
				Health:       true,
			}},
			health:     true,
			needUpdate: true,
		},
	}

	s := NewScheduler()
	s.stopCh = make(chan struct{})
	t.Cleanup(func() { close(s.stopCh) })

	oldKubeClient := client.KubeClient
	client.KubeClient = fake.NewClientset()
	t.Cleanup(func() { client.KubeClient = oldKubeClient })
	s.kubeClient = client.KubeClient

	t.Setenv("POD_NAMESPACE", "default")
	t.Setenv("POD_NAME", "scheduler-0")

	informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	s.nodeLister = informerFactory.Core().V1().Nodes().Lister()

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	require.NoError(t, informerFactory.Core().V1().Nodes().Informer().GetIndexer().Add(node))

	// A second node stands in for the rest of the cluster: deleting node-1 must
	// not disturb it.
	s.lock.Lock()
	s.printedLog["node-2"] = true
	s.lock.Unlock()

	// First registration logs the node as added and records it.
	s.register(labels.Everything())
	s.lock.RLock()
	assert.Equal(t, true, s.printedLog["node-1"], "first registration should record the node")
	s.lock.RUnlock()

	// Deleting the node must drop its entry, and only its entry.
	s.onDelNode(node)
	s.lock.RLock()
	_, stillPresent := s.printedLog["node-1"]
	assert.Equal(t, false, stillPresent, "deleting a node should prune its printedLog entry")
	assert.Equal(t, true, s.printedLog["node-2"], "deleting a node must not disturb other nodes")
	s.lock.RUnlock()

	// A node returning under the same name is treated as newly added again.
	s.register(labels.Everything())
	s.lock.RLock()
	assert.Equal(t, true, s.printedLog["node-1"], "a recreated node should be recorded again")
	s.lock.RUnlock()
}

// seedPods makes pods resolvable to Filter, which verifies the request against
// the live object before it touches any reservation.
func seedPods(t *testing.T, s *Scheduler, pods ...*corev1.Pod) {
	t.Helper()
	if s.kubeClient == nil {
		s.kubeClient = fake.NewClientset()
	}
	for _, p := range pods {
		if _, err := s.kubeClient.CoreV1().Pods(p.Namespace).Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
			t.Fatalf("failed to seed pod %s/%s: %v", p.Namespace, p.Name, err)
		}
	}
}

// testNodeInfo builds a registered node carrying gpus idle NVIDIA devices.
func testNodeInfo(name string, gpus int) *device.NodeInfo {
	infos := make([]device.DeviceInfo, 0, gpus)
	for j := range gpus {
		infos = append(infos, device.DeviceInfo{
			ID:           fmt.Sprintf("%s-gpu-%d", name, j),
			Index:        uint(j),
			Count:        10,
			Devmem:       8192,
			Devcore:      100,
			Type:         nvidia.NvidiaGPUDevice,
			Numa:         j % 2,
			Health:       true,
			DeviceVendor: nvidia.NvidiaGPUDevice,
		})
	}
	return &device.NodeInfo{
		ID:      name,
		Node:    &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: infos},
	}
}

// Test_getNodesUsage_BuildsOnlyCandidateNodes pins the narrowing: Filter passes
// a candidate list and discards the second return value, so nodes outside that
// list must not be snapshotted at all.
func Test_getNodesUsage_BuildsOnlyCandidateNodes(t *testing.T) {
	nodeMage := newNodeManager()
	for _, name := range []string{"node1", "node2", "node3"} {
		nodeMage.addNode(name, testNodeInfo(name, 2))
	}
	s := Scheduler{nodeManager: nodeMage, podManager: device.NewPodManager()}

	candidates := []string{"node2"}
	cachenodeMap, overallnodeMap, failedNodes, err := s.getNodesUsage(&candidates, nil)
	assert.NilError(t, err)
	assert.Equal(t, len(failedNodes), 0)

	assert.Equal(t, len(*cachenodeMap), 1)
	assert.Equal(t, len(*overallnodeMap), 1)
	for _, absent := range []string{"node1", "node3"} {
		_, present := (*overallnodeMap)[absent]
		assert.Assert(t, !present, "%s was snapshotted but is not a candidate", absent)
	}
	_, present := (*cachenodeMap)["node2"]
	assert.Assert(t, present, "node2 is a candidate and must be snapshotted")
}

// Test_getNodesUsage_NilCandidatesBuildsEveryNode covers the register loop's
// contract: it needs usage for every node, because s.overviewstatus drives the
// node metrics.
func Test_getNodesUsage_NilCandidatesBuildsEveryNode(t *testing.T) {
	nodeMage := newNodeManager()
	for _, name := range []string{"node1", "node2", "node3"} {
		nodeMage.addNode(name, testNodeInfo(name, 2))
	}
	s := Scheduler{nodeManager: nodeMage, podManager: device.NewPodManager()}

	cachenodeMap, overallnodeMap, _, err := s.getNodesUsage(nil, nil)
	assert.NilError(t, err)
	assert.Equal(t, len(*overallnodeMap), 3)
	// The candidate map stays empty when no candidate list was supplied.
	assert.Equal(t, len(*cachenodeMap), 0)
}

// Test_buildNodeUsage_LeavesPodInfosNil documents that the per-device PodInfos
// slice is not preallocated. Every consumer ranges over it or appends to it.
func Test_buildNodeUsage_LeavesPodInfosNil(t *testing.T) {
	usage := buildNodeUsage(testNodeInfo("node1", 1), nil)
	assert.Equal(t, len(usage.Devices.DeviceLists), 1)
	assert.Assert(t, usage.Devices.DeviceLists[0].Device.PodInfos == nil)
}

// TestSchedulerStopIsIdempotent checks that repeated Stop calls close stopCh
// once without panicking.
func TestSchedulerStopIsIdempotent(t *testing.T) {
	s := &Scheduler{stopCh: make(chan struct{})}
	s.Stop()
	s.Stop()
	select {
	case <-s.stopCh:
	default:
		t.Fatal("Stop did not close stopCh")
	}
}

// withInitialAllocationFailures includes zero-valued constructor series in metric expectations.
func withInitialAllocationFailures(want string) string {
	const header = "# TYPE hami_scheduler_allocation_failures_total counter\n"
	if !strings.Contains(want, header) {
		want += "\n# HELP hami_scheduler_allocation_failures_total HAMi device allocation failures.\n" + header
	}
	reasons := map[string][]string{
		"filter":   {"no_fit", "internal", "annotation_patch"},
		"bind":     {"lookup", "identity", "lock", "annotation_patch", "bind"},
		"allocate": {"device_plugin", "timeout"},
	}
	for _, deviceType := range []string{"unknown", "mixed"} {
		for phase, names := range reasons {
			for _, reason := range names {
				series := fmt.Sprintf("hami_scheduler_allocation_failures_total{device_type=\"%s\",failure_reason=\"%s\",phase=\"%s\"}", deviceType, reason, phase)
				if !strings.Contains(want, series) {
					want += series + " 0\n"
				}
			}
		}
	}
	return want
}
