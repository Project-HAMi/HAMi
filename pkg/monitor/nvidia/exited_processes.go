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
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	v0 "github.com/Project-HAMi/HAMi/pkg/monitor/nvidia/v0"
	v1 "github.com/Project-HAMi/HAMi/pkg/monitor/nvidia/v1"
)

// initPIDNamespace is the /proc/self/ns/pid link of the initial PID namespace
// (PROC_PID_INIT_INO in the kernel).
const initPIDNamespace = "pid:[4026531836]"

// cgroupOwner is the Pod UID and runtime container ID found in one cgroup
// path. Either can be empty.
type cgroupOwner struct {
	pod, container string
}

// gpuProcess is what procfs tells about a process NVML lists on a GPU.
type gpuProcess struct {
	// owners holds the owners found in the process's cgroup paths.
	owners []cgroupOwner
	// nsPID is the PID of the process in its innermost PID namespace, which
	// is the PID HAMi-core records in the process's slot.
	nsPID int32
}

// ProcessInventory finds HAMi-core slots whose processes have exited. A
// process that ends with _exit or a signal never runs HAMi-core's exit
// handler, so its slot keeps reporting the memory the driver already freed
// until another process in the container cleans it up. Use one inventory per
// metrics collection.
type ProcessInventory struct {
	// devicePIDs lists the PIDs of the processes NVML reports on a GPU.
	devicePIDs func(uuid string) (map[uint32]struct{}, error)
	// readProcess reads the procfs entry of a PID that devicePIDs returned.
	// It is read for every lookup: a cached entry could describe an earlier
	// process with the same PID.
	readProcess func(pid uint32) (gpuProcess, error)
	shutdown    func()
}

// NewProcessInventory needs the initial PID namespace, as with hostPID: NVML
// reports PIDs as the caller's PID namespace sees them, and a slot can only be
// matched against a process whose procfs entry is visible.
func NewProcessInventory() (*ProcessInventory, error) {
	link, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		return nil, fmt.Errorf("read PID namespace: %w", err)
	}
	if link != initPIDNamespace {
		return nil, errors.New("not in the host PID namespace")
	}
	lib := nvml.New()
	if ret := lib.Init(); ret != nvml.SUCCESS {
		return nil, fmt.Errorf("NVML init: %v", ret)
	}
	devicePIDs := func(uuid string) (map[uint32]struct{}, error) {
		dev, ret := lib.DeviceGetHandleByUUID(uuid)
		if ret != nvml.SUCCESS {
			return nil, fmt.Errorf("GPU lookup %s: %v", uuid, ret)
		}
		return gpuProcessIDs(dev)
	}
	readProcess := func(pid uint32) (gpuProcess, error) {
		return readGPUProcess("/proc", pid)
	}
	return newProcessInventory(devicePIDs, readProcess, func() { lib.Shutdown() }), nil
}

// NewProcessInventoryForTest returns an inventory that takes GPU process PIDs
// from devicePIDs and reads their procfs entries under procRoot.
func NewProcessInventoryForTest(devicePIDs func(uuid string) (map[uint32]struct{}, error), procRoot string) *ProcessInventory {
	return newProcessInventory(devicePIDs, func(pid uint32) (gpuProcess, error) {
		return readGPUProcess(procRoot, pid)
	}, nil)
}

func newProcessInventory(devicePIDs func(string) (map[uint32]struct{}, error), readProcess func(uint32) (gpuProcess, error), shutdown func()) *ProcessInventory {
	return &ProcessInventory{
		devicePIDs:  devicePIDs,
		readProcess: readProcess,
		shutdown:    shutdown,
	}
}

// Close releases NVML.
func (inv *ProcessInventory) Close() {
	if inv.shutdown != nil {
		inv.shutdown()
	}
}

// LiveUsage returns the container's usage without the slots of processes that
// held a CUDA context and no longer run on the container's GPUs. pod is the
// container's Pod; its status tells the other containers of the Pod apart. When
// that cannot be decided it returns an error and the caller keeps c.Info.
func (inv *ProcessInventory) LiveUsage(c *ContainerUsage, pod *corev1.Pod) (UsageInfo, error) {
	// The slots are copied before NVML is asked, and the totals come from that
	// copy: a process NVML does not list had no context left when the copy was
	// taken, while one that creates a context again later is counted live.
	var snapshot UsageInfo
	var busy []int32
	switch s := c.Info.(type) {
	case v1.Spec:
		if len(s.BusyProcesses()) == 0 {
			return c.Info, nil
		}
		frozen := s.Snapshot()
		snapshot, busy = frozen, frozen.BusyProcesses()
	case v0.Spec:
		if len(s.BusyProcesses()) == 0 {
			return c.Info, nil
		}
		frozen := s.Snapshot()
		snapshot, busy = frozen, frozen.BusyProcesses()
	default:
		return c.Info, nil
	}
	if len(busy) == 0 {
		return c.Info, nil
	}
	running, err := inv.runningProcesses(c, siblingContainerIDs(pod, c.ContainerName))
	if err != nil {
		return c.Info, err
	}
	var exited []int32
	for _, pid := range busy {
		if _, ok := running[pid]; !ok {
			exited = append(exited, pid)
		}
	}
	if len(exited) == 0 {
		return c.Info, nil
	}
	klog.V(5).InfoS("Leaving out HAMi-core slots of exited processes", "podUID", c.PodUID, "container", c.ContainerName, "pids", exited)
	switch s := snapshot.(type) {
	case v1.Spec:
		return s.WithoutProcesses(exited), nil
	case v0.Spec:
		return s.WithoutProcesses(exited), nil
	}
	return c.Info, nil
}

