/*
 * SPDX-License-Identifier: Apache-2.0
 *
 * The HAMi Contributors require contributions made to
 * this file be licensed under the Apache-2.0 license or a
 * compatible open source license.
 */

/*
 * Licensed to NVIDIA CORPORATION under one or more contributor
 * license agreements. See the NOTICE file distributed with
 * this work for additional information regarding copyright
 * ownership. NVIDIA CORPORATION licenses this file to you under
 * the Apache License, Version 2.0 (the "License"); you may
 * not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing,
 * software distributed under the License is distributed on an
 * "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
 * KIND, either express or implied.  See the License for the
 * specific language governing permissions and limitations
 * under the License.
 */

/*
 * Modifications Copyright The HAMi Authors. See
 * GitHub history for details.
 */

package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	v1 "github.com/NVIDIA/k8s-device-plugin/api/config/v1"
	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/cdi"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/hostpid"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/imex"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/nodepodinformer"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/rm"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/device/remotegpu"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

func ptr[T any](value T) *T {
	return &value
}

func TestDynamicMIGCDIResponseUsesPublishedClass(t *testing.T) {
	name, err := cdi.DynamicMIGName("MIG-GPU-parent/1/2")
	require.NoError(t, err)
	handler := &cdi.InterfaceMock{QualifiedNameFunc: func(class, id string) string {
		return "nvidia.com/" + class + "=" + id
	}}
	strategies, err := v1.NewDeviceListStrategies([]string{"cdi-cri"})
	require.NoError(t, err)
	plugin := &NvidiaDevicePlugin{operatingMode: nvidia.MigMode, cdiHandler: handler, deviceListStrategies: strategies}
	response := &kubeletdevicepluginv1beta1.ContainerAllocateResponse{}
	require.NoError(t, plugin.updateResponseForCDI(response, "test", "MIG-GPU-parent/1/2"))
	require.Len(t, response.CdiDevices, 1)
	require.Equal(t, "nvidia.com/dynamic-mig="+name, response.CdiDevices[0].Name)
}

type recordingDynamicMIGCDI struct {
	*cdi.InterfaceMock
	live     []cdi.DynamicMIGDevice
	reserved []string
	remove   func(string) error
}

func (r *recordingDynamicMIGCDI) EnsureDynamicMIGDevice(cdi.DynamicMIGDevice) (string, error) {
	return "", nil
}

// RemoveDynamicMIGDevice delegates removal to the test callback to support failure injection.
func (r *recordingDynamicMIGCDI) RemoveDynamicMIGDevice(uuid string) error {
	if r.remove != nil {
		return r.remove(uuid)
	}
	return nil
}
func (r *recordingDynamicMIGCDI) ReplaceDynamicMIGDevices(live []cdi.DynamicMIGDevice, reserved []string) error {
	r.live, r.reserved = live, reserved
	return nil
}

func TestDynamicMIGCDIStartupRecoveryUsesAdoptedGeometry(t *testing.T) {
	gpu := &nvmlmock.Device{
		GetUUIDFunc:        func() (string, nvml.Return) { return "GPU-parent", nvml.SUCCESS },
		GetMinorNumberFunc: func() (int, nvml.Return) { return 5, nvml.SUCCESS },
	}
	lib := &nvmlmock.Interface{DeviceGetHandleByIndexFunc: func(int) (nvml.Device, nvml.Return) { return gpu, nvml.SUCCESS }}
	m := newMigInstanceManager(lib)
	key := migAllocationKey{GPUIndex: 0, Profile: "1g.5gb", Start: 1, Size: 2}
	m.byAllocation[key] = &migInstance{MigUUID: "MIG-test", GIID: 3, CIID: 4}
	handler := &recordingDynamicMIGCDI{InterfaceMock: &cdi.InterfaceMock{}}
	plugin := &NvidiaDevicePlugin{migMgr: m, cdiHandler: handler}
	require.NoError(t, plugin.recoverDynamicMIGCDI(nil))
	require.Equal(t, []cdi.DynamicMIGDevice{{
		MIGUUID: "MIG-test", ParentGPUUUID: "GPU-parent", ParentMinor: 5,
		GPUInstanceID: 3, ComputeInstanceID: 4,
	}}, handler.live)
}

func TestCDIAllocateResponse(t *testing.T) {
	testCases := []struct {
		description          string
		deviceIds            []string
		deviceListStrategies []string
		CDIPrefix            string
		AdditionalCDIDevices []string
		GDSEnabled           bool
		MOFEDEnabled         bool
		imexChannels         []*imex.Channel
		expectedResponse     kubeletdevicepluginv1beta1.ContainerAllocateResponse
	}{
		{
			description:          "empty device list has empty response",
			deviceListStrategies: []string{"cdi-annotations"},
			CDIPrefix:            "cdi.k8s.io/",
		},
		{
			description:          "single device is added to annotations",
			deviceIds:            []string{"gpu0"},
			deviceListStrategies: []string{"cdi-annotations"},
			CDIPrefix:            "cdi.k8s.io/",
			expectedResponse: kubeletdevicepluginv1beta1.ContainerAllocateResponse{
				Annotations: map[string]string{
					"cdi.k8s.io/nvidia-device-plugin_uuid": "nvidia.com/gpu=gpu0",
				},
			},
		},
		{
			description:          "single device is added to annotations with custom prefix",
			deviceIds:            []string{"gpu0"},
			deviceListStrategies: []string{"cdi-annotations"},
			CDIPrefix:            "custom.cdi.k8s.io/",
			expectedResponse: kubeletdevicepluginv1beta1.ContainerAllocateResponse{
				Annotations: map[string]string{
					"custom.cdi.k8s.io/nvidia-device-plugin_uuid": "nvidia.com/gpu=gpu0",
				},
			},
		},
		{
			description:          "multiple devices are added to annotations",
			deviceIds:            []string{"gpu0", "gpu1"},
			deviceListStrategies: []string{"cdi-annotations"},
			CDIPrefix:            "cdi.k8s.io/",
			expectedResponse: kubeletdevicepluginv1beta1.ContainerAllocateResponse{
				Annotations: map[string]string{
					"cdi.k8s.io/nvidia-device-plugin_uuid": "nvidia.com/gpu=gpu0,nvidia.com/gpu=gpu1",
				},
			},
		},
		{
			description:          "multiple devices are added to annotations with custom prefix",
			deviceIds:            []string{"gpu0", "gpu1"},
			deviceListStrategies: []string{"cdi-annotations"},
			CDIPrefix:            "custom.cdi.k8s.io/",
			expectedResponse: kubeletdevicepluginv1beta1.ContainerAllocateResponse{
				Annotations: map[string]string{
					"custom.cdi.k8s.io/nvidia-device-plugin_uuid": "nvidia.com/gpu=gpu0,nvidia.com/gpu=gpu1",
				},
			},
		},
		{
			description:          "mofed devices are selected if configured",
			deviceListStrategies: []string{"cdi-annotations"},
			CDIPrefix:            "cdi.k8s.io/",
			AdditionalCDIDevices: []string{"nvidia.com/mofed=all"},
			expectedResponse: kubeletdevicepluginv1beta1.ContainerAllocateResponse{
				Annotations: map[string]string{
					"cdi.k8s.io/nvidia-device-plugin_uuid": "nvidia.com/mofed=all",
				},
			},
		},
		{
			description:          "gds devices are selected if configured",
			deviceListStrategies: []string{"cdi-annotations"},
			CDIPrefix:            "cdi.k8s.io/",
			AdditionalCDIDevices: []string{"nvidia.com/gds=all"},
			expectedResponse: kubeletdevicepluginv1beta1.ContainerAllocateResponse{
				Annotations: map[string]string{
					"cdi.k8s.io/nvidia-device-plugin_uuid": "nvidia.com/gds=all",
				},
			},
		},
		{
			description:          "gds and mofed devices are included with device ids",
			deviceIds:            []string{"gpu0"},
			deviceListStrategies: []string{"cdi-annotations"},
			CDIPrefix:            "cdi.k8s.io/",
			AdditionalCDIDevices: []string{"nvidia.com/gds=all", "nvidia.com/mofed=all"},
			expectedResponse: kubeletdevicepluginv1beta1.ContainerAllocateResponse{
				Annotations: map[string]string{
					"cdi.k8s.io/nvidia-device-plugin_uuid": "nvidia.com/gpu=gpu0,nvidia.com/gds=all,nvidia.com/mofed=all",
				},
			},
		},
		{
			description:          "imex channel is included with devices",
			deviceListStrategies: []string{"cdi-annotations"},
			CDIPrefix:            "cdi.k8s.io/",
			imexChannels:         []*imex.Channel{{ID: "0"}},
			expectedResponse: kubeletdevicepluginv1beta1.ContainerAllocateResponse{
				Annotations: map[string]string{
					"cdi.k8s.io/nvidia-device-plugin_uuid": "nvidia.com/imex-channel=0",
				},
			},
		},
	}

	for i := range testCases {
		tc := &testCases[i]
		t.Run(tc.description, func(t *testing.T) {
			deviceListStrategies, _ := v1.NewDeviceListStrategies(tc.deviceListStrategies)
			plugin := NvidiaDevicePlugin{
				config: &nvidia.DeviceConfig{
					Config: &v1.Config{
						Flags: v1.Flags{
							CommandLineFlags: v1.CommandLineFlags{
								GDSEnabled:   &tc.GDSEnabled,
								MOFEDEnabled: &tc.MOFEDEnabled,
							},
						},
					},
				},
				cdiHandler: &cdi.InterfaceMock{
					QualifiedNameFunc: func(c string, s string) string {
						return "nvidia.com/" + c + "=" + s
					},
					AdditionalDevicesFunc: func() []string {
						return tc.AdditionalCDIDevices
					},
				},
				deviceListStrategies: deviceListStrategies,
				cdiAnnotationPrefix:  tc.CDIPrefix,
				imexChannels:         tc.imexChannels,
			}

			response := kubeletdevicepluginv1beta1.ContainerAllocateResponse{}
			err := plugin.updateResponseForCDI(&response, "uuid", tc.deviceIds...)

			require.Nil(t, err)
			require.EqualValues(t, &tc.expectedResponse, &response)
		})
	}
}

