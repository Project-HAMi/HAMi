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
	"slices"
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
	// procRoot is where procfs is mounted. It is read for every lookup: a
	// cached entry could describe an earlier process with the same PID.
	procRoot string
	shutdown func()
}

// NewProcessInventory needs the initial PID namespace, as with hostPID: NVML
// reports PIDs as the caller's PID namespace sees them, and a slot can only be
// matched against a process whose procfs entry is visible.
func NewProcessInventory() (*ProcessInventory, error) {
	if err := requireHostPIDNamespace(); err != nil {
		return nil, err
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
	return &ProcessInventory{devicePIDs: devicePIDs, procRoot: "/proc", shutdown: func() { lib.Shutdown() }}, nil
}

// requireHostPIDNamespace fails unless the PIDs NVML reports can be looked up
// in this process's procfs.
func requireHostPIDNamespace() error {
	link, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		return fmt.Errorf("read PID namespace: %w", err)
	}
	if link != initPIDNamespace {
		return errors.New("not in the host PID namespace")
	}
	return nil
}

// NewProcessInventoryForTest returns an inventory that takes GPU process PIDs
// from devicePIDs and reads procfs under procRoot.
func NewProcessInventoryForTest(devicePIDs func(uuid string) (map[uint32]struct{}, error), procRoot string) *ProcessInventory {
	return &ProcessInventory{devicePIDs: devicePIDs, procRoot: procRoot}
}

// Close releases NVML.
func (inv *ProcessInventory) Close() {
	if inv.shutdown != nil {
		inv.shutdown()
	}
}

// LiveUsage returns the container's usage without the slots of processes that
// no longer run in the container. pod is the container's Pod; its status tells
// the containers of the Pod apart. When that cannot be decided it returns an
// error and the caller keeps c.Info.
func (inv *ProcessInventory) LiveUsage(c *ContainerUsage, pod *corev1.Pod) (UsageInfo, error) {
	// The slots are copied before the processes are looked up, and the totals
	// come from that copy: a PID found exited cannot hide the usage of a
	// process that registers with the same PID afterwards.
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
	var unlisted []int32
	for _, pid := range busy {
		if _, ok := running[pid]; !ok {
			unlisted = append(unlisted, pid)
		}
	}
	if len(unlisted) == 0 {
		return c.Info, nil
	}
	// NVML stops listing a process when its last CUDA context is destroyed,
	// but memory it got from cuMemCreate stays allocated until cuMemRelease.
	// Only a slot whose PID no process of the container has any more is left
	// out, as HAMi-core decides inside the container.
	alive, err := inv.containerProcesses(c.PodUID, containerStatus(pod, c.ContainerName))
	if err != nil {
		return c.Info, err
	}
	var exited []int32
	for _, pid := range unlisted {
		if _, ok := alive[pid]; !ok {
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
			p, err := readGPUProcess(inv.procRoot, pid)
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

// containerProcesses returns the innermost-namespace PIDs of the live
// processes whose cgroup names the container. It reads all of procfs, so it
// only runs for slots NVML does not list.
func (inv *ProcessInventory) containerProcesses(podUID string, status *corev1.ContainerStatus) (map[int32]struct{}, error) {
	if status == nil {
		return nil, errors.New("the Pod status does not show the container")
	}
	pids := map[int32]struct{}{}
	if status.State.Running == nil {
		// None of its processes is left.
		return pids, nil
	}
	_, id, ok := strings.Cut(status.ContainerID, "://")
	if !ok || !runtimeContainerID.MatchString(id) {
		return nil, fmt.Errorf("unknown runtime ID %q", status.ContainerID)
	}
	entries, err := os.ReadDir(inv.procRoot)
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	owner, idBytes := cgroupOwner{pod: podUID, container: id}, []byte(id)
	for _, e := range entries {
		if _, err := strconv.ParseUint(e.Name(), 10, 32); err != nil {
			continue
		}
		dir := filepath.Join(inv.procRoot, e.Name())
		cgroup, err := os.ReadFile(filepath.Join(dir, "cgroup"))
		if processExited(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("PID %s: %w", e.Name(), err)
		}
		if !bytes.Contains(cgroup, idBytes) || !slices.Contains(cgroupOwners(cgroup), owner) {
			continue
		}
		procStatus, err := os.ReadFile(filepath.Join(dir, "status"))
		if processExited(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("PID %s: %w", e.Name(), err)
		}
		if taskExited(procStatus) {
			continue
		}
		nsPID, err := innermostPID(procStatus)
		if err != nil {
			return nil, fmt.Errorf("PID %s: %w", e.Name(), err)
		}
		pids[nsPID] = struct{}{}
	}
	if len(pids) == 0 {
		// The container runs, so procfs hides its processes or their cgroup
		// paths have a layout the parser does not know.
		return nil, fmt.Errorf("no process of container %s found in procfs", id)
	}
	return pids, nil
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

// containerStatus returns the status of the Pod's container with the name.
func containerStatus(pod *corev1.Pod, name string) *corev1.ContainerStatus {
	if pod == nil {
		return nil
	}
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for i := range statuses {
			if statuses[i].Name == name {
				return &statuses[i]
			}
		}
	}
	return nil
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
	return gpuProcess{owners: cgroupOwners(cgroup), nsPID: nsPID}, nil
}

// cgroupOwners returns the owners found in the paths of /proc/<pid>/cgroup.
func cgroupOwners(cgroup []byte) []cgroupOwner {
	var owners []cgroupOwner
	for line := range strings.SplitSeq(string(cgroup), "\n") {
		var o cgroupOwner
		if m := podCgroupUID.FindStringSubmatch(line); len(m) == 2 {
			o.pod = strings.ReplaceAll(m[1], "_", "-")
		}
		if m := containerCgroupID.FindStringSubmatch(line); len(m) == 2 {
			o.container = m[1]
		}
		if o != (cgroupOwner{}) {
			owners = append(owners, o)
		}
	}
	return owners
}

// taskExited reports whether /proc/<pid>/status shows a zombie without
// threads, which has released its GPU memory. A zombie whose other threads
// still run is alive, as HAMi-core's proc_alive decides.
func taskExited(status []byte) bool {
	zombie, threads := false, int64(-1)
	for line := range bytes.SplitSeq(status, []byte{'\n'}) {
		if v, ok := bytes.CutPrefix(line, []byte("State:")); ok {
			v = bytes.TrimSpace(v)
			zombie = len(v) > 0 && (v[0] == 'Z' || v[0] == 'X')
		} else if v, ok := bytes.CutPrefix(line, []byte("Threads:")); ok {
			if n, err := strconv.ParseInt(string(bytes.TrimSpace(v)), 10, 64); err == nil {
				threads = n
			}
		}
	}
	return zombie && threads >= 0 && threads <= 1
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
