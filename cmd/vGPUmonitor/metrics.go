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

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync/atomic"
	"time"
	"unicode/utf8"

	nv "github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/monitor/metrics"
	"github.com/Project-HAMi/HAMi/pkg/monitor/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	listerscorev1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/klog/v2"
)

// ClusterManager holds the state the vGPUMonitor's Prometheus collector reads
// from: the pod and container listers used to gather per-container GPU usage,
// and the zone label each ClusterManagerCollector is registered under via a
// wrapping Registerer.
type ClusterManager struct {
	Zone            string
	PodLister       listerscorev1.PodLister
	containerLister *nvidia.ContainerLister
	LegacyMetrics   bool
}

// ClusterManagerCollector implements the Collector interface.
type ClusterManagerCollector struct {
	ClusterManager *ClusterManager
	nvml           *gpuNVML
}

// gpuNVML contains the library calls needed to enumerate GPUs.
type gpuNVML struct {
	init          func() nvml.Return
	shutdown      func() nvml.Return
	deviceCount   func() (int, nvml.Return)
	deviceByIndex func(int) (nvml.Device, nvml.Return)
}

func (cc ClusterManagerCollector) gpuLibrary() gpuNVML {
	if cc.nvml != nil {
		return *cc.nvml
	}
	return gpuNVML{nvml.Init, nvml.Shutdown, nvml.DeviceGetCount, nvml.DeviceGetHandleByIndex}
}

// Descriptors used by the ClusterManagerCollector below.
// Metric and label names follow Prometheus naming best practices:
// https://prometheus.io/docs/practices/naming/
var (
	unknownProcessCountDesc = prometheus.NewDesc(
		"hami_host_gpu_unknown_process_count",
		"Distinct live NVML compute/graphics processes not matched to a container allocated this GPU by HAMi; omitted when the inventory fails",
		[]string{"node", "device_uuid"}, nil,
	)
	// Catches a degraded Collect that still returns HTTP 200.
	collectSuccessDesc = prometheus.NewDesc(
		"hami_vgpumonitor_collect_success",
		"Whether the last metrics collection fully succeeded (1) or any part of it failed (0); unsupported optional GPU metrics are skipped; an enabled unknown-process inventory must succeed",
		[]string{"node"}, nil,
	)

	hostGPUdesc                  = metrics.HostMemory
	hostGPUUtilizationdesc       = metrics.HostUtilization
	hostGPUMemoryUtilizationdesc = prometheus.NewDesc(
		"hami_host_gpu_memory_controller_utilization_ratio",
		"GPU memory controller utilization ratio (0-100)",
		[]string{"node", "device_index", "device_uuid", "device_type"}, nil,
	)

	hostGPUTemperaturedesc = prometheus.NewDesc(
		"hami_host_gpu_temperature_celsius",
		"GPU temperature in degrees Celsius",
		[]string{"node", "device_index", "device_uuid", "device_type"}, nil,
	)

	hostGPUPowerUsagedesc = prometheus.NewDesc(
		"hami_host_gpu_power_usage_watts",
		"GPU power draw in watts",
		[]string{"node", "device_index", "device_uuid", "device_type"}, nil,
	)

	hostGPUEccErrorsdesc = prometheus.NewDesc(
		"hami_host_gpu_ecc_errors_total",
		"Lifetime aggregate ECC errors",
		[]string{"node", "device_index", "device_uuid", "device_type", "error_type"}, nil,
	)
	ctrvGPUdesc              = metrics.ContainerMemory
	ctrvGPUlimitdesc         = metrics.ContainerMemoryLimit
	ctrDeviceUtilizationdesc = metrics.ContainerUtilization
	ctrDeviceLastKernelDesc  = prometheus.NewDesc(
		"hami_container_last_kernel_elapsed_seconds",
		"Seconds since last kernel execution in container",
		[]string{"namespace", "pod", "container", "vdevice_index", "device_uuid"}, nil,
	)
	ctrDeviceMigInfo = prometheus.NewDesc(
		"hami_mig_device_info",
		"MIG runtime identity for a container allocation",
		[]string{"namespace", "pod", "container", "vdevice_index", "device_uuid", "mig_uuid", "profile", "gpu_instance_id", "compute_instance_id"}, nil,
	)
	ctrDeviceMemoryContextDesc = prometheus.NewDesc(
		"hami_vgpu_memory_context_bytes",
		"Container device memory context size in bytes",
		[]string{"namespace", "pod", "container", "vdevice_index", "device_uuid"}, nil,
	)

	ctrDeviceMemoryModuleDesc = prometheus.NewDesc(
		"hami_vgpu_memory_module_bytes",
		"Container device memory module size in bytes",
		[]string{"namespace", "pod", "container", "vdevice_index", "device_uuid"}, nil,
	)

	ctrDeviceMemoryBufferDesc = prometheus.NewDesc(
		"hami_vgpu_memory_buffer_bytes",
		"Container device memory buffer size in bytes",
		[]string{"namespace", "pod", "container", "vdevice_index", "device_uuid"}, nil,
	)

	ctrDeviceMemoryLimitRefusalsDesc = prometheus.NewDesc(
		"hami_vgpu_memory_limit_refusals_total",
		"Container device memory allocations refused by the vGPU memory limit",
		[]string{"namespace", "pod", "container", "vdevice_index", "device_uuid"}, nil,
	)
)

