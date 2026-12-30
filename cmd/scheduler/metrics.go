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
	"fmt"
	"math"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	klog "k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/googletpu"
	"github.com/Project-HAMi/HAMi/pkg/device/remotegpu"
	versionmetrics "github.com/Project-HAMi/HAMi/pkg/metrics"
	schedulerpkg "github.com/Project-HAMi/HAMi/pkg/scheduler"
	"github.com/Project-HAMi/HAMi/pkg/util/leaderelection"
)

type ClusterManager struct {
	Zone          string
	LegacyMetrics bool
}

type schedulerMetricsProvider interface {
	InspectAllNodesUsage() *map[string]*schedulerpkg.NodeUsage
	InspectReservedMemory() map[string]map[string]int64
	GetQuotaManager() *device.QuotaManager
	GetPodManager() *device.PodManager
	// GetLeaderManager returns the leader election manager so the collector
	// can emit hami_scheduler_is_leader without importing the scheduler package
	// directly in metrics.go.
	GetLeaderManager() leaderelection.LeaderManager
	// GetAllocationMetrics returns the scheduler outcome counters.
	GetAllocationMetrics() *versionmetrics.SchedulerOutcomeMetrics
	// IsSynced reports whether the scheduler's internal cache has completed at
	// least one successful sync and is ready to serve scheduling requests.
	IsSynced() bool
	// LastSyncSuccessTime returns the Unix time of the last successful sync, or 0 if there is none.
	LastSyncSuccessTime() int64
}

// ClusterManagerCollector implements the Collector interface.
type ClusterManagerCollector struct {
	ClusterManager  *ClusterManager
	metricsProvider schedulerMetricsProvider
}

const normalizedCoreLimit = 100

// normalizeCoreMetrics converts AMD physical CU counts, and the core bit masks
// of backends that implement device.CoreMaskAccounting, to the percentage unit
// used by HAMi's core ratio metrics. Other devices keep their existing metric
// values.
func normalizeCoreMetrics(deviceType string, total, allocated int64) (float64, float64) {
	if accounting, ok := device.GetDevices()[deviceType].(device.CoreMaskAccounting); ok {
		total, allocated = accounting.CountAllocatedCores(total), accounting.CountAllocatedCores(allocated)
	} else if !strings.HasPrefix(strings.ToUpper(deviceType), "AMD") {
		return float64(total), float64(allocated)
	}
	if total <= 0 {
		return float64(total), float64(allocated)
	}
	return normalizedCoreLimit, math.Ceil(float64(allocated) / float64(total) * normalizedCoreLimit)
}

// deviceMeta holds the per-device fields the container-level collector needs to
// normalize core metrics. It is deliberately a value type: the collector only
// reads these two scalars, so the index does not retain the snapshot's devices.
type deviceMeta struct {
	totalcore  int64
	deviceType string
}

// newDeviceMetaIndex indexes every device in the snapshot by UUID so the
// container-level collector can resolve a device in constant time. Without it,
// each allocated container device triggers a fresh scan of every node's device
// list, making a scrape cost O(allocated devices x nodes x devices per node).
//
// The index is node-agnostic, matching the lookup it replaces: a UUID resolves
// regardless of which node advertises it. A UUID advertised by more than one
// node keeps the first entry encountered, as the scan did by returning on its
// first match.
func newDeviceMetaIndex(nu *map[string]*schedulerpkg.NodeUsage) map[string]deviceMeta {
	total := 0
	for _, ni := range *nu {
		total += len(ni.Devices.DeviceLists)
	}
	index := make(map[string]deviceMeta, total)
	for _, ni := range *nu {
		for _, dls := range ni.Devices.DeviceLists {
			if dls.Device == nil {
				continue
			}
			if _, ok := index[dls.Device.ID]; ok {
				continue
			}
			index[dls.Device.ID] = deviceMeta{
				totalcore:  dls.Device.Totalcore,
				deviceType: dls.Device.Type,
			}
		}
	}
	return index
}

// mibToBytes converts a memory quantity expressed in mebibytes (MiB), the unit
// used throughout HAMi's device accounting, to bytes for byte-oriented metrics.
func mibToBytes(mib int64) float64 {
	return float64(mib) * 1024 * 1024
}

// Describe is implemented with DescribeByCollect. That's possible because the
// Collect method will always return the same metrics with the same descriptors.
func (cc ClusterManagerCollector) Describe(ch chan<- *prometheus.Desc) {
	prometheus.DescribeByCollect(cc, ch)
}

