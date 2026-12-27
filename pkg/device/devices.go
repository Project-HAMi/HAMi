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

package device

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/util"
)

type Devices interface {
	CommonWord() string
	MutateAdmission(ctr *corev1.Container, pod *corev1.Pod) (bool, error)
	CheckHealth(devType string, n *corev1.Node) (bool, bool)
	NodeCleanUp(nn string) error
	GetResourceNames() ResourceNames
	GetNodeDevices(n corev1.Node) ([]*DeviceInfo, error)
	LockNode(n *corev1.Node, p *corev1.Pod) error
	ReleaseNodeLock(n *corev1.Node, p *corev1.Pod) error
	// GenerateResourceRequests translates a container's resource limits into a
	// device request. A zero Nums with a nil error means the container does not
	// request this vendor's devices. A non-nil error means it does, but the
	// request is invalid and the caller must fail closed instead of silently
	// treating the pod as device-less.
	//
	// An explicitly requested count of zero is "no device", not an invalid
	// request, so it belongs in the first case. Admission runs this on every
	// pod, and charts commonly render a disabled GPU count as 0, so returning
	// an error for it would deny ordinary CPU pods. A backend for which zero
	// really is malformed should reject it in MutateAdmission instead, which
	// only rejects containers that actually carry its resources.
	GenerateResourceRequests(ctr *corev1.Container) (ContainerDeviceRequest, error)
	PatchAnnotations(pod *corev1.Pod, annoinput *map[string]string, pd PodDevices) map[string]string
	ScoreNode(node *corev1.Node, podDevices PodSingleDevice, previous []*DeviceUsage, policy string) float32
	AddResourceUsage(pod *corev1.Pod, n *DeviceUsage, ctr *ContainerDevice) error
	Fit(devices []*DeviceUsage, request ContainerDeviceRequest, pod *corev1.Pod, nodeInfo *NodeInfo, allocated *PodDevices) (bool, map[string]ContainerDevices, string)
}

type MigPlacement struct {
	Start uint32 `json:"start"`
	Size  uint32 `json:"size"`
}

// Deprecated scheduler-template types are retained for source compatibility
// with non-NVIDIA device implementations and tests. Dynamic NVIDIA MIG does
// not populate or consume them.
type MigTemplate struct {
	Name   string `yaml:"name"`
	Core   int64  `yaml:"core"`
	Memory int64  `yaml:"memory"`
	Count  int64  `yaml:"count"`
}

type MigTemplateUsage struct {
	Name   string
	Core   int64
	Memory int64
	InUse  bool
}

type Geometry []MigTemplate
type MIGS []MigTemplateUsage
type MigInUse struct {
	Index     int64
	UsageList MIGS
}

type MigProfile struct {
	Name       string         `json:"name"`
	MemoryMB   int64          `json:"memoryMB"`
	Core       int64          `json:"core"`
	SliceCount uint32         `json:"sliceCount"`
	Placements []MigPlacement `json:"placements"`

	// InstanceCount is only used by the device plugin to derive the physical
	// GPU's advertised replica count. It is not part of the scheduler wire
	// format because placements already describe schedulable MIG capacity.
	InstanceCount uint32 `json:"-"`
}

type MigAllocation struct {
	Profile           string
	Placement         MigPlacement
	MigUUID           string
	GPUInstanceID     uint32
	ComputeInstanceID uint32
	RuntimeReady      bool
}

type AllowedMigProfiles struct {
	Models   []string `yaml:"models"`
	Profiles []string `yaml:"profiles"`
}

type DeviceUsage struct {
	ID                  string
	Index               uint
	Used                int64
	Count               int64
	Usedmem             int64
	Totalmem            int64
	Totalcore           int64
	Usedcores           int64
	Mode                string
	MigProfiles         []MigProfile
	MigAllocationsInUse []MigAllocation
	MigTemplate         []Geometry // Deprecated: unused by dynamic NVIDIA MIG.
	MigUsage            MigInUse   // Deprecated: unused by dynamic NVIDIA MIG.
	Numa                int
	Type                string
	DeviceVendor        string
	Health              bool
	PodInfos            []*PodInfo
	CustomInfo          map[string]any
}

