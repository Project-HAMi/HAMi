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

package plugin

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/rm"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func TestInt8SliceString(t *testing.T) {
	tests := []struct {
		name     string
		input    int8Slice
		expected string
	}{
		{
			name:     "null terminated string",
			input:    int8Slice{'h', 'e', 'l', 'l', 'o', 0, 'x', 'y'},
			expected: "hello",
		},
		{
			name:     "no null terminator",
			input:    int8Slice{'a', 'b', 'c'},
			expected: "abc",
		},
		{
			name:     "empty slice",
			input:    int8Slice{},
			expected: "",
		},
		{
			name:     "only null byte",
			input:    int8Slice{0},
			expected: "",
		},
		{
			name:     "null at start",
			input:    int8Slice{0, 'a', 'b'},
			expected: "",
		},
		{
			name:     "PCI bus ID format",
			input:    int8Slice{'0', '0', '0', '0', ':', '3', 'b', ':', '0', '0', '.', '0', 0, 0, 0, 0},
			expected: "0000:3b:00.0",
		},
		{
			name:     "single character",
			input:    int8Slice{'Z', 0},
			expected: "Z",
		},
		{
			name:     "nil slice",
			input:    nil,
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.input.String()
			if got != tt.expected {
				t.Errorf("int8Slice.String() = %q, want %q", got, tt.expected)
			}
		})
	}
}

func TestGetNumaNode(t *testing.T) {
	t.Run("error getting PCI info", func(t *testing.T) {
		dev := &nvmlmock.Device{GetPciInfoFunc: func() (nvml.PciInfo, nvml.Return) {
			return nvml.PciInfo{}, nvml.ERROR_UNKNOWN
		}}
		hasNode, node, err := GetNumaNode(dev)
		if err == nil || hasNode || node != 0 {
			t.Fatalf("GetNumaNode() = (%v, %v, %v), want (false, 0, error)", hasNode, node, err)
		}
	})

	t.Run("numa node file is absent", func(t *testing.T) {
		dev := &nvmlmock.Device{GetPciInfoFunc: func() (nvml.PciInfo, nvml.Return) {
			return nvml.PciInfo{BusId: [32]int8{'0', '0', '0', '0', 'D', 'E', 'A', 'D', ':', 'B', 'E', ':', 'E', 'F', '.', '0'}}, nvml.SUCCESS
		}}
		hasNode, node, err := GetNumaNode(dev)
		if err == nil || hasNode || node != 0 {
			t.Fatalf("GetNumaNode() = (%v, %v, %v), want (false, 0, error)", hasNode, node, err)
		}
	})
}

func TestGetAPIDevicesErrorsOnNVMLInitFailure(t *testing.T) {
	originalInit := nvmlInit
	nvmlInit = func() nvml.Return { return nvml.ERROR_LIBRARY_NOT_FOUND }
	defer func() { nvmlInit = originalInit }()

	plugin := &NvidiaDevicePlugin{rm: &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices { return rm.Devices{} }}}
	devices, err := plugin.getAPIDevices()
	if err == nil {
		t.Fatal("getAPIDevices did not return an error when NVML initialization failed")
	}
	if devices != nil {
		t.Fatalf("getAPIDevices() = %v on NVML init failure, want nil", devices)
	}
}

func TestRegisterInAnnotationPropagatesNVMLInitError(t *testing.T) {
	originalInit := nvmlInit
	nvmlInit = func() nvml.Return { return nvml.ERROR_LIBRARY_NOT_FOUND }
	defer func() { nvmlInit = originalInit }()

	plugin := &NvidiaDevicePlugin{rm: &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices { return rm.Devices{} }}}
	changed, err := plugin.RegisterInAnnotation()
	if err == nil {
		t.Fatal("RegisterInAnnotation did not propagate the NVML init error")
	}
	if changed {
		t.Fatal("RegisterInAnnotation() changed = true on NVML init failure, want false")
	}
}

func TestGetAPIDevicesShutsDownAfterNVMLInit(t *testing.T) {
	originalInit := nvmlInit
	originalShutdown := nvml.Shutdown
	nvmlInit = func() nvml.Return { return nvml.SUCCESS }
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	defer func() {
		nvmlInit = originalInit
		nvml.Shutdown = originalShutdown
	}()

	plugin := &NvidiaDevicePlugin{rm: &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices { return rm.Devices{} }}}
	devices, err := plugin.getAPIDevices()
	if err != nil {
		t.Fatalf("getAPIDevices() returned unexpected error: %v", err)
	}
	if devices == nil || len(*devices) != 0 {
		t.Fatalf("getAPIDevices() = %v, want non-nil empty slice", devices)
	}
}

func TestGetAPIDevicesPerDeviceNVMLFailures(t *testing.T) {
	originalInit := nvmlInit
	originalShutdown := nvml.Shutdown
	originalGetHandleByUUID := nvml.DeviceGetHandleByUUID
	nvmlInit = func() nvml.Return { return nvml.SUCCESS }
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	defer func() {
		nvmlInit = originalInit
		nvml.Shutdown = originalShutdown
		nvml.DeviceGetHandleByUUID = originalGetHandleByUUID
	}()

	const testUUID = "GPU-test-uuid"
	indexOK := func() (int, nvml.Return) { return 0, nvml.SUCCESS }
	memoryOK := func() (nvml.Memory, nvml.Return) { return nvml.Memory{Total: 8 << 30}, nvml.SUCCESS }
	nameOK := func() (string, nvml.Return) { return "NVIDIA A100-SXM4-80GB", nvml.SUCCESS }
	tests := []struct {
		name            string
		getHandleReturn nvml.Return
		device          *nvmlmock.Device
		wantErr         string
	}{
		{
			name:            "DeviceGetHandleByUUID fails",
			getHandleReturn: nvml.ERROR_UNINITIALIZED,
			wantErr:         "get device handle",
		},
		{
			name:            "GetIndex times out",
			getHandleReturn: nvml.SUCCESS,
			device: &nvmlmock.Device{
				GetIndexFunc: func() (int, nvml.Return) { return 0, nvml.ERROR_TIMEOUT },
			},
			wantErr: "get device index",
		},
		{
			name:            "GetMemoryInfo times out",
			getHandleReturn: nvml.SUCCESS,
			device: &nvmlmock.Device{
				GetIndexFunc:      indexOK,
				GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) { return nvml.Memory{}, nvml.ERROR_TIMEOUT },
			},
			wantErr: "get device memory",
		},
		{
			name:            "GetName times out",
			getHandleReturn: nvml.SUCCESS,
			device: &nvmlmock.Device{
				GetIndexFunc:      indexOK,
				GetMemoryInfoFunc: memoryOK,
				GetNameFunc:       func() (string, nvml.Return) { return "", nvml.ERROR_TIMEOUT },
			},
			wantErr: "get device name",
		},
		{
			name:            "GetMigMode times out",
			getHandleReturn: nvml.SUCCESS,
			device: &nvmlmock.Device{
				GetIndexFunc:      indexOK,
				GetMemoryInfoFunc: memoryOK,
				GetNameFunc:       nameOK,
				GetMigModeFunc:    func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_TIMEOUT },
			},
			wantErr: "get MIG mode",
		},
		{
			name:            "DeviceGetHandleByUUID reports a lost GPU",
			getHandleReturn: nvml.ERROR_GPU_IS_LOST,
			device:          &nvmlmock.Device{},
		},
		{
			name:            "GetIndex fails",
			getHandleReturn: nvml.SUCCESS,
			device: &nvmlmock.Device{
				GetIndexFunc: func() (int, nvml.Return) {
					return 0, nvml.ERROR_UNKNOWN
				},
			},
		},
		{
			name:            "GetMemoryInfo fails",
			getHandleReturn: nvml.SUCCESS,
			device: &nvmlmock.Device{
				GetIndexFunc: func() (int, nvml.Return) {
					return 0, nvml.SUCCESS
				},
				GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) {
					return nvml.Memory{}, nvml.ERROR_UNKNOWN
				},
			},
		},
		{
			name:            "GetName fails",
			getHandleReturn: nvml.SUCCESS,
			device: &nvmlmock.Device{
				GetIndexFunc: func() (int, nvml.Return) {
					return 0, nvml.SUCCESS
				},
				GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) {
					return nvml.Memory{Total: 8 * 1024 * 1024 * 1024}, nvml.SUCCESS
				},
				GetNameFunc: func() (string, nvml.Return) {
					return "", nvml.ERROR_UNKNOWN
				},
			},
		},
		{
			name:            "GetMigMode needs a reset",
			getHandleReturn: nvml.SUCCESS,
			device: &nvmlmock.Device{
				GetIndexFunc: func() (int, nvml.Return) {
					return 0, nvml.SUCCESS
				},
				GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) {
					return nvml.Memory{Total: 8 * 1024 * 1024 * 1024}, nvml.SUCCESS
				},
				GetNameFunc: func() (string, nvml.Return) {
					return "NVIDIA A100-SXM4-80GB", nvml.SUCCESS
				},
				GetMigModeFunc: func() (int, int, nvml.Return) {
					return 0, 0, nvml.ERROR_RESET_REQUIRED
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nvml.DeviceGetHandleByUUID = func(uuid string) (nvml.Device, nvml.Return) {
				return tt.device, tt.getHandleReturn
			}
			plugin := &NvidiaDevicePlugin{rm: &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices {
				return rm.Devices{testUUID: &rm.Device{}}
			}}}
			devices, err := plugin.getAPIDevices()
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Nil(t, devices)
				return
			}
			if err != nil {
				t.Fatalf("getAPIDevices returned unexpected error on per-device failure: %v", err)
			}
			if devices == nil || len(*devices) != 0 {
				t.Fatalf("getAPIDevices() = %v on per-device NVML failure, want empty list", devices)
			}
		})
	}
}