// Collect creates constant metrics for each host on the fly based on the returned data.
func (cc ClusterManagerCollector) Collect(ch chan<- prometheus.Metric) {
	klog.V(3).Info("Starting to collect metrics for scheduler")
	cc.collectSchedulerStateMetrics(ch)
	cc.collectSchedulerOutcomeMetrics(ch)

	if lm := cc.metricsProvider.GetLeaderManager(); lm != nil && !lm.IsLeader() {
		return
	}

	legacy := cc.ClusterManager.LegacyMetrics
	// A single snapshot is shared by the node- and container-level collectors so
	// they observe a consistent cluster state within one scrape.
	nu := cc.metricsProvider.InspectAllNodesUsage()
	// Index the snapshot once so the container-level collector resolves each
	// allocated device by UUID in constant time instead of rescanning the
	// cluster per device.
	deviceMetaByUUID := newDeviceMetaIndex(nu)
	reservedMem := cc.metricsProvider.InspectReservedMemory()
	cc.collectNodeMetrics(ch, nu, reservedMem, legacy)
	collectTPUChipMetrics(ch, nu)
	cc.collectQuotaMetrics(ch, legacy)
	cc.collectContainerMetrics(ch, deviceMetaByUUID, legacy)
	cc.collectRemoteGPUMetrics(ch)
}

var tpuChipsDesc = prometheus.NewDesc(
	"hami_node_tpu_chips",
	"TPU chip counts in HAMi's node inventory; eligible chips are healthy and not cordoned, reserved chips have HAMi reservations",
	[]string{"node", "accelerator", "topology", "state"}, nil,
)

func collectTPUChipMetrics(ch chan<- prometheus.Metric, nodes *map[string]*schedulerpkg.NodeUsage) {
	for nodeName, usage := range *nodes {
		var discovered, eligible, reserved int
		var accelerator, topology string
		var cordoned map[string]struct{}
		if usage.Node != nil {
			accelerator = usage.Node.Labels[googletpu.AcceleratorLabel]
			topology = usage.Node.Labels[googletpu.TopologyLabel]
			cordoned = common.CordonedDevices(usage.Node.Annotations)
		}
		for _, entry := range usage.Devices.DeviceLists {
			chip := entry.Device
			if chip == nil || chip.DeviceVendor != googletpu.GoogleTPUDevice {
				continue
			}
			discovered++
			if _, blocked := cordoned[chip.ID]; chip.Health && !blocked {
				eligible++
			}
			if chip.Used > 0 {
				reserved++
			}
		}
		if discovered == 0 {
			continue
		}
		for _, state := range []struct {
			name  string
			count int
		}{{"discovered", discovered}, {"eligible", eligible}, {"reserved", reserved}} {
			if err := sendMetric(ch, tpuChipsDesc, prometheus.GaugeValue, float64(state.count), nodeName, accelerator, topology, state.name); err != nil {
				klog.V(4).InfoS("Failed to send TPU chip metric", "err", err)
			}
		}
	}
}

// remoteGPUPool reads the lupine fleet when the remote-gpu backend is
// configured and reports nothing otherwise. Swappable for tests.
var remoteGPUPool = func() []remotegpu.PoolDevice {
	dev, ok := device.GetDevices()[remotegpu.RemoteGPUDevice].(*remotegpu.RemoteGPUDevices)
	if !ok {
		return nil
	}
	return dev.Inspect()
}

// remoteGPUServers reads the lupine servers the same way. Swappable for tests.
var remoteGPUServers = func() []remotegpu.PoolServer {
	dev, ok := device.GetDevices()[remotegpu.RemoteGPUDevice].(*remotegpu.RemoteGPUDevices)
	if !ok {
		return nil
	}
	return dev.InspectServers()
}

var nodeGPUMemoryReservedDesc = prometheus.NewDesc(
	"hami_gpu_memory_reserved_bytes",
	"Device memory held by active Held GPUReservations for a certain GPU",
	[]string{"node", "device_uuid", "device_index", "device_type"}, nil,
)

var nodeGPUCordonedDesc = prometheus.NewDesc(
	"hami_gpu_cordoned",
	"Whether a certain GPU is cordoned with the hami.io/device-cordon node annotation (1 = cordoned, 0 = not cordoned)",
	[]string{"node", "device_uuid", "device_index", "device_type"}, nil,
)

