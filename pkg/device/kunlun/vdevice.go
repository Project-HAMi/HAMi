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

package kunlun

import (
	"fmt"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"

	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/nodelock"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/klog/v2"
)

const (
	XPUDevice      = "XPU"
	XPUCommonWord  = "XPU"
	NodeLock       = "hami.io/mutex.lock"
	RegisterAnnos  = "hami.io/node-register-xpu"
	HandshakeAnnos = "hami.io/node-handshake-xpu"
	UseUUIDAnno    = "hami.io/use-xpu-uuid"
	NoUseUUIDAnno  = "hami.io/no-use-xpu-uuid"
)

const (
	KunlunMaxMemory = 98304
)

type KunlunVDevices struct {
}

func InitKunlunVDevice(config KunlunConfig) *KunlunVDevices {
	KunlunResourceVCount = config.ResourceVCountName
	KunlunResourceVMemory = config.ResourceVMemoryName
	_, ok := device.InRequestDevices[XPUDevice]
	if !ok {
		device.InRequestDevices[XPUDevice] = "hami.io/xpu-devices-to-allocate"
		device.SupportDevices[XPUDevice] = "hami.io/xpu-devices-allocated"
		util.HandshakeAnnos[XPUDevice] = HandshakeAnnos
	}
	return &KunlunVDevices{}
}

func (dev *KunlunVDevices) trimMemory(m int64) int64 {
	temps := []int64{24576, 49152}
	for _, temp := range temps {
		if m <= temp {
			return temp
		}
	}
	return KunlunMaxMemory
}

// checkVXPUMemory refuses more memory than a whole XPU has, which trimMemory
// would silently round down.
func checkVXPUMemory(resourceName string, memnums int64) error {
	if memnums > KunlunMaxMemory {
		return fmt.Errorf("%s request %d is larger than a whole XPU (%d); the value is in MB, not bytes", resourceName, memnums, KunlunMaxMemory)
	}
	return nil
}

func (dev *KunlunVDevices) CommonWord() string {
	return XPUDevice
}

func (dev *KunlunVDevices) MutateAdmission(ctr *corev1.Container, p *corev1.Pod) (bool, error) {
	count, ok := ctr.Resources.Limits[corev1.ResourceName(KunlunResourceVCount)]
	if !ok {
		return false, nil
	}
	// Other malformed counts are rejected when the request is read.
	if n, isInt := count.AsInt64(); isInt && n > 0 {
		if err := checkXPUCount(KunlunResourceVCount, n); err != nil {
			return true, fmt.Errorf("container %q: %w", ctr.Name, err)
		}
	}
	memory, ok := ctr.Resources.Limits[corev1.ResourceName(KunlunResourceVMemory)]
	if ok {
		memnums, isInt := memory.AsInt64()
		if !isInt || memnums < 0 {
			return true, fmt.Errorf("container %q: %s request %s is not a non-negative integer", ctr.Name, KunlunResourceVMemory, memory.String())
		}
		if err := checkVXPUMemory(KunlunResourceVMemory, memnums); err != nil {
			return true, fmt.Errorf("container %q: %w", ctr.Name, err)
		}
		trimMem := dev.trimMemory(memnums)
		ctr.Resources.Limits[corev1.ResourceName(KunlunResourceVMemory)] = resource.MustParse(fmt.Sprint(trimMem))
		if ctr.Resources.Requests == nil {
			ctr.Resources.Requests = corev1.ResourceList{}
		}
		ctr.Resources.Requests[corev1.ResourceName(KunlunResourceVMemory)] = resource.MustParse(fmt.Sprint(trimMem))
		return true, nil
	}
	return true, nil
}

func (dev *KunlunVDevices) CheckHealth(devType string, n *corev1.Node) (bool, bool) {
	return device.CheckHealth(devType, dev.GetResourceNames().ResourceCountName, n, n.Annotations[RegisterAnnos])
}

func (dev *KunlunVDevices) NodeCleanUp(nn string) error {
	return util.MarkAnnotationsToDelete(HandshakeAnnos, nn)
}

