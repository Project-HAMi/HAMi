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

package config

import (
	"cmp"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"go.yaml.in/yaml/v2"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/amd"
	"github.com/Project-HAMi/HAMi/pkg/device/ascend"
	"github.com/Project-HAMi/HAMi/pkg/device/awsneuron"
	"github.com/Project-HAMi/HAMi/pkg/device/biren"
	"github.com/Project-HAMi/HAMi/pkg/device/cambricon"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/enflame"
	"github.com/Project-HAMi/HAMi/pkg/device/googletpu"
	"github.com/Project-HAMi/HAMi/pkg/device/hygon"
	"github.com/Project-HAMi/HAMi/pkg/device/iluvatar"
	"github.com/Project-HAMi/HAMi/pkg/device/kunlun"
	"github.com/Project-HAMi/HAMi/pkg/device/metax"
	"github.com/Project-HAMi/HAMi/pkg/device/mthreads"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/device/remotegpu"
	"github.com/Project-HAMi/HAMi/pkg/device/tecorigin"
	"github.com/Project-HAMi/HAMi/pkg/device/vastai"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

func loadTestConfig() string {
	return `
nvidia:
  resourceCountName: nvidia.com/gpu
  resourceMemoryName: nvidia.com/gpumem
  resourceMemoryPercentageName: nvidia.com/gpumem-percentage
  resourceCoreName: nvidia.com/gpucores
  resourcePriorityName: nvidia.com/priority
  overwriteEnv: false
  defaultMemory: 0
  defaultCores: 0
  defaultGPUNum: 1
cambricon:
  resourceCountName: cambricon.com/vmlu
  resourceMemoryName: cambricon.com/mlu.smlu.vmemory
  resourceCoreName: cambricon.com/mlu.smlu.vcore
hygon:
  resourceCountName: hygon.com/hcunum
  resourceMemoryName: hygon.com/hcumem
  resourceCoreName: hygon.com/hcucores
metax:
  resourceCountName: "metax-tech.com/gpu"
enflame:
  resourceNameGCU: "enflame.com/gcu"
  resourceNameDRSGCU: "enflame.com/drs-gcu"
  resourceNameGCUMemory: "enflame.com/gcu-memory"
  resourceNameGCUCore: "enflame.com/gcu-core"
mthreads:
  resourceCountName: "mthreads.com/vgpu"
  resourceMemoryName: "mthreads.com/sgpu-memory"
  resourceCoreName: "mthreads.com/sgpu-core"
iluvatars:
- chipName: MR-V100
  commonWord: MR-V100
  resourceCountName: iluvatar.ai/MR-V100-vgpu
  resourceMemoryName: iluvatar.ai/MR-V100.vMem
  resourceCoreName: iluvatar.ai/MR-V100.vCore
- chipName: MR-V100A
  commonWord: MR-V100A
  resourceCountName: iluvatar.ai/MR-V100A-vgpu
  resourceMemoryName: iluvatar.ai/MR-V100A.vMem
  resourceCoreName: iluvatar.ai/MR-V100A.vCore
- chipName: MR-V50
  commonWord: MR-V50
  resourceCountName: iluvatar.ai/MR-V50-vgpu
  resourceMemoryName: iluvatar.ai/MR-V50.vMem
  resourceCoreName: iluvatar.ai/MR-V50.vCore
- chipName: MR-V50A
  commonWord: MR-V50A
  resourceCountName: iluvatar.ai/MR-V50A-vgpu
  resourceMemoryName: iluvatar.ai/MR-V50A.vMem
  resourceCoreName: iluvatar.ai/MR-V50A.vCore
- chipName: BI-V150
  commonWord: BI-V150
  resourceCountName: iluvatar.ai/BI-V150-vgpu
  resourceMemoryName: iluvatar.ai/BI-V150.vMem
  resourceCoreName: iluvatar.ai/BI-V150.vCore
- chipName: BI-V100
  commonWord: BI-V100
  resourceCountName: iluvatar.ai/BI-V100-vgpu
  resourceMemoryName: iluvatar.ai/BI-V100.vMem
  resourceCoreName: iluvatar.ai/BI-V100.vCore
kunlun:
  resourceCountName: "kunlunxin.com/xpu"
tecorigin:
  resourceCountName: "tecorigin.com/gpucore"
googletpu:
  resourceCountName: "google.com/tpu"
vnpus:
  hamiVnpuCore: false
  configs:
  - chipName: 910A
    commonWord: Ascend910A
    resourceName: huawei.com/Ascend910A
    resourceMemoryName: huawei.com/Ascend910A-memory
    memoryAllocatable: 32768
    memoryCapacity: 32768
    aiCore: 30
    templates:
      - name: vir02
        memory: 2184
        aiCore: 2
      - name: vir04
        memory: 4369
        aiCore: 4
      - name: vir08
        memory: 8738
        aiCore: 8
      - name: vir16
        memory: 17476
        aiCore: 16
  - chipName: 910B2
    commonWord: Ascend910B2
    resourceName: huawei.com/Ascend910B2
    resourceMemoryName: huawei.com/Ascend910B2-memory
    memoryAllocatable: 65536
    memoryCapacity: 65536
    aiCore: 24
    aiCPU: 6
    templates:
      - name: vir03_1c_8g
        memory: 8192
        aiCore: 3
        aiCPU: 1
      - name: vir06_1c_16g
        memory: 16384
        aiCore: 6
        aiCPU: 1
      - name: vir12_3c_32g
        memory: 32768
        aiCore: 12
        aiCPU: 3
  - chipName: 910B3
    commonWord: Ascend910B3
    resourceName: huawei.com/Ascend910B3
    resourceMemoryName: huawei.com/Ascend910B3-memory
    memoryAllocatable: 65536
    memoryCapacity: 65536
    aiCore: 20
    aiCPU: 7
    templates:
      - name: vir05_1c_16g
        memory: 16384
        aiCore: 5
        aiCPU: 1
      - name: vir10_3c_32g
        memory: 32768
        aiCore: 10
        aiCPU: 3
  - chipName: 910B4
    commonWord: Ascend910B4
    resourceName: huawei.com/Ascend910B4
    resourceMemoryName: huawei.com/Ascend910B4-memory
    memoryAllocatable: 32768
    memoryCapacity: 32768
    aiCore: 20
    aiCPU: 7
    templates:
      - name: vir05_1c_8g
        memory: 8192
        aiCore: 5
        aiCPU: 1
      - name: vir10_3c_16g
        memory: 16384
        aiCore: 10
        aiCPU: 3
  - chipName: 310P3
    commonWord: Ascend310P
    resourceName: huawei.com/Ascend310P
    resourceMemoryName: huawei.com/Ascend310P-memory
    memoryAllocatable: 21527
    memoryCapacity: 24576
    aiCore: 8
    aiCPU: 7
    templates:
      - name: vir01
        memory: 3072
        aiCore: 1
        aiCPU: 1
      - name: vir02
        memory: 6144
        aiCore: 2
        aiCPU: 2
      - name: vir04
        memory: 12288
        aiCore: 4
        aiCPU: 4`
}

func Test_LoadConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "device-config.yaml")
	assert.NilError(t, os.WriteFile(path, []byte(loadTestConfig()), 0o600))

	configData, err := LoadConfig(path)
	assert.NilError(t, err)

	dataDrivenTests := []struct {
		name           string
		expectedConfig any
		actualConfig   any
	}{
		{"NVIDIA Config", createNvidiaConfig(), configData.NvidiaConfig},
		{"Cambricon Config", createCambriconConfig(), configData.CambriconConfig},
		{"Hygon Config", createHygonConfig(), configData.HygonConfig},
		{"Mthreads Config", createMthreadsConfig(), configData.MthreadsConfig},
		{"Metax Config", createMetaxConfig(), configData.MetaxConfig},
		{"Enflame Config", createEnflameConfig(), configData.EnflameConfig},
		{"Kunlun Config", createKunlunConfig(), configData.KunlunConfig},
		{"Tecorigin Config", createTecoriginConfig(), configData.TecoConfig},
		{"Google TPU Config", createGoogleTPUConfig(), configData.GoogleTPUConfig},
	}

	for _, test := range dataDrivenTests {
		t.Run(test.name, func(t *testing.T) {
			assert.DeepEqual(t, test.expectedConfig, test.actualConfig)
		})
	}

	expectedVNPUs := createVNPUConfigs()
	assert.DeepEqual(t, configData.VNPUs, expectedVNPUs)
	expectedIluvatars := createIluvatarConfigs()
	assert.DeepEqual(t, configData.IluvatarConfig, expectedIluvatars)
}