// collectNodeMetrics emits node-level GPU metrics (memory/core limits and
// allocations, sharing counts, MIG instances and overview) for every device on
// every node. AMD and core-mask core values are normalized to a percentage.
// The cordon state is reported only for backends that implement
// device.CordonAware, as the others still place pods on a cordoned device.
func (cc ClusterManagerCollector) collectNodeMetrics(ch chan<- prometheus.Metric, nu *map[string]*schedulerpkg.NodeUsage, reservedMem map[string]map[string]int64, legacy bool) {
	nodevGPUMemoryLimitDesc := prometheus.NewDesc(
		"hami_gpu_memory_limit_bytes",
		"Device memory limit for a certain GPU",
		[]string{"node", "device_uuid", "device_index", "device_type"}, nil,
	)
	nodevGPUCoreLimitDesc := prometheus.NewDesc(
		"hami_gpu_core_limit_ratio",
		"Device core limit for a certain GPU",
		[]string{"node", "device_uuid", "device_index", "device_type"}, nil,
	)
	nodevGPUMemoryAllocatedDesc := prometheus.NewDesc(
		"hami_gpu_memory_allocated_bytes",
		"Device memory allocated for a certain GPU",
		[]string{"node", "device_uuid", "device_index", "device_cores", "device_type"}, nil,
	)
	nodevGPUSharedNumDesc := prometheus.NewDesc(
		"hami_gpu_shared_count",
		"Number of containers sharing this GPU",
		[]string{"node", "device_uuid", "device_index", "device_type"}, nil,
	)
	nodeGPUCoreAllocatedDesc := prometheus.NewDesc(
		"hami_gpu_core_allocated_ratio",
		"Device core allocated for a certain GPU",
		[]string{"node", "device_uuid", "device_index", "device_type"}, nil,
	)
	nodeGPUOverview := prometheus.NewDesc(
		"hami_node_gpu_overview",
		"GPU overview on a certain node",
		[]string{"node", "device_uuid", "device_index", "device_cores", "device_memory_limit", "device_type"}, nil,
	)
	nodeGPUMemoryAllocatedRatioDesc := prometheus.NewDesc(
		"hami_node_gpu_memory_allocated_ratio",
		"GPU memory allocated ratio on a certain GPU (0-1)",
		[]string{"node", "device_uuid", "device_index", "device_type"}, nil,
	)
	nodeGPUMigInstance := prometheus.NewDesc(
		"hami_node_gpu_mig_instance_info",
		"Realized MIG instance identity and scheduler placement",
		[]string{"node", "device_uuid", "device_index", "mig_uuid", "profile", "gpu_instance_id", "compute_instance_id", "placement_start", "placement_size"}, nil,
	)

	// Legacy metric descriptors (only created when legacy mode is enabled)
	var (
		legacyMemoryLimitDesc     *prometheus.Desc
		legacyCoreLimitDesc       *prometheus.Desc
		legacyMemoryAllocatedDesc *prometheus.Desc
		legacySharedNumDesc       *prometheus.Desc
		legacyCoreAllocatedDesc   *prometheus.Desc
		legacyOverview            *prometheus.Desc
		legacyMemoryPercentage    *prometheus.Desc
		legacyMigInstance         *prometheus.Desc
	)
	if legacy {
		legacyMemoryLimitDesc = prometheus.NewDesc(
			"GPUDeviceMemoryLimit",
			"Device memory limit for a certain GPU",
			[]string{"nodeid", "deviceuuid", "deviceidx", "devicetype"}, nil,
		)
		legacyCoreLimitDesc = prometheus.NewDesc(
			"GPUDeviceCoreLimit",
			"Device memory core limit for a certain GPU",
			[]string{"nodeid", "deviceuuid", "deviceidx", "devicetype"}, nil,
		)
		legacyMemoryAllocatedDesc = prometheus.NewDesc(
			"GPUDeviceMemoryAllocated",
			"Device memory allocated for a certain GPU",
			[]string{"nodeid", "deviceuuid", "deviceidx", "devicecores", "devicetype"}, nil,
		)
		legacySharedNumDesc = prometheus.NewDesc(
			"GPUDeviceSharedNum",
			"Number of containers sharing this GPU",
			[]string{"nodeid", "deviceuuid", "deviceidx", "devicetype"}, nil,
		)
		legacyCoreAllocatedDesc = prometheus.NewDesc(
			"GPUDeviceCoreAllocated",
			"Device core allocated for a certain GPU",
			[]string{"nodeid", "deviceuuid", "deviceidx", "devicetype"}, nil,
		)
		legacyOverview = prometheus.NewDesc(
			"nodeGPUOverview",
			"GPU overview on a certain node",
			[]string{"nodeid", "deviceuuid", "deviceidx", "devicecores", "devicememorylimit", "devicetype"}, nil,
		)
		legacyMemoryPercentage = prometheus.NewDesc(
			"nodeGPUMemoryPercentage",
			"GPU Memory Allocated Percentage on a certain GPU",
			[]string{"nodeid", "deviceuuid", "deviceidx"}, nil,
		)
		legacyMigInstance = prometheus.NewDesc(
			"nodeGPUMigInstance",
			"GPU Sharing mode. 0 for hami-core, 1 for mig, 2 for mps",
			[]string{"nodeid", "deviceuuid", "deviceidx", "migname"}, nil,
		)
	}

	for nodeID, val := range *nu {
		var annotations map[string]string
		if val.Node != nil {
			annotations = val.Node.Annotations
		}
		// Each backend parses the cordon list once per node, not once per device.
		cordonedByVendor := make(map[string]map[string]struct{})
		for _, devs := range val.Devices.DeviceLists {
			if devs.Device.Type == remotegpu.RemoteGPUCommonWord {
				// The lupine pool is handed to every client node, so reporting
				// it here would list each card once per node, under a node
				// that does not own it. collectRemoteGPUMetrics reports the
				// pool once, by server.
				continue
			}
			coreLimit, coreAllocated := normalizeCoreMetrics(devs.Device.Type, devs.Device.Totalcore, devs.Device.Usedcores)
			if devs.Device.Mode == "mig" {
				// Containers of one pod can share a slice (an init container and an
				// app container, for instance), so the same allocation may be listed
				// more than once. Export each slice a single time.
				var reported []device.MigAllocation
				for _, allocation := range devs.Device.MigAllocationsInUse {
					if !allocation.RuntimeReady || slices.Contains(reported, allocation) {
						continue
					}
					reported = append(reported, allocation)
					klog.V(3).InfoS("MIG instance allocation",
						"profile", allocation.Profile,
						"gpuInstanceID", allocation.GPUInstanceID,
						"computeInstanceID", allocation.ComputeInstanceID,
						"migUUID", allocation.MigUUID)
					if err := sendMetric(
						ch,
						nodeGPUMigInstance,
						prometheus.GaugeValue,
						1,
						nodeID,
						devs.Device.ID,
						fmt.Sprint(devs.Device.Index),
						allocation.MigUUID,
						allocation.Profile,
						fmt.Sprint(allocation.GPUInstanceID),
						fmt.Sprint(allocation.ComputeInstanceID),
						fmt.Sprint(allocation.Placement.Start),
						fmt.Sprint(allocation.Placement.Size),
					); err != nil {
						klog.V(4).Infof("Failed to send nodeGPUMigInstance metric: %v", err)
					}
					if legacy {
						sendLegacyMetric(
							ch,
							legacyMigInstance,
							prometheus.GaugeValue,
							1,
							nodeID, devs.Device.ID, fmt.Sprint(devs.Device.Index), allocation.Profile+"-"+fmt.Sprint(allocation.GPUInstanceID),
						)
					}
				}
			}

			if err := sendMetric(ch, nodevGPUMemoryLimitDesc, prometheus.GaugeValue, mibToBytes(devs.Device.Totalmem), nodeID, devs.Device.ID, fmt.Sprint(devs.Device.Index), devs.Device.Type); err != nil {
				klog.V(4).Infof("Failed to send nodevGPUMemoryLimitDesc metric: %v", err)
			}
			if err := sendMetric(ch, nodevGPUCoreLimitDesc, prometheus.GaugeValue, coreLimit, nodeID, devs.Device.ID, fmt.Sprint(devs.Device.Index), devs.Device.Type); err != nil {
				klog.V(4).Infof("Failed to send nodevGPUCoreLimitDesc metric: %v", err)
			}
			if err := sendMetric(ch, nodevGPUMemoryAllocatedDesc, prometheus.GaugeValue, mibToBytes(devs.Device.Usedmem), nodeID, devs.Device.ID, fmt.Sprint(devs.Device.Index), fmt.Sprint(devs.Device.Totalcore), devs.Device.Type); err != nil {
				klog.V(4).Infof("Failed to send nodevGPUMemoryAllocatedDesc metric: %v", err)
			}
			if reservedMiB := reservedMem[nodeID][devs.Device.ID]; reservedMiB > 0 {
				if err := sendMetric(ch, nodeGPUMemoryReservedDesc, prometheus.GaugeValue, mibToBytes(reservedMiB), nodeID, devs.Device.ID, fmt.Sprint(devs.Device.Index), devs.Device.Type); err != nil {
					klog.V(4).Infof("Failed to send nodeGPUMemoryReservedDesc metric: %v", err)
				}
			}
			if backend, ok := device.GetDevices()[devs.Device.DeviceVendor].(device.CordonAware); ok {
				cordoned, parsed := cordonedByVendor[devs.Device.DeviceVendor]
				if !parsed {
					cordoned = backend.CordonedDevices(annotations)
					cordonedByVendor[devs.Device.DeviceVendor] = cordoned
				}
				value := 0.0
				if _, isCordoned := cordoned[devs.Device.ID]; isCordoned {
					value = 1
				}
				if err := sendMetric(ch, nodeGPUCordonedDesc, prometheus.GaugeValue, value, nodeID, devs.Device.ID, fmt.Sprint(devs.Device.Index), devs.Device.Type); err != nil {
					klog.V(4).Infof("Failed to send nodeGPUCordonedDesc metric: %v", err)
				}
			}
			if err := sendMetric(ch, nodevGPUSharedNumDesc, prometheus.GaugeValue, float64(devs.Device.Used), nodeID, devs.Device.ID, fmt.Sprint(devs.Device.Index), devs.Device.Type); err != nil {
				klog.V(4).Infof("Failed to send nodevGPUSharedNumDesc metric: %v", err)
			}
			if err := sendMetric(ch, nodeGPUCoreAllocatedDesc, prometheus.GaugeValue, coreAllocated, nodeID, devs.Device.ID, fmt.Sprint(devs.Device.Index), devs.Device.Type); err != nil {
				klog.V(4).Infof("Failed to send nodeGPUCoreAllocatedDesc metric: %v", err)
			}
			if err := sendMetric(ch, nodeGPUOverview, prometheus.GaugeValue, mibToBytes(devs.Device.Usedmem), nodeID, devs.Device.ID, fmt.Sprint(devs.Device.Index), fmt.Sprint(devs.Device.Totalcore), fmt.Sprint(devs.Device.Totalmem), devs.Device.Type); err != nil {
				klog.V(4).Infof("Failed to send nodeGPUOverview metric: %v", err)
			}

			if devs.Device.Totalmem > 0 {
				if err := sendMetric(ch, nodeGPUMemoryAllocatedRatioDesc, prometheus.GaugeValue, float64(devs.Device.Usedmem)/float64(devs.Device.Totalmem), nodeID, devs.Device.ID, fmt.Sprint(devs.Device.Index), devs.Device.Type); err != nil {
					klog.V(4).Infof("Failed to send nodeGPUMemoryAllocatedRatioDesc metric: %v", err)
				}
			}

			if legacy {
				sendLegacyMetric(ch, legacyMemoryLimitDesc, prometheus.GaugeValue, mibToBytes(devs.Device.Totalmem), nodeID, devs.Device.ID, fmt.Sprint(devs.Device.Index), devs.Device.Type)
				sendLegacyMetric(ch, legacyCoreLimitDesc, prometheus.GaugeValue, float64(devs.Device.Totalcore), nodeID, devs.Device.ID, fmt.Sprint(devs.Device.Index), devs.Device.Type)
				sendLegacyMetric(ch, legacyMemoryAllocatedDesc, prometheus.GaugeValue, mibToBytes(devs.Device.Usedmem), nodeID, devs.Device.ID, fmt.Sprint(devs.Device.Index), fmt.Sprint(devs.Device.Totalcore), devs.Device.Type)
				sendLegacyMetric(ch, legacySharedNumDesc, prometheus.GaugeValue, float64(devs.Device.Used), nodeID, devs.Device.ID, fmt.Sprint(devs.Device.Index), devs.Device.Type)
				sendLegacyMetric(ch, legacyCoreAllocatedDesc, prometheus.GaugeValue, float64(devs.Device.Usedcores), nodeID, devs.Device.ID, fmt.Sprint(devs.Device.Index), devs.Device.Type)
				sendLegacyMetric(ch, legacyOverview, prometheus.GaugeValue, mibToBytes(devs.Device.Usedmem), nodeID, devs.Device.ID, fmt.Sprint(devs.Device.Index), fmt.Sprint(devs.Device.Totalcore), fmt.Sprint(devs.Device.Totalmem), devs.Device.Type)
				if devs.Device.Totalmem > 0 {
					sendLegacyMetric(ch, legacyMemoryPercentage, prometheus.GaugeValue, float64(devs.Device.Usedmem)/float64(devs.Device.Totalmem), nodeID, devs.Device.ID, fmt.Sprint(devs.Device.Index))
				}
			}
		}
	}
}

