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

package plugin

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/rm"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
)

// The GPUs of the test node, at NVML indices 0, 2 and 10.
const (
	limitGPU0  = "GPU-cccccccc-0000-0000-0000-000000000000"
	limitGPU2  = "GPU-aaaaaaaa-0000-0000-0000-000000000000"
	limitGPU10 = "GPU-bbbbbbbb-0000-0000-0000-000000000000"
)

// allocateWithLimits runs Allocate for a container that holds the annotated devices.
func allocateWithLimits(t *testing.T, annotation string, ids []string, preferred bool, env ...corev1.EnvVar) *kubeletdevicepluginv1beta1.ContainerAllocateResponse {
	t.Helper()
	return allocateContainerWithLimits(t, annotation, ids, preferred, corev1.Container{Name: "c0", Env: env})
}

func allocateContainerWithLimits(t *testing.T, annotation string, ids []string, preferred bool, ctr corev1.Container) *kubeletdevicepluginv1beta1.ContainerAllocateResponse {
	t.Helper()
	setupInRequestDevices(t)
	previous := enableGetPreferredAllocation
	enableGetPreferredAllocation = preferred
	t.Cleanup(func() { enableGetPreferredAllocation = previous })

	devices := map[string]*rm.Device{}
	for _, gpu := range []struct {
		id, index string
		memoryMiB uint64
	}{{limitGPU0, "0", 8000}, {limitGPU2, "2", 12000}, {limitGPU10, "10", 40000}} {
		dev := &rm.Device{Index: gpu.index, TotalMemory: gpu.memoryMiB * 1024 * 1024}
		dev.ID = gpu.id
		devices[gpu.id] = dev
	}
	plugin := newTestPluginWithRM(t, devices)
	plugin.schedulerConfig.DeviceCoreScaling = ptr(1.0)
	plugin.schedulerConfig.LimitDelivery = ptr(nvidia.LimitDeliveryFile)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-pod", Namespace: "default", UID: "pod-uid",
			Annotations: map[string]string{"hami.io/vgpu-devices-to-allocate": annotation},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{ctr}},
	}
	setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)

	response, err := plugin.Allocate(context.Background(), &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{{DevicesIds: ids}},
	})
	require.NoError(t, err)
	require.Len(t, response.ContainerResponses, 1)
	return response.ContainerResponses[0]
}

// TestAllocate_MemoryLimitsFollowGPUIndex checks that limit n belongs to the GPU the container
// numbers n, whatever order the scheduler or the kubelet lists the GPUs in.
func TestAllocate_MemoryLimitsFollowGPUIndex(t *testing.T) {
	for _, tc := range []struct {
		name       string
		annotation string
		ids        []string
		preferred  bool
	}{
		{
			name:       "scheduler order",
			annotation: limitGPU10 + ",NVIDIA,40000,50:" + limitGPU2 + ",NVIDIA,12000,50:" + limitGPU0 + ",NVIDIA,8000,50:;",
			ids:        []string{limitGPU0 + "-0", limitGPU2 + "-0", limitGPU10 + "-0"},
		},
		{
			name:       "kubelet order",
			annotation: limitGPU0 + ",NVIDIA,8000,50:" + limitGPU2 + ",NVIDIA,12000,50:" + limitGPU10 + ",NVIDIA,40000,50:;",
			ids:        []string{limitGPU2 + "-1", limitGPU10 + "-0", limitGPU0 + "-3"},
			preferred:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := allocateWithLimits(t, tc.annotation, tc.ids, tc.preferred)
			require.Equal(t, "8000m", response.Envs["CUDA_DEVICE_MEMORY_LIMIT_0"])
			require.Equal(t, "12000m", response.Envs["CUDA_DEVICE_MEMORY_LIMIT_1"])
			require.Equal(t, "40000m", response.Envs["CUDA_DEVICE_MEMORY_LIMIT_2"])
			// CUDA puts the fastest GPU first unless told otherwise.
			require.Equal(t, "PCI_BUS_ID", response.Envs["CUDA_DEVICE_ORDER"])

			limitsMount := findMount(response.Mounts, overrideEnvContainerPath)
			require.NotNil(t, limitsMount)
			content, err := os.ReadFile(limitsMount.HostPath)
			require.NoError(t, err)
			require.Contains(t, string(content), "CUDA_DEVICE_MEMORY_LIMIT_0=8000m\n"+
				"CUDA_DEVICE_MEMORY_LIMIT_1=12000m\nCUDA_DEVICE_MEMORY_LIMIT_2=40000m\n")
			// A login session reads the order from the file.
			require.Contains(t, string(content), "CUDA_DEVICE_ORDER=PCI_BUS_ID\n")
		})
	}
}