func TestGetAPIDevicesRegistersHealthyDevice(t *testing.T) {
	originalInit := nvmlInit
	originalShutdown := nvml.Shutdown
	originalGetHandleByUUID := nvml.DeviceGetHandleByUUID
	nvmlInit = func() nvml.Return { return nvml.SUCCESS }
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	nvml.DeviceGetHandleByUUID = func(uuid string) (nvml.Device, nvml.Return) {
		return &nvmlmock.Device{
			GetIndexFunc: func() (int, nvml.Return) {
				return 3, nvml.SUCCESS
			},
			GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) {
				return nvml.Memory{Total: 8 * 1024 * 1024 * 1024}, nvml.SUCCESS
			},
			GetNameFunc: func() (string, nvml.Return) {
				return "Tesla T4", nvml.SUCCESS
			},
			GetMigModeFunc: func() (int, int, nvml.Return) {
				return 0, 0, nvml.ERROR_NOT_SUPPORTED
			},
			GetPciInfoFunc: func() (nvml.PciInfo, nvml.Return) {
				return nvml.PciInfo{}, nvml.ERROR_UNKNOWN
			},
		}, nvml.SUCCESS
	}
	defer func() {
		nvmlInit = originalInit
		nvml.Shutdown = originalShutdown
		nvml.DeviceGetHandleByUUID = originalGetHandleByUUID
	}()

	const testUUID = "GPU-test-uuid"
	plugin := &NvidiaDevicePlugin{
		rm: &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices {
			return rm.Devices{testUUID: &rm.Device{Device: kubeletdevicepluginv1beta1.Device{ID: testUUID, Health: "healthy"}}}
		}},
		schedulerConfig: nvidia.NvidiaConfig{
			NodeDefaultConfig: nvidia.NodeDefaultConfig{
				DeviceSplitCount:    ptr[uint](2),
				DeviceMemoryScaling: ptr[float64](1),
				DeviceCoreScaling:   ptr[float64](1),
			},
		},
	}
	devices, err := plugin.getAPIDevices()
	if err != nil {
		t.Fatalf("getAPIDevices() returned unexpected error: %v", err)
	}
	if devices == nil || len(*devices) != 1 {
		t.Fatalf("getAPIDevices() = %v, want exactly one device", devices)
	}
	got := (*devices)[0]
	wantDevmem := int64(8 * 1024)
	if got.ID != testUUID || got.Index != 3 || got.Count != 2 ||
		got.Devmem != wantDevmem || got.Devcore != 100 ||
		got.Type != "NVIDIA-Tesla T4" || !got.Health {
		t.Fatalf("getAPIDevices()[0] = %+v, mismatched device info", got)
	}
}

func TestWatchAndRegisterDisableSignal(t *testing.T) {
	disableCh := make(chan bool, 1)
	ackCh := make(chan bool, 1)

	// Send disable signal before starting
	disableCh <- true

	// Create a minimal plugin - WatchAndRegister will read the disable signal
	// and send an ack, then sleep. We verify the ack arrives.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	plugin := &NvidiaDevicePlugin{ctx: ctx}
	exited := make(chan struct{})

	done := make(chan struct{})
	go func() {
		defer close(exited)
		plugin.WatchAndRegister(disableCh, ackCh)
	}()

	go func() {
		// Wait for the ack that confirms WatchAndRegister entered disabled state
		ack := <-ackCh
		if !ack {
			t.Error("expected ack to be true")
		}
		close(done)
	}()

	// Use a select with timeout to avoid hanging forever
	select {
	case <-done:
		cancel()
		select {
		case <-exited:
		case <-time.After(time.Second):
			t.Fatal("WatchAndRegister did not stop during its sleep")
		}
	case <-timeAfter(3 * time.Second):
		t.Fatal("timed out waiting for disable ack from WatchAndRegister")
	}
}

// TestRegisterInAnnotationUpdatesCacheOnSuccessfulPatch verifies the happy
// path: once PatchNodeAnnotations succeeds, deviceCache is updated to the
// newly patched value and the call reports changed=true with no error.
func TestRegisterInAnnotationUpdatesCacheOnSuccessfulPatch(t *testing.T) {
	originalInit := nvmlInit
	originalShutdown := nvml.Shutdown
	nvmlInit = func() nvml.Return { return nvml.SUCCESS }
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	defer func() {
		nvmlInit = originalInit
		nvml.Shutdown = originalShutdown
	}()

	previousKubeClient := client.KubeClient
	previousNodeName := util.NodeName
	util.NodeName = "test-node"
	defer func() {
		client.KubeClient = previousKubeClient
		util.NodeName = previousNodeName
	}()

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node"}}
	client.KubeClient = fake.NewSimpleClientset(node)

	plugin := &NvidiaDevicePlugin{rm: &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices { return rm.Devices{} }}}

	changed, err := plugin.RegisterInAnnotation()
	if err != nil {
		t.Fatalf("RegisterInAnnotation() error = %v, want nil on a successful patch", err)
	}
	if !changed {
		t.Fatal("RegisterInAnnotation() changed = false, want true (a patch was applied)")
	}
	if plugin.deviceCache == "" {
		t.Fatal("deviceCache is empty after a successful patch, want it set to the patched device string")
	}

	// A second call with the same device set must now see deviceCache as
	// up to date and skip re-patching.
	changed, err = plugin.RegisterInAnnotation()
	if err != nil {
		t.Fatalf("second RegisterInAnnotation() error = %v, want nil", err)
	}
	if changed {
		t.Fatal("second RegisterInAnnotation() changed = true, want false (device info unchanged, patch should be skipped)")
	}
}

