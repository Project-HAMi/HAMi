// Copyright 2026 The HAMi Authors.
// SPDX-License-Identifier: Apache-2.0
package plugin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
	cdspec "tags.cncf.io/container-device-interface/specs-go"

	v1 "github.com/NVIDIA/k8s-device-plugin/api/config/v1"
	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/cdi"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/rm"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func withCgroupCDIRoot(t *testing.T, plugin *NvidiaDevicePlugin) string {
	t.Helper()
	root := t.TempDir()
	plugin.cgroupCDIRoot = root
	return root
}

func readCgroupCDISpec(t *testing.T, root, name string) cdspec.Spec {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, cgroupCDIFilePrefix+name+".json"))
	require.NoError(t, err)
	var spec cdspec.Spec
	require.NoError(t, json.Unmarshal(data, &spec))
	return spec
}

func TestAllocateCgroupRejectsReservedEnvironment(t *testing.T) {
	plugin := &NvidiaDevicePlugin{}
	plugin.deviceListStrategies = mustStrategies(t, "cdi-cri")
	root := withCgroupCDIRoot(t, plugin)
	devreq := device.ContainerDevices{{UUID: "GPU-a", Usedmem: 1024}}
	response := &kubeletdevicepluginv1beta1.ContainerAllocateResponse{}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "pod"}}
	ctr := &corev1.Container{Name: "main"}

	name, created, err := plugin.allocateCgroup(pod, ctr, devreq, response)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, "1024", response.Envs[nvidia.CgroupMemoryLimitEnv])
	require.Equal(t, "0", response.Envs[nvidia.CgroupMemoryRequestEnv])
	require.Len(t, response.CdiDevices, 1)
	require.Equal(t, cgroupCDIKind+"="+name, response.CdiDevices[0].Name)
	spec := readCgroupCDISpec(t, root, name)
	require.Equal(t, cgroupCDIKind, spec.Kind)
	require.Equal(t, "pod", spec.Annotations[cgroupCDIPodUIDAnnotation])
	require.Equal(t, "main", spec.Annotations[cgroupCDIContainerAnnotation])
	require.Equal(t, []string{"NVIDIA_GPU_MEMORY_LIMIT=1024", "NVIDIA_GPU_MEMORY_REQUEST=0"}, spec.Devices[0].ContainerEdits.Env)

	again, created, err := plugin.allocateCgroup(pod, ctr, devreq, &kubeletdevicepluginv1beta1.ContainerAllocateResponse{})
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, name, again)

	for _, envName := range []string{"NVIDIA_GPU_MEMORY_LIMIT", "NVIDIA_GPU_MEMORY_REQUEST", "CUDA_MPS_PIPE_DIRECTORY"} {
		reserved := &corev1.Container{Name: "main", Env: []corev1.EnvVar{{Name: envName, Value: "999999"}}}
		_, _, err := plugin.allocateCgroup(nil, reserved, devreq, &kubeletdevicepluginv1beta1.ContainerAllocateResponse{})
		require.ErrorContains(t, err, "reserved")
	}
}

func TestAllocateCgroupRejectsReservedEnvFrom(t *testing.T) {
	plugin := &NvidiaDevicePlugin{}
	plugin.deviceListStrategies = mustStrategies(t, "cdi-cri")
	withCgroupCDIRoot(t, plugin)
	devreq := device.ContainerDevices{{UUID: "GPU-a", Usedmem: 1024}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "pod"}}

	for _, prefix := range []string{"NVIDIA_GPU_MEMORY_", "CUDA_MPS_"} {
		prefixed := &corev1.Container{
			Name: "main",
			EnvFrom: []corev1.EnvFromSource{{
				Prefix:       prefix,
				ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "gpu-limits"}},
			}},
		}
		_, _, err := plugin.allocateCgroup(pod, prefixed, devreq, &kubeletdevicepluginv1beta1.ContainerAllocateResponse{})
		require.ErrorContains(t, err, "reserved")
	}

	fromConfigMap := &corev1.Container{
		Name: "main",
		EnvFrom: []corev1.EnvFromSource{{
			ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "gpu-limits"}},
		}},
	}
	_, _, err := plugin.allocateCgroup(pod, fromConfigMap, devreq, &kubeletdevicepluginv1beta1.ContainerAllocateResponse{})
	require.NoError(t, err)
}

func TestAllocateCgroupRejectsMPSAssignment(t *testing.T) {
	plugin := &NvidiaDevicePlugin{}
	devreq := device.ContainerDevices{{UUID: "GPU-a", Usedmem: 1024}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "mps", Namespace: "default",
		Annotations: map[string]string{nvidia.MPSV3ComputeModeAnnotation: nvidia.MPSV3NamespaceCap},
	}}
	_, _, err := plugin.allocateCgroup(pod, &corev1.Container{Name: "main"}, devreq, &kubeletdevicepluginv1beta1.ContainerAllocateResponse{})
	require.ErrorContains(t, err, "MPS annotation")

	_, _, err = plugin.allocateCgroup(&corev1.Pod{}, &corev1.Container{Name: "main"},
		device.ContainerDevices{{UUID: "GPU-a", Usedmem: 1024, Usedcores: 30}},
		&kubeletdevicepluginv1beta1.ContainerAllocateResponse{})
	require.ErrorContains(t, err, "core assignment")
}