// TestAllocate_EqualMemoryLimitsKeepCUDAOrder checks that a container whose limits are all the
// same keeps the GPU order CUDA picks.
func TestAllocate_EqualMemoryLimitsKeepCUDAOrder(t *testing.T) {
	response := allocateWithLimits(t, limitGPU10+",NVIDIA,8000,50:"+limitGPU0+",NVIDIA,8000,50:;",
		[]string{limitGPU0 + "-0", limitGPU10 + "-0"}, false)
	require.Equal(t, "8000m", response.Envs["CUDA_DEVICE_MEMORY_LIMIT_0"])
	require.Equal(t, "8000m", response.Envs["CUDA_DEVICE_MEMORY_LIMIT_1"])
	require.NotContains(t, response.Envs, "CUDA_DEVICE_ORDER")
}

// TestAllocate_WholeGPUsKeepCUDAOrder checks that a container that runs without HAMi-core keeps
// the GPU order CUDA picks, whatever the sizes of its GPUs.
func TestAllocate_WholeGPUsKeepCUDAOrder(t *testing.T) {
	previous := wholeGPUDisableHAMiCore
	wholeGPUDisableHAMiCore = true
	t.Cleanup(func() { wholeGPUDisableHAMiCore = previous })
	response := allocateWithLimits(t, limitGPU10+",NVIDIA,40000,100:"+limitGPU0+",NVIDIA,8000,100:;",
		[]string{limitGPU0 + "-0", limitGPU10 + "-0"}, false)
	require.Equal(t, "true", response.Envs["CUDA_DISABLE_CONTROL"])
	require.NotContains(t, response.Envs, "CUDA_DEVICE_ORDER")
}

