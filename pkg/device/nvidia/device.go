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
	"errors"
	"flag"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	spec "github.com/NVIDIA/k8s-device-plugin/api/config/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/nodelock"
)

const (
	HandshakeAnnos       = "hami.io/node-handshake"
	RegisterAnnos        = "hami.io/node-nvidia-register"
	RegisterGPUPairScore = "hami.io/node-nvidia-score"
	NvidiaGPUDevice      = "NVIDIA"
	GPUInUse             = "nvidia.com/use-gputype"
	GPUNoUse             = "nvidia.com/nouse-gputype"
	NumaBind             = "nvidia.com/numa-bind"
	NodeLockNvidia       = "hami.io/mutex.lock"
	// GPUUseUUID annotation specifies a comma-separated list of GPU UUIDs to use.
	GPUUseUUID = "nvidia.com/use-gpuuuid"
	// GPUNoUseUUID annotation specifies a comma-separated list of GPU UUIDs to exclude.
	GPUNoUseUUID = "nvidia.com/nouse-gpuuuid"
	AllocateMode = "nvidia.com/vgpu-mode"
	// AllocatedDevicesAnnotation records the devices bound to a pod. Unlike
	// InRequestDevices' "-to-allocate" annotation, the device plugin never
	// clears this one after Allocate, so it stays readable for the lifetime
	// of the pod.
	AllocatedDevicesAnnotation = "hami.io/vgpu-devices-allocated"
	// LimitDeliveryAnnotation lets a pod choose how its containers' limits reach
	// HAMi-core, "file" or "env", overriding the device configuration.
	LimitDeliveryAnnotation = "hami.io/limit-delivery"

	MigMode      = "mig"
	HamiCoreMode = "hami-core"
	MpsMode      = "mps"
	// WholeGPUUsedCores is the cores percentage recorded in the
	// vgpu-devices-allocated annotation when a container holds the entire GPU.
	// Shared by the device plugin and the monitor as the "whole-GPU" marker.
	WholeGPUUsedCores int64 = 100
	// RemoteMode marks a GPU this node serves over the network through lupine
	// rather than to pods of its own. It is configured per-node via
	// operatingmode in the device-plugin ConfigMap (peer to hami-core / mig);
	// the device plugin then applies the lupine-server discovery label. The
	// remote-gpu backend hands such a card out cluster wide, so this backend
	// must leave it alone.
	RemoteMode = "remote"
)

var (
	NodeName          string
	RuntimeSocketFlag string
	DisableCoreLimit  *bool

	// DevicePluginFilterDevice need device-plugin filter this device, don't register this device.
	DevicePluginFilterDevice *FilterDevice
)

// GPUCoreUtilizationPolicy is set nvidia gpu core isolation policy.
type GPUCoreUtilizationPolicy string

const (
	DefaultCorePolicy GPUCoreUtilizationPolicy = "default"
	ForceCorePolicy   GPUCoreUtilizationPolicy = "force"
	DisableCorePolicy GPUCoreUtilizationPolicy = "disable"
)

type LibCudaLogLevel string

const (
	Error    LibCudaLogLevel = "0"
	Warnings LibCudaLogLevel = "1"
	Infos    LibCudaLogLevel = "3"
	Debugs   LibCudaLogLevel = "4"
)

// LimitDelivery is how the device plugin hands a container's limits to HAMi-core.
type LimitDelivery string

const (
	// LimitDeliveryFile also writes the limits to a read-only file at /overrideEnv.
	LimitDeliveryFile LimitDelivery = "file"
	// LimitDeliveryEnv hands the limits over in environment variables only.
	LimitDeliveryEnv LimitDelivery = "env"
)

type NvidiaConfig struct {
	// These configs are shared and can be overwritten by Nodeconfig.
	NodeDefaultConfig            `yaml:",inline"`
	ResourceCountName            string `yaml:"resourceCountName"`
	ResourceMemoryName           string `yaml:"resourceMemoryName"`
	ResourceCoreName             string `yaml:"resourceCoreName"`
	ResourceMemoryPercentageName string `yaml:"resourceMemoryPercentageName"`
	ResourcePriority             string `yaml:"resourcePriorityName"`
	OverwriteEnv                 bool   `yaml:"overwriteEnv"`
	DefaultMemory                int64  `yaml:"defaultMemory"`
	DefaultCores                 int64  `yaml:"defaultCores"`
	DefaultGPUNum                int64  `yaml:"defaultGPUNum"`
	MemoryFactor                 int64  `yaml:"memoryFactor"`
	// TODO Whether these should be removed
	DisableCoreLimit    bool                        `yaml:"disableCoreLimit"`
	MigProfileAllowlist []device.AllowedMigProfiles `yaml:"migProfileAllowlist"`
	// AdoptExistingMIGInstances allows Dynamic MIG startup recovery to adopt
	// unannotated GI/CI pairs. It must only be enabled when HAMi exclusively
	// owns the MIG layout on the node.
	AdoptExistingMIGInstances bool `yaml:"adoptExistingMIGInstances"`
	// GPUCorePolicy through webhook automatic injected to container env
	GPUCorePolicy GPUCoreUtilizationPolicy `yaml:"gpuCorePolicy"`
	// RuntimeClassName is the name of the runtime class to be added to pod.spec.runtimeClassName
	RuntimeClassName string `yaml:"runtimeClassName"`
}

// These configs can be specified for each node by using Nodeconfig.
type NodeDefaultConfig struct {
	MPSV3                     *MPSV3NodeConfig  `yaml:"mpsv3,omitempty" json:"mpsv3,omitempty"`
	Cgroup                    *CgroupNodeConfig `yaml:"cgroup,omitempty" json:"cgroup,omitempty"`
	DeviceSplitCount          *uint             `yaml:"deviceSplitCount" json:"devicesplitcount"`
	DeviceMemoryScaling       *float64          `yaml:"deviceMemoryScaling" json:"devicememoryscaling"`
	DeviceCoreScaling         *float64          `yaml:"deviceCoreScaling" json:"devicecorescaling"`
	PreConfiguredDeviceMemory *int64            `yaml:"preConfiguredDeviceMemory" json:"preconfigureddevicememory"`
	// LogLevel is LIBCUDA_LOG_LEVEL value
	LogLevel *LibCudaLogLevel `yaml:"libCudaLogLevel" json:"libcudaloglevel"`
	// LimitDelivery is how containers get their limits: file (default) or env.
	LimitDelivery *LimitDelivery `yaml:"limitDelivery" json:"limitdelivery"`
	// EnableNUMATopology advertises the physical GPU's NUMA node on each vGPU
	// replica so kubelet's TopologyManager can align CPU and GPU NUMA nodes.
	// Defaults to false to preserve existing admission behavior.
	EnableNUMATopology *bool `yaml:"enableNumaTopology" json:"enablenumatopology"`
	// ReportNodeCapacity reports GPU memory and core resources to Node capacity and allocatable.
	// Defaults to false.
	ReportNodeCapacity *bool `yaml:"reportNodeCapacity" json:"reportnodecapacity"`
}

type FilterDevice struct {
	// UUID is the device ID.
	UUID []string `json:"uuid"`
	// Index is the device index.
	Index []uint `json:"index"`
}

// NodeConfigFallbackName names the nodeconfig entries for nodes that no other
// entry selects.
const NodeConfigFallbackName = "*"

// NodeConfig is one entry of the device plugin nodeconfig list. An entry sets
// either Name or NodeLabelSelector; an entry that sets both is ignored.
type NodeConfig struct {
	// These configs override those in NvidiaConfig for the nodes this entry applies to.
	NodeDefaultConfig `json:",inline"`
	// Name is the node the entry applies to, or NodeConfigFallbackName.
	Name string `json:"name"`
	// NodeLabelSelector selects nodes by label when no entry names the node.
	NodeLabelSelector *metav1.LabelSelector `json:"nodelabelselector,omitempty"`
	// OperatingMode selects hami-core, mig, remote, or cgroup. The device plugin
	// mirrors remote mode onto the Lupine discovery label. cgroup has two
	// configurations: time-slicing (no MPS, no core quota) and mps-v3 (MPS
	// namespace caps). Neither configuration mounts libvgpu.
	OperatingMode                string        `json:"operatingmode"`
	Migstrategy                  string        `json:"migstrategy"`
	FilterDevice                 *FilterDevice `json:"filterdevices"`
	EnableGetPreferredAllocation *bool         `json:"enablegetpreferredallocation"`
}

type DevicePluginConfigs struct {
	Nodeconfig []NodeConfig `json:"nodeconfig"`
}

type DeviceConfig struct {
	*spec.Config

	ResourceName       *string
	DebugMode          *bool
	ReportNodeCapacity *bool
	// DisableCoreLimit carries the CLI setting; either CLI or file configuration can disable limits.
	DisableCoreLimit bool
}

type topologyAnnotation struct {
	value   string
	present bool
}

type NvidiaGPUDevices struct {
	config                NvidiaConfig
	ReportedGPUNum        map[string]int64  // key: nodeName, value: reported GPU count
	ReportedRegisterAnnos map[string]string // key: nodeName, value: last observed register annotation
	reportedTopologyAnnos map[string]topologyAnnotation
	mu                    sync.Mutex // protects concurrent access to reported node state
}