type DeviceInfo struct {
	ID           string         `json:"id,omitempty"`
	Index        uint           `json:"index,omitempty"`
	Count        int64          `json:"count,omitempty"`
	Devmem       int64          `json:"devmem,omitempty"`
	Devcore      int64          `json:"devcore,omitempty"`
	Type         string         `json:"type,omitempty"`
	Numa         int            `json:"numa,omitempty"`
	Mode         string         `json:"mode,omitempty"`
	MIGProfiles  []MigProfile   `json:"migProfiles,omitempty"`
	MIGTemplate  []Geometry     `json:"migtemplate,omitempty"` // Deprecated.
	Health       bool           `json:"health,omitempty"`
	DeviceVendor string         `json:"devicevendor,omitempty"`
	CustomInfo   map[string]any `json:"custominfo,omitempty"`
	// Device pair scores use a dedicated node annotation and must not inflate
	// the per-device registration payload.
	DevicePairScore DevicePairScore `json:"-"`
}

type DevicePairScores []DevicePairScore
type DevicePairScore struct {
	ID     string         `json:"uuid,omitempty"`
	Scores map[string]int `json:"score,omitempty"`
}

func (d DeviceInfo) DeepCopy() DeviceInfo {
	dup := d

	if d.MIGProfiles != nil {
		dup.MIGProfiles = make([]MigProfile, len(d.MIGProfiles))
		copy(dup.MIGProfiles, d.MIGProfiles)
		for i := range dup.MIGProfiles {
			dup.MIGProfiles[i].Placements = slices.Clone(d.MIGProfiles[i].Placements)
		}
	}
	if d.MIGTemplate != nil {
		dup.MIGTemplate = make([]Geometry, len(d.MIGTemplate))
		for i, geometry := range d.MIGTemplate {
			dup.MIGTemplate[i] = slices.Clone(geometry)
		}
	}

	if d.CustomInfo != nil {
		dup.CustomInfo = maps.Clone(d.CustomInfo)
	}

	if d.DevicePairScore.Scores != nil {
		dup.DevicePairScore.Scores = maps.Clone(d.DevicePairScore.Scores)
	}

	return dup
}

func DeepCopyDeviceInfos(devices []DeviceInfo) []DeviceInfo {
	if devices == nil {
		return nil
	}
	dup := make([]DeviceInfo, len(devices))
	for i, dev := range devices {
		dup[i] = dev.DeepCopy()
	}
	return dup
}

type NodeInfo struct {
	ID      string
	Node    *corev1.Node
	Devices map[string][]DeviceInfo
}

type ResourceNames struct {
	ResourceCountName  string
	ResourceMemoryName string
	ResourceCoreName   string
	// ExtraResourceNames are backend-managed resources that are not advertised
	// in node allocatable, such as memory percentages and priorities. The
	// scheduler must not reject a node for lacking them before device fit runs.
	// An array, as the scoring path calls GetResourceNames for every node.
	ExtraResourceNames [2]string
	// MemoryFactor is the scale GenerateResourceRequests applies to the memory
	// value read off the container spec. Recorded usage is in scaled units, so
	// the quota manager scales a ResourceQuota memory limit by the same factor
	// when it loads the quota. Backends that do not scale leave this zero.
	MemoryFactor int64
}

type ContainerDevice struct {
	// TODO current Idx cannot use, because EncodeContainerDevices method not encode this filed.
	Idx       int
	UUID      string
	Type      string
	Usedmem   int64
	Usedcores int64
	// Slots is the number of concurrent tasks this collapsed entry represents on the device.
	// Usage reconstruction adds it to DeviceUsage.Used; 0 (raw, uncollapsed entries) counts as 1.
	Slots      int64
	CustomInfo map[string]any
}