func TestRegisterInAnnotationReconcilesInventory(t *testing.T) {
	t.Setenv("ENABLE_TOPOLOGY_SCORE", "false")
	originalInit, originalShutdown, originalGetHandle := nvmlInit, nvml.Shutdown, nvml.DeviceGetHandleByUUID
	nvml.DeviceGetHandleByUUID = func(string) (nvml.Device, nvml.Return) {
		return &nvmlmock.Device{
			GetIndexFunc:      func() (int, nvml.Return) { return 0, nvml.SUCCESS },
			GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) { return nvml.Memory{Total: 8 << 30}, nvml.SUCCESS },
			GetNameFunc:       func() (string, nvml.Return) { return "Tesla T4", nvml.SUCCESS },
			GetMigModeFunc:    func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED },
			GetPciInfoFunc:    func() (nvml.PciInfo, nvml.Return) { return nvml.PciInfo{}, nvml.ERROR_UNKNOWN },
		}, nvml.SUCCESS
	}
	nvmlInit = func() nvml.Return { return nvml.SUCCESS }
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	defer func() {
		nvmlInit, nvml.Shutdown, nvml.DeviceGetHandleByUUID = originalInit, originalShutdown, originalGetHandle
	}()

	previousClient, previousNodeName := client.KubeClient, util.NodeName
	defer func() { client.KubeClient, util.NodeName = previousClient, previousNodeName }()
	util.NodeName = "test-node"

	for _, tc := range []struct {
		name      string
		modify    func(*corev1.Node)
		wantPatch bool
	}{
		{name: "deleted", modify: func(n *corev1.Node) { delete(n.Annotations, nvidia.RegisterAnnos) }, wantPatch: true},
		{name: "overwritten", modify: func(n *corev1.Node) { n.Annotations[nvidia.RegisterAnnos] = "stale inventory" }, wantPatch: true},
		{name: "unchanged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: util.NodeName}})
			client.KubeClient = clientset
			plugin := &NvidiaDevicePlugin{rm: &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices {
				return rm.Devices{"GPU-0": &rm.Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-0", Health: "Healthy"}}}
			}}}

			changed, err := plugin.RegisterInAnnotation()
			require.NoError(t, err)
			require.True(t, changed)
			originalInventory := plugin.deviceCache
			require.Contains(t, originalInventory, "GPU-0")
			node, err := clientset.CoreV1().Nodes().Get(context.Background(), util.NodeName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, originalInventory, node.Annotations[nvidia.RegisterAnnos])
			if tc.modify != nil {
				tc.modify(node)
				_, err = clientset.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			clientset.ClearActions()

			changed, err = plugin.RegisterInAnnotation()
			require.NoError(t, err)
			require.Equal(t, tc.wantPatch, changed)
			patches := 0
			for _, action := range clientset.Actions() {
				if action.GetVerb() == "patch" && action.GetResource().Resource == "nodes" {
					patches++
				}
			}
			if tc.wantPatch {
				require.Equal(t, 1, patches)
			} else {
				require.Zero(t, patches)
			}
			node, err = clientset.CoreV1().Nodes().Get(context.Background(), util.NodeName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, originalInventory, node.Annotations[nvidia.RegisterAnnos])
		})
	}
}

// fakeT4Handle stands in for NVML: every UUID is an 8 GiB Tesla T4, indexed
// by the digit at the end of its UUID.
func fakeT4Handle(uuid string) (nvml.Device, nvml.Return) {
	index := int(uuid[len(uuid)-1] - '0')
	return &nvmlmock.Device{
		GetIndexFunc:      func() (int, nvml.Return) { return index, nvml.SUCCESS },
		GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) { return nvml.Memory{Total: 8 << 30}, nvml.SUCCESS },
		GetNameFunc:       func() (string, nvml.Return) { return "Tesla T4", nvml.SUCCESS },
		GetMigModeFunc:    func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED },
		GetPciInfoFunc:    func() (nvml.PciInfo, nvml.Return) { return nvml.PciInfo{}, nvml.ERROR_UNKNOWN },
	}, nvml.SUCCESS
}

// TestRegisterInAnnotationReconcilesTopologyScore verifies that with topology
// scoring on, a deleted or overwritten hami.io/node-nvidia-score is patched
// back even though the GPU inventory did not change, and that an unchanged
// score is not recomputed.
func TestRegisterInAnnotationReconcilesTopologyScore(t *testing.T) {
	originalInit, originalShutdown, originalScore := nvmlInit, nvml.Shutdown, calculateGPUScore
	originalGetHandle := nvml.DeviceGetHandleByUUID
	nvml.DeviceGetHandleByUUID = fakeT4Handle
	nvmlInit = func() nvml.Return { return nvml.SUCCESS }
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	scoreCalls := 0
	calculateGPUScore = func([]string) (nvidia.ListDeviceScore, bool, error) {
		scoreCalls++
		return nvidia.ListDeviceScore{
			{UUID: "GPU-0", Score: map[string]int{"GPU-1": 200}},
			{UUID: "GPU-1", Score: map[string]int{"GPU-0": 200}},
		}, false, nil
	}
	defer func() {
		nvmlInit, nvml.Shutdown, calculateGPUScore = originalInit, originalShutdown, originalScore
		nvml.DeviceGetHandleByUUID = originalGetHandle
	}()

	previousClient, previousNodeName := client.KubeClient, util.NodeName
	defer func() { client.KubeClient, util.NodeName = previousClient, previousNodeName }()
	util.NodeName = "test-node"

	for _, tc := range []struct {
		name      string
		topology  string
		modify    func(*corev1.Node)
		wantPatch bool
	}{
		{name: "deleted", topology: "true", modify: func(n *corev1.Node) { delete(n.Annotations, nvidia.RegisterGPUPairScore) }, wantPatch: true},
		{name: "overwritten", topology: "true", modify: func(n *corev1.Node) {
			n.Annotations[nvidia.RegisterGPUPairScore] = `[{"uuid":"GPU-0","score":{"GPU-1":0}}]`
		}, wantPatch: true},
		{name: "emptied", topology: "true", modify: func(n *corev1.Node) { n.Annotations[nvidia.RegisterGPUPairScore] = "" }, wantPatch: true},
		{name: "unchanged", topology: "true"},
		{name: "scoring off leaves the score alone", topology: "false", modify: func(n *corev1.Node) { delete(n.Annotations, nvidia.RegisterGPUPairScore) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ENABLE_TOPOLOGY_SCORE", "true")
			clientset := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: util.NodeName}})
			client.KubeClient = clientset
			plugin := &NvidiaDevicePlugin{rm: &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices {
				return rm.Devices{
					"GPU-0": &rm.Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-0", Health: "Healthy"}},
					"GPU-1": &rm.Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-1", Health: "Healthy"}},
				}
			}}}

			changed, err := plugin.RegisterInAnnotation()
			require.NoError(t, err)
			require.True(t, changed)
			node, err := clientset.CoreV1().Nodes().Get(context.Background(), util.NodeName, metav1.GetOptions{})
			require.NoError(t, err)
			inventory, score := node.Annotations[nvidia.RegisterAnnos], node.Annotations[nvidia.RegisterGPUPairScore]
			require.Contains(t, score, "GPU-1")
			if tc.modify != nil {
				tc.modify(node)
				_, err = clientset.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			t.Setenv("ENABLE_TOPOLOGY_SCORE", tc.topology)
			clientset.ClearActions()
			scoreCalls = 0

			changed, err = plugin.RegisterInAnnotation()
			require.NoError(t, err)
			require.Equal(t, tc.wantPatch, changed)
			patches := 0
			for _, action := range clientset.Actions() {
				if action.GetVerb() == "patch" && action.GetResource().Resource == "nodes" {
					patches++
				}
			}
			node, err = clientset.CoreV1().Nodes().Get(context.Background(), util.NodeName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, inventory, node.Annotations[nvidia.RegisterAnnos])
			if tc.wantPatch {
				require.Equal(t, 1, patches)
				require.Equal(t, 1, scoreCalls)
				require.Equal(t, score, node.Annotations[nvidia.RegisterGPUPairScore])
			} else {
				require.Zero(t, patches)
				require.Zero(t, scoreCalls, "an unchanged node must not recompute the topology score")
			}
		})
	}
}

