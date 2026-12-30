/**
# Copyright (c) 2022, NVIDIA CORPORATION.  All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
**/

package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/rm"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
	"github.com/Project-HAMi/HAMi/pkg/util/nodelock"
)

func Test_PodAllocationTrySuccess(t *testing.T) {
	// Initialize fake clientset and pre-load test data
	client.KubeClient = fake.NewClientset()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "testpod",
			Namespace:   "default",
			Annotations: map[string]string{"test-annotation-key": "test-annotation-value", device.InRequestDevices["NVIDIA"]: "some-value"},
		},
	}

	// Add the pod to the fake clientset
	_, err := client.KubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Failed to create test pod: %v", err)
	}

	nodeName := "test-node"
	devName := "NVIDIA"
	lockName := "test-lock"

	// Call the function under test
	PodAllocationTrySuccess(nodeName, devName, lockName, pod)

	// Refresh the pod state from the fake clientset and check the annotations
	refreshedPod, err := client.KubeClient.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get refreshed pod: %v", err)
	}

	annos, ok := refreshedPod.Annotations[device.InRequestDevices[devName]]
	if !ok || annos == "" {
		t.Error("Expected annotations to be updated")
	}
}

func Test_PodAllocationTrySuccess_PodReadFailsOnce(t *testing.T) {
	previousInRequest, previousToHandle := device.InRequestDevices, device.DevicesToHandle
	device.InRequestDevices = map[string]string{nvidia.NvidiaGPUDevice: "hami.io/vgpu-devices-to-allocate"}
	device.DevicesToHandle = []string{(&nvidia.NvidiaGPUDevices{}).CommonWord()}
	t.Cleanup(func() { device.InRequestDevices, device.DevicesToHandle = previousInRequest, previousToHandle })

	newPod := func(uid types.UID, devices device.ContainerDevices) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "testpod", Namespace: "default", UID: uid, Annotations: map[string]string{
			util.DeviceBindPhase:                            util.DeviceBindAllocating,
			device.InRequestDevices[nvidia.NvidiaGPUDevice]: device.EncodePodSingleDevice(device.PodSingleDevice{devices}),
		}}}
	}
	allocated := newPod("old", nil)
	for _, tc := range []struct {
		name      string
		live      *corev1.Pod
		wantPhase string
	}{
		{"all devices allocated", allocated, util.DeviceBindSuccess},
		// The replacement has the same name, so the lock is now its own.
		{"pod was replaced", newPod("new", device.ContainerDevices{{UUID: "GPU-0", Type: nvidia.NvidiaGPUDevice}}), util.DeviceBindAllocating},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeClient := fake.NewClientset()
			client.KubeClient = fakeClient
			require.NoError(t, createPodAndLockedNode(t, tc.live, "test-node"))
			reads := 0
			fakeClient.PrependReactor("get", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
				reads++
				return reads == 1, nil, errors.New("connection refused")
			})

			PodAllocationTrySuccess("test-node", nvidia.NvidiaGPUDevice, NodeLockNvidia, allocated)

			assertDeviceBindPhase(t, tc.live, tc.wantPhase)
			node, err := fakeClient.CoreV1().Nodes().Get(t.Context(), "test-node", metav1.GetOptions{})
			require.NoError(t, err)
			_, locked := node.Annotations[nodelock.NodeLockKey]
			require.Equal(t, tc.wantPhase == util.DeviceBindAllocating, locked)
		})
	}
}

func Test_PodAllocationSuccess(t *testing.T) {
	client.KubeClient = fake.NewClientset()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "testpod",
			Namespace: "default",
			Annotations: map[string]string{
				"test-annotation-key": "test-annotation-value",
			},
		},
	}
	nodeName := "test-node"
	if err := createPodAndLockedNode(t, pod, nodeName); err != nil {
		t.Fatal(err)
	}

	PodAllocationSuccess(nodeName, pod, "test-lock")

	assertDeviceBindPhase(t, pod, util.DeviceBindSuccess)
	assertNodeLockAbsent(t, nodeName)
}