func InitNvidiaDevice(nvconfig NvidiaConfig) *NvidiaGPUDevices {
	klog.InfoS("initializing nvidia device", "resourceName", nvconfig.ResourceCountName, "resourceMem", nvconfig.ResourceMemoryName, "DefaultGPUNum", nvconfig.DefaultGPUNum)
	_, ok := device.InRequestDevices[NvidiaGPUDevice]
	if !ok {
		device.InRequestDevices[NvidiaGPUDevice] = "hami.io/vgpu-devices-to-allocate"
		device.SupportDevices[NvidiaGPUDevice] = AllocatedDevicesAnnotation
		util.HandshakeAnnos[NvidiaGPUDevice] = HandshakeAnnos
	}
	if err := ValidateMigProfileAllowlist(nvconfig.MigProfileAllowlist); err != nil {
		klog.Fatalf("invalid MIG profile allowlist: %v", err)
	}
	return &NvidiaGPUDevices{
		config:                nvconfig,
		ReportedGPUNum:        make(map[string]int64),
		ReportedRegisterAnnos: make(map[string]string),
		reportedTopologyAnnos: make(map[string]topologyAnnotation),
	}
}

func (dev *NvidiaGPUDevices) CommonWord() string {
	return NvidiaGPUDevice
}

// NormalizeDeviceModel returns the card model string HAMi uses for a GPU, both
// in the node register annotation and in the device_type metric label. NVML
// reports names with and without the vendor prefix depending on driver
// generation ("NVIDIA A100-SXM4-40GB" but "Tesla V100-SXM2-16GB"), so only an
// unprefixed name gets one. Callers must share this so the plugin and the
// vGPU monitor label the same physical GPU identically.
func NormalizeDeviceModel(model string) string {
	if strings.HasPrefix(model, NvidiaGPUDevice) {
		return model
	}
	return NvidiaGPUDevice + "-" + model
}

func ParseConfig(fs *flag.FlagSet) {
}

func FilterDeviceToRegister(uuid, indexStr string) bool {
	if DevicePluginFilterDevice == nil || (len(DevicePluginFilterDevice.UUID) == 0 && len(DevicePluginFilterDevice.Index) == 0) {
		return false
	}
	uuidMap, indexMap := make(map[string]struct{}), make(map[uint]struct{})
	for _, u := range DevicePluginFilterDevice.UUID {
		uuidMap[u] = struct{}{}
	}
	for _, index := range DevicePluginFilterDevice.Index {
		indexMap[index] = struct{}{}
	}
	if uuid != "" {
		if _, ok := uuidMap[uuid]; ok {
			return true
		}
	}
	if indexStr != "" {
		index, err := strconv.Atoi(indexStr)
		if err != nil {
			klog.Errorf("Error converting index to int: %v", err)
			return false
		}
		if _, ok := indexMap[uint(index)]; ok {
			return true
		}
	}
	return false
}

// NodeDeleted removes the per-node health bookkeeping entries for nn from
// the reported GPU count, inventory and topology annotations. It must be called whenever a
// node is permanently removed (deletion or unrecoverable health failure) so
// that the maps do not retain stale entries and node-name reuse starts clean.
func (dev *NvidiaGPUDevices) NodeDeleted(nn string) {
	dev.mu.Lock()
	defer dev.mu.Unlock()
	delete(dev.ReportedGPUNum, nn)
	delete(dev.ReportedRegisterAnnos, nn)
	delete(dev.reportedTopologyAnnos, nn)
}

func (dev *NvidiaGPUDevices) NodeCleanUp(nn string) error {
	dev.NodeDeleted(nn)
	return util.MarkAnnotationsToDelete(HandshakeAnnos, nn)
}

func (dev *NvidiaGPUDevices) CheckHealth(devType string, n *corev1.Node) (bool, bool) {
	device.RemoveObsoleteHandshake(devType, n)
	current := int64(0)
	quantity := n.Status.Allocatable.Name(corev1.ResourceName(dev.config.ResourceCountName), resource.DecimalSI)
	if quantity != nil {
		current = quantity.Value()
	}

	dev.mu.Lock()
	defer dev.mu.Unlock()

	reported := dev.ReportedGPUNum[n.Name]
	klog.V(3).InfoS("checking device health for node", "nodeName", n.Name, "deviceType", devType, "currentDevices", current, "reportedDevices", reported)

	registerAnno := n.Annotations[RegisterAnnos]
	reportedRegisterAnno := dev.ReportedRegisterAnnos[n.Name]
	topologyValue, topologyPresent := n.Annotations[RegisterGPUPairScore]
	topology := topologyAnnotation{value: topologyValue, present: topologyPresent}

	if current == 0 {
		delete(dev.ReportedGPUNum, n.Name)
		delete(dev.ReportedRegisterAnnos, n.Name)
		delete(dev.reportedTopologyAnnos, n.Name)
		return false, false
	}

	if reported != current || reportedRegisterAnno != registerAnno || dev.reportedTopologyAnnos[n.Name] != topology {
		dev.ReportedGPUNum[n.Name] = current
		dev.ReportedRegisterAnnos[n.Name] = registerAnno
		dev.reportedTopologyAnnos[n.Name] = topology
		return true, true
	}

	return true, false
}

func (dev *NvidiaGPUDevices) LockNode(n *corev1.Node, p *corev1.Pod) error {
	if !device.PodRequiresDevice(dev, p) {
		return nil
	}
	return nodelock.LockNode(n.Name, NodeLockNvidia, p)
}

func (dev *NvidiaGPUDevices) ReleaseNodeLock(n *corev1.Node, p *corev1.Pod) error {
	if !device.PodRequiresDevice(dev, p) {
		return nil
	}
	return nodelock.ReleaseNodeLock(n.Name, NodeLockNvidia, p, false)
}

func (dev *NvidiaGPUDevices) GetNodeDevices(n corev1.Node) ([]*device.DeviceInfo, error) {
	devEncoded, ok := n.Annotations[RegisterAnnos]
	if !ok {
		return []*device.DeviceInfo{}, errors.New("annos not found " + RegisterAnnos)
	}
	nodedevices, err := device.UnMarshalNodeDevices(devEncoded)
	if err != nil {
		klog.ErrorS(err, "failed to decode node devices", "node", n.Name, "device annotation", devEncoded)
		return []*device.DeviceInfo{}, err
	}
	// The device plugin publishes one registration annotation whatever mode it
	// runs in, and the remote-gpu backend reads the same annotation. Claiming a
	// card that lupine is already serving would let this node hand the same
	// physical GPU to a second pod.
	local := make([]*device.DeviceInfo, 0, len(nodedevices))
	for _, nodedevice := range nodedevices {
		if nodedevice.Mode == RemoteMode {
			continue
		}
		local = append(local, nodedevice)
	}
	if skipped := len(nodedevices) - len(local); skipped > 0 {
		klog.InfoS("skipping GPUs this node serves remotely through lupine",
			"node", n.Name, "skipped", skipped, "kept", len(local))
	}
	if len(local) == 0 {
		// Zero devices rather than an error, whether the annotation is empty,
		// held only null entries, or lists only lupine-served GPUs:
		// Scheduler.register prunes a stale cache entry only on a successful
		// empty result, and skips the pruning on error.
		return nil, nil
	}
	nodedevices = local
	for idx := range nodedevices {
		nodedevices[idx].DeviceVendor = dev.CommonWord()
		d := nodedevices[idx]
		compute, _ := d.CustomInfo[CgroupComputeModeKey].(string)
		if d.Mode == CgroupMode && compute == CgroupComputeMPSV3 {
			mode, _ := d.CustomInfo[MPSV3ComputeModeKey].(string)
			if mode != MPSV3NamespaceCap && mode != MPSV3ServerTimeslice {
				d.Health = false
				klog.ErrorS(nil, "MPS v3 GPU registration is missing compute metadata", "gpu", d.ID)
			}
		}
	}
	pairScores, ok := n.Annotations[RegisterGPUPairScore]
	if !ok || pairScores == "" {
		klog.V(5).InfoS("no topology score found", "node", n.Name)
	} else {
		devicePairScores, err := device.DecodePairScores(pairScores)
		if err != nil {
			klog.ErrorS(err, "failed to decode pair scores", "node", n.Name, "pair scores", pairScores)
			return []*device.DeviceInfo{}, err
		}
		if devicePairScores != nil {
			// fit pair score to device info
			for _, deviceInfo := range nodedevices {
				uuid := deviceInfo.ID

				for _, devicePairScore := range *devicePairScores {
					if devicePairScore.ID == uuid {
						deviceInfo.DevicePairScore = devicePairScore
						break
					}
				}
			}
		}
	}
	if klog.V(5).Enabled() {
		klog.InfoS("nodes device information", "node", n.Name, "nodedevices", device.EncodeNodeDevices(nodedevices))
	}
	return nodedevices, nil
}