func TestAllocateCgroupAttachesCDIAnnotations(t *testing.T) {
	plugin := &NvidiaDevicePlugin{}
	plugin.deviceListStrategies = mustStrategies(t, "cdi-annotations")
	withCgroupCDIRoot(t, plugin)
	response := &kubeletdevicepluginv1beta1.ContainerAllocateResponse{}
	name, _, err := plugin.allocateCgroup(
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "pod"}},
		&corev1.Container{Name: "main"},
		device.ContainerDevices{{UUID: "GPU-a", Usedmem: 2048}},
		response,
	)
	require.NoError(t, err)
	require.Empty(t, response.CdiDevices)
	require.NotEmpty(t, response.Annotations)
	found := false
	for _, value := range response.Annotations {
		if value == cgroupCDIKind+"="+name {
			found = true
		}
	}
	require.True(t, found, "CDI annotation must name the published cgroup device")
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
	root := withCgroupCDIRoot(t, plugin)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slice", Namespace: "default", UID: "pod",
			Annotations: map[string]string{device.InRequestDevices[nvidia.NvidiaGPUDevice]: "GPU-a,NVIDIA,2048,0:;"},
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
	ctr := response.ContainerResponses[0]
	require.Equal(t, "2048", ctr.Envs[nvidia.CgroupMemoryLimitEnv])
	require.Equal(t, "0", ctr.Envs[nvidia.CgroupMemoryRequestEnv])
	require.Len(t, ctr.CdiDevices, 2)
	name := cgroupCDIDeviceName("pod", "main")
	require.Equal(t, cgroupCDIKind+"="+name, ctr.CdiDevices[1].Name)
	spec := readCgroupCDISpec(t, root, name)
	require.Equal(t, []string{"NVIDIA_GPU_MEMORY_LIMIT=2048", "NVIDIA_GPU_MEMORY_REQUEST=0"}, spec.Devices[0].ContainerEdits.Env)

	pod.Annotations[device.InRequestDevices[nvidia.NvidiaGPUDevice]] = "GPU-a,NVIDIA,2048,0:;"
	pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "NVIDIA_GPU_MEMORY_LIMIT", Value: "999999"}}
	_, err = plugin.Allocate(context.Background(), &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{{DevicesIds: []string{"GPU-a-0"}}},
	})
	require.ErrorContains(t, err, "reserved")

	pod.Spec.Containers[0].Env = nil
	pod.Annotations[nvidia.MPSV3ComputeModeAnnotation] = nvidia.MPSV3NamespaceCap
	pod.Annotations[device.InRequestDevices[nvidia.NvidiaGPUDevice]] = "GPU-a,NVIDIA,2048,0:;"
	_, err = plugin.Allocate(context.Background(), &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{{DevicesIds: []string{"GPU-a-0"}}},
	})
	require.ErrorContains(t, err, "MPS compute isolation")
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
	withCgroupCDIRoot(t, plugin)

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