func (dev *KunlunVDevices) GetNodeDevices(n corev1.Node) ([]*device.DeviceInfo, error) {
	anno, ok := n.Annotations[RegisterAnnos]
	if !ok {
		return []*device.DeviceInfo{}, fmt.Errorf("annos not found %s", RegisterAnnos)
	}
	nodeDevices, err := device.UnMarshalNodeDevices(anno)
	if err != nil {
		klog.ErrorS(err, "failed to unmarshal node devices", "node", n.Name, "device annotation", anno)
		return []*device.DeviceInfo{}, err
	}
	for idx := range nodeDevices {
		nodeDevices[idx].DeviceVendor = dev.CommonWord()
	}
	if len(nodeDevices) == 0 {
		klog.InfoS("no gpu device found", "node", n.Name, "device annotation", anno)
		return []*device.DeviceInfo{}, nil
	}
	return nodeDevices, nil
}

func (dev *KunlunVDevices) PatchAnnotations(pod *corev1.Pod, annoinput *map[string]string, pd device.PodDevices) map[string]string {
	commonWord := dev.CommonWord()
	devList, ok := pd[commonWord]
	if ok && len(devList) > 0 {
		deviceStr := device.EncodePodSingleDevice(devList)
		(*annoinput)[device.InRequestDevices[commonWord]] = deviceStr
		(*annoinput)[device.SupportDevices[commonWord]] = deviceStr
		klog.V(4).Infof("pod add notation key [%s], values is [%s]", device.InRequestDevices[commonWord], deviceStr)
		klog.V(4).Infof("pod add notation key [%s], values is [%s]", device.SupportDevices[commonWord], deviceStr)
	}
	return *annoinput
}

func (dev *KunlunVDevices) LockNode(n *corev1.Node, p *corev1.Pod) error {
	if !device.PodRequiresDevice(dev, p) {
		return nil
	}
	return nodelock.LockNode(n.Name, NodeLock, p)
}

func (dev *KunlunVDevices) ReleaseNodeLock(n *corev1.Node, p *corev1.Pod) error {
	if !device.PodRequiresDevice(dev, p) {
		return nil
	}
	return nodelock.ReleaseNodeLock(n.Name, NodeLock, p, false)
}

func (dev *KunlunVDevices) CheckType(annos map[string]string, d device.DeviceUsage, n device.ContainerDeviceRequest) (bool, bool) {
	if n.Type == dev.CommonWord() {
		return true, false
	}
	return false, false
}

func (dev *KunlunVDevices) GenerateResourceRequests(ctr *corev1.Container) (device.ContainerDeviceRequest, error) {
	xpuResourceCount := corev1.ResourceName(KunlunResourceVCount)
	xpuResourceMem := corev1.ResourceName(KunlunResourceVMemory)
	v, ok := ctr.Resources.Limits[xpuResourceCount]
	if !ok {
		v, ok = ctr.Resources.Requests[xpuResourceCount]
	}
	if ok {
		klog.V(3).Infof("Counting %s devices", dev.CommonWord())
		if n, ok := v.AsInt64(); ok {
			if n == 0 {
				// An explicit zero count means no device is requested,
				// not an invalid request. See the nvidia backend.
				return device.ContainerDeviceRequest{}, nil
			}
			if n < 0 {
				klog.ErrorS(nil, "kunlun vdevice count request is out of range", "container", ctr.Name, "request", n)
				return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "kunlun", Reason: fmt.Sprintf("device count %d is out of range", n)}
			}
			if err := checkXPUCount(KunlunResourceVCount, n); err != nil {
				klog.ErrorS(err, "kunlun vdevice count request is not supported", "container", ctr.Name, "request", n)
				return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "kunlun", Reason: err.Error()}
			}
			memnum := 0
			mem, ok := ctr.Resources.Limits[xpuResourceMem]
			if !ok {
				mem, ok = ctr.Resources.Requests[xpuResourceMem]
			}
			if ok {
				memnums, isInt := mem.AsInt64()
				if !isInt || memnums < 0 {
					klog.ErrorS(nil, "kunlun vdevice memory request is not a non-negative integer", "container", ctr.Name, "request", mem.String())
					return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "kunlun", Reason: fmt.Sprintf("memory request %s is not a non-negative integer", mem.String())}
				}
				if err := checkVXPUMemory(KunlunResourceVMemory, memnums); err != nil {
					klog.ErrorS(err, "kunlun vdevice memory request is too large", "container", ctr.Name)
					return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "kunlun", Reason: err.Error()}
				}
				m := dev.trimMemory(memnums)
				memnum = int(m)
			}
			cores := memnum * 100 / KunlunMaxMemory
			mempnum := 0
			if memnum == 0 {
				mempnum = 100
				cores = 100
				memnum = KunlunMaxMemory
			}
			return device.ContainerDeviceRequest{
				Nums:             n,
				Type:             dev.CommonWord(),
				Memreq:           int64(memnum), //int32(dev.config.MemoryMax),
				MemPercentagereq: int64(mempnum),
				Coresreq:         int64(cores),
			}, nil
		}
		// A quantity the apiserver accepts as an integer can still be too
		// large for int64 (1Ei, 1e19). Falling through would report the
		// container as device-less, which is the fail-open this change
		// exists to remove.
		klog.ErrorS(nil, "kunlun device count request is not a plain integer", "container", ctr.Name, "request", v.String())
		return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "kunlun", Reason: fmt.Sprintf("device count %s is not a plain integer", v.String())}
	}
	return device.ContainerDeviceRequest{}, nil
}