// Legacy metric descriptors (populated only when --legacy-metrics is enabled).
var (
	legacyHostGPUdesc              *prometheus.Desc
	legacyHostGPUUtilizationdesc   *prometheus.Desc
	legacyCtrvGPUdesc              *prometheus.Desc
	legacyCtrvGPUlimitdesc         *prometheus.Desc
	legacyCtrDeviceMemorydesc      *prometheus.Desc
	legacyCtrDeviceUtilizationdesc *prometheus.Desc
	legacyCtrDeviceLastKernelDesc  *prometheus.Desc
	legacyCtrDeviceMigInfo         *prometheus.Desc
)

func initLegacyDescriptors() {
	legacyHostGPUdesc = prometheus.NewDesc(
		"HostGPUMemoryUsage",
		"GPU device memory usage",
		[]string{"nodeid", "deviceidx", "deviceuuid", "devicetype"}, nil,
	)
	legacyHostGPUUtilizationdesc = prometheus.NewDesc(
		"HostCoreUtilization",
		"GPU core utilization",
		[]string{"nodeid", "deviceidx", "deviceuuid", "devicetype"}, nil,
	)
	legacyCtrvGPUdesc = prometheus.NewDesc(
		"vGPU_device_memory_usage_in_bytes",
		"vGPU device usage",
		[]string{"podnamespace", "podname", "ctrname", "vdeviceid", "deviceuuid"}, nil,
	)
	legacyCtrvGPUlimitdesc = prometheus.NewDesc(
		"vGPU_device_memory_limit_in_bytes",
		"vGPU device limit",
		[]string{"podnamespace", "podname", "ctrname", "vdeviceid", "deviceuuid"}, nil,
	)
	legacyCtrDeviceMemorydesc = prometheus.NewDesc(
		"Device_memory_desc_of_container",
		"Container device memory description",
		[]string{"podnamespace", "podname", "ctrname", "vdeviceid", "deviceuuid", "context", "module", "data", "offset"}, nil,
	)
	legacyCtrDeviceUtilizationdesc = prometheus.NewDesc(
		"Device_utilization_desc_of_container",
		"Container device utilization description",
		[]string{"podnamespace", "podname", "ctrname", "vdeviceid", "deviceuuid"}, nil,
	)
	legacyCtrDeviceLastKernelDesc = prometheus.NewDesc(
		"Device_last_kernel_of_container",
		"Container device last kernel description",
		[]string{"podnamespace", "podname", "ctrname", "vdeviceid", "deviceuuid"}, nil,
	)
	legacyCtrDeviceMigInfo = prometheus.NewDesc(
		"MigInfo",
		"Mig device information for container",
		[]string{"podnamespace", "podname", "ctrname", "vdeviceid", "deviceuuid", "instanceid"}, nil,
	)
}

func sendLegacyMetric(ch chan<- prometheus.Metric, desc *prometheus.Desc, valueType prometheus.ValueType, value float64, labels ...string) {
	if desc == nil {
		return
	}
	if err := sendMetric(ch, desc, valueType, value, labels...); err != nil {
		klog.V(4).Infof("Failed to send legacy metric: %v", err)
	}
}

// Describe sends all the metrics descriptors that the collector might use.
// These descriptors are used by the Prometheus registry to register the metrics.
func (cc ClusterManagerCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- unknownProcessCountDesc
	ch <- collectSuccessDesc
	ch <- hostGPUdesc
	ch <- ctrvGPUdesc
	ch <- ctrvGPUlimitdesc
	ch <- hostGPUUtilizationdesc
	ch <- hostGPUMemoryUtilizationdesc
	ch <- hostGPUTemperaturedesc
	ch <- hostGPUPowerUsagedesc
	ch <- hostGPUEccErrorsdesc
	ch <- ctrDeviceUtilizationdesc
	ch <- ctrDeviceLastKernelDesc
	ch <- ctrDeviceMigInfo
	ch <- ctrDeviceMemoryContextDesc
	ch <- ctrDeviceMemoryModuleDesc
	ch <- ctrDeviceMemoryBufferDesc
	ch <- ctrDeviceMemoryLimitRefusalsDesc

	if cc.ClusterManager.LegacyMetrics {
		ch <- legacyHostGPUdesc
		ch <- legacyHostGPUUtilizationdesc
		ch <- legacyCtrvGPUdesc
		ch <- legacyCtrvGPUlimitdesc
		ch <- legacyCtrDeviceMemorydesc
		ch <- legacyCtrDeviceUtilizationdesc
		ch <- legacyCtrDeviceLastKernelDesc
		ch <- legacyCtrDeviceMigInfo
	}
}