func TestLoadConfigRemoteGPUSessionImagePullSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "device-config.yaml")
	config := "remotegpu:\n  sessionImagePullSecrets:\n    - global-registry\n    - session-registry\n"
	assert.NilError(t, os.WriteFile(path, []byte(config), 0o600))

	configData, err := LoadConfig(path)
	assert.NilError(t, err)
	assert.DeepEqual(t, configData.RemoteGPUConfig.SessionImagePullSecrets, []string{
		"global-registry",
		"session-registry",
	})
}

func TestLoadConfigENPUPolicy(t *testing.T) {
	for _, test := range []struct {
		name, yamlValue, wantPolicy string
	}{
		{name: "canonical policy", yamlValue: "elastic", wantPolicy: "elastic"},
		{name: "text alias", yamlValue: "' FIXED_SHARE '", wantPolicy: " FIXED_SHARE "},
		{name: "numeric alias", yamlValue: "3", wantPolicy: "3"},
		{name: "empty string", yamlValue: "''", wantPolicy: ""},
		{name: "whitespace-only string", yamlValue: "' '", wantPolicy: " "},
		{name: "null", yamlValue: "null", wantPolicy: ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "device-config.yaml")
			config := "vnpus:\n  enpuPolicy: " + test.yamlValue + "\n"
			assert.NilError(t, os.WriteFile(path, []byte(config), 0o600))

			configData, err := LoadConfig(path)
			assert.NilError(t, err)
			assert.Equal(t, configData.VNPUs.EnpuPolicy, test.wantPolicy)
		})
	}
}

func TestLoadConfigRejectsInvalidFields(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		wantErr string
	}{
		{
			name:   "valid configuration",
			config: loadTestConfig(),
		},
		{
			name:   "valid Ascend mode",
			config: "vnpus:\n  hamiVnpuMode: enpu\n",
		},
		{
			name:    "invalid Ascend mode",
			config:  "vnpus:\n  hamiVnpuMode: enup\n",
			wantErr: "vnpus.hamiVnpuMode",
		},
		{
			name:    "invalid Ascend ENPU policy",
			config:  "vnpus:\n  enpuPolicy: elatsic\n",
			wantErr: `vnpus.enpuPolicy: invalid ENPU scheduling policy "elatsic"`,
		},
		{
			name:    "removed Ascend ENPU flag",
			config:  "vnpus:\n  enpu: true\n",
			wantErr: "field enpu not found",
		},
		{
			name:    "unknown top-level field",
			config:  "unknown: true\n",
			wantErr: "field unknown not found",
		},
		{
			name: "unknown nested field",
			config: "nvidia:\n" +
				"  resourceCountNmae: nvidia.com/gpu\n",
			wantErr: "field resourceCountNmae not found",
		},
		{
			name: "duplicate field",
			config: "nvidia:\n" +
				"  resourceCountName: nvidia.com/gpu\n" +
				"  resourceCountName: nvidia.com/gpu2\n",
			wantErr: "resourceCountName already set",
		},
		{
			name: "invalid value type",
			config: "nvidia:\n" +
				"  defaultGPUNum: not-a-number\n",
			wantErr: "cannot unmarshal",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "device-config.yaml")
			assert.NilError(t, os.WriteFile(path, []byte(test.config), 0o600))

			_, err := LoadConfig(path)
			if test.wantErr == "" {
				assert.NilError(t, err)
				return
			}
			assert.ErrorContains(t, err, test.wantErr)
		})
	}
}

func createNvidiaConfig() nvidia.NvidiaConfig {
	return nvidia.NvidiaConfig{
		ResourceCountName:            "nvidia.com/gpu",
		ResourceMemoryName:           "nvidia.com/gpumem",
		ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
		ResourceCoreName:             "nvidia.com/gpucores",
		ResourcePriority:             "nvidia.com/priority",
		OverwriteEnv:                 false,
		DefaultMemory:                0,
		DefaultCores:                 0,
		DefaultGPUNum:                1,
	}
}

