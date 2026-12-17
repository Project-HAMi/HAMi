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
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"

	nv "github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/monitor/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

func TestDescribeCollectSync(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	t.Setenv(util.NodeNameEnvName, "test-node")
	client := fake.NewSimpleClientset()
	informerFactory := informers.NewSharedInformerFactory(client, 0)
	podLister := informerFactory.Core().V1().Pods().Lister()
	c := &ClusterManager{
		Zone:            "test-zone",
		LegacyMetrics:   false,
		PodLister:       podLister,
		containerLister: &nvidia.ContainerLister{},
	}
	cc := ClusterManagerCollector{ClusterManager: c}
	if err := reg.Register(cc); err != nil {
		t.Fatalf("Failed to register ClusterManagerCollector (non-legacy): %v", err)
	}
	if _, err := reg.Gather(); err != nil {
		t.Errorf("Gather failed (non-legacy): %v", err)
	}
	regLegacy := prometheus.NewPedanticRegistry()
	cLegacy := &ClusterManager{
		Zone:            "test-zone-legacy",
		LegacyMetrics:   true,
		PodLister:       podLister,
		containerLister: &nvidia.ContainerLister{},
	}
	enableLegacyDescriptors(t)
	ccLegacy := ClusterManagerCollector{ClusterManager: cLegacy}
	if err := regLegacy.Register(ccLegacy); err != nil {
		t.Fatalf("Failed to register ClusterManagerCollector (legacy): %v", err)
	}
	if _, err := regLegacy.Gather(); err != nil {
		t.Errorf("Gather failed (legacy): %v", err)
	}
}

// Without NVML, Collect's GPU step fails; the success gauge must report that instead of staying silent.
func TestCollectReportsFailureWhenGPUInfoFails(t *testing.T) {
	// A developer machine with an NVIDIA driver has NVML, so the step succeeds.
	if nvml.Init() == nvml.SUCCESS {
		_ = nvml.Shutdown()
		t.Skip("NVML is available, so the GPU step does not fail here")
	}
	t.Setenv(util.NodeNameEnvName, "test-node")
	ch := make(chan prometheus.Metric, 10)
	informerFactory := informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0)
	c := &ClusterManager{
		Zone:            "test-zone",
		PodLister:       informerFactory.Core().V1().Pods().Lister(),
		containerLister: &nvidia.ContainerLister{},
	}
	cc := ClusterManagerCollector{ClusterManager: c}

	cc.Collect(ch)
	close(ch)

	var found bool
	for m := range ch {
		if m.Desc() != collectSuccessDesc {
			continue
		}
		var dm dto.Metric
		if err := m.Write(&dm); err != nil {
			t.Fatalf("write metric: %v", err)
		}
		if dm.Gauge == nil || dm.Gauge.GetValue() != 0 {
			t.Fatalf("collect success = %v, want 0", dm.Gauge)
		}
		found = true
	}
	if !found {
		t.Fatal("expected a collect success metric")
	}
}

func TestCollectStandsByOnLupineServer(t *testing.T) {
	t.Setenv(util.NodeNameEnvName, "gpu-server")
	lister := &nvidia.ContainerLister{}
	lister.SetLupineServerForTest(func(context.Context) (bool, error) { return true, nil })
	cc := ClusterManagerCollector{ClusterManager: &ClusterManager{containerLister: lister}}
	ch := make(chan prometheus.Metric, 10)

	cc.Collect(ch)
	close(ch)

	for m := range ch {
		t.Fatalf("standby emitted %s", m.Desc())
	}
}

