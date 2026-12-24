/*
 * Copyright (c) 2024, HAMi.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package plugin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	v1 "github.com/NVIDIA/k8s-device-plugin/api/config/v1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/rm"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// ---------------------------------------------------------------------------
// test helpers
// ---------------------------------------------------------------------------

func cd(uuid, typ string, usedmem, usedcores int64) device.ContainerDevice {
	return device.ContainerDevice{
		UUID:      uuid,
		Type:      typ,
		Usedmem:   usedmem,
		Usedcores: usedcores,
	}
}

func setupInRequestDevices(t *testing.T) {
	t.Helper()
	old := device.InRequestDevices[nvidia.NvidiaGPUDevice]
	device.InRequestDevices[nvidia.NvidiaGPUDevice] = "hami.io/vgpu-devices-to-allocate"
	t.Cleanup(func() {
		if old != "" {
			device.InRequestDevices[nvidia.NvidiaGPUDevice] = old
		} else {
			delete(device.InRequestDevices, nvidia.NvidiaGPUDevice)
		}
	})
}

func setupFakeClient(t *testing.T, objs ...runtime.Object) *fake.Clientset {
	t.Helper()
	orig := client.KubeClient
	fc := fake.NewSimpleClientset(objs...)
	client.KubeClient = fc
	t.Cleanup(func() { client.KubeClient = orig })
	return fc
}

func mustStrategies(t *testing.T, strategies ...string) v1.DeviceListStrategies {
	t.Helper()
	dls, err := v1.NewDeviceListStrategies(strategies)
	require.NoError(t, err)
	return dls
}

// newTestPlugin constructs an allocation test plugin with fake dependencies and isolated cache
// storage.
func newTestPlugin(t *testing.T) *NvidiaDevicePlugin {
	t.Helper()
	prevHookPath := os.Getenv("HOOK_PATH")
	prevHostHookPath := hostHookPath
	os.Setenv("HOOK_PATH", "/tmp/hami-test-hookpath")
	hostHookPath = "/tmp/hami-test-hookpath"
	t.Cleanup(func() {
		if prevHookPath != "" {
			os.Setenv("HOOK_PATH", prevHookPath)
		} else {
			os.Unsetenv("HOOK_PATH")
		}
		hostHookPath = prevHostHookPath
	})
	logLevel := nvidia.Error
	memScale := 1.0
	return &NvidiaDevicePlugin{
		operatingMode: "vgpu",
		prepareCache:  testCachePreparer(t),
		config: &nvidia.DeviceConfig{
			Config: &v1.Config{
				Flags: v1.Flags{
					CommandLineFlags: v1.CommandLineFlags{
						Plugin: &v1.PluginCommandLineFlags{
							DeviceIDStrategy: ptr("UUID"),
						},
					},
				},
			},
		},
		deviceListStrategies: mustStrategies(t, "envvar"),
		schedulerConfig: nvidia.NvidiaConfig{
			NodeDefaultConfig: nvidia.NodeDefaultConfig{
				DeviceMemoryScaling: &memScale,
				LogLevel:            &logLevel,
			},
		},
	}
}

// testCachePreparer provides an isolated cache directory callback for allocation tests.
func testCachePreparer(t *testing.T) func(string, string) (string, error) {
	t.Helper()
	root := t.TempDir()
	return func(podUID, containerName string) (string, error) {
		path := filepath.Join(root, podUID+"_"+containerName)
		if err := os.MkdirAll(path, 0o777); err != nil {
			return "", err
		}
		return path, nil
	}
}

func hasLdSoPreloadMount(mounts []*kubeletdevicepluginv1beta1.Mount) bool {
	for _, m := range mounts {
		if m.ContainerPath == "/etc/ld.so.preload" {
			return true
		}
	}
	return false
}

func mockAllocateGlobals(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	previousGetPendingPod := getPendingPod
	getPendingPod = func(context.Context, string) (*corev1.Pod, error) { return pod, nil }
	t.Cleanup(func() { getPendingPod = previousGetPendingPod })

	previousPodAllocationFailed := podAllocationFailed
	podAllocationFailed = func(string, *corev1.Pod, string) {}
	t.Cleanup(func() { podAllocationFailed = previousPodAllocationFailed })

	previousPodAllocationTrySuccess := podAllocationTrySuccess
	podAllocationTrySuccess = func(string, string, string, *corev1.Pod) {}
	t.Cleanup(func() { podAllocationTrySuccess = previousPodAllocationTrySuccess })
}

// ---------------------------------------------------------------------------
// popNextContainerDevices — unit tests
// ---------------------------------------------------------------------------

func TestPopNextContainerDevices(t *testing.T) {
	tests := []struct {
		name          string
		containers    []corev1.Container
		podSingleDev  device.PodSingleDevice
		wantName      string
		wantUUID      string
		wantErr       string
		wantRemaining int
	}{
		{
			name:         "EmptyPodSingleDevice",
			containers:   []corev1.Container{{Name: "c0"}},
			podSingleDev: device.PodSingleDevice{},
			wantErr:      "no pending device allocation found",
		},
		{
			name:         "AllContainersEmpty",
			containers:   []corev1.Container{{Name: "c0"}, {Name: "c1"}, {Name: "c2"}},
			podSingleDev: device.PodSingleDevice{{}, {}, {}},
			wantErr:      "no pending device allocation found",
		},
		{
			name:       "FirstContainerHasDevices",
			containers: []corev1.Container{{Name: "c0"}, {Name: "c1"}},
			podSingleDev: device.PodSingleDevice{
				{cd("uuid1", "NVIDIA", 1024, 4)},
				{cd("uuid2", "NVIDIA", 2048, 8)},
			},
			wantName:      "c0",
			wantUUID:      "uuid1",
			wantRemaining: 1,
		},
		{
			name:       "SecondContainerHasDevices",
			containers: []corev1.Container{{Name: "c0"}, {Name: "c1"}, {Name: "c2"}},
			podSingleDev: device.PodSingleDevice{
				{},
				{cd("uuid2", "NVIDIA", 2048, 8)},
				{cd("uuid3", "NVIDIA", 512, 2)},
			},
			wantName:      "c1",
			wantUUID:      "uuid2",
			wantRemaining: 1,
		},
		{
			name:       "MutationErasesFirstNonEmpty",
			containers: []corev1.Container{{Name: "c0"}, {Name: "c1"}},
			podSingleDev: device.PodSingleDevice{
				{cd("uuid1", "NVIDIA", 1024, 4)},
				{cd("uuid2", "NVIDIA", 2048, 8)},
			},
			wantName:      "c0",
			wantUUID:      "uuid1",
			wantRemaining: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{
				Spec: corev1.PodSpec{Containers: tc.containers},
			}
			ctr, got, err := popNextContainerDevices(pod, tc.podSingleDev)
			if tc.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantName, ctr.Name)
			require.NotEmpty(t, got)
			require.Equal(t, tc.wantUUID, got[0].UUID)
			// mutation: the popped container should now be empty — find it by UUID
			for i, d := range tc.podSingleDev {
				if len(d) > 0 && d[0].UUID == tc.wantUUID {
					t.Fatalf("popped container at index %d should be erased in place, found %d devices", i, len(d))
				}
			}
			if tc.wantRemaining > 0 {
				nonEmpty := 0
				for _, d := range tc.podSingleDev {
					nonEmpty += len(d)
				}
				require.Equal(t, tc.wantRemaining, nonEmpty)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// popNextContainerDevices_AfterDecode — integration test
// ---------------------------------------------------------------------------

func TestPopNextContainerDevices_AfterDecode(t *testing.T) {
	setupInRequestDevices(t)

	input := device.EncodePodSingleDevice(device.PodSingleDevice{
		{},
		{cd("uuid1", "NVIDIA", 1024, 4)},
		{cd("uuid2", "NVIDIA", 2048, 8)},
	})
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": input,
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "c0"},
				{Name: "c1"},
				{Name: "c2"},
			},
		},
	}

	podSingleDev, err := decodePodSingleDevice(nvidia.NvidiaGPUDevice, pod)
	require.NoError(t, err)

	// First pop → c1 / uuid1 (index 0 is empty, so first non-empty is index 1)
	ctr1, got1, err := popNextContainerDevices(pod, podSingleDev)
	require.NoError(t, err)
	require.Equal(t, "c1", ctr1.Name)
	require.Equal(t, "uuid1", got1[0].UUID)

	// Second pop → c2 / uuid2
	ctr2, got2, err := popNextContainerDevices(pod, podSingleDev)
	require.NoError(t, err)
	require.Equal(t, "c2", ctr2.Name)
	require.Equal(t, "uuid2", got2[0].UUID)

	// Third pop → error
	_, _, err = popNextContainerDevices(pod, podSingleDev)
	require.Error(t, err)
}

// ---------------------------------------------------------------------------
// patchErasedAnnotation — unit tests
// ---------------------------------------------------------------------------

func TestPatchErasedAnnotation(t *testing.T) {
	setupInRequestDevices(t)

	toAllocAnno := "hami.io/vgpu-devices-to-allocate"
	input := device.EncodePodSingleDevice(device.PodSingleDevice{
		{cd("uuid1", "NVIDIA", 1024, 4)},
		{cd("uuid2", "NVIDIA", 2048, 8)},
	})
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			Annotations: map[string]string{
				toAllocAnno: input,
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "c0"}, {Name: "c1"}},
		},
	}
	setupFakeClient(t, pod)

	// Pop one container, then patch
	podSingleDev, err := decodePodSingleDevice(nvidia.NvidiaGPUDevice, pod)
	require.NoError(t, err)
	_, _, err = popNextContainerDevices(pod, podSingleDev)
	require.NoError(t, err)

	origValue := pod.Annotations[toAllocAnno]
	err = patchErasedAnnotation(pod, nvidia.NvidiaGPUDevice, podSingleDev)
	require.NoError(t, err)

	// In-memory annotation updated
	require.NotEqual(t, origValue, pod.Annotations[toAllocAnno],
		"pod.Annotations should have been updated in place")

	// API server also updated
	refreshed, err := client.KubeClient.CoreV1().Pods("default").Get(context.Background(), "test-pod", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, pod.Annotations[toAllocAnno], refreshed.Annotations[toAllocAnno],
		"API server annotation should match in-memory annotation")

	// Re-decode: only uuid2 remains
	remaining, err := decodePodSingleDevice(nvidia.NvidiaGPUDevice, pod)
	require.NoError(t, err)
	nonEmpty := 0
	for _, d := range remaining {
		if len(d) > 0 {
			nonEmpty++
		}
	}
	require.Equal(t, 1, nonEmpty, "one container should remain after pop")
}

// ---------------------------------------------------------------------------
// Allocate — end-to-end tests
// ---------------------------------------------------------------------------

func TestAllocate_MultiContainer_EachGetsOwnDevice(t *testing.T) {
	setupInRequestDevices(t)
	plugin := newTestPlugin(t)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			UID:       "pod-uid",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": "GPU-aaa,NVIDIA,3000,50:;GPU-bbb,NVIDIA,4000,60:;",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "c0"},
				{Name: "c1"},
			},
		},
	}
	setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)

	request := &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{
			{DevicesIds: []string{"GPU-aaa-0"}},
			{DevicesIds: []string{"GPU-bbb-0"}},
		},
	}

	response, err := plugin.Allocate(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, response.ContainerResponses, 2)

	// Each container gets its own memory limit and SM limit
	require.Equal(t, "3000m", response.ContainerResponses[0].Envs["CUDA_DEVICE_MEMORY_LIMIT_0"])
	require.Equal(t, "50", response.ContainerResponses[0].Envs["CUDA_DEVICE_SM_LIMIT"])
	require.Equal(t, "4000m", response.ContainerResponses[1].Envs["CUDA_DEVICE_MEMORY_LIMIT_0"])
	require.Equal(t, "60", response.ContainerResponses[1].Envs["CUDA_DEVICE_SM_LIMIT"])
}

func TestAllocate_MultiContainer_CUDA_DISABLE_CONTROL_SecondContainer(t *testing.T) {
	setupInRequestDevices(t)
	plugin := newTestPlugin(t)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			UID:       "pod-uid",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": "GPU-aaa,NVIDIA,3000,50:;GPU-bbb,NVIDIA,4000,60:;",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "c0"},
				{Name: "c1", Env: []corev1.EnvVar{
					{Name: "CUDA_DISABLE_CONTROL", Value: "true"},
				}},
			},
		},
	}
	setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)

	request := &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{
			{DevicesIds: []string{"GPU-aaa-0"}},
			{DevicesIds: []string{"GPU-bbb-0"}},
		},
	}

	response, err := plugin.Allocate(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, response.ContainerResponses, 2)

	require.True(t, hasLdSoPreloadMount(response.ContainerResponses[0].Mounts),
		"container 0 should have ld.so.preload mounted")
	require.False(t, hasLdSoPreloadMount(response.ContainerResponses[1].Mounts),
		"container 1 (CUDA_DISABLE_CONTROL=true) should NOT have ld.so.preload mounted")
}

func TestAllocate_MultiContainer_CUDA_DISABLE_CONTROL_FirstContainer(t *testing.T) {
	setupInRequestDevices(t)
	plugin := newTestPlugin(t)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			UID:       "pod-uid",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": "GPU-aaa,NVIDIA,3000,50:;GPU-bbb,NVIDIA,4000,60:;",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "c0", Env: []corev1.EnvVar{
					{Name: "CUDA_DISABLE_CONTROL", Value: "true"},
				}},
				{Name: "c1"},
			},
		},
	}
	setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)

	request := &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{
			{DevicesIds: []string{"GPU-aaa-0"}},
			{DevicesIds: []string{"GPU-bbb-0"}},
		},
	}

	response, err := plugin.Allocate(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, response.ContainerResponses, 2)

	require.False(t, hasLdSoPreloadMount(response.ContainerResponses[0].Mounts),
		"container 0 (CUDA_DISABLE_CONTROL=true) should NOT have ld.so.preload mounted")
	require.True(t, hasLdSoPreloadMount(response.ContainerResponses[1].Mounts),
		"container 1 should have ld.so.preload mounted")
}

func TestAllocate_DeviceNumberMismatch(t *testing.T) {
	setupInRequestDevices(t)
	plugin := newTestPlugin(t)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			UID:       "pod-uid",
			Annotations: map[string]string{
				// annotation says 1 device, but request asks for 2
				"hami.io/vgpu-devices-to-allocate": "GPU-aaa,NVIDIA,3000,50:;",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "c0"}},
		},
	}
	setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)

	request := &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{
			{DevicesIds: []string{"GPU-aaa-0", "GPU-aaa-1"}},
		},
	}

	_, err := plugin.Allocate(context.Background(), request)
	require.Error(t, err)
	require.Contains(t, err.Error(), "device number not matched")
}

func TestAllocate_PatchesAnnotationOnlyOnce(t *testing.T) {
	setupInRequestDevices(t)
	plugin := newTestPlugin(t)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			UID:       "pod-uid",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": "GPU-aaa,NVIDIA,3000,50:;GPU-bbb,NVIDIA,4000,60:;",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "c0"},
				{Name: "c1"},
			},
		},
	}
	fc := setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)

	// Count Patch calls on the fake clientset
	patchCount := 0
	fc.PrependReactor("patch", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		patchCount++
		return false, nil, nil // fall through to default
	})

	request := &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{
			{DevicesIds: []string{"GPU-aaa-0"}},
			{DevicesIds: []string{"GPU-bbb-0"}},
		},
	}

	_, err := plugin.Allocate(context.Background(), request)
	require.NoError(t, err)

	require.Equal(t, 1, patchCount,
		"Allocate should patch the API server exactly once for multi-container pods")
}

func TestAllocate_SingleContainer(t *testing.T) {
	setupInRequestDevices(t)
	plugin := newTestPlugin(t)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			UID:       "pod-uid",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": "GPU-aaa,NVIDIA,3000,50:;",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "c0"}},
		},
	}
	setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)

	request := &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{
			{DevicesIds: []string{"GPU-aaa-0"}},
		},
	}

	response, err := plugin.Allocate(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, response.ContainerResponses, 1)
	require.Equal(t, "3000m", response.ContainerResponses[0].Envs["CUDA_DEVICE_MEMORY_LIMIT_0"])
	require.Equal(t, "50", response.ContainerResponses[0].Envs["CUDA_DEVICE_SM_LIMIT"])
	require.True(t, hasLdSoPreloadMount(response.ContainerResponses[0].Mounts))
}

// TestAllocate_PropagatesVGPUCachePreparationError checks that cache preparation failures abort
// allocation.
func TestAllocate_PropagatesVGPUCachePreparationError(t *testing.T) {
	setupInRequestDevices(t)
	plugin := newTestPlugin(t)
	plugin.prepareCache = func(podUID, containerName string) (string, error) {
		require.Equal(t, "pod-uid", podUID)
		require.Equal(t, "c0", containerName)
		return "", errors.New("cache fixture")
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			UID:       "pod-uid",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": "GPU-aaa,NVIDIA,3000,50:;",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c0"}}},
	}
	setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)

	request := &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{{
			DevicesIds: []string{"GPU-aaa-0"},
		}},
	}
	response, err := plugin.Allocate(context.Background(), request)
	require.Nil(t, response)
	require.ErrorContains(t, err, "prepare vGPU cache directory: cache fixture")
}

// ---------------------------------------------------------------------------
// Allocate — MIG branch coverage
// ---------------------------------------------------------------------------

// newTestPluginWithRM returns a test plugin with a mocked ResourceManager
// so that MIG device lookups (plugin.rm.Devices().Contains) can be controlled.
func newTestPluginWithRM(t *testing.T, devices map[string]*rm.Device) *NvidiaDevicePlugin {
	t.Helper()
	plugin := newTestPlugin(t)
	plugin.rm = &rm.ResourceManagerMock{
		ResourceFunc: func() v1.ResourceName { return "nvidia.com/gpu" },
		DevicesFunc:  func() rm.Devices { return rm.Devices(devices) },
	}
	return plugin
}

func TestAllocate_MIG_Success(t *testing.T) {
	setupInRequestDevices(t)

	migDevice := &rm.Device{}
	migDevice.ID = "MIG-aaa-0"
	plugin := newTestPluginWithRM(t, map[string]*rm.Device{"MIG-aaa-0": migDevice})

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "mig-pod", Namespace: "default", UID: "mig-uid",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": "MIG-aaa,NVIDIA,3000,50:;",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c0"}}},
	}
	setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)

	request := &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{
			{DevicesIds: []string{"MIG-aaa-0"}},
		},
	}

	response, err := plugin.Allocate(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, response.ContainerResponses, 1)
}

func TestAllocate_MIG_FailRequestsGreaterThanOne(t *testing.T) {
	setupInRequestDevices(t)

	// Both device IDs must be in the device map so we pass the Contains check.
	// The IDs contain "::" so AnyHasAnnotations() returns true (shared replicas).
	dev1 := &rm.Device{}
	dev1.ID = "MIG-gpu-uuid::0"
	dev2 := &rm.Device{}
	dev2.ID = "MIG-gpu-uuid::1"
	plugin := newTestPluginWithRM(t, map[string]*rm.Device{
		"MIG-gpu-uuid::0": dev1,
		"MIG-gpu-uuid::1": dev2,
	})
	// Enable FailRequestsGreaterThanOne — requesting >1 annotated shared device errors.
	plugin.config.Sharing.TimeSlicing.FailRequestsGreaterThanOne = ptr(true)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "mig-pod", Namespace: "default", UID: "mig-uid",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": "MIG-aaa,NVIDIA,3000,50:;",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c0"}}},
	}
	setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)

	request := &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{
			{DevicesIds: []string{"MIG-gpu-uuid::0", "MIG-gpu-uuid::1"}},
		},
	}

	_, err := plugin.Allocate(context.Background(), request)
	require.Error(t, err)
	require.Contains(t, err.Error(), "too large")
}

func TestAllocate_MIG_UnknownDevice(t *testing.T) {
	setupInRequestDevices(t)

	// Device map does NOT contain the requested ID
	plugin := newTestPluginWithRM(t, map[string]*rm.Device{})

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "mig-pod", Namespace: "default", UID: "mig-uid",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": "MIG-aaa,NVIDIA,3000,50:;",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c0"}}},
	}
	setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)

	request := &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{
			{DevicesIds: []string{"MIG-unknown-0"}},
		},
	}

	_, err := plugin.Allocate(context.Background(), request)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unknown device")
}

// ---------------------------------------------------------------------------
// Allocate — error path coverage
// ---------------------------------------------------------------------------

func TestAllocate_GetPendingPodError(t *testing.T) {
	setupInRequestDevices(t)
	plugin := newTestPlugin(t)

	// Override getPendingPod to return an error
	prevGetPendingPod := getPendingPod
	getPendingPod = func(context.Context, string) (*corev1.Pod, error) {
		return nil, errors.New("pod not found")
	}
	t.Cleanup(func() { getPendingPod = prevGetPendingPod })

	request := &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{
			{DevicesIds: []string{"GPU-aaa-0"}},
		},
	}

	_, err := plugin.Allocate(context.Background(), request)
	require.Error(t, err)
	require.Contains(t, err.Error(), "pod not found")
}

func TestAllocate_DecodePodSingleDeviceError(t *testing.T) {
	setupInRequestDevices(t)
	plugin := newTestPlugin(t)

	// Annotation is empty → decodePodSingleDevice returns error
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "bad-pod", Namespace: "default", UID: "bad-uid",
			Annotations: map[string]string{},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c0"}}},
	}
	setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)

	request := &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{
			{DevicesIds: []string{"GPU-aaa-0"}},
		},
	}

	_, err := plugin.Allocate(context.Background(), request)
	require.Error(t, err)
	require.Contains(t, err.Error(), "device request not found")
}

func TestAllocate_PopNextContainerDevicesError_MoreContainersThanAnnotation(t *testing.T) {
	setupInRequestDevices(t)
	plugin := newTestPlugin(t)

	// Annotation has 1 container, but Allocate receives 2 ContainerRequests.
	// After popping the first container, the second pop finds an empty
	// (all-erased) podSingleDev → error.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pop-err-pod", Namespace: "default", UID: "pop-err-uid",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": "GPU-aaa,NVIDIA,3000,50:;",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c0"}, {Name: "c1"}}},
	}
	setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)

	request := &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{
			{DevicesIds: []string{"GPU-aaa-0"}},
			{DevicesIds: []string{"GPU-bbb-0"}},
		},
	}

	_, err := plugin.Allocate(context.Background(), request)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no pending device allocation found")
}

func TestAllocate_PatchErasedAnnotationError(t *testing.T) {
	setupInRequestDevices(t)
	plugin := newTestPlugin(t)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "patch-err-pod", Namespace: "default", UID: "patch-err-uid",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": "GPU-aaa,NVIDIA,3000,50:;",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c0"}}},
	}

	// Use a fake client that fails Patch on pods
	fc := setupFakeClient(t, pod)
	fc.PrependReactor("patch", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("patch not allowed")
	})

	mockAllocateGlobals(t, pod)

	request := &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{
			{DevicesIds: []string{"GPU-aaa-0"}},
		},
	}

	_, err := plugin.Allocate(context.Background(), request)
	require.Error(t, err)
	require.Contains(t, err.Error(), "patch not allowed")
}

// TestMIGAllocateDoesNotListLivePods exercises kubelet allocation and runtime
// annotation updates while cleanup's live LIST is unavailable.
func TestMIGAllocateDoesNotListLivePods(t *testing.T) {
	for _, primed := range []bool{false, true} {
		name := "cached recovery"
		if primed {
			name = "initialized"
		}
		t.Run(name, func(t *testing.T) {
			setupInRequestDevices(t)
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "allocate", Namespace: "default", Annotations: map[string]string{
					"hami.io/vgpu-devices-to-allocate": device.EncodePodSingleDevice(device.PodSingleDevice{{cd("GPU-test", "NVIDIA", 1024, 20)}}),
					nvidia.MigAllocationsAnnotation:    `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-test","profile":"1g.5gb","placement":{"start":0,"size":1}}]`,
				}},
				Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "gpu"}}},
				Status: corev1.PodStatus{Phase: corev1.PodPending},
			}
			mockAllocateGlobals(t, pod)
			previousClient := client.KubeClient
			fakeClient := fake.NewSimpleClientset(pod.DeepCopy())
			client.KubeClient = fakeClient
			t.Cleanup(func() { client.KubeClient = previousClient })
			fakeClient.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("Pod LIST unavailable")
			})
			manager, _ := mockMigRecoveryDevice(t)
			placement := nvml.GpuInstancePlacement{Start: 0, Size: 1}
			key := allocationKey(0, "1g.5gb", placement)
			manager.byAllocation[key] = &migInstance{MigUUID: "MIG-test", GIID: 1, CIID: 2, Profile: "1g.5gb", Placement: placement}
			manager.byAllocationMigUUID["MIG-test"] = key
			plugin := newTestPlugin(t)
			plugin.operatingMode, plugin.migMgr, plugin.migPrimed = nvidia.MigMode, manager, primed
			plugin.config.Flags.Plugin.DeviceIDStrategy = ptr(v1.DeviceIDStrategyUUID)
			cachedCalls, liveCalls := 0, 0
			plugin.listNodePods = func() ([]*corev1.Pod, error) { cachedCalls++; return []*corev1.Pod{pod.DeepCopy()}, nil }
			plugin.listLiveNodePods = func() ([]*corev1.Pod, error) { liveCalls++; return nil, errors.New("Pod LIST unavailable") }
			response, err := plugin.Allocate(t.Context(), &kubeletdevicepluginv1beta1.AllocateRequest{
				ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{{DevicesIds: []string{"GPU-test-0"}}},
			})
			require.NoError(t, err)
			require.Len(t, response.ContainerResponses, 1)
			require.Contains(t, response.ContainerResponses[0].Envs, "NVIDIA_VISIBLE_DEVICES")
			require.Equal(t, "MIG-test", response.ContainerResponses[0].Envs["NVIDIA_VISIBLE_DEVICES"])
			require.Zero(t, liveCalls)
			if primed {
				require.Zero(t, cachedCalls)
			} else {
				require.Equal(t, 1, cachedCalls)
			}
			require.Contains(t, manager.byAllocation, key)
			for _, action := range fakeClient.Actions() {
				require.NotEqual(t, "list", action.GetVerb())
			}
		})
	}
}

// TestMIGAllocateAcrossProfileRename verifies that an instance cached under an
// old profile name is reused only after its previous Pod released it.
func TestMIGAllocateAcrossProfileRename(t *testing.T) {
	placement := nvml.GpuInstancePlacement{Start: 0, Size: 8}
	oldKey, newKey := allocationKey(0, "7g.79gb", placement), allocationKey(0, "7g.80gb", placement)
	now := metav1.Now()
	for _, tc := range []struct {
		name     string
		phase    corev1.PodPhase
		deleting *metav1.Time
		gone     bool
		listErr  error
		// failLater makes Allocate fail after the instance was released.
		failLater bool
		// failPublish makes Allocate fail after the instance got its new name.
		failPublish bool
		// deferred leaves MIG initialization incomplete.
		deferred bool
		wantErr  string
	}{
		{name: "old pod deleted before cleanup", gone: true},
		{name: "old pod finished before cleanup", phase: corev1.PodSucceeded},
		{name: "old pod running", phase: corev1.PodRunning, wantErr: "overlaps Active MIG allocation"},
		{name: "old pod terminating", phase: corev1.PodRunning, deleting: &now, wantErr: "overlaps Active MIG allocation"},
		{name: "release not confirmed", gone: true, listErr: errors.New("Pod LIST unavailable"), wantErr: "overlaps Active MIG allocation"},
		{name: "later failure returns the instance", gone: true, failLater: true, wantErr: "device number not matched"},
		{name: "failure after the rename returns the instance", gone: true, failPublish: true, wantErr: "dynamic MIG CDI handler is unavailable"},
		{name: "initialization deferred", gone: true, deferred: true, wantErr: "overlaps Active MIG allocation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupInRequestDevices(t)
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "replacement", Namespace: "default", Annotations: map[string]string{
					"hami.io/vgpu-devices-to-allocate": device.EncodePodSingleDevice(device.PodSingleDevice{{cd("GPU-test", "NVIDIA", 1024, 20)}}),
					nvidia.MigAllocationsAnnotation:    `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-test","profile":"7g.80gb","placement":{"start":0,"size":8}}]`,
				}},
				Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "gpu"}}},
				Status: corev1.PodStatus{Phase: corev1.PodPending},
			}
			oldPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "old", Namespace: "default", DeletionTimestamp: tc.deleting, Annotations: map[string]string{
					nvidia.MigAllocationsAnnotation: `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-test","profile":"7g.79gb","placement":{"start":0,"size":8},"migUUID":"MIG-old","gpuInstanceID":1,"computeInstanceID":2}]`,
				}},
				Status: corev1.PodStatus{Phase: tc.phase},
			}
			mockAllocateGlobals(t, pod)
			previousClient := client.KubeClient
			client.KubeClient = fake.NewSimpleClientset(pod.DeepCopy())
			t.Cleanup(func() { client.KubeClient = previousClient })
			manager, dev := mockMigRecoveryDevice(t)
			dev.GetGpuInstanceProfileInfoFunc = func(int) (nvml.GpuInstanceProfileInfo, nvml.Return) {
				return nvml.GpuInstanceProfileInfo{}, nvml.SUCCESS
			}
			manager.byAllocation[oldKey] = &migInstance{MigUUID: "MIG-old", GIID: 1, CIID: 2, Profile: oldKey.Profile, Placement: placement, State: migInstanceActive}
			manager.byAllocationMigUUID["MIG-old"] = oldKey
			plugin := newTestPlugin(t)
			plugin.operatingMode, plugin.migMgr, plugin.migPrimed = nvidia.MigMode, manager, !tc.deferred
			plugin.config.Flags.Plugin.DeviceIDStrategy = ptr(v1.DeviceIDStrategyUUID)
			// The cache already misses the old Pod, so only the live list protects it.
			plugin.listNodePods = func() ([]*corev1.Pod, error) { return []*corev1.Pod{pod.DeepCopy()}, nil }
			plugin.listLiveNodePods = func() ([]*corev1.Pod, error) {
				if tc.gone {
					return []*corev1.Pod{pod.DeepCopy()}, tc.listErr
				}
				return []*corev1.Pod{pod.DeepCopy(), oldPod}, tc.listErr
			}
			if tc.failPublish {
				strategies, err := v1.NewDeviceListStrategies([]string{"cdi-cri"})
				require.NoError(t, err)
				plugin.deviceListStrategies = strategies
			}
			ids := []string{"GPU-test-0"}
			if tc.failLater {
				ids = append(ids, "GPU-test-1")
			}
			response, err := plugin.Allocate(t.Context(), &kubeletdevicepluginv1beta1.AllocateRequest{
				ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{{DevicesIds: ids}},
			})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				wantKey, wantState := oldKey, migInstanceActive
				if tc.failLater || tc.failPublish {
					wantState = migInstanceIdle
				}
				if tc.failPublish {
					wantKey = newKey
				}
				require.Len(t, manager.byAllocation, 1)
				require.Equal(t, wantState, manager.byAllocation[wantKey].State)
				require.Equal(t, wantKey, manager.byAllocationMigUUID["MIG-old"])
				return
			}
			require.NoError(t, err)
			require.Equal(t, "MIG-old", response.ContainerResponses[0].Envs["NVIDIA_VISIBLE_DEVICES"])
			require.Equal(t, migInstanceActive, manager.byAllocation[newKey].State)
			require.NotContains(t, manager.byAllocation, oldKey)
		})
	}
}

// TestMIGAllocateChecksRegisteredProfile verifies Allocate refuses a MIG slice
// whose profile the node did not register for that card (issue #3077).
func TestMIGAllocateChecksRegisteredProfile(t *testing.T) {
	for _, tc := range []struct {
		name       string
		registered string
		wantErr    string
	}{
		{name: "profile registered", registered: "1g.5gb"},
		{name: "profile not offered", registered: "2g.10gb", wantErr: "does not offer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupInRequestDevices(t)
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "allocate", Namespace: "default", Annotations: map[string]string{
					"hami.io/vgpu-devices-to-allocate": device.EncodePodSingleDevice(device.PodSingleDevice{{cd("GPU-test", "NVIDIA", 1024, 20)}}),
					nvidia.MigAllocationsAnnotation:    `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-test","profile":"1g.5gb","placement":{"start":0,"size":1}}]`,
				}},
				Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "gpu"}}},
				Status: corev1.PodStatus{Phase: corev1.PodPending},
			}
			mockAllocateGlobals(t, pod)
			previousClient := client.KubeClient
			client.KubeClient = fake.NewSimpleClientset(pod.DeepCopy())
			t.Cleanup(func() { client.KubeClient = previousClient })
			manager, _ := mockMigRecoveryDevice(t)
			placement := nvml.GpuInstancePlacement{Start: 0, Size: 1}
			key := allocationKey(0, "1g.5gb", placement)
			manager.byAllocation[key] = &migInstance{MigUUID: "MIG-test", GIID: 1, CIID: 2, Profile: "1g.5gb", Placement: placement}
			manager.byAllocationMigUUID["MIG-test"] = key
			plugin := newTestPlugin(t)
			plugin.operatingMode, plugin.migMgr, plugin.migPrimed = nvidia.MigMode, manager, true
			plugin.config.Flags.Plugin.DeviceIDStrategy = ptr(v1.DeviceIDStrategyUUID)
			plugin.listNodePods = func() ([]*corev1.Pod, error) { return []*corev1.Pod{pod.DeepCopy()}, nil }
			plugin.rememberMigCard("GPU-test", 40960, []device.MigProfile{{Name: tc.registered, MemoryMB: 4864}})
			response, err := plugin.Allocate(t.Context(), &kubeletdevicepluginv1beta1.AllocateRequest{
				ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{{DevicesIds: []string{"GPU-test-0"}}},
			})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "MIG-test", response.ContainerResponses[0].Envs["NVIDIA_VISIBLE_DEVICES"])
		})
	}
}

// TestMIGAllocateFailurePreservesAdoptedInstances verifies cached recovery cannot
// add an existing workload to the rollback set of a later failed allocation.
func TestMIGAllocateFailurePreservesAdoptedInstances(t *testing.T) {
	manager, dev := mockMigRecoveryDevice(t)
	placement := nvml.GpuInstancePlacement{Start: 0, Size: 1}
	ci := &nvmlmock.ComputeInstance{GetInfoFunc: func() (nvml.ComputeInstanceInfo, nvml.Return) {
		return nvml.ComputeInstanceInfo{Id: 2}, nvml.SUCCESS
	}}
	gi := &nvmlmock.GpuInstance{
		GetInfoFunc: func() (nvml.GpuInstanceInfo, nvml.Return) {
			return nvml.GpuInstanceInfo{Id: 1, Placement: placement}, nvml.SUCCESS
		},
		GetComputeInstanceProfileInfoFunc: func(int, int) (nvml.ComputeInstanceProfileInfo, nvml.Return) {
			return nvml.ComputeInstanceProfileInfo{}, nvml.SUCCESS
		},
		GetComputeInstancesFunc: func(*nvml.ComputeInstanceProfileInfo) ([]nvml.ComputeInstance, nvml.Return) {
			return []nvml.ComputeInstance{ci}, nvml.SUCCESS
		},
	}
	dev.GetGpuInstanceProfileInfoFunc = func(int) (nvml.GpuInstanceProfileInfo, nvml.Return) {
		return nvml.GpuInstanceProfileInfo{}, nvml.SUCCESS
	}
	dev.GetGpuInstancesFunc = func(*nvml.GpuInstanceProfileInfo) ([]nvml.GpuInstance, nvml.Return) {
		return []nvml.GpuInstance{gi}, nvml.SUCCESS
	}
	dev.GetMaxMigDeviceCountFunc = func() (int, nvml.Return) { return 1, nvml.SUCCESS }
	dev.GetMigDeviceHandleByIndexFunc = func(int) (nvml.Device, nvml.Return) {
		return &nvmlmock.Device{
			GetGpuInstanceIdFunc: func() (int, nvml.Return) { return 1, nvml.SUCCESS },
			GetUUIDFunc:          func() (string, nvml.Return) { return "MIG-existing", nvml.SUCCESS },
		}, nvml.SUCCESS
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		nvidia.MigAllocationsAnnotation: `[{"gpuUUID":"GPU-test","profile":"1g.5gb","placement":{"start":0,"size":1},"migUUID":"MIG-existing","gpuInstanceID":1,"computeInstanceID":2}]`,
	}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	plugin := &NvidiaDevicePlugin{operatingMode: nvidia.MigMode, migMgr: manager,
		listNodePods: func() ([]*corev1.Pod, error) { return []*corev1.Pod{pod}, nil },
	}
	pendingPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pending-pod", Namespace: "default"}}
	previousLookup := getPendingPod
	getPendingPod = func(context.Context, string) (*corev1.Pod, error) { return pendingPod, nil }
	t.Cleanup(func() { getPendingPod = previousLookup })
	previousFailed := podAllocationFailed
	podAllocationFailed = func(string, *corev1.Pod, string) {}
	t.Cleanup(func() { podAllocationFailed = previousFailed })
	_, err := plugin.Allocate(t.Context(), &kubeletdevicepluginv1beta1.AllocateRequest{})
	require.ErrorContains(t, err, "device request not found")
	require.Contains(t, manager.byAllocationMigUUID, "MIG-existing")
	require.Contains(t, manager.byAllocation, allocationKey(0, "1g.5gb", placement))
	require.False(t, plugin.migPrimed, "cached recovery must not mark destructive startup complete")
}

// TestAllocate_PrepareMigAllocationsFailureCallsPodAllocationFailed tests that Allocate invokes
// PodAllocationFailed when dynamic MIG preparation fails and a pending pod is found.
func TestAllocate_PrepareMigAllocationsFailureCallsPodAllocationFailed(t *testing.T) {
	manager := initializedLazyMIGManager(t, &nvmlmock.Device{})
	plugin := &NvidiaDevicePlugin{
		operatingMode: nvidia.MigMode,
		migMgr:        manager,
		listNodePods: func() ([]*corev1.Pod, error) {
			return nil, errors.New("node pod listing failed")
		},
	}
	pendingPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pending-pod",
			Namespace: "default",
		},
	}
	previousLookup := getPendingPod
	getPendingPod = func(context.Context, string) (*corev1.Pod, error) { return pendingPod, nil }
	t.Cleanup(func() { getPendingPod = previousLookup })

	var failedPodCalled *corev1.Pod
	var failedNodeCalled string
	previousFailed := podAllocationFailed
	podAllocationFailed = func(nodeName string, pod *corev1.Pod, lockName string) {
		failedNodeCalled = nodeName
		failedPodCalled = pod
	}
	t.Cleanup(func() { podAllocationFailed = previousFailed })

	t.Setenv(util.NodeNameEnvName, "test-node")

	_, err := plugin.Allocate(t.Context(), &kubeletdevicepluginv1beta1.AllocateRequest{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "recover MIG allocations before allocation")
	require.Equal(t, "test-node", failedNodeCalled)
	require.Equal(t, pendingPod, failedPodCalled)
}