func (dev *NvidiaGPUDevices) MutateAdmission(ctr *corev1.Container, p *corev1.Pod) (bool, error) {
	/*gpu related */
	if err := dev.validateMemoryPercentage(ctr); err != nil {
		return false, err
	}
	if err := dev.validateCores(ctr); err != nil {
		return false, err
	}
	if err := dev.validateMigProfilePreference(p); err != nil {
		return false, err
	}
	priority, ok := ctr.Resources.Limits[corev1.ResourceName(dev.config.ResourcePriority)]
	if ok {
		value := fmt.Sprint(priority.Value())
		if !hasEnvVarWithValue(ctr.Env, util.TaskPriority, value) {
			ctr.Env = append(ctr.Env, corev1.EnvVar{
				Name:  util.TaskPriority,
				Value: value,
			})
		}
	}

	if dev.config.GPUCorePolicy != "" &&
		dev.config.GPUCorePolicy != DefaultCorePolicy {
		value := string(dev.config.GPUCorePolicy)
		if !hasEnvVarWithValue(ctr.Env, util.CoreLimitSwitch, value) {
			ctr.Env = append(ctr.Env, corev1.EnvVar{
				Name:  util.CoreLimitSwitch,
				Value: value,
			})
		}
	}

	hasResource := dev.mutateContainerResource(ctr)
	if dev.defaultExclusiveCoreIfNeeded(ctr) {
		hasResource = true
	}

	if hasResource && requestsCgroupBackend(p.Annotations) {
		if err := ValidateMPSV3Environment(ctr); err != nil {
			return false, err
		}
	}

	// A count of 0 asks for no GPU, so the pod may land on a node without the
	// GPU runtime; leave its runtime class alone.
	if hasResource && dev.requestsGPU(ctr) {
		// Set runtime class name if it is not set by user and the runtime class name is configured
		if p.Spec.RuntimeClassName == nil && dev.config.RuntimeClassName != "" {
			p.Spec.RuntimeClassName = &dev.config.RuntimeClassName
		}
	}

	if !hasResource {
		// Unset falls back to dev.config.OverwriteEnv.
		inject := false
		switch util.OverwriteEnvDecision(p, ctr) {
		case util.OverwriteEnvOn:
			inject = true
		case util.OverwriteEnvOff:
			inject = false
		default:
			inject = dev.config.OverwriteEnv
		}
		// Idempotent on webhook reinvocation (reinvocationPolicy: IfNeeded).
		if inject && !hasEnvVarWithValue(ctr.Env, "NVIDIA_VISIBLE_DEVICES", "none") {
			ctr.Env = append(ctr.Env, corev1.EnvVar{
				Name:  "NVIDIA_VISIBLE_DEVICES",
				Value: "none",
			})
		}
	}
	return hasResource, nil
}

// hasEnvVarWithValue matches the last entry with the given name, because
// kubelet lets the last same-name env entry win.
func hasEnvVarWithValue(env []corev1.EnvVar, name, value string) bool {
	for _, e := range slices.Backward(env) {
		if e.Name != name {
			continue
		}
		return e.ValueFrom == nil && e.Value == value
	}
	return false
}

func (dev *NvidiaGPUDevices) validateMemoryPercentage(ctr *corev1.Container) error {
	name := corev1.ResourceName(dev.config.ResourceMemoryPercentageName)
	for _, list := range []corev1.ResourceList{ctr.Resources.Limits, ctr.Resources.Requests} {
		if qty, ok := list[name]; ok && !validPercentage(qty) {
			return fmt.Errorf("invalid %s value %s in container %s: must be an integer between 0 and 100", name, qty.String(), ctr.Name)
		}
	}
	return nil
}

func validPercentage(qty resource.Quantity) bool {
	pct, ok := qty.AsInt64()
	return ok && pct >= 0 && pct <= 100
}

func (dev *NvidiaGPUDevices) validateCores(ctr *corev1.Container) error {
	name := corev1.ResourceName(dev.config.ResourceCoreName)
	if name == "" || ctr == nil {
		return nil
	}
	qty, ok := ctr.Resources.Limits[name]
	if !ok {
		qty, ok = ctr.Resources.Requests[name]
	}
	if ok {
		cores, valid := qty.AsInt64()
		if !valid || cores < 0 || cores > 100 {
			return fmt.Errorf("invalid %s value %s in container %s: must be an integer between 0 and 100", dev.config.ResourceCoreName, qty.String(), ctr.Name)
		}
	}
	return nil
}

func (dev *NvidiaGPUDevices) mutateContainerResource(ctr *corev1.Container) bool {
	if count, resourceNameOK := ctr.Resources.Limits[corev1.ResourceName(dev.config.ResourceCountName)]; resourceNameOK {
		return count.Sign() > 0
	}

	_, resourceCoresOK := ctr.Resources.Limits[corev1.ResourceName(dev.config.ResourceCoreName)]
	_, resourceMemOK := ctr.Resources.Limits[corev1.ResourceName(dev.config.ResourceMemoryName)]
	_, resourceMemPercentageOK := ctr.Resources.Limits[corev1.ResourceName(dev.config.ResourceMemoryPercentageName)]

	if resourceCoresOK || resourceMemOK || resourceMemPercentageOK {
		if dev.config.DefaultGPUNum > 0 {
			ctr.Resources.Limits[corev1.ResourceName(dev.config.ResourceCountName)] = *resource.NewQuantity(dev.config.DefaultGPUNum, resource.BinarySI)
			return true
		}
	}
	return false
}

func (dev *NvidiaGPUDevices) defaultExclusiveCoreIfNeeded(ctr *corev1.Container) bool {
	if ctr == nil {
		return false
	}

	countName := corev1.ResourceName(dev.config.ResourceCountName)
	count, present := resourceQuantity(ctr, countName)
	if !present || count.IsZero() {
		return false
	}

	coreName := corev1.ResourceName(dev.config.ResourceCoreName)
	if coreName == "" || resourcePresent(ctr, coreName) {
		return false
	}

	// A memory amount of 0 is unset, as in GenerateResourceRequests, where an
	// explicit memory size also takes precedence over the percentage.
	exclusive := false
	if mem, ok := resourceQuantity(ctr, corev1.ResourceName(dev.config.ResourceMemoryName)); ok && !mem.IsZero() {
		exclusive = false
	} else if qty, ok := resourceQuantity(ctr, corev1.ResourceName(dev.config.ResourceMemoryPercentageName)); ok && !qty.IsZero() {
		pct, valid := qty.AsInt64()
		exclusive = valid && pct == 100
	} else if dev.config.DefaultMemory == 0 {
		// With a default memory the container gets that amount, not the whole GPU.
		exclusive = true
	}

	if !exclusive {
		return false
	}

	if ctr.Resources.Limits == nil {
		ctr.Resources.Limits = corev1.ResourceList{}
	}
	ctr.Resources.Limits[coreName] = *resource.NewQuantity(100, resource.DecimalSI)
	return true
}

func resourceQuantity(ctr *corev1.Container, name corev1.ResourceName) (resource.Quantity, bool) {
	if name == "" || ctr == nil {
		return resource.Quantity{}, false
	}
	if qty, ok := ctr.Resources.Limits[name]; ok {
		return qty, true
	}
	qty, ok := ctr.Resources.Requests[name]
	return qty, ok
}

// requestsGPU reports whether the container's GPU count is above zero.
func (dev *NvidiaGPUDevices) requestsGPU(ctr *corev1.Container) bool {
	count, present := resourceQuantity(ctr, corev1.ResourceName(dev.config.ResourceCountName))
	return present && count.Sign() > 0
}

func resourcePresent(ctr *corev1.Container, name corev1.ResourceName) bool {
	if ctr == nil || name == "" {
		return false
	}
	if _, ok := ctr.Resources.Limits[name]; ok {
		return true
	}
	if _, ok := ctr.Resources.Requests[name]; ok {
		return true
	}
	return false
}

func checkGPUtype(annos map[string]string, cardtype string) bool {
	return device.CheckType(annos, cardtype, GPUInUse, GPUNoUse)
}

func assertNuma(annos map[string]string) bool {
	numabind, ok := annos[NumaBind]
	if ok {
		enforce, err := strconv.ParseBool(numabind)
		if err == nil && enforce {
			return true
		}
	}
	return false
}

// AllowsOperatingMode reports whether a pod's nvidia.com/vgpu-mode annotation
// lets it use a GPU in mode. Without the annotation, or with an empty value as
// a template renders an unset one, every mode is allowed, as an empty
// use-gputype or use-gpuuuid annotation sets no constraint either.
func AllowsOperatingMode(annotations map[string]string, mode string) bool {
	requested := strings.TrimSpace(annotations[AllocateMode])
	return requested == "" || MatchesOperatingMode(requested, mode)
}

func (dev *NvidiaGPUDevices) checkType(annos map[string]string, d device.DeviceUsage, n device.ContainerDeviceRequest) (bool, bool) {
	typeCheck := checkGPUtype(annos, d.Type)
	if !AllowsOperatingMode(annos, d.Mode) {
		typeCheck = false
	}
	if strings.Compare(n.Type, NvidiaGPUDevice) == 0 {
		return typeCheck, assertNuma(annos)
	}
	return false, false
}

func (dev *NvidiaGPUDevices) PatchAnnotations(pod *corev1.Pod, annoinput *map[string]string, pd device.PodDevices) map[string]string {
	devlist, ok := pd[NvidiaGPUDevice]
	if ok && len(devlist) > 0 {
		deviceStr := device.EncodePodSingleDevice(devlist)
		(*annoinput)[device.InRequestDevices[NvidiaGPUDevice]] = deviceStr
		(*annoinput)[device.SupportDevices[NvidiaGPUDevice]] = deviceStr
		if allocationData, hasAllocations := EncodeMigAllocations(devlist); hasAllocations {
			(*annoinput)[MigAllocationsAnnotation] = allocationData
		}
		klog.V(5).Infof("pod add notation key [%s], values is [%s]", device.InRequestDevices[NvidiaGPUDevice], deviceStr)
		klog.V(5).Infof("pod add notation key [%s], values is [%s]", device.SupportDevices[NvidiaGPUDevice], deviceStr)
	}
	return *annoinput
}