// collectQuotaMetrics emits per-namespace resource quota usage and limits.
func (cc ClusterManagerCollector) collectQuotaMetrics(ch chan<- prometheus.Metric, legacy bool) {
	quotaUsedDesc := prometheus.NewDesc(
		"hami_resource_quota_used",
		"resourcequota usage for a certain device",
		[]string{"namespace", "quota_name"}, nil,
	)
	quotaLimitDesc := prometheus.NewDesc(
		"hami_resource_quota_limit",
		"resourcequota limit for a certain device",
		[]string{"namespace", "quota_name"}, nil,
	)
	var legacyQuotaUsed *prometheus.Desc
	if legacy {
		legacyQuotaUsed = prometheus.NewDesc(
			"QuotaUsed",
			"resourcequota usage for a certain device",
			[]string{"quotanamespace", "quotaName"}, nil,
		)
	}
	for ns, val := range cc.metricsProvider.GetQuotaManager().GetResourceQuota() {
		for quotaname, q := range *val {
			if err := sendMetric(ch, quotaUsedDesc, prometheus.GaugeValue, float64(q.Used), ns, quotaname); err != nil {
				klog.V(4).Infof("Failed to send quotaUsedDesc metric: %v", err)
			}
			if q.LimitSet {
				if err := sendMetric(ch, quotaLimitDesc, prometheus.GaugeValue, float64(q.Limit), ns, quotaname); err != nil {
					klog.V(4).Infof("Failed to send quotaLimitDesc metric: %v", err)
				}
			}
			if legacy {
				sendLegacyMetric(ch, legacyQuotaUsed, prometheus.GaugeValue, float64(q.Used), ns, quotaname)
			}
		}
	}
}