// A pod whose MIG allocations cannot be decoded or point at a container that
// does not exist is skipped, but the scrape must report it as degraded.
func TestCollectPodAndContainerMigInfoReportsSkippedAllocations(t *testing.T) {
	const valid = `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-1","profile":"1g.10gb","placement":{"start":0,"size":1},"migUUID":"MIG-1","gpuInstanceID":1,"computeInstanceID":0}]`
	outOfRange := strings.Replace(valid, `"containerIndex":0`, `"containerIndex":5`, 1)
	for _, tc := range []struct {
		name       string
		annotation string
		wantErr    bool
		wantSent   bool
	}{
		{"valid allocation", valid, false, true},
		{"undecodable annotation", "not json", true, false},
		{"container index out of range", outOfRange, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(util.NodeNameEnvName, "test-node")
			informerFactory := informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0)
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "p", Namespace: "ns",
					Labels:      map[string]string{util.AssignedNodeAnnotations: "test-node"},
					Annotations: map[string]string{nv.MigAllocationsAnnotation: tc.annotation},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c"}}},
			}
			if err := informerFactory.Core().V1().Pods().Informer().GetIndexer().Add(pod); err != nil {
				t.Fatal(err)
			}
			cc := ClusterManagerCollector{ClusterManager: &ClusterManager{PodLister: informerFactory.Core().V1().Pods().Lister()}}
			ch := make(chan prometheus.Metric, 10)

			err := cc.collectPodAndContainerMigInfo(ch)
			close(ch)

			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error: %v", err, tc.wantErr)
			}
			if sent := len(ch) > 0; sent != tc.wantSent {
				t.Fatalf("sent %d metrics, want any: %v", len(ch), tc.wantSent)
			}
		})
	}
}

// MIG info must stop once the pod reaches a terminal phase (Succeeded or Failed).
func TestCollectPodAndContainerMigInfoSkipsTerminatedPods(t *testing.T) {
	const allocation = `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-1","profile":"1g.10gb","placement":{"start":0,"size":1},"migUUID":"MIG-1","gpuInstanceID":1,"computeInstanceID":0}]`
	for _, phase := range []corev1.PodPhase{corev1.PodSucceeded, corev1.PodFailed} {
		t.Run(string(phase), func(t *testing.T) {
			t.Setenv(util.NodeNameEnvName, "test-node")
			informerFactory := informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0)
			indexer := informerFactory.Core().V1().Pods().Informer().GetIndexer()
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "p", Namespace: "ns",
					Labels:      map[string]string{util.AssignedNodeAnnotations: "test-node"},
					Annotations: map[string]string{nv.MigAllocationsAnnotation: allocation},
				},
				Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "c"}}},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}
			if err := indexer.Add(pod); err != nil {
				t.Fatal(err)
			}
			cc := ClusterManagerCollector{ClusterManager: &ClusterManager{PodLister: informerFactory.Core().V1().Pods().Lister()}}
			sent := func() int {
				ch := make(chan prometheus.Metric, 10)
				if err := cc.collectPodAndContainerMigInfo(ch); err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				return len(ch)
			}
			if sent() == 0 {
				t.Fatal("running pod sent no MIG info")
			}

			terminated := pod.DeepCopy()
			terminated.Status.Phase = phase
			if err := indexer.Update(terminated); err != nil {
				t.Fatal(err)
			}
			if n := sent(); n != 0 {
				t.Fatalf("terminated pod sent %d metrics, want 0", n)
			}
		})
	}
}

func TestMigInfoReleasedInit(t *testing.T) {
	t.Setenv(util.NodeNameEnvName, "test-node")
	const allocation = `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-1","profile":"1g.10gb","placement":{"start":0,"size":1},"migUUID":"MIG-1","gpuInstanceID":1,"computeInstanceID":0}]`
	factory := informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0)
	pods := factory.Core().V1().Pods()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "ns",
			Labels:      map[string]string{util.AssignedNodeAnnotations: "test-node"},
			Annotations: map[string]string{nv.MigAllocationsAnnotation: allocation}},
		Spec: corev1.PodSpec{InitContainers: []corev1.Container{{Name: "setup"}}, Containers: []corev1.Container{{Name: "app"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, InitContainerStatuses: []corev1.ContainerStatus{{
			Name: "setup", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
		}}},
	}
	if err := pods.Informer().GetIndexer().Add(pod); err != nil {
		t.Fatal(err)
	}
	cc := ClusterManagerCollector{ClusterManager: &ClusterManager{PodLister: pods.Lister()}}
	ch := make(chan prometheus.Metric, 4)
	if err := cc.collectPodAndContainerMigInfo(ch); err != nil {
		t.Fatal(err)
	}
	if len(ch) != 0 {
		t.Fatalf("released init container emitted %d MIG metrics", len(ch))
	}
}

