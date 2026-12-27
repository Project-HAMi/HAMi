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

package main

import (
	"errors"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/prometheus/client_golang/prometheus"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Project-HAMi/HAMi/pkg/monitor/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// gatherWithCgroupUsages scrapes a node on which HAMi-core reports the "core"
// container of a Pod and read answers for the others. It returns the values by
// metric name for each container, and the collect success value.
func gatherWithCgroupUsages(t *testing.T, read func(pod *corev1.Pod, monitored map[string]struct{}) ([]nvidia.CgroupMemoryUsage, error)) (map[string]map[string]float64, float64) {
	t.Helper()
	const node = "node"
	t.Setenv(util.NodeNameEnvName, node)
	enableLegacyDescriptors(t)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "trainer-0", UID: "uid", Labels: map[string]string{util.AssignedNodeAnnotations: node}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "core"}, {Name: "shared"}, {Name: "broken"}}},
	}
	informer := informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0).Core().V1().Pods()
	assert.NilError(t, informer.Informer().GetIndexer().Add(pod))
	lister := &nvidia.ContainerLister{}
	lister.SetContainersForTest(map[string]*nvidia.ContainerUsage{
		"uid_core": {PodUID: "uid", ContainerName: "core", Info: &stubInfo{uuids: []string{testUUID}, total: []uint64{100}, limit: []uint64{200}, smUtil: []uint64{42}}},
	})

	original := cgroupMemoryUsages
	t.Cleanup(func() { cgroupMemoryUsages = original })
	cgroupMemoryUsages = func(l *nvidia.ContainerLister, pods []*corev1.Pod, monitored map[string]struct{}) ([]nvidia.CgroupMemoryUsage, error) {
		assert.Equal(t, l, lister)
		assert.DeepEqual(t, pods, []*corev1.Pod{pod})
		// Reading the node must not hold up Update and the priority feedback.
		l.Lock()
		defer l.UnLock()
		return read(pod, monitored)
	}

	success := func() nvml.Return { return nvml.SUCCESS }
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(ClusterManagerCollector{
		nvml:           &gpuNVML{init: success, shutdown: success, deviceCount: func() (int, nvml.Return) { return 0, nvml.SUCCESS }},
		ClusterManager: &ClusterManager{PodLister: informer.Lister(), containerLister: lister, LegacyMetrics: true},
	})
	// Gather fails when two collectors report the same series.
	families, err := registry.Gather()
	assert.NilError(t, err)

	values, collected := map[string]map[string]float64{}, -1.0
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			if family.GetName() == "hami_vgpumonitor_collect_success" {
				collected = metric.GetGauge().GetValue()
				continue
			}
			labels := map[string]string{}
			for _, l := range metric.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			container := labels["container"] + labels["ctrname"]
			if values[container] == nil {
				values[container] = map[string]float64{}
			}
			values[container][family.GetName()] = metric.GetGauge().GetValue()
			if container == "shared" {
				assert.Equal(t, labels["namespace"]+labels["podnamespace"], "team-a")
				assert.Equal(t, labels["pod"]+labels["podname"], "trainer-0")
				assert.Equal(t, labels["vdevice_index"]+labels["vdeviceid"], "1")
				assert.Equal(t, labels["device_uuid"]+labels["deviceuuid"], testUUID)
			}
		}
	}
	return values, collected
}

func TestCollectCgroupContainers(t *testing.T) {
	values, collected := gatherWithCgroupUsages(t, func(pod *corev1.Pod, monitored map[string]struct{}) ([]nvidia.CgroupMemoryUsage, error) {
		assert.DeepEqual(t, monitored, map[string]struct{}{"uid_core": {}})
		return []nvidia.CgroupMemoryUsage{{Pod: pod, Container: "shared", Index: 1, UUID: testUUID, Used: 1000, Limit: 4000}}, nil
	})
	assert.Equal(t, collected, 1.0)
	// Memory only: a zero for the rest would claim a value nobody read.
	assert.DeepEqual(t, values["shared"], map[string]float64{
		"hami_vgpu_memory_used_bytes":       1000,
		"hami_vgpu_memory_limit_bytes":      4000,
		"vGPU_device_memory_usage_in_bytes": 1000,
		"vGPU_device_memory_limit_in_bytes": 4000,
	})
	assert.DeepEqual(t, values["core"], map[string]float64{
		"hami_vgpu_memory_used_bytes":             100,
		"hami_vgpu_memory_limit_bytes":            200,
		"hami_container_device_utilization_ratio": 42,
		"hami_vgpu_memory_context_bytes":          0,
		"hami_vgpu_memory_module_bytes":           0,
		"hami_vgpu_memory_buffer_bytes":           0,
		"vGPU_device_memory_usage_in_bytes":       100,
		"vGPU_device_memory_limit_in_bytes":       200,
		"Device_memory_desc_of_container":         100,
		"Device_utilization_desc_of_container":    42,
	})
}

func TestCollectCgroupContainersReportsFailure(t *testing.T) {
	values, collected := gatherWithCgroupUsages(t, func(pod *corev1.Pod, _ map[string]struct{}) ([]nvidia.CgroupMemoryUsage, error) {
		return []nvidia.CgroupMemoryUsage{{Pod: pod, Container: "shared", Index: 1, UUID: testUUID, Used: 0, Limit: 4000}}, errors.New("broken cannot be read")
	})
	assert.Equal(t, collected, 0.0)
	assert.Equal(t, len(values["broken"]), 0, "an unread container must have no series")
	assert.Equal(t, values["shared"]["hami_vgpu_memory_limit_bytes"], 4000.0)
	assert.Equal(t, values["core"]["hami_vgpu_memory_used_bytes"], 100.0)
}