type ContainerDeviceRequest struct {
	Nums             int64
	Type             string
	Memreq           int64
	MemPercentagereq int64
	Coresreq         int64
	// TotalCoresreq preserves a NeuronCore request until the candidate node's
	// cores-per-device geometry is known. Other backends leave it zero.
	TotalCoresreq int64
}

// ScoringResourceRequests resolves a request into the memory and cores booked by Fit.
type ScoringResourceRequests interface {
	ScoringResources(dev *DeviceUsage, request ContainerDeviceRequest) (memory, cores int64)
}

// PlacedRequestReader is implemented by backends that read the annotations or
// labels of pods already on a device, to decide which pods may join it or what
// to allocate. They are part of a placed pod's request, so they must not
// change once the scheduler has placed the pod.
type PlacedRequestReader interface {
	PlacedRequestAnnotations() []string
	PlacedRequestLabels() []string
}

// CordonAware is implemented by backends that exclude cordoned devices.
type CordonAware interface {
	CordonedDevices(annotations map[string]string) map[string]struct{}
}

// PodDeviceSelector is implemented by backends whose pods can pick devices with
// annotations, such as the card type or UUID.
type PodDeviceSelector interface {
	PodAcceptsDevice(pod *corev1.Pod, dev *DeviceUsage) bool
}

// CoreMaskAccounting is implemented by backends whose Usedcores values are
// bit masks rather than additive core counts.
type CoreMaskAccounting interface {
	AccumulateCores(used, allocated int64) int64
	CountAllocatedCores(allocated int64) int64
}

// CoreCount returns how many cores a Usedcores or Totalcore value of a
// devType device stands for. Backends that implement CoreMaskAccounting store
// bit masks in these fields; the others already store counts.
func CoreCount(devType string, cores int64) int64 {
	if accounting, ok := GetDevices()[devType].(CoreMaskAccounting); ok {
		return accounting.CountAllocatedCores(cores)
	}
	return cores
}

type ContainerDevices []ContainerDevice
type ContainerDeviceRequests map[string]ContainerDeviceRequest

// type ContainerAllDevices map[string]ContainerDevices.
type PodSingleDevice []ContainerDevices
type PodDeviceRequests []ContainerDeviceRequests
type PodDevices map[string]PodSingleDevice

const (
	// OneContainerMultiDeviceSplitSymbol this is when one container use multi device, use : symbol to join device info.
	OneContainerMultiDeviceSplitSymbol = ":"

	// OnePodMultiContainerSplitSymbol this is when one pod having multi container and more than one container use device, use ; symbol to join device info.
	OnePodMultiContainerSplitSymbol = ";"
)

var (
	GPUSchedulerPolicy string
	InRequestDevices   map[string]string
	SupportDevices     map[string]string
	// PodDeviceAnnoAliases lists older annotation keys that DecodePodDevices
	// reads when the primary key is absent. Hygon uses this so a resourcePrefix
	// change still accounts pods scheduled under the previous key.
	PodDeviceAnnoAliases map[string][]string
	DevicesMap           map[string]Devices
	DevicesToHandle      []string
)

func init() {
	InRequestDevices = make(map[string]string)
	SupportDevices = make(map[string]string)
	PodDeviceAnnoAliases = make(map[string][]string)
}