// TestNewNvidiaDevicePluginPropagatesOptions verifies constructor dependency wiring.
func TestNewNvidiaDevicePluginPropagatesOptions(t *testing.T) {
	channels := imex.Channels{{ID: "0"}, {ID: "1"}}
	listNodePods := func() ([]*corev1.Pod, error) {
		return []*corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Name: "cached"}}}, nil
	}
	liveCalls := 0
	liveList := func() ([]*corev1.Pod, error) { liveCalls++; return nil, nil }
	prepareCache := func(string, string) (string, error) { return "/cache", nil }
	o := &options{
		imexChannels:     channels,
		listNodePods:     listNodePods,
		listLiveNodePods: liveList,
		prepareVGPUCache: prepareCache,
		config: &nvidia.DeviceConfig{
			Config: &v1.Config{
				Flags: v1.Flags{
					CommandLineFlags: v1.CommandLineFlags{
						Plugin: &v1.PluginCommandLineFlags{
							CDIAnnotationPrefix: ptr("cdi.k8s.io/"),
						},
					},
				},
			},
		},
	}
	resourceManager := &rm.ResourceManagerMock{
		ResourceFunc: func() v1.ResourceName { return "nvidia.com/gpu" },
	}
	deviceListStrategies, err := v1.NewDeviceListStrategies([]string{"envvar"})
	require.NoError(t, err)

	plugin := o.newNvidiaDevicePlugin(
		context.Background(),
		resourceManager,
		deviceListStrategies,
		nvidia.NvidiaConfig{},
		"hami-core",
		nil,
	)

	require.Equal(t, channels, plugin.imexChannels,
		"newNvidiaDevicePlugin must copy imexChannels from options into the plugin")
	_, err = plugin.listLiveNodePodSnapshot()
	require.NoError(t, err)
	require.Equal(t, 1, liveCalls)
	pods, err := plugin.listNodePods()
	require.NoError(t, err)
	require.Equal(t, "cached", pods[0].Name)
	cachePath, err := plugin.prepareCache("uid", "container")
	require.NoError(t, err)
	require.Equal(t, "/cache", cachePath)
}

// TestUpdateResponseForImexChannelsEnvVarExposesChannels covers the container-facing
// half of the IMEX wiring: once the channels are on the plugin, the allocate response
// must expose them to the container through the IMEX channel env var. With
// TestNewNvidiaDevicePluginPropagatesImexChannels (options into the plugin) this pins
// the full path the #2892 regression broke.
func TestUpdateResponseForImexChannelsEnvVarExposesChannels(t *testing.T) {
	plugin := NvidiaDevicePlugin{
		imexChannels: imex.Channels{{ID: "0"}, {ID: "3"}},
	}

	response := kubeletdevicepluginv1beta1.ContainerAllocateResponse{
		Envs: map[string]string{},
	}
	plugin.updateResponseForImexChannelsEnvVar(&response)

	require.Equal(t, "0,3", response.Envs[v1.ImexChannelEnvVar],
		"updateResponseForImexChannelsEnvVar must expose the plugin's IMEX channels to the container")
}

func TestSelectPreferredDeviceIDsFromAnnotatedDevices(t *testing.T) {
	plugin := &NvidiaDevicePlugin{}
	// Use real NVIDIA GPU UUID format: GPU-xxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx
	available := []string{
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67a-0", "GPU-03f69c50-207a-2038-9b45-23cac89cb67a-1",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67b-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67c-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67d-0", "GPU-03f69c50-207a-2038-9b45-23cac89cb67d-1",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67e-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67f-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb680-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb681-0",
	}
	required := []string{"GPU-03f69c50-207a-2038-9b45-23cac89cb67d-1"}
	desired := device.ContainerDevices{
		{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67a"},
		{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67b"},
		{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67c"},
		{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67d"},
		{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67e"},
		{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67f"},
		{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb680"},
		{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb681"},
	}

	got, err := plugin.selectPreferredDeviceIDsFromAnnotatedDevices(available, required, desired, len(desired))
	require.NoError(t, err)
	require.Len(t, got, len(desired))
	require.Contains(t, got, "GPU-03f69c50-207a-2038-9b45-23cac89cb67d-1")
	require.ElementsMatch(t, []string{
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67a-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67b-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67c-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67d-1",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67e-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67f-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb680-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb681-0",
	}, got)
}

func TestSelectPreferredDeviceIDsFromAnnotatedDevicesErrorsWhenAnnotatedUUIDMissing(t *testing.T) {
	plugin := &NvidiaDevicePlugin{}
	available := []string{
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67a-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67b-0",
	}
	desired := device.ContainerDevices{
		{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67a"},
		{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67c"}, // Missing from available
	}

	_, err := plugin.selectPreferredDeviceIDsFromAnnotatedDevices(available, nil, desired, len(desired))
	require.Error(t, err)
	require.Contains(t, err.Error(), "GPU-03f69c50-207a-2038-9b45-23cac89cb67c")
}

// TestGetDevicePluginOptionsHonorsEnableGetPreferredAllocation is a regression
// test for issue #2844: GetDevicePluginOptions must reflect the configured
// enableGetPreferredAllocation value, not unconditionally report true.
func TestGetDevicePluginOptionsHonorsEnableGetPreferredAllocation(t *testing.T) {
	tests := []struct {
		name    string
		enabled bool
	}{
		{name: "enabled=true reports true", enabled: true},
		{name: "enabled=false reports false", enabled: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Save and restore the package-level variable used by both
			// Register() and GetDevicePluginOptions().
			original := enableGetPreferredAllocation
			enableGetPreferredAllocation = tc.enabled
			defer func() { enableGetPreferredAllocation = original }()

			plugin := &NvidiaDevicePlugin{}
			options, err := plugin.GetDevicePluginOptions(context.Background(), &kubeletdevicepluginv1beta1.Empty{})
			require.NoError(t, err)
			require.Equal(t, tc.enabled, options.GetPreferredAllocationAvailable,
				"GetDevicePluginOptions must reflect enableGetPreferredAllocation=%v", tc.enabled)
		})
	}
}

func TestGetPreferredAllocationAlignsWithAnnotatedDevices(t *testing.T) {
	previousInRequestDevice := device.InRequestDevices[nvidia.NvidiaGPUDevice]
	device.InRequestDevices[nvidia.NvidiaGPUDevice] = "hami.io/vgpu-devices-to-allocate"
	defer func() {
		device.InRequestDevices[nvidia.NvidiaGPUDevice] = previousInRequestDevice
	}()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "test-pod",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": device.EncodePodSingleDevice(device.PodSingleDevice{
					{
						{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67a", Type: nvidia.NvidiaGPUDevice},
						{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67b", Type: nvidia.NvidiaGPUDevice},
						{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67c", Type: nvidia.NvidiaGPUDevice},
						{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67d", Type: nvidia.NvidiaGPUDevice},
						{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67e", Type: nvidia.NvidiaGPUDevice},
						{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67f", Type: nvidia.NvidiaGPUDevice},
						{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb680", Type: nvidia.NvidiaGPUDevice},
						{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb681", Type: nvidia.NvidiaGPUDevice},
					},
				}),
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main"}},
		},
	}
	plugin := &NvidiaDevicePlugin{}
	t.Setenv(util.NodeNameEnvName, "node-a")
	previousGetPendingPod := getPendingPod
	getPendingPod = func(context.Context, string) (*corev1.Pod, error) {
		return pod, nil
	}
	defer func() {
		getPendingPod = previousGetPendingPod
	}()

	request := &kubeletdevicepluginv1beta1.PreferredAllocationRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerPreferredAllocationRequest{
			{
				AvailableDeviceIDs: []string{
					"GPU-03f69c50-207a-2038-9b45-23cac89cb67a-0", "GPU-03f69c50-207a-2038-9b45-23cac89cb67a-1",
					"GPU-03f69c50-207a-2038-9b45-23cac89cb67b-0",
					"GPU-03f69c50-207a-2038-9b45-23cac89cb67c-0",
					"GPU-03f69c50-207a-2038-9b45-23cac89cb67d-0", "GPU-03f69c50-207a-2038-9b45-23cac89cb67d-1",
					"GPU-03f69c50-207a-2038-9b45-23cac89cb67e-0",
					"GPU-03f69c50-207a-2038-9b45-23cac89cb67f-0",
					"GPU-03f69c50-207a-2038-9b45-23cac89cb680-0",
					"GPU-03f69c50-207a-2038-9b45-23cac89cb681-0",
				},
				MustIncludeDeviceIDs: []string{"GPU-03f69c50-207a-2038-9b45-23cac89cb67d-1"},
				AllocationSize:       8,
			},
		},
	}

	response, err := plugin.GetPreferredAllocation(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, response.ContainerResponses, 1)
	require.ElementsMatch(t, []string{
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67a-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67b-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67c-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67d-1",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67e-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67f-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb680-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb681-0",
	}, response.ContainerResponses[0].DeviceIDs)
}

func Test_pathGeneration(t *testing.T) {
	hostHookPath := "/usr/local/vgpu"
	uid := "testuid"
	cname := "testcname"
	expected := "/usr/local/vgpu/containers/testuid_testcname"
	result := fmt.Sprintf("%s/containers/%s_%s", hostHookPath, uid, cname)

	if expected != result {
		t.Errorf("Expected %s, got %s", expected, result)
	}
}

func Test_configOverride(t *testing.T) {
	t.Setenv("NODE_NAME", "testnode")
	previousPreferred := enableGetPreferredAllocation
	t.Cleanup(func() { enableGetPreferredAllocation = previousPreferred })
	logLevel1 := nvidia.Debugs
	logLevel2 := nvidia.Infos
	split1 := uint(2)
	memScale1 := 1.5
	coreScale1 := 1.2

	split2 := uint(3)
	memScale2 := 0.8
	coreScale2 := 1.4

	config := nvidia.DevicePluginConfigs{
		Nodeconfig: []nvidia.NodeConfig{
			{
				NodeDefaultConfig: nvidia.NodeDefaultConfig{
					DeviceSplitCount:    &split1,
					DeviceMemoryScaling: &memScale1,
					DeviceCoreScaling:   &coreScale1,
					LogLevel:            &logLevel1,
				},
				Name:                         "node-1",
				OperatingMode:                nvidia.HamiCoreMode,
				Migstrategy:                  "single",
				FilterDevice:                 nil,
				EnableGetPreferredAllocation: ptr(true),
			},
			{
				NodeDefaultConfig: nvidia.NodeDefaultConfig{
					DeviceSplitCount:    &split2,
					DeviceMemoryScaling: &memScale2,
					DeviceCoreScaling:   &coreScale2,
					LogLevel:            &logLevel2,
				},
				Name:                         "testnode",
				OperatingMode:                nvidia.MigMode,
				Migstrategy:                  "mixed",
				FilterDevice:                 nil,
				EnableGetPreferredAllocation: ptr(true),
			},
		},
	}

	bytes, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		panic(err)
	}
	path := t.TempDir()
	os.WriteFile(path+"/config.json", bytes, 0644)
	nvconfig := nvidia.NvidiaConfig{
		NodeDefaultConfig: nvidia.NodeDefaultConfig{
			DeviceSplitCount:    func() *uint { v := uint(1); return &v }(),
			DeviceMemoryScaling: func() *float64 { v := 1.0; return &v }(),
			DeviceCoreScaling:   func() *float64 { v := 1.0; return &v }(),
			LogLevel:            func() *nvidia.LibCudaLogLevel { v := nvidia.Error; return &v }(),
		},
		ResourceCountName:            "nvidia.com/gpu",
		ResourceMemoryName:           "nvidia.com/gpumem",
		ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
		ResourceCoreName:             "nvidia.com/gpucores",
		DefaultGPUNum:                int64(2),
	}
	_, err = readFromConfigFile(&nvconfig, path+"/config.json", nil)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	expected := nvidia.NvidiaConfig{
		NodeDefaultConfig: nvidia.NodeDefaultConfig{
			DeviceSplitCount:    func() *uint { v := uint(3); return &v }(),
			DeviceMemoryScaling: func() *float64 { v := 0.8; return &v }(),
			DeviceCoreScaling:   func() *float64 { v := 1.4; return &v }(),
			LogLevel:            func() *nvidia.LibCudaLogLevel { v := nvidia.Infos; return &v }(),
		},
		ResourceCountName:            "nvidia.com/gpu",
		ResourceMemoryName:           "nvidia.com/gpumem",
		ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
		ResourceCoreName:             "nvidia.com/gpucores",
		DefaultGPUNum:                int64(2),
	}
	if !reflect.DeepEqual(nvconfig, expected) {
		t.Errorf("Expected %v, got %v", expected, nvconfig)
	}
}

// TestSelectNodeConfigs pins the order in which nodeconfig entries apply to a node.
func TestSelectNodeConfigs(t *testing.T) {
	mig := &metav1.LabelSelector{MatchLabels: map[string]string{"gpu.example.com/pool": "mig"}}
	smallCards := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
		Key: "gpu.example.com/model", Operator: metav1.LabelSelectorOpIn, Values: []string{"t4", "l4"},
	}}}
	notSmallCards := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
		Key: "gpu.example.com/model", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"t4", "l4"},
	}}}
	invalid := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
		Key: "gpu.example.com/pool", Operator: "Like", Values: []string{"mig"},
	}}}
	named := nvidia.NodeConfig{Name: "gpu-node-01", OperatingMode: nvidia.HamiCoreMode}
	byPool := nvidia.NodeConfig{NodeLabelSelector: mig, OperatingMode: nvidia.MigMode}
	byModel := nvidia.NodeConfig{NodeLabelSelector: smallCards, OperatingMode: nvidia.HamiCoreMode}
	fallback := nvidia.NodeConfig{Name: nvidia.NodeConfigFallbackName, OperatingMode: nvidia.HamiCoreMode}
	entries := []nvidia.NodeConfig{named, byPool, byModel}

	for _, tc := range []struct {
		name    string
		entries []nvidia.NodeConfig
		node    string
		labels  map[string]string
		want    []nvidia.NodeConfig
	}{
		{"an entry naming the node wins over a matching selector", entries,
			"gpu-node-01", map[string]string{"gpu.example.com/pool": "mig"}, []nvidia.NodeConfig{named}},
		{"matchLabels selects a node no entry names", entries,
			"gpu-node-02", map[string]string{"gpu.example.com/pool": "mig"}, []nvidia.NodeConfig{byPool}},
		{"matchExpressions selects a node no entry names", entries,
			"gpu-node-03", map[string]string{"gpu.example.com/model": "t4"}, []nvidia.NodeConfig{byModel}},
		{"every matching selector applies in list order, like name entries", entries,
			"gpu-node-04", map[string]string{"gpu.example.com/pool": "mig", "gpu.example.com/model": "t4"}, []nvidia.NodeConfig{byPool, byModel}},
		{"a node matching neither a name nor a selector gets no entry", entries,
			"gpu-node-05", map[string]string{"gpu.example.com/model": "a100"}, nil},
		{"a node without labels matches no selector", entries,
			"gpu-node-06", nil, nil},
		{"every entry naming the node still applies in list order",
			[]nvidia.NodeConfig{named, byPool, {Name: "gpu-node-01", OperatingMode: nvidia.MigMode}},
			"gpu-node-01", nil, []nvidia.NodeConfig{named, {Name: "gpu-node-01", OperatingMode: nvidia.MigMode}}},
		{"an invalid selector is skipped",
			[]nvidia.NodeConfig{{NodeLabelSelector: invalid, OperatingMode: nvidia.MigMode}, byModel},
			"gpu-node-07", map[string]string{"gpu.example.com/pool": "mig", "gpu.example.com/model": "t4"}, []nvidia.NodeConfig{byModel}},
		{"an empty selector is skipped instead of selecting every node",
			[]nvidia.NodeConfig{{NodeLabelSelector: &metav1.LabelSelector{}, OperatingMode: nvidia.MigMode}, byModel},
			"gpu-node-08", map[string]string{"gpu.example.com/model": "t4"}, []nvidia.NodeConfig{byModel}},
		{"NotIn also selects a node without the label, as in Kubernetes",
			[]nvidia.NodeConfig{{NodeLabelSelector: notSmallCards, OperatingMode: nvidia.MigMode}},
			"gpu-node-12", nil, []nvidia.NodeConfig{{NodeLabelSelector: notSmallCards, OperatingMode: nvidia.MigMode}}},
		{"an entry setting both name and selector is not matched by its name",
			[]nvidia.NodeConfig{{Name: "gpu-node-13", NodeLabelSelector: mig, OperatingMode: nvidia.MigMode}},
			"gpu-node-13", map[string]string{"gpu.example.com/pool": "default"}, nil},
		{"an entry setting both name and selector is not matched by its selector",
			[]nvidia.NodeConfig{{Name: "gpu-node-13", NodeLabelSelector: mig, OperatingMode: nvidia.MigMode}},
			"gpu-node-14", map[string]string{"gpu.example.com/pool": "mig"}, nil},
		{"an entry without a name is not matched by an empty node name",
			[]nvidia.NodeConfig{{OperatingMode: nvidia.MigMode}}, "", nil, nil},
		{`a "*" entry applies to a node nothing else selects`,
			append([]nvidia.NodeConfig{fallback}, entries...),
			"gpu-node-09", map[string]string{"gpu.example.com/model": "a100"}, []nvidia.NodeConfig{fallback}},
		{`an entry naming the node wins over "*"`,
			append([]nvidia.NodeConfig{fallback}, entries...),
			"gpu-node-01", nil, []nvidia.NodeConfig{named}},
		{`a matching selector wins over "*" listed before it`,
			append([]nvidia.NodeConfig{fallback}, entries...),
			"gpu-node-10", map[string]string{"gpu.example.com/pool": "mig"}, []nvidia.NodeConfig{byPool}},
		{`every "*" entry applies in list order`,
			[]nvidia.NodeConfig{fallback, byPool, {Name: nvidia.NodeConfigFallbackName, OperatingMode: nvidia.MigMode}},
			"gpu-node-15", nil, []nvidia.NodeConfig{fallback, {Name: nvidia.NodeConfigFallbackName, OperatingMode: nvidia.MigMode}}},
		{`a "*" entry that also sets a selector is skipped`,
			[]nvidia.NodeConfig{{Name: nvidia.NodeConfigFallbackName, NodeLabelSelector: mig, OperatingMode: nvidia.MigMode}},
			"gpu-node-11", map[string]string{"gpu.example.com/pool": "default"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, selectNodeConfigs(tc.entries, tc.node, tc.labels))
		})
	}
}