// TestRegisterInAnnotationRetriesTopologyScoreAfterFailedPatch verifies that a
// score patch that fails is not remembered as applied, so the next call
// patches it again.
func TestRegisterInAnnotationRetriesTopologyScoreAfterFailedPatch(t *testing.T) {
	originalInit, originalShutdown, originalScore := nvmlInit, nvml.Shutdown, calculateGPUScore
	originalGetHandle := nvml.DeviceGetHandleByUUID
	nvml.DeviceGetHandleByUUID = fakeT4Handle
	nvmlInit = func() nvml.Return { return nvml.SUCCESS }
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	calculateGPUScore = func([]string) (nvidia.ListDeviceScore, bool, error) {
		return nvidia.ListDeviceScore{{UUID: "GPU-0", Score: map[string]int{}}}, false, nil
	}
	defer func() {
		nvmlInit, nvml.Shutdown, calculateGPUScore = originalInit, originalShutdown, originalScore
		nvml.DeviceGetHandleByUUID = originalGetHandle
	}()
	t.Setenv("ENABLE_TOPOLOGY_SCORE", "true")

	previousClient, previousNodeName := client.KubeClient, util.NodeName
	defer func() { client.KubeClient, util.NodeName = previousClient, previousNodeName }()
	util.NodeName = "test-node"
	clientset := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: util.NodeName}})
	client.KubeClient = clientset
	plugin := &NvidiaDevicePlugin{rm: &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices {
		return rm.Devices{"GPU-0": &rm.Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-0", Health: "Healthy"}}}
	}}}

	_, err := plugin.RegisterInAnnotation()
	require.NoError(t, err)
	node, err := clientset.CoreV1().Nodes().Get(context.Background(), util.NodeName, metav1.GetOptions{})
	require.NoError(t, err)
	score := node.Annotations[nvidia.RegisterGPUPairScore]
	delete(node.Annotations, nvidia.RegisterGPUPairScore)
	_, err = clientset.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{})
	require.NoError(t, err)

	clientset.PrependReactor("patch", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("simulated patch failure")
	})
	_, err = plugin.RegisterInAnnotation()
	require.Error(t, err)
	clientset.ReactionChain = clientset.ReactionChain[1:]

	changed, err := plugin.RegisterInAnnotation()
	require.NoError(t, err)
	require.True(t, changed, "the score must be patched again after a failed patch")
	node, err = clientset.CoreV1().Nodes().Get(context.Background(), util.NodeName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, score, node.Annotations[nvidia.RegisterGPUPairScore])
}

// TestRegisterInAnnotationSkipsUnchangedMultiGPUNode verifies that an
// unchanged set of several GPUs is patched once. rm.Devices is a map, so the
// registered devices must come out in a stable order for deviceCache to match
// on later calls.
func TestRegisterInAnnotationSkipsUnchangedMultiGPUNode(t *testing.T) {
	originalInit := nvmlInit
	originalShutdown := nvml.Shutdown
	originalGetHandle := nvml.DeviceGetHandleByUUID
	nvmlInit = func() nvml.Return { return nvml.SUCCESS }
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	nvml.DeviceGetHandleByUUID = func(uuid string) (nvml.Device, nvml.Return) {
		var idx int
		if _, err := fmt.Sscanf(uuid, "GPU-%d", &idx); err != nil {
			return nil, nvml.ERROR_NOT_FOUND
		}
		return &nvmlmock.Device{
			GetIndexFunc:      func() (int, nvml.Return) { return idx, nvml.SUCCESS },
			GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) { return nvml.Memory{Total: 8 << 30}, nvml.SUCCESS },
			GetNameFunc:       func() (string, nvml.Return) { return "Tesla T4", nvml.SUCCESS },
			GetMigModeFunc:    func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED },
			GetPciInfoFunc:    func() (nvml.PciInfo, nvml.Return) { return nvml.PciInfo{}, nvml.ERROR_UNKNOWN },
		}, nvml.SUCCESS
	}
	defer func() {
		nvmlInit = originalInit
		nvml.Shutdown = originalShutdown
		nvml.DeviceGetHandleByUUID = originalGetHandle
	}()

	previousKubeClient := client.KubeClient
	previousNodeName := util.NodeName
	util.NodeName = "test-node"
	defer func() {
		client.KubeClient = previousKubeClient
		util.NodeName = previousNodeName
	}()
	clientset := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node"}})
	client.KubeClient = clientset

	devs := rm.Devices{}
	for i := range 8 {
		id := fmt.Sprintf("GPU-%d", i)
		devs[id] = &rm.Device{Device: kubeletdevicepluginv1beta1.Device{ID: id, Health: "healthy"}}
	}
	plugin := &NvidiaDevicePlugin{rm: &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices { return devs }}}

	for range 10 {
		_, err := plugin.RegisterInAnnotation()
		require.NoError(t, err)
	}

	patches := 0
	for _, action := range clientset.Actions() {
		if action.GetVerb() == "patch" {
			patches++
		}
	}
	require.Equal(t, 1, patches, "an unchanged device set should be patched once")

	registered, err := device.UnMarshalNodeDevices(plugin.deviceCache)
	require.NoError(t, err)
	require.Len(t, registered, 8)
	for i, d := range registered {
		require.Equal(t, uint(i), d.Index, "devices should be registered in index order")
	}
}

// TestRegisterInAnnotationRetriesAfterPatchFailure verifies that a failed
// node-annotation patch does not poison deviceCache: the next call must
// still see the device info as "changed" and retry the patch, instead of
// silently early-returning forever because deviceCache already matches.
func TestRegisterInAnnotationRetriesAfterPatchFailure(t *testing.T) {
	originalInit := nvmlInit
	originalShutdown := nvml.Shutdown
	nvmlInit = func() nvml.Return { return nvml.SUCCESS }
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	defer func() {
		nvmlInit = originalInit
		nvml.Shutdown = originalShutdown
	}()

	previousKubeClient := client.KubeClient
	previousNodeName := util.NodeName
	util.NodeName = "test-node"
	defer func() {
		client.KubeClient = previousKubeClient
		util.NodeName = previousNodeName
	}()

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node"}}
	fakeClient := fake.NewSimpleClientset(node)
	fakeClient.PrependReactor("patch", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("simulated patch failure")
	})
	client.KubeClient = fakeClient

	plugin := &NvidiaDevicePlugin{rm: &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices { return rm.Devices{} }}}

	changed, err := plugin.RegisterInAnnotation()
	if err == nil {
		t.Fatal("RegisterInAnnotation() error = nil, want error from failed patch")
	}
	if !changed {
		t.Fatal("RegisterInAnnotation() changed = false, want true (a patch was attempted)")
	}
	if plugin.deviceCache != "" {
		t.Fatalf("deviceCache = %q after a failed patch, want unchanged (empty)", plugin.deviceCache)
	}

	// A second call with the same device set must retry the patch (and
	// surface the same error) rather than treating deviceCache as already
	// up to date.
	changed, err = plugin.RegisterInAnnotation()
	if err == nil {
		t.Fatal("second RegisterInAnnotation() error = nil, want the retry to also surface the patch failure")
	}
	if !changed {
		t.Fatal("second RegisterInAnnotation() changed = false, want true (patch should be retried, not skipped)")
	}
}

// TestRegisterInAnnotationDoesNotPoisonCacheOnScoreError verifies that a
// failure computing the topology score (ENABLE_TOPOLOGY_SCORE=true) does not
// poison deviceCache either: the cache is only written after every step,
// including score calculation, completes successfully - matching the
// patch-failure behavior verified above.
func TestRegisterInAnnotationDoesNotPoisonCacheOnScoreError(t *testing.T) {
	originalInit := nvmlInit
	originalShutdown := nvml.Shutdown
	nvmlInit = func() nvml.Return { return nvml.SUCCESS }
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	defer func() {
		nvmlInit = originalInit
		nvml.Shutdown = originalShutdown
	}()

	originalCalculateGPUScore := calculateGPUScore
	calculateGPUScore = func([]string) (nvidia.ListDeviceScore, bool, error) {
		return nil, false, fmt.Errorf("simulated topology score failure")
	}
	defer func() { calculateGPUScore = originalCalculateGPUScore }()

	t.Setenv("ENABLE_TOPOLOGY_SCORE", "true")

	previousKubeClient := client.KubeClient
	previousNodeName := util.NodeName
	util.NodeName = "test-node"
	defer func() {
		client.KubeClient = previousKubeClient
		util.NodeName = previousNodeName
	}()

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node"}}
	client.KubeClient = fake.NewSimpleClientset(node)

	originalHandle := nvml.DeviceGetHandleByUUID
	nvml.DeviceGetHandleByUUID = fakeT4Handle
	defer func() { nvml.DeviceGetHandleByUUID = originalHandle }()
	plugin := &NvidiaDevicePlugin{rm: &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices {
		return rm.Devices{"GPU-0": {Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-0", Health: "Healthy"}}}
	}}}

	changed, err := plugin.RegisterInAnnotation()
	if err == nil {
		t.Fatal("RegisterInAnnotation() error = nil, want error from failed score calculation")
	}
	if changed {
		t.Fatal("RegisterInAnnotation() changed = true, want false (no patch was attempted)")
	}
	if plugin.deviceCache != "" {
		t.Fatalf("deviceCache = %q after a failed score calculation, want unchanged (empty)", plugin.deviceCache)
	}
}

// timeAfter returns a channel that closes after the given duration.
func timeAfter(d time.Duration) <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		time.Sleep(d)
		close(ch)
	}()
	return ch
}