func createCambriconConfig() cambricon.CambriconConfig {
	return cambricon.CambriconConfig{
		ResourceCountName:  "cambricon.com/vmlu",
		ResourceMemoryName: "cambricon.com/mlu.smlu.vmemory",
		ResourceCoreName:   "cambricon.com/mlu.smlu.vcore",
	}
}

func createHygonConfig() hygon.HygonConfig {
	return hygon.HygonConfig{
		ResourceCountName:  "hygon.com/hcunum",
		ResourceMemoryName: "hygon.com/hcumem",
		ResourceCoreName:   "hygon.com/hcucores",
	}
}

func createMthreadsConfig() mthreads.MthreadsConfig {
	return mthreads.MthreadsConfig{
		ResourceCountName:  "mthreads.com/vgpu",
		ResourceMemoryName: "mthreads.com/sgpu-memory",
		ResourceCoreName:   "mthreads.com/sgpu-core",
	}
}

func createMetaxConfig() metax.MetaxConfig {
	return metax.MetaxConfig{
		ResourceCountName: "metax-tech.com/gpu",
	}
}

func createEnflameConfig() enflame.EnflameConfig {
	return enflame.EnflameConfig{
		ResourceNameGCU:    "enflame.com/gcu",
		ResourceNameDRSGCU: "enflame.com/drs-gcu",
		ResourceNameMemory: "enflame.com/gcu-memory",
		ResourceNameCore:   "enflame.com/gcu-core",
	}
}

func createKunlunConfig() kunlun.KunlunConfig {
	return kunlun.KunlunConfig{
		ResourceCountName: "kunlunxin.com/xpu",
	}
}

func createTecoriginConfig() tecorigin.TecoConfig {
	return tecorigin.TecoConfig{
		ResourceCountName: "tecorigin.com/gpucore",
	}
}

func createGoogleTPUConfig() googletpu.GoogleTPUConfig {
	return googletpu.GoogleTPUConfig{
		ResourceCountName: "google.com/tpu",
	}
}

func createVNPUConfigs() ascend.VNPUs {
	return ascend.VNPUs{
		Configs: []ascend.VNPUConfig{
			{
				ChipName:           "910A",
				CommonWord:         "Ascend910A",
				ResourceName:       "huawei.com/Ascend910A",
				ResourceMemoryName: "huawei.com/Ascend910A-memory",
				MemoryAllocatable:  32768,
				MemoryCapacity:     32768,
				AICore:             30,
				Templates: []ascend.Template{
					{Name: "vir02", Memory: 2184, AICore: 2},
					{Name: "vir04", Memory: 4369, AICore: 4},
					{Name: "vir08", Memory: 8738, AICore: 8},
					{Name: "vir16", Memory: 17476, AICore: 16},
				},
			},
			{
				ChipName:           "910B2",
				CommonWord:         "Ascend910B2",
				ResourceName:       "huawei.com/Ascend910B2",
				ResourceMemoryName: "huawei.com/Ascend910B2-memory",
				MemoryAllocatable:  65536,
				MemoryCapacity:     65536,
				AICore:             24,
				AICPU:              6,
				Templates: []ascend.Template{
					{Name: "vir03_1c_8g", Memory: 8192, AICore: 3, AICPU: 1},
					{Name: "vir06_1c_16g", Memory: 16384, AICore: 6, AICPU: 1},
					{Name: "vir12_3c_32g", Memory: 32768, AICore: 12, AICPU: 3},
				},
			},
			{
				ChipName:           "910B3",
				CommonWord:         "Ascend910B3",
				ResourceName:       "huawei.com/Ascend910B3",
				ResourceMemoryName: "huawei.com/Ascend910B3-memory",
				MemoryAllocatable:  65536,
				MemoryCapacity:     65536,
				AICore:             20,
				AICPU:              7,
				Templates: []ascend.Template{
					{Name: "vir05_1c_16g", Memory: 16384, AICore: 5, AICPU: 1},
					{Name: "vir10_3c_32g", Memory: 32768, AICore: 10, AICPU: 3},
				},
			},
			{
				ChipName:           "910B4",
				CommonWord:         "Ascend910B4",
				ResourceName:       "huawei.com/Ascend910B4",
				ResourceMemoryName: "huawei.com/Ascend910B4-memory",
				MemoryAllocatable:  32768,
				MemoryCapacity:     32768,
				AICore:             20,
				AICPU:              7,
				Templates: []ascend.Template{
					{Name: "vir05_1c_8g", Memory: 8192, AICore: 5, AICPU: 1},
					{Name: "vir10_3c_16g", Memory: 16384, AICore: 10, AICPU: 3},
				},
			},
			{
				ChipName:           "310P3",
				CommonWord:         "Ascend310P",
				ResourceName:       "huawei.com/Ascend310P",
				ResourceMemoryName: "huawei.com/Ascend310P-memory",
				MemoryAllocatable:  21527,
				MemoryCapacity:     24576,
				AICore:             8,
				AICPU:              7,
				Templates: []ascend.Template{
					{Name: "vir01", Memory: 3072, AICore: 1, AICPU: 1},
					{Name: "vir02", Memory: 6144, AICore: 2, AICPU: 2},
					{Name: "vir04", Memory: 12288, AICore: 4, AICPU: 4},
				},
			},
		},
	}
}