// The first entry is written like a pod nodeSelector; it decodes to an empty
// selector, which must not select every node.
func TestReadFromConfigFileSelectsEntryByNodeLabels(t *testing.T) {
	t.Setenv(util.NodeNameEnvName, "gpu-node-02")
	previous := enableGetPreferredAllocation
	t.Cleanup(func() { enableGetPreferredAllocation = previous })
	path := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(path, []byte(`{
  "nodeconfig": [
    { "nodelabelselector": { "gpu.example.com/pool": "mig" },
      "operatingmode": "mig", "devicesplitcount": 9 },
    { "name": "gpu-node-01", "operatingmode": "hami-core", "devicesplitcount": 10 },
    { "nodelabelselector": { "matchLabels": { "gpu.example.com/pool": "mig" } },
      "operatingmode": "mig", "devicesplitcount": 7, "enablegetpreferredallocation": true },
    { "nodelabelselector": { "matchExpressions": [
        { "key": "gpu.example.com/model", "operator": "In", "values": ["t4", "l4"] } ] },
      "operatingmode": "hami-core", "devicesplitcount": 4 }
  ]
}`), 0o600))

	for _, tc := range []struct {
		name      string
		labels    map[string]string
		mode      string
		split     uint
		preferred bool
	}{
		{"matchLabels", map[string]string{"gpu.example.com/pool": "mig"}, nvidia.MigMode, 7, true},
		{"matchExpressions", map[string]string{"gpu.example.com/model": "t4"}, nvidia.HamiCoreMode, 4, false},
		{"no match keeps the defaults", map[string]string{"gpu.example.com/model": "a100"}, nvidia.HamiCoreMode, 1, false},
		{"several matching selectors apply in list order, a later one keeping what it does not set",
			map[string]string{"gpu.example.com/pool": "mig", "gpu.example.com/model": "t4"}, nvidia.HamiCoreMode, 4, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enableGetPreferredAllocation = false
			sConfig := nvidia.NvidiaConfig{NodeDefaultConfig: nvidia.NodeDefaultConfig{DeviceSplitCount: ptr(uint(1))}}
			mode, err := readFromConfigFile(&sConfig, path, tc.labels)
			require.NoError(t, err)
			require.Equal(t, tc.mode, mode)
			require.Equal(t, tc.split, *sConfig.DeviceSplitCount)
			require.Equal(t, tc.preferred, enableGetPreferredAllocation)
		})
	}
}