// collectContainerMetrics emits per-container vGPU metrics for all scheduled
// pods. AMD and core-mask allocations are normalized to a percentage via
// normalizeCoreMetrics (issue #2518); legacy metrics keep raw values.
func (cc ClusterManagerCollector) collectContainerMetrics(ch chan<- prometheus.Metric, deviceMetaByUUID map[string]deviceMeta, legacy bool) {
	// PodManager only ever stores the pod's collapsed device usage, a single
	// entry per device type, so there is no per-container breakdown to label
	// with. See device.CollapseInitContainerUsage.
	ctrvGPUdeviceAllocatedMemoryDesc := prometheus.NewDesc(
		"hami_vgpu_memory_allocated_bytes",
		"vGPU memory allocated from a pod",
		[]string{"namespace", "node", "pod", "device_uuid"}, nil,
	)
	ctrvGPUdeviceAllocatedCoreDesc := prometheus.NewDesc(
		"hami_vgpu_core_allocated_ratio",
		"vGPU core allocated from a pod",
		[]string{"namespace", "node", "pod", "device_uuid"}, nil,
	)
	var (
		legacyAllocatedMemory *prometheus.Desc
		legacyAllocatedCore   *prometheus.Desc
	)
	if legacy {
		// Legacy metrics exist to keep pre-existing dashboards working, so
		// containeridx stays even though it is always "0". Only the new
		// hami_vgpu_* pair drops it.
		legacyAllocatedMemory = prometheus.NewDesc(
			"vGPUMemoryAllocated",
			"vGPU memory allocated from a pod",
			[]string{"podnamespace", "nodename", "podname", "containeridx", "deviceuuid"}, nil,
		)
		legacyAllocatedCore = prometheus.NewDesc(
			"vGPUCoreAllocated",
			"vGPU core allocated from a pod",
			[]string{"podnamespace", "nodename", "podname", "containeridx", "deviceuuid"}, nil,
		)
	}
	schedpods, _ := cc.metricsProvider.GetPodManager().GetScheduledPods()
	for _, val := range schedpods {
		for _, podSingleDevice := range val.Devices {
			for ctridx, ctrdevs := range podSingleDevice {
				for _, ctrdevval := range ctrdevs {
					klog.V(4).InfoS("Collecting metrics",
						"namespace", val.Namespace,
						"podName", val.Name,
						"deviceUUID", ctrdevval.UUID,
						"usedCores", ctrdevval.Usedcores,
						"usedMem", ctrdevval.Usedmem,
						"nodeID", val.NodeID,
					)
					if len(ctrdevval.UUID) == 0 {
						klog.Warningf("Device UUID is empty, omitting metric collection for namespace=%s, podName=%s, ctridx=%d, nodeID=%s",
							val.Namespace, val.Name, ctridx, val.NodeID)
						continue
					}
					// Resolve the matching node device's total core capacity and type so
					// AMD physical compute-unit (CU) counts in Usedcores can be normalized
					// to the percentage unit used by hami_vgpu_core_allocated_ratio (#2518).
					meta, found := deviceMetaByUUID[ctrdevval.UUID]
					klog.V(4).InfoS("Resolved device for container metric",
						"deviceUUID", ctrdevval.UUID,
						"totalCore", meta.totalcore,
						"deviceType", meta.deviceType,
						"found", found,
						"nodeID", val.NodeID,
					)
					containerLabels := []string{val.Namespace, val.NodeID, val.Name, ctrdevval.UUID}
					usedMemBytes := mibToBytes(ctrdevval.Usedmem)
					if err := sendMetric(ch, ctrvGPUdeviceAllocatedMemoryDesc, prometheus.GaugeValue, usedMemBytes, containerLabels...); err != nil {
						klog.V(4).Infof("Failed to send ctrvGPUdeviceAllocatedMemoryDesc metric: %v", err)
					}
					// A core-mask backend's Usedcores can only be turned into a percentage
					// with the device's capacity. When the device is no longer in the
					// snapshot (its node was removed before its pods), skip the sample
					// rather than report a raw mask in a percentage metric.
					_, coreMask := device.GetDevices()[ctrdevval.Type].(device.CoreMaskAccounting)
					if found || !coreMask {
						_, ctrCoreAllocated := normalizeCoreMetrics(meta.deviceType, meta.totalcore, ctrdevval.Usedcores)
						if err := sendMetric(ch, ctrvGPUdeviceAllocatedCoreDesc, prometheus.GaugeValue, ctrCoreAllocated, containerLabels...); err != nil {
							klog.V(4).Infof("Failed to send ctrvGPUdeviceAllocatedCoreDesc metric: %v", err)
						}
					}
					if legacy {
						legacyLabels := []string{val.Namespace, val.NodeID, val.Name, fmt.Sprint(ctridx), ctrdevval.UUID}
						sendLegacyMetric(ch, legacyAllocatedMemory, prometheus.GaugeValue, usedMemBytes, legacyLabels...)
						sendLegacyMetric(ch, legacyAllocatedCore, prometheus.GaugeValue, float64(ctrdevval.Usedcores), legacyLabels...)
					}
				}
			}
		}
	}
}