// runningProcesses returns the innermost-namespace PIDs of the processes NVML
// lists on the container's GPUs. Only a process whose cgroup names another Pod,
// or another container of this Pod, is left out. A cgroup layout the parser
// does not know, or a container ID the Pod status does not show yet, can keep
// a slot of an exited process but never drop a running one.
func (inv *ProcessInventory) runningProcesses(c *ContainerUsage, siblings map[string]struct{}) (map[int32]struct{}, error) {
	uuids := containerDeviceUUIDs(c.Info)
	if len(uuids) == 0 {
		return nil, fmt.Errorf("no device UUID in the shared region")
	}
	running := map[int32]struct{}{}
	for _, uuid := range uuids {
		pids, err := inv.devicePIDs(uuid)
		if err != nil {
			return nil, err
		}
		for pid := range pids {
			p, err := inv.readProcess(pid)
			if processExited(err) {
				// procfs mounted with hidepid hides other users' processes.
				// Only a PID NVML no longer lists has exited.
				current, err := inv.devicePIDs(uuid)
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
			if p.belongsElsewhere(c.PodUID, siblings) {
				continue
			}
			running[p.nsPID] = struct{}{}
		}
	}
	return running, nil
}

// belongsElsewhere reports whether the process's cgroup shows that it runs in
// another Pod, or in one of the given sibling containers of this Pod.
func (p gpuProcess) belongsElsewhere(podUID string, siblings map[string]struct{}) bool {
	ours, sibling, other := false, false, false
	for _, o := range p.owners {
		switch o.pod {
		case "":
		case podUID:
			ours = true
			if _, ok := siblings[o.container]; ok {
				sibling = true
			}
		default:
			other = true
		}
	}
	if ours {
		return sibling
	}
	return other
}

// siblingContainerIDs returns the runtime IDs of the Pod's other containers.
func siblingContainerIDs(pod *corev1.Pod, name string) map[string]struct{} {
	ids := map[string]struct{}{}
	if pod == nil {
		return ids
	}
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses, pod.Status.EphemeralContainerStatuses} {
		for _, status := range statuses {
			if status.Name == name {
				continue
			}
			if _, id, ok := strings.Cut(status.ContainerID, "://"); ok && runtimeContainerID.MatchString(id) {
				ids[id] = struct{}{}
			}
		}
	}
	return ids
}

// containerDeviceUUIDs returns the GPUs recorded in a shared region.
func containerDeviceUUIDs(info UsageInfo) []string {
	var uuids []string
	for i := range info.DeviceNum() {
		if !info.IsValidUUID(i) {
			continue
		}
		if uuid := strings.TrimRight(info.DeviceUUID(i), "\x00"); uuid != "" {
			uuids = append(uuids, uuid)
		}
	}
	return uuids
}

// readGPUProcess reads the world-readable status and cgroup files, which need
// no capability even when the process belongs to another user.
func readGPUProcess(root string, pid uint32) (gpuProcess, error) {
	dir := filepath.Join(root, strconv.FormatUint(uint64(pid), 10))
	status, err := os.ReadFile(filepath.Join(dir, "status"))
	if err != nil {
		return gpuProcess{}, err
	}
	nsPID, err := innermostPID(status)
	if err != nil {
		return gpuProcess{}, err
	}
	cgroup, err := os.ReadFile(filepath.Join(dir, "cgroup"))
	if err != nil {
		return gpuProcess{}, err
	}
	p := gpuProcess{nsPID: nsPID}
	for line := range strings.SplitSeq(string(cgroup), "\n") {
		var o cgroupOwner
		if m := podCgroupUID.FindStringSubmatch(line); len(m) == 2 {
			o.pod = strings.ReplaceAll(m[1], "_", "-")
		}
		if m := containerCgroupID.FindStringSubmatch(line); len(m) == 2 {
			o.container = m[1]
		}
		if o != (cgroupOwner{}) {
			p.owners = append(p.owners, o)
		}
	}
	return p, nil
}

// innermostPID returns the last PID of the NSpid line of /proc/<pid>/status.
func innermostPID(status []byte) (int32, error) {
	for line := range bytes.SplitSeq(status, []byte{'\n'}) {
		v, ok := bytes.CutPrefix(line, []byte("NSpid:"))
		if !ok {
			continue
		}
		fields := bytes.Fields(v)
		if len(fields) == 0 {
			break
		}
		pid, err := strconv.ParseInt(string(fields[len(fields)-1]), 10, 32)
		if err != nil {
			return 0, fmt.Errorf("parse NSpid: %w", err)
		}
		return int32(pid), nil
	}
	return 0, errors.New("no NSpid in proc status")
}