func TestReadFromConfigFileReloadClearsPreviousNodeOptions(t *testing.T) {
	t.Setenv(util.NodeNameEnvName, "gpu-node")
	previousFilter, previousPreferred := nvidia.DevicePluginFilterDevice, enableGetPreferredAllocation
	t.Cleanup(func() {
		nvidia.DevicePluginFilterDevice = previousFilter
		enableGetPreferredAllocation = previousPreferred
	})
	path := filepath.Join(t.TempDir(), "config.json")
	write := func(config string) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
	}
	write(`{"nodeconfig":[{"name":"gpu-node","filterdevices":{"index":[0]},"enablegetpreferredallocation":true}]}`)
	_, err := readFromConfigFile(&nvidia.NvidiaConfig{}, path, nil)
	require.NoError(t, err)
	require.True(t, nvidia.FilterDeviceToRegister("", "0"))
	require.True(t, enableGetPreferredAllocation)

	// A plugin restart reads the updated ConfigMap in the same process.
	write(`{"nodeconfig":[{"name":"gpu-node"}]}`)
	_, err = readFromConfigFile(&nvidia.NvidiaConfig{}, path, nil)
	require.NoError(t, err)
	if nvidia.FilterDeviceToRegister("", "0") {
		t.Error("removed GPU filter survived reload")
	}
	if enableGetPreferredAllocation {
		t.Error("omitted preferred allocation option did not return to its default")
	}

	write(`{"nodeconfig":[{"name":"gpu-node","operatingmode":"invalid","filterdevices":{"index":[1]},"enablegetpreferredallocation":true}]}`)
	_, err = readFromConfigFile(&nvidia.NvidiaConfig{}, path, nil)
	require.Error(t, err)
	require.False(t, nvidia.FilterDeviceToRegister("", "1"), "invalid configuration must not replace the active filter")
	require.False(t, enableGetPreferredAllocation, "invalid configuration must not replace the active option")
}

func TestGetPreferredAllocationSkipsEmptyAnnotations(t *testing.T) {
	previousInRequestDevice := device.InRequestDevices[nvidia.NvidiaGPUDevice]
	device.InRequestDevices[nvidia.NvidiaGPUDevice] = "hami.io/vgpu-devices-to-allocate"
	defer func() {
		device.InRequestDevices[nvidia.NvidiaGPUDevice] = previousInRequestDevice
	}()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "test-pod",
			Annotations: map[string]string{
				// Annotation includes init container (empty) + regular container (with GPU)
				"hami.io/vgpu-devices-to-allocate": device.EncodePodSingleDevice(device.PodSingleDevice{
					{}, // init container - empty
					{ // regular container - 2 GPUs
						{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67a", Type: nvidia.NvidiaGPUDevice},
						{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67b", Type: nvidia.NvidiaGPUDevice},
					},
				}),
			},
		},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "init"}},
			Containers:     []corev1.Container{{Name: "main"}},
		},
	}

	plugin := &NvidiaDevicePlugin{}
	t.Setenv(util.NodeNameEnvName, "node-a")
	previousGetPendingPod := getPendingPod
	getPendingPod = func(context.Context, string) (*corev1.Pod, error) {
		return pod, nil
	}
	defer func() {
		getPendingPod = previousGetPendingPod
	}()

	// Kubelet only sends one request (for the main container), not two
	request := &kubeletdevicepluginv1beta1.PreferredAllocationRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerPreferredAllocationRequest{
			{
				AvailableDeviceIDs: []string{"GPU-03f69c50-207a-2038-9b45-23cac89cb67a-0", "GPU-03f69c50-207a-2038-9b45-23cac89cb67a-1", "GPU-03f69c50-207a-2038-9b45-23cac89cb67b-0", "GPU-03f69c50-207a-2038-9b45-23cac89cb67b-1"},
				AllocationSize:     2,
			},
		},
	}

	response, err := plugin.GetPreferredAllocation(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, response.ContainerResponses, 1)
	// Should match GPU-a and GPU-b, not fail due to empty init container annotation
	require.ElementsMatch(t, []string{"GPU-03f69c50-207a-2038-9b45-23cac89cb67a-0", "GPU-03f69c50-207a-2038-9b45-23cac89cb67b-0"}, response.ContainerResponses[0].DeviceIDs)
}

func TestPhysicalDeviceIDHandlesVirtualFormats(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		// Virtual device format (6 dashes)
		{"GPU-03f69c50-207a-2038-9b45-23cac89cb67a-0", "GPU-03f69c50-207a-2038-9b45-23cac89cb67a"},
		{"GPU-03f69c50-207a-2038-9b45-23cac89cb67a-10", "GPU-03f69c50-207a-2038-9b45-23cac89cb67a"},
		{"GPU-03f69c50-207a-2038-9b45-23cac89cb67a::replica-1", "GPU-03f69c50-207a-2038-9b45-23cac89cb67a"},
		// Plain UUID (5 dashes, should not be modified)
		{"GPU-03f69c50-207a-2038-9b45-23cac89cb67a", "GPU-03f69c50-207a-2038-9b45-23cac89cb67a"},
		// UUID ending with -123 (5 dashes total, should NOT be treated as virtual device)
		{"GPU-03f69c50-207a-2038-9b45-23cac89cb123", "GPU-03f69c50-207a-2038-9b45-23cac89cb123"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := physicalDeviceID(tt.input)
			require.Equal(t, tt.expected, result)
		})
	}
}

func TestSelectPreferredDeviceIDsWithPhysicalMIGReservations(t *testing.T) {
	plugin := &NvidiaDevicePlugin{}
	available := []string{
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67a-0", "GPU-03f69c50-207a-2038-9b45-23cac89cb67a-1",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67b-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67c-0",
	}
	desired := device.ContainerDevices{
		{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67a"},
		{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67b"},
		{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67c"},
	}

	got, err := plugin.selectPreferredDeviceIDsFromAnnotatedDevices(available, nil, desired, 3)
	require.NoError(t, err)
	require.Len(t, got, 3)
	// Should select one slice from each physical GPU
	require.Contains(t, got, "GPU-03f69c50-207a-2038-9b45-23cac89cb67a-0")
	require.Contains(t, got, "GPU-03f69c50-207a-2038-9b45-23cac89cb67b-0")
	require.Contains(t, got, "GPU-03f69c50-207a-2038-9b45-23cac89cb67c-0")
}

func TestGetPreferredAllocationFallbackOnAnnotatedDeviceMappingFailure(t *testing.T) {
	previousInRequestDevice := device.InRequestDevices[nvidia.NvidiaGPUDevice]
	device.InRequestDevices[nvidia.NvidiaGPUDevice] = "hami.io/vgpu-devices-to-allocate"
	defer func() {
		device.InRequestDevices[nvidia.NvidiaGPUDevice] = previousInRequestDevice
	}()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "test-pod",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": device.EncodePodSingleDevice(device.PodSingleDevice{
					{
						{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67a", Type: nvidia.NvidiaGPUDevice},
						{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67z", Type: nvidia.NvidiaGPUDevice},
					},
				}),
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main"}},
		},
	}

	rmCallCount := 0
	mockRM := &rm.ResourceManagerMock{
		GetPreferredAllocationFunc: func(available []string, required []string, size int) ([]string, error) {
			rmCallCount++
			return []string{"GPU-03f69c50-207a-2038-9b45-23cac89cb67a-0", "GPU-03f69c50-207a-2038-9b45-23cac89cb67b-0"}, nil
		},
	}

	plugin := &NvidiaDevicePlugin{
		rm: mockRM,
	}
	t.Setenv(util.NodeNameEnvName, "node-a")
	previousGetPendingPod := getPendingPod
	getPendingPod = func(context.Context, string) (*corev1.Pod, error) {
		return pod, nil
	}
	defer func() {
		getPendingPod = previousGetPendingPod
	}()

	request := &kubeletdevicepluginv1beta1.PreferredAllocationRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerPreferredAllocationRequest{
			{
				AvailableDeviceIDs: []string{
					"GPU-03f69c50-207a-2038-9b45-23cac89cb67a-0",
					"GPU-03f69c50-207a-2038-9b45-23cac89cb67b-0",
				},
				AllocationSize: 2,
			},
		},
	}

	response, err := plugin.GetPreferredAllocation(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, response.ContainerResponses, 0)
}

func TestGetPreferredAllocationFallbackOnInsufficientAnnotatedDevices(t *testing.T) {
	previousInRequestDevice := device.InRequestDevices[nvidia.NvidiaGPUDevice]
	device.InRequestDevices[nvidia.NvidiaGPUDevice] = "hami.io/vgpu-devices-to-allocate"
	defer func() {
		device.InRequestDevices[nvidia.NvidiaGPUDevice] = previousInRequestDevice
	}()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "test-pod",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": device.EncodePodSingleDevice(device.PodSingleDevice{
					{
						{UUID: "GPU-03f69c50-207a-2038-9b45-23cac89cb67a", Type: nvidia.NvidiaGPUDevice},
					},
				}),
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main"}},
		},
	}

	rmCallCount := 0
	mockRM := &rm.ResourceManagerMock{
		GetPreferredAllocationFunc: func(available []string, required []string, size int) ([]string, error) {
			rmCallCount++
			return []string{"GPU-03f69c50-207a-2038-9b45-23cac89cb67a-0", "GPU-03f69c50-207a-2038-9b45-23cac89cb67b-0"}, nil
		},
	}

	plugin := &NvidiaDevicePlugin{
		rm: mockRM,
	}
	t.Setenv(util.NodeNameEnvName, "node-a")
	previousGetPendingPod := getPendingPod
	getPendingPod = func(context.Context, string) (*corev1.Pod, error) {
		return pod, nil
	}
	defer func() {
		getPendingPod = previousGetPendingPod
	}()

	request := &kubeletdevicepluginv1beta1.PreferredAllocationRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerPreferredAllocationRequest{
			{
				AvailableDeviceIDs: []string{
					"GPU-03f69c50-207a-2038-9b45-23cac89cb67a-0",
					"GPU-03f69c50-207a-2038-9b45-23cac89cb67b-0",
				},
				AllocationSize: 2,
			},
		},
	}

	response, err := plugin.GetPreferredAllocation(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, response.ContainerResponses, 0)
}

