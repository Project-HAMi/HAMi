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

package nvidia

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Project-HAMi/HAMi/pkg/device"
)

const (
	CgroupMode               = "cgroup"
	CgroupComputeTimeSlicing = "time-slicing"
	CgroupComputeMPSV3       = "mps-v3"
	CgroupComputeModeKey     = "cgroupComputeMode"
	CgroupComputeLabel       = "hami.io/cgroup-compute"
	CgroupFallbackLabel      = "hami.io/cgroup-fallback"
	CgroupMinDriverMajor     = 620
	CgroupMemoryLimitEnv     = "NVIDIA_GPU_MEMORY_LIMIT"
	CgroupMemoryRequestEnv   = "NVIDIA_GPU_MEMORY_REQUEST"
	cgroupFallbackDriver     = "driver-before-620"
)

// CgroupNodeConfig is the per-node cgroup backend policy. The object replaces
// as a unit, the same way mpsv3 does.
type CgroupNodeConfig struct {
	ComputeMode        string `json:"computeMode,omitempty" yaml:"computeMode,omitempty"`
	FallbackToHamiCore *bool  `json:"fallbackToHamiCore,omitempty" yaml:"fallbackToHamiCore,omitempty"`
}

// CgroupStartup is the result of checking the driver against the selected
// cgroup submode. Err is set whenever the requested backend cannot run.
// Mode is hami-core when the fallback policy executes, and empty when the
// caller must stop.
type CgroupStartup struct {
	Mode           string
	Compute        string
	FallbackReason string
	Err            error
}

// CgroupFallbackEnabled reports whether a driver rejection should switch the
// node to hami-core. Fallback is opt-in: a missing config fails startup.
func CgroupFallbackEnabled(cfg *CgroupNodeConfig) bool {
	if cfg == nil || cfg.FallbackToHamiCore == nil {
		return false
	}
	return *cfg.FallbackToHamiCore
}

// DriverMajor parses the leading component of an NVIDIA driver version.
func DriverMajor(version string) (int, error) {
	major, _, _ := strings.Cut(strings.TrimSpace(version), ".")
	n, err := strconv.Atoi(major)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("cannot parse NVIDIA driver version %q", version)
	}
	return n, nil
}

// ResolveCgroupStartup decides whether cgroup can run. A driver older than
// r620 always produces an error. When fallback is set, Mode is hami-core so
// the caller still starts; otherwise Mode is empty and startup must fail.
func ResolveCgroupStartup(driverMajor int, compute string, fallback bool) CgroupStartup {
	resolved, err := normalizeCgroupCompute(compute)
	if err != nil {
		return CgroupStartup{Err: err}
	}
	if driverMajor < CgroupMinDriverMajor {
		err = fmt.Errorf("cgroup backend requires NVIDIA driver r%d or newer, got r%d", CgroupMinDriverMajor, driverMajor)
		decision := CgroupStartup{Err: err}
		if fallback {
			decision.Mode = HamiCoreMode
			decision.Compute = HamiCoreMode
			decision.FallbackReason = cgroupFallbackDriver
		}
		return decision
	}
	return CgroupStartup{Mode: CgroupMode, Compute: resolved}
}

func normalizeCgroupCompute(compute string) (string, error) {
	switch compute {
	case "", CgroupComputeTimeSlicing:
		return CgroupComputeTimeSlicing, nil
	case CgroupComputeMPSV3:
		return CgroupComputeMPSV3, nil
	default:
		return "", fmt.Errorf("unknown cgroup computeMode %q (want time-slicing or mps-v3)", compute)
	}
}

// UsesMPSV3Compute reports whether a cgroup device enforces compute through
// its mps-v3 configuration. cgroup time-slicing does not.
func UsesMPSV3Compute(dev *device.DeviceUsage) bool {
	if dev == nil || dev.Mode != CgroupMode || dev.CustomInfo == nil {
		return false
	}
	compute, _ := dev.CustomInfo[CgroupComputeModeKey].(string)
	return compute == CgroupComputeMPSV3
}

// MinQuotaCores returns the fewest cores Fit can charge a pod that requests
// cores, given the GPU modes its annotations allow. Admission checks the core
// quota before a GPU is chosen, so it must not count more than this. Fit
// checks the real charge.
func MinQuotaCores(annotations map[string]string, cores int64) int64 {
	_, sms, _, err := MPSV3Request(annotations)
	if err != nil {
		return cores // no GPU accepts the pod
	}
	if sms > 0 {
		// A static SM partition is charged its share of the GPU's SMs.
		return min(cores, 1)
	}
	if _, ok := annotations[MPSV3ComputeModeAnnotation]; ok {
		return cores // only mps-v3 GPUs accept the pod, and they charge its cores
	}
	mode := annotations[AllocateMode]
	if MatchesOperatingMode(mode, CgroupMode) {
		return 0 // time-slicing charges no cores
	}
	if MatchesOperatingMode(mode, MigMode) {
		// A slice is charged the cores of its profile.
		return min(cores, 1)
	}
	return cores
}

// CgroupMemoryControllerReady accepts the misc controller used before kernel
// 6.14 and the dmem controller used after it.
func CgroupMemoryControllerReady(controllers string) error {
	for name := range strings.FieldsSeq(controllers) {
		if name == "misc" || name == "dmem" {
			return nil
		}
	}
	return fmt.Errorf("cgroup GPU memory needs the misc controller (kernels before 6.14) or the dmem controller, found %q", strings.TrimSpace(controllers))
}

// CgroupHardLimitEnv is the only container environment the cgroup backend
// injects. NVIDIA_GPU_MEMORY_REQUEST is pinned to 0 so the CDI hook does not
// accumulate dmem.min on ancestor cgroups. It never sets CUDA_DEVICE_SM_LIMIT
// or CUDA_MPS_PIPE_DIRECTORY.
func CgroupHardLimitEnv(limitsMiB []int64) (map[string]string, error) {
	if len(limitsMiB) == 0 {
		return nil, fmt.Errorf("cgroup mode requires nvidia.com/gpumem")
	}
	limit := limitsMiB[0]
	for _, v := range limitsMiB[1:] {
		if v != limit {
			return nil, fmt.Errorf("cgroup mode applies one hard memory limit per container, got %dMiB and %dMiB", limit, v)
		}
	}
	if limit <= 0 {
		return nil, fmt.Errorf("cgroup mode requires a positive nvidia.com/gpumem hard limit, got %d", limit)
	}
	return map[string]string{
		CgroupMemoryLimitEnv:   strconv.FormatInt(limit, 10),
		CgroupMemoryRequestEnv: "0",
	}, nil
}
