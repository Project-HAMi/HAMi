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

package cambricon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
)

const (
	CambriconMLUDevice     = "MLU"
	CambriconMLUCommonWord = "MLU"
	// MLUModelLabel is published by cambricon-k8s-device-plugin v2.0.20 and later
	// when --node-label is enabled. See:
	// https://github.com/Cambricon/cambricon-k8s-device-plugin/blob/v2.0.20/device-plugin/README.md#mlu-device-label-management
	MLUModelLabel     = "Model"
	MluMemSplitLimit  = "CAMBRICON_SPLIT_MEMS"
	MluMemSplitIndex  = "CAMBRICON_SPLIT_VISIBLE_DEVICES"
	MluMemSplitEnable = "CAMBRICON_SPLIT_ENABLE"
	MLUInUse          = "cambricon.com/use-mlutype"
	MLUNoUse          = "cambricon.com/nouse-mlutype"
	// MLUUseUUID annotation specifies a comma-separated list of MLU UUIDs to use.
	MLUUseUUID = "cambricon.com/use-gpuuuid"
	// MLUNoUseUUID annotation specifies a comma-separated list of MLU UUIDs to exclude.
	MLUNoUseUUID          = "cambricon.com/nouse-gpuuuid"
	DsmluLockTime         = "cambricon.com/dsmlu.lock"
	DsmluProfile          = "CAMBRICON_DSMLU_PROFILE"
	DsmluResourceAssigned = "CAMBRICON_DSMLU_ASSIGNED"
	// DsmluProfileAndInstance is written by the device plugin, which destroys
	// the sMLU instance it names when the pod is deleted.
	DsmluProfileAndInstance = "CAMBRICON_DSMLU_PROFILE_INSTANCE"
	// MemoryFactor converts the vmemory unit used in the pod spec into the MiB
	// HAMi accounts internally. One cambricon.com/mlu.smlu.vmemory is 256 MiB.
	MemoryFactor = 256
)

// The resource names come from the device configuration; InitMLUDevice sets them.
var (
	MLUResourceCount  = "cambricon.com/mlu"
	MLUResourceMemory = "cambricon.com/mlu.smlu.vmemory"
	MLUResourceCores  = "cambricon.com/mlu.smlu.vcore"
)

type CambriconConfig struct {
	ResourceCountName  string `yaml:"resourceCountName"`
	ResourceMemoryName string `yaml:"resourceMemoryName"`
	ResourceCoreName   string `yaml:"resourceCoreName"`
}

type CambriconDevices struct {
}

func InitMLUDevice(config CambriconConfig) *CambriconDevices {
	MLUResourceCount = config.ResourceCountName
	MLUResourceMemory = config.ResourceMemoryName
	MLUResourceCores = config.ResourceCoreName
	_, ok := device.InRequestDevices[CambriconMLUDevice]
	if !ok {
		device.InRequestDevices[CambriconMLUDevice] = "hami.io/cambricon-mlu-devices-to-allocate"
		device.SupportDevices[CambriconMLUDevice] = "hami.io/cambricon-mlu-devices-allocated"
	}
	return &CambriconDevices{}
}

func (dev *CambriconDevices) CommonWord() string {
	return CambriconMLUCommonWord
}

// errNodeLocked reports that another pod holds the node lock.
var errNodeLocked = errors.New("node lock held")

// dsmluLockTimeout is how long a lock is honored when its holder never
// releases it.
const dsmluLockTimeout = 2 * time.Minute

// nodeLockState serializes this scheduler's lock operations on one node and
// records which pod took the lock and the value it wrote, so that a pod only
// ever releases its own lock.
type nodeLockState struct {
	mu    sync.Mutex
	owner string
	value string
}

var (
	nodeLockStatesMu sync.Mutex
	nodeLockStates   = map[string]*nodeLockState{}
)