func createIluvatarConfigs() []iluvatar.IluvatarConfig {
	return []iluvatar.IluvatarConfig{
		{
			ChipName:           "MR-V100",
			CommonWord:         "MR-V100",
			ResourceCountName:  "iluvatar.ai/MR-V100-vgpu",
			ResourceMemoryName: "iluvatar.ai/MR-V100.vMem",
			ResourceCoreName:   "iluvatar.ai/MR-V100.vCore",
		},
		{
			ChipName:           "MR-V100A",
			CommonWord:         "MR-V100A",
			ResourceCountName:  "iluvatar.ai/MR-V100A-vgpu",
			ResourceMemoryName: "iluvatar.ai/MR-V100A.vMem",
			ResourceCoreName:   "iluvatar.ai/MR-V100A.vCore",
		},
		{
			ChipName:           "MR-V50",
			CommonWord:         "MR-V50",
			ResourceCountName:  "iluvatar.ai/MR-V50-vgpu",
			ResourceMemoryName: "iluvatar.ai/MR-V50.vMem",
			ResourceCoreName:   "iluvatar.ai/MR-V50.vCore",
		},
		{
			ChipName:           "MR-V50A",
			CommonWord:         "MR-V50A",
			ResourceCountName:  "iluvatar.ai/MR-V50A-vgpu",
			ResourceMemoryName: "iluvatar.ai/MR-V50A.vMem",
			ResourceCoreName:   "iluvatar.ai/MR-V50A.vCore",
		},
		{
			ChipName:           "BI-V150",
			CommonWord:         "BI-V150",
			ResourceCountName:  "iluvatar.ai/BI-V150-vgpu",
			ResourceMemoryName: "iluvatar.ai/BI-V150.vMem",
			ResourceCoreName:   "iluvatar.ai/BI-V150.vCore",
		},
		{
			ChipName:           "BI-V100",
			CommonWord:         "BI-V100",
			ResourceCountName:  "iluvatar.ai/BI-V100-vgpu",
			ResourceMemoryName: "iluvatar.ai/BI-V100.vMem",
			ResourceCoreName:   "iluvatar.ai/BI-V100.vCore",
		},
	}
}

func setupTest(t *testing.T) (map[string]string, map[string]device.Devices) {
	t.Helper()

	configMapData := loadTestConfig()
	var configData Config
	err := yaml.Unmarshal([]byte(configMapData), &configData)
	assert.NilError(t, err)

	err = InitDevicesWithConfig(&configData)
	assert.NilError(t, err)

	// Expected devices map
	expectedDevices := map[string]string{
		nvidia.NvidiaGPUDevice:       nvidia.NvidiaGPUDevice,
		cambricon.CambriconMLUDevice: cambricon.CambriconMLUCommonWord,
		hygon.HygonHCUDevice:         hygon.HygonHCUCommonWord,
		mthreads.MthreadsGPUDevice:   mthreads.MthreadsGPUCommonWord,
		metax.MetaxGPUDevice:         metax.MetaxGPUCommonWord,
		metax.MetaxSGPUDevice:        metax.MetaxSGPUCommonWord,
		enflame.EnflameGCUDevice:     enflame.EnflameGCUCommonWord,
		enflame.EnflameVGCUDevice:    enflame.EnflameVGCUCommonWord,
		kunlun.KunlunGPUDevice:       kunlun.KunlunGPUCommonWord,
		kunlun.XPUDevice:             kunlun.XPUCommonWord,
		awsneuron.AWSNeuronDevice:    awsneuron.AWSNeuronCommonWord,
		amd.AMDDevice:                amd.AMDDevice,
		vastai.VastaiDevice:          vastai.VastaiCommonWord,
		biren.BirenDevice:            biren.BirenCommonWord,
		tecorigin.TecoDevice:         tecorigin.TecoCommonWord,
		googletpu.GoogleTPUDevice:    googletpu.GoogleTPUCommonWord,
		remotegpu.RemoteGPUDevice:    remotegpu.RemoteGPUCommonWord,
	}

	return expectedDevices, device.DevicesMap
}

func containsString(slice []string, str string) bool {
	return slices.Contains(slice, str)
}

// Test_InitDevicesWithConfig_Success tests the initialization of devices with the provided config.
func Test_InitDevicesWithConfig_Success(t *testing.T) {
	expectedDevices, devicesMap := setupTest(t)

	assert.Assert(t, len(devicesMap) > 0, "Expected devicesMap to be populated")
	assert.Equal(t, len(device.DevicesToHandle), len(expectedDevices), "Expected DevicesToHandle to contain all devices")

	for deviceType, commonWord := range expectedDevices {
		assert.Assert(t, devicesMap[deviceType] != nil, fmt.Sprintf("Expected %s device to be initialized", deviceType))
		assert.Assert(t, containsString(device.DevicesToHandle, commonWord), fmt.Sprintf("Expected common word %s to be in DevicesToHandle", commonWord))
	}
}

// Test_InitDevicesWithConfig_InvalidConfig tests the behavior of InitDevicesWithConfig with invalid configurations.
func Test_InitDevicesWithConfig_InvalidConfig(t *testing.T) {
	// Provide an intentionally constructed invalid configuration
	configData := Config{
		IluvatarConfig: []iluvatar.IluvatarConfig{},
	}

	err := InitDevicesWithConfig(&configData)
	assert.ErrorContains(t, err, "all configurations are empty", "Expected initialization to fail with 'NvidiaConfig is empty' error")

}

func Test_GetDevices(t *testing.T) {
	expectedDevices, _ := setupTest(t)

	devices := device.GetDevices()

	assert.Assert(t, len(devices) > 0, "Expected devicesMap to be populated")
	assert.Equal(t, len(devices), len(expectedDevices), "Expected devicesMap to contain all initialized devices")

	for deviceType := range expectedDevices {
		if devices[deviceType] == nil {
			t.Errorf("Expected %s device to be initialized", deviceType)
		}
	}
}

func Test_InitDefaultDevices(t *testing.T) {
	InitDefaultDevices()
	assert.Assert(t, len(device.DevicesMap) > 0, "Expected devicesMap to be populated")
	assert.Assert(t, len(device.DevicesToHandle) > 0, "Expected DevicesToHandle to be populated")
}
func Test_GlobalFlagSet(t *testing.T) {
	fs := GlobalFlagSet()
	fs.Parse([]string{"-debug=true", "-device-config-file=test-config-file.yaml"})
	assert.Assert(t, DebugMode, "Expected DebugMode to be true")
	assert.Equal(t, configFile, "test-config-file.yaml", "Expected configFile to be test-config-file.yaml")
}