// descVariableLabels extracts the variable label names from a Prometheus
// Desc's String() representation, e.g. the "node,device_index,..." part of
// `variableLabels: {node,device_index,...}`. This lets callers check for an
// exact label name instead of doing a substring match against the whole
// descriptor string, which can spuriously match (any string containing
// "node" also contains "node" as a substring, and "node" is itself a
// substring of "nodeid").
func descVariableLabels(desc *prometheus.Desc) []string {
	s := desc.String()
	const marker = "variableLabels: {"
	start := strings.Index(s, marker)
	if start == -1 {
		return nil
	}
	start += len(marker)
	end := strings.Index(s[start:], "}")
	if end == -1 {
		return nil
	}
	inner := s[start : start+end]
	if inner == "" {
		return nil
	}
	labels := strings.Split(inner, ",")
	for i := range labels {
		labels[i] = strings.TrimSpace(labels[i])
	}
	return labels
}

// descHasLabel reports whether desc declares label as one of its variable
// labels (exact match, not a substring check).
func descHasLabel(desc *prometheus.Desc, label string) bool {
	return slices.Contains(descVariableLabels(desc), label)
}

// TestHostGPUMetricsDescriptorsIncludeNodeLabel verifies that the host GPU
// descriptors declare the node label expected by per-node aggregation
// (current descriptors use "node", legacy ones use "nodeid").
func TestHostGPUMetricsDescriptorsIncludeNodeLabel(t *testing.T) {
	enableLegacyDescriptors(t)

	if !descHasLabel(hostGPUdesc, "node") {
		t.Errorf("hostGPUdesc does not contain 'node' label: %s", hostGPUdesc.String())
	}

	if !descHasLabel(hostGPUUtilizationdesc, "node") {
		t.Errorf("hostGPUUtilizationdesc does not contain 'node' label: %s", hostGPUUtilizationdesc.String())
	}

	if !descHasLabel(hostGPUMemoryUtilizationdesc, "node") {
		t.Errorf("hostGPUMemoryUtilizationdesc does not contain 'node' label: %s", hostGPUMemoryUtilizationdesc.String())
	}

	// Verify legacy host GPU descriptors include "nodeid" label
	if !descHasLabel(legacyHostGPUdesc, "nodeid") {
		t.Errorf("legacyHostGPUdesc does not contain 'nodeid' label: %s", legacyHostGPUdesc.String())
	}

	if !descHasLabel(legacyHostGPUUtilizationdesc, "nodeid") {
		t.Errorf("legacyHostGPUUtilizationdesc does not contain 'nodeid' label: %s", legacyHostGPUUtilizationdesc.String())
	}
}

// testGPUIdentity builds a gpuDeviceIdentity for tests that call one of the
// per-metric collectors directly, bypassing resolveGPUDeviceIdentity (whose
// own behavior - including the missing-node-name and NVML GetUUID/GetName
// failure paths - is covered separately by TestResolveGPUDeviceIdentity*
// below, now that identity resolution is centralized there instead of being
// repeated in every collector).
func testGPUIdentity(node, uuid, name string) gpuDeviceIdentity {
	return gpuDeviceIdentity{nodeName: node, uuid: uuid, deviceName: name}
}

