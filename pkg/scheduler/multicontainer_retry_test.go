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
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// retryFixture registers two identical shared GPUs and restores an existing
// workload's allocation from its annotations, as the Pod informer does.
func retryFixture(t *testing.T, policy string, largeFirst bool, quota int64) (*Scheduler, *corev1.Pod) {
	t.Helper()
	resetQuotaManager(t)
	pod := asking("job", 1000, 7000)
	pod.Annotations = map[string]string{util.GPUSchedulerPolicyAnnotationKey: policy}
	pod.Spec.Containers[0].Name = "small"
	large := *pod.Spec.Containers[0].DeepCopy()
	large.Name = "large"
	large.Resources.Limits[moveMem] = resource.MustParse("12000")
	pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "cpu-only"}, large)
	if largeFirst {
		pod.Spec.Containers[0], pod.Spec.Containers[2] = pod.Spec.Containers[2], pod.Spec.Containers[0]
	}
	s, _ := filterLeader(t, pod, 2)
	s.quotaManager = device.GetLocalCache()
	info := testNodeInfo(moveNodeX, 2)
	for i := range info.Devices[nvidia.NvidiaGPUDevice] {
		info.Devices[nvidia.NvidiaGPUDevice][i].Devmem = 16384
		info.Devices[nvidia.NvidiaGPUDevice][i].Mode = nvidia.HamiCoreMode
		info.Devices[nvidia.NvidiaGPUDevice][i].Type = "NVIDIA RTX A4000"
	}
	s.addNode(moveNodeX, info)
	old := assignedTo(asking("existing", 10, 8000), moveNodeX, 8000)
	old.Spec.NodeName = moveNodeX
	for k, v := range old.Annotations {
		old.Annotations[k] = strings.ReplaceAll(v, moveNodeX+"-gpu-0", moveNodeX+"-gpu-1")
	}
	s.onAddPod(old)
	if quota > 0 {
		s.quotaManager.AddQuota(&corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "quota", Namespace: pod.Namespace}, Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourceName("requests." + moveMem): *resource.NewQuantity(quota, resource.DecimalSI)}}})
	}
	return s, pod
}

func TestMultiContainerAlternativePlacement(t *testing.T) {
	for _, tc := range []struct {
		name, policy string
		largeFirst   bool
	}{
		{"spread small first", "spread", false}, {"spread large first", "spread", true},
		{"binpack small first", "binpack", false}, {"binpack large first", "binpack", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, pod := retryFixture(t, tc.policy, tc.largeFirst, 27000)
			require.True(t, filterOn(t, s, pod, moveNodeX))
			live, err := s.kubeClient.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
			require.NoError(t, err)
			rows, err := device.DecodePodDevices(device.SupportDevices, live.Annotations)
			require.NoError(t, err)
			allocations := rows[nvidia.NvidiaGPUDevice]
			require.GreaterOrEqual(t, len(allocations), 3)
			require.Empty(t, allocations[1], "CPU-only container retains its annotation slot")
			for i, ctr := range pod.Spec.Containers {
				if ctr.Name == "cpu-only" {
					continue
				}
				require.Len(t, allocations[i], 1)
				if ctr.Name == "large" {
					require.Equal(t, moveNodeX+"-gpu-0", allocations[i][0].UUID)
					require.EqualValues(t, 12000, allocations[i][0].Usedmem)
				} else {
					require.Equal(t, moveNodeX+"-gpu-1", allocations[i][0].UUID)
					require.EqualValues(t, 7000, allocations[i][0].Usedmem)
				}
			}
			require.EqualValues(t, 27000, (*s.quotaManager.GetResourceQuota()[pod.Namespace])[moveMem].Used)
		})
	}
}

func TestMultiContainerAlternativePlacementRollback(t *testing.T) {
	s, pod := retryFixture(t, "spread", false, 26000)
	before := s.quotaManager.GetResourceQuota()
	for range 2 {
		require.False(t, filterOn(t, s, pod, moveNodeX))
		_, ok := s.podManager.GetPod(pod)
		require.False(t, ok)
		require.Equal(t, before, s.quotaManager.GetResourceQuota())
		require.Equal(t, int64(0), gpuUsedmem(t, s)[moveNodeX+"-gpu-0"])
		require.Equal(t, int64(8000), gpuUsedmem(t, s)[moveNodeX+"-gpu-1"])
	}
}