// The device configuration sets these resource names when the devices are
// initialized, so the flags that used to set them had no effect.
func Test_GlobalFlagSetDropsResourceNameFlags(t *testing.T) {
	fs := GlobalFlagSet()
	for _, name := range []string{
		"cambricon-mlu-name", "cambricon-mlu-memory", "cambricon-mlu-cores",
		"mthreads-name", "mthreads-memory", "mthreads-cores",
		"kunlun-name", "kunlun-vcount", "kunlun-vmemory",
		"metax-name", "metax-vcount", "metax-vcore", "metax-vmemory", "sgpu-topology-aware",
		"enflame-gcu-resource-name", "enflame-drs-gcu-resource-name",
		"enflame-gcu-memory-resource-name", "enflame-gcu-core-resource-name",
		"enflame-vgcu-resource-name", "enflame-vgcu-legacy-resource-name",
		"enflame-vgcu-percentage-resource-name",
	} {
		assert.Assert(t, fs.Lookup(name) == nil, "flag --%s is still registered", name)
	}
	for _, name := range []string{"enable-ascend", "enable-iluvatar", "hcu-prefix", "debug", "device-config-file"} {
		assert.Assert(t, fs.Lookup(name) != nil, "flag --%s is missing", name)
	}
}

func Test_validateConfig(t *testing.T) {
	validConfig := &Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "nvidia.com/gpu",
			ResourceMemoryName:           "nvidia.com/gpumem",
			ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
			ResourceCoreName:             "nvidia.com/gpucores",
			ResourcePriority:             "nvidia.com/priority",
			OverwriteEnv:                 false,
			DefaultMemory:                0,
			DefaultCores:                 0,
			DefaultGPUNum:                1,
		},
	}
	emptyConfig := &Config{
		IluvatarConfig: []iluvatar.IluvatarConfig{},
	}
	vastaiOnly := &Config{
		VastaiConfig: vastai.VastaiConfig{ResourceCountName: "vastaitech.com/vgpu"},
	}
	birenOnly := &Config{
		BirenConfig: biren.BirenConfig{ResourceCountName: "birentech.com/gpu"},
	}
	tecoriginOnly := &Config{
		TecoConfig: tecorigin.TecoConfig{ResourceCountName: "tecorigin.com/gpucore"},
	}
	googleTPUOnly := &Config{
		GoogleTPUConfig: googletpu.GoogleTPUConfig{ResourceCountName: "google.com/tpu"},
	}

	coresTooHigh := &Config{
		NvidiaConfig: nvidia.NvidiaConfig{ResourceCountName: "nvidia.com/gpu", DefaultCores: 101},
	}
	coresNegative := &Config{
		NvidiaConfig: nvidia.NvidiaConfig{ResourceCountName: "nvidia.com/gpu", DefaultCores: -1},
	}
	memoryNegative := &Config{
		NvidiaConfig: nvidia.NvidiaConfig{ResourceCountName: "nvidia.com/gpu", DefaultMemory: -1},
	}
	// DefaultGPUNum is zero whenever the key is omitted, and nvidia reads it as
	// "do not inject a default", so it must stay acceptable.
	noDefaultGPUNum := &Config{
		NvidiaConfig: nvidia.NvidiaConfig{ResourceCountName: "nvidia.com/gpu", DefaultGPUNum: 0},
	}

	tests := []struct {
		name    string
		config  *Config
		wantErr string
	}{
		{"Valid config", validConfig, ""},
		{"Empty config", emptyConfig, "all configurations are empty"},
		{"Vastai only", vastaiOnly, ""},
		{"Biren only", birenOnly, ""},
		{"Tecorigin only", tecoriginOnly, ""},
		{"Google TPU only", googleTPUOnly, ""},
		{"DefaultCores above 100", coresTooHigh, "defaultCores is a percentage"},
		{"DefaultCores negative", coresNegative, "defaultCores is a percentage"},
		{"DefaultMemory negative", memoryNegative, "defaultMemory must not be negative"},
		{"DefaultGPUNum zero is accepted", noDefaultGPUNum, ""},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateConfig(test.config)
			if test.wantErr == "" {
				assert.NilError(t, err)
				return
			}
			assert.ErrorContains(t, err, test.wantErr)
		})
	}
}

func Test_validateConfig_ReportsEveryViolation(t *testing.T) {
	err := validateConfig(&Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName: "nvidia.com/gpu",
			DefaultCores:      101,
			DefaultMemory:     -1,
		},
	})
	assert.ErrorContains(t, err, "defaultCores is a percentage")
	assert.ErrorContains(t, err, "defaultMemory must not be negative")
}

// stubDevices is a device.Devices whose only meaningful behaviour is the
// resource names it advertises, which is all validateRegisteredDevices reads.
// Real backends set package-level globals in their constructors, which would
// leak between tests.
type stubDevices struct {
	names device.ResourceNames
}

func (s stubDevices) GetResourceNames() device.ResourceNames { return s.names }
func (s stubDevices) CommonWord() string                     { return "stub" }
func (s stubDevices) NodeCleanUp(nn string) error            { return nil }

func (s stubDevices) MutateAdmission(ctr *corev1.Container, pod *corev1.Pod) (bool, error) {
	return false, nil
}
func (s stubDevices) CheckHealth(devType string, n *corev1.Node) (bool, bool) { return true, true }
func (s stubDevices) GetNodeDevices(n corev1.Node) ([]*device.DeviceInfo, error) {
	return nil, nil
}
func (s stubDevices) LockNode(n *corev1.Node, p *corev1.Pod) error        { return nil }
func (s stubDevices) ReleaseNodeLock(n *corev1.Node, p *corev1.Pod) error { return nil }
func (s stubDevices) GenerateResourceRequests(ctr *corev1.Container) (device.ContainerDeviceRequest, error) {
	return device.ContainerDeviceRequest{}, nil
}

func (s stubDevices) PatchAnnotations(pod *corev1.Pod, annoinput *map[string]string, pd device.PodDevices) map[string]string {
	return *annoinput
}

func (s stubDevices) ScoreNode(node *corev1.Node, podDevices device.PodSingleDevice, previous []*device.DeviceUsage, policy string) float32 {
	return 0
}

func (s stubDevices) AddResourceUsage(pod *corev1.Pod, n *device.DeviceUsage, ctr *device.ContainerDevice) error {
	return nil
}

func (s stubDevices) Fit(devices []*device.DeviceUsage, request device.ContainerDeviceRequest, pod *corev1.Pod, nodeInfo *device.NodeInfo, allocated *device.PodDevices) (bool, map[string]device.ContainerDevices, string) {
	return false, nil, ""
}

