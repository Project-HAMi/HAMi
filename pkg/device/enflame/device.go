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

package enflame

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/util"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

type EnflameDevices struct{}

const (
	EnflameVGCUDevice     = "Enflame"
	EnflameVGCUCommonWord = "Enflame"
	// EnflameUseUUID annotation specifies a comma-separated list of Enflame UUIDs to use.
	EnflameUseUUID = "enflame.com/use-gpuuuid"
	// EnflameNoUseUUID annotation specifies a comma-separated list of Enflame UUIDs to exclude.
	EnflameNoUseUUID   = "enflame.com/nouse-gpuuuid"
	PodRequestGCUSize  = "enflame.com/gcu-request-size"
	PodAssignedGCUID   = "enflame.com/gcu-assigned-id"
	PodHasAssignedGCU  = "enflame.com/gcu-assigned"
	PodAssignedGCUIdx  = "enflame.com/gcu-assigned-index"
	PodAssignedGCUMin  = "enflame.com/gcu-assigned-minor"
	PodAssignedGCUTime = "enflame.com/gcu-assigned-time"
	AssignedContainers = "assigned-containers"
	GCUDrsCapacity     = "enflame.com/gcu-drs-capacity"

	SharedResourceName = "enflame.com/shared-gcu"
	CountNoSharedName  = "enflame.com/gcu-count"

	enflameRequestModeDirect  int64 = 0
	enflameRequestModeBySpec  int64 = -1
	enflameUnknownCoreRequest int64 = 0
)

type drsCapacitySpec struct {
	Devices  []drsDeviceSpec   `json:"devices"`
	Profiles map[string]string `json:"profiles"`
}

type drsDeviceSpec struct {
	Index    string `json:"index"`
	Minor    string `json:"minor"`
	Capacity any    `json:"capacity"`
}

type assignedContainerInfo struct {
	Allocated    bool   `json:"allocated"`
	Request      int64  `json:"request"`
	ProfileID    string `json:"profileID,omitempty"`
	ProfileName  string `json:"profileName,omitempty"`
	InstanceID   string `json:"instanceID,omitempty"`
	InstanceUUID string `json:"instanceUUID,omitempty"`
}

func InitEnflameDevice(config EnflameConfig) *EnflameDevices {
	EnflameResourceNameDRSGCU = config.ResourceNameDRSGCU
	if EnflameResourceNameDRSGCU == "" {
		EnflameResourceNameDRSGCU = config.ResourceNameVGCU
	}
	if EnflameResourceNameDRSGCU == "" {
		EnflameResourceNameDRSGCU = "enflame.com/drs-gcu"
	}
	EnflameResourceNameGCUMemory = config.ResourceNameMemory
	if EnflameResourceNameGCUMemory == "" {
		EnflameResourceNameGCUMemory = "enflame.com/gcu-memory"
	}
	EnflameResourceNameGCUCore = config.ResourceNameCore
	if EnflameResourceNameGCUCore == "" {
		EnflameResourceNameGCUCore = "enflame.com/gcu-core"
	}
	EnflameResourceNameVGCU = config.ResourceNameVGCU
	EnflameResourceNameVGCUPercentage = config.ResourceNameVGCUPercentage
	_, ok := device.SupportDevices[EnflameVGCUDevice]
	if !ok {
		device.SupportDevices[EnflameVGCUDevice] = "hami.io/enflame-vgpu-devices-allocated"
	}
	return &EnflameDevices{}
}

func (dev *EnflameDevices) CommonWord() string {
	return EnflameVGCUCommonWord
}