// Test_PodAllocationFailed tests that PodAllocationFailed updates pod annotations to DeviceBindFailed,
// releases node locks, and handles nil pods and empty node names safely.
func Test_PodAllocationFailed(t *testing.T) {
	client.KubeClient = fake.NewClientset()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "testpod",
			Namespace:   "default",
			Annotations: map[string]string{"test-annotation-key": "test-annotation-value"},
		},
	}
	nodeName := "test-node"
	if err := createPodAndLockedNode(t, pod, nodeName); err != nil {
		t.Fatal(err)
	}

	PodAllocationFailed(nodeName, pod, "test-lock")

	assertDeviceBindPhase(t, pod, util.DeviceBindFailed)
	assertNodeLockAbsent(t, nodeName)

	t.Run("safely handles nil pod or empty nodeName", func(t *testing.T) {
		require.NotPanics(t, func() {
			PodAllocationFailed("", nil, "test-lock")
			PodAllocationFailed("test-node", nil, "test-lock")
			PodAllocationFailed("", &corev1.Pod{}, "test-lock")
		})
	})
}

// TestUpdatePodAnnotationsAndReleaseLock tests that updatePodAnnotationsAndReleaseLock releases
// the node lock even when patching pod annotations fails.
func TestUpdatePodAnnotationsAndReleaseLock(t *testing.T) {
	t.Run("releases lock when patch fails", func(t *testing.T) {
		for _, phase := range []string{util.DeviceBindFailed, util.DeviceBindSuccess} {
			t.Run(phase, func(t *testing.T) {
				client.KubeClient = fake.NewClientset()
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "testpod",
						Namespace: "default",
					},
				}
				nodeName := "test-node"
				if _, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), lockedNode(pod, nodeName), metav1.CreateOptions{}); err != nil {
					t.Fatalf("Failed to create test node: %v", err)
				}

				updatePodAnnotationsAndReleaseLock(nodeName, pod, "test-lock", phase)

				assertNodeLockAbsent(t, nodeName)
			})
		}
	})

	t.Run("patches phase and releases lock when patch succeeds", func(t *testing.T) {
		for _, phase := range []string{util.DeviceBindFailed, util.DeviceBindSuccess} {
			t.Run(phase, func(t *testing.T) {
				client.KubeClient = fake.NewClientset()
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "testpod",
						Namespace: "default",
					},
				}
				nodeName := "test-node"
				if err := createPodAndLockedNode(t, pod, nodeName); err != nil {
					t.Fatal(err)
				}

				updatePodAnnotationsAndReleaseLock(nodeName, pod, "test-lock", phase)

				assertDeviceBindPhase(t, pod, phase)
				assertNodeLockAbsent(t, nodeName)
			})
		}
	})

	t.Run("does not clear another pod lock when patch fails", func(t *testing.T) {
		client.KubeClient = fake.NewClientset()
		owner := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "owner-pod",
				Namespace: "default",
			},
		}
		caller := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "caller-pod",
				Namespace: "default",
			},
		}
		nodeName := "test-node"
		if _, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), lockedNode(owner, nodeName), metav1.CreateOptions{}); err != nil {
			t.Fatalf("Failed to create test node: %v", err)
		}

		updatePodAnnotationsAndReleaseLock(nodeName, caller, "test-lock", util.DeviceBindFailed)

		refreshedNode, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("Failed to get refreshed node: %v", err)
		}
		lockStr, ok := refreshedNode.Annotations[nodelock.NodeLockKey]
		if !ok {
			t.Fatal("expected other pod's node lock to remain")
		}
		if !strings.HasSuffix(lockStr, nodelock.NodeLockSep+nodelock.GeneratePodNamespaceName(owner, nodelock.NodeLockSep)) {
			t.Fatalf("expected lock owned by %s/%s, got %q", owner.Namespace, owner.Name, lockStr)
		}
	})
}

