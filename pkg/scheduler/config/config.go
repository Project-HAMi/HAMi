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
	"flag"
	"fmt"
	"maps"
	"math"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v2"
	"k8s.io/apimachinery/pkg/api/validate/content"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/amd"
	"github.com/Project-HAMi/HAMi/pkg/device/ascend"
	"github.com/Project-HAMi/HAMi/pkg/device/awsneuron"
	"github.com/Project-HAMi/HAMi/pkg/device/biren"
	"github.com/Project-HAMi/HAMi/pkg/device/cambricon"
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

// DefaultTopologyScoreWeight is the default TopologyScoreWeight. At twice the
// usual device-score step it outweighs a single packing dimension so locality
// can move a job when both soft scoring and packing are active.
const DefaultTopologyScoreWeight float32 = 20

var (
	QPS                float32
	Burst              int
	Timeout            int
	HTTPBind           string
	SchedulerName      string
	MetricsBindAddress string

	// ExtenderBind is where /filter and /bind are served. They are the
	// scheduler extender's own endpoints, called by the kube-scheduler
	// container sharing this pod's network namespace, so they are kept off
	// HTTPBind: that address also serves /webhook and /refit and must stay
	// reachable from the rest of the cluster.
	ExtenderBind string

	// NodeSchedulerPolicy is config this scheduler node to use `binpack` or `spread`. default value is binpack.
	NodeSchedulerPolicy = util.NodeSchedulerPolicyBinpack.String()

	// NodeAffinityScoreWeight is the bonus added to a node's score when it matches the pod's preferred nodeAffinity,
	// scaled by the matched weight ratio. 0 (the default) disables the bonus.
	NodeAffinityScoreWeight float32

	// TaintTolerationScoreWeight is the penalty applied to a node's score for the PreferNoSchedule taints
	// the pod does not tolerate, scaled by that node's count over the highest count among the candidate
	// nodes. 0 (the default) disables the penalty.
	TaintTolerationScoreWeight float32

	// NodeLabelSelector is scheduler filter node by node label.
	NodeLabelSelector map[string]string

	// TopologyTierLabels describes the interconnect hierarchy the scheduler
	// models from node labels, from the smallest domain to the largest, as a
	// comma-separated list of label keys (for example
	// "hami.io/rackid,hami.io/superpodid"). "key=N" pins the tier level of a
	// key explicitly; every entry must use the same style (all plain keys or
	// all key=N). Annotation keys are not supported. Empty, the default,
	// disables the topology model.
	TopologyTierLabels string

	// TopologyMode is the mode Pods that opt into topology-aware scheduling get
	// when they do not name one. See util.TopologyModeHard and
	// util.TopologyModeSoft.
	TopologyMode = util.TopologyModeSoft

	// TopologyScoreWeight scales the locality bonus the topology scorer adds to
	// a node's score. Soft scoring only; 0 disables the bonus. Defaults to
	// DefaultTopologyScoreWeight when set from the command-line flag.
	TopologyScoreWeight = DefaultTopologyScoreWeight

	// NodeLockTimeout is the timeout for node locks.
	NodeLockTimeout time.Duration

	// NodeLockRetryTimeout is how long Bind retries LockNode when contended by
	// another PodGroup member. Zero disables retry (fail-fast).
	NodeLockRetryTimeout time.Duration

	// If set to false, When Pod.Spec.SchedulerName equals to the const DefaultSchedulerName in k8s.io/api/core/v1 package, webhook will not overwrite it, default value is true.
	ForceOverwriteDefaultScheduler bool

	HostName                     string
	LeaderElect                  bool
	LeaderElectResourceName      string
	LeaderElectResourceNamespace string

	// GPUReservations makes the scheduler honor GPUReservation objects.
	GPUReservations bool

	// DevicePluginNamespace and DevicePluginServiceAccount identify the
	// device-plugin's bound ServiceAccount. The /refit endpoint authenticates
	// callers by TokenReview and only accepts a token whose username is
	// exactly system:serviceaccount:<DevicePluginNamespace>:<DevicePluginServiceAccount>.
	// See issue #2878.
	DevicePluginNamespace      string
	DevicePluginServiceAccount string
)