func (dev *EnflameDevices) MutateAdmission(ctr *corev1.Container, p *corev1.Pod) (bool, error) {
	resourceCount := corev1.ResourceName(EnflameResourceNameDRSGCU)
	count, ok := ctr.Resources.Limits[resourceCount]
	if !ok {
		count, ok = ctr.Resources.Requests[resourceCount]
	}
	if ctr.Resources.Limits == nil {
		ctr.Resources.Limits = corev1.ResourceList{}
	}
	if ctr.Resources.Requests == nil {
		ctr.Resources.Requests = corev1.ResourceList{}
	}

	// Direct DRS API: enflame.com/drs-gcu
	// An explicit zero count asks for no DRS slice. GenerateResourceRequests
	// then falls through to the memory/core path, so admission does the same
	// instead of denying every pod that templates its count down to 0. A zero
	// count alone still routes the pod here, like the other backends.
	zeroDRS := ok && count.Sign() == 0
	if zeroDRS {
		ok = false
	}
	if ok {
		if count.Value() <= 0 {
			return false, fmt.Errorf("%s must be greater than 0", EnflameResourceNameDRSGCU)
		}
		if isInitContainer(ctr, p) {
			return true, initContainerSliceError(ctr)
		}
		if _, exists := ctr.Resources.Limits[resourceCount]; !exists {
			ctr.Resources.Limits[resourceCount] = count
		}
		if _, exists := ctr.Resources.Requests[resourceCount]; !exists {
			ctr.Resources.Requests[resourceCount] = count
		}
		return true, nil
	}

	// Unified API: request by memory/core, then convert profile in Fit().
	memReq, hasMem := getContainerResourceRequest(ctr, corev1.ResourceName(EnflameResourceNameGCUMemory))
	coreReq, hasCore := getContainerResourceRequest(ctr, corev1.ResourceName(EnflameResourceNameGCUCore))
	if !hasMem && !hasCore {
		return zeroDRS, nil
	}
	if hasMem && memReq <= 0 {
		return false, fmt.Errorf("%s must be greater than 0", EnflameResourceNameGCUMemory)
	}
	if hasCore && (coreReq < 0 || coreReq > 100) {
		return false, fmt.Errorf("%s must be in range [0,100]", EnflameResourceNameGCUCore)
	}
	if isInitContainer(ctr, p) {
		return true, initContainerSliceError(ctr)
	}
	if hasMem {
		memQty := ctr.Resources.Limits[corev1.ResourceName(EnflameResourceNameGCUMemory)]
		if memQty.IsZero() {
			memQty = ctr.Resources.Requests[corev1.ResourceName(EnflameResourceNameGCUMemory)]
		}
		if _, exists := ctr.Resources.Limits[corev1.ResourceName(EnflameResourceNameGCUMemory)]; !exists {
			ctr.Resources.Limits[corev1.ResourceName(EnflameResourceNameGCUMemory)] = memQty
		}
		if _, exists := ctr.Resources.Requests[corev1.ResourceName(EnflameResourceNameGCUMemory)]; !exists {
			ctr.Resources.Requests[corev1.ResourceName(EnflameResourceNameGCUMemory)] = memQty
		}
	}
	if hasCore {
		coreQty := ctr.Resources.Limits[corev1.ResourceName(EnflameResourceNameGCUCore)]
		if coreQty.IsZero() {
			coreQty = ctr.Resources.Requests[corev1.ResourceName(EnflameResourceNameGCUCore)]
		}
		if _, exists := ctr.Resources.Limits[corev1.ResourceName(EnflameResourceNameGCUCore)]; !exists {
			ctr.Resources.Limits[corev1.ResourceName(EnflameResourceNameGCUCore)] = coreQty
		}
		if _, exists := ctr.Resources.Requests[corev1.ResourceName(EnflameResourceNameGCUCore)]; !exists {
			ctr.Resources.Requests[corev1.ResourceName(EnflameResourceNameGCUCore)] = coreQty
		}
	}
	return true, nil
}

// isInitContainer reports whether ctr is one of p's init containers. Container
// names are unique across a pod.
func isInitContainer(ctr *corev1.Container, p *corev1.Pod) bool {
	if p == nil {
		return false
	}
	for i := range p.Spec.InitContainers {
		if p.Spec.InitContainers[i].Name == ctr.Name {
			return true
		}
	}
	return false
}

// initContainerSliceError explains why an init container cannot have a slice.
// The Enflame device plugin looks for the container an Allocate call is for,
// and its slice, among the regular containers only, so the slice of an init
// container is never served and the pod fails on its node.
func initContainerSliceError(ctr *corev1.Container) error {
	return fmt.Errorf("init container %q cannot request an Enflame vGCU slice: the Enflame device plugin only serves regular containers", ctr.Name)
}