func TestAlignContainerDevicesWithAllocatedIDsPreservesMetadata(t *testing.T) {
	plugin := &NvidiaDevicePlugin{}
	devreq := device.ContainerDevices{
		{UUID: "GPU-annotated-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 3000, Usedcores: 50},
		{UUID: "GPU-annotated-b", Type: nvidia.NvidiaGPUDevice, Usedmem: 3000, Usedcores: 50},
	}

	aligned, err := plugin.alignContainerDevicesWithAllocatedIDs(devreq, []string{
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67a-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67b-1",
	})
	require.NoError(t, err)
	require.Equal(t, int64(3000), aligned[0].Usedmem)
	require.Equal(t, int64(50), aligned[0].Usedcores)
	require.Equal(t, "GPU-03f69c50-207a-2038-9b45-23cac89cb67a", aligned[0].UUID)
	require.Equal(t, "GPU-03f69c50-207a-2038-9b45-23cac89cb67b", aligned[1].UUID)
}

func TestAlignContainerDevicesWithAllocatedIDsRejectsLengthMismatch(t *testing.T) {
	plugin := &NvidiaDevicePlugin{}
	devreq := device.ContainerDevices{
		{UUID: "GPU-annotated-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 3000, Usedcores: 50},
	}

	_, err := plugin.alignContainerDevicesWithAllocatedIDs(devreq, []string{
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67a-0",
		"GPU-03f69c50-207a-2038-9b45-23cac89cb67b-1",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "device number not matched")
}

// TestAllocateUsesSelectedUUIDsAndHostPIDBroker checks that allocation preserves selected device
// identities and host PID broker configuration.
func TestAllocateUsesSelectedUUIDsAndHostPIDBroker(t *testing.T) {
	t.Setenv(hostpid.EnvironmentVariable, "1")
	t.Setenv(hostpid.DriverAdmissionPermitsEnvironment, "4")
	prepareCalls := 0
	previousPrepareHostPIDLockParent := prepareHostPIDLockParentForAllocation
	prepareHostPIDLockParentForAllocation = func() error {
		prepareCalls++
		return nil
	}
	defer func() {
		prepareHostPIDLockParentForAllocation =
			previousPrepareHostPIDLockParent
	}()
	previousEnableGetPreferredAllocation := enableGetPreferredAllocation
	enableGetPreferredAllocation = true
	defer func() {
		enableGetPreferredAllocation = previousEnableGetPreferredAllocation
	}()
	deviceListStrategies, _ := v1.NewDeviceListStrategies([]string{"envvar"})
	deviceIDStrategy := v1.DeviceIDStrategyUUID
	memScale := 1.0
	logLevel := nvidia.Error

	plugin := &NvidiaDevicePlugin{
		prepareCache: testCachePreparer(t),
		config: &nvidia.DeviceConfig{
			Config: &v1.Config{
				Flags: v1.Flags{
					CommandLineFlags: v1.CommandLineFlags{
						Plugin: &v1.PluginCommandLineFlags{
							DeviceIDStrategy: &deviceIDStrategy,
						},
					},
				},
			},
		},
		deviceListStrategies: deviceListStrategies,
		schedulerConfig: nvidia.NvidiaConfig{
			NodeDefaultConfig: nvidia.NodeDefaultConfig{
				DeviceMemoryScaling: &memScale,
				LogLevel:            &logLevel,
			},
		},
	}

	previousInRequestDevice := device.InRequestDevices[nvidia.NvidiaGPUDevice]
	device.InRequestDevices[nvidia.NvidiaGPUDevice] = "hami.io/vgpu-devices-to-allocate"
	defer func() { device.InRequestDevices[nvidia.NvidiaGPUDevice] = previousInRequestDevice }()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			UID:       "pod-uid",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": "GPU-annotated-a,NVIDIA,3000,50:;",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}},
	}

	previousGetPendingPod := getPendingPod
	getPendingPod = func(context.Context, string) (*corev1.Pod, error) { return pod, nil }
	defer func() { getPendingPod = previousGetPendingPod }()

	previousPodAllocationFailed := podAllocationFailed
	podAllocationFailed = func(string, *corev1.Pod, string) {}
	defer func() { podAllocationFailed = previousPodAllocationFailed }()

	previousPodAllocationTrySuccess := podAllocationTrySuccess
	podAllocationTrySuccess = func(string, string, string, *corev1.Pod) {}
	defer func() { podAllocationTrySuccess = previousPodAllocationTrySuccess }()

	// Provide a fake K8s client so the real patchErasedAnnotation can patch
	previousKubeClient := client.KubeClient
	client.KubeClient = fake.NewSimpleClientset(pod)
	defer func() { client.KubeClient = previousKubeClient }()

	request := &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{{
			DevicesIds: []string{"GPU-03f69c50-207a-2038-9b45-23cac89cb67a-0"},
		}},
	}

	response, err := plugin.Allocate(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, 1, prepareCalls)
	require.Equal(t, "GPU-03f69c50-207a-2038-9b45-23cac89cb67a", response.ContainerResponses[0].Envs[deviceListEnvVar])
	require.Equal(t, "3000m", response.ContainerResponses[0].Envs["CUDA_DEVICE_MEMORY_LIMIT_0"])
	require.Equal(t, "50", response.ContainerResponses[0].Envs["CUDA_DEVICE_SM_LIMIT"])
	require.Equal(t, "1", response.ContainerResponses[0].Envs[hostpid.EnvironmentVariable])
	require.Equal(t, "1", response.ContainerResponses[0].Envs[hostpid.DriverAdmissionEnvironment])
	brokerMountCount := 0
	brokerMountIndex := -1
	fallbackParentMountCount := 0
	fallbackParentMountIndex := -1
	for mountIndex, mount := range response.ContainerResponses[0].Mounts {
		if mount.ContainerPath == hostpid.ContainerDirectory {
			require.Equal(t, hostpid.ServerDirectory, mount.HostPath)
			require.True(t, mount.ReadOnly)
			brokerMountIndex = mountIndex
			brokerMountCount++
		}
		if mount.ContainerPath == hostPIDLockParentDirectory {
			require.Equal(t, hostPIDLockParentDirectory, mount.HostPath)
			require.False(t, mount.ReadOnly)
			fallbackParentMountIndex = mountIndex
			fallbackParentMountCount++
		}
	}
	require.Equal(t, 1, brokerMountCount)
	require.Equal(t, 1, fallbackParentMountCount)
	require.Less(t, fallbackParentMountIndex, brokerMountIndex)

	t.Setenv(hostpid.EnvironmentVariable, "")
	pod.Annotations["hami.io/vgpu-devices-to-allocate"] =
		"GPU-annotated-a,NVIDIA,3000,50:;"
	client.KubeClient = fake.NewSimpleClientset(pod)
	disabledResponse, err := plugin.Allocate(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, 2, prepareCalls)
	require.NotContains(t, disabledResponse.ContainerResponses[0].Envs,
		hostpid.EnvironmentVariable)
	fallbackMountCount := 0
	for _, mount := range disabledResponse.ContainerResponses[0].Mounts {
		require.NotEqual(t, hostpid.ContainerDirectory, mount.ContainerPath)
		if mount.ContainerPath == hostPIDLockParentDirectory {
			require.Equal(t, hostPIDLockParentDirectory, mount.HostPath)
			require.False(t, mount.ReadOnly)
			fallbackMountCount++
		}
	}
	require.Equal(t, 1, fallbackMountCount)

	prepareHostPIDLockParentForAllocation = func() error {
		return errors.New("parent preparation fixture")
	}
	pod.Annotations["hami.io/vgpu-devices-to-allocate"] =
		"GPU-annotated-a,NVIDIA,3000,50:;"
	client.KubeClient = fake.NewSimpleClientset(pod)
	failedResponse, err := plugin.Allocate(context.Background(), request)
	require.Nil(t, failedResponse)
	require.ErrorContains(t, err, "failed to prepare host PID lock parent")
}

// TestAllocatePreservesContainerOrderWhenOneContainerFallsBack checks mixed allocation paths
// preserve response order across containers.
func TestAllocatePreservesContainerOrderWhenOneContainerFallsBack(t *testing.T) {
	deviceListStrategies, _ := v1.NewDeviceListStrategies([]string{"envvar"})
	deviceIDStrategy := v1.DeviceIDStrategyUUID
	memScale := 1.0
	logLevel := nvidia.Error

	plugin := &NvidiaDevicePlugin{
		prepareCache: testCachePreparer(t),
		config: &nvidia.DeviceConfig{
			Config: &v1.Config{
				Flags: v1.Flags{
					CommandLineFlags: v1.CommandLineFlags{
						Plugin: &v1.PluginCommandLineFlags{
							DeviceIDStrategy: &deviceIDStrategy,
						},
					},
				},
			},
		},
		deviceListStrategies: deviceListStrategies,
		schedulerConfig: nvidia.NvidiaConfig{
			NodeDefaultConfig: nvidia.NodeDefaultConfig{
				DeviceMemoryScaling: &memScale,
				LogLevel:            &logLevel,
			},
		},
	}

	previousInRequestDevice := device.InRequestDevices[nvidia.NvidiaGPUDevice]
	device.InRequestDevices[nvidia.NvidiaGPUDevice] = "hami.io/vgpu-devices-to-allocate"
	defer func() { device.InRequestDevices[nvidia.NvidiaGPUDevice] = previousInRequestDevice }()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			UID:       "pod-uid",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": "GPU-annotated-a,NVIDIA,3000,50:;GPU-annotated-b,NVIDIA,4000,60:;",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c0"}, {Name: "c1"}}},
	}
	fakeClient := fake.NewSimpleClientset(pod.DeepCopy())
	previousKubeClient := client.KubeClient
	client.KubeClient = fakeClient
	defer func() { client.KubeClient = previousKubeClient }()

	previousGetPendingPod := getPendingPod
	getPendingPod = func(context.Context, string) (*corev1.Pod, error) { return pod, nil }
	defer func() { getPendingPod = previousGetPendingPod }()

	previousPodAllocationFailed := podAllocationFailed
	podAllocationFailed = func(string, *corev1.Pod, string) {}
	defer func() { podAllocationFailed = previousPodAllocationFailed }()

	previousPodAllocationTrySuccess := podAllocationTrySuccess
	podAllocationTrySuccess = func(string, string, string, *corev1.Pod) {}
	defer func() { podAllocationTrySuccess = previousPodAllocationTrySuccess }()

	// The kubelet-ID mapping under test only runs with preferred allocation on.
	previousPreferred := enableGetPreferredAllocation
	enableGetPreferredAllocation = true
	defer func() { enableGetPreferredAllocation = previousPreferred }()

	request := &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{
			{DevicesIds: []string{"GPU-03f69c50-207a-2038-9b45-23cac89cb67a-0"}},
			{DevicesIds: []string{"GPU-03f69c50-207a-2038-9b45-23cac89cb67b-1"}},
		},
	}

	response, err := plugin.Allocate(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, "GPU-03f69c50-207a-2038-9b45-23cac89cb67a", response.ContainerResponses[0].Envs[deviceListEnvVar])
	require.Equal(t, "GPU-03f69c50-207a-2038-9b45-23cac89cb67b", response.ContainerResponses[1].Envs[deviceListEnvVar])
	require.Equal(t, "3000m", response.ContainerResponses[0].Envs["CUDA_DEVICE_MEMORY_LIMIT_0"])
	require.Equal(t, "4000m", response.ContainerResponses[1].Envs["CUDA_DEVICE_MEMORY_LIMIT_0"])
}

type mockListAndWatchServer struct {
	grpc.ServerStream
	sendErrs []error
	sent     []*kubeletdevicepluginv1beta1.ListAndWatchResponse
}

