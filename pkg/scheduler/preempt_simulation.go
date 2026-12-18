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

package scheduler

import (
	corev1 "k8s.io/api/core/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
)

type preemptionContribution struct {
	index      int
	allocation device.ContainerDevice
}

type preemptionSimulation struct {
	scheduler     *Scheduler
	pod           *corev1.Pod
	requests      device.PodDeviceRequests
	nodeName      string
	nodeRevision  uint64
	usage         *NodeUsage
	contributions map[k8stypes.UID][]preemptionContribution
	order         map[*device.PodInfo]int
}

// Only ordinary NVIDIA accounting is incremental. MIG, unknown devices,
// mask accounting and duplicate UIDs use the original reconstruction path.
func (s *Scheduler) newPreemptionSimulation(pod *corev1.Pod, requests device.PodDeviceRequests, nodeName string, pods []*device.PodInfo, gone map[k8stypes.UID]struct{}) *preemptionSimulation {
	revision := s.nodeRevision()
	names := []string{nodeName}
	usage, _, _, err := s.nodesUsageFrom(&names, pod, pods, gone)
	if err != nil || (*usage)[nodeName] == nil || revision != s.nodeRevision() {
		return nil
	}
	node := (*usage)[nodeName]
	for _, d := range node.Devices.DeviceLists {
		if d.Device == nil || d.Device.DeviceVendor != nvidia.NvidiaGPUDevice || d.Device.Mode == nvidia.MigMode {
			return nil
		}
	}
	sim := &preemptionSimulation{scheduler: s, pod: pod, requests: requests, nodeName: nodeName, nodeRevision: revision, usage: node, contributions: map[k8stypes.UID][]preemptionContribution{}, order: map[*device.PodInfo]int{}}
	seen := map[k8stypes.UID]bool{}
	for i, p := range pods {
		if p == nil || p.Pod == nil || seen[p.UID] {
			return nil
		}
		seen[p.UID] = true
		sim.order[p] = i
		if _, ok := p.Annotations[nvidia.MigAllocationsAnnotation]; ok {
			return nil
		}
		for vendor, rows := range p.Devices {
			if vendor != nvidia.NvidiaGPUDevice {
				return nil
			}
			for _, row := range rows {
				for _, allocation := range row {
					if _, ok := device.GetDevices()[allocation.Type].(device.CoreMaskAccounting); ok {
						return nil
					}
					match := -1
					for idx, d := range node.Devices.DeviceLists {
						if matchesDevice(d.Device, vendor, allocation.UUID) {
							if match != -1 {
								return nil
							}
							match = idx
						}
					}
					if match < 0 {
						return nil
					}
					sim.contributions[p.UID] = append(sim.contributions[p.UID], preemptionContribution{match, allocation})
				}
			}
		}
	}
	return sim
}

func (sim *preemptionSimulation) restore(p *device.PodInfo) func() {
	saved := map[int]*device.DeviceUsage{}
	for _, c := range sim.contributions[p.UID] {
		item := sim.usage.Devices.DeviceLists[c.index]
		if _, ok := saved[c.index]; !ok {
			saved[c.index] = item.Device.DeepCopy()
		}
		d := item.Device
		d.Used += max(c.allocation.Slots, 1)
		d.Usedmem += c.allocation.Usedmem
		d.Usedcores += c.allocation.Usedcores
		at := len(d.PodInfos)
		for i, other := range d.PodInfos {
			if sim.order[other] > sim.order[p] {
				at = i
				break
			}
		}
		d.PodInfos = append(d.PodInfos, nil)
		copy(d.PodInfos[at+1:], d.PodInfos[at:])
		d.PodInfos[at] = p
	}
	return func() {
		for idx, d := range saved {
			sim.usage.Devices.DeviceLists[idx].Device = d
		}
	}
}

// fitIfCurrent switches permanently to reconstruction when the node cache changes.
func (sim *preemptionSimulation) fitIfCurrent(pods []*device.PodInfo, gone map[k8stypes.UID]struct{}) (device.PodDevices, bool, bool) {
	if sim.nodeRevision != sim.scheduler.nodeRevision() {
		devices, fits := sim.scheduler.fitsWithout(sim.pod, sim.requests, sim.nodeName, pods, gone)
		return devices, fits, false
	}
	devices, fits := sim.fit()
	return devices, fits, true
}

func (sim *preemptionSimulation) fit() (device.PodDevices, bool) {
	nodes := map[string]*NodeUsage{sim.nodeName: sim.usage.DeepCopy()}
	scores, err := sim.scheduler.calcScoreWithOptions(&nodes, sim.requests, sim.pod, map[string]string{}, false, true)
	if err != nil || len(scores.NodeList) == 0 {
		return nil, false
	}
	return scores.NodeList[0].Devices, true
}