func (dev *EnflameDevices) GetNodeDevices(n corev1.Node) ([]*device.DeviceInfo, error) {
	capacityRaw, ok := n.Annotations[GCUDrsCapacity]
	if !ok {
		return []*device.DeviceInfo{}, fmt.Errorf("annotation not found %s", GCUDrsCapacity)
	}
	spec := drsCapacitySpec{}
	if err := json.Unmarshal([]byte(capacityRaw), &spec); err != nil {
		return []*device.DeviceInfo{}, fmt.Errorf("failed to parse %s: %w", GCUDrsCapacity, err)
	}
	maxSlice := int64(0)
	maxMemGB := int64(0)
	for profileName := range spec.Profiles {
		slice, memGB := parseProfile(profileName)
		if slice > maxSlice {
			maxSlice = slice
		}
		if memGB > maxMemGB {
			maxMemGB = memGB
		}
	}
	// No cards is a valid report: it lets the scheduler drop the cached ones.
	// A plugin with no cards may leave the profiles out, but profiles it does
	// send must still be valid.
	if len(spec.Devices) == 0 && (len(spec.Profiles) == 0 || maxSlice > 0) {
		return []*device.DeviceInfo{}, nil
	}
	if maxSlice <= 0 {
		return []*device.DeviceInfo{}, fmt.Errorf("no valid drs profiles found on node %s", n.Name)
	}
	if maxMemGB <= 0 {
		maxMemGB = maxSlice
	}
	if maxMemGB > math.MaxInt64/1024 {
		return []*device.DeviceInfo{}, fmt.Errorf("drs profile memory %d GiB overflows int64 on node %s", maxMemGB, n.Name)
	}
	nodedevices := make([]*device.DeviceInfo, 0, len(spec.Devices))
	for idx, d := range spec.Devices {
		devIndex, err := strconv.Atoi(d.Index)
		if err != nil {
			devIndex = idx
		}
		capacity, err := parseDRSCapacity(d.Capacity)
		if err != nil || capacity <= 0 {
			return []*device.DeviceInfo{}, fmt.Errorf("invalid drs capacity on node %s", n.Name)
		}
		minor := strings.TrimSpace(d.Minor)
		if minor == "" {
			minor = strconv.Itoa(devIndex)
		}
		profiles := map[string]string{}
		maps.Copy(profiles, spec.Profiles)
		nodedevices = append(nodedevices, &device.DeviceInfo{
			Index:        uint(devIndex),
			ID:           fmt.Sprintf("%s-enflame-drs-%d", n.Name, devIndex),
			Count:        capacity,
			Devmem:       maxMemGB * 1024,
			Devcore:      100,
			Type:         EnflameVGCUDevice,
			Numa:         0,
			Health:       true,
			DeviceVendor: EnflameVGCUCommonWord,
			CustomInfo: map[string]any{
				"minor":    minor,
				"index":    strconv.Itoa(devIndex),
				"profiles": profiles,
				"maxSlice": maxSlice,
			},
		})
	}
	return nodedevices, nil
}

func (dev *EnflameDevices) PatchAnnotations(pod *corev1.Pod, annoinput *map[string]string, pd device.PodDevices) map[string]string {
	devlist, ok := pd[EnflameVGCUDevice]
	if ok && len(devlist) > 0 {
		(*annoinput)[device.SupportDevices[EnflameVGCUDevice]] = device.EncodePodSingleDevice(devlist)
		(*annoinput)[PodHasAssignedGCU] = "false"
		(*annoinput)[PodAssignedGCUTime] = strconv.FormatInt(time.Now().UnixNano(), 10)

		assigned := map[string]assignedContainerInfo{}
		for ctridx, ctrDevices := range devlist {
			if len(ctrDevices) == 0 {
				continue
			}
			chosen := ctrDevices[0]
			slice := sliceCount(&chosen)
			ctrName := containerNameByIndex(pod, ctridx)
			profileName := readCustomInfoString(chosen.CustomInfo, "profileName")
			profileID := readCustomInfoString(chosen.CustomInfo, "profileID")
			assigned[ctrName] = assignedContainerInfo{
				Allocated:   false,
				Request:     slice,
				ProfileID:   profileID,
				ProfileName: profileName,
			}

			if _, exists := (*annoinput)[PodAssignedGCUIdx]; !exists {
				if index := readCustomInfoString(chosen.CustomInfo, "index"); index != "" {
					(*annoinput)[PodAssignedGCUIdx] = index
					(*annoinput)[PodAssignedGCUID] = index
				}
			}
			if _, exists := (*annoinput)[PodAssignedGCUMin]; !exists {
				if minor := readCustomInfoString(chosen.CustomInfo, "minor"); minor != "" {
					(*annoinput)[PodAssignedGCUMin] = minor
				}
			}
			if _, exists := (*annoinput)[PodRequestGCUSize]; !exists && slice > 0 {
				(*annoinput)[PodRequestGCUSize] = strconv.FormatInt(slice, 10)
			}
		}
		if len(assigned) > 0 {
			if payload, err := json.Marshal(assigned); err != nil {
				klog.ErrorS(err, "failed to marshal assigned containers", "pod", klog.KObj(pod))
			} else {
				(*annoinput)[AssignedContainers] = string(payload)
			}
		}
	}
	return *annoinput
}

func (dev *EnflameDevices) LockNode(n *corev1.Node, p *corev1.Pod) error {
	return nil
}

func (dev *EnflameDevices) ReleaseNodeLock(n *corev1.Node, p *corev1.Pod) error {
	return nil
}

func (dev *EnflameDevices) NodeCleanUp(nn string) error {
	return nil
}

func (dev *EnflameDevices) checkType(annos map[string]string, d device.DeviceUsage, n device.ContainerDeviceRequest) (bool, bool, bool) {
	if strings.Compare(n.Type, EnflameVGCUDevice) == 0 {
		return true, true, false
	}
	return false, false, false
}