func TestMultiContainerAlternativePlacementInfeasible(t *testing.T) {
	s, pod := retryFixture(t, "spread", false, 0)
	pod.Spec.Containers[2].Resources.Limits[moveMem] = resource.MustParse("17000")
	_, err := s.kubeClient.CoreV1().Pods(pod.Namespace).Update(context.Background(), pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	before := s.quotaManager.GetResourceQuota()
	require.False(t, filterOn(t, s, pod, moveNodeX))
	require.Equal(t, before, s.quotaManager.GetResourceQuota())
	_, allocated := s.podManager.GetPod(pod)
	require.False(t, allocated)
}

func TestMultiContainerAlternativePlacementExclusions(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	tests := []struct {
		name   string
		change func(*NodeUsage, *corev1.Pod, device.PodDeviceRequests)
	}{
		{"MIG", func(node *NodeUsage, _ *corev1.Pod, _ device.PodDeviceRequests) {
			node.Devices.DeviceLists[0].Device.Mode = nvidia.MigMode
		}},
		{"MPS", func(node *NodeUsage, _ *corev1.Pod, _ device.PodDeviceRequests) {
			node.Devices.DeviceLists[0].Device.Mode = nvidia.MpsMode
		}},
		{"cgroup MPS", func(node *NodeUsage, _ *corev1.Pod, _ device.PodDeviceRequests) {
			node.Devices.DeviceLists[0].Device.Mode = nvidia.CgroupMode
		}},
		{"init container", func(_ *NodeUsage, pod *corev1.Pod, _ device.PodDeviceRequests) {
			pod.Spec.InitContainers = []corev1.Container{{Name: "init"}}
		}},
		{"sidecar", func(_ *NodeUsage, pod *corev1.Pod, _ device.PodDeviceRequests) {
			pod.Spec.InitContainers = []corev1.Container{{Name: "sidecar", RestartPolicy: &always}}
		}},
		{"RemoteGPU", func(_ *NodeUsage, _ *corev1.Pod, reqs device.PodDeviceRequests) {
			reqs[0] = device.ContainerDeviceRequests{"RemoteGPU": {Type: "RemoteGPU", Nums: 1, Memreq: 7000, MemPercentagereq: 101}}
		}},
		{"mixed backends", func(_ *NodeUsage, _ *corev1.Pod, reqs device.PodDeviceRequests) {
			reqs[0]["RemoteGPU"] = device.ContainerDeviceRequest{Type: "RemoteGPU", Nums: 1, Memreq: 1}
		}},
		{"multiple devices per container", func(_ *NodeUsage, _ *corev1.Pod, reqs device.PodDeviceRequests) {
			r := reqs[0][nvidia.NvidiaGPUDevice]
			r.Nums = 2
			reqs[0][nvidia.NvidiaGPUDevice] = r
		}},
		{"percentage memory", func(_ *NodeUsage, _ *corev1.Pod, reqs device.PodDeviceRequests) {
			r := reqs[0][nvidia.NvidiaGPUDevice]
			r.MemPercentagereq = 50
			reqs[0][nvidia.NvidiaGPUDevice] = r
		}},
		{"topology policy", func(_ *NodeUsage, pod *corev1.Pod, _ device.PodDeviceRequests) {
			pod.Annotations[util.GPUSchedulerPolicyAnnotationKey] = "topology-aware"
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, pod := retryFixture(t, "spread", false, 0)
			nodes, _, _, err := s.getNodesUsage(&[]string{moveNodeX}, pod)
			require.NoError(t, err)
			node := (*nodes)[moveNodeX]
			reqs, err := device.Resourcereqs(pod)
			require.NoError(t, err)
			tc.change(node, pod, reqs)
			before := node.DeepCopy()
			_, _, ok := retryAppContainers(node, reqs, pod, node.NodeInfo, allocationTypeKeys(reqs, nodeDeviceBaseTypes(node.Devices)), moveNodeX, util.DefaultDeviceScoringWeights())
			require.False(t, ok)
			require.Equal(t, before, node)
		})
	}
}
