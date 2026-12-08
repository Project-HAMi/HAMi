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
	"strings"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Project-HAMi/HAMi/pkg/monitor/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

func TestGPUDeviceCollectionReportsFailureAndContinues(t *testing.T) {
	t.Setenv(util.NodeNameEnvName, "node")
	powerRead := false
	dev := &nvmlmock.Device{
		GetUUIDFunc:             func() (string, nvml.Return) { return "GPU-1", nvml.SUCCESS },
		GetNameFunc:             func() (string, nvml.Return) { return "GPU", nvml.SUCCESS },
		GetMemoryInfoFunc:       func() (nvml.Memory, nvml.Return) { return nvml.Memory{}, nvml.ERROR_UNKNOWN },
		GetUtilizationRatesFunc: func() (nvml.Utilization, nvml.Return) { return nvml.Utilization{}, nvml.ERROR_NOT_SUPPORTED },
		GetTemperatureFunc:      func(nvml.TemperatureSensors) (uint32, nvml.Return) { return 0, nvml.ERROR_NOT_SUPPORTED },
		GetPowerUsageFunc:       func() (uint32, nvml.Return) { powerRead = true; return 0, nvml.ERROR_NOT_SUPPORTED },
		GetTotalEccErrorsFunc: func(nvml.MemoryErrorType, nvml.EccCounterType) (uint64, nvml.Return) {
			return 0, nvml.ERROR_NOT_SUPPORTED
		},
	}
	err := (ClusterManagerCollector{}).collectGPUDeviceMetricsForDevice(make(chan prometheus.Metric, 10), dev, 0)
	if err == nil || !strings.Contains(err.Error(), "memory") {
		t.Fatalf("error = %v, want memory collection failure", err)
	}
	if !powerRead {
		t.Fatal("later independent collectors did not run")
	}
}

func TestGPUDeviceCollectionUnsupportedIsNotFailure(t *testing.T) {
	t.Setenv(util.NodeNameEnvName, "node")
	dev := &nvmlmock.Device{
		GetUUIDFunc:             func() (string, nvml.Return) { return "GPU-1", nvml.SUCCESS },
		GetNameFunc:             func() (string, nvml.Return) { return "GPU", nvml.SUCCESS },
		GetMemoryInfoFunc:       func() (nvml.Memory, nvml.Return) { return nvml.Memory{}, nvml.ERROR_NOT_SUPPORTED },
		GetUtilizationRatesFunc: func() (nvml.Utilization, nvml.Return) { return nvml.Utilization{}, nvml.ERROR_NOT_SUPPORTED },
		GetTemperatureFunc:      func(nvml.TemperatureSensors) (uint32, nvml.Return) { return 0, nvml.ERROR_NOT_SUPPORTED },
		GetPowerUsageFunc:       func() (uint32, nvml.Return) { return 0, nvml.ERROR_NOT_SUPPORTED },
		GetTotalEccErrorsFunc: func(nvml.MemoryErrorType, nvml.EccCounterType) (uint64, nvml.Return) {
			return 0, nvml.ERROR_NOT_SUPPORTED
		},
	}
	if err := (ClusterManagerCollector{}).collectGPUDeviceMetricsForDevice(make(chan prometheus.Metric, 10), dev, 0); err != nil {
		t.Fatalf("unsupported optional metrics: %v", err)
	}
}

func TestGPUECCCollectionReportsFailureAndContinues(t *testing.T) {
	checked := 0
	dev := &nvmlmock.Device{GetTotalEccErrorsFunc: func(_ nvml.MemoryErrorType, _ nvml.EccCounterType) (uint64, nvml.Return) {
		checked++
		if checked == 1 {
			return 0, nvml.ERROR_UNKNOWN
		}
		return 0, nvml.ERROR_NOT_SUPPORTED
	}}
	err := (ClusterManagerCollector{}).collectGPUEccErrorMetrics(make(chan prometheus.Metric, 10), dev, 0, testGPUIdentity("node", "GPU-1", "GPU"))
	if err == nil || !strings.Contains(err.Error(), "corrected") {
		t.Fatalf("error = %v, want corrected ECC error", err)
	}
	if checked != 2 {
		t.Fatalf("queried %d ECC counters, want 2", checked)
	}
}