func lockedNode(pod *corev1.Pod, nodeName string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName,
			Annotations: map[string]string{
				nodelock.NodeLockKey: nodelock.GenerateNodeLockKeyByPod(pod),
			},
		},
	}
}

func createPodAndLockedNode(t *testing.T, pod *corev1.Pod, nodeName string) error {
	t.Helper()
	if _, err := client.KubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
		return err
	}
	if _, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), lockedNode(pod, nodeName), metav1.CreateOptions{}); err != nil {
		return err
	}
	return nil
}

func assertDeviceBindPhase(t *testing.T, pod *corev1.Pod, want string) {
	t.Helper()
	refreshedPod, err := client.KubeClient.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get refreshed pod: %v", err)
	}
	got, ok := refreshedPod.Annotations[util.DeviceBindPhase]
	if !ok || got != want {
		t.Fatalf("Expected DeviceBindPhase annotation to be %q, got %q", want, got)
	}
}

func assertNodeLockAbsent(t *testing.T, nodeName string) {
	t.Helper()
	refreshedNode, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get refreshed node: %v", err)
	}
	if _, ok := refreshedNode.Annotations[nodelock.NodeLockKey]; ok {
		t.Fatal("expected node lock to be released")
	}
}

func gpuContainer(limits corev1.ResourceList) *corev1.Container {
	return &corev1.Container{
		Name:      "main",
		Resources: corev1.ResourceRequirements{Limits: limits},
	}
}

// cardPlugin builds a plugin that knows one card of the given size, the way the
// registered node annotation tells the scheduler about it.
func cardPlugin(mode string, uuid string, totalMemoryMB uint64, scaling float64) *NvidiaDevicePlugin {
	return &NvidiaDevicePlugin{
		operatingMode:   mode,
		schedulerConfig: nvidia.NvidiaConfig{DeviceMemoryScaling: &scaling},
		rm: &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices {
			return rm.Devices{uuid: &rm.Device{TotalMemory: totalMemoryMB * 1024 * 1024}}
		}},
	}
}

// unifiedMemoryPlugin builds a plugin that knows one card whose memory NVML
// cannot report, as on GB10, so the card registered preConfiguredDeviceMemory.
func unifiedMemoryPlugin(uuid string, preConfiguredMB int64, scaling float64) *NvidiaDevicePlugin {
	plugin := cardPlugin("hami-core", uuid, 0, scaling)
	plugin.schedulerConfig.PreConfiguredDeviceMemory = &preConfiguredMB
	return plugin
}