func TestAllocateCgroupRollsBackCDIOnLaterFailure(t *testing.T) {
	setupInRequestDevices(t)
	plugin := newTestPlugin(t)
	plugin.operatingMode = nvidia.CgroupMode
	plugin.cgroupCompute = nvidia.CgroupComputeTimeSlicing
	plugin.deviceListStrategies = mustStrategies(t, "cdi-cri")
	*plugin.config.Flags.Plugin.DeviceIDStrategy = "uuid"
	plugin.cdiHandler = &cdi.InterfaceMock{QualifiedNameFunc: func(class, id string) string { return "nvidia.com/" + class + "=" + id }}
	plugin.rm = &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices {
		return rm.Devices{
			"GPU-a": {Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-a"}, TotalMemory: 8 << 30},
			"GPU-b": {Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-b"}, TotalMemory: 8 << 30},
		}
	}}
	plugin.prepareCache = func(string, string) (string, error) {
		t.Fatal("cgroup time-slicing must not prepare libvgpu cache")
		return "", nil
	}
	root := withCgroupCDIRoot(t, plugin)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slice", Namespace: "default", UID: "pod",
			Annotations: map[string]string{
				device.InRequestDevices[nvidia.NvidiaGPUDevice]: "GPU-a,NVIDIA,2048,0:;GPU-b,NVIDIA,1024,0:;",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "first"},
			{Name: "second", Env: []corev1.EnvVar{{Name: "NVIDIA_GPU_MEMORY_LIMIT", Value: "999999"}}},
		}},
	}
	setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)

	_, err := plugin.Allocate(context.Background(), &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{
			{DevicesIds: []string{"GPU-a-0"}},
			{DevicesIds: []string{"GPU-b-0"}},
		},
	})
	require.ErrorContains(t, err, "reserved")
	_, err = os.Stat(filepath.Join(root, cgroupCDIFilePrefix+cgroupCDIDeviceName("pod", "first")+".json"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestCgroupCDIReconcileRemovesStaleSpec(t *testing.T) {
	plugin := &NvidiaDevicePlugin{}
	plugin.deviceListStrategies = mustStrategies(t, "cdi-cri")
	root := withCgroupCDIRoot(t, plugin)
	live := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: "live"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}},
	}
	plugin.listLiveNodePods = func() ([]*corev1.Pod, error) { return []*corev1.Pod{live}, nil }

	liveName, _, err := plugin.allocateCgroup(live, &corev1.Container{Name: "main"},
		device.ContainerDevices{{UUID: "GPU-a", Usedmem: 1024}},
		&kubeletdevicepluginv1beta1.ContainerAllocateResponse{})
	require.NoError(t, err)
	staleName, _, err := plugin.allocateCgroup(
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "gone"}},
		&corev1.Container{Name: "main"},
		device.ContainerDevices{{UUID: "GPU-a", Usedmem: 1024}},
		&kubeletdevicepluginv1beta1.ContainerAllocateResponse{})
	require.NoError(t, err)

	plugin.reconcileCgroupCDI()
	_, err = os.Stat(filepath.Join(root, cgroupCDIFilePrefix+liveName+".json"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(root, cgroupCDIFilePrefix+staleName+".json"))
	require.ErrorIs(t, err, os.ErrNotExist)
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

type cgroupStartCDI struct {
	cdi.Interface
}

func (cgroupStartCDI) ValidateMemoryLimitsHooks([]string) error { return nil }

func cgroupStartPlugin(t *testing.T, node *corev1.Node) *NvidiaDevicePlugin {
	t.Helper()

	previousNode := util.NodeName
	util.NodeName = node.Name
	t.Cleanup(func() { util.NodeName = previousNode })

	plugin, lib := lifecyclePluginWithMode(t, nvidia.CgroupMode)
	lib.SystemGetDriverVersionFunc = func() (string, nvml.Return) { return "620.70.06", nvml.SUCCESS }
	scale := 1.0
	strategy := v1.DeviceIDStrategyUUID
	plugin.config = &nvidia.DeviceConfig{Config: &v1.Config{Flags: v1.Flags{CommandLineFlags: v1.CommandLineFlags{
		Plugin: &v1.PluginCommandLineFlags{DeviceIDStrategy: &strategy},
	}}}}
	plugin.deviceListStrategies = mustStrategies(t, "cdi-cri")
	plugin.schedulerConfig = nvidia.NvidiaConfig{NodeDefaultConfig: nvidia.NodeDefaultConfig{
		DeviceMemoryScaling: &scale,
		DeviceCoreScaling:   &scale,
	}}
	plugin.cdiHandler = cgroupStartCDI{Interface: &cdi.InterfaceMock{}}
	withCgroupCDIRoot(t, plugin)
	// Start reads the host's cgroup controllers, which have no misc or dmem
	// on macOS or inside most containers.
	controllers := filepath.Join(t.TempDir(), "cgroup.controllers")
	require.NoError(t, os.WriteFile(controllers, []byte("cpu memory misc\n"), 0o600))
	previousControllers := cgroupControllersFile
	cgroupControllersFile = controllers
	t.Cleanup(func() { cgroupControllersFile = previousControllers })
	client.KubeClient = fake.NewSimpleClientset(node)
	return plugin
}

func TestCgroupStartPublishesAndClearsComputeLabel(t *testing.T) {
	labelsOf := func(t *testing.T, name string) map[string]string {
		t.Helper()
		got, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), name, metav1.GetOptions{})
		require.NoError(t, err)
		return got.Labels
	}

	t.Run("successful start publishes compute label", func(t *testing.T) {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-start"}}
		plugin := cgroupStartPlugin(t, node)
		require.NoError(t, plugin.Start(""))
		require.Equal(t, nvidia.CgroupComputeTimeSlicing, labelsOf(t, node.Name)[nvidia.CgroupComputeLabel])
	})

	t.Run("failed start clears leftover compute label", func(t *testing.T) {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   "gpu-fail",
			Labels: map[string]string{nvidia.CgroupComputeLabel: nvidia.CgroupComputeTimeSlicing, nvidia.CgroupFallbackLabel: "driver-before-620"},
		}}
		plugin := cgroupStartPlugin(t, node)
		plugin.socket = filepath.Join(t.TempDir(), "missing", "gpu.sock")
		require.Error(t, plugin.Start(""))
		labels := labelsOf(t, node.Name)
		require.NotContains(t, labels, nvidia.CgroupComputeLabel)
		require.Equal(t, "driver-before-620", labels[nvidia.CgroupFallbackLabel])
	})
}