func (dev *NvidiaGPUDevices) GenerateResourceRequests(ctr *corev1.Container) (device.ContainerDeviceRequest, error) {
	resourceName := corev1.ResourceName(dev.config.ResourceCountName)
	resourceMem := corev1.ResourceName(dev.config.ResourceMemoryName)
	resourceMemPercentage := corev1.ResourceName(dev.config.ResourceMemoryPercentageName)
	resourceCores := corev1.ResourceName(dev.config.ResourceCoreName)
	v, ok := ctr.Resources.Limits[resourceName]
	if !ok {
		v, ok = ctr.Resources.Requests[resourceName]
	}
	if ok {
		if n, ok := v.AsInt64(); ok {
			if n == 0 {
				// An explicit zero count is how a workload asks for no
				// device at all, so the container is device-less rather
				// than invalid. Returning an error here would deny every
				// pod that templates its count down to 0.
				return device.ContainerDeviceRequest{}, nil
			}
			if n < 0 {
				klog.ErrorS(nil, "nvidia device count request is out of range", "container", ctr.Name, "request", n)
				return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "nvidia", Reason: fmt.Sprintf("device count %d is out of range", n)}
			}
			memnum := 0
			mem, ok := ctr.Resources.Limits[resourceMem]
			if !ok {
				mem, ok = ctr.Resources.Requests[resourceMem]
			}
			if ok {
				memnums, parsed := mem.AsInt64()
				factor := max(dev.config.MemoryFactor, 1)
				if !parsed || memnums < 0 || memnums > math.MaxInt64/factor {
					klog.ErrorS(nil, "nvidia memory request is not a non-negative integer or overflows after applying the memory factor",
						"container", ctr.Name)
					return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "nvidia", Reason: fmt.Sprintf("memory request %s is not a non-negative integer or overflows after applying the memory factor", mem.String())}
				}
				if factor > 1 {
					rawMemnums := memnums
					memnums = memnums * factor
					klog.V(4).Infof("Update memory request. before %d, after %d, factor %d", rawMemnums, memnums, factor)
				}
				memnum = int(memnums)
			}
			mempnum := int64(101)
			// Check both lists so a valid limit cannot hide an invalid request.
			for _, list := range []corev1.ResourceList{ctr.Resources.Limits, ctr.Resources.Requests} {
				if q, found := list[resourceMemPercentage]; found && !validPercentage(q) {
					klog.ErrorS(nil, "nvidia memory percentage request is not an integer between 0 and 100", "container", ctr.Name, "request", q.String())
					return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "nvidia", Reason: fmt.Sprintf("memory percentage request %s is not an integer between 0 and 100", q.String())}
				}
			}
			mem, ok = ctr.Resources.Limits[resourceMemPercentage]
			if !ok {
				mem, ok = ctr.Resources.Requests[resourceMemPercentage]
			}
			if ok {
				mempnums, _ := mem.AsInt64()
				// 0 would inject CUDA_DEVICE_MEMORY_LIMIT=0m, which hami-core reads as "no limit", so keep the "unset" sentinel and let the default below apply, like nvidia.com/gpumem: 0.
				if mempnums > 0 {
					mempnum = mempnums
				}
			}
			if mempnum == 101 && memnum == 0 {
				if dev.config.DefaultMemory != 0 {
					memnum = int(dev.config.DefaultMemory)
				} else {
					mempnum = 100
				}
			}
			corenum := dev.config.DefaultCores
			core, ok := ctr.Resources.Limits[resourceCores]
			if !ok {
				core, ok = ctr.Resources.Requests[resourceCores]
			}
			if ok {
				corenums, ok := core.AsInt64()
				if !ok || corenums < 0 || corenums > 100 {
					klog.ErrorS(nil, "nvidia core request is out of range", "container", ctr.Name, "request", core.String())
					return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "nvidia", Reason: fmt.Sprintf("core request %s is out of range (must be an integer between 0 and 100)", core.String())}
				}
				corenum = corenums
			}
			return device.ContainerDeviceRequest{
				Nums:             n,
				Type:             NvidiaGPUDevice,
				Memreq:           int64(memnum),
				MemPercentagereq: mempnum,
				Coresreq:         corenum,
			}, nil
		}
		// A quantity the apiserver accepts as an integer can still be too
		// large for int64 (1Ei, 1e19). Falling through would report the
		// container as device-less, which is the fail-open this change
		// exists to remove.
		klog.ErrorS(nil, "nvidia device count request is not a plain integer", "container", ctr.Name, "request", v.String())
		return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "nvidia", Reason: fmt.Sprintf("device count %s is not a plain integer", v.String())}
	}
	return device.ContainerDeviceRequest{}, nil
}

func (dev *NvidiaGPUDevices) CustomFilterRule(allocated *device.PodDevices, request device.ContainerDeviceRequest, toAllocate device.ContainerDevices, devusage *device.DeviceUsage, preferred []string) bool {
	if devusage.Mode == MigMode {
		// Plan every slice of this container on this card together; reject only when no layout exists.
		memories := queuedMigMemories(toAllocate, devusage.ID)
		memories = append(memories, request.Memreq)
		_, _, ok := planMigOnCard(devusage, allocated, memories, preferred)
		return ok
	}
	return true
}

// queuedMigMemories returns the memory requests already queued for this container on the given card.
func queuedMigMemories(toAllocate device.ContainerDevices, uuid string) []int64 {
	memories := make([]int64, 0, len(toAllocate)+1)
	for _, existing := range toAllocate {
		if existing.UUID == uuid {
			memories = append(memories, existing.Usedmem)
		}
	}
	return memories
}

// plannedMigProfile returns the profile a new slice of memory MB gets on dev when planned
// together with the slices this container has already queued on it.
func plannedMigProfile(dev *device.DeviceUsage, allocated *device.PodDevices, queued device.ContainerDevices, memory int64, preferred []string) (device.MigProfile, bool) {
	memories := queuedMigMemories(queued, dev.ID)
	memories = append(memories, memory)
	profiles, _, ok := planMigOnCard(dev, allocated, memories, preferred)
	if !ok {
		return device.MigProfile{}, false
	}
	return profiles[len(profiles)-1], true
}

// migProfilesByMemory returns the profiles ordered smallest first.
func migProfilesByMemory(profiles []device.MigProfile) []device.MigProfile {
	candidates := append([]device.MigProfile(nil), profiles...)
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].MemoryMB != candidates[j].MemoryMB {
			return candidates[i].MemoryMB < candidates[j].MemoryMB
		}
		return candidates[i].SliceCount < candidates[j].SliceCount
	})
	return candidates
}

// migProfileForMemory returns the smallest profile whose memory covers the request.
func migProfileForMemory(profiles []device.MigProfile, memory int64, preferred []string) (device.MigProfile, bool) {
	for _, profile := range migProfileCandidates(profiles, preferred) {
		if profile.MemoryMB >= memory {
			return profile, true
		}
	}
	return device.MigProfile{}, false
}

// MigMemoryForPercentage returns the memory in MB a MIG profile needs to serve
// percentage of a card. NVML reports a little less memory for a profile than its
// share of the card, so a profile that holds enough of the card's memory slices
// is accepted even when it is short of the plain share in MB.
func MigMemoryForPercentage(profiles []device.MigProfile, totalmem, percentage int64) int64 {
	memory := totalmem * percentage / 100
	var placedSlices int64
	for _, profile := range profiles {
		for _, placement := range profile.Placements {
			placedSlices = max(placedSlices, int64(placement.Start)+int64(placement.Size))
		}
	}
	for _, profile := range migProfilesByMemory(profiles) {
		if len(profile.Placements) == 0 || profile.MemoryMB <= 0 {
			continue
		}
		size := int64(profile.Placements[0].Size)
		// The missing memory is less than one slice, so rounding down gives the card's slice count.
		// It comes out too low if a profile reports more than its share, but never below the placements.
		cardSlices := max(totalmem*size/profile.MemoryMB, placedSlices)
		if cardSlices > 0 && size*100 >= percentage*cardSlices {
			return min(memory, profile.MemoryMB)
		}
	}
	return memory
}

// selectMigCandidate picks the smallest covering profile that still has a free placement, and its best placement.
func selectMigCandidate(profiles []device.MigProfile, occupied []device.MigPlacement, memory int64, preferred []string) (device.MigProfile, device.MigPlacement, bool) {
	for _, profile := range migProfileCandidates(profiles, preferred) {
		if profile.MemoryMB < memory {
			continue
		}
		placement, ok := selectMigPlacement(profiles, occupied, profile.Name)
		if ok {
			return profile, placement, true
		}
	}
	return device.MigProfile{}, device.MigPlacement{}, false
}

// planMigAllocations maps each request to its smallest covering profile and places them all jointly.
// The returned slices are aligned with memories.
func planMigAllocations(profiles []device.MigProfile, occupied []device.MigPlacement, memories []int64, preferred []string) ([]device.MigProfile, []device.MigPlacement, bool) {
	chosen := make([]device.MigProfile, len(memories))
	requested := make([]string, len(memories))
	for i, memory := range memories {
		profile, ok := migProfileForMemory(profiles, memory, preferred)
		if !ok {
			return nil, nil, false
		}
		chosen[i] = profile
		requested[i] = profile.Name
	}
	placements, ok := placeMigProfiles(profiles, occupied, requested)
	if !ok {
		return nil, nil, false
	}
	return chosen, placements, true
}