type Config struct {
	NvidiaConfig    nvidia.NvidiaConfig       `yaml:"nvidia"`
	MetaxConfig     metax.MetaxConfig         `yaml:"metax"`
	HygonConfig     hygon.HygonConfig         `yaml:"hygon"`
	CambriconConfig cambricon.CambriconConfig `yaml:"cambricon"`
	MthreadsConfig  mthreads.MthreadsConfig   `yaml:"mthreads"`
	IluvatarConfig  []iluvatar.IluvatarConfig `yaml:"iluvatars"`
	EnflameConfig   enflame.EnflameConfig     `yaml:"enflame"`
	KunlunConfig    kunlun.KunlunConfig       `yaml:"kunlun"`
	AWSNeuronConfig awsneuron.AWSNeuronConfig `yaml:"awsneuron"`
	AMDGPUConfig    amd.AMDConfig             `yaml:"amd"`
	VastaiConfig    vastai.VastaiConfig       `yaml:"vastai"`
	BirenConfig     biren.BirenConfig         `yaml:"biren"`
	TecoConfig      tecorigin.TecoConfig      `yaml:"tecorigin"`
	GoogleTPUConfig googletpu.GoogleTPUConfig `yaml:"googletpu"`
	RemoteGPUConfig remotegpu.RemoteGPUConfig `yaml:"remotegpu"`
	VNPUs           ascend.VNPUs              `yaml:"vnpus"`
}

var (
	HandshakeAnnos = map[string]string{}
	RegisterAnnos  = map[string]string{}
	configFile     string
	DebugMode      bool
)