func (dev *EnflameDevices) CheckHealth(devType string, n *corev1.Node) (bool, bool) {
	if n == nil {
		return false, false
	}
	// DRS nodes advertise memory and core, not a card-count resource.
	// Either one staying allocatable means the plugin is still publishing.
	memQty := n.Status.Allocatable[corev1.ResourceName(EnflameResourceNameGCUMemory)]
	coreQty := n.Status.Allocatable[corev1.ResourceName(EnflameResourceNameGCUCore)]
	mem := memQty.Value()
	core := coreQty.Value()
	signal := int64(0)
	if mem > 0 || core > 0 {
		signal = 1
	}
	anno := ""
	if n.Annotations != nil {
		anno = n.Annotations[GCUDrsCapacity]
	}
	return device.AllocatableHealth(devType, n.Name, signal, drsAnnotationDevices(anno), anno)
}

// drsAnnotationDevices is the card count carried by the DRS capacity annotation.
// An unparsable annotation counts as zero cards; the raw text is still compared
// separately, so a later correction is read again.
func drsAnnotationDevices(raw string) int64 {
	if strings.TrimSpace(raw) == "" {
		return 0
	}
	spec := drsCapacitySpec{}
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		return 0
	}
	return int64(len(spec.Devices))
}

func (dev *EnflameDevices) GenerateResourceRequests(ctr *corev1.Container) (device.ContainerDeviceRequest, error) {
	klog.Info("Start to count enflame devices for container ", ctr.Name)
	resourceCount := corev1.ResourceName(EnflameResourceNameDRSGCU)
	v, ok := ctr.Resources.Limits[resourceCount]
	if !ok {
		v, ok = ctr.Resources.Requests[resourceCount]
	}
	if ok {
		n, isInt := v.AsInt64()
		if !isInt {
			// A quantity the apiserver accepts as an integer can still be too
			// large for int64 (1Ei, 1e19). Falling through to the memory/core
			// path would report the container as device-less, which is the
			// fail-open this change exists to remove.
			klog.ErrorS(nil, "enflame drs request is not a plain integer", "container", ctr.Name, "request", v.String())
			return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "enflame", Reason: fmt.Sprintf("drs request %s is not a plain integer", v.String())}
		}
		if n < 0 {
			klog.ErrorS(nil, "enflame drs request is out of range", "container", ctr.Name, "request", n)
			return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "enflame", Reason: fmt.Sprintf("drs request %d is out of range", n)}
		}
		if n > 0 {
			klog.Info("Found enflame devices")
			return device.ContainerDeviceRequest{
				Nums:             1,
				Type:             EnflameVGCUDevice,
				Memreq:           n,
				MemPercentagereq: enflameRequestModeDirect,
				Coresreq:         enflameUnknownCoreRequest,
			}, nil
		}
	}
	memReq, hasMem := getContainerResourceRequest(ctr, corev1.ResourceName(EnflameResourceNameGCUMemory))
	coreReq, hasCore := getContainerResourceRequest(ctr, corev1.ResourceName(EnflameResourceNameGCUCore))
	if !hasMem && !hasCore {
		return device.ContainerDeviceRequest{}, nil
	}
	if hasMem && memReq <= 0 {
		memQty, ok := ctr.Resources.Limits[corev1.ResourceName(EnflameResourceNameGCUMemory)]
		if !ok {
			memQty = ctr.Resources.Requests[corev1.ResourceName(EnflameResourceNameGCUMemory)]
		}
		klog.ErrorS(nil, "gcu memory request is out of range", "container", ctr.Name, "request", memQty.String())
		return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "enflame", Reason: fmt.Sprintf("gcu memory request %s is out of range", memQty.String())}
	}
	if hasCore && (coreReq < 0 || coreReq > 100) {
		klog.ErrorS(nil, "gcu core request is out of range (must be 0-100)", "container", ctr.Name, "request", coreReq)
		return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "enflame", Reason: fmt.Sprintf("gcu core request %d is out of range (must be 0-100)", coreReq)}
	}
	klog.Info("Found enflame memory/core based request")
	return device.ContainerDeviceRequest{
		Nums:             1,
		Type:             EnflameVGCUDevice,
		Memreq:           memReq,
		MemPercentagereq: enflameRequestModeBySpec,
		Coresreq:         coreReq,
	}, nil
}

func validDRSProfile(profile drsProfileCandidate) bool {
	return profile.Size > 0 && profile.CorePercent >= 0 && profile.MemoryGB > 0 && profile.MemoryGB <= math.MaxInt64/1024
}

// ScoringResources returns the memory and core percentage Enflame Fit books on dev.
func (enf *EnflameDevices) ScoringResources(dev *device.DeviceUsage, request device.ContainerDeviceRequest) (int64, int64) {
	if dev == nil {
		return 0, 0
	}
	profile, ok := enf.selectProfileByRequest([]*device.DeviceUsage{dev}, request)
	if !ok || !validDRSProfile(profile) {
		return 0, 0
	}
	return profile.MemoryGB * 1024, profile.CorePercent
}