func TestResolveGPUDeviceIdentityMissingNodeName(t *testing.T) {
	t.Setenv(util.NodeNameEnvName, "")

	cc := ClusterManagerCollector{}
	mockDev := &nvmlmock.Device{
		GetUUIDFunc: func() (string, nvml.Return) {
			return "GPU-1234", nvml.SUCCESS
		},
		GetNameFunc: func() (string, nvml.Return) {
			return "Tesla T4", nvml.SUCCESS
		},
	}

	if _, err := cc.resolveGPUDeviceIdentity(mockDev); err == nil || !strings.Contains(err.Error(), "node name environment variable") {
		t.Errorf("expected missing node name error from resolveGPUDeviceIdentity, got: %v", err)
	}
}

func TestResolveGPUDeviceIdentityNVMLErrors(t *testing.T) {
	t.Setenv(util.NodeNameEnvName, "test-node")
	cc := ClusterManagerCollector{}

	uuidErrDev := &nvmlmock.Device{
		GetUUIDFunc: func() (string, nvml.Return) { return "", nvml.ERROR_UNKNOWN },
	}
	if _, err := cc.resolveGPUDeviceIdentity(uuidErrDev); err == nil || !strings.Contains(err.Error(), "GetUUID") {
		t.Errorf("expected a GetUUID error from resolveGPUDeviceIdentity, got: %v", err)
	}

	nameErrDev := &nvmlmock.Device{
		GetUUIDFunc: func() (string, nvml.Return) { return "GPU-1234", nvml.SUCCESS },
		GetNameFunc: func() (string, nvml.Return) { return "", nvml.ERROR_UNKNOWN },
	}
	if _, err := cc.resolveGPUDeviceIdentity(nameErrDev); err == nil || !strings.Contains(err.Error(), "GetName") {
		t.Errorf("expected a GetName error from resolveGPUDeviceIdentity, got: %v", err)
	}
}

func TestResolveGPUDeviceIdentitySuccess(t *testing.T) {
	t.Setenv(util.NodeNameEnvName, "test-node")
	cc := ClusterManagerCollector{}
	mockDev := &nvmlmock.Device{
		GetUUIDFunc: func() (string, nvml.Return) { return "GPU-1234", nvml.SUCCESS },
		GetNameFunc: func() (string, nvml.Return) { return "Tesla T4", nvml.SUCCESS },
	}

	identity, err := cc.resolveGPUDeviceIdentity(mockDev)
	if err != nil {
		t.Fatalf("resolveGPUDeviceIdentity failed: %v", err)
	}
	if identity.nodeName != "test-node" || identity.uuid != "GPU-1234" || identity.deviceName != "NVIDIA-Tesla T4" {
		t.Errorf("unexpected identity: %+v", identity)
	}
}