func getNodeLockState(nodeName string) *nodeLockState {
	nodeLockStatesMu.Lock()
	defer nodeLockStatesMu.Unlock()
	st, ok := nodeLockStates[nodeName]
	if !ok {
		st = &nodeLockState{}
		nodeLockStates[nodeName] = st
	}
	return st
}

func lockOwner(p *corev1.Pod) string {
	if p.UID != "" {
		return string(p.UID)
	}
	return p.Namespace + "/" + p.Name
}

// LockNode sets cambricon.com/dsmlu.lock, which the Cambricon device plugin
// removes after it allocates the pod's dynamic sMLU. The node passed in comes
// from the informer cache and may not show a lock that was just taken, so the
// lock is checked on the live node, and the patch carries the resourceVersion
// that was read so that it cannot overwrite a lock set in between.
func (dev *CambriconDevices) LockNode(n *corev1.Node, p *corev1.Pod) error {
	if !device.PodRequiresDevice(dev, p) {
		return nil
	}
	st := getNodeLockState(n.Name)
	st.mu.Lock()
	defer st.mu.Unlock()

	ctx := context.Background()
	err := retry.OnError(retry.DefaultBackoff, func(err error) bool {
		return !errors.Is(err, errNodeLocked)
	}, func() error {
		node, err := client.GetClient().CoreV1().Nodes().Get(ctx, n.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if held, ok := node.Annotations[DsmluLockTime]; ok {
			lockTime, err := time.Parse(time.RFC3339, held)
			if err != nil {
				return fmt.Errorf("node %s has an invalid lock %q: %w", n.Name, held, errNodeLocked)
			}
			if time.Since(lockTime) <= dsmluLockTimeout {
				return fmt.Errorf("node %s has been locked within 2 minutes: %w", n.Name, errNodeLocked)
			}
			klog.InfoS("Node lock expired", "node", n.Name, "lockTime", lockTime)
		}
		value := time.Now().Format(time.RFC3339)
		patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
			"annotations":     map[string]string{DsmluLockTime: value},
			"resourceVersion": node.ResourceVersion,
		}})
		if err != nil {
			return fmt.Errorf("marshal node lock patch: %w", err)
		}
		// Record the lock before the patch: a lost response can still leave it applied.
		st.owner, st.value = lockOwner(p), value
		_, err = client.GetClient().CoreV1().Nodes().Patch(ctx, n.Name, types.MergePatchType, patch, metav1.PatchOptions{})
		return err
	})
	if err != nil {
		return err
	}
	klog.InfoS("Node lock set", "node", n.Name, "pod", klog.KObj(p))
	return nil
}

// ReleaseNodeLock removes the lock only when p took it and it still has the
// value p wrote. Bind calls this for every backend when it fails, including
// when LockNode failed because another pod holds the lock, so it must leave
// locks it does not own alone. A lock left behind expires after
// dsmluLockTimeout.
func (dev *CambriconDevices) ReleaseNodeLock(n *corev1.Node, p *corev1.Pod) error {
	if !device.PodRequiresDevice(dev, p) {
		return nil
	}
	st := getNodeLockState(n.Name)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.owner == "" || st.owner != lockOwner(p) {
		klog.V(4).InfoS("Node lock not held by this pod", "node", n.Name, "pod", klog.KObj(p))
		return nil
	}

	ctx := context.Background()
	err := retry.OnError(retry.DefaultBackoff, func(error) bool { return true }, func() error {
		node, err := client.GetClient().CoreV1().Nodes().Get(ctx, n.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if node.Annotations[DsmluLockTime] != st.value {
			// The device plugin already removed it, or it expired and
			// another pod took it.
			return nil
		}
		patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
			"annotations":     map[string]any{DsmluLockTime: nil},
			"resourceVersion": node.ResourceVersion,
		}})
		if err != nil {
			return fmt.Errorf("marshal node lock patch: %w", err)
		}
		_, err = client.GetClient().CoreV1().Nodes().Patch(ctx, n.Name, types.MergePatchType, patch, metav1.PatchOptions{})
		return err
	})
	if err != nil {
		return fmt.Errorf("release node lock on %s: %w", n.Name, err)
	}
	st.owner, st.value = "", ""
	klog.InfoS("Node lock released", "node", n.Name, "pod", klog.KObj(p))
	return nil
}

