/*
Copyright 2025 The HAMi Authors.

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

package metax

import (
	"encoding/json"
	"errors"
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
	"github.com/Project-HAMi/HAMi/pkg/util/nodelock"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/klog/v2"
)

const (
	MetaxSGPUCommonWord = "Metax-SGPU"
	MetaxSGPUDevice     = "Metax-SGPU"

	MetaxNodeLock = "hami.io/mutex.lock"

	// MemoryFactor converts the vmemory unit used in the pod spec into the MiB
	// HAMi accounts internally. A bare vmemory value is read as Gi.
	MemoryFactor = 1024
)

const (
	CardUnhealthy         = "CardUnhealthy"
	CardQosPolicyMismatch = "CardQosPolicyMismatch"
	CardAppClassMismatch  = "CardAppClassMismatch"
)

// These come from the device configuration; InitMetaxSDevice sets them.
var (
	MetaxResourceNameVCount  = "metax-tech.com/sgpu"
	MetaxResourceNameVCore   = "metax-tech.com/vcore"
	MetaxResourceNameVMemory = "metax-tech.com/vmemory"
	MetaxTopologyAware       bool
)

type MetaxSDevices struct {
	jqCache *JitteryQosCache
}

func InitMetaxSDevice(config MetaxConfig) *MetaxSDevices {
	MetaxResourceNameVCount = config.ResourceVCountName
	MetaxResourceNameVCore = config.ResourceVCoreName
	MetaxResourceNameVMemory = config.ResourceVMemoryName
	MetaxTopologyAware = config.TopologyAware

	_, ok := device.InRequestDevices[MetaxSGPUDevice]
	if !ok {
		device.InRequestDevices[MetaxSGPUDevice] = "hami.io/metax-sgpu-devices-to-allocate"
		device.SupportDevices[MetaxSGPUDevice] = "hami.io/metax-sgpu-devices-allocated"
	}

	return &MetaxSDevices{
		jqCache: NewJitteryQosCache(),
	}
}

func (sdev *MetaxSDevices) CommonWord() string {
	return MetaxSGPUCommonWord
}

func (sdev *MetaxSDevices) MutateAdmission(ctr *corev1.Container, p *corev1.Pod) (bool, error) {
	count, ok := ctr.Resources.Limits[corev1.ResourceName(MetaxResourceNameVCount)]
	if !ok {
		return false, nil
	}
	if count.IsZero() {
		return true, nil
	}

	appClass, ok := p.GetAnnotations()[MetaxSGPUAppClass]
	if ok {
		if appClass != Online && appClass != Offline {
			return true, fmt.Errorf("%s must be set one of [%s, %s]",
				MetaxSGPUAppClass, Online, Offline)
		}

		if count.Value() != 1 {
			return true, fmt.Errorf("app-class pod must request single device")
		}
	}

	if appClass != Online {
		qos, ok := p.Annotations[MetaxSGPUQosPolicy]
		if !ok {
			if p.Annotations == nil {
				p.Annotations = make(map[string]string)
			}

			p.Annotations[MetaxSGPUQosPolicy] = BestEffort
			return true, nil
		}

		if qos == BestEffort ||
			qos == FixedShare ||
			qos == BurstShare {
			return true, nil
		} else {
			return true, fmt.Errorf("%s must be set one of [%s, %s, %s]",
				MetaxSGPUQosPolicy, BestEffort, FixedShare, BurstShare)
		}
	}

	return true, nil
}

func (sdev *MetaxSDevices) GetNodeDevices(n corev1.Node) ([]*device.DeviceInfo, error) {
	metaxSDevices, err := sdev.getMetaxSDevices(n)
	if err != nil {
		return []*device.DeviceInfo{}, err
	}

	sdev.jqCache.Sync(metaxSDevices)

	return convertMetaxSDeviceToHAMIDevice(metaxSDevices), nil
}

func (sdev *MetaxSDevices) PatchAnnotations(pod *corev1.Pod, annoinput *map[string]string, pd device.PodDevices) map[string]string {
	devlist, ok := pd[MetaxSGPUDevice]
	if ok && len(devlist) > 0 {
		deviceStr := device.EncodePodSingleDevice(devlist)

		// hami
		(*annoinput)[device.InRequestDevices[MetaxSGPUDevice]] = deviceStr
		(*annoinput)[device.SupportDevices[MetaxSGPUDevice]] = deviceStr
		klog.Infof("pod add annotation key [%s, %s], values is [%s]",
			device.InRequestDevices[MetaxSGPUDevice], device.SupportDevices[MetaxSGPUDevice], deviceStr)

		// metax
		metaxPodDevice := convertHAMIPodDeviceToMetaxPodDevice(devlist)
		klog.Infof("metaxPodDevice allocated info: %s", metaxPodDevice.String())

		byte, err := json.Marshal(metaxPodDevice)
		if err != nil {
			klog.Errorf("metaxPodDevice marshal failed, origin values is [%s]", deviceStr)
		}

		(*annoinput)[MetaxAllocatedSDevices] = string(byte)
		(*annoinput)[MetaxPredicateTime] = strconv.FormatInt(time.Now().UnixNano(), 10)

		if pod.Annotations[MetaxSGPUAppClass] != Online {
			sdev.addJitteryQos(pod.Annotations[MetaxSGPUQosPolicy], devlist)
		}
	}

	return *annoinput
}

func (sdev *MetaxSDevices) LockNode(n *corev1.Node, p *corev1.Pod) error {
	if !device.PodRequiresDevice(sdev, p) {
		return nil
	}

	return nodelock.LockNode(n.Name, MetaxNodeLock, p)
}

func (sdev *MetaxSDevices) ReleaseNodeLock(n *corev1.Node, p *corev1.Pod) error {
	if !device.PodRequiresDevice(sdev, p) {
		return nil
	}

	return nodelock.ReleaseNodeLock(n.Name, MetaxNodeLock, p, false)
}

func (sdev *MetaxSDevices) NodeCleanUp(nn string) error {
	return nil
}

func (sdev *MetaxSDevices) checkType(annos map[string]string, d device.DeviceUsage, n device.ContainerDeviceRequest) bool {
	return strings.Compare(n.Type, MetaxSGPUDevice) == 0
}

// CheckHealth needs both the device annotation and the sGPU count in
// Allocatable. The annotation stays on the node after the device plugin
// stops, while kubelet sets the count in Allocatable to 0.
func (sdev *MetaxSDevices) CheckHealth(devType string, n *corev1.Node) (bool, bool) {
	if n == nil {
		return false, false
	}
	devices, _ := sdev.getMetaxSDevices(*n)
	countQty := n.Status.Allocatable[corev1.ResourceName(MetaxResourceNameVCount)]
	count := countQty.Value()
	if len(devices) == 0 {
		count = 0
	}
	return device.AllocatableHealth(devType, n.Name, count, int64(len(devices)), n.Annotations[MetaxSDeviceAnno])
}

func (sdev *MetaxSDevices) GenerateResourceRequests(ctr *corev1.Container) (device.ContainerDeviceRequest, error) {
	value, ok := ctr.Resources.Limits[corev1.ResourceName(MetaxResourceNameVCount)]
	if !ok {
		return device.ContainerDeviceRequest{}, nil
	}

	count, ok := value.AsInt64()
	if !ok {
		klog.Errorf("container<%s> resource<%s> cannot decode to int64",
			ctr.Name, MetaxResourceNameVCount)
		return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "metax sgpu", Reason: fmt.Sprintf("count request %s cannot decode to int64", value.String())}
	}
	if count == 0 {
		// An explicit zero count means no device is requested, not an
		// invalid request. See the nvidia backend.
		return device.ContainerDeviceRequest{}, nil
	}
	if count < 0 {
		klog.ErrorS(nil, "metax sgpu device count request is out of range", "container", ctr.Name, "request", count)
		return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "metax sgpu", Reason: fmt.Sprintf("device count %d is out of range", count)}
	}

	core := int64(100)
	coreQuantity, ok := ctr.Resources.Limits[corev1.ResourceName(MetaxResourceNameVCore)]
	if !ok {
		coreQuantity, ok = ctr.Resources.Requests[corev1.ResourceName(MetaxResourceNameVCore)]
	}
	if ok {
		v, valid := coreQuantity.AsInt64()
		if !valid || v < 0 || v > 100 {
			klog.ErrorS(nil, "metax sgpu device core request is out of range", "container", ctr.Name, "request", coreQuantity.String())
			return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "metax sgpu", Reason: fmt.Sprintf("core request %s is out of range (must be an integer between 0 and 100)", coreQuantity.String())}
		}
		core = v
	}

	mem := int64(0)
	memQuantity, ok := ctr.Resources.Limits[corev1.ResourceName(MetaxResourceNameVMemory)]
	if ok {
		var valid bool
		mem, valid = memoryQuantityMiB(memQuantity)
		if !valid {
			klog.ErrorS(nil, "metax sgpu device memory request is out of range", "container", ctr.Name, "request", memQuantity.String())
			return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "metax sgpu", Reason: fmt.Sprintf("memory request %s is out of range", memQuantity.String())}
		}
	}

	memPercent := 0
	if mem == 0 {
		memPercent = 100
	}

	klog.Infof("container<%s> request<count:%d, mem:%d, memPercent:%d, core:%d>",
		ctr.Name, count, mem, memPercent, core)
	return device.ContainerDeviceRequest{
		Nums:             count,
		Type:             MetaxSGPUDevice,
		Memreq:           mem,
		MemPercentagereq: int64(memPercent),
		Coresreq:         core,
	}, nil
}

// ScoreNode returns a policy-independent score for the node following a
// "higher score is a better node" convention. The shared scheduler policy layer
// is responsible for weighting this score and adapting it to the active
// scheduling policy (for example, inverting it under the Spread policy).
func (sdev *MetaxSDevices) ScoreNode(node *corev1.Node, podDevices device.PodSingleDevice, previous []*device.DeviceUsage, policy string) float32 {
	if appClassOnlineEnable(podDevices) {
		return float32(scoreOnlineDevices(podDevices, previous))
	} else if topologyAwareEnable(podDevices) {
		return float32(scoreExclusiveDevices(podDevices, previous))
	}

	return 0
}

// PolicyNeutralScore marks MetaxSDevices as returning a policy-independent
// score from ScoreNode, so the shared scheduler policy layer owns the weighting
// and Spread-policy sign inversion.
func (sdev *MetaxSDevices) PolicyNeutralScore() {}

// PlacedRequestAnnotations are read from the pods already on a device: the
// app class decides which pods may share it, and the QoS policy sets the
// policy a new pod has to match.
func (sdev *MetaxSDevices) PlacedRequestAnnotations() []string {
	return []string{MetaxSGPUAppClass, MetaxSGPUQosPolicy}
}

func (sdev *MetaxSDevices) PlacedRequestLabels() []string {
	return nil
}

func (sdev *MetaxSDevices) AddResourceUsage(pod *corev1.Pod, n *device.DeviceUsage, ctr *device.ContainerDevice) error {
	n.Used++
	n.Usedcores += ctr.Usedcores
	n.Usedmem += ctr.Usedmem

	if pod.Annotations[MetaxSGPUAppClass] != Online {
		if value, ok := n.CustomInfo["QosPolicy"]; ok {
			if qos, ok := value.(string); ok {
				expectedQos := pod.Annotations[MetaxSGPUQosPolicy]
				if ctr.Usedcores == 100 {
					expectedQos = ""
				}

				n.CustomInfo["QosPolicy"] = expectedQos
				klog.Infof("device[%s] temp changed qos [%s] to [%s]", n.ID, qos, expectedQos)
			}
		}
	}

	return nil
}

func (mats *MetaxSDevices) Fit(devices []*device.DeviceUsage, request device.ContainerDeviceRequest, pod *corev1.Pod, nodeInfo *device.NodeInfo, allocated *device.PodDevices) (bool, map[string]device.ContainerDevices, string) {
	klog.Infof("pod[%v] container request[%v] devices fit", klog.KObj(pod), request)
	if request.Coresreq > 100 || request.Coresreq < 0 {
		klog.ErrorS(nil, "core limit out of range (must be 0-100)", "pod", klog.KObj(pod), "coresreq", request.Coresreq)
		return false, map[string]device.ContainerDevices{}, "core limit out of range"
	}

	// filter device
	reason := make(map[string]int)
	isMutex := util.PolicyContains(util.GetGPUSchedulerPolicyByPod(device.GPUSchedulerPolicy, pod), util.GPUSchedulerPolicyMutex)
	candidateDevices := []*device.DeviceUsage{}
	for i, v := range slices.Backward(devices) {
		dev := v

		if !mats.checkType(pod.GetAnnotations(), *dev, request) {
			reason[common.CardTypeMismatch]++
			klog.V(5).InfoS(common.CardTypeMismatch, "pod", klog.KObj(pod), "device", dev.ID, dev.Type, request.Type)
			continue
		}

		if !dev.Health {
			reason[CardUnhealthy]++
			klog.V(5).InfoS(CardUnhealthy, "pod", klog.KObj(pod), "device", dev.ID, "health", dev.Health)
			continue
		}

		if !device.CheckUUID(pod.GetAnnotations(), dev.ID, MetaxUseUUID, MetaxNoUseUUID, mats.CommonWord()) {
			reason[common.CardUUIDMismatch]++
			klog.V(5).InfoS(common.CardUUIDMismatch, "pod", klog.KObj(pod), "device", dev.ID, "current device info is:", *dev)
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

		podUses := podDeviceUses(allocated, dev.ID)
		appClass := pod.GetAnnotations()[MetaxSGPUAppClass]
		if !checkPodAppClass(appClass, *dev, podUses > 0) {
			reason[CardAppClassMismatch]++
			klog.V(5).InfoS(CardAppClassMismatch, "pod", klog.KObj(pod), "device", dev.ID, "appClass request", appClass)
			continue
		}

		if appClass != Online {
			if !mats.checkPodDeviceQos(pod.GetAnnotations()[MetaxSGPUQosPolicy], *dev, request, podUses) {
				reason[CardQosPolicyMismatch]++
				klog.V(5).InfoS(CardQosPolicyMismatch, "pod", klog.KObj(pod), "device", dev.ID, "qos request", pod.GetAnnotations()[MetaxSGPUQosPolicy])
				continue
			}
		}

		memreq := int64(0)
		if request.Memreq > 0 {
			memreq = request.Memreq
		} else {
			memreq = dev.Totalmem * request.MemPercentagereq / 100
		}

		quotaCores := request.Coresreq
		if appClass == Online {
			quotaCores = 0
		}
		if !device.FitPodQuota(pod, allocated, MetaxSGPUDevice, nil, device.ContainerDevice{
			UUID: dev.ID, Type: MetaxSGPUDevice, Usedmem: memreq, Usedcores: quotaCores,
		}) {
			reason[common.ResourceQuotaNotFit]++
			klog.V(3).InfoS(common.ResourceQuotaNotFit, "pod", klog.KObj(pod), "device", dev.ID, "memreq", memreq, "coresreq", quotaCores)
			continue
		}

		if dev.Totalmem-dev.Usedmem < memreq {
			reason[common.CardInsufficientMemory]++
			klog.V(5).InfoS(common.CardInsufficientMemory, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "device total memory", dev.Totalmem, "device used memory", dev.Usedmem, "request memory", memreq)
			continue
		}

		if appClass != Online {
			if dev.Totalcore-dev.Usedcores < request.Coresreq {
				reason[common.CardInsufficientCore]++
				klog.V(5).InfoS(common.CardInsufficientCore, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "device total core", dev.Totalcore, "device used core", dev.Usedcores, "request cores", request.Coresreq)
				continue
			}

			// Coresreq=100 indicates it want this card exclusively
			if dev.Totalcore == 100 && request.Coresreq == 100 && dev.Used > 0 {
				reason[common.ExclusiveDeviceAllocateConflict]++
				klog.V(5).InfoS(common.ExclusiveDeviceAllocateConflict, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "used", dev.Used)
				continue
			}

			// You can't allocate core=0 job to an already full GPU
			if dev.Totalcore != 0 && dev.Usedcores == dev.Totalcore && request.Coresreq == 0 {
				reason[common.CardComputeUnitsExhausted]++
				klog.V(5).InfoS(common.CardComputeUnitsExhausted, "pod", klog.KObj(pod), "device", dev.ID, "device index", i)
				continue
			}
		}

		candidateDevices = append(candidateDevices, dev)
	}

	printDevs := []string{}
	for _, dev := range candidateDevices {
		printDevs = append(printDevs, dev.ID)
	}
	klog.V(5).Infof("pod[%v] candidate devices: %v", klog.KObj(pod), printDevs)

	if len(candidateDevices) < int(request.Nums) {
		if len(candidateDevices) > 0 {
			reason[common.AllocatedCardsInsufficientRequest] = len(candidateDevices)
		}

		klog.V(5).Infof("pod[%v] fit devices Insufficient: request[%d], fit[%d]", klog.KObj(pod), request.Nums, len(candidateDevices))
		return false, map[string]device.ContainerDevices{}, common.GenReason(reason, len(devices))
	}

	// prioritize device
	bestDevices := candidateDevices[0:request.Nums]
	if len(candidateDevices) > int(request.Nums) {
		if appClass, ok := pod.GetAnnotations()[MetaxSGPUAppClass]; ok {
			// online Pod need additional logic to prioritize devices,
			// offline Pod follow hami gpu scheduling policy
			if appClass == Online {
				bestDevices = prioritizeOnlineDevices(candidateDevices, int(request.Nums))
			}
		} else if request.Coresreq == 100 {
			bestDevices = prioritizeExclusiveDevices(candidateDevices, int(request.Nums))
		}
	}

	printDevs = []string{}
	for _, dev := range bestDevices {
		printDevs = append(printDevs, dev.ID)
	}
	klog.V(5).Infof("pod[%v] prioritize devices: %v", klog.KObj(pod), printDevs)

	// generate containerDevice
	containerDevices := device.ContainerDevices{}

	coreReq := request.Coresreq
	if pod.GetAnnotations()[MetaxSGPUAppClass] == Online {
		coreReq = 0
	}

	for _, dev := range bestDevices {
		memreq := int64(0)
		if request.Memreq > 0 {
			memreq = request.Memreq
		} else {
			memreq = dev.Totalmem * request.MemPercentagereq / 100
		}

		ctrDevice := device.ContainerDevice{
			Idx:        int(dev.Index),
			UUID:       dev.ID,
			Type:       dev.Type,
			Usedmem:    memreq,
			Usedcores:  coreReq,
			CustomInfo: maps.Clone(dev.CustomInfo),
		}

		// WorkAround: add Pod annotations into ContainerDevice to pass annotations in `ScoreNode`
		if ctrDevice.CustomInfo == nil {
			ctrDevice.CustomInfo = make(map[string]any)
		}
		ctrDevice.CustomInfo["Pod.Annotations"] = pod.Annotations

		containerDevices = append(containerDevices, ctrDevice)
	}

	// Each candidate fits the quota on its own; the selected set must fit together.
	if !device.FitPodQuota(pod, allocated, MetaxSGPUDevice, containerDevices) {
		reason[common.ResourceQuotaNotFit] += len(containerDevices)
		klog.V(3).InfoS(common.ResourceQuotaNotFit, "pod", klog.KObj(pod), "devices", len(containerDevices))
		return false, map[string]device.ContainerDevices{}, common.GenReason(reason, len(devices))
	}

	klog.Infof("pod[%v] devices fit success, fit devices[%v]", klog.KObj(pod), containerDevices)
	return true, map[string]device.ContainerDevices{request.Type: containerDevices}, ""
}

func quantityHasUnit(canonical string) bool {
	return strings.IndexFunc(canonical, func(c rune) bool {
		return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
	}) >= 0
}

// memoryQuantityMiB applies the same unit interpretation to pods and quotas.
func memoryQuantityMiB(quantity resource.Quantity) (int64, bool) {
	if quantity.IsZero() {
		return 0, true
	}
	v, ok := quantity.AsInt64()
	if !ok {
		// A quantity decoded from the API server is already in canonical form;
		// normalize callers that pass another representation. A value without
		// an integer form in its unit (a fractional request or an overflow) is
		// invalid rather than zero memory, which would mean the whole card.
		canonical := quantity.String()
		// A BinarySI quantity whose canonical form lost its unit suffix (for
		// example 0.5Ki serializes as bare "512", and an overflow saturates to
		// a bare int64) cannot be reparsed into its original byte value.
		// Reject it instead of reading the bare number as GiB.
		if quantity.Format == resource.BinarySI && !quantityHasUnit(canonical) {
			return 0, false
		}
		normalized, err := resource.ParseQuantity(canonical)
		if err != nil {
			return 0, false
		}
		quantity = normalized
		v, ok = quantity.AsInt64()
		if !ok {
			return 0, false
		}
	}
	canonical := quantity.String()
	format := quantity.Format
	if format == resource.DecimalExponent {
		canonical = resource.NewQuantity(v, resource.DecimalSI).String()
		format = resource.DecimalSI
	}
	hasUnit := quantityHasUnit(canonical)
	// Kubernetes canonicalizes bare multiples of 1000 to the k suffix.
	if hasUnit && (format != resource.DecimalSI || !strings.HasSuffix(canonical, "k")) {
		v /= 1024 * 1024
	} else {
		if v < 0 || v > math.MaxInt64/int64(MemoryFactor) {
			return 0, false
		}
		v *= int64(MemoryFactor)
	}
	return v, v >= 0
}

func (*MetaxSDevices) MemoryQuotaMiB(quantity resource.Quantity) (int64, bool) {
	return memoryQuantityMiB(quantity)
}

func (dev *MetaxSDevices) GetResourceNames() device.ResourceNames {
	return device.ResourceNames{
		ResourceCountName:  MetaxResourceNameVCount,
		ResourceMemoryName: MetaxResourceNameVMemory,
		ResourceCoreName:   MetaxResourceNameVCore,
		MemoryFactor:       MemoryFactor,
	}
}

func (sdev *MetaxSDevices) getMetaxSDevices(n corev1.Node) ([]*MetaxSDeviceInfo, error) {
	anno, ok := n.Annotations[MetaxSDeviceAnno]
	if !ok {
		return []*MetaxSDeviceInfo{}, errors.New("annos not found " + MetaxSDeviceAnno)
	}

	metaxSDevices := []*MetaxSDeviceInfo{}
	err := json.Unmarshal([]byte(anno), &metaxSDevices)
	if err != nil {
		klog.ErrorS(err, "failed to unmarshal metax sdevices", "node", n.Name, "sdevice annotation", anno)
		return []*MetaxSDeviceInfo{}, err
	}
	metaxSDevices = slices.DeleteFunc(metaxSDevices, func(d *MetaxSDeviceInfo) bool { return d == nil })

	if len(metaxSDevices) == 0 {
		klog.InfoS("no metax sgpu device found", "node", n.Name, "sdevice annotation", anno)
		return []*MetaxSDeviceInfo{}, errors.New("no sdevice found on node")
	}

	klog.V(5).Infof("node[%s] metax sdevice information: %s", n.Name, NodeMetaxSDeviceInfo(metaxSDevices).String())
	return metaxSDevices, nil
}

func (sdev *MetaxSDevices) checkDeviceQos(reqQos string, usage device.DeviceUsage, request device.ContainerDeviceRequest) bool {
	return sdev.checkPodDeviceQos(reqQos, usage, request, 0)
}

func (sdev *MetaxSDevices) checkPodDeviceQos(reqQos string, usage device.DeviceUsage, request device.ContainerDeviceRequest, podUses int64) bool {
	if usage.Used == 0 || (podUses > 0 && len(usage.PodInfos) == 0 && usage.Used <= podUses) {
		klog.Infof("device[%s] not use, it can switch to any qos", usage.ID)
		return true
	}

	if request.Coresreq == 100 {
		klog.Infoln("request exclusive device, no need verify qos")
		return true
	}

	devQos := ""
	if qos, ok := sdev.jqCache.Get(usage.ID); ok {
		devQos = qos
	} else {
		if value, ok := usage.CustomInfo["QosPolicy"]; ok {
			if qos, ok := value.(string); ok {
				devQos = qos
			}
		}
	}

	klog.Infof("device[%s]: devQos [%s], reqQos [%s]", usage.ID, devQos, reqQos)
	if devQos == "" || reqQos == devQos {
		return true
	} else {
		return false
	}
}

func (sdev *MetaxSDevices) addJitteryQos(reqQos string, devs device.PodSingleDevice) {
	added := make(map[string]struct{})
	for _, ctrdev := range devs {
		for _, dev := range ctrdev {
			if value, ok := dev.CustomInfo["QosPolicy"]; ok {
				if currentQos, ok := value.(string); ok {
					expectedQos := reqQos
					if dev.Usedcores == 100 {
						expectedQos = ""
					}

					if currentQos != expectedQos {
						sdev.jqCache.Add(dev.UUID, expectedQos)
						added[dev.UUID] = struct{}{}
						klog.Infof("device[%s] add to cache, expectedQos[%s] not equal to currentQos[%s]",
							dev.UUID, expectedQos, currentQos)
					} else if _, ok := added[dev.UUID]; !ok {
						sdev.jqCache.Delete(dev.UUID)
					}
				}
			}
		}
	}
}

func prioritizeExclusiveDevices(candidateDevices []*device.DeviceUsage, require int) []*device.DeviceUsage {
	if len(candidateDevices) <= require {
		return candidateDevices
	}

	linkDevicesMap := map[int64][]*device.DeviceUsage{}
	for _, device := range candidateDevices {
		linkZone := int64(0)
		if v, ok := device.CustomInfo["LinkZone"]; ok {
			if v, ok := v.(int64); ok {
				linkZone = v
			}
		}

		linkDevicesMap[linkZone] = append(linkDevicesMap[linkZone], device)
	}

	linkDevices := [][]*device.DeviceUsage{}
	otherDevices := []*device.DeviceUsage{}
	for link, devices := range linkDevicesMap {
		if link <= 0 {
			otherDevices = append(otherDevices, devices...)
		} else {
			linkDevices = append(linkDevices, devices)
		}
	}

	sort.Slice(linkDevices, func(i int, j int) bool {
		return len(linkDevices[i]) < len(linkDevices[j])
	})

	klog.V(5).Infof("linkDevices: %v, otherDevices: %v", linkDevices, otherDevices)

	// 1. pickup devices within MetaLink
	for _, devices := range linkDevices {
		if len(devices) >= require {
			klog.V(5).Infof("prioritize exclusive devices: best result, within metalink")
			return devices[0:require]
		}
	}

	prioritizeDevices := []*device.DeviceUsage{}

	// 2. pickup devices cross MetaLink
	for _, devices := range linkDevices {
		for _, device := range devices {
			prioritizeDevices = append(prioritizeDevices, device)

			if len(prioritizeDevices) >= require {
				klog.V(5).Infof("prioritize exclusive devices: general result, cross metalink")
				return prioritizeDevices
			}
		}
	}

	// 3. if not satisfied, pick up devices no MetaLink
	for _, device := range otherDevices {
		prioritizeDevices = append(prioritizeDevices, device)

		if len(prioritizeDevices) >= require {
			klog.V(5).Infof("prioritize exclusive devices: bad result, some devices no metalink")
			return prioritizeDevices
		}
	}

	return candidateDevices[0:require]
}

func topologyAwareEnable(podDevices device.PodSingleDevice) bool {
	enableTopoAware := MetaxTopologyAware

	for _, ctrDevices := range podDevices {
		for _, device := range ctrDevices {
			if device.Usedcores == 100 {
				if annotations, ok := device.CustomInfo["Pod.Annotations"].(map[string]string); ok {
					if value, ok := annotations[MetaxSGPUTopologyAware]; ok {
						if enable, err := strconv.ParseBool(value); err == nil {
							enableTopoAware = enable
						}
					}
				}

				return enableTopoAware
			}
		}
	}

	return false
}

func scoreExclusiveDevices(podDevices device.PodSingleDevice, previous []*device.DeviceUsage) int {
	availableDevices := LinkDevices{}
	allocatedDevices := LinkDevices{}
	restDevices := LinkDevices{}

	for _, ctrDevices := range podDevices {
		for _, device := range ctrDevices {
			if device.Usedcores == 100 {
				linkZone := int64(0)
				if v, ok := device.CustomInfo["LinkZone"]; ok {
					if v, ok := v.(int64); ok {
						linkZone = v
					}
				}

				allocatedDevices = append(allocatedDevices, &LinkDevice{
					uuid:     device.UUID,
					linkZone: linkZone,
				})
			}
		}
	}

	for _, dev := range previous {
		if dev.Used == 0 {
			linkZone := int64(0)
			if v, ok := dev.CustomInfo["LinkZone"]; ok {
				if v, ok := v.(int64); ok {
					linkZone = v
				}
			}

			availableDevices = append(availableDevices, &LinkDevice{
				uuid:     dev.ID,
				linkZone: linkZone,
			})

			find := false
			for _, allocatedDev := range allocatedDevices {
				if allocatedDev.uuid == dev.ID {
					find = true
					break
				}
			}

			if !find {
				restDevices = append(restDevices, &LinkDevice{
					uuid:     dev.ID,
					linkZone: linkZone,
				})
			}
		}
	}

	klog.V(5).Infof("calcScore devices >>> available: %s, allocated: %s, rest: %s",
		availableDevices, allocatedDevices, restDevices)

	availableScore := availableDevices.Score()
	allocatedScore := allocatedDevices.Score()
	restScore := restDevices.Score()
	lossScore := availableScore - allocatedScore - restScore

	result := 10*allocatedScore - lossScore
	klog.V(5).Infof("calcScore[topo-aware] result[%d] >>> availableScore[%d], allocatedScore[%d], restScore[%d], lossScore[%d]",
		result, availableScore, allocatedScore, restScore, lossScore)

	return result
}

func checkAppClass(requestClass string, dev device.DeviceUsage) bool {
	return checkPodAppClass(requestClass, dev, false)
}

// podDeviceUses counts how many earlier container allocations of the pod being
// placed already hold the device.
func podDeviceUses(allocated *device.PodDevices, id string) int64 {
	if allocated == nil {
		return 0
	}
	var count int64
	for _, ctrdevs := range (*allocated)[MetaxSGPUDevice] {
		for _, d := range ctrdevs {
			if d.UUID == id {
				count++
			}
		}
	}
	return count
}

// checkPodAppClass is checkAppClass for a pod that may already hold the
// device through an earlier container. The device's PodInfos list only the
// pods placed before this one, so that container would count as a pod of no
// app class and turn the rest of its own pod away from the device.
func checkPodAppClass(requestClass string, dev device.DeviceUsage, podOnDevice bool) bool {
	if dev.Used == 0 {
		klog.Infof("device[%s] not use, it can fit to any job", dev.ID)
		return true
	}

	devOffline := false
	devOnline := false
	for idx, podinfo := range dev.PodInfos {
		appClass := podinfo.GetAnnotations()[MetaxSGPUAppClass]
		switch appClass {
		case Online:
			devOnline = true
		case Offline:
			devOffline = true
		}

		klog.V(5).Infof("device[%s], Pod[%d]: name[%s] AppClass[%s]",
			dev.ID, idx, podinfo.Name, appClass)
	}
	if podOnDevice {
		switch requestClass {
		case Online:
			devOnline = true
		case Offline:
			devOffline = true
		}
	}

	klog.Infof("device[%s]: devClass [online: %v, offline: %v], requestClass [%s]",
		dev.ID, devOnline, devOffline, requestClass)

	// Online/Offline Pod can't scheduled to normal device
	// normal Pod can't scheduled to device that runs Online/Offline Pod
	// once device start to running Online Pod, Offline Pod in device will be suspended
	// there is no need to schedule Offline Pod to device that runs Online Pod
	if (devOffline || devOnline) == (requestClass == Offline || requestClass == Online) {
		if devOnline && requestClass == Offline {
			return false
		}

		return true
	}

	return false
}

func appClassOnlineEnable(podDevices device.PodSingleDevice) bool {
	for _, ctrDevices := range podDevices {
		for _, device := range ctrDevices {
			if annotations, ok := device.CustomInfo["Pod.Annotations"].(map[string]string); ok {
				if annotations[MetaxSGPUAppClass] == Online {
					return true
				}
			}
		}
	}

	return false
}

func prioritizeOnlineDevices(candidateDevices []*device.DeviceUsage, require int) []*device.DeviceUsage {
	if len(candidateDevices) <= require {
		return candidateDevices
	}

	sort.Slice(candidateDevices, func(i, j int) bool {
		iOnlineCount, iOfflineCount := 0, 0
		for _, pi := range candidateDevices[i].PodInfos {
			appClass := pi.GetAnnotations()[MetaxSGPUAppClass]
			switch appClass {
			case Online:
				iOnlineCount++
			case Offline:
				iOfflineCount++
			}
		}

		jOnlineCount, jOfflineCount := 0, 0
		for _, pi := range candidateDevices[j].PodInfos {
			appClass := pi.GetAnnotations()[MetaxSGPUAppClass]
			switch appClass {
			case Online:
				jOnlineCount++
			case Offline:
				jOfflineCount++
			}
		}

		// try choose device with fewer online tasks,
		// and try not to choose device that only have offline tasks
		iOnlyOffline := iOnlineCount == 0 && iOfflineCount > 0
		jOnlyOffline := jOnlineCount == 0 && jOfflineCount > 0

		if iOnlyOffline && jOnlyOffline {
			return iOfflineCount < jOfflineCount
		} else if iOnlyOffline {
			return false
		} else if jOnlyOffline {
			return true
		} else {
			if iOnlineCount == jOnlineCount {
				return iOfflineCount < jOfflineCount
			}
			return iOnlineCount < jOnlineCount
		}
	})

	return candidateDevices[0:require]
}

func scoreOnlineDevices(podDevices device.PodSingleDevice, previous []*device.DeviceUsage) int {
	deviceSet := map[string]struct{}{}
	for _, ctrDevs := range podDevices {
		for _, dev := range ctrDevs {
			deviceSet[dev.UUID] = struct{}{}
		}
	}

	result := 0
	for _, dev := range previous {
		if _, ok := deviceSet[dev.ID]; !ok {
			continue
		}

		onlineCount, offlineCount := 0, 0
		for _, pi := range dev.PodInfos {
			appClass := pi.GetAnnotations()[MetaxSGPUAppClass]
			switch appClass {
			case Online:
				onlineCount++
			case Offline:
				offlineCount++
			}
		}

		devScore := 0
		if offlineCount > 0 && onlineCount == 0 {
			devScore += -100 * offlineCount
		} else {
			devScore += -20 * onlineCount
			devScore += -2 * offlineCount
		}

		result += devScore

		klog.V(5).Infof("calcScore[online] dev[%s] result[%d] >>> onlineCount[%d], offlineCount[%d], devScore[%d]",
			dev.ID, result, onlineCount, offlineCount, devScore)
	}

	return result
}