func TestHostGPUMetricsCollectionSuccess(t *testing.T) {
	t.Setenv(util.NodeNameEnvName, "test-node")

	mockDev := &nvmlmock.Device{
		GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) {
			return nvml.Memory{Used: 1024}, nvml.SUCCESS
		},
		GetUtilizationRatesFunc: func() (nvml.Utilization, nvml.Return) {
			return nvml.Utilization{Gpu: 50, Memory: 20}, nvml.SUCCESS
		},
		GetUUIDFunc: func() (string, nvml.Return) {
			return "GPU-12345678-1234-1234-1234-123456789012", nvml.SUCCESS
		},
		GetNameFunc: func() (string, nvml.Return) {
			return "Tesla T4", nvml.SUCCESS
		},
		GetTemperatureFunc: func(nvml.TemperatureSensors) (uint32, nvml.Return) {
			return 45, nvml.SUCCESS
		},
		GetPowerUsageFunc: func() (uint32, nvml.Return) {
			return 150000, nvml.SUCCESS
		},
		GetTotalEccErrorsFunc: func(nvml.MemoryErrorType, nvml.EccCounterType) (uint64, nvml.Return) {
			return 5, nvml.SUCCESS
		},
	}

	enableLegacyDescriptors(t)
	cc := ClusterManagerCollector{
		ClusterManager: &ClusterManager{LegacyMetrics: true},
	}
	identity := testGPUIdentity("test-node", "GPU-12345678-1234-1234-1234-123456789012", "NVIDIA-Tesla T4")

	ch := make(chan prometheus.Metric, 10)

	if err := cc.collectGPUMemoryMetrics(ch, mockDev, 0, identity); err != nil {
		t.Fatalf("collectGPUMemoryMetrics failed: %v", err)
	}

	if err := cc.collectGPUUtilizationMetrics(ch, mockDev, 0, identity); err != nil {
		t.Fatalf("collectGPUUtilizationMetrics failed: %v", err)
	}

	if err := cc.collectGPUTemperatureMetrics(ch, mockDev, 0, identity); err != nil {
		t.Fatalf("collectGPUTemperatureMetrics failed: %v", err)
	}

	if err := cc.collectGPUPowerMetrics(ch, mockDev, 0, identity); err != nil {
		t.Fatalf("collectGPUPowerMetrics failed: %v", err)
	}

	if err := cc.collectGPUEccErrorMetrics(ch, mockDev, 0, identity); err != nil {
		t.Fatalf("collectGPUEccErrorMetrics failed: %v", err)
	}

	close(ch)

	count := 0
	for range ch {
		count++
	}
	if count < 8 {
		t.Errorf("expected at least 8 metrics, got %d", count)
	}
}

func TestDescribeRegistersMemoryControllerUtilization(t *testing.T) {
	c := &ClusterManager{Zone: "test-zone", LegacyMetrics: false}
	cc := ClusterManagerCollector{ClusterManager: c}
	descCh := make(chan *prometheus.Desc, 32)
	cc.Describe(descCh)
	close(descCh)
	for d := range descCh {
		if strings.Contains(d.String(), "hami_host_gpu_memory_controller_utilization_ratio") {
			return
		}
	}
	t.Error("hami_host_gpu_memory_controller_utilization_ratio not found in Describe output")
}

func TestCollectMemoryControllerUtilizationValue(t *testing.T) {
	t.Setenv(util.NodeNameEnvName, "test-node")
	const wantMemory = uint32(73)
	mockDev := &nvmlmock.Device{
		GetUtilizationRatesFunc: func() (nvml.Utilization, nvml.Return) {
			return nvml.Utilization{Gpu: 10, Memory: wantMemory}, nvml.SUCCESS
		},
		GetUUIDFunc: func() (string, nvml.Return) {
			return "GPU-abc123", nvml.SUCCESS
		},
		GetNameFunc: func() (string, nvml.Return) {
			return "A100", nvml.SUCCESS
		},
	}
	ch := make(chan prometheus.Metric, 10)
	c := &ClusterManager{Zone: "test-zone", LegacyMetrics: false}
	cc := ClusterManagerCollector{ClusterManager: c}
	identity := testGPUIdentity("test-node", "GPU-abc123", "NVIDIA-A100")
	if err := cc.collectGPUUtilizationMetrics(ch, mockDev, 0, identity); err != nil {
		t.Fatalf("collectGPUUtilizationMetrics: %v", err)
	}
	close(ch)
	// NewConstMetric binds label values to names by position and only checks
	// the count, so a reordered sendMetric call would still emit a metric.
	// Compare each value against its label name to catch that.
	wantLabels := map[string]string{
		"node":         "test-node",
		"device_index": "0",
		"device_uuid":  "GPU-abc123",
		"device_type":  "NVIDIA-A100",
	}
	var found bool
	for m := range ch {
		if m.Desc() != hostGPUMemoryUtilizationdesc {
			continue
		}
		var dm dto.Metric
		if err := m.Write(&dm); err != nil {
			t.Fatalf("write metric: %v", err)
		}
		if dm.Gauge == nil || dm.Gauge.GetValue() != float64(wantMemory) {
			t.Fatalf("expected memory controller utilization value %v, got %v", wantMemory, dm.Gauge)
		}
		gotLabels := make(map[string]string, len(dm.Label))
		for _, lp := range dm.Label {
			gotLabels[lp.GetName()] = lp.GetValue()
		}
		if !maps.Equal(gotLabels, wantLabels) {
			t.Errorf("labels = %v, want %v", gotLabels, wantLabels)
		}
		found = true
	}
	if !found {
		t.Fatalf("expected memory controller utilization metric with value %v", wantMemory)
	}
}