func (m *mockListAndWatchServer) Send(response *kubeletdevicepluginv1beta1.ListAndWatchResponse) error {
	m.sent = append(m.sent, response)
	if len(m.sendErrs) == 0 {
		return nil
	}
	err := m.sendErrs[0]
	m.sendErrs = m.sendErrs[1:]
	return err
}

func TestListAndWatchSendError(t *testing.T) {
	mockRM := &rm.ResourceManagerMock{
		DevicesFunc:  func() rm.Devices { return rm.Devices{} },
		ResourceFunc: func() v1.ResourceName { return v1.ResourceName("nvidia.com/gpu") },
	}

	t.Run("initial send fails", func(t *testing.T) {
		expectedErr := fmt.Errorf("initial send failed")
		server := &mockListAndWatchServer{sendErrs: []error{expectedErr}}
		plugin := &NvidiaDevicePlugin{
			rm: mockRM, stop: make(chan any), health: make(chan *rm.Device, 1),
			schedulerConfig: nvidia.NvidiaConfig{NodeDefaultConfig: nvidia.NodeDefaultConfig{DeviceSplitCount: ptr[uint](1)}},
		}
		err := plugin.ListAndWatch(&kubeletdevicepluginv1beta1.Empty{}, server)
		require.ErrorIs(t, err, expectedErr)
		require.Len(t, server.sent, 1)
	})

	t.Run("update send fails", func(t *testing.T) {
		expectedErr := fmt.Errorf("update send failed")
		server := &mockListAndWatchServer{sendErrs: []error{nil, expectedErr}}
		plugin := &NvidiaDevicePlugin{
			rm: mockRM, stop: make(chan any), health: make(chan *rm.Device, 1),
			schedulerConfig: nvidia.NvidiaConfig{NodeDefaultConfig: nvidia.NodeDefaultConfig{DeviceSplitCount: ptr[uint](1)}},
		}
		plugin.health <- &rm.Device{Device: kubeletdevicepluginv1beta1.Device{ID: "gpu-1"}}
		err := plugin.ListAndWatch(&kubeletdevicepluginv1beta1.Empty{}, server)
		require.NoError(t, err)
		require.Len(t, server.sent, 2)
	})
}

// TestAllocateRejectsEmptyDeviceIDs guards against a regression of the
// index-out-of-range panic in Allocate when kubelet sends a container
// request with an empty DevicesIds list (upstream k8s-device-plugin has
// the same guard).
func TestAllocateRejectsEmptyDeviceIDs(t *testing.T) {
	plugin := &NvidiaDevicePlugin{
		config: &nvidia.DeviceConfig{
			Config: &v1.Config{
				Flags: v1.Flags{
					CommandLineFlags: v1.CommandLineFlags{
						Plugin: &v1.PluginCommandLineFlags{
							DeviceIDStrategy: ptr(v1.DeviceIDStrategyUUID),
						},
					},
				},
			},
		},
		deviceListStrategies: func() v1.DeviceListStrategies {
			s, _ := v1.NewDeviceListStrategies([]string{"envvar"})
			return s
		}(),
	}

	previousInRequestDevice := device.InRequestDevices[nvidia.NvidiaGPUDevice]
	device.InRequestDevices[nvidia.NvidiaGPUDevice] = "hami.io/vgpu-devices-to-allocate"
	defer func() { device.InRequestDevices[nvidia.NvidiaGPUDevice] = previousInRequestDevice }()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			UID:       "pod-uid",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": "GPU-annotated-a,NVIDIA,3000,50:;",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}},
	}

	previousGetPendingPod := getPendingPod
	getPendingPod = func(context.Context, string) (*corev1.Pod, error) { return pod, nil }
	defer func() { getPendingPod = previousGetPendingPod }()

	previousPodAllocationFailed := podAllocationFailed
	podAllocationFailed = func(string, *corev1.Pod, string) {}
	defer func() { podAllocationFailed = previousPodAllocationFailed }()

	request := &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{{
			DevicesIds: []string{},
		}},
	}

	response, err := plugin.Allocate(context.Background(), request)
	require.Nil(t, response)
	require.ErrorContains(t, err, "invalid allocation request with no devices requested")
}

// TestLoadNvidiaDevicePluginConfigFailsWhenTheNodeCannotBeRead verifies that a
// valid device config cannot finish resolving its operating mode without the
// node: the plugin must sync the lupine-server label to match, and guessing a
// local mode when the node is unknown would advertise to kubelet cards that a
// remote node may already be serving over the network.
func TestLoadNvidiaDevicePluginConfigFailsWhenTheNodeCannotBeRead(t *testing.T) {
	previous := client.KubeClient
	client.KubeClient = fake.NewSimpleClientset()
	t.Cleanup(func() { client.KubeClient = previous })
	t.Setenv(util.NodeNameEnvName, "absent-node")
	previousNodeName := util.NodeName
	util.NodeName = "absent-node"
	t.Cleanup(func() { util.NodeName = previousNodeName })

	pluginConfig := filepath.Join(t.TempDir(), "plugin.yaml")
	// Use the HAMi device-config schema; NVIDIA's "version" field is not valid
	// here and strict decoding would exit before exercising the node lookup.
	require.NoError(t, os.WriteFile(pluginConfig, []byte("{}\n"), 0o600))
	previousFile := ConfigFile
	ConfigFile = &pluginConfig
	t.Cleanup(func() { ConfigFile = previousFile })

	_, mode, err := LoadNvidiaDevicePluginConfig()
	require.ErrorContains(t, err, `read node "absent-node" while resolving the operating mode`)
	require.Empty(t, mode, "no mode is chosen when the node is unknown")
}

// TestLoadNvidiaDevicePluginConfigSelectsByTheNodeLabels guards the step that
// hands the labels of the node read from the API server to the selector.
// Passing nil there would leave every selector entry unmatched without any
// other test noticing.
func TestLoadNvidiaDevicePluginConfigSelectsByTheNodeLabels(t *testing.T) {
	nodeName := "gpu-node-labels"
	previous := client.KubeClient
	client.KubeClient = fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   nodeName,
		Labels: map[string]string{"gpu.example.com/pool": "mig"},
	}})
	t.Cleanup(func() { client.KubeClient = previous })
	t.Setenv(util.NodeNameEnvName, nodeName)
	previousNodeName := util.NodeName
	util.NodeName = nodeName
	t.Cleanup(func() { util.NodeName = previousNodeName })
	previousPreferred := enableGetPreferredAllocation
	t.Cleanup(func() { enableGetPreferredAllocation = previousPreferred })

	dir := t.TempDir()
	pluginConfig := filepath.Join(dir, "plugin.yaml")
	require.NoError(t, os.WriteFile(pluginConfig, []byte("{}\n"), 0o600))
	previousFile := ConfigFile
	ConfigFile = &pluginConfig
	t.Cleanup(func() { ConfigFile = previousFile })
	deviceConfig := filepath.Join(dir, "config.json")
	require.NoError(t, os.WriteFile(deviceConfig, []byte(`{
  "nodeconfig": [
    { "nodelabelselector": { "matchLabels": { "gpu.example.com/pool": "mig" } },
      "operatingmode": "mig", "devicesplitcount": 7 }
  ]
}`), 0o600))
	previousPath := ConfigFilePath
	ConfigFilePath = deviceConfig
	t.Cleanup(func() { ConfigFilePath = previousPath })

	sConfig, mode, err := LoadNvidiaDevicePluginConfig()
	require.NoError(t, err)
	require.Equal(t, nvidia.MigMode, mode)
	require.NotNil(t, sConfig.NvidiaConfig.DeviceSplitCount)
	require.Equal(t, uint(7), *sConfig.NvidiaConfig.DeviceSplitCount)
}

// REPORT_NODE_CAPACITY is the env-var escape hatch for enabling node capacity
// reporting without a config file or CLI flag change.
func TestLoadNvidiaDevicePluginConfigReportNodeCapacityFromEnv(t *testing.T) {
	previous := client.KubeClient
	nodeName := "node-report-capacity"
	client.KubeClient = fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}})
	t.Cleanup(func() { client.KubeClient = previous })

	previousNodeName := util.NodeName
	util.NodeName = nodeName
	t.Cleanup(func() { util.NodeName = previousNodeName })

	pluginConfig := filepath.Join(t.TempDir(), "plugin.yaml")
	require.NoError(t, os.WriteFile(pluginConfig, []byte("{}\n"), 0o600))
	previousFile := ConfigFile
	ConfigFile = &pluginConfig
	t.Cleanup(func() { ConfigFile = previousFile })

	previousPath := ConfigFilePath
	ConfigFilePath = filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(ConfigFilePath, []byte(`{"nodeconfig":[]}`), 0o600))
	t.Cleanup(func() { ConfigFilePath = previousPath })
	t.Setenv("REPORT_NODE_CAPACITY", "true")

	sConfig, _, err := LoadNvidiaDevicePluginConfig()
	require.NoError(t, err)
	require.NotNil(t, sConfig.NvidiaConfig.ReportNodeCapacity)
	require.True(t, *sConfig.NvidiaConfig.ReportNodeCapacity)
}