func planMigSequentially(profiles []device.MigProfile, occupied []device.MigPlacement, memories []int64, preferred []string) ([]device.MigProfile, []device.MigPlacement, bool) {
	occupied = slices.Clone(occupied)
	chosen := make([]device.MigProfile, len(memories))
	placements := make([]device.MigPlacement, len(memories))
	for i, memory := range memories {
		profile, placement, ok := selectMigCandidate(profiles, occupied, memory, preferred)
		if !ok {
			return nil, nil, false
		}
		chosen[i], placements[i] = profile, placement
		occupied = append(occupied, placement)
	}
	return chosen, placements, true
}

func planMigContainer(profiles []device.MigProfile, occupied []device.MigPlacement, memories []int64, preferred []string) ([]device.MigProfile, []device.MigPlacement, bool) {
	orders := [][]string{nil}
	if len(preferred) > 0 {
		orders = [][]string{preferred, nil}
	}
	for _, order := range orders {
		if chosen, placements, ok := planMigAllocations(profiles, occupied, memories, order); ok {
			return chosen, placements, true
		}
		// Fall back to the sequential path, which may upgrade a request to a larger profile.
		if chosen, placements, ok := planMigSequentially(profiles, occupied, memories, order); ok {
			return chosen, placements, true
		}
	}
	return nil, nil, false
}

// heldMigSlice is a slice that an init container of the pod keeps on a card.
type heldMigSlice struct {
	profile   device.MigProfile
	placement device.MigPlacement
}

// heldMigSlices returns the slices of the pod on dev that are not in occupied,
// smallest first. They belong to init containers: later containers get their
// memory and cores back, but the device plugin keeps the slice until the pod ends.
func heldMigSlices(dev *device.DeviceUsage, allocated *device.PodDevices, occupied []device.MigPlacement) []heldMigSlice {
	if allocated == nil {
		return nil
	}
	var held []heldMigSlice
	for _, ctr := range (*allocated)[NvidiaGPUDevice] {
		for _, row := range ctr {
			if row.UUID != dev.ID {
				continue
			}
			name, _ := row.CustomInfo[MigProfileCustomInfo].(string)
			placement, _ := row.CustomInfo[MigPlacementCustomInfo].(device.MigPlacement)
			profile, ok := findMigProfile(dev.MigProfiles, name)
			// Containers that share a slice have a row each.
			if !ok || slices.Contains(occupied, placement) {
				continue
			}
			occupied = append(occupied, placement)
			held = append(held, heldMigSlice{profile: profile, placement: placement})
		}
	}
	sort.SliceStable(held, func(i, j int) bool { return held[i].profile.MemoryMB < held[j].profile.MemoryMB })
	return held
}

// planMigOnCard plans one container's slices on dev around the slices held for
// the pod's init containers. A held slice can be used again as it is, but no
// other slice can overlap it.
func planMigOnCard(dev *device.DeviceUsage, allocated *device.PodDevices, memories []int64, preferred []string) ([]device.MigProfile, []device.MigPlacement, bool) {
	occupied := occupiedMigPlacements(dev.MigAllocationsInUse)
	held := heldMigSlices(dev, allocated, occupied)
	if len(held) == 0 {
		return planMigContainer(dev.MigProfiles, occupied, memories, preferred)
	}
	for _, h := range held {
		occupied = append(occupied, h.placement)
	}

	// Reuse a held slice of the profile the request gets anyway. If the others
	// find no free placement then, reuse every held slice that is large enough.
	for _, anyProfile := range []bool{false, true} {
		chosen := make([]device.MigProfile, len(memories))
		placements := make([]device.MigPlacement, len(memories))
		unused := slices.Clone(held)
		var rest []int
		var restMemories []int64
		for i, memory := range memories {
			wanted, _ := migProfileForMemory(dev.MigProfiles, memory, preferred)
			h := slices.IndexFunc(unused, func(a heldMigSlice) bool {
				return a.profile.Name == wanted.Name || anyProfile && a.profile.MemoryMB >= memory
			})
			if h < 0 {
				rest = append(rest, i)
				restMemories = append(restMemories, memory)
				continue
			}
			chosen[i], placements[i] = unused[h].profile, unused[h].placement
			unused = slices.Delete(unused, h, h+1)
		}
		restChosen, restPlacements, ok := planMigContainer(dev.MigProfiles, occupied, restMemories, preferred)
		if !ok {
			continue
		}
		for r, i := range rest {
			chosen[i], placements[i] = restChosen[r], restPlacements[r]
		}
		return chosen, placements, true
	}
	return nil, nil, false
}

// recordMigPlans stores the jointly planned profile and placement on each tentative slice so AddResourceUsage commits that layout.
// Slices on a card with no joint plan have any stale plan removed.
func recordMigPlans(devices []*device.DeviceUsage, allocated *device.PodDevices, tentative device.ContainerDevices, preferred []string) {
	usageByID := make(map[string]*device.DeviceUsage, len(devices))
	for _, dev := range devices {
		if dev.Mode == MigMode {
			usageByID[dev.ID] = dev
		}
	}
	grouped := make(map[string][]int)
	order := make([]string, 0, len(tentative))
	for idx, ctr := range tentative {
		if _, ok := usageByID[ctr.UUID]; !ok {
			continue
		}
		if _, seen := grouped[ctr.UUID]; !seen {
			order = append(order, ctr.UUID)
		}
		grouped[ctr.UUID] = append(grouped[ctr.UUID], idx)
	}
	for _, id := range order {
		indices := grouped[id]
		usage := usageByID[id]
		memories := make([]int64, len(indices))
		for i, idx := range indices {
			memories[i] = tentative[idx].Usedmem
		}
		profiles, placements, ok := planMigOnCard(usage, allocated, memories, preferred)
		for i, idx := range indices {
			ctr := &tentative[idx]
			if !ok {
				if ctr.CustomInfo != nil {
					delete(ctr.CustomInfo, MigProfileCustomInfo)
					delete(ctr.CustomInfo, MigPlacementCustomInfo)
				}
				continue
			}
			if ctr.CustomInfo == nil {
				ctr.CustomInfo = make(map[string]any)
			}
			ctr.CustomInfo[MigProfileCustomInfo] = profiles[i].Name
			ctr.CustomInfo[MigPlacementCustomInfo] = placements[i]
			ctr.Usedmem, ctr.Usedcores = profiles[i].MemoryMB, profiles[i].Core
		}
	}
}

// plannedMigAllocation returns the plan recorded on ctr if it is still legal and conflict-free.
func plannedMigAllocation(profiles []device.MigProfile, occupied []device.MigPlacement, ctr *device.ContainerDevice) (device.MigProfile, device.MigPlacement, bool) {
	if ctr.CustomInfo == nil {
		return device.MigProfile{}, device.MigPlacement{}, false
	}
	name, nameOK := ctr.CustomInfo[MigProfileCustomInfo].(string)
	placement, placementOK := ctr.CustomInfo[MigPlacementCustomInfo].(device.MigPlacement)
	if !nameOK || !placementOK {
		return device.MigProfile{}, device.MigPlacement{}, false
	}
	profile, ok := findMigProfile(profiles, name)
	if !ok || profile.MemoryMB < ctr.Usedmem {
		return device.MigProfile{}, device.MigPlacement{}, false
	}
	if !slices.Contains(profile.Placements, placement) || migPlacementConflicts(placement, occupied) {
		return device.MigProfile{}, device.MigPlacement{}, false
	}
	return profile, placement, true
}

func (dev *NvidiaGPUDevices) ScoreNode(node *corev1.Node, podDevices device.PodSingleDevice, previous []*device.DeviceUsage, policy string) float32 {
	return 0
}

func (dev *NvidiaGPUDevices) AddResourceUsage(pod *corev1.Pod, n *device.DeviceUsage, ctr *device.ContainerDevice) error {
	if n.Mode == MigMode {
		occupied := occupiedMigPlacements(n.MigAllocationsInUse)
		profile, placement, ok := plannedMigAllocation(n.MigProfiles, occupied, ctr)
		if !ok {
			profile, placement, ok = selectMigCandidate(n.MigProfiles, occupied, ctr.Usedmem, podMigProfilePreference(pod))
		}
		if !ok {
			return errors.New("MIG profile and placement allocation failed")
		}
		ctr.Usedmem = profile.MemoryMB
		ctr.Usedcores = profile.Core
		if ctr.CustomInfo == nil {
			ctr.CustomInfo = make(map[string]any)
		}
		ctr.CustomInfo[MigProfileCustomInfo] = profile.Name
		ctr.CustomInfo[MigPlacementCustomInfo] = placement
		n.MigAllocationsInUse = append(n.MigAllocationsInUse, device.MigAllocation{Profile: profile.Name, Placement: placement})
	}
	n.Used++
	n.Usedcores += ctr.Usedcores
	n.Usedmem += ctr.Usedmem
	return nil
}

// fitQuotaForDevices verifies that the cumulative allocation of devs satisfies the namespace quota.
func fitQuotaForDevices(pod *corev1.Pod, devs device.ContainerDevices, allocated *device.PodDevices, devType string) bool {
	for i, c := range devs {
		if !device.FitPodQuota(pod, allocated, devType, devs[:i], c) {
			return false
		}
	}
	return true
}

// CordonedDevices returns devices excluded from placement on this node.
func (nv *NvidiaGPUDevices) CordonedDevices(annotations map[string]string) map[string]struct{} {
	return common.CordonedDevices(annotations)
}