func (dev *EnflameDevices) ScoreNode(node *corev1.Node, podDevices device.PodSingleDevice, previous []*device.DeviceUsage, policy string) float32 {
	return 0
}

// sliceCount returns the DRS slices an entry occupies. Slots is authoritative;
// CustomInfo is the fallback for entries built before Fit recorded Slots.
func sliceCount(ctr *device.ContainerDevice) int64 {
	if ctr == nil {
		return 1
	}
	slice := ctr.Slots
	if slice <= 0 {
		slice = readCustomInfoInt(ctr.CustomInfo, "drsSlice")
	}
	if slice <= 0 {
		return 1
	}
	return slice
}

func (dev *EnflameDevices) AddResourceUsage(pod *corev1.Pod, n *device.DeviceUsage, ctr *device.ContainerDevice) error {
	slices := sliceCount(ctr)
	if n.Used > math.MaxInt64-slices {
		return fmt.Errorf("enflame slice usage overflows int64")
	}
	n.Used += slices
	if ctr.Usedcores < 0 || n.Usedcores > math.MaxInt64-ctr.Usedcores {
		return fmt.Errorf("enflame core usage overflows int64")
	}
	n.Usedcores += ctr.Usedcores
	if ctr.Usedmem < 0 || n.Usedmem > math.MaxInt64-ctr.Usedmem {
		return fmt.Errorf("enflame memory usage overflows int64")
	}
	n.Usedmem += ctr.Usedmem
	return nil
}

