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
	"context"
	"fmt"
	"os"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	spec "github.com/NVIDIA/k8s-device-plugin/api/config/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

const cgroupStatusTimeout = 10 * time.Second

// cgroupControllersFile lists the cgroup v2 controllers of the host. Tests
// point it at a file of their own so they do not depend on the host.
var cgroupControllersFile = "/sys/fs/cgroup/cgroup.controllers"

// prepareCgroup checks the driver before the cgroup backend is advertised.
// A driver older than r620 is logged as an error. When fallback is enabled
// the plugin then registers hami-core instead of cgroup; otherwise startup fails.
// time-slicing does not start MPS. mps-v3 enforces cores through MPS.
func (plugin *NvidiaDevicePlugin) prepareCgroup() error {
	if plugin.migMgr == nil || plugin.migMgr.nvmllib == nil {
		return fmt.Errorf("cgroup mode requires an NVML session to read the driver version")
	}
	version, ret := plugin.migMgr.nvmllib.SystemGetDriverVersion()
	if ret != nvml.SUCCESS {
		return fmt.Errorf("query NVIDIA driver version: %s", nvml.ErrorString(ret))
	}
	major, err := nvidia.DriverMajor(version)
	if err != nil {
		return err
	}
	cfg := plugin.schedulerConfig.Cgroup
	compute := ""
	if cfg != nil {
		compute = cfg.ComputeMode
	}
	decision := nvidia.ResolveCgroupStartup(major, compute, nvidia.CgroupFallbackEnabled(cfg))
	if decision.Err != nil {
		klog.ErrorS(decision.Err, "cgroup backend unavailable",
			"driver", version, "effectiveMode", decision.Mode, "fallback", decision.FallbackReason)
		plugin.publishCgroupStatus(decision)
	}
	if decision.Mode == "" {
		return decision.Err
	}
	if decision.Mode == nvidia.HamiCoreMode {
		plugin.operatingMode = nvidia.HamiCoreMode
		plugin.cgroupCompute = ""
		return nil
	}
	if err := plugin.validateCgroupRuntime(); err != nil {
		plugin.publishCgroupStatus(nvidia.CgroupStartup{Err: err})
		return err
	}
	// Publish hami.io/cgroup-compute only after Start finishes. A later
	// failure must not leave a compute label from this or an earlier run.
	plugin.cgroupStartup = decision
	plugin.cgroupCompute = decision.Compute
	plugin.operatingMode = decision.Mode
	klog.InfoS("cgroup backend selected", "mode", decision.Mode, "compute", decision.Compute, "driver", version)
	return nil
}

// rejectMPSV3OnTimeSlicing refuses a pod that still asks for MPS compute
// isolation after the node has switched to cgroup time-slicing.
func rejectMPSV3OnTimeSlicing(pod *corev1.Pod) error {
	if pod == nil {
		return nil
	}
	_, sms, _, err := nvidia.MPSV3Request(pod.Annotations)
	if err != nil {
		return fmt.Errorf("cgroup time-slicing cannot allocate pod with invalid MPS request: %w", err)
	}
	if _, optedIn := pod.Annotations[nvidia.MPSV3ComputeModeAnnotation]; optedIn || sms > 0 {
		return fmt.Errorf("cgroup time-slicing cannot allocate a pod that requires MPS compute isolation")
	}
	return nil
}

func (plugin *NvidiaDevicePlugin) cgroupUsesMPS() bool {
	return plugin.operatingMode == nvidia.CgroupMode && plugin.cgroupCompute == nvidia.CgroupComputeMPSV3
}

// publishCgroupStatus sets both status labels to the decision and removes
// any label the decision leaves empty. Status reporting is best effort and
// bounded so an unresponsive API server cannot hold up startup or Stop.
func (plugin *NvidiaDevicePlugin) publishCgroupStatus(decision nvidia.CgroupStartup) {
	ctx, cancel := context.WithTimeout(plugin.operationContext(), cgroupStatusTimeout)
	defer cancel()
	node, err := util.GetNodeWithContext(ctx, util.NodeName)
	if err != nil {
		klog.ErrorS(err, "cgroup status was not written to the node")
		return
	}
	labels := map[string]string{}
	var stale []string
	for key, value := range map[string]string{
		nvidia.CgroupFallbackLabel: decision.FallbackReason,
		nvidia.CgroupComputeLabel:  decision.Compute,
	} {
		if value != "" {
			labels[key] = value
		} else if _, ok := node.Labels[key]; ok {
			stale = append(stale, key)
		}
	}
	if len(labels) > 0 {
		if err := util.PatchNodeLabelsWithContext(ctx, node, labels); err != nil {
			klog.ErrorS(err, "cgroup status label patch failed", "labels", labels)
		}
	}
	if len(stale) > 0 {
		if err := util.RemoveNodeLabelsWithContext(ctx, node, stale...); err != nil {
			klog.ErrorS(err, "cgroup status label removal failed", "labels", stale)
		}
	}
	if decision.Err == nil {
		return
	}
	util.EmitNodeWarningEventWithContext(plugin.operationContext(), node, "CgroupBackendUnavailable", decision.Err.Error(), time.Minute)
}

// clearCgroupStatusLabels removes status left by an earlier cgroup run once
// the node selects another operating mode.
func clearCgroupStatusLabels(mode string, node *corev1.Node) {
	if mode == nvidia.CgroupMode || node == nil {
		return
	}
	var stale []string
	for _, key := range []string{nvidia.CgroupComputeLabel, nvidia.CgroupFallbackLabel} {
		if _, ok := node.Labels[key]; ok {
			stale = append(stale, key)
		}
	}
	if len(stale) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), cgroupStatusTimeout)
	defer cancel()
	if err := util.RemoveNodeLabelsWithContext(ctx, node, stale...); err != nil {
		klog.ErrorS(err, "stale cgroup status label removal failed", "mode", mode, "labels", stale)
	}
}