// DeepCopy returns a copy of DeviceUsage. It clones the PodInfos slice but
// shares its read-only PodInfo entries, which callers must not mutate.
func (d *DeviceUsage) DeepCopy() *DeviceUsage {
	if d == nil {
		return nil
	}
	dup := &DeviceUsage{
		ID:           d.ID,
		Index:        d.Index,
		Used:         d.Used,
		Count:        d.Count,
		Usedmem:      d.Usedmem,
		Totalmem:     d.Totalmem,
		Totalcore:    d.Totalcore,
		Usedcores:    d.Usedcores,
		Mode:         d.Mode,
		Numa:         d.Numa,
		Type:         d.Type,
		DeviceVendor: d.DeviceVendor,
		Health:       d.Health,
	}

	if d.MigProfiles != nil {
		dup.MigProfiles = make([]MigProfile, len(d.MigProfiles))
		copy(dup.MigProfiles, d.MigProfiles)
		for i := range dup.MigProfiles {
			dup.MigProfiles[i].Placements = slices.Clone(d.MigProfiles[i].Placements)
		}
	}
	dup.MigAllocationsInUse = slices.Clone(d.MigAllocationsInUse)
	if d.MigTemplate != nil {
		dup.MigTemplate = make([]Geometry, len(d.MigTemplate))
		for i, geometry := range d.MigTemplate {
			dup.MigTemplate[i] = slices.Clone(geometry)
		}
	}
	dup.MigUsage = d.MigUsage.DeepCopy()

	// Copy the slice while sharing its read-only PodInfo snapshots.
	dup.PodInfos = slices.Clone(d.PodInfos)

	if d.CustomInfo != nil {
		dup.CustomInfo = make(map[string]any, len(d.CustomInfo))
		maps.Copy(dup.CustomInfo, d.CustomInfo)
	}

	return dup
}

func (m MigInUse) DeepCopy() MigInUse {
	return MigInUse{Index: m.Index, UsageList: slices.Clone(m.UsageList)}
}

func GetDevices() map[string]Devices {
	return DevicesMap
}

func DecodeNodeDevices(str string) ([]*DeviceInfo, error) {
	// An empty annotation reports an empty inventory, not a malformed one.
	// EncodeNodeDevices writes "" for a node without devices, and device
	// plugins such as the Hygon one publish "" when the node has no cards.
	if str == "" {
		return nil, nil
	}
	if !strings.Contains(str, OneContainerMultiDeviceSplitSymbol) {
		return nil, fmt.Errorf("node annotation missing device separator")
	}
	tmp := strings.Split(str, OneContainerMultiDeviceSplitSymbol)
	var retval []*DeviceInfo
	for _, val := range tmp {
		if val == "" {
			continue
		}
		if !strings.Contains(val, ",") {
			return nil, fmt.Errorf("malformed node annotation segment: %q", val)
		}
		items := strings.Split(val, ",")
		if len(items) == 7 || len(items) == 9 {
			count, err := strconv.ParseInt(items[1], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid count field: %w", err)
			}
			devmem, err := strconv.ParseInt(items[2], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid memory field: %w", err)
			}
			devcore, err := strconv.ParseInt(items[3], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid core field: %w", err)
			}
			health, err := strconv.ParseBool(items[6])
			if err != nil {
				return nil, fmt.Errorf("invalid health field: %w", err)
			}
			numa, err := strconv.Atoi(items[5])
			if err != nil {
				return nil, fmt.Errorf("invalid numa field: %w", err)
			}
			mode := "hami-core"
			index := 0
			if len(items) == 9 {
				index, err = strconv.Atoi(items[7])
				if err != nil {
					return nil, fmt.Errorf("invalid index field: %w", err)
				}
				if index < 0 {
					return nil, fmt.Errorf("index field must not be negative: %d", index)
				}
				mode = items[8]
			}
			i := DeviceInfo{
				ID:      items[0],
				Count:   count,
				Devmem:  devmem,
				Devcore: devcore,
				Type:    items[4],
				Numa:    numa,
				Health:  health,
				Mode:    mode,
				Index:   uint(index),
			}
			retval = append(retval, &i)
		} else {
			return nil, fmt.Errorf("unexpected field count %d in node annotation", len(items))
		}
	}
	return retval, nil
}

func DecodePairScores(pairScores string) (*DevicePairScores, error) {
	devicePairScores := &DevicePairScores{}
	if err := json.Unmarshal([]byte(pairScores), devicePairScores); err != nil {
		return nil, err
	}
	return devicePairScores, nil
}