func InitDevicesWithConfig(config *Config) error {
	if err := validateConfig(config); err != nil {
		klog.Errorf("Invalid configuration: %v", err)
		return err
	}

	klog.Info("Initializing devices with configuration")

	var initErrors []error
	registerDevice := func(dev device.Devices) bool {
		commonWord := dev.CommonWord()
		if _, exists := device.DevicesMap[commonWord]; exists {
			initErrors = append(initErrors, fmt.Errorf("duplicate device commonWord %q", commonWord))
			return false
		}
		device.DevicesMap[commonWord] = dev
		device.DevicesToHandle = append(device.DevicesToHandle, commonWord)
		return true
	}

	// Helper function to initialize devices and handle errors
	initializeDevice := func(deviceType string, commonWord string, initFunc func(any) (device.Devices, error), config any) {
		klog.Infof("Initializing %s device", commonWord)
		dev, err := initFunc(config)
		if err != nil {
			klog.Errorf("Failed to initialize %s device: %v", commonWord, err)
			initErrors = append(initErrors, fmt.Errorf("%s: %v", commonWord, err))
			return
		}
		if registerDevice(dev) {
			klog.Infof("%s device initialized successfully", dev.CommonWord())
		}
	}

	// Wrapper for each device's initialization function to include type assertion check
	deviceInitializers := []struct {
		deviceType string
		commonWord string
		initFunc   func(any) (device.Devices, error)
		config     any
	}{
		{nvidia.NvidiaGPUDevice, nvidia.NvidiaGPUDevice, func(cfg any) (device.Devices, error) {
			nvidiaConfig, ok := cfg.(nvidia.NvidiaConfig)
			if !ok {
				return nil, fmt.Errorf("invalid configuration for %s", nvidia.NvidiaGPUDevice)
			}
			return nvidia.InitNvidiaDevice(nvidiaConfig), nil
		}, config.NvidiaConfig},
		{cambricon.CambriconMLUDevice, cambricon.CambriconMLUCommonWord, func(cfg any) (device.Devices, error) {
			cambriconConfig, ok := cfg.(cambricon.CambriconConfig)
			if !ok {
				return nil, fmt.Errorf("invalid configuration for %s", cambricon.CambriconMLUCommonWord)
			}
			return cambricon.InitMLUDevice(cambriconConfig), nil
		}, config.CambriconConfig},
		{hygon.HygonHCUDevice, hygon.HygonHCUCommonWord, func(cfg any) (device.Devices, error) {
			hygonConfig, ok := cfg.(hygon.HygonConfig)
			if !ok {
				return nil, fmt.Errorf("invalid configuration for %s", hygon.HygonHCUCommonWord)
			}
			if err := hygonConfig.Apply(); err != nil {
				return nil, err
			}
			dev := hygon.InitHCUDevice(hygonConfig)
			if dev == nil {
				return nil, fmt.Errorf("invalid configuration for %s", hygon.HygonHCUCommonWord)
			}
			return dev, nil
		}, config.HygonConfig},
		{enflame.EnflameGCUDevice, enflame.EnflameGCUCommonWord, func(cfg any) (device.Devices, error) {
			enflameConfig, ok := cfg.(enflame.EnflameConfig)
			if !ok {
				return nil, fmt.Errorf("invalid configuration for %s", enflame.EnflameGCUCommonWord)
			}
			return enflame.InitGCUDevice(enflameConfig), nil
		}, config.EnflameConfig},
		{enflame.EnflameVGCUDevice, enflame.EnflameVGCUCommonWord, func(cfg any) (device.Devices, error) {
			enflameConfig, ok := cfg.(enflame.EnflameConfig)
			if !ok {
				return nil, fmt.Errorf("invalid configuration for %s", enflame.EnflameVGCUCommonWord)
			}
			return enflame.InitEnflameDevice(enflameConfig), nil
		}, config.EnflameConfig},
		{mthreads.MthreadsGPUDevice, mthreads.MthreadsGPUCommonWord, func(cfg any) (device.Devices, error) {
			mthreadsConfig, ok := cfg.(mthreads.MthreadsConfig)
			if !ok {
				return nil, fmt.Errorf("invalid configuration for %s", mthreads.MthreadsGPUCommonWord)
			}
			return mthreads.InitMthreadsDevice(mthreadsConfig), nil
		}, config.MthreadsConfig},
		{metax.MetaxGPUDevice, metax.MetaxGPUCommonWord, func(cfg any) (device.Devices, error) {
			metaxConfig, ok := cfg.(metax.MetaxConfig)
			if !ok {
				return nil, fmt.Errorf("invalid configuration for %s", metax.MetaxGPUCommonWord)
			}
			return metax.InitMetaxDevice(metaxConfig), nil
		}, config.MetaxConfig},
		{metax.MetaxSGPUDevice, metax.MetaxSGPUCommonWord, func(cfg any) (device.Devices, error) {
			metaxConfig, ok := cfg.(metax.MetaxConfig)
			if !ok {
				return nil, fmt.Errorf("invalid configuration for %s", metax.MetaxGPUCommonWord)
			}
			return metax.InitMetaxSDevice(metaxConfig), nil
		}, config.MetaxConfig},
		{kunlun.KunlunGPUDevice, kunlun.KunlunGPUCommonWord, func(cfg any) (device.Devices, error) {
			kunlunConfig, ok := cfg.(kunlun.KunlunConfig)
			if !ok {
				return nil, fmt.Errorf("invalid configuration for %s", kunlun.KunlunGPUCommonWord)
			}
			return kunlun.InitKunlunDevice(kunlunConfig), nil
		}, config.KunlunConfig},
		{kunlun.XPUDevice, kunlun.XPUCommonWord, func(cfg any) (device.Devices, error) {
			kunlunConfig, ok := cfg.(kunlun.KunlunConfig)
			if !ok {
				return nil, fmt.Errorf("invalid configuration for %s", kunlun.XPUDevice)
			}
			return kunlun.InitKunlunVDevice(kunlunConfig), nil
		}, config.KunlunConfig},
		{awsneuron.AWSNeuronDevice, awsneuron.AWSNeuronCommonWord, func(cfg any) (device.Devices, error) {
			awsneuronConfig, ok := cfg.(awsneuron.AWSNeuronConfig)
			if !ok {
				return nil, fmt.Errorf("invalid configuration for %s", awsneuron.AWSNeuronCommonWord)
			}
			return awsneuron.InitAWSNeuronDevice(awsneuronConfig), nil
		}, config.AWSNeuronConfig},
		{amd.AMDDevice, amd.AMDCommonWord, func(cfg any) (device.Devices, error) {
			amdGPUConfig, ok := cfg.(amd.AMDConfig)
			if !ok {
				return nil, fmt.Errorf("invalid configuration for %s", amd.AMDCommonWord)
			}
			return amd.InitAMDGPUDevice(amdGPUConfig), nil
		}, config.AMDGPUConfig},
		{vastai.VastaiDevice, vastai.VastaiCommonWord, func(cfg any) (device.Devices, error) {
			vastaiConfig, ok := cfg.(vastai.VastaiConfig)
			if !ok {
				return nil, fmt.Errorf("invalid configuration for %s", vastai.VastaiCommonWord)
			}
			return vastai.InitVastaiDevice(vastaiConfig), nil
		}, config.VastaiConfig},
		{biren.BirenDevice, biren.BirenCommonWord, func(cfg any) (device.Devices, error) {
			birenConfig, ok := cfg.(biren.BirenConfig)
			if !ok {
				return nil, fmt.Errorf("invalid configuration for %s", biren.BirenCommonWord)
			}
			return biren.InitBirenDevice(birenConfig), nil
		}, config.BirenConfig},
		{tecorigin.TecoDevice, tecorigin.TecoCommonWord, func(cfg any) (device.Devices, error) {
			tecoConfig, ok := cfg.(tecorigin.TecoConfig)
			if !ok {
				return nil, fmt.Errorf("invalid configuration for %s", tecorigin.TecoCommonWord)
			}
			return tecorigin.InitTecoDevice(tecoConfig), nil
		}, config.TecoConfig},
		{googletpu.GoogleTPUDevice, googletpu.GoogleTPUCommonWord, func(cfg any) (device.Devices, error) {
			googleTPUConfig, ok := cfg.(googletpu.GoogleTPUConfig)
			if !ok {
				return nil, fmt.Errorf("invalid configuration for %s", googletpu.GoogleTPUCommonWord)
			}
			return googletpu.InitGoogleTPUDevice(googleTPUConfig), nil
		}, config.GoogleTPUConfig},
		{remotegpu.RemoteGPUDevice, remotegpu.RemoteGPUCommonWord, func(cfg any) (device.Devices, error) {
			remoteGPUConfig, ok := cfg.(remotegpu.RemoteGPUConfig)
			if !ok {
				return nil, fmt.Errorf("invalid configuration for %s", remotegpu.RemoteGPUCommonWord)
			}
			return remotegpu.InitRemoteGPUDevice(remoteGPUConfig), nil
		}, config.RemoteGPUConfig},
	}

	// Check configured identifiers before any initializer changes global mappings.
	seen := make(map[string]struct{}, len(deviceInitializers))
	checkWord := func(word string) error {
		if _, exists := seen[word]; exists {
			return fmt.Errorf("duplicate device commonWord %q", word)
		}
		seen[word] = struct{}{}
		return nil
	}
	for _, initializer := range deviceInitializers {
		if err := checkWord(initializer.commonWord); err != nil {
			return err
		}
	}
	if ascend.Enabled() {
		for _, cfg := range config.VNPUs.Configs {
			if err := checkWord(cfg.CommonWord); err != nil {
				return err
			}
		}
	}
	if iluvatar.Enabled() {
		for _, cfg := range config.IluvatarConfig {
			if err := checkWord(cfg.CommonWord); err != nil {
				return err
			}
		}
	}
	device.DevicesMap = make(map[string]device.Devices)
	device.DevicesToHandle = []string{}

	// Initialize all devices using the wrapped functions
	for _, initializer := range deviceInitializers {
		initializeDevice(initializer.deviceType, initializer.commonWord, initializer.initFunc, initializer.config)
	}

	// Initialize Ascend devices
	for _, dev := range ascend.InitDevices(config.VNPUs) {
		commonWord := dev.CommonWord()
		if registerDevice(dev) {
			klog.Infof("Ascend device %s initialized", commonWord)
		}
	}

	// Initialize Iluvatar devices
	for _, dev := range iluvatar.InitIluvatarDevice(config.IluvatarConfig) {
		commonWord := dev.CommonWord()
		if registerDevice(dev) {
			klog.Infof("Iluvatar device %s initialized", commonWord)
		}
	}

	if len(initErrors) > 0 {
		return fmt.Errorf("errors occurred during initialization: %v", initErrors)
	}

	if err := validateRegisteredDevices(device.DevicesMap); err != nil {
		return fmt.Errorf("invalid device configuration: %w", err)
	}

	klog.Info("All devices initialized successfully")
	return nil
}

