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

package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/monitor/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

var errTemporaryClosed = errors.New("temporary closed")

// feedbackInterval is how often watchAndFeedback checks the lupine label and
// refreshes NVML. Tests shorten it.
var feedbackInterval = 5 * time.Second

//type hostGPUPid struct {
//	hostGPUPid int
//	mtime      uint64
//}

// UtilizationPerDevice counts the containers running on one device, grouped by
// task priority. The priority is keyed rather than used as a slice index: it is
// read from the shared memory region the device plugin mounts into the
// container read-write, so it can be any int32 and must never size an
// allocation. Keying also keeps every priority class distinct, which is what
// the checks below compare.
type UtilizationPerDevice map[int]int

func CheckBlocking(utSwitchOn map[string]UtilizationPerDevice, p int, c *nvidia.ContainerUsage) bool {
	for i := range c.Info.DeviceMax() {
		uuid := c.Info.DeviceUUID(i)
		for priority, count := range utSwitchOn[uuid] {
			if priority < p && count > 0 {
				return true
			}
		}
	}
	return false
}

// Check whether task with higher priority use GPU or there are other tasks with the same priority.
func CheckPriority(utSwitchOn map[string]UtilizationPerDevice, p int, c *nvidia.ContainerUsage) bool {
	for i := range c.Info.DeviceMax() {
		uuid := c.Info.DeviceUUID(i)
		counts, ok := utSwitchOn[uuid]
		if ok {
			for priority, count := range counts {
				if priority < p && count > 0 {
					return true
				}
			}
			if counts[p] > 1 {
				return true
			}
		}
	}
	return false
}

// Observe reads utilization and writes feedback while holding the lister lock to keep mmap
// pointers valid.
func Observe(lister *nvidia.ContainerLister) {
	terminalPods := make(map[string]struct{})
	if pods := lister.PodLister(); pods != nil {
		if listed, err := pods.List(labels.Everything()); err != nil {
			klog.Warningf("Failed to list pods for GPU priority feedback: %v", err)
		} else {
			for _, pod := range listed {
				if util.IsPodInTerminatedState(pod) {
					terminalPods[string(pod.UID)] = struct{}{}
				}
			}
		}
	}
	// Info points into mmap memory. Hold the same lock as Update, Close and
	// metrics collection through both the reads and the feedback writes.
	lister.Lock()
	defer lister.UnLock()
	utSwitchOn := map[string]UtilizationPerDevice{}
	containers := lister.ListContainers()

	for _, c := range containers {
		if _, terminal := terminalPods[c.PodUID]; terminal {
			// Clear stale feedback before the Pod disappears from the informer.
			c.Info.SetRecentKernel(0)
			c.Info.SetUtilizationSwitch(0)
			continue
		}
		recentKernel := c.Info.GetRecentKernel()
		if recentKernel > 0 {
			recentKernel--
			if recentKernel > 0 {
				for i := range c.Info.DeviceMax() {
					//for _, devuuid := range val.sr.uuids {
					// Null device condition
					if !c.Info.IsValidUUID(i) {
						continue
					}
					uuid := c.Info.DeviceUUID(i)
					p := c.Info.GetPriority()
					if p < 0 {
						continue
					}
					if utSwitchOn[uuid] == nil {
						utSwitchOn[uuid] = UtilizationPerDevice{}
					}
					utSwitchOn[uuid][p]++
				}
			}
			c.Info.SetRecentKernel(recentKernel)
		}
	}
	for idx, c := range containers {
		if _, terminal := terminalPods[c.PodUID]; terminal {
			continue
		}
		priority := c.Info.GetPriority()
		recentKernel := c.Info.GetRecentKernel()
		utilizationSwitch := c.Info.GetUtilizationSwitch()
		if CheckBlocking(utSwitchOn, priority, c) {
			if recentKernel >= 0 {
				klog.V(5).Infof("utSwitchon=%v", utSwitchOn)
				klog.V(5).Infof("Setting Blocking to on %v", idx)
				c.Info.SetRecentKernel(-1)
			}
		} else {
			if recentKernel < 0 {
				klog.V(5).Infof("utSwitchon=%v", utSwitchOn)
				klog.V(5).Infof("Setting Blocking to off %v", idx)
				c.Info.SetRecentKernel(0)
			}
		}
		if CheckPriority(utSwitchOn, priority, c) {
			if utilizationSwitch != 1 {
				klog.V(5).Infof("utSwitchon=%v", utSwitchOn)
				klog.V(5).Infof("Setting UtilizationSwitch to on %v", idx)
				c.Info.SetUtilizationSwitch(1)
			}
		} else {
			if utilizationSwitch != 0 {
				klog.V(5).Infof("utSwitchon=%v", utSwitchOn)
				klog.V(5).Infof("Setting UtilizationSwitch to off %v", idx)
				c.Info.SetUtilizationSwitch(0)
			}
		}
	}
}

func watchAndFeedback(ctx context.Context, lister *nvidia.ContainerLister, migLockSignal <-chan struct{}, lockExistFn func() bool) error {
	klog.Info("Starting watchAndFeedback")
	var nvmlOn bool
	shutdownNVML := func() {
		if !nvmlOn {
			return
		}
		nvml.Shutdown()
		nvmlOn = false
	}
	defer shutdownNVML()

	// Catches a lock already held on restart, mid-apply.
	if lockExistFn() {
		klog.Info("MIG apply lock file already present")
		return errTemporaryClosed
	}

	ticker := time.NewTicker(feedbackInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			klog.Info("Shutting down watchAndFeedback")
			return nil
		case _, ok := <-migLockSignal:
			if !ok {
				klog.Info("MIG apply lock watcher closed")
				return nil
			}
			if lockExistFn() {
				klog.Info("Received MIG apply lock file")
				return errTemporaryClosed
			}

		case <-ticker.C:
			// A chart-managed lupine server's local NVML view has no remote
			// client attribution. Publishing that partial picture is worse
			// than publishing nothing, so drop NVML until the label goes away.
			if lister.OnLupineServer(ctx) {
				shutdownNVML()
				continue
			}
			if !nvmlOn {
				if nvret := nvml.Init(); nvret != nvml.SUCCESS {
					return fmt.Errorf("failed to initialize NVML: %s", nvml.ErrorString(nvret))
				}
				nvmlOn = true
			}
			if err := lister.Update(); err != nil {
				klog.Errorf("Failed to update container list: %v", err)
				continue
			}
			Observe(lister)
		}
	}
}