func EncodeNodeDevices(dlist []*DeviceInfo) string {
	builder := strings.Builder{}
	for _, val := range dlist {
		builder.WriteString(val.ID)
		builder.WriteString(",")
		builder.WriteString(strconv.FormatInt(val.Count, 10))
		builder.WriteString(",")
		builder.WriteString(strconv.FormatInt(val.Devmem, 10))
		builder.WriteString(",")
		builder.WriteString(strconv.FormatInt(val.Devcore, 10))
		builder.WriteString(",")
		builder.WriteString(val.Type)
		builder.WriteString(",")
		builder.WriteString(strconv.Itoa(val.Numa))
		builder.WriteString(",")
		builder.WriteString(strconv.FormatBool(val.Health))
		builder.WriteString(",")
		builder.WriteString(strconv.Itoa(int(val.Index)))
		builder.WriteString(",")
		builder.WriteString(val.Mode)
		builder.WriteString(OneContainerMultiDeviceSplitSymbol)
		//tmp += val.ID + "," + strconv.FormatInt(int64(val.Count), 10) + "," + strconv.Itoa(int(val.Devmem)) + "," + strconv.Itoa(int(val.Devcore)) + "," + val.Type + "," + strconv.Itoa(val.Numa) + "," + strconv.FormatBool(val.Health) + "," + strconv.Itoa(val.Index) + OneContainerMultiDeviceSplitSymbol
	}
	tmp := builder.String()
	klog.V(5).Infof("Encoded node Devices: %s", tmp)
	return tmp
}

// MarshalNodeDevices marshals scheduler-visible device information. Arbitrary
// customInfo is deliberately excluded; MIG placement capabilities are part of
// the scheduling contract and must be preserved.
func MarshalNodeDevices(dlist []*DeviceInfo) string {
	devAnnos := []*DeviceInfo{}
	for _, val := range dlist {
		devAnnos = append(devAnnos, &DeviceInfo{
			ID:          val.ID,
			Count:       val.Count,
			Devmem:      val.Devmem,
			Devcore:     val.Devcore,
			Type:        val.Type,
			Numa:        val.Numa,
			Health:      val.Health,
			Index:       val.Index,
			Mode:        val.Mode,
			MIGProfiles: val.MIGProfiles,
		})
	}
	data, err := json.Marshal(devAnnos)
	if err != nil {
		return ""
	}
	return string(data)
}

// UnMarshalNodeDevices decodes a node registration annotation. JSON null
// entries are dropped, so callers never get a nil *DeviceInfo.
func UnMarshalNodeDevices(str string) ([]*DeviceInfo, error) {
	var dlist []*DeviceInfo
	if err := json.Unmarshal([]byte(str), &dlist); err != nil {
		return dlist, err
	}
	return slices.DeleteFunc(dlist, func(d *DeviceInfo) bool { return d == nil }), nil
}

func EncodeContainerDevices(cd ContainerDevices) string {
	var builder strings.Builder
	for _, val := range cd {
		// Slots is appended as an optional 5th field only when it exceeds 1, so
		// single-slot allocations keep the historical 4-field encoding.
		if val.Slots > 1 {
			fmt.Fprintf(&builder, "%s,%s,%d,%d,%d%s", val.UUID, val.Type, val.Usedmem, val.Usedcores, val.Slots, OneContainerMultiDeviceSplitSymbol)
			continue
		}
		fmt.Fprintf(&builder, "%s,%s,%d,%d%s", val.UUID, val.Type, val.Usedmem, val.Usedcores, OneContainerMultiDeviceSplitSymbol)
	}
	tmp := builder.String()
	klog.Infof("Encoded container Devices: %s", tmp)
	return tmp
}

func EncodePodSingleDevice(pd PodSingleDevice) string {
	res := ""
	for _, ctrdevs := range pd {
		res = res + EncodeContainerDevices(ctrdevs)
		res = res + OnePodMultiContainerSplitSymbol
	}
	klog.Infof("Encoded pod single devices %s", res)
	return res
}

func EncodePodDevices(checklist map[string]string, pd PodDevices) map[string]string {
	res := map[string]string{}
	for devType, cd := range pd {
		klog.Infoln("devtype=", devType)
		res[checklist[devType]] = EncodePodSingleDevice(cd)
	}
	klog.Infof("Encoded pod Devices %s\n", res)
	return res
}