// anyDeviceConfigured reports whether at least one backend has been given a
// configuration block.
func anyDeviceConfigured(config *Config) bool {
	return !reflect.DeepEqual(config.NvidiaConfig, nvidia.NvidiaConfig{}) ||
		!reflect.DeepEqual(config.CambriconConfig, cambricon.CambriconConfig{}) ||
		!reflect.DeepEqual(config.HygonConfig, hygon.HygonConfig{}) ||
		len(config.IluvatarConfig) > 0 ||
		!reflect.DeepEqual(config.MthreadsConfig, mthreads.MthreadsConfig{}) ||
		!reflect.DeepEqual(config.MetaxConfig, metax.MetaxConfig{}) ||
		!reflect.DeepEqual(config.KunlunConfig, kunlun.KunlunConfig{}) ||
		!reflect.DeepEqual(config.AWSNeuronConfig, awsneuron.AWSNeuronConfig{}) ||
		!reflect.DeepEqual(config.EnflameConfig, enflame.EnflameConfig{}) ||
		!reflect.DeepEqual(config.AMDGPUConfig, amd.AMDConfig{}) ||
		!reflect.DeepEqual(config.VastaiConfig, vastai.VastaiConfig{}) ||
		!reflect.DeepEqual(config.BirenConfig, biren.BirenConfig{}) ||
		!reflect.DeepEqual(config.TecoConfig, tecorigin.TecoConfig{}) ||
		!reflect.DeepEqual(config.GoogleTPUConfig, googletpu.GoogleTPUConfig{}) ||
		!reflect.DeepEqual(config.RemoteGPUConfig, remotegpu.RemoteGPUConfig{}) ||
		len(config.VNPUs.Configs) > 0
}