func TestRegisterInAnnotationReportNodeCapacity(t *testing.T) {
	previousKubeClient := client.KubeClient
	previousNodeName := util.NodeName
	t.Cleanup(func() {
		client.KubeClient = previousKubeClient
		util.NodeName = previousNodeName
	})

	fakeClient := fake.NewClientset()
	client.KubeClient = fakeClient

	nodeName := "node-test-capacity"
	util.NodeName = nodeName

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName},
	}
	_, err := fakeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("failed to create fake node: %v", err)
	}

	mockRM := &rm.ResourceManagerMock{
		DevicesFunc: func() rm.Devices {
			return rm.Devices{
				"GPU-1111": &rm.Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-1111", Health: "Healthy"}},
			}
		},
	}

	originalInit := nvmlInit
	originalShutdown := nvml.Shutdown
	nvmlInit = func() nvml.Return { return nvml.SUCCESS }
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	defer func() {
		nvmlInit = originalInit
		nvml.Shutdown = originalShutdown
	}()

	mockDev := &nvmlmock.Device{
		GetIndexFunc: func() (int, nvml.Return) { return 0, nvml.SUCCESS },
		GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) {
			return nvml.Memory{Total: 32768 * 1024 * 1024}, nvml.SUCCESS
		},
		GetNameFunc:    func() (string, nvml.Return) { return "NVIDIA A100", nvml.SUCCESS },
		GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED },
		GetPciInfoFunc: func() (nvml.PciInfo, nvml.Return) {
			return nvml.PciInfo{BusId: [32]int8{'0', '0', '0', '0', ':', '0', '0', ':', '0', '0', '.', '0'}}, nvml.SUCCESS
		},
	}

	originalGetHandle := nvml.DeviceGetHandleByUUID
	nvml.DeviceGetHandleByUUID = func(uuid string) (nvml.Device, nvml.Return) {
		return mockDev, nvml.SUCCESS
	}
	defer func() { nvml.DeviceGetHandleByUUID = originalGetHandle }()

	splitCount := uint(2)
	coreScaling := 1.0
	memScaling := 1.0
	reportCap := true
	plugin := &NvidiaDevicePlugin{
		rm: mockRM,
		schedulerConfig: nvidia.NvidiaConfig{
			ResourceMemoryName: "nvidia.com/gpumem",
			ResourceCoreName:   "nvidia.com/gpucores",
			NodeDefaultConfig: nvidia.NodeDefaultConfig{
				DeviceSplitCount:    &splitCount,
				DeviceCoreScaling:   &coreScaling,
				DeviceMemoryScaling: &memScaling,
				ReportNodeCapacity:  &reportCap,
			},
		},
	}

	changed, err := plugin.RegisterInAnnotation()
	if err != nil {
		t.Fatalf("RegisterInAnnotation() error = %v", err)
	}
	if !changed {
		t.Fatalf("RegisterInAnnotation() changed = false, want true")
	}

	updatedNode, err := fakeClient.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to get updated node: %v", err)
	}

	gpuMem := updatedNode.Status.Capacity["nvidia.com/gpumem"]
	if gpuMem.Value() != 32768 {
		t.Errorf("nvidia.com/gpumem capacity = %v, want 32768", gpuMem.Value())
	}
	gpuCores := updatedNode.Status.Capacity["nvidia.com/gpucores"]
	if gpuCores.Value() != 100 {
		t.Errorf("nvidia.com/gpucores capacity = %v, want 100", gpuCores.Value())
	}

	for _, tc := range []struct {
		name        string
		modify      func(*corev1.Node)
		wantPatches int
	}{
		{"unchanged", func(*corev1.Node) {}, 0},
		{"stale capacity", func(n *corev1.Node) { n.Status.Capacity["nvidia.com/gpucores"] = resource.MustParse("50") }, 1},
		{"stale allocatable", func(n *corev1.Node) { n.Status.Allocatable["nvidia.com/gpumem"] = resource.MustParse("1") }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := updatedNode.DeepCopy()
			tc.modify(n)
			cs := fake.NewClientset(n)
			client.KubeClient = cs
			_, err := plugin.RegisterInAnnotation()
			require.NoError(t, err)
			patches := 0
			for _, action := range cs.Actions() {
				if action.GetVerb() == "patch" && action.GetSubresource() == "status" {
					patches++
				}
			}
			require.Equal(t, tc.wantPatches, patches)
			requireReportedCapacity(t, cs, nodeName)
		})
	}
}

func requireReportedCapacity(t *testing.T, cs *fake.Clientset, nodeName string) {
	t.Helper()
	node, err := cs.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
	require.NoError(t, err)
	for _, reported := range []corev1.ResourceList{node.Status.Capacity, node.Status.Allocatable} {
		mem, cores := reported["nvidia.com/gpumem"], reported["nvidia.com/gpucores"]
		require.EqualValues(t, 32768, mem.Value())
		require.EqualValues(t, 100, cores.Value())
	}
}

func TestRegisterInAnnotationReportNodeCapacityAllUnhealthy(t *testing.T) {
	previousKubeClient := client.KubeClient
	previousNodeName := util.NodeName
	t.Cleanup(func() {
		client.KubeClient = previousKubeClient
		util.NodeName = previousNodeName
	})

	fakeClient := fake.NewClientset()
	client.KubeClient = fakeClient

	nodeName := "node-test-capacity-unhealthy"
	util.NodeName = nodeName

	// Node starts with stale positive capacity/allocatable from a prior healthy scan.
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName},
		Status: corev1.NodeStatus{
			Capacity: corev1.ResourceList{
				"nvidia.com/gpumem":   *resource.NewQuantity(32768, resource.DecimalSI),
				"nvidia.com/gpucores": *resource.NewQuantity(100, resource.DecimalSI),
			},
			Allocatable: corev1.ResourceList{
				"nvidia.com/gpumem":   *resource.NewQuantity(32768, resource.DecimalSI),
				"nvidia.com/gpucores": *resource.NewQuantity(100, resource.DecimalSI),
			},
		},
	}
	_, err := fakeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("failed to create fake node: %v", err)
	}

	mockRM := &rm.ResourceManagerMock{
		DevicesFunc: func() rm.Devices {
			return rm.Devices{
				"GPU-1111": &rm.Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-1111", Health: "Unhealthy"}},
			}
		},
	}

	originalInit := nvmlInit
	originalShutdown := nvml.Shutdown
	nvmlInit = func() nvml.Return { return nvml.SUCCESS }
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	defer func() {
		nvmlInit = originalInit
		nvml.Shutdown = originalShutdown
	}()

	mockDev := &nvmlmock.Device{
		GetIndexFunc: func() (int, nvml.Return) { return 0, nvml.SUCCESS },
		GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) {
			return nvml.Memory{Total: 32768 * 1024 * 1024}, nvml.SUCCESS
		},
		GetNameFunc:    func() (string, nvml.Return) { return "NVIDIA A100", nvml.SUCCESS },
		GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED },
		GetPciInfoFunc: func() (nvml.PciInfo, nvml.Return) {
			return nvml.PciInfo{BusId: [32]int8{'0', '0', '0', '0', ':', '0', '0', ':', '0', '0', '.', '0'}}, nvml.SUCCESS
		},
	}

	originalGetHandle := nvml.DeviceGetHandleByUUID
	nvml.DeviceGetHandleByUUID = func(uuid string) (nvml.Device, nvml.Return) {
		return mockDev, nvml.SUCCESS
	}
	defer func() { nvml.DeviceGetHandleByUUID = originalGetHandle }()

	splitCount := uint(2)
	coreScaling := 1.0
	memScaling := 1.0
	reportCap := true
	plugin := &NvidiaDevicePlugin{
		rm: mockRM,
		schedulerConfig: nvidia.NvidiaConfig{
			ResourceMemoryName: "nvidia.com/gpumem",
			ResourceCoreName:   "nvidia.com/gpucores",
			NodeDefaultConfig: nvidia.NodeDefaultConfig{
				DeviceSplitCount:    &splitCount,
				DeviceCoreScaling:   &coreScaling,
				DeviceMemoryScaling: &memScaling,
				ReportNodeCapacity:  &reportCap,
			},
		},
	}

	if _, err := plugin.RegisterInAnnotation(); err != nil {
		t.Fatalf("RegisterInAnnotation() error = %v", err)
	}

	updatedNode, err := fakeClient.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to get updated node: %v", err)
	}

	gpuMem := updatedNode.Status.Capacity["nvidia.com/gpumem"]
	if gpuMem.Value() != 0 {
		t.Errorf("nvidia.com/gpumem capacity = %v, want 0 once all devices are unhealthy", gpuMem.Value())
	}
	gpuCores := updatedNode.Status.Capacity["nvidia.com/gpucores"]
	if gpuCores.Value() != 0 {
		t.Errorf("nvidia.com/gpucores capacity = %v, want 0 once all devices are unhealthy", gpuCores.Value())
	}
	allocMem := updatedNode.Status.Allocatable["nvidia.com/gpumem"]
	if allocMem.Value() != 0 {
		t.Errorf("nvidia.com/gpumem allocatable = %v, want 0 once all devices are unhealthy", allocMem.Value())
	}
	allocCores := updatedNode.Status.Allocatable["nvidia.com/gpucores"]
	if allocCores.Value() != 0 {
		t.Errorf("nvidia.com/gpucores allocatable = %v, want 0 once all devices are unhealthy", allocCores.Value())
	}

	// A missing entry must be published even when the desired quantity is zero.
	delete(updatedNode.Status.Allocatable, "nvidia.com/gpucores")
	nodes := fakeClient.CoreV1().Nodes()
	_, err = nodes.UpdateStatus(context.Background(), updatedNode, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = plugin.RegisterInAnnotation()
	require.NoError(t, err)
	updatedNode, err = nodes.Get(context.Background(), nodeName, metav1.GetOptions{})
	require.NoError(t, err)
	allocCores, ok := updatedNode.Status.Allocatable["nvidia.com/gpucores"]
	require.True(t, ok)
	require.True(t, allocCores.IsZero())
}