// Collect gathers GPU, pod, and container metrics on each scrape and sends them
// to the provided channel. It may be called concurrently, so the collection
// helpers it calls must be concurrency-safe.
func (cc ClusterManagerCollector) Collect(ch chan<- prometheus.Metric) {
	klog.Info("Starting to collect metrics for vGPUMonitor")
	if cc.standingBy() {
		// Local NVML on a chart-managed lupine server cannot name the remote
		// clients. Emit no series, including collect success: a success gauge
		// with no GPU samples looks like an idle node.
		klog.V(4).Info("vGPUmonitor idle on lupine server node")
		return
	}
	success := 1.0
	if os.Getenv("HAMI_MONITOR_UNKNOWN_PROCESSES") == "true" {
		counts, err := cc.ClusterManager.containerLister.UnknownProcessCounts()
		if err != nil {
			klog.Errorf("Unknown GPU process inventory: %v", err)
			success = 0
		}
		if err := emitUnknownProcessCounts(ch, counts); err != nil {
			klog.Errorf("Failed to emit unknown GPU process counts: %v", err)
			success = 0
		}
	}

	// Collect GPU information
	if err := cc.collectGPUInfo(ch); err != nil {
		klog.Errorf("Failed to collect GPU info: %v", err)
		success = 0
	}

	// Collect Pod and Container information
	if err := cc.collectPodAndContainerInfo(ch); err != nil {
		klog.Errorf("Failed to collect Pod and Container info: %v", err)
		success = 0
	}

	// Collect Pod and Container Mig information
	if err := cc.collectPodAndContainerMigInfo(ch); err != nil {
		klog.Errorf("Failed to collect Pod and Container Mig info: %v", err)
		success = 0
	}

	if err := sendMetric(ch, collectSuccessDesc, prometheus.GaugeValue, success, os.Getenv(util.NodeNameEnvName)); err != nil {
		klog.Errorf("Failed to send collect success metric: %v", err)
	}

	klog.Info("Finished collecting metrics for vGPUMonitor")
}

func (cc ClusterManagerCollector) standingBy() bool {
	if cc.ClusterManager == nil || cc.ClusterManager.containerLister == nil {
		return false
	}
	return cc.ClusterManager.containerLister.OnLupineServer(context.Background())
}

func (cc ClusterManagerCollector) collectGPUInfo(ch chan<- prometheus.Metric) error {
	if err := cc.initNVML(); err != nil {
		return err
	}
	defer cc.gpuLibrary().shutdown()

	devnum, err := cc.getDeviceCount()
	if err != nil {
		return err
	}

	var errs []error
	for ii := range devnum {
		if err := cc.collectGPUDeviceMetrics(ch, ii); err != nil {
			errs = append(errs, fmt.Errorf("GPU device %d: %w", ii, err))
		}
	}
	return errors.Join(errs...)
}

func (cc ClusterManagerCollector) initNVML() error {
	nvret := cc.gpuLibrary().init()
	if nvret != nvml.SUCCESS {
		return fmt.Errorf("nvml Init err: %s", nvml.ErrorString(nvret))
	}
	return nil
}

func (cc ClusterManagerCollector) getDeviceCount() (int, error) {
	devnum, nvret := cc.gpuLibrary().deviceCount()
	if nvret != nvml.SUCCESS {
		return 0, fmt.Errorf("nvml GetDeviceCount err: %s", nvml.ErrorString(nvret))
	}
	return devnum, nil
}

// gpuDeviceIdentity holds the per-device labels shared by every metric
// collector for one GPU: the node name, and the UUID/name NVML reports for
// the device. Resolved once per device per scrape by resolveGPUDeviceIdentity
// and passed down, instead of each collector independently calling
// hdev.GetUUID()/hdev.GetName() and re-checking the node name env var.
type gpuDeviceIdentity struct {
	nodeName   string
	uuid       string
	deviceName string
}

func (cc ClusterManagerCollector) resolveGPUDeviceIdentity(hdev nvml.Device) (gpuDeviceIdentity, error) {
	nodeName := os.Getenv(util.NodeNameEnvName)
	if nodeName == "" {
		return gpuDeviceIdentity{}, fmt.Errorf("node name environment variable %s is not set", util.NodeNameEnvName)
	}

	uuid, nvret := hdev.GetUUID()
	if nvret != nvml.SUCCESS {
		return gpuDeviceIdentity{}, fmt.Errorf("nvml GetUUID err: %s", nvml.ErrorString(nvret))
	}

	deviceName, nvret := hdev.GetName()
	if nvret != nvml.SUCCESS {
		return gpuDeviceIdentity{}, fmt.Errorf("nvml GetName err: %s", nvml.ErrorString(nvret))
	}

	return gpuDeviceIdentity{
		nodeName:   nodeName,
		uuid:       uuid,
		deviceName: nv.NormalizeDeviceModel(deviceName),
	}, nil
}