// validateConfig validates the configuration object to ensure it is complete.
//
// It checks only the values that no backend can reinterpret later. Resource
// names are deliberately left to validateRegisteredDevices, which reads them
// back after each backend has applied its own defaults.
func validateConfig(config *Config) error {
	if !anyDeviceConfigured(config) {
		return fmt.Errorf("all configurations are empty")
	}

	var errs []error
	// defaultCores is injected as a percentage of one GPU, so a value outside
	// 0-100 can never be satisfied. Zero is valid and means "do not inject".
	if config.NvidiaConfig.DefaultCores < 0 || config.NvidiaConfig.DefaultCores > 100 {
		errs = append(errs, fmt.Errorf("nvidia: defaultCores is a percentage and must be between 0 and 100, got %d", config.NvidiaConfig.DefaultCores))
	}
	if config.NvidiaConfig.DefaultMemory < 0 {
		errs = append(errs, fmt.Errorf("nvidia: defaultMemory must not be negative, got %d", config.NvidiaConfig.DefaultMemory))
	}
	return utilerrors.NewAggregate(errs)
}

// validateRegisteredDevices checks the resource names the backends advertise
// once initialization has applied each backend's own defaults.
//
// Reading the names back through GetResourceNames keeps this uniform across
// backends whose configuration structs differ, covers the ones that register
// more than one device from a single configuration block, and sees the value a
// backend substituted for an empty field rather than the empty field itself.
//
// An empty name is not an error: it means the backend does not offer that
// dimension, or has not been configured at all, and the default configuration
// registers several backends in exactly that state.
func validateRegisteredDevices(devices map[string]device.Devices) error {
	var errs []error
	owners := make(map[string]string, len(devices))
	memoryOwners := make(map[string]string, len(devices))
	memoryFactors := make(map[string]int64, len(devices))

	for _, commonWord := range slices.Sorted(maps.Keys(devices)) {
		dev := devices[commonWord]
		if dev == nil {
			continue
		}
		names := dev.GetResourceNames()

		for _, named := range []struct{ field, value string }{
			{"resourceCountName", names.ResourceCountName},
			{"resourceMemoryName", names.ResourceMemoryName},
			{"resourceCoreName", names.ResourceCoreName},
		} {
			if named.value == "" {
				continue
			}
			// A malformed name is reported rather than rejected: it cannot
			// match a node resource, but it is the operator's name to choose
			// and failing startup over it would be a breaking change.
			if reasons := content.IsLabelKey(named.value); len(reasons) > 0 {
				klog.ErrorS(nil, "Device resource name is not a valid Kubernetes qualified name and can never match a node resource",
					"device", commonWord, "field", named.field, "value", named.value, "reason", strings.Join(reasons, "; "))
			}
		}

		if names.MemoryFactor < 0 {
			errs = append(errs, fmt.Errorf("%s: memoryFactor must not be negative, got %d", commonWord, names.MemoryFactor))
		}

		if names.ResourceMemoryName != "" {
			factor := max(names.MemoryFactor, 1)
			if previous, taken := memoryOwners[names.ResourceMemoryName]; !taken {
				memoryOwners[names.ResourceMemoryName] = commonWord
				memoryFactors[names.ResourceMemoryName] = factor
			} else if memoryFactors[names.ResourceMemoryName] != factor {
				errs = append(errs, fmt.Errorf("%s and %s both claim memory resource %q with different memoryFactor values; its quota limit cannot be scaled for both", previous, commonWord, names.ResourceMemoryName))
			}
		}

		if names.ResourceCountName == "" {
			continue
		}
		if previous, taken := owners[names.ResourceCountName]; taken {
			errs = append(errs, fmt.Errorf("%s and %s both claim resource %q; a container requesting it would be allocated devices by both", previous, commonWord, names.ResourceCountName))
			continue
		}
		owners[names.ResourceCountName] = commonWord
	}

	return utilerrors.NewAggregate(errs)
}

