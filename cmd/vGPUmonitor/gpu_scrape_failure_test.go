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