// clearCgroupComputeLabel removes a compute label left by an earlier successful
// start or by a start that failed after the backend was selected. Fallback
// labels stay in place so a rejected driver decision remains visible.
func (plugin *NvidiaDevicePlugin) clearCgroupComputeLabel() {
	// Use a fresh context: Start cancels runCtx while stopping a failed cycle.
	ctx, cancel := context.WithTimeout(context.Background(), cgroupStatusTimeout)
	defer cancel()
	node, err := util.GetNodeWithContext(ctx, util.NodeName)
	if err != nil {
		klog.ErrorS(err, "cgroup compute label was not cleared")
		return
	}
	if _, ok := node.Labels[nvidia.CgroupComputeLabel]; !ok {
		return
	}
	if err := util.RemoveNodeLabelsWithContext(ctx, node, nvidia.CgroupComputeLabel); err != nil {
		klog.ErrorS(err, "cgroup compute label removal failed")
	}
}

func (plugin *NvidiaDevicePlugin) validateCgroupRuntime() error {
	if !plugin.deviceListStrategies.AnyCDIEnabled() || !plugin.deviceListStrategies.AllCDIEnabled() {
		return fmt.Errorf("cgroup mode requires exclusively CDI device-list strategies")
	}
	if plugin.schedulerConfig.DeviceMemoryScaling == nil || *plugin.schedulerConfig.DeviceMemoryScaling != 1 ||
		plugin.schedulerConfig.DeviceCoreScaling == nil || *plugin.schedulerConfig.DeviceCoreScaling != 1 {
		return fmt.Errorf("cgroup mode requires memory and core scaling of 1")
	}
	if plugin.config == nil || plugin.config.Flags.Plugin.DeviceIDStrategy == nil || *plugin.config.Flags.Plugin.DeviceIDStrategy != spec.DeviceIDStrategyUUID {
		return fmt.Errorf("cgroup mode requires UUID device ID strategy")
	}
	checker, ok := plugin.cdiHandler.(interface{ ValidateMemoryLimitsHooks([]string) error })
	if !ok {
		return fmt.Errorf("CDI handler cannot validate CUDA memory hooks")
	}
	if plugin.rm == nil {
		return fmt.Errorf("cgroup mode requires the NVIDIA resource manager")
	}
	ids := plugin.uniqueDeviceIDsFromAnnotatedDeviceIDs(plugin.rm.Devices().GetIDs())
	if err := checker.ValidateMemoryLimitsHooks(ids); err != nil {
		return err
	}
	data, err := os.ReadFile(cgroupControllersFile)
	if err != nil {
		return fmt.Errorf("cgroup mode cannot read cgroup controllers: %w", err)
	}
	if err := nvidia.CgroupMemoryControllerReady(string(data)); err != nil {
		return err
	}
	return nil
}

// allocateCgroup publishes the scheduled hard memory limit through a
// per-container CDI spec and the Allocate response. No MPS server is created
// and libvgpu is not mounted. created reports whether this call wrote a new
// CDI file that Allocate must roll back if a later container fails.
func (plugin *NvidiaDevicePlugin) allocateCgroup(pod *corev1.Pod, ctr *corev1.Container, devreq device.ContainerDevices, response *kubeletdevicepluginv1beta1.ContainerAllocateResponse) (string, bool, error) {
	if ctr == nil {
		return "", false, fmt.Errorf("cgroup allocation requires a container")
	}
	if err := rejectMPSV3TimeSlicingAllocation(pod, devreq); err != nil {
		return "", false, err
	}
	// Also validate Pods that bypassed admission or did not explicitly opt in to cgroup.
	if err := nvidia.ValidateMPSV3Environment(ctr); err != nil {
		return "", false, err
	}
	limits := make([]int64, 0, len(devreq))
	for _, dev := range devreq {
		limits = append(limits, dev.Usedmem)
	}
	env, err := nvidia.CgroupHardLimitEnv(limits)
	if err != nil {
		return "", false, err
	}
	name, created, err := plugin.publishCgroupCDI(pod, ctr, env)
	if err != nil {
		return name, created, err
	}
	if response.Envs == nil {
		response.Envs = map[string]string{}
	}
	for key, value := range env {
		response.Envs[key] = value
	}
	if err := plugin.attachCgroupCDI(response, name); err != nil {
		return name, created, err
	}
	return name, created, nil
}

// rejectMPSV3TimeSlicingAllocation refuses a Pod that was scheduled for MPS
// after the node has switched to cgroup time-slicing. Time-slicing Fit writes
// Usedcores=0, so a positive core assignment also means the placement was MPS.
func rejectMPSV3TimeSlicingAllocation(pod *corev1.Pod, devreq device.ContainerDevices) error {
	if pod != nil {
		for _, key := range nvidia.MPSV3RequestAnnotations {
			if _, ok := pod.Annotations[key]; ok {
				return fmt.Errorf("cgroup time-slicing cannot allocate Pod %s/%s with MPS annotation %s", pod.Namespace, pod.Name, key)
			}
		}
	}
	for _, dev := range devreq {
		if dev.Usedcores > 0 {
			return fmt.Errorf("cgroup time-slicing cannot allocate GPU %s with core assignment %d", dev.UUID, dev.Usedcores)
		}
	}
	return nil
}