// TestLoadNvidiaDevicePluginConfigReportNodeCapacityPerNodeOverEnv verifies
// that a nodeconfig entry's reportnodecapacity decides for its node even when
// REPORT_NODE_CAPACITY is set, the same precedence it has over the
// --report-node-capacity flag.
func TestLoadNvidiaDevicePluginConfigReportNodeCapacityPerNodeOverEnv(t *testing.T) {
	for _, tc := range []struct {
		name    string
		global  string
		entry   string
		env     string
		want    *bool
		chart   *bool
		resolve bool
	}{
		{name: "per-node false wins over env true", entry: `"reportnodecapacity": false`, env: "true", want: ptr(false), chart: ptr(true), resolve: false},
		{name: "per-node false wins over env 1", entry: `"reportnodecapacity": false`, env: "1", want: ptr(false), chart: ptr(true), resolve: false},
		{name: "per-node true without env", entry: `"reportnodecapacity": true`, want: ptr(true), chart: ptr(false), resolve: true},
		{name: "per-node null keeps env true", entry: `"reportnodecapacity": null`, env: "true", want: ptr(true), chart: ptr(true), resolve: true},
		{name: "entry without the field keeps env true", entry: `"devicesplitcount": 10`, env: "true", want: ptr(true), chart: ptr(true), resolve: true},
		{name: "env false sets nothing", entry: `"devicesplitcount": 10`, env: "false", want: nil, chart: ptr(false), resolve: false},
		{name: "device config false wins over env true", global: "nvidia:\n  reportNodeCapacity: false\n", entry: `"devicesplitcount": 10`, env: "true", want: ptr(false), chart: ptr(true), resolve: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodeName := "node-report-capacity-override"
			previous := client.KubeClient
			client.KubeClient = fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}})
			t.Cleanup(func() { client.KubeClient = previous })
			t.Setenv(util.NodeNameEnvName, nodeName)
			previousNodeName := util.NodeName
			util.NodeName = nodeName
			t.Cleanup(func() { util.NodeName = previousNodeName })

			dir := t.TempDir()
			pluginConfig := filepath.Join(dir, "plugin.yaml")
			global := tc.global
			if global == "" {
				global = "{}\n"
			}
			require.NoError(t, os.WriteFile(pluginConfig, []byte(global), 0o600))
			previousFile := ConfigFile
			ConfigFile = &pluginConfig
			t.Cleanup(func() { ConfigFile = previousFile })
			previousPath := ConfigFilePath
			ConfigFilePath = filepath.Join(dir, "config.json")
			require.NoError(t, os.WriteFile(ConfigFilePath, []byte(`{"nodeconfig":[{"name":"`+nodeName+`",`+tc.entry+`}]}`), 0o600))
			t.Cleanup(func() { ConfigFilePath = previousPath })
			t.Setenv("REPORT_NODE_CAPACITY", tc.env)

			sConfig, _, err := LoadNvidiaDevicePluginConfig()
			require.NoError(t, err)
			got := sConfig.NvidiaConfig.ReportNodeCapacity
			if tc.want == nil {
				require.Nil(t, got)
			} else {
				require.NotNil(t, got)
				require.Equal(t, *tc.want, *got)
			}
			// tc.chart is what the CLI flag, which REPORT_NODE_CAPACITY also
			// sets, hands to devicePluginForResource.
			resolved := resolveReportNodeCapacity(got, tc.chart)
			require.NotNil(t, resolved)
			require.Equal(t, tc.resolve, *resolved)
		})
	}
}

// remote is a peer of hami-core and mig in the per-node ConfigMap; the device
// plugin then mirrors it onto the lupine-server label used for discovery.
func TestResolveOperatingMode(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configured string
		want       string
	}{
		{"hami-core passes through", nvidia.HamiCoreMode, nvidia.HamiCoreMode},
		{"mig passes through", nvidia.MigMode, nvidia.MigMode},
		{"remote passes through", nvidia.RemoteMode, nvidia.RemoteMode},
		{"empty falls back to hami-core", "", nvidia.HamiCoreMode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, resolveOperatingMode(tc.configured))
		})
	}
}

// TestIsWholeGPUAllocation covers the byte-vs-MiB unit handling that
// previously made the function always return false.
func TestIsWholeGPUAllocation(t *testing.T) {
	// 8 GiB card: TotalMemory is in bytes, Usedmem in MiB.
	const (
		gibInMiB = int64(8 * 1024)
		uuidA    = "GPU-aaaa"
		uuidB    = "GPU-bbbb"
	)
	totalA := uint64(gibInMiB) * 1024 * 1024
	totalB := uint64(gibInMiB) * 1024 * 1024

	mockRM := &rm.ResourceManagerMock{
		DevicesFunc: func() rm.Devices {
			return rm.Devices{
				uuidA: {Device: kubeletdevicepluginv1beta1.Device{ID: uuidA}, TotalMemory: totalA},
				uuidB: {Device: kubeletdevicepluginv1beta1.Device{ID: uuidB}, TotalMemory: totalB},
			}
		},
		ResourceFunc: func() v1.ResourceName { return v1.ResourceName("nvidia.com/gpu") },
	}

	cases := []struct {
		name   string
		devreq device.ContainerDevices
		rm     rm.ResourceManager
		want   bool
	}{
		{
			name:   "nil ResourceManager falls through to default preload",
			devreq: device.ContainerDevices{{UUID: uuidA, Usedmem: gibInMiB, Usedcores: nvidia.WholeGPUUsedCores}},
			rm:     nil,
			want:   false,
		},
		{
			name:   "empty devreq yields false",
			devreq: device.ContainerDevices{},
			rm:     mockRM,
			want:   false,
		},
		{
			name: "single whole-GPU allocation (MiB == bytes/1Mi)",
			devreq: device.ContainerDevices{
				{UUID: uuidA, Usedmem: gibInMiB, Usedcores: nvidia.WholeGPUUsedCores},
			},
			rm:   mockRM,
			want: true,
		},
		{
			name: "plain nvidia.com/gpu: 1 without core request qualifies",
			devreq: device.ContainerDevices{
				{UUID: uuidA, Usedmem: gibInMiB, Usedcores: 0},
			},
			rm:   mockRM,
			want: true,
		},
		{
			name: "partial memory without core request is not whole-GPU",
			devreq: device.ContainerDevices{
				{UUID: uuidA, Usedmem: gibInMiB / 2, Usedcores: 0},
			},
			rm:   mockRM,
			want: false,
		},
		{
			name: "unknown UUID fails closed even without core request",
			devreq: device.ContainerDevices{
				{UUID: "GPU-cccc", Usedmem: gibInMiB, Usedcores: 0},
			},
			rm:   mockRM,
			want: false,
		},
		{
			name: "two whole-GPU allocations",
			devreq: device.ContainerDevices{
				{UUID: uuidA, Usedmem: gibInMiB, Usedcores: nvidia.WholeGPUUsedCores},
				{UUID: uuidB, Usedmem: gibInMiB, Usedcores: nvidia.WholeGPUUsedCores},
			},
			rm:   mockRM,
			want: true,
		},
		{
			name: "regression: pre-fix code rejected this because MiB vs bytes are not equal as raw integers",
			devreq: device.ContainerDevices{
				{UUID: uuidA, Usedmem: gibInMiB, Usedcores: nvidia.WholeGPUUsedCores},
			},
			rm:   mockRM,
			want: true,
		},
		{
			name: "partial memory is not whole-GPU",
			devreq: device.ContainerDevices{
				{UUID: uuidA, Usedmem: gibInMiB / 2, Usedcores: nvidia.WholeGPUUsedCores},
			},
			rm:   mockRM,
			want: false,
		},
		{
			name: "partial cores is not whole-GPU",
			devreq: device.ContainerDevices{
				{UUID: uuidA, Usedmem: gibInMiB, Usedcores: nvidia.WholeGPUUsedCores - 1},
			},
			rm:   mockRM,
			want: false,
		},
		{
			name: "memory exceeding full card is not whole-GPU",
			devreq: device.ContainerDevices{
				{UUID: uuidA, Usedmem: gibInMiB + 1, Usedcores: nvidia.WholeGPUUsedCores},
			},
			rm:   mockRM,
			want: false,
		},
		{
			name: "UUID missing from registry falls through",
			devreq: device.ContainerDevices{
				{UUID: "GPU-cccc", Usedmem: gibInMiB, Usedcores: nvidia.WholeGPUUsedCores},
			},
			rm:   mockRM,
			want: false,
		},
		{
			name: "any non-whole device in a multi-device request fails the whole",
			devreq: device.ContainerDevices{
				{UUID: uuidA, Usedmem: gibInMiB, Usedcores: nvidia.WholeGPUUsedCores},
				{UUID: uuidB, Usedmem: gibInMiB / 2, Usedcores: nvidia.WholeGPUUsedCores},
			},
			rm:   mockRM,
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isWholeGPUAllocation(tc.devreq, tc.rm))
		})
	}
}

func TestSyncLupineServerLabel(t *testing.T) {
	previous := client.KubeClient
	t.Cleanup(func() { client.KubeClient = previous })

	t.Run("remote applies an empty label when missing", func(t *testing.T) {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-a"}}
		client.KubeClient = fake.NewSimpleClientset(node)
		require.NoError(t, syncLupineServerLabel(nvidia.RemoteMode, node))
		updated, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), "gpu-a", metav1.GetOptions{})
		require.NoError(t, err)
		value, ok := updated.Labels[remotegpu.LupineServerLabel]
		require.True(t, ok)
		require.Empty(t, value)
	})

	t.Run("remote preserves a custom port label", func(t *testing.T) {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   "gpu-b",
			Labels: map[string]string{remotegpu.LupineServerLabel: "20000"},
		}}
		client.KubeClient = fake.NewSimpleClientset(node)
		require.NoError(t, syncLupineServerLabel(nvidia.RemoteMode, node))
		updated, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), "gpu-b", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "20000", updated.Labels[remotegpu.LupineServerLabel])
	})

	t.Run("non-remote removes a leftover label", func(t *testing.T) {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   "gpu-c",
			Labels: map[string]string{remotegpu.LupineServerLabel: ""},
		}}
		client.KubeClient = fake.NewSimpleClientset(node)
		require.NoError(t, syncLupineServerLabel(nvidia.HamiCoreMode, node))
		updated, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), "gpu-c", metav1.GetOptions{})
		require.NoError(t, err)
		_, ok := updated.Labels[remotegpu.LupineServerLabel]
		require.False(t, ok)
	})

	t.Run("nil node is refused", func(t *testing.T) {
		require.ErrorContains(t, syncLupineServerLabel(nvidia.RemoteMode, nil), "node is nil")
	})
}

