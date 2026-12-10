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

import (
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

func TestIsUnusableGPU(t *testing.T) {
	for _, ret := range []nvml.Return{
		nvml.ERROR_GPU_IS_LOST,
		nvml.ERROR_UNKNOWN,
		nvml.ERROR_RESET_REQUIRED,
		nvml.ERROR_INSUFFICIENT_POWER,
		nvml.ERROR_IRQ_ISSUE,
	} {
		require.True(t, IsUnusableGPU(ret), ret.Error())
	}
	for _, ret := range []nvml.Return{
		nvml.SUCCESS,
		nvml.ERROR_NOT_SUPPORTED,
		nvml.ERROR_NO_PERMISSION,
		nvml.ERROR_INVALID_ARGUMENT,
		nvml.ERROR_UNINITIALIZED,
	} {
		require.False(t, IsUnusableGPU(ret), ret.Error())
	}
}