func (dev *CambriconDevices) NodeCleanUp(nn string) error {
	return nil
}

func (dev *CambriconDevices) CheckHealth(devType string, n *corev1.Node) (bool, bool) {
	if n == nil {
		return false, false
	}
	// Cards are derived from the core resource, which is what the plugin publishes.
	coreQty := n.Status.Allocatable[corev1.ResourceName(MLUResourceCores)]
	memQty := n.Status.Capacity[corev1.ResourceName(MLUResourceMemory)]
	capacityQty := n.Status.Capacity[corev1.ResourceName(MLUResourceCores)]
	cores := coreQty.Value()
	mem := memQty.Value()
	capacityCores := capacityQty.Value()
	cards := int64(0)
	if cores > 0 {
		// GetNodeDevices keeps a remainder as its own card: 150 core units are 2 cards.
		cards = (cores + 99) / 100
	}
	label := ""
	if n.Labels != nil {
		label = n.Labels[MLUModelLabel]
	}
	return device.AllocatableHealth(devType, n.Name, cores, cards, fmt.Sprintf("%s\n%d\n%d", label, mem, capacityCores))
}

func (dev *CambriconDevices) GetNodeDevices(n corev1.Node) ([]*device.DeviceInfo, error) {
	nodedevices := []*device.DeviceInfo{}
	i := 0
	cards, ok := n.Status.Capacity.Name(corev1.ResourceName(MLUResourceCores), resource.DecimalSI).AsInt64()
	if !ok || cards == 0 {
		return []*device.DeviceInfo{}, fmt.Errorf("device not found %s", MLUResourceCores)
	}
	memoryTotal, _ := n.Status.Capacity.Name(corev1.ResourceName(MLUResourceMemory), resource.DecimalSI).AsInt64()
	mluType := strings.TrimSpace(n.Labels[MLUModelLabel])
	if !strings.Contains(strings.ToUpper(mluType), CambriconMLUDevice) {
		mluType = CambriconMLUDevice
	}
	for int64(i)*100 < cards {
		nodedevices = append(nodedevices, &device.DeviceInfo{
			Index:        uint(i),
			ID:           n.Name + "-cambricon-mlu-" + fmt.Sprint(i),
			Count:        100,
			Devmem:       memoryTotal * MemoryFactor * 100 / cards,
			Devcore:      100,
			Type:         mluType,
			Numa:         0,
			Health:       true,
			DeviceVendor: CambriconMLUCommonWord,
		})
		i++
	}
	return nodedevices, nil
}

func (dev *CambriconDevices) AssertNuma(annos map[string]string) bool {
	return false
}

func (dev *CambriconDevices) MutateAdmission(ctr *corev1.Container, p *corev1.Pod) (bool, error) {
	count, ok := ctr.Resources.Limits[corev1.ResourceName(MLUResourceCount)]
	if (ok || requestsSmlu(ctr)) && p != nil {
		// The device plugin creates one dynamic sMLU per pod, from the one
		// profile PatchAnnotations writes, and refuses a pod in which more
		// than one container asks for MLU cores or memory. Say so here
		// instead of letting the pod fail on its node.
		if n := smluContainers(p); n > 1 {
			return ok, fmt.Errorf("only one container in a pod can request Cambricon MLU memory or cores, but %d do", n)
		}
		for i := range p.Spec.InitContainers {
			if c := &p.Spec.InitContainers[i]; requestsSmlu(c) {
				return ok, fmt.Errorf("init container %s cannot request Cambricon MLU memory or cores", c.Name)
			}
		}
		// Memory and cores without a count allocate nothing. Beside a container
		// that gets an MLU, the plugin would still handle the pod.
		if count.Value() > 0 {
			for i := range p.Spec.Containers {
				c := &p.Spec.Containers[i]
				if n := c.Resources.Limits[corev1.ResourceName(MLUResourceCount)]; requestsSmlu(c) && n.Value() <= 0 {
					return ok, fmt.Errorf("container %s requests Cambricon MLU memory or cores without %s", c.Name, MLUResourceCount)
				}
			}
		}
	}
	return ok, nil
}