// PodAcceptsDevice reports whether the pod's type, mode and UUID annotations
// allow the GPU, as Fit checks them.
func (nv *NvidiaGPUDevices) PodAcceptsDevice(pod *corev1.Pod, dev *device.DeviceUsage) bool {
	found, _ := nv.checkType(pod.GetAnnotations(), *dev, device.ContainerDeviceRequest{Type: NvidiaGPUDevice})
	return found && device.CheckUUID(pod.GetAnnotations(), dev.ID, GPUUseUUID, GPUNoUseUUID, nv.CommonWord())
}

func (nv *NvidiaGPUDevices) Fit(devices []*device.DeviceUsage, request device.ContainerDeviceRequest, pod *corev1.Pod, nodeInfo *device.NodeInfo, allocated *device.PodDevices) (bool, map[string]device.ContainerDevices, string) {
	fit, result, reason := nv.fit(devices, request, pod, nodeInfo, allocated)
	// The final MIG plan can give a slice a larger profile than the quota check in fit saw.
	hasMigPlan := func(d device.ContainerDevice) bool { return d.CustomInfo[MigProfileCustomInfo] != nil }
	if fit && slices.ContainsFunc(result[request.Type], hasMigPlan) && !fitQuotaForDevices(pod, result[request.Type], allocated, request.Type) {
		return false, result, common.GenReason(map[string]int{common.ResourceQuotaNotFit: 1}, len(devices))
	}
	if fit || request.Nums < 2 || util.PolicyContains(util.GetGPUSchedulerPolicyByPod(device.GPUSchedulerPolicy, pod), util.GPUSchedulerPolicyTopology) {
		return fit, result, reason
	}
	type limits struct {
		memory, cores int64
		set           string
	}
	groups := make(map[limits][]*device.DeviceUsage)
	var order []limits
	for _, dev := range slices.Backward(devices) {
		if dev.Mode != CgroupMode {
			continue
		}
		key := limits{memory: request.Memreq}
		if UsesMPSV3Compute(dev) {
			cores, ok := mpsV3Fits(pod, dev, request.Nums, nil, request.Coresreq, allocated)
			if !ok {
				continue
			}
			set, err := mpsV3ExistingGPUSet(dev, allocated)
			if err != nil {
				continue
			}
			key.cores, key.set = cores, strings.Join(set, ",")
		}
		if request.Memreq == 0 && request.MemPercentagereq != 101 {
			key.memory = dev.Totalmem * request.MemPercentagereq / 100
		}
		if _, exists := groups[key]; !exists {
			order = append(order, key)
		}
		groups[key] = append(groups[key], dev)
	}
	if len(groups) > 1 {
		for _, key := range order {
			group := groups[key]
			if int64(len(group)) < request.Nums {
				continue
			}
			slices.Reverse(group)
			if ok, selected, _ := nv.fit(group, request, pod, nodeInfo, allocated); ok {
				return true, selected, ""
			}
		}
	}
	return fit, result, reason
}

