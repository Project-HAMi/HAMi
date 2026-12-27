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

package nvidia

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	nv "github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// memoryNotAvailable is NVML_VALUE_NOT_AVAILABLE as a process memory figure.
const memoryNotAvailable = uint64(math.MaxUint64)

// CgroupMemoryUsage is the memory a container uses on one of its GPUs and the
// hard limit it was allocated there, both in bytes.
type CgroupMemoryUsage struct {
	Pod       *corev1.Pod
	Container string
	// Index is the position of the GPU in the container's allocation.
	Index       int
	UUID        string
	Used, Limit uint64
}

// cgroupContainer is a running container with GPUs that HAMi-core does not
// report.
type cgroupContainer struct {
	pod             *corev1.Pod
	name, runtimeID string
	devices         device.ContainerDevices
}

// key matches the keys of ContainerLister.containers.
func (c cgroupContainer) key() string { return string(c.pod.UID) + "_" + c.name }

// owner is what cgroupOwners finds in the cgroup of the container's processes.
func (c cgroupContainer) owner() cgroupOwner {
	return cgroupOwner{pod: string(c.pod.UID), container: c.runtimeID}
}

// CgroupMemoryUsages reads the GPU memory of the containers the cgroup backend
// shares by time-slicing. HAMi-core does not run in them, so Update finds no
// cache file to map. The usage is summed from the processes NVML lists on each
// GPU. Containers in monitored, keyed "{podUID}_{containerName}", are reported
// already and skipped. What cannot be read is omitted and returned as an error,
// never as a false zero. Callers must not hold Lock.
func (l *ContainerLister) CgroupMemoryUsages(pods []*corev1.Pod, monitored map[string]struct{}) ([]CgroupMemoryUsage, error) {
	containers := l.unmonitoredContainers(pods, monitored)
	if len(containers) == 0 {
		return nil, nil
	}
	// The last known registration still tells the mode of the GPUs.
	registered, registryErr := l.registeredDevices()
	containers = slices.DeleteFunc(containers, func(c cgroupContainer) bool { return !timeSlicedCgroup(c.devices, registered) })
	if len(containers) == 0 {
		return nil, registryErr
	}
	if err := requireHostPIDNamespace(); err != nil {
		return nil, errors.Join(registryErr, err)
	}
	lib := nvml.New()
	if ret := lib.Init(); ret != nvml.SUCCESS {
		return nil, errors.Join(registryErr, fmt.Errorf("NVML init: %v", ret))
	}
	defer lib.Shutdown()
	usages, err := readCgroupMemory(lib.DeviceGetHandleByUUID, "/proc", containers)
	return usages, errors.Join(registryErr, err)
}

// unmonitoredContainers returns the running containers with NVIDIA GPUs that
// are not in monitored and that HAMi-core will not report later.
func (l *ContainerLister) unmonitoredContainers(pods []*corev1.Pod, monitored map[string]struct{}) []cgroupContainer {
	var containers []cgroupContainer
	for _, pod := range pods {
		if util.IsPodInTerminatedState(pod) {
			continue
		}
		allocations, err := decodeNvidiaAllocations(pod)
		if err != nil {
			klog.V(4).InfoS("Failed to decode GPU allocation", "pod", klog.KObj(pod), "err", err)
			continue
		}
		for i, devices := range allocations[nv.NvidiaGPUDevice] {
			name, ok := containerNameByIndex(pod, i)
			if !ok || len(devices) == 0 {
				continue
			}
			status := containerStatus(pod, name)
			if status == nil || status.State.Running == nil {
				continue
			}
			_, id, ok := strings.Cut(status.ContainerID, "://")
			if !ok || !runtimeContainerID.MatchString(id) {
				continue
			}
			c := cgroupContainer{pod: pod, name: name, runtimeID: id, devices: devices}
			if _, ok := monitored[c.key()]; ok {
				continue
			}
			// The device plugin creates this directory for HAMi-core, which
			// writes its cache there only once the container uses the GPU.
			if _, err := os.Stat(filepath.Join(l.containerPath, c.key())); err == nil {
				continue
			}
			containers = append(containers, c)
		}
	}
	return containers
}

// timeSlicedCgroup reports whether the cgroup backend shares every one of the
// GPUs by time-slicing. mps-v3 does not qualify, because its clients run
// through a host MPS server.
func timeSlicedCgroup(devices device.ContainerDevices, registered map[string]*device.DeviceInfo) bool {
	for _, d := range devices {
		info := registered[d.UUID]
		if info == nil || info.Mode != nv.CgroupMode {
			return false
		}
		compute, _ := info.CustomInfo[nv.CgroupComputeModeKey].(string)
		if compute != "" && compute != nv.CgroupComputeTimeSlicing {
			return false
		}
	}
	return true
}