// requestsSmlu reports whether ctr asks for MLU memory or cores, the way the
// device plugin tells a dynamic sMLU request apart.
func requestsSmlu(ctr *corev1.Container) bool {
	for _, name := range []string{MLUResourceMemory, MLUResourceCores} {
		if q, ok := ctr.Resources.Limits[corev1.ResourceName(name)]; ok && q.Value() > 0 {
			return true
		}
	}
	return false
}

// smluContainers counts the containers of p that ask for a dynamic sMLU. Like
// the device plugin, it leaves out the init containers.
func smluContainers(p *corev1.Pod) int {
	n := 0
	for i := range p.Spec.Containers {
		if requestsSmlu(&p.Spec.Containers[i]) {
			n++
		}
	}
	return n
}

func (dev *CambriconDevices) checkType(annos map[string]string, d device.DeviceUsage, n device.ContainerDeviceRequest) (bool, bool, bool) {
	if strings.Compare(n.Type, CambriconMLUDevice) == 0 {
		model := strings.TrimSpace(d.Type)
		constrained := strings.TrimSpace(annos[MLUInUse]) != "" || strings.TrimSpace(annos[MLUNoUse]) != ""
		if constrained && (model == "" || strings.EqualFold(model, CambriconMLUDevice)) {
			return true, false, false
		}
		return true, device.CheckType(annos, d.Type, MLUInUse, MLUNoUse), false
	}
	return false, false, false
}