// TestAllocate_MemoryLimitsWithPodCUDAOrder checks that the limits are numbered by PCI bus only
// when the container numbers its GPUs that way. Any other order it chooses keeps the allocation
// order of the limits, and is not replaced by the limits file.
func TestAllocate_MemoryLimitsWithPodCUDAOrder(t *testing.T) {
	order := func(value string) corev1.EnvVar { return corev1.EnvVar{Name: "CUDA_DEVICE_ORDER", Value: value} }
	for _, tc := range []struct {
		name string
		env  []corev1.EnvVar
		pci  bool
	}{
		{name: "PCI bus", env: []corev1.EnvVar{order("PCI_BUS_ID")}, pci: true},
		{name: "fastest first", env: []corev1.EnvVar{order("FASTEST_FIRST")}},
		{name: "last value wins", env: []corev1.EnvVar{order("PCI_BUS_ID"), order("FASTEST_FIRST")}},
		{name: "unresolved reference", env: []corev1.EnvVar{{Name: "CUDA_DEVICE_ORDER", ValueFrom: &corev1.EnvVarSource{
			ConfigMapKeyRef: &corev1.ConfigMapKeySelector{Key: "order"},
		}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := allocateWithLimits(t, limitGPU10+",NVIDIA,40000,50:"+limitGPU0+",NVIDIA,8000,50:;",
				[]string{limitGPU0 + "-0", limitGPU10 + "-0"}, false, tc.env...)
			content, err := os.ReadFile(findMount(response.Mounts, overrideEnvContainerPath).HostPath)
			require.NoError(t, err)
			if tc.pci {
				require.Equal(t, "8000m", response.Envs["CUDA_DEVICE_MEMORY_LIMIT_0"])
				require.Equal(t, "40000m", response.Envs["CUDA_DEVICE_MEMORY_LIMIT_1"])
				// A login session does not have the container's environment.
				require.Contains(t, string(content), "CUDA_DEVICE_ORDER=PCI_BUS_ID\n")
				return
			}
			require.Equal(t, "40000m", response.Envs["CUDA_DEVICE_MEMORY_LIMIT_0"])
			require.Equal(t, "8000m", response.Envs["CUDA_DEVICE_MEMORY_LIMIT_1"])
			require.NotContains(t, response.Envs, "CUDA_DEVICE_ORDER")
			require.NotContains(t, string(content), "CUDA_DEVICE_ORDER")
		})
	}
}

// TestAllocate_MemoryLimitsWithPodGPUSelection checks that a container that picks its own GPUs, or
// takes variables from a source the plugin does not read, keeps the allocation order of the limits
// and the GPU order it had.
func TestAllocate_MemoryLimitsWithPodGPUSelection(t *testing.T) {
	visible := func(value string) corev1.EnvVar { return corev1.EnvVar{Name: "CUDA_VISIBLE_DEVICES", Value: value} }
	pciOrder := corev1.EnvVar{Name: "CUDA_DEVICE_ORDER", Value: "PCI_BUS_ID"}
	configMap := []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
		LocalObjectReference: corev1.LocalObjectReference{Name: "settings"},
	}}}
	for _, tc := range []struct {
		name string
		ctr  corev1.Container
	}{
		{name: "UUID list", ctr: corev1.Container{Env: []corev1.EnvVar{visible(limitGPU10 + "," + limitGPU0)}}},
		{name: "index list", ctr: corev1.Container{Env: []corev1.EnvVar{visible("1,0")}}},
		{name: "list before PCI bus order", ctr: corev1.Container{Env: []corev1.EnvVar{visible("1,0"), pciOrder}}},
		{name: "envFrom", ctr: corev1.Container{EnvFrom: configMap}},
		{name: "envFrom with PCI bus order", ctr: corev1.Container{EnvFrom: configMap, Env: []corev1.EnvVar{pciOrder}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.ctr.Name = "c0"
			response := allocateContainerWithLimits(t, limitGPU10+",NVIDIA,40000,50:"+limitGPU0+",NVIDIA,8000,50:;",
				[]string{limitGPU0 + "-0", limitGPU10 + "-0"}, false, tc.ctr)
			require.Equal(t, "40000m", response.Envs["CUDA_DEVICE_MEMORY_LIMIT_0"])
			require.Equal(t, "8000m", response.Envs["CUDA_DEVICE_MEMORY_LIMIT_1"])
			require.NotContains(t, response.Envs, "CUDA_DEVICE_ORDER")
			content, err := os.ReadFile(findMount(response.Mounts, overrideEnvContainerPath).HostPath)
			require.NoError(t, err)
			require.NotContains(t, string(content), "CUDA_DEVICE_ORDER")
		})
	}
}

// TestDevicesInMemoryLimitOrder_Replicas checks that a GPU is found when the inventory lists its
// time-slicing replicas instead of the GPU itself.
func TestDevicesInMemoryLimitOrder_Replicas(t *testing.T) {
	devices := map[string]*rm.Device{}
	for id, index := range map[string]string{limitGPU0: "0", limitGPU10: "10"} {
		for replica := range 2 {
			dev := &rm.Device{Index: index, Replicas: 2}
			dev.ID = string(rm.NewAnnotatedID(id, replica))
			devices[dev.ID] = dev
		}
	}
	plugin := newTestPluginWithRM(t, devices)
	ordered, ok := plugin.devicesInMemoryLimitOrder(device.ContainerDevices{
		{UUID: limitGPU10, Usedmem: 40000}, {UUID: limitGPU0, Usedmem: 8000},
	})
	require.True(t, ok)
	require.Equal(t, []string{limitGPU0, limitGPU10}, []string{ordered[0].UUID, ordered[1].UUID})
}

// TestAllocate_MemoryLimitsOfUnknownGPU checks that a GPU the plugin has no index for leaves the
// limits in allocation order instead of failing the pod.
func TestAllocate_MemoryLimitsOfUnknownGPU(t *testing.T) {
	response := allocateWithLimits(t, "GPU-unknown,NVIDIA,40000,50:"+limitGPU0+",NVIDIA,8000,50:;",
		[]string{limitGPU0 + "-0", limitGPU10 + "-0"}, false)
	require.Equal(t, "40000m", response.Envs["CUDA_DEVICE_MEMORY_LIMIT_0"])
	require.Equal(t, "8000m", response.Envs["CUDA_DEVICE_MEMORY_LIMIT_1"])
	require.NotContains(t, response.Envs, "CUDA_DEVICE_ORDER")
}