// A forged hami.io/vgpu-devices-to-allocate annotation must not raise a
// container's memory limit past what it requested (issue #3041).
func TestValidateContainerAllocation(t *testing.T) {
	restore := device.DevicesMap
	defer func() { device.DevicesMap = restore }()

	if err := config.InitDevicesWithConfig(&config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "nvidia.com/gpu",
			ResourceMemoryName:           "nvidia.com/gpumem",
			ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
			ResourceCoreName:             "nvidia.com/gpucores",
			DefaultGPUNum:                1,
		},
	}); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}

	const uuid = "GPU-1"
	tests := []struct {
		name      string
		plugin    *NvidiaDevicePlugin
		limits    corev1.ResourceList
		allocated device.ContainerDevices
		wantErr   bool
	}{
		{
			name:      "within the requested memory",
			plugin:    cardPlugin("hami-core", uuid, 24000, 1),
			limits:    corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem": resource.MustParse("3000")},
			allocated: device.ContainerDevices{{UUID: uuid, Usedmem: 3000}},
		},
		{
			name:      "more memory than requested",
			plugin:    cardPlugin("hami-core", uuid, 24000, 1),
			limits:    corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem": resource.MustParse("3000")},
			allocated: device.ContainerDevices{{UUID: uuid, Usedmem: 20000}},
			wantErr:   true,
		},
		{
			name:      "more cores than requested",
			plugin:    cardPlugin("hami-core", uuid, 24000, 1),
			limits:    corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpucores": resource.MustParse("10")},
			allocated: device.ContainerDevices{{UUID: uuid, Usedcores: 100}},
			wantErr:   true,
		},
		{
			name:      "within the requested percentage",
			plugin:    cardPlugin("hami-core", uuid, 24000, 1),
			limits:    corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem-percentage": resource.MustParse("50")},
			allocated: device.ContainerDevices{{UUID: uuid, Usedmem: 12000}},
		},
		{
			name:      "more than the requested percentage",
			plugin:    cardPlugin("hami-core", uuid, 24000, 1),
			limits:    corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem-percentage": resource.MustParse("50")},
			allocated: device.ContainerDevices{{UUID: uuid, Usedmem: 20000}},
			wantErr:   true,
		},
		{
			name:      "percentage of an oversubscribed card",
			plugin:    cardPlugin("hami-core", uuid, 24000, 2),
			limits:    corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem-percentage": resource.MustParse("50")},
			allocated: device.ContainerDevices{{UUID: uuid, Usedmem: 24000}},
		},
		{
			name:      "percentage on a card this plugin does not know",
			plugin:    cardPlugin("hami-core", "GPU-other", 24000, 1),
			limits:    corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem-percentage": resource.MustParse("50")},
			allocated: device.ContainerDevices{{UUID: uuid, Usedmem: 20000}},
		},
		{
			name:      "memory left to the default",
			plugin:    cardPlugin("hami-core", uuid, 24000, 1),
			limits:    corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
			allocated: device.ContainerDevices{{UUID: uuid, Usedmem: 24000}},
		},
		{
			name:      "memory left to the default on a unified memory card",
			plugin:    unifiedMemoryPlugin(uuid, 65536, 1),
			limits:    corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
			allocated: device.ContainerDevices{{UUID: uuid, Usedmem: 65536}},
		},
		{
			name:      "within the requested percentage of a unified memory card",
			plugin:    unifiedMemoryPlugin(uuid, 65536, 1),
			limits:    corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem-percentage": resource.MustParse("50")},
			allocated: device.ContainerDevices{{UUID: uuid, Usedmem: 32768}},
		},
		{
			name:      "more than the requested percentage of a unified memory card",
			plugin:    unifiedMemoryPlugin(uuid, 65536, 1),
			limits:    corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem-percentage": resource.MustParse("50")},
			allocated: device.ContainerDevices{{UUID: uuid, Usedmem: 40000}},
			wantErr:   true,
		},
		{
			name:      "percentage of an oversubscribed unified memory card",
			plugin:    unifiedMemoryPlugin(uuid, 65536, 2),
			limits:    corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem-percentage": resource.MustParse("50")},
			allocated: device.ContainerDevices{{UUID: uuid, Usedmem: 65536}},
		},
		{
			name:      "more than the whole of a unified memory card",
			plugin:    unifiedMemoryPlugin(uuid, 65536, 1),
			limits:    corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
			allocated: device.ContainerDevices{{UUID: uuid, Usedmem: 131072}},
			wantErr:   true,
		},
		{
			name:      "mig slice charged its profile",
			plugin:    cardPlugin("mig", uuid, 24000, 1),
			limits:    corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem": resource.MustParse("3000")},
			allocated: device.ContainerDevices{{UUID: uuid, Usedmem: 20000}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.plugin.validateContainerAllocation(gpuContainer(tt.limits), tt.allocated)
			if tt.wantErr {
				if err == nil {
					t.Fatal("the allocation was accepted")
				}
				if !strings.Contains(err.Error(), "main") {
					t.Errorf("error %q does not name the container", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("the allocation was rejected: %v", err)
			}
		})
	}
}

// A forged MIG allocation must name a profile this node registered and that is
// large enough for the container's own memory request (issue #3077).
func TestValidateMigAllocation(t *testing.T) {
	restore := device.DevicesMap
	defer func() { device.DevicesMap = restore }()

	if err := config.InitDevicesWithConfig(&config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "nvidia.com/gpu",
			ResourceMemoryName:           "nvidia.com/gpumem",
			ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
			ResourceCoreName:             "nvidia.com/gpucores",
			DefaultGPUNum:                1,
		},
	}); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}

	const uuid = "GPU-1"
	registered := []device.MigProfile{
		{Name: "1g.10gb", MemoryMB: 9984},
		{Name: "3g.40gb", MemoryMB: 40448, Placements: []device.MigPlacement{{Start: 0, Size: 4}}},
	}
	placement := device.MigPlacement{Start: 0, Size: 1}
	gpu := func(mem string) corev1.ResourceList {
		return corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem": resource.MustParse(mem)}
	}

	tests := []struct {
		name        string
		limits      corev1.ResourceList
		allocations []nvidia.MigAllocation
		unknownCard bool
		scaling     float64
		wantErr     string
	}{
		{
			name:        "registered profile that covers the request",
			limits:      gpu("8000"),
			allocations: []nvidia.MigAllocation{{ContainerIndex: 1, GPUUUID: uuid, Profile: "1g.10gb", Placement: placement}},
		},
		{
			name:        "profile the node does not offer",
			limits:      gpu("8000"),
			allocations: []nvidia.MigAllocation{{ContainerIndex: 1, GPUUUID: uuid, Profile: "7g.80gb", Placement: placement}},
			wantErr:     "does not offer",
		},
		{
			name:        "profile named by an older allowlist",
			limits:      gpu("8000"),
			allocations: []nvidia.MigAllocation{{ContainerIndex: 1, GPUUUID: uuid, Profile: "1g.12gb", Placement: placement}},
		},
		{
			name:        "older profile name too small for the request",
			limits:      gpu("20000"),
			allocations: []nvidia.MigAllocation{{ContainerIndex: 1, GPUUUID: uuid, Profile: "1g.40gb", Placement: placement}},
			wantErr:     "requests 20000 MB",
		},
		{
			name:        "profile too small for the request",
			limits:      gpu("20000"),
			allocations: []nvidia.MigAllocation{{ContainerIndex: 1, GPUUUID: uuid, Profile: "1g.10gb", Placement: placement}},
			wantErr:     "requests 20000 MB",
		},
		{
			name:        "percentage of the card",
			limits:      corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem-percentage": resource.MustParse("50")},
			allocations: []nvidia.MigAllocation{{ContainerIndex: 1, GPUUUID: uuid, Profile: "1g.10gb", Placement: placement}},
			wantErr:     "requests 20480 MB",
		},
		{
			name:        "whole card on the full profile",
			limits:      corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
			allocations: []nvidia.MigAllocation{{ContainerIndex: 1, GPUUUID: uuid, Profile: "3g.40gb", Placement: placement}},
		},
		{
			name:        "whole card on a smaller profile",
			limits:      corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
			allocations: []nvidia.MigAllocation{{ContainerIndex: 1, GPUUUID: uuid, Profile: "1g.10gb", Placement: placement}},
			wantErr:     "requests 40448 MB",
		},
		{
			name:        "memory scaling does not apply to a MIG card",
			limits:      corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem-percentage": resource.MustParse("50")},
			scaling:     2,
			allocations: []nvidia.MigAllocation{{ContainerIndex: 1, GPUUUID: uuid, Profile: "3g.40gb", Placement: placement}},
		},
		{
			name:        "another container's allocation is not judged",
			limits:      gpu("8000"),
			allocations: []nvidia.MigAllocation{{ContainerIndex: 0, GPUUUID: uuid, Profile: "7g.80gb", Placement: placement}},
		},
		{
			name:        "card with no registered profiles yet",
			limits:      gpu("8000"),
			unknownCard: true,
			allocations: []nvidia.MigAllocation{{ContainerIndex: 1, GPUUUID: "GPU-other", Profile: "7g.80gb", Placement: placement}},
		},
		{
			name:   "no MIG allocation at all",
			limits: gpu("8000"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scaling := tt.scaling
			if scaling == 0 {
				scaling = 1
			}
			plugin := cardPlugin("mig", uuid, 40960, scaling)
			plugin.rememberMigCard(uuid, 40960, registered)
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{{Name: "init"}},
					Containers:     []corev1.Container{*gpuContainer(tt.limits)},
				},
			}
			if len(tt.allocations) > 0 {
				raw, err := json.Marshal(tt.allocations)
				if err != nil {
					t.Fatal(err)
				}
				pod.Annotations[nvidia.MigAllocationsAnnotation] = string(raw)
			}
			err := plugin.validateMigAllocation(pod, &pod.Spec.Containers[0])
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("the allocation was rejected: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("the allocation was accepted")
			}
			if !strings.Contains(err.Error(), tt.wantErr) || !strings.Contains(err.Error(), "main") {
				t.Errorf("error %q lacks %q or the container name", err, tt.wantErr)
			}
		})
	}
}