func (dev *CambriconDevices) GenerateResourceRequests(ctr *corev1.Container) (device.ContainerDeviceRequest, error) {
	klog.Info("Start to count mlu devices for container ", ctr.Name)
	mluResourceCount := corev1.ResourceName(MLUResourceCount)
	mluResourceMem := corev1.ResourceName(MLUResourceMemory)
	mluResourceCores := corev1.ResourceName(MLUResourceCores)
	for idx, val := range ctr.Resources.Limits {
		klog.Infoln("idx=", idx, "val=", val, ctr.Resources.Limits[mluResourceMem])
	}
	v, ok := ctr.Resources.Limits[mluResourceCount]
	if !ok {
		v, ok = ctr.Resources.Requests[mluResourceCount]
	}
	if ok {
		if n, ok := v.AsInt64(); ok {
			if n == 0 {
				// An explicit zero count means no device is requested,
				// not an invalid request. See the nvidia backend.
				return device.ContainerDeviceRequest{}, nil
			}
			if n < 0 {
				klog.ErrorS(nil, "cambricon device count request is out of range", "container", ctr.Name, "request", n)
				return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "cambricon", Reason: fmt.Sprintf("device count %d is out of range", n)}
			}
			klog.Info("Found cambricon devices")
			if n > 1 {
				// The plugin gives a count above 1 whole MLUs and ignores the
				// memory and core values, so skip validating them and take the
				// whole device. A declared memory still counts toward quota.
				req := device.ContainerDeviceRequest{
					Nums:             n,
					Type:             CambriconMLUDevice,
					MemPercentagereq: 100,
					Coresreq:         100,
				}
				mem, ok := ctr.Resources.Limits[mluResourceMem]
				if !ok {
					mem, ok = ctr.Resources.Requests[mluResourceMem]
				}
				if memnums, parsed := mem.AsInt64(); ok && parsed && memnums > 0 && memnums <= math.MaxInt64/int64(MemoryFactor) {
					req.Memreq = memnums * int64(MemoryFactor)
				}
				return req, nil
			}
			memnum := 0
			mem, ok := ctr.Resources.Limits[mluResourceMem]
			if !ok {
				mem, ok = ctr.Resources.Requests[mluResourceMem]
			}
			klog.Infoln("mluResourceMem", mem, "ok=", ok, "memoryname=", mluResourceMem)
			if ok {
				memnums, parsed := mem.AsInt64()
				klog.Infoln("mluResourceMem", mem, memnums)
				if !parsed || memnums < 0 || memnums > math.MaxInt64/int64(MemoryFactor) {
					klog.ErrorS(nil, "cambricon memory request is not a non-negative integer or overflows after applying the memory factor",
						"container", ctr.Name)
					return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "cambricon", Reason: fmt.Sprintf("memory request %s is not a non-negative integer or overflows after applying the memory factor", mem.String())}
				}
				memnum = int(memnums) * MemoryFactor
			}
			corenum := int64(100)
			core, ok := ctr.Resources.Limits[mluResourceCores]
			if !ok {
				core, ok = ctr.Resources.Requests[mluResourceCores]
			}
			if ok {
				corenums, ok := core.AsInt64()
				if !ok || corenums < 0 || corenums > 100 {
					klog.ErrorS(nil, "cambricon core request is out of range (must be 0-100)", "container", ctr.Name, "request", core.String())
					return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "cambricon", Reason: fmt.Sprintf("core request %s is out of range (must be 0-100)", core.String())}
				}
				corenum = corenums
			}

			mempnum := 0
			if memnum == 0 {
				mempnum = 100
			}

			return device.ContainerDeviceRequest{
				Nums:             n,
				Type:             CambriconMLUDevice,
				Memreq:           int64(memnum),
				MemPercentagereq: int64(mempnum),
				Coresreq:         corenum,
			}, nil
		}
		// A quantity the apiserver accepts as an integer can still be too
		// large for int64 (1Ei, 1e19). Falling through would report the
		// container as device-less, which is the fail-open this change
		// exists to remove.
		klog.ErrorS(nil, "cambricon device count request is not a plain integer", "container", ctr.Name, "request", v.String())
		return device.ContainerDeviceRequest{}, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "cambricon", Reason: fmt.Sprintf("device count %s is not a plain integer", v.String())}
	}
	return device.ContainerDeviceRequest{
		Nums: 0,
	}, nil
}

// profileDevices returns the devices of the container the pod's one dynamic
// sMLU is for. A container with whole MLUs can come before it, so the first
// allocation is only used when no regular container asks for an sMLU. If the
// one that asks got no device, there is no profile to write.
func profileDevices(pod *corev1.Pod, devlist device.PodSingleDevice) device.ContainerDevices {
	for i := range pod.Spec.Containers {
		// devlist lists the init containers first.
		idx := len(pod.Spec.InitContainers) + i
		if requestsSmlu(&pod.Spec.Containers[i]) && idx < len(devlist) {
			return devlist[idx]
		}
	}
	for _, ctrdevs := range devlist {
		if len(ctrdevs) > 0 {
			return ctrdevs
		}
	}
	return nil
}