func TestHostGPUMetricsNotSupportedGracefullySkipped(t *testing.T) {
	t.Setenv(util.NodeNameEnvName, "test-node")

	mockDev := &nvmlmock.Device{
		GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) {
			return nvml.Memory{}, nvml.ERROR_NOT_SUPPORTED
		},
		GetUtilizationRatesFunc: func() (nvml.Utilization, nvml.Return) {
			return nvml.Utilization{}, nvml.ERROR_NOT_SUPPORTED
		},
	}

	cc := ClusterManagerCollector{}
	ch := make(chan prometheus.Metric, 10)
	identity := testGPUIdentity("test-node", "GPU-1234", "NVIDIA-Tesla T4")

	if err := cc.collectGPUMemoryMetrics(ch, mockDev, 0, identity); err != nil {
		t.Errorf("expected collectGPUMemoryMetrics to return nil on ERROR_NOT_SUPPORTED, got: %v", err)
	}

	if err := cc.collectGPUUtilizationMetrics(ch, mockDev, 0, identity); err != nil {
		t.Errorf("expected collectGPUUtilizationMetrics to return nil on ERROR_NOT_SUPPORTED, got: %v", err)
	}

	close(ch)
	if count := len(ch); count != 0 {
		t.Errorf("expected 0 metrics emitted for unsupported device, got: %d", count)
	}
}

func TestHostGPUMetricsUnsupported(t *testing.T) {
	t.Setenv(util.NodeNameEnvName, "test-node")

	mockDev := &nvmlmock.Device{
		GetUUIDFunc: func() (string, nvml.Return) { return "GPU-1234", nvml.SUCCESS },
		GetNameFunc: func() (string, nvml.Return) { return "Tesla T4", nvml.SUCCESS },
		GetTemperatureFunc: func(nvml.TemperatureSensors) (uint32, nvml.Return) {
			return 0, nvml.ERROR_NOT_SUPPORTED
		},
		GetPowerUsageFunc: func() (uint32, nvml.Return) {
			return 0, nvml.ERROR_NOT_SUPPORTED
		},
		GetTotalEccErrorsFunc: func(nvml.MemoryErrorType, nvml.EccCounterType) (uint64, nvml.Return) {
			return 0, nvml.ERROR_NOT_SUPPORTED
		},
	}

	cc := ClusterManagerCollector{}
	ch := make(chan prometheus.Metric, 10)
	identity := testGPUIdentity("test-node", "GPU-1234", "NVIDIA-Tesla T4")

	if err := cc.collectGPUTemperatureMetrics(ch, mockDev, 0, identity); err != nil {
		t.Fatalf("expected nil error for unsupported temperature, got: %v", err)
	}
	if err := cc.collectGPUPowerMetrics(ch, mockDev, 0, identity); err != nil {
		t.Fatalf("expected nil error for unsupported power, got: %v", err)
	}
	if err := cc.collectGPUEccErrorMetrics(ch, mockDev, 0, identity); err != nil {
		t.Fatalf("expected nil error for unsupported ECC, got: %v", err)
	}

	close(ch)
	for range ch {
		t.Fatalf("expected no metrics emitted for unsupported hardware")
	}
}