func TestContainerIndex(t *testing.T) {
	pod := &corev1.Pod{Spec: corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: "init"}},
		Containers:     []corev1.Container{{Name: "a"}, {Name: "b"}},
	}}
	for name, want := range map[string]int{"init": 0, "a": 1, "b": 2, "missing": -1} {
		if got := containerIndex(pod, name); got != want {
			t.Errorf("containerIndex(%q) = %d, want %d", name, got, want)
		}
	}
}

// A device plugin built without the nvidia backend registered has no request to
// compare against, and must not reject the allocation on that account.
func TestValidateContainerAllocationWithoutDevices(t *testing.T) {
	restore := device.DevicesMap
	defer func() { device.DevicesMap = restore }()
	device.DevicesMap = nil

	limits := corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem": resource.MustParse("3000")}
	plugin := cardPlugin("hami-core", "GPU-1", 24000, 1)
	if err := plugin.validateContainerAllocation(gpuContainer(limits), device.ContainerDevices{{UUID: "GPU-1", Usedmem: 20000}}); err != nil {
		t.Fatalf("the allocation was rejected: %v", err)
	}
}

// registeredMemoryMB has to give back what register published for the card, or
// a request sized by the scheduler is measured against a different total here.
func TestRegisteredMemoryMB(t *testing.T) {
	const uuid = "GPU-1"
	preConfigured := func(p *NvidiaDevicePlugin, mb int64) *NvidiaDevicePlugin {
		p.schedulerConfig.PreConfiguredDeviceMemory = &mb
		return p
	}
	tests := []struct {
		name   string
		plugin *NvidiaDevicePlugin
		uuid   string
		want   int64
		wantOK bool
	}{
		{name: "card memory from NVML", plugin: cardPlugin("hami-core", uuid, 24000, 1), uuid: uuid, want: 24000, wantOK: true},
		{name: "card memory from NVML scaled", plugin: cardPlugin("hami-core", uuid, 24000, 1.5), uuid: uuid, want: 36000, wantOK: true},
		{name: "NVML memory wins over the configured value", plugin: preConfigured(cardPlugin("hami-core", uuid, 24000, 1), 65536), uuid: uuid, want: 24000, wantOK: true},
		{name: "unified memory card uses the configured value", plugin: unifiedMemoryPlugin(uuid, 65536, 1), uuid: uuid, want: 65536, wantOK: true},
		{name: "unified memory card scales the configured value", plugin: unifiedMemoryPlugin(uuid, 65536, 2), uuid: uuid, want: 131072, wantOK: true},
		{name: "unified memory card without a configured value", plugin: cardPlugin("hami-core", uuid, 0, 1), uuid: uuid, want: 0, wantOK: true},
		{name: "unified memory card with the configured value left at 0", plugin: unifiedMemoryPlugin(uuid, 0, 1), uuid: uuid, want: 0, wantOK: true},
		{name: "unified memory card with a negative configured value", plugin: unifiedMemoryPlugin(uuid, -1, 1), uuid: uuid, want: 0, wantOK: true},
		{name: "unknown card", plugin: unifiedMemoryPlugin(uuid, 65536, 1), uuid: "GPU-other", wantOK: false},
		{name: "no resource manager", plugin: &NvidiaDevicePlugin{}, uuid: uuid, wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := tt.plugin.registeredMemoryMB(tt.uuid)
			if ok != tt.wantOK || got != tt.want {
				t.Fatalf("registeredMemoryMB(%q) = %d, %v, want %d, %v", tt.uuid, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

// On a GB10 the card registers preConfiguredDeviceMemory, and a container that
// asks for a GPU without a memory size gets all of it. Allocate must accept that.
func TestAllocate_UnifiedMemoryCardDefaultRequest(t *testing.T) {
	setupInRequestDevices(t)
	restore := device.DevicesMap
	defer func() { device.DevicesMap = restore }()
	if err := config.InitDevicesWithConfig(&config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "nvidia.com/gpu",
			ResourceMemoryName:           "nvidia.com/gpumem",
			ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
			ResourceCoreName:             "nvidia.com/gpucores",
			DefaultGPUNum:                1,
		},
	}); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}

	card := &rm.Device{}
	card.ID = "GPU-gb10"
	plugin := newTestPluginWithRM(t, map[string]*rm.Device{"GPU-gb10": card})
	preConfigured := int64(65536)
	plugin.schedulerConfig.PreConfiguredDeviceMemory = &preConfigured

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "gb10-pod", Namespace: "default", UID: "gb10-uid",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": "GPU-gb10,NVIDIA,65536,0:;",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "c0",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"nvidia.com/gpu": resource.MustParse("1"),
			}},
		}}},
	}
	setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)

	response, err := plugin.Allocate(context.Background(), &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{
			{DevicesIds: []string{"GPU-gb10"}},
		},
	})
	if err != nil {
		t.Fatalf("the allocation was rejected: %v", err)
	}
	if got := response.ContainerResponses[0].Envs["CUDA_DEVICE_MEMORY_LIMIT_0"]; got != "65536m" {
		t.Errorf("CUDA_DEVICE_MEMORY_LIMIT_0 = %q, want 65536m", got)
	}
}