func Test_validateRegisteredDevices(t *testing.T) {
	tests := []struct {
		name    string
		devices map[string]device.Devices
		wantErr string
	}{
		{
			name:    "no devices registered",
			devices: map[string]device.Devices{},
		},
		{
			name: "distinct resource names",
			devices: map[string]device.Devices{
				"A": stubDevices{names: device.ResourceNames{ResourceCountName: "a.com/gpu"}},
				"B": stubDevices{names: device.ResourceNames{ResourceCountName: "b.com/gpu"}},
			},
		},
		{
			name: "two backends claiming one resource",
			devices: map[string]device.Devices{
				"A": stubDevices{names: device.ResourceNames{ResourceCountName: "shared.com/gpu"}},
				"B": stubDevices{names: device.ResourceNames{ResourceCountName: "shared.com/gpu"}},
			},
			wantErr: `A and B both claim resource "shared.com/gpu"`,
		},
		{
			// Unconfigured backends advertise no count name. The default
			// configuration registers several of them, so this must not be
			// mistaken for a collision.
			name: "unconfigured backends are not a collision",
			devices: map[string]device.Devices{
				"A": stubDevices{names: device.ResourceNames{}},
				"B": stubDevices{names: device.ResourceNames{}},
			},
		},
		{
			name: "two backends sharing a memory resource with different factors",
			devices: map[string]device.Devices{
				"A": stubDevices{names: device.ResourceNames{ResourceMemoryName: "shared.com/mem", MemoryFactor: 1024}},
				"B": stubDevices{names: device.ResourceNames{ResourceMemoryName: "shared.com/mem", MemoryFactor: 2}},
			},
			wantErr: `A and B both claim memory resource "shared.com/mem"`,
		},
		{
			// Factors of 0 and 1 both mean the request is not scaled.
			name: "sharing a memory resource with the same factor is allowed",
			devices: map[string]device.Devices{
				"A": stubDevices{names: device.ResourceNames{ResourceMemoryName: "shared.com/mem"}},
				"B": stubDevices{names: device.ResourceNames{ResourceMemoryName: "shared.com/mem", MemoryFactor: 1}},
			},
		},
		{
			name: "negative memory factor",
			devices: map[string]device.Devices{
				"A": stubDevices{names: device.ResourceNames{ResourceCountName: "a.com/gpu", MemoryFactor: -1}},
			},
			wantErr: "memoryFactor must not be negative",
		},
		{
			// A malformed name cannot match a node resource, but it is the
			// operator's to choose, so it is logged and not rejected.
			name: "malformed resource name is reported, not rejected",
			devices: map[string]device.Devices{
				"A": stubDevices{names: device.ResourceNames{ResourceCountName: "not a valid name"}},
			},
		},
		{
			name: "nil backend is skipped",
			devices: map[string]device.Devices{
				"A": nil,
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateRegisteredDevices(test.devices)
			if test.wantErr == "" {
				assert.NilError(t, err)
				return
			}
			assert.ErrorContains(t, err, test.wantErr)
		})
	}
}

// Test_InitDevicesWithConfig_RejectsDuplicateResourceName covers the wiring:
// the collision is only caught if InitDevicesWithConfig calls the check after
// the backends have registered.
func Test_InitDevicesWithConfig_RejectsDuplicateResourceName(t *testing.T) {
	err := InitDevicesWithConfig(&Config{
		AMDGPUConfig: amd.AMDConfig{ResourceCountName: "shared.com/gpu"},
		BirenConfig:  biren.BirenConfig{ResourceCountName: "shared.com/gpu"},
	})
	assert.ErrorContains(t, err, "invalid device configuration")
	assert.ErrorContains(t, err, `both claim resource "shared.com/gpu"`)
}

func Test_validateRegisteredDevices_CollisionMessageIsStable(t *testing.T) {
	// Map iteration is random, so the pair is sorted before reporting to keep
	// the message reproducible across runs.
	devices := map[string]device.Devices{
		"Zebra": stubDevices{names: device.ResourceNames{ResourceCountName: "shared.com/gpu"}},
		"Alpha": stubDevices{names: device.ResourceNames{ResourceCountName: "shared.com/gpu"}},
	}
	for range 20 {
		err := validateRegisteredDevices(devices)
		assert.ErrorContains(t, err, `Alpha and Zebra both claim resource "shared.com/gpu"`)
	}
}