var (
	remoteGPULabels          = []string{"server", "endpoint", "device_uuid", "device_index", "device_type"}
	remoteGPUMemoryLimitDesc = prometheus.NewDesc(
		"hami_remote_gpu_memory_limit_bytes",
		"Device memory limit for a lupine-served GPU",
		remoteGPULabels, nil,
	)
	remoteGPUAllocatedDesc = prometheus.NewDesc(
		"hami_remote_gpu_allocated",
		"1 if a pod holds this lupine-served GPU, 0 if it is free",
		remoteGPULabels, nil,
	)
	remoteGPUOverviewDesc = prometheus.NewDesc(
		"hami_remote_gpu_overview",
		"Memory allocated on a lupine-served GPU, with its server and capacity",
		[]string{"server", "endpoint", "device_uuid", "device_index", "device_cores", "device_memory_limit", "device_type"}, nil,
	)
	remoteGPUServerUpDesc = prometheus.NewDesc(
		"hami_remote_gpu_server_up",
		"1 if the scheduler's last read of a lupine server's /metrics succeeded with NVML up, 0 otherwise; reported once the server has answered",
		[]string{"server", "endpoint"}, nil,
	)
	remoteGPUServerLastSuccessDesc = prometheus.NewDesc(
		"hami_remote_gpu_server_last_scrape_success_timestamp_seconds",
		"Time of the scheduler's last successful read of a lupine server's /metrics",
		[]string{"server", "endpoint"}, nil,
	)
)