func TestHostGPUMetricsError(t *testing.T) {
	t.Setenv(util.NodeNameEnvName, "test-node")

	mockDev := &nvmlmock.Device{
		GetUUIDFunc: func() (string, nvml.Return) { return "GPU-1234", nvml.SUCCESS },
		GetNameFunc: func() (string, nvml.Return) { return "Tesla T4", nvml.SUCCESS },
		GetTemperatureFunc: func(nvml.TemperatureSensors) (uint32, nvml.Return) {
			return 0, nvml.ERROR_UNKNOWN
		},
		GetPowerUsageFunc: func() (uint32, nvml.Return) {
			return 0, nvml.ERROR_UNKNOWN
		},
		GetTotalEccErrorsFunc: func(nvml.MemoryErrorType, nvml.EccCounterType) (uint64, nvml.Return) {
			return 0, nvml.ERROR_UNKNOWN
		},
	}

	cc := ClusterManagerCollector{}
	identity := testGPUIdentity("test-node", "GPU-1234", "NVIDIA-Tesla T4")

	if err := cc.collectGPUTemperatureMetrics(nil, mockDev, 0, identity); err == nil {
		t.Fatalf("expected error for temperature, got nil")
	}
	if err := cc.collectGPUPowerMetrics(nil, mockDev, 0, identity); err == nil {
		t.Fatalf("expected error for power, got nil")
	}

	// A failing temperature/power collector above must not prevent ECC from
	// still being collected independently - see the review discussion on
	// PR #2732 (collectGPUDeviceMetrics used to return on the first error,
	// which skipped every collector after it for that device).
	ch := make(chan prometheus.Metric, 10)
	if err := cc.collectGPUEccErrorMetrics(ch, mockDev, 0, identity); err == nil {
		t.Fatal("expected an error for failed ECC queries")
	}
	close(ch)
	for range ch {
		t.Fatalf("expected no metrics emitted for errored hardware")
	}
}

// A modern driver already reports the vendor prefix in nvmlDeviceGetName, so
// the identity must not add a second one: the device_type label has to match
// the model the device plugin writes into the node register annotation.
func TestResolveGPUDeviceIdentityDoesNotDoublePrefixModel(t *testing.T) {
	t.Setenv(util.NodeNameEnvName, "test-node")
	cc := ClusterManagerCollector{}
	mockDev := &nvmlmock.Device{
		GetUUIDFunc: func() (string, nvml.Return) { return "GPU-1234", nvml.SUCCESS },
		GetNameFunc: func() (string, nvml.Return) { return "NVIDIA A100-SXM4-40GB", nvml.SUCCESS },
	}

	identity, err := cc.resolveGPUDeviceIdentity(mockDev)
	if err != nil {
		t.Fatalf("resolveGPUDeviceIdentity failed: %v", err)
	}
	if identity.deviceName != "NVIDIA A100-SXM4-40GB" {
		t.Errorf("deviceName = %q, want %q", identity.deviceName, "NVIDIA A100-SXM4-40GB")
	}
}

// enableLegacyDescriptors turns the legacy descriptors on for one test and
// restores the previous (normally nil) values afterwards.
func enableLegacyDescriptors(t *testing.T) {
	t.Helper()
	saved := [...]*prometheus.Desc{
		legacyHostGPUdesc,
		legacyHostGPUUtilizationdesc,
		legacyCtrvGPUdesc,
		legacyCtrvGPUlimitdesc,
		legacyCtrDeviceMemorydesc,
		legacyCtrDeviceUtilizationdesc,
		legacyCtrDeviceLastKernelDesc,
		legacyCtrDeviceMigInfo,
	}
	t.Cleanup(func() {
		legacyHostGPUdesc = saved[0]
		legacyHostGPUUtilizationdesc = saved[1]
		legacyCtrvGPUdesc = saved[2]
		legacyCtrvGPUlimitdesc = saved[3]
		legacyCtrDeviceMemorydesc = saved[4]
		legacyCtrDeviceUtilizationdesc = saved[5]
		legacyCtrDeviceLastKernelDesc = saved[6]
		legacyCtrDeviceMigInfo = saved[7]
	})
	initLegacyDescriptors()
}