func (enf *EnflameDevices) Fit(devices []*device.DeviceUsage, request device.ContainerDeviceRequest, pod *corev1.Pod, nodeInfo *device.NodeInfo, allocated *device.PodDevices) (bool, map[string]device.ContainerDevices, string) {
	k := request
	originReq := k.Nums
	klog.InfoS("Allocating device for container request", "pod", klog.KObj(pod), "card request", k)
	tmpDevs := make(map[string]device.ContainerDevices)
	reason := make(map[string]int)
	if k.Coresreq > 100 || k.Coresreq < 0 {
		klog.ErrorS(nil, "core limit out of range (must be 0-100)", "pod", klog.KObj(pod), "coresreq", k.Coresreq)
		return false, tmpDevs, "core limit out of range"
	}
	isMutex := util.PolicyContains(util.GetGPUSchedulerPolicyByPod(device.GPUSchedulerPolicy, pod), util.GPUSchedulerPolicyMutex)
	// Size and core percent must stay non-negative and MemoryGB*1024 must fit
	// int64 so later room comparisons cannot wrap.
	profile, profileMatch := enf.selectProfileByRequest(devices, k)
	if !profileMatch || !validDRSProfile(profile) {
		reason[common.ModeNotFit]++
		return false, tmpDevs, common.GenReason(reason, len(devices))
	}
	profileMemoryMiB := profile.MemoryGB * 1024
	profileCorePercent := profile.CorePercent
	profileSlices := profile.Size
	// The device plugin creates the DRS slice of every container of the pod
	// on the one card PatchAnnotations writes to gcu-assigned-index. A later
	// container has to go on the card an earlier one holds, and the first one
	// has to pick a card with room for the whole pod.
	podCard, pinned := enf.podDRSCard(allocated)
	needSlices, needMemoryMiB, needCorePercent := profileSlices, profileMemoryMiB, profileCorePercent
	if !pinned {
		if podSlices, memoryMiB, corePercent, ok := enf.podDRSDemand(devices, pod); ok {
			needSlices = max(needSlices, podSlices)
			needMemoryMiB = max(needMemoryMiB, memoryMiB)
			needCorePercent = max(needCorePercent, corePercent)
		}
	}

	for i, v := range slices.Backward(devices) {
		dev := v
		klog.V(4).InfoS("scoring pod", "pod", klog.KObj(pod), "device", dev.ID, "Memreq", k.Memreq, "MemPercentagereq", k.MemPercentagereq, "Coresreq", k.Coresreq, "Nums", k.Nums, "device index", i)
		if !dev.Health {
			reason[common.CardNotHealth]++
			klog.V(5).InfoS(common.CardNotHealth, "pod", klog.KObj(pod), "device", dev.ID, "health", dev.Health)
			continue
		}
		_, found, _ := enf.checkType(pod.GetAnnotations(), *dev, k)
		if !found {
			reason[common.CardTypeMismatch]++
			klog.V(5).InfoS(common.CardTypeMismatch, "pod", klog.KObj(pod), "device", dev.ID, dev.Type, k.Type)
			continue
		}
		if !device.CheckUUID(pod.GetAnnotations(), dev.ID, EnflameUseUUID, EnflameNoUseUUID, enf.CommonWord()) {
			reason[common.CardUUIDMismatch]++
			klog.V(5).InfoS(common.CardUUIDMismatch, "pod", klog.KObj(pod), "device", dev.ID, "current device info is:", *dev)
			continue
		}
		if pinned && dev.ID != podCard {
			reason[common.CardNotFoundCustomFilterRule]++
			klog.V(5).InfoS("enflame drs card is not the one the pod holds", "pod", klog.KObj(pod), "device", dev.ID, "pod card", podCard)
			continue
		}

		// The whole profile has to fit: a 3 slice profile needs 3 free slices,
		// not just one.
		if dev.Count-dev.Used < needSlices {
			reason[common.CardTimeSlicingExhausted]++
			klog.V(5).InfoS(common.CardTimeSlicingExhausted, "pod", klog.KObj(pod), "device", dev.ID, "count", dev.Count, "used", dev.Used, "request slices", needSlices)
			continue
		}
		// The pod's own earlier containers do not make its card used.
		if isMutex && !pinned && dev.Used > 0 {
			reason[common.ExclusiveDeviceAllocateConflict]++
			klog.V(5).InfoS(common.ExclusiveDeviceAllocateConflict, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "used", dev.Used)
			continue
		}
		if dev.Totalmem-dev.Usedmem < needMemoryMiB {
			reason[common.CardInsufficientMemory]++
			klog.V(5).InfoS(common.CardInsufficientMemory, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "device total memory", dev.Totalmem, "device used memory", dev.Usedmem, "request memory", needMemoryMiB)
			continue
		}
		if dev.Totalcore > 0 && dev.Totalcore-dev.Usedcores < needCorePercent {
			reason[common.CardInsufficientCore]++
			klog.V(5).InfoS(common.CardInsufficientCore, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "device total core", dev.Totalcore, "device used core", dev.Usedcores, "request cores", needCorePercent)
			continue
		}
		if !device.FitPodQuota(pod, allocated, EnflameVGCUDevice, tmpDevs[k.Type], device.ContainerDevice{
			UUID: dev.ID, Type: EnflameVGCUDevice, Usedmem: profileMemoryMiB, Usedcores: profileCorePercent,
		}) {
			reason[common.ResourceQuotaNotFit]++
			klog.V(3).InfoS(common.ResourceQuotaNotFit, "pod", klog.KObj(pod), "memreq", profileMemoryMiB, "coresreq", profileCorePercent)
			continue
		}
		if k.Nums > 0 {
			klog.V(5).InfoS("find fit device", "pod", klog.KObj(pod), "device", dev.ID)
			k.Nums--
			tmpDevs[k.Type] = append(tmpDevs[k.Type], device.ContainerDevice{
				Idx:       int(dev.Index),
				UUID:      dev.ID,
				Type:      k.Type,
				Usedmem:   profileMemoryMiB,
				Usedcores: profileCorePercent,
				// A DRS profile consumes profile.Size slices; recording it here keeps
				// the count across the annotation round trip that drops CustomInfo.
				Slots: profileSlices,
				CustomInfo: map[string]any{
					"profileName": profile.Name,
					"profileID":   profile.ID,
					"minor":       readCustomInfoString(dev.CustomInfo, "minor"),
					"index":       readCustomInfoString(dev.CustomInfo, "index"),
					"drsSlice":    profile.Size,
					"requestMem":  profile.RequestMemoryGB,
					"requestCore": profile.RequestCorePercent,
				},
			})
		}
		if k.Nums == 0 {
			klog.V(4).InfoS("device allocate success", "pod", klog.KObj(pod), "allocate device", tmpDevs)
			return true, tmpDevs, ""
		}

	}
	if len(tmpDevs[k.Type]) > 0 {
		reason[common.AllocatedCardsInsufficientRequest] = len(tmpDevs[k.Type])
		klog.V(5).InfoS(common.AllocatedCardsInsufficientRequest, "pod", klog.KObj(pod), "request", originReq, "allocated", len(tmpDevs))
	}
	return false, tmpDevs, common.GenReason(reason, len(devices))
}

// podDRSCard returns the card an earlier container of the pod holds. It is
// the card PatchAnnotations writes to gcu-assigned-index.
func (enf *EnflameDevices) podDRSCard(allocated *device.PodDevices) (string, bool) {
	if allocated == nil {
		return "", false
	}
	for _, ctrdevs := range (*allocated)[EnflameVGCUDevice] {
		if len(ctrdevs) > 0 {
			return ctrdevs[0].UUID, true
		}
	}
	return "", false
}