// TestRegisterInAnnotationReportNodeCapacityDefaultsAndPatchError covers the
// default resource-name fallback (ResourceMemoryName/ResourceCoreName unset)
// and the patch-error path, which is logged but does not fail registration.
func TestRegisterInAnnotationReportNodeCapacityDefaultsAndPatchError(t *testing.T) {
	previousKubeClient := client.KubeClient
	previousNodeName := util.NodeName
	t.Cleanup(func() {
		client.KubeClient = previousKubeClient
		util.NodeName = previousNodeName
	})

	fakeClient := fake.NewClientset()
	client.KubeClient = fakeClient

	nodeName := "node-test-capacity-defaults"
	util.NodeName = nodeName

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName},
	}
	_, err := fakeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("failed to create fake node: %v", err)
	}

	var statusPatchBody []byte
	fakeClient.PrependReactor("patch", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patchAction, ok := action.(k8stesting.PatchAction)
		if !ok || patchAction.GetSubresource() != "status" || statusPatchBody != nil {
			return false, nil, nil
		}
		statusPatchBody = patchAction.GetPatch()
		return true, nil, fmt.Errorf("simulated patch failure")
	})

	mockRM := &rm.ResourceManagerMock{
		DevicesFunc: func() rm.Devices {
			return rm.Devices{
				"GPU-1111": &rm.Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-1111", Health: "Healthy"}},
			}
		},
	}

	originalInit := nvmlInit
	originalShutdown := nvml.Shutdown
	nvmlInit = func() nvml.Return { return nvml.SUCCESS }
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	defer func() {
		nvmlInit = originalInit
		nvml.Shutdown = originalShutdown
	}()

	mockDev := &nvmlmock.Device{
		GetIndexFunc: func() (int, nvml.Return) { return 0, nvml.SUCCESS },
		GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) {
			return nvml.Memory{Total: 32768 * 1024 * 1024}, nvml.SUCCESS
		},
		GetNameFunc:    func() (string, nvml.Return) { return "NVIDIA A100", nvml.SUCCESS },
		GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED },
		GetPciInfoFunc: func() (nvml.PciInfo, nvml.Return) {
			return nvml.PciInfo{BusId: [32]int8{'0', '0', '0', '0', ':', '0', '0', ':', '0', '0', '.', '0'}}, nvml.SUCCESS
		},
	}

	originalGetHandle := nvml.DeviceGetHandleByUUID
	nvml.DeviceGetHandleByUUID = func(uuid string) (nvml.Device, nvml.Return) {
		return mockDev, nvml.SUCCESS
	}
	defer func() { nvml.DeviceGetHandleByUUID = originalGetHandle }()

	splitCount := uint(2)
	coreScaling := 1.0
	memScaling := 1.0
	reportCap := true
	plugin := &NvidiaDevicePlugin{
		rm: mockRM,
		schedulerConfig: nvidia.NvidiaConfig{
			// ResourceMemoryName and ResourceCoreName left unset to exercise
			// the "nvidia.com/gpumem"/"nvidia.com/gpucores" fallback defaults.
			NodeDefaultConfig: nvidia.NodeDefaultConfig{
				DeviceSplitCount:    &splitCount,
				DeviceCoreScaling:   &coreScaling,
				DeviceMemoryScaling: &memScaling,
				ReportNodeCapacity:  &reportCap,
			},
		},
	}

	// A failed capacity patch is logged, not propagated: registration itself
	// must still succeed.
	if _, err := plugin.RegisterInAnnotation(); err != nil {
		t.Fatalf("RegisterInAnnotation() error = %v, want nil (patch errors are logged, not returned)", err)
	}

	if statusPatchBody == nil {
		t.Fatal("status patch was never attempted")
	}
	for _, name := range []string{"nvidia.com/gpumem", "nvidia.com/gpucores"} {
		if !bytes.Contains(statusPatchBody, []byte(name)) {
			t.Errorf("status patch body = %s, want it to contain fallback resource name %q", statusPatchBody, name)
		}
	}

	// The annotation was cached, but the failed status patch still needs a retry.
	_, err = plugin.RegisterInAnnotation()
	require.NoError(t, err)
	requireReportedCapacity(t, fakeClient, nodeName)
}

func TestRemoteRegistrationPublishesHealthEvents(t *testing.T) {
	t.Setenv("ENABLE_TOPOLOGY_SCORE", "false")
	oldInit, oldShutdown, oldHandle := nvmlInit, nvml.Shutdown, nvml.DeviceGetHandleByUUID
	oldClient, oldName := client.KubeClient, util.NodeName
	t.Cleanup(func() {
		nvmlInit, nvml.Shutdown, nvml.DeviceGetHandleByUUID = oldInit, oldShutdown, oldHandle
		client.KubeClient, util.NodeName = oldClient, oldName
	})
	nvmlInit = func() nvml.Return { return nvml.SUCCESS }
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	nvml.DeviceGetHandleByUUID = fakeT4Handle
	util.NodeName = "lupine-server"
	cs := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: util.NodeName}})
	client.KubeClient = cs

	devices := rm.Devices{}
	for _, id := range []string{"GPU-0", "GPU-1"} {
		devices[id] = &rm.Device{Device: kubeletdevicepluginv1beta1.Device{ID: id, Health: kubeletdevicepluginv1beta1.Healthy}}
	}
	// A critical XID can arrive while inventory queries still succeed.
	faults := make(chan string, len(devices))
	manager := &rm.ResourceManagerMock{
		DevicesFunc: func() rm.Devices { return devices },
		CheckHealthFunc: func(stop <-chan any, unhealthy chan<- *rm.Device) error {
			for {
				select {
				case <-stop:
					return nil
				case id := <-faults:
					select {
					case unhealthy <- devices[id]:
					case <-stop:
						return nil
					}
				}
			}
		},
	}
	p := &NvidiaDevicePlugin{rm: manager, operatingMode: nvidia.RemoteMode}
	require.NoError(t, p.Start(""))
	t.Cleanup(func() { require.NoError(t, p.Stop()) })

	check := func(first, second bool) {
		t.Helper()
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			node, err := cs.CoreV1().Nodes().Get(context.Background(), util.NodeName, metav1.GetOptions{})
			require.NoError(c, err)
			cards, err := device.UnMarshalNodeDevices(node.Annotations[nvidia.RegisterAnnos])
			require.NoError(c, err)
			require.Len(c, cards, 2)
			require.Equal(c, first, cards[0].Health, "GPU-0 health")
			require.Equal(c, second, cards[1].Health, "GPU-1 health")
		}, 3*time.Second, 10*time.Millisecond)
	}
	check(true, true)
	faults <- "GPU-0"
	check(false, true)
	faults <- "GPU-1"
	check(false, false)
}