func (cc ClusterManagerCollector) collectGPUDeviceMetrics(ch chan<- prometheus.Metric, index int) error {
	hdev, nvret := cc.gpuLibrary().deviceByIndex(index)
	if nvret != nvml.SUCCESS {
		return fmt.Errorf("nvml DeviceGetHandleByIndex err: %s", nvml.ErrorString(nvret))
	}

	return cc.collectGPUDeviceMetricsForDevice(ch, hdev, index)
}

func (cc ClusterManagerCollector) collectGPUDeviceMetricsForDevice(ch chan<- prometheus.Metric, hdev nvml.Device, index int) error {
	identity, err := cc.resolveGPUDeviceIdentity(hdev)
	if err != nil {
		return err
	}

	// Keep collecting independent metrics even if one NVML query fails.
	var errs []error
	for _, collect := range []func(chan<- prometheus.Metric, nvml.Device, int, gpuDeviceIdentity) error{
		cc.collectGPUMemoryMetrics, cc.collectGPUUtilizationMetrics,
		cc.collectGPUTemperatureMetrics, cc.collectGPUPowerMetrics, cc.collectGPUEccErrorMetrics,
	} {
		if err := collect(ch, hdev, index, identity); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (cc ClusterManagerCollector) collectGPUMemoryMetrics(ch chan<- prometheus.Metric, hdev nvml.Device, index int, identity gpuDeviceIdentity) error {
	memory, ret := hdev.GetMemoryInfo()
	if ret == nvml.ERROR_NOT_SUPPORTED {
		klog.V(3).Infof("Memory metrics not supported for device %d (unified memory architecture), skipping", index)
		return nil
	}
	if ret != nvml.SUCCESS {
		return fmt.Errorf("nvml get memory error ret=%d", ret)
	}

	if err := sendMetric(ch, hostGPUdesc, prometheus.GaugeValue, float64(memory.Used), identity.nodeName, fmt.Sprint(index), identity.uuid, identity.deviceName); err != nil {
		klog.Errorf("Failed to send hostGPUdesc metric: %v", err)
	}

	sendLegacyMetric(ch, legacyHostGPUdesc, prometheus.GaugeValue, float64(memory.Used), identity.nodeName, fmt.Sprint(index), identity.uuid, identity.deviceName)

	return nil
}

// collectGPUUtilizationMetrics emits the GPU core and memory-controller
// utilization gauges for hdev, labeled with node/device identity.
func (cc ClusterManagerCollector) collectGPUUtilizationMetrics(ch chan<- prometheus.Metric, hdev nvml.Device, index int, identity gpuDeviceIdentity) error {
	utilRates, nvret := hdev.GetUtilizationRates()
	if nvret == nvml.ERROR_NOT_SUPPORTED {
		klog.V(3).Infof("GPU utilization metrics not supported for device %d, skipping", index)
		return nil
	}
	if nvret != nvml.SUCCESS {
		return fmt.Errorf("nvml GetUtilizationRates err: %s", nvml.ErrorString(nvret))
	}

	if err := sendMetric(ch, hostGPUUtilizationdesc, prometheus.GaugeValue, float64(utilRates.Gpu), identity.nodeName, fmt.Sprint(index), identity.uuid, identity.deviceName); err != nil {
		klog.Errorf("Failed to send hostGPUUtilizationdesc metric: %v", err)
	}

	sendLegacyMetric(ch, legacyHostGPUUtilizationdesc, prometheus.GaugeValue, float64(utilRates.Gpu), identity.nodeName, fmt.Sprint(index), identity.uuid, identity.deviceName)

	if err := sendMetric(ch, hostGPUMemoryUtilizationdesc, prometheus.GaugeValue,
		float64(utilRates.Memory),
		identity.nodeName, fmt.Sprint(index), identity.uuid, identity.deviceName,
	); err != nil {
		return fmt.Errorf("nvml send memory controller utilization: %w", err)
	}

	return nil
}

func (cc ClusterManagerCollector) collectGPUTemperatureMetrics(ch chan<- prometheus.Metric, hdev nvml.Device, index int, identity gpuDeviceIdentity) error {
	temp, nvret := hdev.GetTemperature(nvml.TEMPERATURE_GPU)
	if nvret == nvml.ERROR_NOT_SUPPORTED {
		klog.V(3).Infof("Temperature metrics not supported for device %d, skipping", index)
		return nil
	}
	if nvret != nvml.SUCCESS {
		return fmt.Errorf("nvml GetTemperature err: %s", nvml.ErrorString(nvret))
	}

	if err := sendMetric(ch, hostGPUTemperaturedesc, prometheus.GaugeValue, float64(temp), identity.nodeName, fmt.Sprint(index), identity.uuid, identity.deviceName); err != nil {
		klog.Errorf("Failed to send hostGPUTemperaturedesc metric: %v", err)
	}

	return nil
}

func (cc ClusterManagerCollector) collectGPUPowerMetrics(ch chan<- prometheus.Metric, hdev nvml.Device, index int, identity gpuDeviceIdentity) error {
	// GetPowerUsage returns milliwatts; convert to watts.
	powerMilliwatts, nvret := hdev.GetPowerUsage()
	if nvret == nvml.ERROR_NOT_SUPPORTED {
		klog.V(3).Infof("Power usage metrics not supported for device %d, skipping", index)
		return nil
	}
	if nvret != nvml.SUCCESS {
		return fmt.Errorf("nvml GetPowerUsage err: %s", nvml.ErrorString(nvret))
	}

	if err := sendMetric(ch, hostGPUPowerUsagedesc, prometheus.GaugeValue, float64(powerMilliwatts)/1000.0, identity.nodeName, fmt.Sprint(index), identity.uuid, identity.deviceName); err != nil {
		klog.Errorf("Failed to send hostGPUPowerUsagedesc metric: %v", err)
	}

	return nil
}

func (cc ClusterManagerCollector) collectGPUEccErrorMetrics(ch chan<- prometheus.Metric, hdev nvml.Device, index int, identity gpuDeviceIdentity) error {
	var errs []error
	for _, entry := range []struct {
		errorType nvml.MemoryErrorType
		label     string
	}{
		{nvml.MEMORY_ERROR_TYPE_CORRECTED, "corrected"},
		{nvml.MEMORY_ERROR_TYPE_UNCORRECTED, "uncorrected"},
	} {
		count, nvret := hdev.GetTotalEccErrors(entry.errorType, nvml.AGGREGATE_ECC)
		if nvret == nvml.ERROR_NOT_SUPPORTED {
			klog.V(3).Infof("ECC %s error metrics not supported for device %d, skipping", entry.label, index)
			continue
		}
		if nvret != nvml.SUCCESS {
			errs = append(errs, fmt.Errorf("nvml GetTotalEccErrors (%s) for device %d: %s", entry.label, index, nvml.ErrorString(nvret)))
			continue
		}

		if err := sendMetric(ch, hostGPUEccErrorsdesc, prometheus.CounterValue, float64(count), identity.nodeName, fmt.Sprint(index), identity.uuid, identity.deviceName, entry.label); err != nil {
			klog.Errorf("Failed to send hostGPUEccErrorsdesc metric: %v", err)
		}
	}

	return errors.Join(errs...)
}

var (
	// newProcessInventory is replaced in tests.
	newProcessInventory        = nvidia.NewProcessInventory
	inventoryUnavailableLogged atomic.Bool

	// cgroupMemoryUsages is replaced in tests.
	cgroupMemoryUsages = (*nvidia.ContainerLister).CgroupMemoryUsages
)

// assignedPods returns the pods the scheduler placed on node. It labels them
// with the node name, except when the name is too long for a label value, and
// then names the node in the annotation only.
func assignedPods(lister listerscorev1.PodLister, node string) ([]*corev1.Pod, error) {
	pods, err := lister.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(pods, func(pod *corev1.Pod) bool {
		return pod.Labels[util.AssignedNodeAnnotations] != node && pod.Annotations[util.AssignedNodeAnnotations] != node
	}), nil
}

func (cc ClusterManagerCollector) collectPodAndContainerInfo(ch chan<- prometheus.Metric) error {
	nodeName := os.Getenv(util.NodeNameEnvName)
	if nodeName == "" {
		return fmt.Errorf("node name environment variable %s is not set", util.NodeNameEnvName)
	}

	pods, err := assignedPods(cc.ClusterManager.PodLister, nodeName)
	if err != nil {
		klog.Errorf("Failed to list pods for node %s: %v", nodeName, err)
		return fmt.Errorf("failed to list pods: %w", err)
	}

	monitored, err := cc.collectMonitoredContainers(ch, pods)
	// Without the lister's lock, because this can read the node from the API server.
	return errors.Join(err, cc.collectCgroupContainers(ch, pods, monitored))
}

// collectMonitoredContainers reports the containers the lister monitors and
// returns their "{podUID}_{containerName}" keys.
func (cc ClusterManagerCollector) collectMonitoredContainers(ch chan<- prometheus.Metric, pods []*corev1.Pod) (map[string]struct{}, error) {
	// Update() can run concurrently on its own resync timer and munmap a
	// container's backing memory while removing it from the map. c.Info is
	// backed by that same mmap'd memory, so holding the lister's lock for
	// the whole read-and-scrape below keeps it alive for as long as we
	// dereference it - the same use-after-unmap hazard loadCache's error
	// path guards against, just on the read side instead of the write side.
	cc.ClusterManager.containerLister.Lock()
	defer cc.ClusterManager.containerLister.UnLock()

	inventory, err := newProcessInventory()
	if err != nil {
		// Without hostPID this fails on every collection: say it once per outage.
		if inventoryUnavailableLogged.CompareAndSwap(false, true) {
			klog.Infof("Not checking HAMi-core slots for exited processes: %v", err)
		} else {
			klog.V(5).Infof("Not checking HAMi-core slots for exited processes: %v", err)
		}
	} else {
		inventoryUnavailableLogged.Store(false)
		defer inventory.Close()
	}

	containers := cc.ClusterManager.containerLister.ListContainers()
	containerMap := make(map[string][]*nvidia.ContainerUsage) // podUID -> containers
	monitored := make(map[string]struct{}, len(containers))
	for _, c := range containers {
		if c.Info != nil && c.PodUID != "" {
			containerMap[c.PodUID] = append(containerMap[c.PodUID], c)
			monitored[c.PodUID+"_"+c.ContainerName] = struct{}{}
		}
	}

	nowSec := time.Now().Unix()
	failed := 0

	// Iterate through each Pod
	for _, pod := range pods {
		// Skip terminated pods (Succeeded or Failed): they no longer hold their devices.
		if util.IsPodInTerminatedState(pod) {
			klog.V(5).Infof("Skipping terminated pod %s/%s", pod.Namespace, pod.Name)
			continue
		}
		podContainers, found := containerMap[string(pod.UID)]
		if !found {
			klog.V(5).Infof("No containers found for pod %s/%s", pod.Namespace, pod.Name)
			continue
		}

		klog.V(5).Infof("Processing Pod %s/%s", pod.Namespace, pod.Name)

		// Iterate through each container in the Pod (both regular and init containers)
		allContainers := make([]corev1.Container, 0, len(pod.Spec.InitContainers)+len(pod.Spec.Containers))
		allContainers = append(allContainers, pod.Spec.InitContainers...)
		allContainers = append(allContainers, pod.Spec.Containers...)
		for _, ctr := range allContainers {
			// Find the matching container
			for _, c := range podContainers {
				if c.ContainerName == ctr.Name {
					klog.V(5).Infof("Processing Container %s in Pod %s/%s", ctr.Name, pod.Namespace, pod.Name)
					c = c.ForPod(pod)
					if inventory != nil {
						if live, err := inventory.LiveUsage(c, pod); err != nil {
							klog.Warningf("Not checking HAMi-core slots of container %s in Pod %s/%s for exited processes: %v", ctr.Name, pod.Namespace, pod.Name, err)
						} else {
							usage := *c
							usage.Info = live
							c = &usage
						}
					}
					if err := cc.collectContainerMetrics(ch, pod, ctr, c, nowSec); err != nil {
						klog.Errorf("Failed to collect metrics for container %s in Pod %s/%s: %v", ctr.Name, pod.Namespace, pod.Name, err)
						failed++
					}
					break // Exit the inner loop after finding the matching container
				}
			}
		}
	}

	klog.V(4).Infof("Finished collecting metrics for %d pods", len(pods))
	if failed > 0 {
		return monitored, fmt.Errorf("failed to collect metrics for %d containers", failed)
	}
	return monitored, nil
}

// collectCgroupContainers reports the containers the cgroup backend limits and
// the lister does not monitor. Only their memory is known: the other container
// metrics come from HAMi-core, which does not run in them.
func (cc ClusterManagerCollector) collectCgroupContainers(ch chan<- prometheus.Metric, pods []*corev1.Pod, monitored map[string]struct{}) error {
	usages, err := cgroupMemoryUsages(cc.ClusterManager.containerLister, pods, monitored)
	errs := []error{err}
	for _, u := range usages {
		errs = append(errs, sendContainerMemory(ch, u.Used, u.Limit, u.Pod.Namespace, u.Pod.Name, u.Container, fmt.Sprint(u.Index), u.UUID))
	}
	return errors.Join(errs...)
}

// sendContainerMemory sends the memory a container uses on one GPU and its limit.
func sendContainerMemory(ch chan<- prometheus.Metric, used, limit uint64, labels ...string) error {
	if err := sendMetric(ch, ctrvGPUdesc, prometheus.GaugeValue, float64(used), labels...); err != nil {
		klog.Errorf("Failed to send memoryTotal metric: %v", err)
		return err
	}
	sendLegacyMetric(ch, legacyCtrvGPUdesc, prometheus.GaugeValue, float64(used), labels...)

	if err := sendMetric(ch, ctrvGPUlimitdesc, prometheus.GaugeValue, float64(limit), labels...); err != nil {
		klog.Errorf("Failed to send memoryLimit metric: %v", err)
		return err
	}
	sendLegacyMetric(ch, legacyCtrvGPUlimitdesc, prometheus.GaugeValue, float64(limit), labels...)
	return nil
}

// limitRefusalReader is implemented by usage that records allocations refused
// by the memory limit (HAMi-core 1.3 and later).
type limitRefusalReader interface {
	DeviceMemoryLimitRefusals(idx int) (uint64, bool)
}

func (cc ClusterManagerCollector) collectContainerMetrics(ch chan<- prometheus.Metric, pod *corev1.Pod, ctr corev1.Container, c *nvidia.ContainerUsage, nowSec int64) error {
	// Validate inputs
	if c == nil || c.Info == nil {
		klog.Errorf("Container or ContainerInfo is nil for Pod %s/%s, Container %s", pod.Namespace, pod.Name, ctr.Name)
		return fmt.Errorf("container or container info is nil")
	}

	// Iterate through each device
	for i := range c.Info.DeviceNum() {
		if !c.Info.IsValidUUID(i) {
			klog.Warningf("Device %d in Pod %s/%s, Container %s UUID not yet initialised; skipping until next scrape", i, pod.Namespace, pod.Name, ctr.Name)
			continue
		}
		uuid := c.Info.DeviceUUID(i)[0:40]
		if !utf8.ValidString(uuid) {
			klog.Warningf("Device %d in Pod %s/%s, Container %s has invalid UTF-8 UUID; skipping until next scrape", i, pod.Namespace, pod.Name, ctr.Name)
			continue
		}

		// Collect device metrics
		memoryTotal := c.Info.DeviceMemoryTotal(i)
		memoryLimit := c.Info.DeviceMemoryLimit(i)
		memoryContextSize := c.Info.DeviceMemoryContextSize(i)
		memoryModuleSize := c.Info.DeviceMemoryModuleSize(i)
		memoryBufferSize := c.Info.DeviceMemoryBufferSize(i)
		smUtil := c.Info.DeviceSmUtil(i)
		lastKernelTime := c.Info.LastKernelTime()

		labels := []string{pod.Namespace, pod.Name, ctr.Name, fmt.Sprint(i), uuid}

		if err := sendContainerMemory(ch, memoryTotal, memoryLimit, labels...); err != nil {
			return err
		}

		memoryOffset := memoryTotal - memoryContextSize - memoryModuleSize - memoryBufferSize
		memoryLabels := append(labels, fmt.Sprint(memoryContextSize), fmt.Sprint(memoryModuleSize), fmt.Sprint(memoryBufferSize), fmt.Sprint(memoryOffset))
		sendLegacyMetric(ch, legacyCtrDeviceMemorydesc, prometheus.GaugeValue, float64(memoryTotal), memoryLabels...)

		if err := sendMetric(ch, ctrDeviceUtilizationdesc, prometheus.GaugeValue, float64(smUtil), labels...); err != nil {
			klog.Errorf("Failed to send device utilization desc: %v", err)
			return err
		}
		sendLegacyMetric(ch, legacyCtrDeviceUtilizationdesc, prometheus.GaugeValue, float64(smUtil), labels...)

		if err := sendMetric(ch, ctrDeviceMemoryContextDesc, prometheus.GaugeValue, float64(memoryContextSize), labels...); err != nil {
			klog.Errorf("Failed to send Device Memory context size metric: %v", err)
			return err
		}
		if err := sendMetric(ch, ctrDeviceMemoryModuleDesc, prometheus.GaugeValue, float64(memoryModuleSize), labels...); err != nil {
			klog.Errorf("Failed to send Device Memory module size metric: %v", err)
			return err
		}
		if err := sendMetric(ch, ctrDeviceMemoryBufferDesc, prometheus.GaugeValue, float64(memoryBufferSize), labels...); err != nil {
			klog.Errorf("Failed to send Device Memory buffer size metric: %v", err)
			return err
		}
		if r, ok := c.Info.(limitRefusalReader); ok {
			if refusals, recorded := r.DeviceMemoryLimitRefusals(i); recorded {
				if err := sendMetric(ch, ctrDeviceMemoryLimitRefusalsDesc, prometheus.CounterValue, float64(refusals), labels...); err != nil {
					klog.Errorf("Failed to send Device Memory limit refusals metric: %v", err)
					return err
				}
			}
		}

		if lastKernelTime > 0 {
			lastSec := max(nowSec-lastKernelTime, 0)
			if err := sendMetric(ch, ctrDeviceLastKernelDesc, prometheus.GaugeValue, float64(lastSec), labels...); err != nil {
				klog.Errorf("Failed to send last kernel time metric: %v", err)
				return err
			}
			sendLegacyMetric(ch, legacyCtrDeviceLastKernelDesc, prometheus.GaugeValue, float64(lastSec), labels...)
		}
	}

	klog.V(5).Infof("Successfully collected metrics for Pod %s/%s, Container %s", pod.Namespace, pod.Name, ctr.Name)
	return nil
}

func (cc ClusterManagerCollector) collectPodAndContainerMigInfo(ch chan<- prometheus.Metric) error {
	nodeName := os.Getenv(util.NodeNameEnvName)
	if nodeName == "" {
		return fmt.Errorf("node name environment variable %s is not set", util.NodeNameEnvName)
	}

	pods, err := assignedPods(cc.ClusterManager.PodLister, nodeName)
	if err != nil {
		klog.Errorf("Failed to list pods for node %s: %v", nodeName, err)
		return fmt.Errorf("failed to list pods: %w", err)
	}
	failed := 0
	for _, pod := range pods {
		// Skip terminated pods (Succeeded or Failed): they no longer hold their devices.
		if util.IsPodInTerminatedState(pod) {
			klog.V(5).Infof("Skipping terminated pod %s/%s", pod.Namespace, pod.Name)
			continue
		}
		allocations, err := nv.DecodeMigAllocations(pod.Annotations[nv.MigAllocationsAnnotation])
		if err != nil {
			klog.Errorf("failed to decode MIG allocations for pod %s/%s: %v", pod.Namespace, pod.Name, err)
			failed++
			continue
		}
		for _, allocation := range allocations {
			if allocation.MigUUID == "" || allocation.GPUInstanceID == nil || allocation.ComputeInstanceID == nil {
				continue
			}
			containerName, ok := migAllocationContainerName(pod, allocation.ContainerIndex)
			if !ok {
				klog.Errorf("MIG allocation container index %d out of range for Pod %s/%s", allocation.ContainerIndex, pod.Namespace, pod.Name)
				failed++
				continue
			}
			metricLabels := []string{
				pod.Namespace,
				pod.Name,
				containerName,
				fmt.Sprint(allocation.DeviceIndex),
				allocation.GPUUUID,
				allocation.MigUUID,
				allocation.Profile,
				fmt.Sprint(*allocation.GPUInstanceID),
				fmt.Sprint(*allocation.ComputeInstanceID),
			}
			if err := sendMetric(ch, ctrDeviceMigInfo, prometheus.GaugeValue, 1, metricLabels...); err != nil {
				return fmt.Errorf("send MIG info metric for pod %s/%s: %w", pod.Namespace, pod.Name, err)
			}
			sendLegacyMetric(ch, legacyCtrDeviceMigInfo, prometheus.GaugeValue, 1,
				pod.Namespace, pod.Name, containerName, fmt.Sprint(allocation.DeviceIndex), allocation.GPUUUID, fmt.Sprint(*allocation.GPUInstanceID))
		}
	}
	if failed > 0 {
		return fmt.Errorf("failed to report MIG allocations of %d pods or containers", failed)
	}
	return nil
}

func migAllocationContainerName(pod *corev1.Pod, containerIndex int) (string, bool) {
	if containerIndex < 0 {
		return "", false
	}
	if containerIndex < len(pod.Spec.InitContainers) {
		return pod.Spec.InitContainers[containerIndex].Name, true
	}
	containerIndex -= len(pod.Spec.InitContainers)
	if containerIndex >= len(pod.Spec.Containers) {
		return "", false
	}
	return pod.Spec.Containers[containerIndex].Name, true
}

func sendMetric(ch chan<- prometheus.Metric, desc *prometheus.Desc, valueType prometheus.ValueType, value float64, labels ...string) error {
	metric, err := prometheus.NewConstMetric(desc, valueType, value, labels...)
	if err != nil {
		return fmt.Errorf("failed to create metric: %w", err)
	}
	ch <- metric
	return nil
}

// NewClusterManager creates a ClusterManager for the given zone, backs its pod
// lookups with the container lister's pod informer, and registers its collector
// with reg through a wrapping Registerer that adds the zone as a label.
//
// Both collectors below narrow their pod lookups to this node, so they reuse the
// informer ContainerLister already runs. It is scoped with a spec.nodeName field
// selector and is waited on before use, unlike the cluster-wide unsynced informer
// this used to start on every node in addition to that one.
//
// The scheduler writes the hami.io/vgpu-node label the collectors select on, and
// the kubelet sets spec.nodeName, so between those two writes a pod carries the
// label without matching the field selector yet. collectPodAndContainerInfo is
// unaffected because it needs a running container anyway, while
// collectPodAndContainerMigInfo reads annotations alone and so skips such a pod
// for the rest of that scrape. It is picked up on the next one.
func NewClusterManager(zone string, reg prometheus.Registerer, containerLister *nvidia.ContainerLister, legacyMetrics bool) *ClusterManager {
	if legacyMetrics {
		initLegacyDescriptors()
	}
	if containerLister == nil || containerLister.PodLister() == nil {
		// NewContainerLister always initializes the informer, so this only
		// happens if a caller builds a ContainerLister by hand. Fail here
		// rather than nil panic on the first scrape.
		klog.Error("container lister has no pod lister; not registering the vGPUmonitor collector")
		return nil
	}
	c := &ClusterManager{
		Zone:            zone,
		containerLister: containerLister,
		LegacyMetrics:   legacyMetrics,
		PodLister:       containerLister.PodLister(),
	}

	cc := ClusterManagerCollector{ClusterManager: c}
	prometheus.WrapRegistererWith(prometheus.Labels{"zone": zone}, reg).MustRegister(cc)
	return c
}

// emitUnknownProcessCounts emits only successful device inventories, including
// explicit zeroes. Failed inventories are absent from counts.
func emitUnknownProcessCounts(ch chan<- prometheus.Metric, counts []nvidia.UnknownProcessCount) error {
	for _, count := range counts {
		if err := sendMetric(ch, unknownProcessCountDesc, prometheus.GaugeValue, float64(count.Count), os.Getenv(util.NodeNameEnvName), count.UUID); err != nil {
			return err
		}
	}
	return nil
}