// podDRSDemand returns the most slices, memory and cores the pod holds at once
// on its card. Sidecars keep theirs while the later containers run, an ordinary
// init container gives them back. It reports false when a container's request
// has no matching profile, since Fit refuses that container anyway.
func (enf *EnflameDevices) podDRSDemand(devices []*device.DeviceUsage, pod *corev1.Pod) (int64, int64, int64, bool) {
	if pod == nil {
		return 0, 0, 0, false
	}
	var running, peak [3]int64
	for i, ctr := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
		req, err := enf.GenerateResourceRequests(&ctr)
		if err != nil || req.Nums == 0 {
			continue
		}
		p, ok := enf.selectProfileByRequest(devices, req)
		if !ok || p.Size <= 0 || p.CorePercent < 0 || p.MemoryGB <= 0 || p.MemoryGB > math.MaxInt64/1024 {
			return 0, 0, 0, false
		}
		stays := i >= len(pod.Spec.InitContainers) || util.IsSidecarContainer(&ctr)
		for d, n := range [3]int64{p.Size, p.MemoryGB * 1024, p.CorePercent} {
			if running[d] > math.MaxInt64-n {
				return 0, 0, 0, false
			}
			peak[d] = max(peak[d], running[d]+n)
			if stays {
				running[d] += n
			}
		}
	}
	return peak[0], peak[1], peak[2], true
}

func (dev *EnflameDevices) GetResourceNames() device.ResourceNames {
	return device.ResourceNames{
		ResourceCountName:  EnflameResourceNameDRSGCU,
		ResourceMemoryName: EnflameResourceNameGCUMemory,
		ResourceCoreName:   EnflameResourceNameGCUCore,
	}
}

type drsProfileCandidate struct {
	Name               string
	ID                 string
	Size               int64
	MemoryGB           int64
	CorePercent        int64
	RequestMemoryGB    int64
	RequestCorePercent int64
}

func (dev *EnflameDevices) selectProfileByRequest(devices []*device.DeviceUsage, request device.ContainerDeviceRequest) (drsProfileCandidate, bool) {
	candidates := collectDRSProfiles(devices)
	if len(candidates) == 0 {
		return drsProfileCandidate{}, false
	}
	if request.MemPercentagereq == enflameRequestModeDirect {
		for _, c := range candidates {
			if c.Size == request.Memreq {
				return c, true
			}
		}
		return drsProfileCandidate{}, false
	}

	maxMemGB := candidates[len(candidates)-1].MemoryGB
	requestMemGB := normalizeMemoryRequestToGB(request.Memreq, maxMemGB)
	requestCorePercent := request.Coresreq

	for _, c := range candidates {
		if requestMemGB > 0 && c.MemoryGB < requestMemGB {
			continue
		}
		if requestCorePercent > 0 && c.CorePercent < requestCorePercent {
			continue
		}
		c.RequestMemoryGB = requestMemGB
		c.RequestCorePercent = requestCorePercent
		return c, true
	}
	return drsProfileCandidate{}, false
}

func parseProfilesFromCustomInfo(customInfo map[string]any) map[string]string {
	if customInfo == nil {
		return map[string]string{}
	}
	rawProfiles, ok := customInfo["profiles"]
	if !ok {
		return map[string]string{}
	}
	switch typed := rawProfiles.(type) {
	case map[string]string:
		return typed
	case map[string]any:
		res := map[string]string{}
		for name, profileID := range typed {
			profileIDStr, ok := profileID.(string)
			if !ok {
				continue
			}
			res[name] = profileIDStr
		}
		return res
	default:
		return map[string]string{}
	}
}

func collectDRSProfiles(devices []*device.DeviceUsage) []drsProfileCandidate {
	maxSlice := int64(0)
	for _, devUsage := range devices {
		if candidateMaxSlice := readCustomInfoInt(devUsage.CustomInfo, "maxSlice"); candidateMaxSlice > maxSlice {
			maxSlice = candidateMaxSlice
		}
	}
	if maxSlice <= 0 {
		for _, devUsage := range devices {
			for profileName := range parseProfilesFromCustomInfo(devUsage.CustomInfo) {
				size, _ := parseProfile(profileName)
				if size > maxSlice {
					maxSlice = size
				}
			}
		}
	}
	if maxSlice <= 0 {
		return []drsProfileCandidate{}
	}

	seen := map[string]drsProfileCandidate{}
	for _, devUsage := range devices {
		for profileName, profileID := range parseProfilesFromCustomInfo(devUsage.CustomInfo) {
			size, memGB := parseProfile(profileName)
			if size <= 0 || memGB <= 0 {
				continue
			}
			// Round down so the costs of a fully sliced device never sum past
			// its 100 core budget; ceil left 6x1g at 102 and blocked the last
			// advertised slice. Skip a size whose *100 would wrap.
			if size > math.MaxInt64/100 {
				continue
			}
			corePercent := size * 100 / maxSlice
			seen[profileName] = drsProfileCandidate{
				Name:        profileName,
				ID:          profileID,
				Size:        size,
				MemoryGB:    memGB,
				CorePercent: corePercent,
			}
		}
	}
	candidates := make([]drsProfileCandidate, 0, len(seen))
	for _, c := range seen {
		candidates = append(candidates, c)
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Size == candidates[j].Size {
			return candidates[i].MemoryGB < candidates[j].MemoryGB
		}
		return candidates[i].Size < candidates[j].Size
	})
	return candidates
}