func (nv *NvidiaGPUDevices) fit(devices []*device.DeviceUsage, request device.ContainerDeviceRequest, pod *corev1.Pod, nodeInfo *device.NodeInfo, allocated *device.PodDevices) (bool, map[string]device.ContainerDevices, string) {
	k := request
	originReq := k.Nums
	prevnuma := -1
	numaPartialCount := 0
	usableCount := 0
	klog.InfoS("Allocating device for container request", "pod", klog.KObj(pod), "card request", k)
	var tmpDevs map[string]device.ContainerDevices
	tmpDevs = make(map[string]device.ContainerDevices)
	reason := make(map[string]int)
	gpuPolicy := util.GetGPUSchedulerPolicyByPod(device.GPUSchedulerPolicy, pod)
	needTopology := util.PolicyContains(gpuPolicy, util.GPUSchedulerPolicyTopology)
	var byID map[string]*device.DeviceUsage
	if needTopology {
		byID = make(map[string]*device.DeviceUsage, len(devices))
		for _, dev := range devices {
			byID[dev.ID] = dev
		}
	}
	isMutex := util.PolicyContains(gpuPolicy, util.GPUSchedulerPolicyMutex)
	var cordoned map[string]struct{}
	if nodeInfo != nil && nodeInfo.Node != nil {
		cordoned = nv.CordonedDevices(nodeInfo.Node.Annotations)
	}
	var idle map[string]bool
	if needTopology && request.Nums > 1 {
		idle = make(map[string]bool, len(devices))
		for _, dev := range devices {
			if dev.Used != 0 || !dev.Health {
				continue
			}
			if _, isCordoned := cordoned[dev.ID]; isCordoned {
				continue
			}
			idle[dev.ID] = true
		}
	}
	preferred := migProfilePreference(pod.GetAnnotations())
	if len(preferred) > 0 {
		klog.V(4).InfoS("MIG profile preference", "pod", klog.KObj(pod), "preferred", preferred)
	}
	for i := len(devices) - 1; i >= 0; i-- {
		dev := devices[i]
		if !dev.Health {
			reason[common.CardNotHealth]++
			klog.V(5).InfoS(common.CardNotHealth, "pod", klog.KObj(pod), "device", dev.ID, "health", dev.Health)
			continue
		}
		if _, isCordoned := cordoned[dev.ID]; isCordoned {
			reason[common.CardCordoned]++
			klog.V(5).InfoS(common.CardCordoned, "pod", klog.KObj(pod), "device", dev.ID)
			continue
		}
		found, numa := nv.checkType(pod.GetAnnotations(), *dev, k)
		if !found {
			reason[common.CardTypeMismatch]++
			klog.V(5).InfoS(common.CardTypeMismatch, "pod", klog.KObj(pod), "device", dev.ID, dev.Type, k.Type)
			continue
		}
		if numa && !needTopology && prevnuma != dev.Numa {
			if k.Nums != originReq {
				numaPartialCount += len(tmpDevs[k.Type])
				klog.V(5).InfoS(common.NumaNotFit, "pod", klog.KObj(pod), "device", dev.ID, "k.nums", k.Nums, "numa", numa, "prevnuma", prevnuma, "device numa", dev.Numa)
			}
			k.Nums = originReq
			prevnuma = dev.Numa
			tmpDevs = make(map[string]device.ContainerDevices)
		}
		if !device.CheckUUID(pod.GetAnnotations(), dev.ID, GPUUseUUID, GPUNoUseUUID, nv.CommonWord()) {
			reason[common.CardUUIDMismatch]++
			klog.V(5).InfoS(common.CardUUIDMismatch, "pod", klog.KObj(pod), "device", dev.ID, "current device info is:", *dev)
			continue
		}
		if !mpsV3ModeFitsCard(pod, dev) {
			reason[common.CardMPSV3Incompatible]++
			continue
		}
		if dev.Count <= dev.Used {
			reason[common.CardTimeSlicingExhausted]++
			klog.V(5).InfoS(common.CardTimeSlicingExhausted, "pod", klog.KObj(pod), "device", dev.ID, "count", dev.Count, "used", dev.Used)
			continue
		}
		if isMutex && dev.Used > 0 {
			reason[common.ExclusiveDeviceAllocateConflict]++
			klog.V(5).InfoS(common.ExclusiveDeviceAllocateConflict, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "used", dev.Used)
			continue
		}
		selected := tmpDevs[k.Type]
		if needTopology {
			selected = nil
		}
		coresreq, mpsFits := mpsV3Fits(pod, dev, originReq, selected, k.Coresreq, allocated)
		if !mpsFits {
			reason[common.CardMPSV3Incompatible]++
			continue
		}
		// cgroup time-slicing has no core quota. Pods share the GPU through
		// CUDA's own scheduler, so a gpucores request must not reserve or
		// exhaust the card. The mps-v3 configuration keeps the core charge.
		if dev.Mode == CgroupMode && !UsesMPSV3Compute(dev) {
			coresreq = 0
		}
		if klogV := klog.V(4); klogV.Enabled() {
			klogV.InfoS("scoring pod", "pod", klog.KObj(pod), "device", dev.ID, "Memreq", k.Memreq, "MemPercentagereq", k.MemPercentagereq, "Coresreq", coresreq, "Nums", k.Nums, "device index", i)
		}

		memreq := int64(0)
		if coresreq > 100 || coresreq < 0 {
			klog.ErrorS(nil, "core limit out of range (must be 0-100)", "pod", klog.KObj(pod), "device", dev.ID, "coresreq", coresreq)
			reason[common.CardInsufficientCore]++
			continue
		}
		if k.Memreq > 0 {
			memreq = k.Memreq
		}
		if k.MemPercentagereq != 101 && k.Memreq == 0 {
			//This incurs an issue
			memreq = dev.Totalmem * k.MemPercentagereq / 100
			if dev.Mode == MigMode {
				memreq = MigMemoryForPercentage(dev.MigProfiles, dev.Totalmem, k.MemPercentagereq)
			}
		}
		// A MIG slice is booked and charged its profile's capacity, not the raw request, so resolve
		// the profile before the quota check and keep it on the tentative slice.
		usedmem, usedcores := memreq, coresreq
		// The cgroup backend applies one hard memory limit per container, and
		// mps-v3 also applies one core share, so every selected GPU must match.
		if dev.Mode == CgroupMode && len(selected) > 0 {
			first := selected[0]
			if first.Usedmem != usedmem || first.Usedcores != usedcores {
				if UsesMPSV3Compute(dev) {
					reason[common.CardMPSV3Incompatible]++
				} else {
					reason[common.CardCgroupMemoryMismatch]++
				}
				continue
			}
		}
		if dev.Mode == MigMode {
			profile, ok := plannedMigProfile(dev, allocated, tmpDevs[k.Type], memreq, preferred)
			if !ok {
				reason[common.CardMigTopologyInfeasible]++
				klog.V(5).InfoS(common.CardMigTopologyInfeasible, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "allocations", dev.MigAllocationsInUse)
				continue
			}
			usedmem, usedcores = profile.MemoryMB, profile.Core
			// The profile is chosen by memory and fixes the cores, so gpucores must not
			// refuse the pod while a placement is free.
			coresreq = 0
		}
		// topology mode collects more candidates than it allocates, so a candidate is
		// checked alone here and the chosen combination is checked as a whole below
		quotaDevs := tmpDevs
		if needTopology {
			quotaDevs = nil
		}
		candidate := device.ContainerDevice{UUID: dev.ID, Type: NvidiaGPUDevice, Usedmem: usedmem, Usedcores: usedcores}
		if !device.FitPodQuota(pod, allocated, NvidiaGPUDevice, quotaDevs[NvidiaGPUDevice], candidate) {
			reason[common.ResourceQuotaNotFit]++
			klog.V(3).InfoS(common.ResourceQuotaNotFit, "pod", pod.Name, "memreq", memreq, "coresreq", coresreq)
			continue
		}
		if dev.Totalmem-dev.Usedmem < memreq {
			reason[common.CardInsufficientMemory]++
			klog.V(5).InfoS(common.CardInsufficientMemory, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "device total memory", dev.Totalmem, "device used memory", dev.Usedmem, "request memory", memreq)
			continue
		}
		insufficientCore := dev.Totalcore-dev.Usedcores < coresreq
		if fits, static := mpsV3StaticSMsFit(pod, dev, allocated); static {
			insufficientCore = !fits
		}
		if insufficientCore {
			reason[common.CardInsufficientCore]++
			klog.V(5).InfoS(common.CardInsufficientCore, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "device total core", dev.Totalcore, "device used core", dev.Usedcores, "request cores", coresreq)
			continue
		}
		// Coresreq=100 indicates it want this card exclusively
		if dev.Totalcore == 100 && coresreq == 100 && dev.Used > 0 {
			reason[common.ExclusiveDeviceAllocateConflict]++
			klog.V(5).InfoS(common.ExclusiveDeviceAllocateConflict, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "used", dev.Used)
			continue
		}
		// You can't allocate core=0 job to an already full GPU
		if dev.Totalcore != 0 && dev.Usedcores == dev.Totalcore && coresreq == 0 {
			reason[common.CardComputeUnitsExhausted]++
			klog.V(5).InfoS(common.CardComputeUnitsExhausted, "pod", klog.KObj(pod), "device", dev.ID, "device index", i)
			continue
		}
		// CustomFilterRule must see the resolved memory request, not the raw (possibly zero) Memreq field.
		resolvedReq := request
		resolvedReq.Memreq = memreq
		if !nv.CustomFilterRule(allocated, resolvedReq, tmpDevs[k.Type], dev, preferred) {
			// In MIG mode, CustomFilterRule rejects when the requested memory
			// does not fit an allowed profile with a free placement on this
			// device. Surface this as a distinct reason so users can tell
			// placement infeasibility apart from generic filter failure.
			if dev.Mode == MigMode {
				reason[common.CardMigTopologyInfeasible]++
				klog.V(5).InfoS(common.CardMigTopologyInfeasible, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "allocations", dev.MigAllocationsInUse)
				continue
			}
			reason[common.CardNotFoundCustomFilterRule]++
			klog.V(5).InfoS(common.CardNotFoundCustomFilterRule, "pod", klog.KObj(pod), "device", dev.ID, "device index", i)
			continue
		}

		if k.Nums > 0 {
			if klogV := klog.V(5); klogV.Enabled() {
				klogV.InfoS("find fit device", "pod", klog.KObj(pod), "device", dev.ID)
			}
			if !needTopology {
				k.Nums--
			}
			entry := device.ContainerDevice{
				Idx:       int(dev.Index),
				UUID:      dev.ID,
				Type:      k.Type,
				Usedmem:   usedmem,
				Usedcores: usedcores,
			}
			if UsesMPSV3Compute(dev) {
				gpuSet, err := mpsV3ExistingGPUSet(dev, allocated)
				if err != nil {
					if !needTopology {
						k.Nums++
					}
					reason[common.CardMPSV3Incompatible]++
					continue
				}
				if len(gpuSet) > 0 {
					entry.CustomInfo = maps.Clone(dev.CustomInfo)
					if entry.CustomInfo == nil {
						entry.CustomInfo = make(map[string]any)
					}
					entry.CustomInfo[MPSV3GPUSetKey] = gpuSet
				}
			}
			tmpDevs[k.Type] = append(tmpDevs[k.Type], entry)
			usableCount++
		}
		if k.Nums == 0 && !needTopology {
			klog.V(4).InfoS("device allocate success", "pod", klog.KObj(pod), "allocate device", tmpDevs)
			recordMigPlans(devices, allocated, tmpDevs[k.Type], preferred)
			return true, tmpDevs, ""
		}
		if dev.Mode == "mig" {
			i++
		}
	}
	if needTopology {
		cgroupCombinationMismatch := func(combo device.ContainerDevices) string {
			for i, chosen := range combo {
				dev := byID[chosen.UUID]
				if dev == nil || dev.Mode != CgroupMode {
					continue
				}
				first := combo[0]
				if first.Usedmem != chosen.Usedmem || first.Usedcores != chosen.Usedcores {
					if UsesMPSV3Compute(dev) {
						return common.CardMPSV3Incompatible
					}
					return common.CardCgroupMemoryMismatch
				}
				if !UsesMPSV3Compute(dev) {
					continue
				}
				if _, ok := mpsV3Fits(pod, dev, originReq, combo[:i], k.Coresreq, allocated); !ok {
					return common.CardMPSV3Incompatible
				}
			}
			return ""
		}
		cgroupCombinationFits := func(combo device.ContainerDevices) bool {
			return cgroupCombinationMismatch(combo) == ""
		}
		recordTopologyComboFailure := func(combos []device.ContainerDevices) {
			mismatch := ""
			quotaFailed := false
			for _, combo := range combos {
				if why := cgroupCombinationMismatch(combo); why != "" {
					mismatch = why
					continue
				}
				if !fitQuotaForDevices(pod, combo, allocated, k.Type) {
					quotaFailed = true
				}
			}
			if mismatch != "" {
				reason[mismatch]++
			}
			if quotaFailed || mismatch == "" {
				reason[common.ResourceQuotaNotFit]++
			}
		}
		if assertNuma(pod.GetAnnotations()) {
			numaGroups := make(map[int]device.ContainerDevices)
			for _, c := range tmpDevs[k.Type] {
				numaNode := -1
				if d := byID[c.UUID]; d != nil {
					numaNode = d.Numa
				}
				numaGroups[numaNode] = append(numaGroups[numaNode], c)
			}
			if originReq == 1 {
				if len(tmpDevs[k.Type]) >= 1 {
					lowestDevices := computeWorstSingleCard(nodeInfo, request, tmpDevs)
					if !fitQuotaForDevices(pod, lowestDevices, allocated, k.Type) {
						reason[common.ResourceQuotaNotFit]++
						return false, tmpDevs, common.GenReason(reason, len(devices))
					}
					tmpDevs[k.Type] = lowestDevices
					klog.V(5).InfoS("device allocate success", "pod", klog.KObj(pod), "worst device", lowestDevices)
					recordMigPlans(devices, allocated, tmpDevs[k.Type], preferred)
					return true, tmpDevs, ""
				}
			} else {
				var numaNodes []int
				for numaNode := range numaGroups {
					numaNodes = append(numaNodes, numaNode)
				}
				sort.Ints(numaNodes)
				var combinations []device.ContainerDevices
				for _, numaNode := range numaNodes {
					group := numaGroups[numaNode]
					candidateGroup := group
					if distinct := distinctCardCandidates(group); len(distinct) >= int(originReq) {
						candidateGroup = distinct
					}
					if len(candidateGroup) >= int(originReq) {
						combinations = append(combinations, generateCombinations(request, map[string]device.ContainerDevices{k.Type: candidateGroup})...)
					}
				}
				if len(combinations) > 0 {
					var quotaFit []device.ContainerDevices
					for _, combo := range combinations {
						if cgroupCombinationFits(combo) && fitQuotaForDevices(pod, combo, allocated, k.Type) {
							quotaFit = append(quotaFit, combo)
						}
					}
					if len(quotaFit) == 0 {
						recordTopologyComboFailure(combinations)
						return false, tmpDevs, common.GenReason(reason, len(devices))
					}
					combination := computeBestCombination(nodeInfo, quotaFit, idle)
					tmpDevs[k.Type] = combination
					klog.V(5).InfoS("device allocate success", "pod", klog.KObj(pod), "best device combination", tmpDevs)
					recordMigPlans(devices, allocated, tmpDevs[k.Type], preferred)
					return true, tmpDevs, ""
				}
				if len(tmpDevs[k.Type]) >= int(originReq) {
					reason[common.NumaNotFit] += len(tmpDevs[k.Type])
					return false, tmpDevs, common.GenReason(reason, len(devices))
				}
			}
		} else {
			candidates := tmpDevs
			if distinct := distinctCardCandidates(tmpDevs[k.Type]); len(distinct) >= int(originReq) {
				candidates = map[string]device.ContainerDevices{k.Type: distinct}
			}
			if len(candidates[k.Type]) == int(originReq) {
				if mismatch := cgroupCombinationMismatch(candidates[k.Type]); mismatch != "" {
					reason[mismatch]++
					return false, tmpDevs, common.GenReason(reason, len(devices))
				}
				if !fitQuotaForDevices(pod, candidates[k.Type], allocated, k.Type) {
					reason[common.ResourceQuotaNotFit]++
					return false, tmpDevs, common.GenReason(reason, len(devices))
				}
				tmpDevs[k.Type] = candidates[k.Type]
				klog.V(5).InfoS("device allocate success", "pod", klog.KObj(pod), "allocate device", tmpDevs)
				recordMigPlans(devices, allocated, tmpDevs[k.Type], preferred)
				return true, tmpDevs, ""
			}
			if len(candidates[k.Type]) > int(originReq) {
				if originReq == 1 {
					// If requesting a device, select the card with the worst connection to other cards (lowest total score).
					lowestDevices := computeWorstSingleCard(nodeInfo, request, candidates)
					if !fitQuotaForDevices(pod, lowestDevices, allocated, k.Type) {
						reason[common.ResourceQuotaNotFit]++
						return false, tmpDevs, common.GenReason(reason, len(devices))
					}
					tmpDevs[k.Type] = lowestDevices
					klog.V(5).InfoS("device allocate success", "pod", klog.KObj(pod), "worst device", lowestDevices)
				} else {
					// If requesting multiple devices, select the best combination of cards.
					combinations := generateCombinations(request, candidates)
					var validCombinations []device.ContainerDevices
					for _, combo := range combinations {
						if cgroupCombinationFits(combo) && fitQuotaForDevices(pod, combo, allocated, k.Type) {
							validCombinations = append(validCombinations, combo)
						}
					}
					if len(validCombinations) == 0 {
						recordTopologyComboFailure(combinations)
						return false, tmpDevs, common.GenReason(reason, len(devices))
					}
					combination := computeBestCombination(nodeInfo, validCombinations, idle)
					tmpDevs[k.Type] = combination
					klog.V(5).InfoS("device allocate success", "pod", klog.KObj(pod), "best device combination", tmpDevs)
				}
				recordMigPlans(devices, allocated, tmpDevs[k.Type], preferred)
				return true, tmpDevs, ""
			}
		}
	}
	if !needTopology && numaPartialCount > 0 {
		if usableCount >= int(originReq) {
			reason[common.NumaNotFit] += numaPartialCount
		} else if usableCount > 0 {
			reason[common.AllocatedCardsInsufficientRequest] = usableCount
			klog.V(5).InfoS(common.AllocatedCardsInsufficientRequest, "pod", klog.KObj(pod), "request", originReq, "allocated", usableCount)
		}
	}
	if _, ok := reason[common.AllocatedCardsInsufficientRequest]; !ok && len(tmpDevs[k.Type]) > 0 {
		reason[common.AllocatedCardsInsufficientRequest] = len(tmpDevs[k.Type])
		klog.V(5).InfoS(common.AllocatedCardsInsufficientRequest, "pod", klog.KObj(pod), "request", originReq, "allocated", len(tmpDevs[k.Type]))
	}
	return false, tmpDevs, common.GenReason(reason, len(devices))
}

