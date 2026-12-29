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

package v1

import (
	"maps"
	"slices"
	"sync/atomic"
	"unsafe"
)

const maxDevices = 16

type deviceMemory struct {
	contextSize uint64
	moduleSize  uint64
	bufferSize  uint64
	offset      uint64
	total       uint64
	unused      [3]uint64
}

type deviceUtilization struct {
	decUtil uint64
	encUtil uint64
	smUtil  uint64
	unused  [3]uint64
}

type shrregProcSlotT struct {
	pid         int32
	hostpid     int32
	used        [16]deviceMemory
	monitorused [16]uint64
	deviceUtil  [16]deviceUtilization
	status      int32
	unused      [3]uint64
}

type uuid struct {
	uuid [96]byte
}

type semT struct {
	sem [32]byte
}

type sharedRegionT struct {
	initializedFlag int32
	majorVersion    int32
	minorVersion    int32
	smInitFlag      int32
	// ownerPid mirrors libvgpu's `_Atomic size_t owner_pid`, which is 8
	// bytes on the 64-bit Linux ABI this cache format targets. It was
	// previously typed uint32 (4 bytes); every field after it still lined
	// up with the C layout only because Go's own 8-byte alignment padding
	// ahead of `num` happened to absorb the missing 4 bytes. Typing it
	// uint64 makes the two layouts match for the actual reason instead of
	// by accident. See TestSharedRegionTLayoutMatchesCABI.
	ownerPid uint64
	sem      semT
	num      uint64
	uuids    [16]uuid

	limit   [16]uint64
	smLimit [16]uint64
	procs   [1024]shrregProcSlotT

	procnum           int32
	utilizationSwitch int32
	recentKernel      int32
	priority          int32
	lastKernelTime    int64
	unused            [4]uint64
}

// limitRefusalsOffset is where HAMi-core 1.3 keeps its per-device count of
// allocations refused by the memory limit. It sits after sharedRegionT and an
// 8-byte reserved field, so the struct and MinSize stay those of 1.2.
const limitRefusalsOffset = unsafe.Sizeof(sharedRegionT{}) + 8

type Spec struct {
	sr *sharedRegionT
	// limitRefusals is nil when the file is older than HAMi-core 1.3.
	limitRefusals *[maxDevices]uint64
	// exited holds the PIDs of slots to leave out of the device totals.
	exited map[int32]struct{}
	// procs, when frozen, replaces the live process slots.
	procs  []shrregProcSlotT
	frozen bool
}

func (s Spec) DeviceMax() int {
	return maxDevices
}

func (s Spec) DeviceNum() int {
	return int(min(s.sr.num, uint64(maxDevices)))
}

// activeProcs returns the process slots currently in use. procnum is read from
// the shared-memory region and may be corrupt (negative or larger than the
// backing array); clamp it to a valid range so slicing can never panic.
func (s Spec) activeProcs() []shrregProcSlotT {
	if s.frozen {
		return s.procs
	}
	n := min(max(int(s.sr.procnum), 0), len(s.sr.procs))
	return s.sr.procs[:n]
}

// counted reports whether a slot's usage belongs in the device totals.
func (s Spec) counted(status, pid int32) bool {
	if status == 0 {
		return false
	}
	_, gone := s.exited[pid]
	return !gone
}

// BusyProcesses returns the container PIDs of the slots in use that report
// device memory or SM utilization, the only slots that add to the totals.
func (s Spec) BusyProcesses() []int32 {
	var pids []int32
	for _, p := range s.activeProcs() {
		if p.status == 0 || p.pid <= 0 {
			continue
		}
		for idx := range p.used {
			if p.used[idx].total > 0 || p.deviceUtil[idx].smUtil > 0 {
				pids = append(pids, p.pid)
				break
			}
		}
	}
	return pids
}

// Snapshot returns a Spec whose device totals come from a copy of the process
// slots in use now. Limits, UUIDs and the other fields stay live.
func (s Spec) Snapshot() Spec {
	return Spec{sr: s.sr, limitRefusals: s.limitRefusals, exited: s.exited, procs: slices.Clone(s.activeProcs()), frozen: true}
}

// WithoutProcesses returns a Spec whose device totals leave out the slots of
// the given container PIDs. HAMi-core clears a slot's status when its process
// exits normally, but not when the process ends with _exit or a signal.
func (s Spec) WithoutProcesses(pids []int32) Spec {
	exited := make(map[int32]struct{}, len(s.exited)+len(pids))
	maps.Copy(exited, s.exited)
	for _, pid := range pids {
		exited[pid] = struct{}{}
	}
	return Spec{sr: s.sr, limitRefusals: s.limitRefusals, exited: exited, procs: s.procs, frozen: s.frozen}
}