func parseProfile(profileName string) (int64, int64) {
	normalized := strings.ToLower(strings.TrimSpace(profileName))
	parts := strings.Split(normalized, ".")
	if len(parts) < 2 {
		return 0, 0
	}
	sizePart := strings.TrimSpace(parts[0])
	sizePart = strings.TrimSuffix(sizePart, "g")
	size, err := strconv.ParseInt(sizePart, 10, 64)
	if err != nil {
		return 0, 0
	}
	memPart := strings.TrimSpace(parts[1])
	memPart = strings.TrimSuffix(memPart, "gb")
	memGB, err := strconv.ParseInt(memPart, 10, 64)
	if err != nil {
		return size, 0
	}
	return size, memGB
}

func normalizeMemoryRequestToGB(rawMemory int64, maxProfileMemoryGB int64) int64 {
	if rawMemory <= 0 {
		return 0
	}
	if maxProfileMemoryGB <= 0 || maxProfileMemoryGB > math.MaxInt64/2 {
		return rawMemory
	}
	// If the request value is much larger than profile-GB units, treat it as MiB.
	if rawMemory > maxProfileMemoryGB*2 {
		return int64(math.Ceil(float64(rawMemory) / 1024.0))
	}
	return rawMemory
}

func parseDRSCapacity(raw any) (int64, error) {
	switch typed := raw.(type) {
	case float64:
		// Converting a float outside the int64 range is implementation-defined in Go.
		if math.IsNaN(typed) || typed >= math.MaxInt64 || typed < math.MinInt64 {
			return 0, fmt.Errorf("invalid capacity value: %v", typed)
		}
		return int64(typed), nil
	case int:
		return int64(typed), nil
	case int32:
		return int64(typed), nil
	case int64:
		return typed, nil
	case string:
		return strconv.ParseInt(strings.TrimSpace(typed), 10, 64)
	default:
		return 0, fmt.Errorf("unknown capacity type: %T", raw)
	}
}

func containerNameByIndex(pod *corev1.Pod, index int) string {
	if pod == nil {
		return fmt.Sprintf("container-%d", index)
	}
	initCount := len(pod.Spec.InitContainers)
	if index < initCount {
		return pod.Spec.InitContainers[index].Name
	}
	containerIdx := index - initCount
	if containerIdx >= 0 && containerIdx < len(pod.Spec.Containers) {
		return pod.Spec.Containers[containerIdx].Name
	}
	return fmt.Sprintf("container-%d", index)
}

func readCustomInfoString(customInfo map[string]any, key string) string {
	if customInfo == nil {
		return ""
	}
	raw, ok := customInfo[key]
	if !ok {
		return ""
	}
	switch typed := raw.(type) {
	case string:
		return typed
	case int:
		return strconv.Itoa(typed)
	case int32:
		return strconv.FormatInt(int64(typed), 10)
	case int64:
		return strconv.FormatInt(typed, 10)
	case float64:
		return strconv.FormatInt(int64(typed), 10)
	default:
		return fmt.Sprintf("%v", typed)
	}
}

func readCustomInfoInt(customInfo map[string]any, key string) int64 {
	if customInfo == nil {
		return 0
	}
	raw, ok := customInfo[key]
	if !ok {
		return 0
	}
	switch typed := raw.(type) {
	case int:
		return int64(typed)
	case int32:
		return int64(typed)
	case int64:
		return typed
	case float64:
		if math.IsNaN(typed) || typed >= math.MaxInt64 || typed < math.MinInt64 {
			return 0
		}
		return int64(typed)
	case string:
		v, err := strconv.ParseInt(strings.TrimSpace(typed), 10, 64)
		if err != nil {
			return 0
		}
		return v
	default:
		return 0
	}
}

func getContainerResourceRequest(ctr *corev1.Container, resourceName corev1.ResourceName) (int64, bool) {
	if ctr == nil || resourceName == "" {
		return 0, false
	}
	if qty, ok := ctr.Resources.Limits[resourceName]; ok {
		val, valid := qty.AsInt64()
		if !valid {
			return -1, true
		}
		return val, true
	}
	if qty, ok := ctr.Resources.Requests[resourceName]; ok {
		val, valid := qty.AsInt64()
		if !valid {
			return -1, true
		}
		return val, true
	}
	return 0, false
}