func InitDevices() {
	if len(device.DevicesMap) > 0 {
		klog.Info("Devices are already initialized, skipping initialization")
		return
	}
	klog.Infof("Loading device configuration from file: %s", configFile)
	config, err := LoadConfig(configFile)
	if err != nil {
		klog.Fatalf("Failed to load device config file %s: %v", configFile, err)
	}
	klog.Infof("Loaded config: %v", config)
	err = InitDevicesWithConfig(config)
	if err != nil {
		klog.Fatalf("Failed to initialize devices: %v", err)
	}
}

func InitDefaultDevices() {
	configMapdata := `
nvidia:
  resourceCountName: "nvidia.com/gpu"
  resourceMemoryName: "nvidia.com/gpumem"
  resourceMemoryPercentageName: "nvidia.com/gpumem-percentage"
  resourceCoreName: "nvidia.com/gpucores"
  resourcePriorityName: "nvidia.com/priority"
  overwriteEnv: false
  defaultMemory: 0
  defaultCores: 0
  defaultGPUNum: 1
cambricon:
  resourceCountName: "cambricon.com/vmlu"
  resourceMemoryName: "cambricon.com/mlu.smlu.vmemory"
  resourceCoreName: "cambricon.com/mlu.smlu.vcore"
hygon:
  resourceCountName: "hygon.com/hcunum"
  resourceMemoryName: "hygon.com/hcumem"
  resourceCoreName: "hygon.com/hcucores"
metax:
  resourceCountName: "metax-tech.com/gpu"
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
  resourceVCountName: "kunlunxin.com/vxpu"
  resourceVMemoryName: "kunlunxin.com/vxpu-memory"
awsneuron:
  resourceCountName: "aws.amazon.com/neuron"
  resourceCoreName: "aws.amazon.com/neuroncore"
amd:
  resourceCountName: "amd.com/gpu"
googletpu:
  resourceCountName: "google.com/tpu"
vnpus:
  hamiVnpuMode: template
  configs:
  - chipName: "910A"
    commonWord: "Ascend910A"
    resourceName: "huawei.com/Ascend910A"
    resourceMemoryName: "huawei.com/Ascend910A-memory"
    memoryAllocatable: 32768
    memoryCapacity: 32768
    aiCore: 30
    templates:
      - name: "vir02"
        memory: 2184
        aiCore: 2
      - name: "vir04"
        memory: 4369
        aiCore: 4
      - name: "vir08"
        memory: 8738
        aiCore: 8
      - name: "vir16"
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
  - chipName: "910B3"
    commonWord: "Ascend910B3"
    resourceName: "huawei.com/Ascend910B3"
    resourceMemoryName: "huawei.com/Ascend910B3-memory"
    memoryAllocatable: 65536
    memoryCapacity: 65536
    aiCore: 20
    aiCPU: 7
    templates:
      - name: "vir05_1c_16g"
        memory: 16384
        aiCore: 5
        aiCPU: 1
      - name: "vir10_3c_32g"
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
  - chipName: "310P3"
    commonWord: "Ascend310P"
    resourceName: "huawei.com/Ascend310P"
    resourceMemoryName: "huawei.com/Ascend310P-memory"
    memoryAllocatable: 21527
    memoryCapacity: 24576
    aiCore: 8
    aiCPU: 7
    templates:
      - name: "vir01"
        memory: 3072
        aiCore: 1
        aiCPU: 1
      - name: "vir02"
        memory: 6144
        aiCore: 2
        aiCPU: 2
      - name: "vir04"
        memory: 12288
        aiCore: 4
        aiCPU: 4
  # Ascend950DT 9582 whole-card configuration. One count request uses the full device memory.
  - chipName: "Ascend950DT"
    commonWord: "Ascend950DT"
    resourceName: "huawei.com/Ascend950DT"
    memoryAllocatable: 98304
    memoryCapacity: 98304
    aiCore: 32
`

	var yamlData Config
	err := yaml.Unmarshal([]byte(configMapdata), &yamlData)
	if err != nil {
		klog.Fatalf("Failed to unmarshal default config: %v", err)
		return
	}

	// Initialize devices with configuration
	if err := InitDevicesWithConfig(&yamlData); err != nil {
		klog.Fatalf("Failed to initialize devices with default config: %v", err)
	}
}