// PlacedRequestAnnotations are the MPS v3 request, which mpsV3Fits checks new
// pods against and the device plugin allocates from.
func (dev *NvidiaGPUDevices) PlacedRequestAnnotations() []string {
	return MPSV3RequestAnnotations
}

func (dev *NvidiaGPUDevices) PlacedRequestLabels() []string {
	return nil
}

func (dev *NvidiaGPUDevices) GetResourceNames() device.ResourceNames {
	return device.ResourceNames{
		ResourceCountName:  dev.config.ResourceCountName,
		ResourceMemoryName: dev.config.ResourceMemoryName,
		ResourceCoreName:   dev.config.ResourceCoreName,
		ExtraResourceNames: [2]string{dev.config.ResourceMemoryPercentageName, dev.config.ResourcePriority},
		MemoryFactor:       dev.config.MemoryFactor,
	}
}

func generateCombinations(request device.ContainerDeviceRequest, tmpDevs map[string]device.ContainerDevices) []device.ContainerDevices {
	k := request
	num := int(k.Nums)
	devices := tmpDevs[k.Type]
	// This code mainly performs permutations and combinations to generate all non-repetitive subsets.
	// For example, if the request is 3 GPUs, and the available GPUs are ["GPU0", "GPU1", "GPU2", "GPU3"],
	// it will generate all combinations of 3 GPUs from the available GPUs.
	// Result：[["GPU0", "GPU1", "GPU2"],["GPU0", "GPU1", "GPU3"],["GPU0", "GPU2", "GPU3"],["GPU1", "GPU2", "GPU3"]]
	var result []device.ContainerDevices
	var helper func(device.ContainerDevices, int, int, device.ContainerDevices)

	helper = func(arr device.ContainerDevices, start, k int, current device.ContainerDevices) {
		if k == 0 {
			temp := make(device.ContainerDevices, len(current))
			copy(temp, current)
			result = append(result, temp)
			return
		}

		for i := start; i <= len(arr)-k; i++ {
			current = append(current, arr[i])
			helper(arr, i+1, k-1, current)
			current = current[:len(current)-1]
		}
	}

	helper(devices, 0, num, device.ContainerDevices{})
	return result
}

// distinctCardCandidates keeps the first candidate of each physical card,
// preserving the order the Fit loop produced them in.
func distinctCardCandidates(candidates device.ContainerDevices) device.ContainerDevices {
	seen := make(map[string]struct{}, len(candidates))
	distinct := make(device.ContainerDevices, 0, len(candidates))
	for _, candidate := range candidates {
		if _, ok := seen[candidate.UUID]; ok {
			continue
		}
		seen[candidate.UUID] = struct{}{}
		distinct = append(distinct, candidate)
	}
	return distinct
}

func getDevicePairScoreMap(nodeInfo *device.NodeInfo) map[string]*device.DevicePairScore {
	deviceScoreMap := make(map[string]*device.DevicePairScore)

	for _, dev := range nodeInfo.Devices[NvidiaGPUDevice] {
		deviceScoreMap[dev.ID] = &dev.DevicePairScore
	}

	return deviceScoreMap
}

func computeWorstSingleCard(nodeInfo *device.NodeInfo, request device.ContainerDeviceRequest, tmpDevs map[string]device.ContainerDevices) device.ContainerDevices {
	worstScore := 0
	worstDevices := device.ContainerDevices{}
	found := false
	deviceScoreMap := getDevicePairScoreMap(nodeInfo)
	// Iterate through all devices to find the one with the lowest score
	devices := tmpDevs[request.Type]

	for _, dev1 := range devices {
		totalScore := 0
		scoreMapDev1 := deviceScoreMap[dev1.UUID]
		for _, dev2 := range devices {
			if dev1.UUID == dev2.UUID {
				continue
			}
			totalScore += scoreMapDev1.Scores[dev2.UUID]
		}
		if !found || totalScore < worstScore {
			found = true
			worstScore = totalScore
			worstDevices = device.ContainerDevices{dev1}
		}
	}
	return worstDevices
}

func computeBestCombination(nodeInfo *device.NodeInfo, combinations []device.ContainerDevices, idle map[string]bool) device.ContainerDevices {
	best := combinationRank{}
	bestCombination := device.ContainerDevices{}
	found := false
	deviceScoreMap := getDevicePairScoreMap(nodeInfo)
	for _, partition := range combinations {
		rank := rankCombination(deviceScoreMap, partition, idle)
		if !found || rank.better(best) {
			found = true
			best = rank
			bestCombination = partition
		}
	}
	return bestCombination
}

const nvlinkLinkScore = 100

type combinationRank struct {
	nvlinkInside int
	nvlinkLeft   int
	score        int
}

func rankCombination(deviceScoreMap map[string]*device.DevicePairScore, partition device.ContainerDevices, idle map[string]bool) combinationRank {
	rank := combinationRank{}
	inSet := make(map[string]bool, len(partition))
	for i, dev := range partition {
		inSet[dev.UUID] = true
		for _, other := range partition[i+1:] {
			score := pairScore(deviceScoreMap, dev.UUID, other.UUID)
			rank.score += score
			rank.nvlinkInside += score / nvlinkLinkScore
		}
	}
	for _, dev := range partition {
		if !idle[dev.UUID] {
			continue
		}
		for id := range idle {
			if !inSet[id] {
				rank.nvlinkLeft += pairScore(deviceScoreMap, dev.UUID, id) / nvlinkLinkScore
			}
		}
	}
	return rank
}

func (r combinationRank) better(o combinationRank) bool {
	if r.nvlinkInside != o.nvlinkInside {
		return r.nvlinkInside > o.nvlinkInside
	}
	if r.nvlinkLeft != o.nvlinkLeft {
		return r.nvlinkLeft < o.nvlinkLeft
	}
	return r.score > o.score
}

func pairScore(deviceScoreMap map[string]*device.DevicePairScore, from, to string) int {
	if s := deviceScoreMap[from]; s != nil {
		return s.Scores[to]
	}
	return 0
}