// collectRemoteGPUMetrics exports the lupine fleet once, keyed by the server
// that owns each card rather than the client nodes that can reach it. The
// descriptors are built once, so a cluster without remote GPUs pays nothing per
// scrape.
func (cc ClusterManagerCollector) collectRemoteGPUMetrics(ch chan<- prometheus.Metric) {
	for _, pd := range remoteGPUPool() {
		d := pd.Device
		allocated, usedmem := 0.0, pd.Usedmem
		if pd.Reserved {
			allocated = 1
		}
		if err := sendMetric(ch, remoteGPUMemoryLimitDesc, prometheus.GaugeValue, mibToBytes(d.Devmem), pd.Server, pd.Endpoint, d.ID, fmt.Sprint(d.Index), d.Type); err != nil {
			klog.V(4).Infof("Failed to send hami_remote_gpu_memory_limit_bytes metric: %v", err)
		}
		if err := sendMetric(ch, remoteGPUAllocatedDesc, prometheus.GaugeValue, allocated, pd.Server, pd.Endpoint, d.ID, fmt.Sprint(d.Index), d.Type); err != nil {
			klog.V(4).Infof("Failed to send hami_remote_gpu_allocated metric: %v", err)
		}
		if err := sendMetric(ch, remoteGPUOverviewDesc, prometheus.GaugeValue, mibToBytes(usedmem), pd.Server, pd.Endpoint, d.ID, fmt.Sprint(d.Index), fmt.Sprint(d.Devcore), fmt.Sprint(d.Devmem), d.Type); err != nil {
			klog.V(4).Infof("Failed to send hami_remote_gpu_overview metric: %v", err)
		}
	}
	for _, s := range remoteGPUServers() {
		// A server node's own port is left to a server run outside the chart.
		// Until one answers there, there is no server to call down.
		if s.LastSuccess.IsZero() {
			continue
		}
		up := 0.0
		if s.Up {
			up = 1
		}
		if err := sendMetric(ch, remoteGPUServerUpDesc, prometheus.GaugeValue, up, s.Server, s.Endpoint); err != nil {
			klog.V(4).Infof("Failed to send hami_remote_gpu_server_up metric: %v", err)
		}
		if err := sendMetric(ch, remoteGPUServerLastSuccessDesc, prometheus.GaugeValue, float64(s.LastSuccess.Unix()), s.Server, s.Endpoint); err != nil {
			klog.V(4).Infof("Failed to send hami_remote_gpu_server_last_scrape_success_timestamp_seconds metric: %v", err)
		}
	}
}

var lastSyncSuccessDesc = prometheus.NewDesc(
	"hami_scheduler_last_sync_success_timestamp_seconds",
	"Timestamp of the last successful sync of the scheduler's internal node/device cache.",
	nil, nil,
)