func (dev *CambriconDevices) PatchAnnotations(pod *corev1.Pod, annoinput *map[string]string, pd device.PodDevices) map[string]string {
	devlist, ok := pd[CambriconMLUDevice]
	if ok && len(devlist) > 0 {
		(*annoinput)[DsmluResourceAssigned] = "false"
		if ctrdevs := profileDevices(pod, devlist); len(ctrdevs) > 0 {
			d := ctrdevs[0]
			(*annoinput)[DsmluProfile] = fmt.Sprintf("%d_%d_%d", d.Idx, d.Usedcores, d.Usedmem/256)
		}
		deviceStr := device.EncodePodSingleDevice(devlist)
		(*annoinput)[device.InRequestDevices[CambriconMLUDevice]] = deviceStr
		(*annoinput)[device.SupportDevices[CambriconMLUDevice]] = deviceStr
		klog.V(5).Infof("pod add notation key [%s], values is [%s]", device.InRequestDevices[CambriconMLUDevice], deviceStr)
		klog.V(5).Infof("pod add notation key [%s], values is [%s]", device.SupportDevices[CambriconMLUDevice], deviceStr)
		return *annoinput
	}
	return *annoinput
}

func (dev *CambriconDevices) ScoreNode(node *corev1.Node, podDevices device.PodSingleDevice, previous []*device.DeviceUsage, policy string) float32 {
	return 0
}

func (dev *CambriconDevices) AddResourceUsage(pod *corev1.Pod, n *device.DeviceUsage, ctr *device.ContainerDevice) error {
	n.Used++
	n.Usedcores += ctr.Usedcores
	n.Usedmem += ctr.Usedmem
	return nil
}