// Remote Start deliberately leaves the MIG manager inactive. Registration and
// topology queries must still use the standalone NVML path.
func TestRemoteRegistrationWithInactiveMIGManager(t *testing.T) {
	originalInit, originalScore := nvmlInit, calculateGPUScore
	t.Cleanup(func() { nvmlInit, calculateGPUScore = originalInit, originalScore })
	initialized := false
	nvmlInit = func() nvml.Return { initialized = true; return nvml.ERROR_LIBRARY_NOT_FOUND }
	plugin := &NvidiaDevicePlugin{
		operatingMode: nvidia.RemoteMode,
		migMgr:        &MigInstanceManager{},
		rm:            &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices { return rm.Devices{} }},
	}
	_, err := plugin.getAPIDevices()
	if !initialized || err == nil {
		t.Fatalf("remote registration must initialize NVML independently: called=%v, err=%v", initialized, err)
	}
	scored := false
	calculateGPUScore = func(available []string) (nvidia.ListDeviceScore, bool, error) { scored = true; return nil, false, nil }
	_, _, err = plugin.topologyScore(nil)
	if !scored || err != nil {
		t.Fatalf("remote topology must not use an inactive MIG session: called=%v, err=%v", scored, err)
	}
}

func TestRegisterMPSV3SchedulingMetadata(t *testing.T) {
	originalInit, originalShutdown := nvmlInit, nvml.Shutdown
	originalHandle := nvml.DeviceGetHandleByUUID
	originalClient, originalNode := client.KubeClient, util.NodeName
	t.Cleanup(func() {
		nvmlInit, nvml.Shutdown = originalInit, originalShutdown
		nvml.DeviceGetHandleByUUID = originalHandle
		client.KubeClient, util.NodeName = originalClient, originalNode
	})
	nvmlInit = func() nvml.Return { return nvml.SUCCESS }
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	nvml.DeviceGetHandleByUUID = func(string) (nvml.Device, nvml.Return) {
		return &nvmlmock.Device{
			GetIndexFunc: func() (int, nvml.Return) { return 0, nvml.SUCCESS },
			GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) {
				return nvml.Memory{Total: 24 * 1024 * 1024 * 1024}, nvml.SUCCESS
			},
			GetNameFunc:    func() (string, nvml.Return) { return "NVIDIA A10", nvml.SUCCESS },
			GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED },
			GetPciInfoFunc: func() (nvml.PciInfo, nvml.Return) { return nvml.PciInfo{}, nvml.ERROR_NOT_SUPPORTED },
		}, nvml.SUCCESS
	}
	t.Setenv("ENABLE_TOPOLOGY_SCORE", "false")
	util.NodeName = "test-node"
	for _, mode := range []string{nvidia.MPSV3NamespaceCap, nvidia.MPSV3ServerTimeslice} {
		t.Run(mode, func(t *testing.T) {
			client.KubeClient = fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: util.NodeName}})
			manager, _ := testMPSV3(t)
			manager.policy.ComputeMode = mode
			a := testMPSAllocation(t, 0)
			a.ComputeMode = mode
			manager.allocations[a.Namespace] = a
			require.NoError(t, manager.save())
			plugin := &NvidiaDevicePlugin{
				operatingMode: nvidia.CgroupMode, cgroupCompute: nvidia.CgroupComputeMPSV3, mpsV3: manager,
				rm: &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices {
					return rm.Devices{"GPU-a": &rm.Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-a", Health: "Healthy"}}}
				}},
			}
			changed, err := plugin.RegisterInAnnotation()
			require.NoError(t, err)
			require.True(t, changed)
			node, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), util.NodeName, metav1.GetOptions{})
			require.NoError(t, err)
			decoded, err := (&nvidia.NvidiaGPUDevices{}).GetNodeDevices(*node)
			require.NoError(t, err)
			require.Len(t, decoded, 1)
			require.True(t, decoded[0].Health)
			require.Equal(t, nvidia.CgroupMode, decoded[0].Mode)
			require.Equal(t, nvidia.CgroupComputeMPSV3, decoded[0].CustomInfo[nvidia.CgroupComputeModeKey])
			require.Equal(t, mode, decoded[0].CustomInfo[nvidia.MPSV3ComputeModeKey])
			geometry, err := nvidia.MPSV3DeviceGeometry(decoded[0].CustomInfo)
			require.NoError(t, err)
			require.Equal(t, manager.geometry["GPU-a"], geometry)
			require.Equal(t, []any{"GPU-a"}, decoded[0].CustomInfo[nvidia.MPSV3GPUSetKey])

			// Other modes continue to use the existing registration projection.
			plugin.operatingMode = nvidia.HamiCoreMode
			changed, err = plugin.RegisterInAnnotation()
			require.NoError(t, err)
			require.True(t, changed)
			registered, err := device.UnMarshalNodeDevices(plugin.deviceCache)
			require.NoError(t, err)
			require.Len(t, registered, 1)
			require.Nil(t, registered[0].CustomInfo)
		})
	}
}