func (dev *KunlunVDevices) ScoreNode(node *corev1.Node, podDevices device.PodSingleDevice, previous []*device.DeviceUsage, policy string) float32 {
	return 0
}

func (dev *KunlunVDevices) AddResourceUsage(pod *corev1.Pod, n *device.DeviceUsage, ctr *device.ContainerDevice) error {
	n.Used++
	n.Usedcores += ctr.Usedcores
	n.Usedmem += ctr.Usedmem
	return nil
}

func (dev *KunlunVDevices) GetResourceNames() device.ResourceNames {
	return device.ResourceNames{
		ResourceCountName:  KunlunResourceVCount,
		ResourceMemoryName: KunlunResourceVMemory,
		ResourceCoreName:   "",
	}
}

func (dev *KunlunVDevices) Fit(devices []*device.DeviceUsage, request device.ContainerDeviceRequest, pod *corev1.Pod, nodeInfo *device.NodeInfo, allocated *device.PodDevices) (bool, map[string]device.ContainerDevices, string) {
	klog.V(4).InfoS("Allocating device for container request", "pod", klog.KObj(pod), "card request", request)
	tmpDevs := make(map[string]device.ContainerDevices)
	reason := make(map[string]int)

	isMutex := util.PolicyContains(util.GetGPUSchedulerPolicyByPod(device.GPUSchedulerPolicy, pod), util.GPUSchedulerPolicyMutex)
	base := FitFn(FitVXPU)
	if isMutex {
		// mutex: only idle devices are eligible, no sharing onto a used device.
		base = func(d *device.DeviceUsage, r device.ContainerDeviceRequest) bool {
			return d.Used == 0 && FitVXPU(d, r)
		}
	}
	// graghSelect decides topology from the position of a device in the slice,
	// so the uuid constraint has to be applied through fitFn rather than by
	// filtering the slice first.
	uuidMismatches := make(map[string]bool)
	fitFn := func(d *device.DeviceUsage, r device.ContainerDeviceRequest) bool {
		if !device.CheckUUID(pod.GetAnnotations(), d.ID, UseUUIDAnno, NoUseUUIDAnno, dev.CommonWord()) ||
			!device.CheckUUID(pod.GetAnnotations(), d.ID, KunlunUseUUID, KunlunNoUseUUID, dev.CommonWord()) {
			uuidMismatches[d.ID] = true
			klog.V(5).InfoS(common.CardUUIDMismatch, "pod", klog.KObj(pod), "device", d.ID)
			return false
		}
		return base(d, r)
	}
	alloc := graghSelect(devices, request, fitFn)
	if len(alloc) == 0 {
		eligible := 0
		failures := make(map[string]int)
		for _, d := range devices {
			if _, bad := uuidMismatches[d.ID]; bad {
				continue
			}
			if base(d, request) {
				eligible++
				continue
			}
			if !d.Health {
				failures[common.CardNotHealth]++
				klog.V(5).InfoS(common.CardNotHealth, "pod", klog.KObj(pod), "device", d.ID, "health", d.Health)
				continue
			}
			if d.Count > 0 && d.Used >= d.Count {
				failures[common.CardTimeSlicingExhausted]++
				klog.V(5).InfoS(common.CardTimeSlicingExhausted, "pod", klog.KObj(pod), "device", d.ID, "count", d.Count, "used", d.Used)
				continue
			}
			if isMutex && d.Used > 0 {
				failures[common.ExclusiveDeviceAllocateConflict]++
				klog.V(5).InfoS(common.ExclusiveDeviceAllocateConflict, "pod", klog.KObj(pod), "device", d.ID, "used", d.Used)
				continue
			}
			if request.Memreq+d.Usedmem > d.Totalmem {
				failures[common.CardInsufficientMemory]++
				klog.V(5).InfoS(common.CardInsufficientMemory, "pod", klog.KObj(pod), "device", d.ID, "device total memory", d.Totalmem, "device used memory", d.Usedmem, "request memory", request.Memreq)
				continue
			}
			// A used card only accepts slices of the memory size already on it.
			failures[common.CardMemoryProfileMismatch]++
			klog.V(5).InfoS(common.CardMemoryProfileMismatch, "pod", klog.KObj(pod), "device", d.ID, "device used memory", d.Usedmem, "device used", d.Used, "request memory", request.Memreq)
		}
		if uuidMismatch := len(uuidMismatches); uuidMismatch > 0 {
			reason[common.CardUUIDMismatch] += uuidMismatch
		}
		if eligible >= int(request.Nums) {
			// Enough cards fit on their own, so the failure is the topology.
			reason[common.NumaNotFit]++
			klog.V(5).InfoS(common.NumaNotFit, "pod", klog.KObj(pod), "device", devices, "request nums", request.Nums)
		} else {
			for r, n := range failures {
				reason[r] += n
			}
		}
		if len(reason) == 0 {
			reason[common.NumaNotFit]++
			klog.V(5).InfoS(common.NumaNotFit, "pod", klog.KObj(pod), "device", devices, "request nums", request.Nums)
		}
		return false, tmpDevs, common.GenReason(reason, len(devices))
	}
	for _, dev := range alloc {
		for _, val := range devices {
			if val.Index == uint(dev) {
				tmpDevs[request.Type] = append(tmpDevs[request.Type], device.ContainerDevice{
					Idx:       int(val.Index),
					UUID:      val.ID,
					Type:      request.Type,
					Usedmem:   request.Memreq,
					Usedcores: request.Coresreq,
				})
				break
			}
		}
	}
	// The webhook checks the quota at admission, but the namespace's usage can
	// change before the pod is scheduled, so check the selected devices again.
	if !device.FitPodQuota(pod, allocated, request.Type, tmpDevs[request.Type]) {
		reason[common.ResourceQuotaNotFit] += len(tmpDevs[request.Type])
		klog.V(3).InfoS(common.ResourceQuotaNotFit, "pod", klog.KObj(pod), "devices", len(tmpDevs[request.Type]), "memreq", request.Memreq)
		return false, map[string]device.ContainerDevices{}, common.GenReason(reason, len(devices))
	}
	return true, tmpDevs, ""
}

func FitVXPU(device *device.DeviceUsage, request device.ContainerDeviceRequest) bool {
	if !device.Health {
		return false
	}
	if device.Count > 0 && device.Used >= device.Count {
		return false
	}
	if request.Memreq+device.Usedmem > device.Totalmem {
		return false
	}
	if device.Used == 0 {
		return true
	}
	avgMem := device.Usedmem / device.Used
	return avgMem == request.Memreq
}