func (cam *CambriconDevices) Fit(devices []*device.DeviceUsage, request device.ContainerDeviceRequest, pod *corev1.Pod, nodeInfo *device.NodeInfo, allocated *device.PodDevices) (bool, map[string]device.ContainerDevices, string) {
	k := request
	originReq := k.Nums
	prevnuma := -1
	klog.InfoS("Allocating device for container request", "pod", klog.KObj(pod), "card request", k)
	var tmpDevs map[string]device.ContainerDevices
	tmpDevs = make(map[string]device.ContainerDevices)
	reason := make(map[string]int)
	if k.Coresreq > 100 || k.Coresreq < 0 {
		klog.ErrorS(nil, "core limit out of range (must be 0-100)", "pod", klog.KObj(pod), "coresreq", k.Coresreq)
		return false, tmpDevs, "core limit out of range"
	}
	isMutex := util.PolicyContains(util.GetGPUSchedulerPolicyByPod(device.GPUSchedulerPolicy, pod), util.GPUSchedulerPolicyMutex)
	for i, v := range slices.Backward(devices) {
		dev := v
		klog.V(4).InfoS("scoring pod", "pod", klog.KObj(pod), "device", dev.ID, "Memreq", k.Memreq, "MemPercentagereq", k.MemPercentagereq, "Coresreq", k.Coresreq, "Nums", k.Nums, "device index", i)
		if !dev.Health {
			reason[common.CardNotHealth]++
			klog.V(5).InfoS(common.CardNotHealth, "pod", klog.KObj(pod), "device", dev.ID, "health", dev.Health)
			continue
		}
		_, found, numa := cam.checkType(pod.GetAnnotations(), *dev, k)
		if !found {
			reason[common.CardTypeMismatch]++
			klog.V(5).InfoS(common.CardTypeMismatch, "pod", klog.KObj(pod), "device", dev.ID, dev.Type, k.Type)
			continue
		}
		if numa && prevnuma != dev.Numa {
			if k.Nums != originReq {
				reason[common.NumaNotFit] += len(tmpDevs[k.Type])
				klog.V(5).InfoS(common.NumaNotFit, "pod", klog.KObj(pod), "device", dev.ID, "k.nums", k.Nums, "numa", numa, "prevnuma", prevnuma, "device numa", dev.Numa)
			}
			k.Nums = originReq
			prevnuma = dev.Numa
			tmpDevs = make(map[string]device.ContainerDevices)
		}
		if !device.CheckUUID(pod.GetAnnotations(), dev.ID, MLUUseUUID, MLUNoUseUUID, cam.CommonWord()) {
			reason[common.CardUUIDMismatch]++
			klog.V(5).InfoS(common.CardUUIDMismatch, "pod", klog.KObj(pod), "device", dev.ID, "current device info is:", *dev)
			continue
		}

		memreq := int64(0)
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
		if k.Memreq > 0 {
			memreq = k.Memreq
		}
		if k.MemPercentagereq != 101 && k.Memreq == 0 {
			//This incurs an issue
			memreq = dev.Totalmem * k.MemPercentagereq / 100
		}
		if originReq > 1 {
			// The plugin gives a count above 1 whole MLUs, so both the
			// allocation and the quota take the whole card.
			memreq = dev.Totalmem
		}
		candidate := device.ContainerDevice{UUID: dev.ID, Type: CambriconMLUDevice, Usedmem: memreq, Usedcores: k.Coresreq}
		if !device.FitPodQuota(pod, allocated, CambriconMLUDevice, tmpDevs[CambriconMLUDevice], candidate) {
			reason[common.ResourceQuotaNotFit]++
			klog.V(3).InfoS(common.ResourceQuotaNotFit, "pod", pod.Name, "memreq", memreq, "coresreq", k.Coresreq)
			continue
		}
		if dev.Totalmem-dev.Usedmem < memreq {
			reason[common.CardInsufficientMemory]++
			klog.V(5).InfoS(common.CardInsufficientMemory, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "device total memory", dev.Totalmem, "device used memory", dev.Usedmem, "request memory", memreq)
			continue
		}
		if dev.Totalcore-dev.Usedcores < k.Coresreq {
			reason[common.CardInsufficientCore]++
			klog.V(5).InfoS(common.CardInsufficientCore, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "device total core", dev.Totalcore, "device used core", dev.Usedcores, "request cores", k.Coresreq)
			continue
		}
		// Coresreq=100 indicates it want this card exclusively
		if dev.Totalcore == 100 && k.Coresreq == 100 && dev.Used > 0 {
			reason[common.ExclusiveDeviceAllocateConflict]++
			klog.V(5).InfoS(common.ExclusiveDeviceAllocateConflict, "pod", klog.KObj(pod), "device", dev.ID, "device index", i, "used", dev.Used)
			continue
		}
		// You can't allocate core=0 job to an already full GPU
		if dev.Totalcore != 0 && dev.Usedcores == dev.Totalcore && k.Coresreq == 0 {
			reason[common.CardComputeUnitsExhausted]++
			klog.V(5).InfoS(common.CardComputeUnitsExhausted, "pod", klog.KObj(pod), "device", dev.ID, "device index", i)
			continue
		}

		if k.Nums > 0 {
			klog.V(5).InfoS("find fit device", "pod", klog.KObj(pod), "device", dev.ID)
			k.Nums--
			tmpDevs[k.Type] = append(tmpDevs[k.Type], device.ContainerDevice{
				Idx:       int(dev.Index),
				UUID:      dev.ID,
				Type:      k.Type,
				Usedmem:   memreq,
				Usedcores: k.Coresreq,
			})
		}
		if k.Nums == 0 {
			klog.V(4).InfoS("device allocate success", "pod", klog.KObj(pod), "allocate device", tmpDevs)
			return true, tmpDevs, ""
		}
	}
	if len(tmpDevs[k.Type]) > 0 {
		reason[common.AllocatedCardsInsufficientRequest] = len(tmpDevs[k.Type])
		klog.V(5).InfoS(common.AllocatedCardsInsufficientRequest, "pod", klog.KObj(pod), "request", originReq, "allocated", len(tmpDevs[k.Type]))
	}
	return false, tmpDevs, common.GenReason(reason, len(devices))
}

func (dev *CambriconDevices) GetResourceNames() device.ResourceNames {
	return device.ResourceNames{
		ResourceCountName:  MLUResourceCount,
		ResourceMemoryName: MLUResourceMemory,
		ResourceCoreName:   MLUResourceCores,
		MemoryFactor:       MemoryFactor,
	}
}