// Alignment can move an annotated entry onto the card the kubelet picked, so
// the share has to be measured against that card rather than the one the
// annotation named. Half of an 80 GB card is 40 GB, and carrying that onto a
// 24 GB card would hand the container a limit past the whole device.
func TestAllocate_PercentageCheckedAgainstAlignedDevice(t *testing.T) {
	setupInRequestDevices(t)
	restore := device.DevicesMap
	defer func() { device.DevicesMap = restore }()
	if err := config.InitDevicesWithConfig(&config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "nvidia.com/gpu",
			ResourceMemoryName:           "nvidia.com/gpumem",
			ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
			ResourceCoreName:             "nvidia.com/gpucores",
			DefaultGPUNum:                1,
		},
	}); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}

	annotated := &rm.Device{TotalMemory: 80000 * 1024 * 1024}
	annotated.ID = "GPU-aaa"
	selected := &rm.Device{TotalMemory: 24000 * 1024 * 1024}
	selected.ID = "GPU-bbb"
	plugin := newTestPluginWithRM(t, map[string]*rm.Device{"GPU-aaa": annotated, "GPU-bbb": selected})

	previous := enableGetPreferredAllocation
	enableGetPreferredAllocation = true
	t.Cleanup(func() { enableGetPreferredAllocation = previous })

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "aligned-pod", Namespace: "default", UID: "aligned-uid",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": "GPU-aaa,NVIDIA,40000,50:;",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "c0",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"nvidia.com/gpu":               resource.MustParse("1"),
				"nvidia.com/gpumem-percentage": resource.MustParse("50"),
			}},
		}}},
	}
	setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)

	_, err := plugin.Allocate(context.Background(), &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{
			{DevicesIds: []string{"GPU-bbb"}},
		},
	})
	if err == nil {
		t.Fatal("the allocation was accepted on the smaller card")
	}
	if !strings.Contains(err.Error(), "GPU-bbb") {
		t.Errorf("error %q does not name the card the container got", err)
	}
}