func TestCollectGPUInfoContinuesAfterDeviceFailure(t *testing.T) {
	for _, failFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "all healthy", true: "first GPU fails"}[failFirst], func(t *testing.T) {
			t.Setenv(util.NodeNameEnvName, "node")
			var visited []int
			var shutdown bool
			gpu := &nvmlmock.Device{
				GetUUIDFunc:             func() (string, nvml.Return) { return "GPU-healthy", nvml.SUCCESS },
				GetNameFunc:             func() (string, nvml.Return) { return "GPU", nvml.SUCCESS },
				GetMemoryInfoFunc:       func() (nvml.Memory, nvml.Return) { return nvml.Memory{Used: 42}, nvml.SUCCESS },
				GetUtilizationRatesFunc: func() (nvml.Utilization, nvml.Return) { return nvml.Utilization{}, nvml.ERROR_NOT_SUPPORTED },
				GetTemperatureFunc:      func(nvml.TemperatureSensors) (uint32, nvml.Return) { return 0, nvml.ERROR_NOT_SUPPORTED },
				GetPowerUsageFunc:       func() (uint32, nvml.Return) { return 0, nvml.ERROR_NOT_SUPPORTED },
				GetTotalEccErrorsFunc: func(nvml.MemoryErrorType, nvml.EccCounterType) (uint64, nvml.Return) {
					return 0, nvml.ERROR_NOT_SUPPORTED
				},
			}
			lib := &nvmlmock.Interface{
				InitFunc:           func() nvml.Return { return nvml.SUCCESS },
				ShutdownFunc:       func() nvml.Return { shutdown = true; return nvml.SUCCESS },
				DeviceGetCountFunc: func() (int, nvml.Return) { return 2, nvml.SUCCESS },
				DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
					visited = append(visited, i)
					if i == 0 && failFirst {
						return nil, nvml.ERROR_GPU_IS_LOST
					}
					return gpu, nvml.SUCCESS
				},
			}
			cc := ClusterManagerCollector{nvml: &gpuNVML{lib.Init, lib.Shutdown, lib.DeviceGetCount, lib.DeviceGetHandleByIndex}}
			ch := make(chan prometheus.Metric, 20)
			err := cc.collectGPUInfo(ch)
			if failFirst && (err == nil || !strings.Contains(err.Error(), "GPU device 0")) {
				t.Fatalf("error = %v, want failure for GPU 0", err)
			}
			if !failFirst && err != nil {
				t.Fatalf("healthy collection: %v", err)
			}
			if len(visited) != 2 || visited[0] != 0 || visited[1] != 1 {
				t.Fatalf("visited GPUs = %v", visited)
			}
			if !shutdown {
				t.Fatal("NVML shutdown was not called")
			}
			close(ch)
			found := false
			for metric := range ch {
				if metric.Desc() != hostGPUdesc {
					continue
				}
				var m dto.Metric
				if err := metric.Write(&m); err != nil {
					t.Fatal(err)
				}
				for _, label := range m.Label {
					if label.GetName() == "device_index" && label.GetValue() == "1" && m.GetGauge().GetValue() == 42 {
						found = true
					}
				}
			}
			if !found {
				t.Fatal("healthy second GPU memory metric missing")
			}
		})
	}
}

func TestCollectReportsGPUQueryFailure(t *testing.T) {
	t.Setenv(util.NodeNameEnvName, "node")
	t.Setenv("HAMI_MONITOR_UNKNOWN_PROCESSES", "false")
	for _, tc := range []struct {
		name      string
		gpuResult nvml.Return
		want      float64
	}{
		{name: "GPU collection succeeds", gpuResult: nvml.SUCCESS, want: 1},
		{name: "GPU collection fails", gpuResult: nvml.ERROR_GPU_IS_LOST, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gpu := &nvmlmock.Device{
				GetUUIDFunc:             func() (string, nvml.Return) { return "GPU-1", nvml.SUCCESS },
				GetNameFunc:             func() (string, nvml.Return) { return "GPU", nvml.SUCCESS },
				GetMemoryInfoFunc:       func() (nvml.Memory, nvml.Return) { return nvml.Memory{Used: 42}, nvml.SUCCESS },
				GetUtilizationRatesFunc: func() (nvml.Utilization, nvml.Return) { return nvml.Utilization{}, nvml.ERROR_NOT_SUPPORTED },
				GetTemperatureFunc:      func(nvml.TemperatureSensors) (uint32, nvml.Return) { return 0, nvml.ERROR_NOT_SUPPORTED },
				GetPowerUsageFunc:       func() (uint32, nvml.Return) { return 0, nvml.ERROR_NOT_SUPPORTED },
				GetTotalEccErrorsFunc: func(nvml.MemoryErrorType, nvml.EccCounterType) (uint64, nvml.Return) {
					return 0, nvml.ERROR_NOT_SUPPORTED
				},
			}
			lib := &nvmlmock.Interface{
				InitFunc:                   func() nvml.Return { return nvml.SUCCESS },
				ShutdownFunc:               func() nvml.Return { return nvml.SUCCESS },
				DeviceGetCountFunc:         func() (int, nvml.Return) { return 1, nvml.SUCCESS },
				DeviceGetHandleByIndexFunc: func(int) (nvml.Device, nvml.Return) { return gpu, tc.gpuResult },
			}
			factory := informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0)
			cc := ClusterManagerCollector{nvml: &gpuNVML{lib.Init, lib.Shutdown, lib.DeviceGetCount, lib.DeviceGetHandleByIndex}, ClusterManager: &ClusterManager{PodLister: factory.Core().V1().Pods().Lister(), containerLister: &nvidia.ContainerLister{}}}
			ch := make(chan prometheus.Metric, 20)
			if err := cc.collectPodAndContainerInfo(ch); err != nil {
				t.Fatalf("pod collection failed: %v", err)
			}
			if err := cc.collectPodAndContainerMigInfo(ch); err != nil {
				t.Fatalf("MIG collection failed: %v", err)
			}
			cc.Collect(ch)
			close(ch)
			for metric := range ch {
				if metric.Desc() != collectSuccessDesc {
					continue
				}
				var m dto.Metric
				if err := metric.Write(&m); err != nil {
					t.Fatal(err)
				}
				if got := m.GetGauge().GetValue(); got != tc.want {
					t.Fatalf("success = %v, want %v", got, tc.want)
				}
				return
			}
			t.Fatal("collect success metric missing")
		})
	}
}