func GlobalFlagSet() *flag.FlagSet {
	fs := flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	ascend.ParseConfig(fs)
	hygon.ParseConfig(fs)
	iluvatar.ParseConfig(fs)
	nvidia.ParseConfig(fs)
	fs.BoolVar(&DebugMode, "debug", false, "Enable debug mode")
	fs.StringVar(&configFile, "device-config-file", "", "Path to the device config file")
	klog.InitFlags(fs)
	return fs
}

func LoadConfig(path string) (*Config, error) {
	klog.Infof("Reading config file from path: %s", path)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var yamlData Config
	if err := yaml.UnmarshalStrict(data, &yamlData); err != nil {
		return nil, err
	}
	klog.Info("Successfully read and parsed config file")
	return &yamlData, nil
}

// ValidateNodeAffinityScoreWeight rejects a --node-affinity-score-weight that
// would corrupt node ordering: a negative weight turns the preferred-node bonus
// into a penalty, and NaN or Inf make every score comparison meaningless.
func ValidateNodeAffinityScoreWeight(weight float32) error {
	return validateScoreWeight("--node-affinity-score-weight", weight)
}

// ValidateTaintTolerationScoreWeight rejects a --taint-toleration-score-weight
// that would corrupt node ordering: a negative weight turns the penalty for
// untolerated PreferNoSchedule taints into a bonus, and NaN or Inf make every
// score comparison meaningless.
func ValidateTaintTolerationScoreWeight(weight float32) error {
	return validateScoreWeight("--taint-toleration-score-weight", weight)
}

func validateScoreWeight(flag string, weight float32) error {
	w := float64(weight)
	if math.IsNaN(w) || math.IsInf(w, 0) || w < 0 {
		return fmt.Errorf("%s must be a finite number >= 0, got %v", flag, weight)
	}
	return nil
}