func Test_Resourcereqs(t *testing.T) {
	sConfig := &Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "hami.io/gpu",
			ResourceMemoryName:           "hami.io/gpumem",
			ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
			ResourceCoreName:             "hami.io/gpucores",
			DefaultMemory:                0,
			DefaultCores:                 0,
			DefaultGPUNum:                1,
		},
	}

	if err := InitDevicesWithConfig(sConfig); err != nil {
		klog.Fatalf("Failed to initialize devices with config: %v", err)
	}

	tests := []struct {
		name string
		args *corev1.Pod
		want device.PodDeviceRequests
	}{
		{
			name: "don't resource",
			args: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"cpu": *resource.NewQuantity(1, resource.BinarySI),
								},
							},
						},
					},
				},
			},
			want: []device.ContainerDeviceRequests{{}},
		},
		{
			name: "one container use gpu",
			args: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"hami.io/gpu":      *resource.NewQuantity(1, resource.BinarySI),
									"hami.io/gpucores": *resource.NewQuantity(30, resource.BinarySI),
									"hami.io/gpumem":   *resource.NewQuantity(1000, resource.BinarySI),
								},
							},
						},
					},
				},
			},
			want: []device.ContainerDeviceRequests{
				{
					nvidia.NvidiaGPUDevice: device.ContainerDeviceRequest{
						Nums:             1,
						Type:             nvidia.NvidiaGPUDevice,
						Memreq:           1000,
						MemPercentagereq: 101,
						Coresreq:         30,
					},
				},
			},
		},
		{
			name: "two container only one container use gpu",
			args: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"hami.io/gpu":      *resource.NewQuantity(1, resource.BinarySI),
									"hami.io/gpucores": *resource.NewQuantity(30, resource.BinarySI),
									"hami.io/gpumem":   *resource.NewQuantity(1000, resource.BinarySI),
								},
							},
						},
						{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"cpu": *resource.NewQuantity(1, resource.BinarySI),
								},
							},
						},
					},
				},
			},
			want: []device.ContainerDeviceRequests{
				{
					nvidia.NvidiaGPUDevice: device.ContainerDeviceRequest{
						Nums:             1,
						Type:             nvidia.NvidiaGPUDevice,
						Memreq:           1000,
						MemPercentagereq: 101,
						Coresreq:         30,
					},
				},
				{},
			},
		},
		{
			name: "three containers gpu container first",
			args: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"hami.io/gpu":      *resource.NewQuantity(1, resource.BinarySI),
									"hami.io/gpucores": *resource.NewQuantity(30, resource.BinarySI),
									"hami.io/gpumem":   *resource.NewQuantity(1000, resource.BinarySI),
								},
							},
						},
						{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"cpu": *resource.NewQuantity(1, resource.BinarySI),
								},
							},
						},
						{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"memory": *resource.NewQuantity(2000, resource.BinarySI),
								},
							},
						},
					},
				},
			},
			want: []device.ContainerDeviceRequests{
				{
					nvidia.NvidiaGPUDevice: device.ContainerDeviceRequest{
						Nums:             1,
						Type:             nvidia.NvidiaGPUDevice,
						Memreq:           1000,
						MemPercentagereq: 101,
						Coresreq:         30,
					},
				},
				{},
				{},
			},
		},
		{
			name: "three containers gpu container in the middle",
			args: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"cpu": *resource.NewQuantity(1, resource.BinarySI),
								},
							},
						},
						{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"hami.io/gpu":      *resource.NewQuantity(1, resource.BinarySI),
									"hami.io/gpucores": *resource.NewQuantity(30, resource.BinarySI),
									"hami.io/gpumem":   *resource.NewQuantity(1000, resource.BinarySI),
								},
							},
						},
						{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"memory": *resource.NewQuantity(2000, resource.BinarySI),
								},
							},
						},
					},
				},
			},
			want: []device.ContainerDeviceRequests{
				{},
				{
					nvidia.NvidiaGPUDevice: device.ContainerDeviceRequest{
						Nums:             1,
						Type:             nvidia.NvidiaGPUDevice,
						Memreq:           1000,
						MemPercentagereq: 101,
						Coresreq:         30,
					},
				},
				{},
			},
		},
		{
			name: "three containers gpu container last",
			args: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"cpu": *resource.NewQuantity(1, resource.BinarySI),
								},
							},
						},
						{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"memory": *resource.NewQuantity(2000, resource.BinarySI),
								},
							},
						},
						{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"hami.io/gpu":      *resource.NewQuantity(1, resource.BinarySI),
									"hami.io/gpucores": *resource.NewQuantity(30, resource.BinarySI),
									"hami.io/gpumem":   *resource.NewQuantity(1000, resource.BinarySI),
								},
							},
						},
					},
				},
			},
			want: []device.ContainerDeviceRequests{
				{},
				{},
				{
					nvidia.NvidiaGPUDevice: device.ContainerDeviceRequest{
						Nums:             1,
						Type:             nvidia.NvidiaGPUDevice,
						Memreq:           1000,
						MemPercentagereq: 101,
						Coresreq:         30,
					},
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := device.Resourcereqs(test.args)
			assert.NilError(t, err)
			assert.DeepEqual(t, test.want, got)
		})
	}
}

// A count the apiserver accepts as an integer can still be too large for
// int64, which makes Quantity.AsInt64 report failure. Every backend has to
// fail closed on that rather than report the container as device-less, and
// every backend has to treat an explicit zero as device-less rather than
// invalid. Both are easy to regress one backend at a time, so assert them
// across all of them at once.
func TestGenerateResourceRequests_CountEdgesAcrossBackends(t *testing.T) {
	InitDefaultDevices()

	for commonWord, dev := range device.DevicesMap {
		countName := dev.GetResourceNames().ResourceCountName
		if countName == "" {
			continue
		}

		t.Run(commonWord+"/too large for int64 fails closed", func(t *testing.T) {
			ctr := &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceName(countName): resource.MustParse("9223372036854775808"),
					},
				},
			}
			got, err := dev.GenerateResourceRequests(ctr)
			assert.Assert(t, err != nil, "%s accepted a count that does not fit in an int64", commonWord)
			assert.DeepEqual(t, device.ContainerDeviceRequest{}, got)
		})

		t.Run(commonWord+"/zero is device-less", func(t *testing.T) {
			ctr := &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceName(countName): resource.MustParse("0"),
					},
				},
			}
			got, err := dev.GenerateResourceRequests(ctr)
			assert.NilError(t, err)
			assert.Equal(t, got.Nums, int64(0), "%s reported devices for a zero count", commonWord)
		})
	}
}