func DecodeContainerDevices(str string) (ContainerDevices, error) {
	if len(str) == 0 {
		return ContainerDevices{}, nil
	}
	cd := strings.Split(str, OneContainerMultiDeviceSplitSymbol)
	contdev := ContainerDevices{}
	klog.V(5).Infof("Start to decode container device %s", str)
	for _, val := range cd {
		if val == "" {
			continue
		}
		if !strings.Contains(val, ",") {
			return nil, fmt.Errorf("malformed container device annotation segment: %q", val)
		}
		tmpstr := strings.Split(val, ",")
		if len(tmpstr) < 4 {
			return nil, fmt.Errorf("pod annotation format error, missing fields, do not use nodeName in task spec")
		}
		if tmpstr[0] == "" {
			return nil, fmt.Errorf("pod annotation format error, missing device UUID")
		}
		if tmpstr[1] == "" {
			return nil, fmt.Errorf("pod annotation format error, missing device type")
		}
		devmem, err := strconv.ParseInt(tmpstr[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid memory field: %w", err)
		}
		if devmem < 0 {
			return nil, fmt.Errorf("memory field must not be negative: %d", devmem)
		}
		devcores, err := strconv.ParseInt(tmpstr[3], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid core field: %w", err)
		}
		if devcores < 0 {
			return nil, fmt.Errorf("core field must not be negative: %d", devcores)
		}
		tmpdev := ContainerDevice{
			UUID:      tmpstr[0],
			Type:      tmpstr[1],
			Usedmem:   devmem,
			Usedcores: devcores,
		}
		// The 5th field is optional. An unusable value is ignored rather than
		// rejected: dropping the whole annotation undercounts far more than one slot.
		if len(tmpstr) >= 5 {
			if devslots, err := strconv.ParseInt(tmpstr[4], 10, 64); err == nil && devslots >= 0 {
				tmpdev.Slots = devslots
			} else {
				klog.V(5).Infof("ignoring unusable slots field %q in segment %q", tmpstr[4], val)
			}
		}
		contdev = append(contdev, tmpdev)
	}
	klog.V(5).Infof("Finished decoding container devices. Total devices: %d", len(contdev))
	return contdev, nil
}

func DecodePodDevices(checklist map[string]string, annos map[string]string) (PodDevices, error) {
	klog.V(5).Infof("checklist is [%+v], annos is [%+v]", checklist, annos)
	if len(annos) == 0 {
		return PodDevices{}, nil
	}
	pd := make(PodDevices)
	for devID, devs := range checklist {
		str, ok := annos[devs]
		if !ok {
			for _, alias := range PodDeviceAnnoAliases[devs] {
				if alias == devs {
					continue
				}
				if alt, found := annos[alias]; found {
					str = alt
					ok = true
					break
				}
			}
		}
		if !ok {
			continue
		}
		pd[devID] = make(PodSingleDevice, 0)
		for s := range strings.SplitSeq(str, OnePodMultiContainerSplitSymbol) {
			cd, err := DecodeContainerDevices(s)
			if err != nil {
				return PodDevices{}, err
			}
			// IMPORTANT: Do NOT skip empty ContainerDevices!
			// We must preserve the index mapping between annotation entries and pod containers.
			// The annotation format is: "dev1:;dev2:;;dev3:;" where ; separates containers
			// If we skip empty entries, the index mapping will be broken for multi-container pods
			// (especially pods with init containers where some containers don't use devices)
			pd[devID] = append(pd[devID], cd)
		}
	}
	klog.V(5).InfoS("Decoded pod annos", "poddevices", pd)
	return pd, nil
}

func GetDevicesUUIDList(infos []*DeviceInfo) []string {
	uuids := make([]string, 0)
	for _, info := range infos {
		uuids = append(uuids, info.ID)
	}
	return uuids
}

var registeredDevices = struct {
	sync.Mutex
	seen map[string]string
}{seen: map[string]string{}}

func registeredDevicesKey(devType, nodeName string) string {
	return devType + "/" + nodeName
}

func registerAnnoChanged(devType, nodeName, registerAnno string) bool {
	key := registeredDevicesKey(devType, nodeName)
	registeredDevices.Lock()
	defer registeredDevices.Unlock()
	if previous, ok := registeredDevices.seen[key]; ok && previous == registerAnno {
		return false
	}
	registeredDevices.seen[key] = registerAnno
	return true
}

func ForgetRegisteredDevices(devType, nodeName string) {
	key := registeredDevicesKey(devType, nodeName)
	registeredDevices.Lock()
	defer registeredDevices.Unlock()
	delete(registeredDevices.seen, key)
}

func RemoveObsoleteHandshake(devType string, node *corev1.Node) {
	annoKey, ok := util.HandshakeAnnos[devType]
	if !ok {
		return
	}
	if _, present := node.Annotations[annoKey]; !present {
		return
	}
	klog.V(5).InfoS("Removing obsolete handshake annotation", "nodeName", node.Name, "annotationKey", annoKey)
	if err := util.RemoveNodeAnnotation(node, annoKey); err != nil {
		klog.ErrorS(err, "Failed to remove obsolete handshake annotation", "nodeName", node.Name, "annotationKey", annoKey)
	}
}

func CheckHealth(devType string, resourceCountName string, node *corev1.Node, registerAnno string) (bool, bool) {
	RemoveObsoleteHandshake(devType, node)
	if resourceCountName == "" {
		return true, true
	}
	qty := node.Status.Allocatable[corev1.ResourceName(resourceCountName)]
	if qty.Value() <= 0 {
		klog.V(5).InfoS("Device absent from node Allocatable", "nodeName", node.Name, "resource", resourceCountName)
		ForgetRegisteredDevices(devType, node.Name)
		return false, false
	}
	return true, registerAnnoChanged(devType, node.Name, registerAnno)
}

// AllocatableHealth reports whether a node should stay in the scheduler cache,
// and whether its device list should be read again.
func AllocatableHealth(devType, nodeName string, allocatable, cardCount int64, anno string) (bool, bool) {
	if allocatable <= 0 {
		ForgetRegisteredDevices(devType, nodeName)
		return false, false
	}
	observed := strconv.FormatInt(cardCount, 10) + "\n" + anno
	return true, registerAnnoChanged(devType, nodeName, observed)
}

// ErrInvalidDeviceRequest is returned by GenerateResourceRequests when a
// container declares this vendor's resources but the values cannot form a
// valid request. Callers must treat it as a hard failure: dropping the entry
// would make the pod look device-less and let it schedule with no device.
type ErrInvalidDeviceRequest struct {
	Container string
	Device    string
	Reason    string
}

func (e *ErrInvalidDeviceRequest) Error() string {
	return fmt.Sprintf("invalid %s request for container %q: %s", e.Device, e.Container, e.Reason)
}

// Resourcereqs collects the device requests of every container. A container
// whose request is invalid aborts the collection with the backend's error, so
// the scheduler rejects the pod instead of scheduling it with no device.
func Resourcereqs(pod *corev1.Pod) (counts PodDeviceRequests, err error) {
	// Total containers = init containers + regular containers
	totalContainers := len(pod.Spec.InitContainers) + len(pod.Spec.Containers)
	counts = make(PodDeviceRequests, totalContainers)
	klog.V(4).InfoS("Processing resource requirements",
		"pod", klog.KObj(pod),
		"initContainerCount", len(pod.Spec.InitContainers),
		"containerCount", len(pod.Spec.Containers),
		"totalContainers", totalContainers)
	//Count Nvidia GPU
	cnt := int64(0)

	// Process init containers first (indices 0 to len(InitContainers)-1)
	for i := range pod.Spec.InitContainers {
		devices := GetDevices()
		counts[i] = make(ContainerDeviceRequests)
		klog.V(5).InfoS("Processing init container resources",
			"pod", klog.KObj(pod),
			"containerIndex", i,
			"containerName", pod.Spec.InitContainers[i].Name)
		for idx, val := range devices {
			request, reqErr := val.GenerateResourceRequests(&pod.Spec.InitContainers[i])
			if reqErr != nil {
				return nil, reqErr
			}
			if request.Nums > 0 {
				cnt += request.Nums
				counts[i][idx] = request
			}
		}
	}

	// Process regular containers (indices len(InitContainers) to totalContainers-1)
	initContainerOffset := len(pod.Spec.InitContainers)
	for i := range pod.Spec.Containers {
		devices := GetDevices()
		counts[initContainerOffset+i] = make(ContainerDeviceRequests)
		klog.V(5).InfoS("Processing container resources",
			"pod", klog.KObj(pod),
			"containerIndex", initContainerOffset+i,
			"containerName", pod.Spec.Containers[i].Name)
		for idx, val := range devices {
			request, reqErr := val.GenerateResourceRequests(&pod.Spec.Containers[i])
			if reqErr != nil {
				return nil, reqErr
			}
			if request.Nums > 0 {
				cnt += request.Nums
				counts[initContainerOffset+i][idx] = request
			}
		}
	}
	if cnt == 0 {
		klog.V(4).InfoS("No device requests found", "pod", klog.KObj(pod))
	} else {
		klog.V(4).InfoS("Resource requirements collected", "pod", klog.KObj(pod), "requests", counts)
	}
	return counts, nil
}

func CheckUUID(annos map[string]string, id, useKey, noUseKey, deviceType string) bool {
	match := func(list string) bool {
		return slices.ContainsFunc(strings.Split(list, ","), func(u string) bool {
			return strings.TrimSpace(u) == id
		})
	}
	// An empty value means "no constraint" rather than "match nothing".
	if userUUID, ok := annos[useKey]; ok && strings.TrimSpace(userUUID) != "" {
		klog.V(5).Infof("check uuid for %s user uuid [%s], device id is %s", deviceType, userUUID, id)
		if !match(userUUID) {
			return false
		}
	}
	if noUserUUID, ok := annos[noUseKey]; ok && strings.TrimSpace(noUserUUID) != "" {
		klog.V(5).Infof("check uuid for %s not user uuid [%s], device id is %s", deviceType, noUserUUID, id)
		if match(noUserUUID) {
			return false
		}
	}
	return true
}

// CheckType reports whether a device model is allowed by the use/noUse type
// constraints in annos. It mirrors CheckUUID but matches the card model as a
// case-insensitive substring instead of an exact device id. An empty value
// means "no constraint" rather than "match nothing".
func CheckType(annos map[string]string, cardType, useKey, noUseKey string) bool {
	cardType = strings.ToUpper(cardType)
	match := func(list string) bool {
		return slices.ContainsFunc(strings.Split(list, ","), func(t string) bool {
			t = strings.TrimSpace(t)
			return t != "" && strings.Contains(cardType, strings.ToUpper(t))
		})
	}
	if inuse, ok := annos[useKey]; ok && strings.TrimSpace(inuse) != "" {
		if !match(inuse) {
			return false
		}
	}
	if noUse, ok := annos[noUseKey]; ok && strings.TrimSpace(noUse) != "" {
		if match(noUse) {
			return false
		}
	}
	return true
}

// PodRequiresDevice returns true if any container (init container or regular container)
// in the pod requests resources from the specified device generator. An invalid
// request still counts as requiring the device: the pod is not device-less and
// must be rejected rather than silently passed through.
func PodRequiresDevice(dev Devices, p *corev1.Pod) bool {
	if p == nil || dev == nil {
		return false
	}
	for i := range p.Spec.InitContainers {
		req, err := dev.GenerateResourceRequests(&p.Spec.InitContainers[i])
		if err != nil || req.Nums > 0 {
			return true
		}
	}
	for i := range p.Spec.Containers {
		req, err := dev.GenerateResourceRequests(&p.Spec.Containers[i])
		if err != nil || req.Nums > 0 {
			return true
		}
	}
	return false
}
