// Copyright 2026 The HAMi Authors.
// SPDX-License-Identifier: Apache-2.0
package plugin

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/cdi"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/rm"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
)

func TestAllocateCgroupRejectsReservedEnvironment(t *testing.T) {
	plugin := &NvidiaDevicePlugin{}
	devreq := device.ContainerDevices{{UUID: "GPU-a", Usedmem: 1024}}
	response := &kubeletdevicepluginv1beta1.ContainerAllocateResponse{}

	require.NoError(t, plugin.allocateCgroup(&corev1.Container{Name: "main"}, devreq, response))
	require.Equal(t, "1024", response.Envs[nvidia.CgroupMemoryLimitEnv])
	require.Equal(t, "0", response.Envs[nvidia.CgroupMemoryRequestEnv])

	for _, name := range []string{"NVIDIA_GPU_MEMORY_LIMIT", "NVIDIA_GPU_MEMORY_REQUEST", "CUDA_MPS_PIPE_DIRECTORY"} {
		ctr := &corev1.Container{Name: "main", Env: []corev1.EnvVar{{Name: name, Value: "999999"}}}
		err := plugin.allocateCgroup(ctr, devreq, &kubeletdevicepluginv1beta1.ContainerAllocateResponse{})
		require.ErrorContains(t, err, "reserved")
	}
}

func TestAllocateCgroupTimeSlicingRejectsReservedEnvironment(t *testing.T) {
	setupInRequestDevices(t)
	plugin := newTestPlugin(t)
	plugin.operatingMode = nvidia.CgroupMode
	plugin.cgroupCompute = nvidia.CgroupComputeTimeSlicing
	plugin.deviceListStrategies = mustStrategies(t, "cdi-cri")
	*plugin.config.Flags.Plugin.DeviceIDStrategy = "uuid"
	plugin.cdiHandler = &cdi.InterfaceMock{QualifiedNameFunc: func(class, id string) string { return "nvidia.com/" + class + "=" + id }}
	plugin.rm = &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices {
		return rm.Devices{"GPU-a": {Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-a"}, TotalMemory: 8 << 30}}
	}}
	plugin.prepareCache = func(string, string) (string, error) {
		t.Fatal("cgroup time-slicing must not prepare libvgpu cache")
		return "", nil
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slice", Namespace: "default", UID: "pod",
			Annotations: map[string]string{device.InRequestDevices[nvidia.NvidiaGPUDevice]: "GPU-a,NVIDIA,2048,25:;"},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}},
	}
	setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)

	response, err := plugin.Allocate(context.Background(), &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{{DevicesIds: []string{"GPU-a-0"}}},
	})
	require.NoError(t, err)
	require.Len(t, response.ContainerResponses, 1)
	require.Equal(t, "2048", response.ContainerResponses[0].Envs[nvidia.CgroupMemoryLimitEnv])
	require.Equal(t, "0", response.ContainerResponses[0].Envs[nvidia.CgroupMemoryRequestEnv])

	pod.Annotations[device.InRequestDevices[nvidia.NvidiaGPUDevice]] = "GPU-a,NVIDIA,2048,25:;"
	pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "NVIDIA_GPU_MEMORY_LIMIT", Value: "999999"}}
	_, err = plugin.Allocate(context.Background(), &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{{DevicesIds: []string{"GPU-a-0"}}},
	})
	require.ErrorContains(t, err, "reserved")
}

func TestAllocateCgroupTimeSlicingRejectsMPSV3Pod(t *testing.T) {
	setupInRequestDevices(t)
	plugin := newTestPlugin(t)
	plugin.operatingMode = nvidia.CgroupMode
	plugin.cgroupCompute = nvidia.CgroupComputeTimeSlicing
	plugin.deviceListStrategies = mustStrategies(t, "cdi-cri")
	*plugin.config.Flags.Plugin.DeviceIDStrategy = "uuid"
	plugin.cdiHandler = &cdi.InterfaceMock{QualifiedNameFunc: func(class, id string) string { return "nvidia.com/" + class + "=" + id }}
	plugin.rm = &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices {
		return rm.Devices{"GPU-a": {Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-a"}, TotalMemory: 8 << 30}}
	}}
	plugin.prepareCache = func(string, string) (string, error) {
		t.Fatal("cgroup time-slicing must not prepare libvgpu cache")
		return "", nil
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "mps", Namespace: "default", UID: "pod",
			Annotations: map[string]string{
				device.InRequestDevices[nvidia.NvidiaGPUDevice]: "GPU-a,NVIDIA,2048,25:;",
				nvidia.MPSV3ComputeModeAnnotation:               nvidia.MPSV3NamespaceCap,
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}},
	}
	setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)

	_, err := plugin.Allocate(context.Background(), &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{{DevicesIds: []string{"GPU-a-0"}}},
	})
	require.ErrorContains(t, err, "MPS compute isolation")

	pod.Annotations = map[string]string{
		device.InRequestDevices[nvidia.NvidiaGPUDevice]: "GPU-a,NVIDIA,2048,25:;",
		nvidia.MPSV3SMCountAnnotation:                   "8",
	}
	_, err = plugin.Allocate(context.Background(), &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{{DevicesIds: []string{"GPU-a-0"}}},
	})
	require.ErrorContains(t, err, "MPS compute isolation")
}

func TestRejectMPSV3OnTimeSlicing(t *testing.T) {
	require.NoError(t, rejectMPSV3OnTimeSlicing(&corev1.Pod{}))
	require.ErrorContains(t, rejectMPSV3OnTimeSlicing(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{nvidia.MPSV3ComputeModeAnnotation: nvidia.MPSV3ServerTimeslice}},
	}), "MPS compute isolation")
	require.ErrorContains(t, rejectMPSV3OnTimeSlicing(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{nvidia.MPSV3SMCountAnnotation: "bad"}},
	}), "invalid MPS request")
}