// Every backend has to refuse a card it cannot use and name the right reason,
// which ends up in the pod's events and traces. Like the count edges above,
// this is easy to break one backend at a time, so check all of them at once.
// RemoteGPU is left out because its Fit needs a Lupine server pool.
func TestFit_RefusalsAcrossBackends(t *testing.T) {
	oldDevicesMap := device.DevicesMap
	oldDevicesToHandle := device.DevicesToHandle
	oldInRequestDevices := maps.Clone(device.InRequestDevices)
	oldSupportDevices := maps.Clone(device.SupportDevices)
	oldHandshakeAnnos := maps.Clone(util.HandshakeAnnos)
	quotas := device.NewQuotaManager()
	quotas.Reset()
	t.Cleanup(func() {
		device.DevicesMap = oldDevicesMap
		device.DevicesToHandle = oldDevicesToHandle
		device.InRequestDevices = oldInRequestDevices
		device.SupportDevices = oldSupportDevices
		util.HandshakeAnnos = oldHandshakeAnnos
		quotas.Reset()
	})

	flags := flag.NewFlagSet("fit-refusals-test", flag.ContinueOnError)
	ascend.ParseConfig(flags)
	iluvatar.ParseConfig(flags)
	assert.NilError(t, flags.Set("enable-ascend", "true"))
	assert.NilError(t, flags.Set("enable-iluvatar", "true"))
	t.Cleanup(func() {
		assert.NilError(t, flags.Set("enable-ascend", "false"))
		assert.NilError(t, flags.Set("enable-iluvatar", "false"))
	})

	var cfg Config
	assert.NilError(t, yaml.Unmarshal([]byte(loadTestConfig()), &cfg))
	cfg.MetaxConfig.ResourceVCountName = "metax-tech.com/sgpu"
	cfg.MetaxConfig.ResourceVMemoryName = "metax-tech.com/vmemory"
	cfg.KunlunConfig.ResourceVCountName = "kunlunxin.com/vxpu"
	cfg.KunlunConfig.ResourceVMemoryName = "kunlunxin.com/vxpu-memory"
	cfg.AWSNeuronConfig.ResourceCountName = "aws.amazon.com/neuron"
	cfg.AMDGPUConfig.ResourceCountName = "amd.com/gpu"
	cfg.AMDGPUConfig.ResourceMemoryName = "amd.com/gpumem"
	cfg.VastaiConfig.ResourceCountName = "vastaitech.com/va"
	cfg.BirenConfig.ResourceCountName = "birentech.com/gpu"
	assert.NilError(t, InitDevicesWithConfig(&cfg))

	tests := []struct {
		name  string
		want  string
		other map[string]string // backends that give another reason
		lacks []string          // backends without this rule
		mutex bool
		quota bool
		mark  func(*device.DeviceUsage)
	}{
		{
			name:  "unhealthy card",
			want:  common.CardNotHealth,
			other: map[string]string{metax.MetaxSGPUDevice: metax.CardUnhealthy},
			mark:  func(d *device.DeviceUsage) { d.Health = false },
		},
		{
			name: "full card",
			want: common.CardTimeSlicingExhausted,
			other: map[string]string{
				enflame.EnflameGCUDevice: common.ExclusiveDeviceAllocateConflict,
				kunlun.XPUDevice:         common.CardInsufficientMemory,
			},
			mark: func(d *device.DeviceUsage) { d.Used, d.Usedmem, d.Usedcores = d.Count, d.Totalmem, d.Totalcore },
		},
		{
			name: "card in use under mutex",
			want: common.ExclusiveDeviceAllocateConflict,
			// These never share a card, with or without mutex.
			lacks: []string{enflame.EnflameGCUDevice, googletpu.GoogleTPUDevice, kunlun.KunlunGPUDevice},
			mutex: true,
			mark: func(d *device.DeviceUsage) {
				d.Used, d.Usedmem, d.Usedcores = 1, 1024, 1
				d.PodInfos = []*device.PodInfo{{Pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "default", UID: "other"}}}}
			},
		},
		{
			name: "whole card over the memory quota",
			want: common.ResourceQuotaNotFit,
			// These have no memory resource to set a quota on.
			lacks: []string{
				awsneuron.AWSNeuronDevice, biren.BirenDevice, enflame.EnflameGCUDevice, googletpu.GoogleTPUDevice,
				kunlun.KunlunGPUDevice, metax.MetaxGPUDevice, tecorigin.TecoDevice, vastai.VastaiDevice,
			},
			quota: true,
			mark:  func(*device.DeviceUsage) {},
		},
	}

	for commonWord, dev := range device.DevicesMap {
		if commonWord == remotegpu.RemoteGPUDevice {
			continue
		}
		names := dev.GetResourceNames()
		assert.Assert(t, names.ResourceCountName != "", "set a count resource for %s in cfg", commonWord)
		one := corev1.ResourceList{corev1.ResourceName(names.ResourceCountName): resource.MustParse("1")}
		whole, err := dev.GenerateResourceRequests(&corev1.Container{Resources: corev1.ResourceRequirements{Limits: one, Requests: one}})
		assert.NilError(t, err)
		card := func() *device.DeviceUsage {
			d := &device.DeviceUsage{ID: "card-0", Type: whole.Type, Health: true, Count: 10, Totalmem: 98304, Totalcore: 100}
			switch commonWord {
			case awsneuron.AWSNeuronDevice:
				// NeuronCores are a bitmask, two cores per device.
				d.Count, d.Totalcore = 2, 0b11
			case googletpu.GoogleTPUDevice:
				// A TPU chip is never shared.
				d.Count = 1
			case enflame.EnflameVGCUDevice:
				d.Count = 6
				d.CustomInfo = map[string]any{"maxSlice": int64(6), "profiles": map[string]string{"1g.6gb": "0"}}
			}
			return d
		}
		fit := func(d *device.DeviceUsage, req device.ContainerDeviceRequest, policy string) (bool, string) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", UID: "p"}}
			if policy != "" {
				pod.Annotations = map[string]string{util.GPUSchedulerPolicyAnnotationKey: policy}
			}
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}}
			ok, _, reason := dev.Fit([]*device.DeviceUsage{d}, req, pod, &device.NodeInfo{ID: "node", Node: node}, &device.PodDevices{})
			return ok, reason
		}
		if ok, reason := fit(card(), whole, ""); !ok {
			t.Errorf("%s refused an idle card (%s); give it a card it accepts", commonWord, reason)
			continue
		}

		for _, tt := range tests {
			if slices.Contains(tt.lacks, commonWord) {
				continue
			}
			t.Run(commonWord+"/"+tt.name, func(t *testing.T) {
				d, req, policy := card(), whole, ""
				tt.mark(d)
				if tt.quota {
					quota := &corev1.ResourceQuota{
						ObjectMeta: metav1.ObjectMeta{Name: "q", Namespace: "default"},
						Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
							corev1.ResourceName("limits." + names.ResourceMemoryName): resource.MustParse("1"),
						}},
					}
					quotas.AddQuota(quota)
					t.Cleanup(func() { quotas.DelQuota(quota) })
				}
				if tt.mutex {
					if commonWord != enflame.EnflameVGCUDevice { // already asks for one slice
						req.Memreq, req.MemPercentagereq, req.Coresreq = 1024, 0, 1
					}
					// The request has to fit beside the other pod, so that only mutex can refuse it.
					ok, reason := fit(d, req, "")
					assert.Assert(t, ok, "%s refused to share the card (%s)", commonWord, reason)
					policy = string(util.GPUSchedulerPolicyMutex)
				}
				ok, reason := fit(d, req, policy)
				assert.Assert(t, !ok, "%s placed the pod", commonWord)
				assert.Equal(t, reason, "1/1 "+cmp.Or(tt.other[commonWord], tt.want))
			})
		}
	}
}