// ownerMemory is the memory the processes of one cgroup owner use on a GPU.
type ownerMemory struct {
	bytes uint64
	// unknown is set when NVML does not report the memory of a process.
	unknown bool
}

// readCgroupMemory sums, for each container and GPU, the memory of the
// processes NVML lists on the GPU whose cgroup names the container. Usage that
// was read is returned along with the errors.
func readCgroupMemory(lookup func(string) (nvml.Device, nvml.Return), procRoot string, containers []cgroupContainer) ([]CgroupMemoryUsage, error) {
	type gpu struct {
		owners map[cgroupOwner]ownerMemory
		err    error
	}
	gpus := map[string]gpu{}
	// visible is only read for a container without a process on a GPU.
	var visible map[cgroupOwner]struct{}
	var visibleErr error
	var usages []CgroupMemoryUsage
	var errs []error
	for _, c := range containers {
		for i, d := range c.devices {
			g, ok := gpus[d.UUID]
			if !ok {
				if dev, ret := lookup(d.UUID); ret != nvml.SUCCESS {
					g.err = fmt.Errorf("GPU lookup: %v", ret)
				} else {
					g.owners, g.err = gpuMemoryByOwner(dev, procRoot)
				}
				gpus[d.UUID] = g
				if g.err != nil {
					errs = append(errs, fmt.Errorf("GPU %s: %w", d.UUID, g.err))
				}
			}
			if g.err != nil {
				continue
			}
			memory, found := g.owners[c.owner()]
			if memory.unknown {
				errs = append(errs, fmt.Errorf("container %s in Pod %s/%s, GPU %s: NVML does not report the memory of its process", c.name, c.pod.Namespace, c.pod.Name, d.UUID))
				continue
			}
			if !found {
				// Zero is only true when procfs shows the container's processes.
				// Otherwise procfs hides them or their cgroup paths have a layout
				// the parser does not know.
				if visible == nil && visibleErr == nil {
					if visible, visibleErr = procfsOwners(procRoot); visibleErr != nil {
						errs = append(errs, visibleErr)
					}
				}
				if visibleErr != nil {
					continue
				}
				if _, ok := visible[c.owner()]; !ok {
					errs = append(errs, fmt.Errorf("container %s in Pod %s/%s: no process found in procfs", c.name, c.pod.Namespace, c.pod.Name))
					continue
				}
			}
			usages = append(usages, CgroupMemoryUsage{
				Pod: c.pod, Container: c.name, Index: i, UUID: d.UUID,
				Used: memory.bytes, Limit: uint64(d.Usedmem) << 20,
			})
		}
	}
	return usages, errors.Join(errs...)
}

// gpuMemoryByOwner sums the memory of the processes on a GPU by their cgroup
// owners. A process that cannot be attributed fails the whole GPU, because a
// partial sum would be wrong.
func gpuMemoryByOwner(dev nvml.Device, procRoot string) (map[cgroupOwner]ownerMemory, error) {
	processes, err := gpuProcessMemory(dev)
	if err != nil {
		return nil, err
	}
	owners := map[cgroupOwner]ownerMemory{}
	for pid, used := range processes {
		p, err := readGPUProcess(procRoot, pid)
		if processExited(err) {
			current, err := gpuProcessMemory(dev)
			if err != nil {
				return nil, err
			}
			if _, listed := current[pid]; listed {
				return nil, fmt.Errorf("PID %d is on the GPU but not visible in procfs", pid)
			}
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("PID %d: %w", pid, err)
		}
		// cgroup v1 repeats the owner on one line per controller.
		counted := map[cgroupOwner]bool{}
		for _, owner := range p.owners {
			if counted[owner] {
				continue
			}
			counted[owner] = true
			memory := owners[owner]
			if used == memoryNotAvailable {
				memory.unknown = true
			} else {
				memory.bytes += used
			}
			owners[owner] = memory
		}
	}
	return owners, nil
}

// procfsOwners returns the cgroup owners of every process in procfs.
func procfsOwners(procRoot string) (map[cgroupOwner]struct{}, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	owners := map[cgroupOwner]struct{}{}
	for _, e := range entries {
		if _, err := strconv.ParseUint(e.Name(), 10, 32); err != nil {
			continue
		}
		cgroup, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "cgroup"))
		if processExited(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("PID %s: %w", e.Name(), err)
		}
		for _, owner := range cgroupOwners(cgroup) {
			owners[owner] = struct{}{}
		}
	}
	return owners, nil
}