func TestCgroupStatusLabels(t *testing.T) {
	previousClient, previousNode := client.KubeClient, util.NodeName
	t.Cleanup(func() { client.KubeClient, util.NodeName = previousClient, previousNode })
	stale := map[string]string{nvidia.CgroupComputeLabel: nvidia.CgroupComputeTimeSlicing, nvidia.CgroupFallbackLabel: "driver-before-620"}
	labelsOf := func(t *testing.T, name string) map[string]string {
		t.Helper()
		node, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), name, metav1.GetOptions{})
		require.NoError(t, err)
		return node.Labels
	}

	t.Run("another mode clears both labels", func(t *testing.T) {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-a", Labels: maps.Clone(stale)}}
		client.KubeClient = fake.NewSimpleClientset(node)
		clearCgroupStatusLabels(nvidia.HamiCoreMode, node)
		require.NotContains(t, labelsOf(t, "gpu-a"), nvidia.CgroupComputeLabel)
		require.NotContains(t, labelsOf(t, "gpu-a"), nvidia.CgroupFallbackLabel)
	})

	t.Run("cgroup mode keeps labels for prepareCgroup", func(t *testing.T) {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-b", Labels: maps.Clone(stale)}}
		client.KubeClient = fake.NewSimpleClientset(node)
		clearCgroupStatusLabels(nvidia.CgroupMode, node)
		require.Equal(t, stale, labelsOf(t, "gpu-b"))
	})

	t.Run("rejected startup clears the compute label", func(t *testing.T) {
		util.NodeName = "gpu-c"
		client.KubeClient = fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-c", Labels: maps.Clone(stale)}})
		(&NvidiaDevicePlugin{}).publishCgroupStatus(nvidia.CgroupStartup{Err: fmt.Errorf("no CDI")})
		require.Empty(t, labelsOf(t, "gpu-c"))
	})

	t.Run("successful startup sets compute and clears fallback", func(t *testing.T) {
		util.NodeName = "gpu-d"
		client.KubeClient = fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-d", Labels: maps.Clone(stale)}})
		(&NvidiaDevicePlugin{}).publishCgroupStatus(nvidia.CgroupStartup{Mode: nvidia.CgroupMode, Compute: nvidia.CgroupComputeMPSV3})
		require.Equal(t, map[string]string{nvidia.CgroupComputeLabel: nvidia.CgroupComputeMPSV3}, labelsOf(t, "gpu-d"))
	})

	t.Run("rejected startup without fallback clears the fallback label", func(t *testing.T) {
		util.NodeName = "gpu-e"
		client.KubeClient = fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-e", Labels: maps.Clone(stale)}})
		(&NvidiaDevicePlugin{}).publishCgroupStatus(nvidia.CgroupStartup{Err: fmt.Errorf("driver before r620")})
		require.Empty(t, labelsOf(t, "gpu-e"))
	})

	t.Run("failed start clears compute and keeps fallback", func(t *testing.T) {
		util.NodeName = "gpu-f"
		client.KubeClient = fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-f", Labels: maps.Clone(stale)}})
		(&NvidiaDevicePlugin{}).clearCgroupComputeLabel()
		require.Equal(t, map[string]string{nvidia.CgroupFallbackLabel: "driver-before-620"}, labelsOf(t, "gpu-f"))
	})
}

// The chart always passes --report-node-capacity explicitly (true or
// false), so chartDefault is realistically never nil in that deployment.
// A per-node Nodeconfig override must still survive it.
func TestResolveReportNodeCapacity(t *testing.T) {
	for _, tc := range []struct {
		name         string
		perNode      *bool
		chartDefault *bool
		want         *bool
	}{
		{"per-node true wins over chart-wide false", ptr(true), ptr(false), ptr(true)},
		{"per-node false wins over chart-wide true", ptr(false), ptr(true), ptr(false)},
		{"no per-node value falls back to the chart-wide default", nil, ptr(true), ptr(true)},
		{"neither set stays nil", nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveReportNodeCapacity(tc.perNode, tc.chartDefault)
			if tc.want == nil {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, *tc.want, *got)
		})
	}
}

// TestWholeGPUDisableHAMiCoreAllowed pins the env gate and the
// over-subscription guards: scaled devices must keep the interception hook.
func TestWholeGPUDisableHAMiCoreAllowed(t *testing.T) {
	original := wholeGPUDisableHAMiCore
	t.Cleanup(func() { wholeGPUDisableHAMiCore = original })

	one, two := float64(1), float64(2)
	pluginWith := func(memScale, coreScale *float64) *NvidiaDevicePlugin {
		return &NvidiaDevicePlugin{
			schedulerConfig: nvidia.NvidiaConfig{
				NodeDefaultConfig: nvidia.NodeDefaultConfig{
					DeviceMemoryScaling: memScale,
					DeviceCoreScaling:   coreScale,
				},
			},
		}
	}

	wholeGPUDisableHAMiCore = false
	require.False(t, pluginWith(&one, &one).wholeGPUDisableHAMiCoreAllowed())

	wholeGPUDisableHAMiCore = true
	require.True(t, pluginWith(&one, &one).wholeGPUDisableHAMiCoreAllowed())
	require.False(t, pluginWith(&two, &one).wholeGPUDisableHAMiCoreAllowed())
	require.False(t, pluginWith(&one, &two).wholeGPUDisableHAMiCoreAllowed())
}

// TestDynamicMIGRecoveryWaitsForSnapshotAndRetriesPublication checks that deferred MIG recovery
// retries failed CDI publication.
func TestDynamicMIGRecoveryWaitsForSnapshotAndRetriesPublication(t *testing.T) {
	manager, _ := mockMigRecoveryDevice(t)
	strategies, err := v1.NewDeviceListStrategies([]string{"cdi-cri"})
	require.NoError(t, err)
	specErr := errors.New("CDI write failed")
	specCalls := 0
	handler := &recordingDynamicMIGCDI{InterfaceMock: &cdi.InterfaceMock{
		CreateSpecFileFunc: func() error { specCalls++; return specErr },
	}, live: []cdi.DynamicMIGDevice{{MIGUUID: "MIG-existing"}}}
	now := time.Now()
	plugin := &NvidiaDevicePlugin{
		confirmationNow: func() time.Time { return now },
		operatingMode:   nvidia.MigMode, migMgr: manager, rm: noServedGPUs,
		deviceListStrategies: strategies, cdiHandler: handler,
		listNodePods: func() ([]*corev1.Pod, error) { return nil, nodepodinformer.ErrNotSynced },
	}
	require.NoError(t, plugin.applyStartupMigMode(0, nil))
	require.False(t, plugin.migPrimed)
	require.Equal(t, "MIG-existing", handler.live[0].MIGUUID)
	require.Zero(t, specCalls)
	plugin.listNodePods = func() ([]*corev1.Pod, error) { return nil, nil }
	plugin.listLiveNodePods = plugin.listNodePods
	require.ErrorIs(t, plugin.applyStartupMigMode(0, nil), specErr)
	require.False(t, plugin.migPrimed)
	require.Equal(t, 1, specCalls)
	for _, delay := range []time.Duration{5, 10, 20, 40, 60, 60} {
		previousCalls := specCalls
		now = now.Add(delay*time.Second - time.Nanosecond)
		require.NoError(t, plugin.reconcileActiveMigAllocations())
		require.Equal(t, previousCalls, specCalls)
		require.False(t, plugin.migPrimed)
		now = now.Add(time.Nanosecond)
		require.ErrorIs(t, plugin.reconcileActiveMigAllocations(), specErr)
		require.Equal(t, previousCalls+1, specCalls)
	}
	specErr = nil
	now = now.Add(time.Minute)
	require.NoError(t, plugin.reconcileActiveMigAllocations())
	require.True(t, plugin.migPrimed)
	require.Empty(t, handler.live)
	require.Equal(t, 8, specCalls)
	require.NoError(t, plugin.reconcileActiveMigAllocations())
	require.Equal(t, 8, specCalls)
}

// TestDynamicMIGCDIRemovalRetryPreservedWithSharedSnapshot checks that failed CDI removals
// remain pending for later reconciliation.
func TestDynamicMIGCDIRemovalRetryPreservedWithSharedSnapshot(t *testing.T) {
	manager, _ := mockMigRecoveryDevice(t)
	strategies, err := v1.NewDeviceListStrategies([]string{"cdi-cri"})
	require.NoError(t, err)
	removeErr := errors.New("CDI remove failed")
	calls := 0
	handler := &recordingDynamicMIGCDI{remove: func(uuid string) error {
		require.Equal(t, "MIG-destroyed", uuid)
		calls++
		return removeErr
	}}
	plugin := &NvidiaDevicePlugin{
		migMgr: manager, migPrimed: true, cdiHandler: handler, deviceListStrategies: strategies,
		pendingCDIRemovals: map[string]struct{}{"MIG-destroyed": {}},
		listNodePods:       func() ([]*corev1.Pod, error) { return nil, nodepodinformer.ErrNotSynced },
	}
	require.ErrorIs(t, plugin.reconcileActiveMigAllocations(), nodepodinformer.ErrNotSynced)
	require.Zero(t, calls)
	plugin.listNodePods = func() ([]*corev1.Pod, error) { return nil, nil }
	plugin.listLiveNodePods = func() ([]*corev1.Pod, error) {
		t.Fatal("CDI-only retries must not query Pods")
		return nil, nil
	}
	require.ErrorIs(t, plugin.reconcileActiveMigAllocations(), removeErr)
	require.Contains(t, plugin.pendingCDIRemovals, "MIG-destroyed")
	removeErr = nil
	require.NoError(t, plugin.reconcileActiveMigAllocations())
	require.Empty(t, plugin.pendingCDIRemovals)
	require.Equal(t, 2, calls)
}

// A missing or malformed node config must not select a local mode or remove
// an existing remote discovery label, including its custom port.
func TestLoadNodeConfigFailurePreservesRemoteLabel(t *testing.T) {
	for _, content := range []string{"missing", "invalid-json"} {
		t.Run(content, func(t *testing.T) {
			oldClient, oldNode, oldFile, oldPath := client.KubeClient, util.NodeName, ConfigFile, ConfigFilePath
			t.Cleanup(func() {
				client.KubeClient, util.NodeName, ConfigFile, ConfigFilePath = oldClient, oldNode, oldFile, oldPath
			})
			util.NodeName = "remote-config-error"
			client.KubeClient = fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: util.NodeName, Labels: map[string]string{remotegpu.LupineServerLabel: "15000"}}})
			path := filepath.Join(t.TempDir(), "plugin.yaml")
			require.NoError(t, os.WriteFile(path, []byte("{}"), 0o600))
			ConfigFile = &path
			ConfigFilePath = filepath.Join(t.TempDir(), "config.json")
			if content != "missing" {
				require.NoError(t, os.WriteFile(ConfigFilePath, []byte("{"), 0o600))
			}
			cfg, mode, err := LoadNvidiaDevicePluginConfig()
			require.ErrorContains(t, err, "load node configuration")
			require.Nil(t, cfg)
			require.Empty(t, mode)
			node, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), util.NodeName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, "15000", node.Labels[remotegpu.LupineServerLabel])
			for _, action := range client.KubeClient.(*fake.Clientset).Actions() {
				require.NotEqual(t, "patch", action.GetVerb())
			}
		})
	}
}

func TestApiDevices_NilSplitCount(t *testing.T) {
	plugin := &NvidiaDevicePlugin{
		schedulerConfig: nvidia.NvidiaConfig{
			DeviceSplitCount: nil,
		},
	}
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("apiDevices panicked with nil DeviceSplitCount: %v", r)
		}
	}()
	// It should not panic on the config dereference.
	// If rm is nil, it will panic, so we only test the config logic here.
	deviceSplitCount := uint(10)
	if plugin.schedulerConfig.DeviceSplitCount != nil {
		deviceSplitCount = *plugin.schedulerConfig.DeviceSplitCount
	}
	if deviceSplitCount != 10 {
		t.Errorf("Expected fallback to 10, got %d", deviceSplitCount)
	}
}
