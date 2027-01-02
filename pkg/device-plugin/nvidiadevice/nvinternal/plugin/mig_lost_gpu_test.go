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
	"errors"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/rm"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
)

// lostGPUPlugin returns a plugin on a node with GPU-0 and GPU-1, where one Pod
// runs on GPU-1 and NVML answers ret for that GPU.
func lostGPUPlugin(t *testing.T, ret nvml.Return) *NvidiaDevicePlugin {
	t.Helper()
	device := func(index int) (nvml.Device, nvml.Return) {
		if index == 1 && ret != nvml.SUCCESS {
			return nil, ret
		}
		return &nvmlmock.Device{
			GetIndexFunc: func() (int, nvml.Return) { return index, nvml.SUCCESS },
			GetUUIDFunc:  func() (string, nvml.Return) { return []string{"GPU-0", "GPU-1"}[index], nvml.SUCCESS },
		}, nvml.SUCCESS
	}
	manager := newMigInstanceManager(&nvmlmock.Interface{
		InitFunc:                   func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc:               func() nvml.Return { return nvml.SUCCESS },
		DeviceGetCountFunc:         func() (int, nvml.Return) { return 2, nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: device,
		// NVML documents ERROR_GPU_IS_LOST here when any GPU is lost.
		DeviceGetHandleByUUIDFunc: func(uuid string) (nvml.Device, nvml.Return) {
			if ret != nvml.SUCCESS {
				return nil, ret
			}
			return device(map[string]int{"GPU-0": 0, "GPU-1": 1}[uuid])
		},
	})
	require.NoError(t, manager.Init())
	t.Cleanup(manager.Shutdown)
	pods := func() ([]*corev1.Pod, error) {
		return []*corev1.Pod{{
			ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "default", Annotations: map[string]string{
				nvidia.MigAllocationsAnnotation: `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-1","profile":"1g.5gb","placement":{"start":0,"size":1},"migUUID":"MIG-1","gpuInstanceID":7,"computeInstanceID":0}]`,
			}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}}, nil
	}
	return &NvidiaDevicePlugin{operatingMode: nvidia.MigMode, migMgr: manager, listNodePods: pods, listLiveNodePods: pods}
}

// A Pod keeps running on the node after its GPU is lost. The instances that
// ended Pods left on the other GPUs must still be released.
func TestMigReconcileWithLostGPU(t *testing.T) {
	placement := nvml.GpuInstancePlacement{Start: 0, Size: 1}
	for name, tc := range map[string]struct {
		ret        nvml.Return
		wantErr    bool
		wantOnGPU0 migInstanceState
	}{
		"GPU readable":    {ret: nvml.SUCCESS, wantOnGPU0: migInstanceIdle},
		"GPU lost":        {ret: nvml.ERROR_GPU_IS_LOST, wantOnGPU0: migInstanceIdle},
		"GPU read failed": {ret: nvml.ERROR_NO_PERMISSION, wantErr: true, wantOnGPU0: migInstanceActive},
	} {
		t.Run(name, func(t *testing.T) {
			plugin := lostGPUPlugin(t, tc.ret)
			plugin.migPrimed = true
			instances := []*migInstance{
				{Profile: "1g.5gb", Placement: placement, MigUUID: "MIG-0", State: migInstanceActive},
				{Profile: "1g.5gb", Placement: placement, MigUUID: "MIG-1", State: migInstanceActive},
			}
			for gpu, inst := range instances {
				key := allocationKey(gpu, inst.Profile, placement)
				plugin.migMgr.byAllocation[key] = inst
				plugin.migMgr.byAllocationMigUUID[inst.MigUUID] = key
			}

			err := plugin.reconcileActiveMigAllocations()
			require.Equal(t, tc.wantErr, err != nil, "error: %v", err)
			require.Equal(t, tc.wantOnGPU0, instances[0].State)
			require.Equal(t, migInstanceActive, instances[1].State, "the Pod still holds its instance")
		})
	}
}

// After a restart the plugin recovers its state from the Pods before it allocates.
func TestMigRecoveryWithLostGPU(t *testing.T) {
	for ret, wantErr := range map[nvml.Return]bool{nvml.ERROR_GPU_IS_LOST: false, nvml.ERROR_NO_PERMISSION: true} {
		plugin := lostGPUPlugin(t, ret)
		err := plugin.prepareMigAllocationsLocked()
		require.Equal(t, wantErr, err != nil, "error: %v", err)
		require.Empty(t, plugin.migMgr.byAllocation)

		pods, _ := plugin.listNodePods()
		inUse, err := plugin.migMgr.kubernetesAllocatedMigGPUs(pods)
		require.Equal(t, !wantErr, errors.Is(err, errGPUGone), "error: %v", err)
		require.Empty(t, inUse)
	}
}

// A new Pod on a healthy GPU must find it while another GPU is lost.
func TestResolveHealthyGPUWithLostGPU(t *testing.T) {
	index, err := lostGPUPlugin(t, nvml.ERROR_GPU_IS_LOST).migMgr.gpuUUIDToIndex("GPU-0")
	require.NoError(t, err)
	require.Zero(t, index)
}

// Outside mig mode, startup must not disable MIG when it cannot resolve the GPU
// of a Pod: the GPU may be readable again by then.
func TestNonMIGStartupKeepsMIGOfUnresolvedGPU(t *testing.T) {
	setCalls := 0
	dev := idleA100Device(&setCalls, nvml.DEVICE_MIG_DISABLE, nvml.DEVICE_MIG_DISABLE)
	plugin, lib := a100HamiCorePlugin(t, dev)
	failOnce := false
	lib.DeviceGetHandleByIndexFunc = func(int) (nvml.Device, nvml.Return) {
		if failOnce {
			failOnce = false
			return nil, nvml.ERROR_UNKNOWN
		}
		return dev, nvml.SUCCESS
	}
	pods, _ := lostGPUPlugin(t, nvml.SUCCESS).listNodePods()
	plugin.listLiveNodePods = func() ([]*corev1.Pod, error) {
		failOnce = true
		return pods, nil
	}
	require.ErrorContains(t, plugin.applyStartupMigMode(1, nil), "in use; cannot disable MIG")
	require.Zero(t, setCalls)
}

// The instance of a Pod is not tracked if its GPU is lost during recovery, but
// its CDI entry must stay.
func TestMigRecoveryKeepsCDIEntryOfUntrackedPod(t *testing.T) {
	plugin := lostGPUPlugin(t, nvml.ERROR_GPU_IS_LOST)
	handler := &recordingDynamicMIGCDI{}
	plugin.cdiHandler = handler
	pods, _ := plugin.listNodePods()
	require.NoError(t, plugin.recoverDynamicMIGCDI(pods))
	require.Empty(t, handler.live)
	require.Equal(t, []string{"MIG-1"}, handler.reserved)
}

// loadHook runs hook between the adoption of Pod allocations and the restore
// of the remaining instances.
type loadHook struct {
	*fakeMIGOwnershipStore
	hook func()
}

func (s loadHook) Load() (map[string]migOwnershipRecord, error) {
	s.hook()
	return s.fakeMIGOwnershipStore.Load()
}

// The plugin starts while the GPU of a running Pod is lost, and the GPU comes
// back later. The mocks panic if the plugin destroys the instance of the Pod.
func TestMigRecoveryWhenGPUComesBack(t *testing.T) {
	placement := nvml.GpuInstancePlacement{Start: 0, Size: 1}
	key := allocationKey(1, "1g.5gb", placement)
	idle := func() ([]nvml.ProcessInfo, nvml.Return) { return nil, nvml.SUCCESS }

	for name, duringRecovery := range map[string]bool{"after recovery": false, "during recovery": true} {
		t.Run(name, func(t *testing.T) {
			plugin := lostGPUPlugin(t, nvml.SUCCESS)
			lib := plugin.migMgr.nvmllib.(*nvmlmock.Interface)
			ci := &nvmlmock.ComputeInstance{GetInfoFunc: func() (nvml.ComputeInstanceInfo, nvml.Return) { return nvml.ComputeInstanceInfo{}, nvml.SUCCESS }}
			gi := &nvmlmock.GpuInstance{
				GetInfoFunc: func() (nvml.GpuInstanceInfo, nvml.Return) {
					return nvml.GpuInstanceInfo{Id: 7, Placement: placement}, nvml.SUCCESS
				},
				GetComputeInstanceProfileInfoFunc: func(int, int) (nvml.ComputeInstanceProfileInfo, nvml.Return) {
					return nvml.ComputeInstanceProfileInfo{}, nvml.SUCCESS
				},
				GetComputeInstancesFunc: func(*nvml.ComputeInstanceProfileInfo) ([]nvml.ComputeInstance, nvml.Return) {
					return []nvml.ComputeInstance{ci}, nvml.SUCCESS
				},
			}
			mig := &nvmlmock.Device{
				GetGpuInstanceIdFunc:            func() (int, nvml.Return) { return 7, nvml.SUCCESS },
				GetUUIDFunc:                     func() (string, nvml.Return) { return "MIG-1", nvml.SUCCESS },
				GetComputeRunningProcessesFunc:  idle,
				GetGraphicsRunningProcessesFunc: idle,
			}
			lost := true
			lib.DeviceGetHandleByIndexFunc = func(index int) (nvml.Device, nvml.Return) {
				if index == 1 && lost {
					return nil, nvml.ERROR_GPU_IS_LOST
				}
				return &nvmlmock.Device{
					GetUUIDFunc:              func() (string, nvml.Return) { return []string{"GPU-0", "GPU-1"}[index], nvml.SUCCESS },
					GetMigModeFunc:           func() (int, int, nvml.Return) { return nvml.DEVICE_MIG_ENABLE, nvml.DEVICE_MIG_ENABLE, nvml.SUCCESS },
					GetMaxMigDeviceCountFunc: func() (int, nvml.Return) { return index, nvml.SUCCESS },
					GetMigDeviceHandleByIndexFunc: func(int) (nvml.Device, nvml.Return) {
						return mig, nvml.SUCCESS
					},
					GetGpuInstanceProfileInfoFunc: func(profile int) (nvml.GpuInstanceProfileInfo, nvml.Return) {
						if index == 0 || profile != nvml.GPU_INSTANCE_PROFILE_1_SLICE {
							return nvml.GpuInstanceProfileInfo{}, nvml.ERROR_NOT_SUPPORTED
						}
						return nvml.GpuInstanceProfileInfo{}, nvml.SUCCESS
					},
					GetGpuInstancesFunc: func(*nvml.GpuInstanceProfileInfo) ([]nvml.GpuInstance, nvml.Return) {
						return []nvml.GpuInstance{gi}, nvml.SUCCESS
					},
				}, nvml.SUCCESS
			}
			// A GPU that is lost at startup is not in the resource map.
			plugin.rm = &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices { return rm.Devices{"GPU-0": {Index: "0"}} }}
			plugin.migResetDeviceCount = 2
			plugin.migOwnership = loadHook{
				fakeMIGOwnershipStore: &fakeMIGOwnershipStore{records: map[string]migOwnershipRecord{"MIG-1": {
					Version: dynamicMIGOwnershipVersion, MIGUUID: "MIG-1", ParentGPUUUID: "GPU-1", Profile: "1g.5gb",
					Placement: migOwnershipPlacement{Start: 0, Size: 1}, GPUInstanceID: 7,
				}}},
				hook: func() { lost = lost && !duringRecovery },
			}

			require.NoError(t, plugin.reconcileActiveMigAllocations())
			require.True(t, plugin.migPrimed)
			lost = false
			require.NoError(t, plugin.reconcileActiveMigAllocations())
			if !duringRecovery {
				// Nothing is scheduled on the GPU until the plugin starts again and serves it.
				require.Empty(t, plugin.migMgr.byAllocation)
				plugin.migMgr.Shutdown()
				require.NoError(t, plugin.migMgr.Init())
				plugin.migPrimed = false
				require.NoError(t, plugin.reconcileActiveMigAllocations())
			}

			require.Len(t, plugin.migMgr.byAllocation, 1)
			require.Equal(t, migInstanceActive, plugin.migMgr.byAllocation[key].State)
			require.Equal(t, "MIG-1", plugin.migMgr.byAllocation[key].MigUUID)
			_, err := plugin.migMgr.EnsureAllocation(1, "7g.40gb", nvml.GpuInstancePlacement{Start: 0, Size: 8})
			require.Error(t, err, "the instance of the running Pod must not be replaced")
		})
	}
}