func TestRegisterWithdrawsLastLostGPUWithTopology(t *testing.T) {
	t.Setenv("ENABLE_TOPOLOGY_SCORE", "true")
	initFn, shutdown, handle, score := nvmlInit, nvml.Shutdown, nvml.DeviceGetHandleByUUID, calculateGPUScore
	oldClient, oldNode := client.KubeClient, util.NodeName
	t.Cleanup(func() {
		nvmlInit, nvml.Shutdown, nvml.DeviceGetHandleByUUID, calculateGPUScore = initFn, shutdown, handle, score
		client.KubeClient, util.NodeName = oldClient, oldNode
	})
	nvmlInit = func() nvml.Return { return nvml.SUCCESS }
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	nvml.DeviceGetHandleByUUID = fakeT4Handle
	healthyScore := func([]string) (nvidia.ListDeviceScore, bool, error) {
		return nvidia.ListDeviceScore{{UUID: "GPU-0", Score: map[string]int{}}}, false, nil
	}
	calculateGPUScore = healthyScore
	util.NodeName = "gpu-node"
	cs := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: util.NodeName}})
	client.KubeClient = cs
	devices := rm.Devices{"GPU-0": {Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-0", Health: "Healthy"}}}
	p := &NvidiaDevicePlugin{rm: &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices { return devices }}}
	changed, err := p.RegisterInAnnotation()
	require.NoError(t, err)
	require.True(t, changed)
	require.Contains(t, p.deviceCache, "GPU-0")
	inventory, topology := p.deviceCache, p.topologyScoreCache
	checkAnnotations := func(wantInventory, wantTopology string) {
		t.Helper()
		node, err := cs.CoreV1().Nodes().Get(context.Background(), util.NodeName, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, wantInventory, node.Annotations[nvidia.RegisterAnnos])
		require.Equal(t, wantTopology, node.Annotations[nvidia.RegisterGPUPairScore])
	}
	// A timeout is inconclusive even if another device is definitely lost.
	nvml.DeviceGetHandleByUUID = func(id string) (nvml.Device, nvml.Return) {
		if id == "GPU-1" {
			return nil, nvml.ERROR_GPU_IS_LOST
		}
		return nil, nvml.ERROR_TIMEOUT
	}
	for _, mixed := range []bool{false, true} {
		if mixed {
			devices["GPU-1"] = &rm.Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-1"}}
		}
		changed, err = p.RegisterInAnnotation()
		require.Error(t, err)
		require.False(t, changed)
		checkAnnotations(inventory, topology)
	}
	delete(devices, "GPU-1")

	// The resource manager still knows the card, but NVML can no longer open it.
	nvml.DeviceGetHandleByUUID = func(string) (nvml.Device, nvml.Return) { return nil, nvml.ERROR_GPU_IS_LOST }
	lib := &nvmlmock.Interface{
		DeviceGetCountFunc:         func() (int, nvml.Return) { return 1, nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(int) (nvml.Device, nvml.Return) { return nil, nvml.ERROR_GPU_IS_LOST },
	}
	calculateGPUScore = func(ids []string) (nvidia.ListDeviceScore, bool, error) {
		return nvidia.CalculateGPUScoreWithNVML(lib, ids)
	}
	changed, err = p.RegisterInAnnotation()
	node, getErr := cs.CoreV1().Nodes().Get(context.Background(), util.NodeName, metav1.GetOptions{})
	require.NoError(t, getErr)
	cards, decodeErr := (&nvidia.NvidiaGPUDevices{}).GetNodeDevices(*node)
	require.NoError(t, decodeErr)
	require.Empty(t, cards, "stale GPU remains registered after loss: %v", err)
	require.NoError(t, err)
	require.True(t, changed)
	require.JSONEq(t, "[]", node.Annotations[nvidia.RegisterGPUPairScore])
	checkAnnotations("[]", "[]")

	nvml.DeviceGetHandleByUUID, calculateGPUScore = fakeT4Handle, healthyScore
	changed, err = p.RegisterInAnnotation()
	require.NoError(t, err)
	require.True(t, changed)
	checkAnnotations(inventory, topology)

	// A resource manager with all cards filtered out has no discovery errors.
	clear(devices)
	changed, err = p.RegisterInAnnotation()
	require.NoError(t, err)
	require.True(t, changed)
	checkAnnotations("[]", "[]")
}

func TestListAndWatchHealthDuringRegistration(t *testing.T) {
	initFn, shutdown, handle := nvmlInit, nvml.Shutdown, nvml.DeviceGetHandleByUUID
	t.Cleanup(func() {
		nvmlInit, nvml.Shutdown, nvml.DeviceGetHandleByUUID = initFn, shutdown, handle
	})
	nvmlInit = func() nvml.Return { return nvml.SUCCESS }
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	card := &rm.Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-0", Health: "Healthy"}}
	devices := rm.Devices{card.ID: card}
	p := &NvidiaDevicePlugin{
		rm:     &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices { return devices }},
		health: make(chan *rm.Device),
		stop:   make(chan any),
	}
	// End the stream after kubelet receives the unhealthy update.
	stream := &mockListAndWatchServer{sendErrs: []error{nil, fmt.Errorf("stream closed")}}
	done := make(chan error, 1)
	go func() { done <- p.ListAndWatch(&kubeletdevicepluginv1beta1.Empty{}, stream) }()
	// Deliver the event while registration is querying the device.
	nvml.DeviceGetHandleByUUID = func(id string) (nvml.Device, nvml.Return) {
		p.health <- card
		return fakeT4Handle(id)
	}
	_, err := p.getAPIDevices()
	require.NoError(t, <-done)
	require.NoError(t, err)
	require.Len(t, stream.sent, 2)
	for _, d := range stream.sent[1].Devices {
		require.Equal(t, kubeletdevicepluginv1beta1.Unhealthy, d.Health)
	}
	nvml.DeviceGetHandleByUUID = fakeT4Handle
	cards, err := p.getAPIDevices()
	require.NoError(t, err)
	require.Len(t, *cards, 1)
	require.False(t, (*cards)[0].Health)
	require.Equal(t, kubeletdevicepluginv1beta1.Healthy, card.Health, "resource manager inventory must remain immutable")
	require.NoError(t, p.Stop())
	require.Equal(t, kubeletdevicepluginv1beta1.Healthy, p.Devices()[card.ID].Health)
}

func TestHealthSnapshotsDoNotAliasInventory(t *testing.T) {
	for _, id := range []string{"GPU-0", "MIG-0"} {
		t.Run(id, func(t *testing.T) {
			card := &rm.Device{Device: kubeletdevicepluginv1beta1.Device{ID: id, Health: "Healthy"}}
			p := &NvidiaDevicePlugin{rm: &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices {
				return rm.Devices{id: card}
			}}}
			p.Devices()[id].Health = "Unhealthy"
			require.Equal(t, "Healthy", card.Health)
			// An unhealthy MPS manager overrides the kubelet response only.
			p.mpsV3 = &mpsV3Manager{}
			reported := p.apiDevices()
			require.NotEmpty(t, reported)
			require.Equal(t, "Unhealthy", reported[0].Health)
			require.Equal(t, "Healthy", card.Health)
		})
	}
}

// A failure reported after the inventory was copied counts in the same scan.
func TestGetAPIDevicesSeesFailureDuringScan(t *testing.T) {
	initFn, shutdown, handle := nvmlInit, nvml.Shutdown, nvml.DeviceGetHandleByUUID
	t.Cleanup(func() {
		nvmlInit, nvml.Shutdown, nvml.DeviceGetHandleByUUID = initFn, shutdown, handle
	})
	p := &NvidiaDevicePlugin{rm: &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices {
		return rm.Devices{"GPU-0": &rm.Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-0", Health: "Healthy"}}}
	}}}
	nvmlInit = func() nvml.Return {
		p.unhealthy.Store("GPU-0", struct{}{})
		return nvml.SUCCESS
	}
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	nvml.DeviceGetHandleByUUID = fakeT4Handle
	cards, err := p.getAPIDevices()
	require.NoError(t, err)
	require.Len(t, *cards, 1)
	require.False(t, (*cards)[0].Health)
}

// Allocate checks a pod against the profiles last offered to the scheduler, so
// a scan that ends early must not replace them.
func TestFailedScanKeepsRegisteredMigProfiles(t *testing.T) {
	var next nvml.Return
	lib := &nvmlmock.Interface{
		ExtensionsFunc: func() nvml.ExtendedInterface {
			return &nvmlmock.ExtendedInterface{LookupSymbolFunc: func(string) error { return fmt.Errorf("undefined symbol") }}
		},
		DeviceGetHandleByUUIDFunc: func(id string) (nvml.Device, nvml.Return) {
			if id == "GPU-1" {
				return nil, next
			}
			handle, ret := fakeT4Handle(id)
			card := handle.(*nvmlmock.Device)
			card.GetNameFunc = func() (string, nvml.Return) { return "NVIDIA A100-SXM4-40GB", nvml.SUCCESS }
			card.GetGpuInstanceProfileInfoFunc = func(int) (nvml.GpuInstanceProfileInfo, nvml.Return) {
				return nvml.GpuInstanceProfileInfo{MemorySizeMB: 4864, InstanceCount: 7}, nvml.SUCCESS
			}
			card.GetGpuInstancePossiblePlacementsFunc = func(*nvml.GpuInstanceProfileInfo) ([]nvml.GpuInstancePlacement, nvml.Return) {
				return nil, nvml.SUCCESS
			}
			card.GetGpuInstancesFunc = func(*nvml.GpuInstanceProfileInfo) ([]nvml.GpuInstance, nvml.Return) {
				return nil, nvml.SUCCESS
			}
			return card, ret
		},
	}
	devices := rm.Devices{}
	for _, id := range []string{"GPU-0", "GPU-1"} {
		devices[id] = &rm.Device{Device: kubeletdevicepluginv1beta1.Device{ID: id, Health: "Healthy"}}
	}
	manager := newMigInstanceManager(lib)
	manager.initialized = true
	p := &NvidiaDevicePlugin{
		operatingMode:   nvidia.MigMode,
		migMgr:          manager,
		rm:              &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices { return devices }},
		schedulerConfig: nvidia.NvidiaConfig{MigProfileAllowlist: []device.AllowedMigProfiles{{Models: []string{"A100-SXM4-40GB"}, Profiles: []string{"1g.5gb"}}}},
	}
	p.rememberMigCard("GPU-0", 8192, []device.MigProfile{{Name: "2g.10gb"}})

	next = nvml.ERROR_TIMEOUT
	for range 20 { // the scan order of the cards is random
		_, err := p.getAPIDevices()
		require.Error(t, err)
		_, found, _ := p.registeredMigProfile("GPU-0", "2g.10gb")
		require.True(t, found, "a failed scan replaced the offered profiles")
	}
	next = nvml.ERROR_GPU_IS_LOST
	_, err := p.getAPIDevices()
	require.NoError(t, err)
	_, found, _ := p.registeredMigProfile("GPU-0", "1g.5gb")
	require.True(t, found, "a complete scan must replace the offered profiles")
}