// The chart's default allowlist must give each NVML name its own profiles,
// not those of a model whose name it contains, such as H20 inside H200.
func TestChartMigAllowlistMatchesNVMLNames(t *testing.T) {
	raw, err := os.ReadFile("../../../../../charts/hami/values.yaml")
	require.NoError(t, err)
	var values struct {
		Devices struct {
			Nvidia struct {
				MigProfileAllowlist []device.AllowedMigProfiles `yaml:"migProfileAllowlist"`
			} `yaml:"nvidia"`
		} `yaml:"devices"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &values))
	plugin := &NvidiaDevicePlugin{schedulerConfig: nvidia.NvidiaConfig{MigProfileAllowlist: values.Devices.Nvidia.MigProfileAllowlist}}
	dev := &nvmlmock.Device{
		GetGpuInstanceProfileInfoFunc: func(id int) (nvml.GpuInstanceProfileInfo, nvml.Return) {
			return nvml.GpuInstanceProfileInfo{Id: uint32(id)}, nvml.SUCCESS
		},
		GetGpuInstancePossiblePlacementsFunc: func(*nvml.GpuInstanceProfileInfo) ([]nvml.GpuInstancePlacement, nvml.Return) {
			return nil, nvml.SUCCESS
		},
	}
	// want is the largest profile, which tells apart models whose smallest one is the same.
	for name, want := range map[string]string{
		"NVIDIA A30":                    "4g.24gb",
		"NVIDIA A800 40GB Active":       "7g.40gb",
		"NVIDIA A800-SXM4-40GB":         "7g.40gb",
		"NVIDIA A800 80GB PCIe":         "7g.80gb",
		"NVIDIA A100-SXM4-80GB":         "7g.80gb",
		"NVIDIA H100 NVL":               "7g.94gb",
		"NVIDIA H100":                   "7g.94gb",
		"NVIDIA H100 80GB HBM3":         "7g.80gb",
		"NVIDIA H100 PCIe":              "7g.80gb",
		"NVIDIA H800":                   "7g.80gb",
		"NVIDIA H800 NVL":               "7g.94gb",
		"NVIDIA GH200 480GB":            "7g.96gb",
		"NVIDIA H100 on GH200":          "7g.96gb",
		"NVIDIA GH200 144G HBM3e":       "7g.144gb",
		"NVIDIA H200":                   "7g.141gb",
		"NVIDIA H200 NVL":               "7g.141gb",
		"NVIDIA H20":                    "7g.96gb",
		"NVIDIA GB200":                  "7g.186gb",
		"NVIDIA B200":                   "7g.180gb",
		"NVIDIA GB300-252":              "7g.251gb",
		"NVIDIA B300 SXM6 AC":           "7g.269gb",
		"NVIDIA RTX PRO 5000 Blackwell": "2g.48gb",
		"NVIDIA RTX PRO 4500 Blackwell": "2g.32gb",
		"NVIDIA RTX PRO 6000 Blackwell Max-Q Workstation Edition": "4g.96gb",
	} {
		profiles := plugin.discoverMigProfiles(dev, nvidia.NormalizeDeviceModel(name))
		require.NotEmpty(t, profiles, name)
		require.Equal(t, want, profiles[len(profiles)-1].Name, name)
	}
	require.Empty(t, plugin.discoverMigProfiles(dev, "NVIDIA RTX A3000 Laptop GPU"))
}
