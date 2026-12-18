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

package nvidia

import "github.com/NVIDIA/go-nvml/pkg/nvml"

// IsUnusableGPU reports whether an NVML return code from a per-GPU call means
// that this one GPU cannot be used, for example after it fell off the bus
// (Xid 79) or while it waits for a reset. A walk over all GPUs skips such a
// GPU instead of failing for the whole node. A GPU that fell off the bus
// often reports ERROR_UNKNOWN instead of ERROR_GPU_IS_LOST.
func IsUnusableGPU(ret nvml.Return) bool {
	switch ret {
	case nvml.ERROR_GPU_IS_LOST,
		nvml.ERROR_UNKNOWN,
		nvml.ERROR_RESET_REQUIRED,
		nvml.ERROR_INSUFFICIENT_POWER,
		nvml.ERROR_IRQ_ISSUE:
		return true
	}
	return false
}