func (s Spec) DeviceMemoryContextSize(idx int) uint64 {
	v := uint64(0)
	for _, p := range s.activeProcs() {
		if !s.counted(p.status, p.pid) {
			continue
		}
		v += p.used[idx].contextSize
	}
	return v
}

func (s Spec) DeviceMemoryModuleSize(idx int) uint64 {
	v := uint64(0)
	for _, p := range s.activeProcs() {
		if !s.counted(p.status, p.pid) {
			continue
		}
		v += p.used[idx].moduleSize
	}
	return v
}

func (s Spec) DeviceMemoryBufferSize(idx int) uint64 {
	v := uint64(0)
	for _, p := range s.activeProcs() {
		if !s.counted(p.status, p.pid) {
			continue
		}
		v += p.used[idx].bufferSize
	}
	return v
}

func (s Spec) DeviceMemoryOffset(idx int) uint64 {
	v := uint64(0)
	for _, p := range s.activeProcs() {
		if !s.counted(p.status, p.pid) {
			continue
		}
		v += p.used[idx].offset
	}
	return v
}

func (s Spec) DeviceMemoryTotal(idx int) uint64 {
	v := uint64(0)
	for _, p := range s.activeProcs() {
		if !s.counted(p.status, p.pid) {
			continue
		}
		v += p.used[idx].total
	}
	return v
}

func (s Spec) DeviceSmUtil(idx int) uint64 {
	v := uint64(0)
	for _, p := range s.activeProcs() {
		if !s.counted(p.status, p.pid) {
			continue
		}
		v += p.deviceUtil[idx].smUtil
	}
	return v
}

func (s Spec) SetDeviceSmLimit(l uint64) {
	n := min(s.sr.num, maxDevices)
	for idx := range n {
		atomic.StoreUint64(&s.sr.smLimit[idx], l)
	}
}

func (s Spec) IsValidUUID(idx int) bool {
	return s.sr.uuids[idx].uuid[0] != 0
}

func (s Spec) DeviceUUID(idx int) string {
	return string(s.sr.uuids[idx].uuid[:])
}

func (s Spec) DeviceMemoryLimit(idx int) uint64 {
	return atomic.LoadUint64(&s.sr.limit[idx])
}

func (s Spec) SetDeviceMemoryLimit(l uint64) {
	n := min(s.sr.num, maxDevices)
	for idx := range n {
		atomic.StoreUint64(&s.sr.limit[idx], l)
	}
}

func (s Spec) LastKernelTime() int64 {
	return atomic.LoadInt64(&s.sr.lastKernelTime)
}

func CastSpec(data []byte) Spec {
	s := Spec{
		sr: (*sharedRegionT)(unsafe.Pointer(&data[0])),
	}
	if uintptr(len(data)) >= limitRefusalsOffset+unsafe.Sizeof([maxDevices]uint64{}) {
		s.limitRefusals = (*[maxDevices]uint64)(unsafe.Pointer(&data[limitRefusalsOffset]))
	}
	return s
}

// DeviceMemoryLimitRefusals returns how many allocations the memory limit has
// refused on the device, and false when the file does not record it.
func (s Spec) DeviceMemoryLimitRefusals(idx int) (uint64, bool) {
	if s.limitRefusals == nil || idx < 0 || idx >= maxDevices {
		return 0, false
	}
	return atomic.LoadUint64(&s.limitRefusals[idx]), true
}

// MinSize returns the minimum byte length data must have for CastSpec to be
// memory-safe.
func MinSize() int {
	return int(unsafe.Sizeof(sharedRegionT{}))
}

//	func (s *SharedRegionT) UsedMemory(idx int) (uint64, error) {
//		return 0, nil
//	}

func (s Spec) GetPriority() int {
	return int(s.sr.priority)
}

func (s Spec) GetRecentKernel() int32 {
	return atomic.LoadInt32(&s.sr.recentKernel)
}

func (s Spec) SetRecentKernel(v int32) {
	atomic.StoreInt32(&s.sr.recentKernel, v)
}

func (s Spec) GetUtilizationSwitch() int32 {
	return atomic.LoadInt32(&s.sr.utilizationSwitch)
}

func (s Spec) SetUtilizationSwitch(v int32) {
	atomic.StoreInt32(&s.sr.utilizationSwitch, v)
}