// collectSchedulerStateMetrics emits hami_scheduler_is_leader and
// hami_scheduler_cache_synced as gauges (0 or 1) every scrape. These allow
// operators to alert on leader-loss or cache-desync without log-scraping.
// hami_scheduler_last_sync_success_timestamp_seconds shows the sync loop
// liveness of the leader; it is emitted only after the first sync.
func (cc ClusterManagerCollector) collectSchedulerStateMetrics(ch chan<- prometheus.Metric) {
	isLeaderDesc := prometheus.NewDesc(
		"hami_scheduler_is_leader",
		"1 if this scheduler instance is the current leader, 0 otherwise.",
		nil, nil,
	)
	cacheSyncedDesc := prometheus.NewDesc(
		"hami_scheduler_cache_synced",
		"1 if the scheduler's internal node/device cache is fully synced, 0 otherwise.",
		nil, nil,
	)

	isLeader := cc.metricsProvider.GetLeaderManager().IsLeader()
	isLeaderVal := 0.0
	if isLeader {
		isLeaderVal = 1.0
	}
	isSyncedVal := 0.0
	if cc.metricsProvider.IsSynced() {
		isSyncedVal = 1.0
	}

	if err := sendMetric(ch, isLeaderDesc, prometheus.GaugeValue, isLeaderVal); err != nil {
		klog.V(4).Infof("Failed to send hami_scheduler_is_leader metric: %v", err)
	}
	if err := sendMetric(ch, cacheSyncedDesc, prometheus.GaugeValue, isSyncedVal); err != nil {
		klog.V(4).Infof("Failed to send hami_scheduler_cache_synced metric: %v", err)
	}
	if lastSyncSuccess := cc.metricsProvider.LastSyncSuccessTime(); isLeader && lastSyncSuccess > 0 {
		if err := sendMetric(ch, lastSyncSuccessDesc, prometheus.GaugeValue, float64(lastSyncSuccess)); err != nil {
			klog.V(4).Infof("Failed to send hami_scheduler_last_sync_success_timestamp_seconds metric: %v", err)
		}
	}
}

// collectSchedulerOutcomeMetrics emits allocation and recovery counters owned
// by the scheduler. The metrics object is optional so lightweight collector
// tests and embedders can omit scheduler lifecycle metrics.
func (cc ClusterManagerCollector) collectSchedulerOutcomeMetrics(ch chan<- prometheus.Metric) {
	if outcome := cc.metricsProvider.GetAllocationMetrics(); outcome != nil {
		outcome.Collect(ch)
	}
}

// NewClusterManager creates a ClusterManager and registers its collector.
func NewClusterManager(zone string, reg prometheus.Registerer, metricsProvider schedulerMetricsProvider, legacyMetrics bool) *ClusterManager {
	c := &ClusterManager{
		Zone:          zone,
		LegacyMetrics: legacyMetrics,
	}
	cc := ClusterManagerCollector{
		ClusterManager:  c,
		metricsProvider: metricsProvider,
	}
	prometheus.WrapRegistererWith(prometheus.Labels{"zone": zone}, reg).MustRegister(cc)
	return c
}

// startMetricsServer binds the metrics address before serving so startup
// failures are synchronous. Runtime serving errors are reported to errCh.
func startMetricsServer(ctx context.Context, wg *sync.WaitGroup, bindAddress string, metricsProvider schedulerMetricsProvider, legacyMetrics bool, errCh chan<- error) (net.Listener, error) {
	listener, err := listenTCP("tcp", bindAddress)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on the metrics address %s: %w", bindAddress, err)
	}
	klog.InfoS("Metrics listener initialized", "address", listener.Addr())
	wg.Go(func() {
		if err := initMetrics(ctx, listener, metricsProvider, legacyMetrics); err != nil {
			errCh <- fmt.Errorf("metrics server error: %w", err)
		}
	})
	return listener, nil
}

// initMetrics registers the scheduler collectors and serves them on listener
// until ctx is canceled or the HTTP server returns an error. The caller owns
// the listener.
func initMetrics(ctx context.Context, listener net.Listener, metricsProvider schedulerMetricsProvider, legacyMetrics bool) error {
	klog.Info("Initializing metrics for scheduler")
	reg := prometheus.NewRegistry()
	reg.MustRegister(versionmetrics.NewBuildInfoCollector())

	NewClusterManager("vGPU", reg, metricsProvider, legacyMetrics)

	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	return serve(ctx, listener, mux, nil)
}

func sendLegacyMetric(ch chan<- prometheus.Metric, desc *prometheus.Desc, valueType prometheus.ValueType, value float64, labels ...string) {
	if desc == nil {
		return
	}
	if err := sendMetric(ch, desc, valueType, value, labels...); err != nil {
		klog.V(4).Infof("Failed to send legacy metric: %v", err)
	}
}

func sendMetric(ch chan<- prometheus.Metric, desc *prometheus.Desc, valueType prometheus.ValueType, value float64, labels ...string) error {
	metric, err := prometheus.NewConstMetric(desc, valueType, value, labels...)
	if err != nil {
		return fmt.Errorf("failed to create metric: %w", err)
	}
	ch <- metric
	return nil
}
