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
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v0 "github.com/Project-HAMi/HAMi/pkg/monitor/nvidia/v0"
	v1 "github.com/Project-HAMi/HAMi/pkg/monitor/nvidia/v1"
)

const (
	testPodUID   = "11111111-2222-3333-4444-555555555555"
	otherPodUID  = "99999999-8888-7777-6666-555555555555"
	testGPU      = "GPU-12345678-1234-1234-1234-123456789012"
	secondGPU    = "GPU-abcdefab-1234-1234-1234-123456789012"
	testCID      = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	otherCID     = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	podCgroupFmt = "0::/kubepods.slice/kubepods-besteffort.slice/kubepods-besteffort-pod%s.slice/cri-containerd-%s.scope\n"
)

// testSlot is a HAMi-core process slot; total and smUtil are per device.
type testSlot struct {
	pid, status int32
	total       []uint64
	smUtil      []uint64
}

// regionLayout holds the libvgpu shared_region_t offsets of one version.
type regionLayout struct {
	size, num, uuids, procs, slot, used, usedStride, totalOff, util, utilStride, smOff, status, procnum int
}

var (
	v1Layout = regionLayout{size: v1.MinSize(), num: 56, uuids: 64, procs: 1856, slot: 1960,
		used: 8, usedStride: 64, totalOff: 32, util: 1160, utilStride: 48, smOff: 16, status: 1928, procnum: 2008896}
	v0Layout = regionLayout{size: v0.MinSize(), num: 48, uuids: 56, procs: 1848, slot: 1168,
		used: 8, usedStride: 40, totalOff: 32, util: 776, utilStride: 24, smOff: 16, status: 1160, procnum: 1197880}
)

func regionBytes(l regionLayout, uuids []string, slots []testSlot) []byte {
	b := make([]byte, l.size)
	binary.LittleEndian.PutUint32(b[0:], SharedRegionMagicFlag)
	binary.LittleEndian.PutUint32(b[4:], 1)
	binary.LittleEndian.PutUint64(b[l.num:], uint64(len(uuids)))
	for i, u := range uuids {
		copy(b[l.uuids+i*96:], u)
	}
	for i, s := range slots {
		base := l.procs + i*l.slot
		binary.LittleEndian.PutUint32(b[base:], uint32(s.pid))
		for d, v := range s.total {
			binary.LittleEndian.PutUint64(b[base+l.used+d*l.usedStride+l.totalOff:], v)
		}
		for d, v := range s.smUtil {
			binary.LittleEndian.PutUint64(b[base+l.util+d*l.utilStride+l.smOff:], v)
		}
		binary.LittleEndian.PutUint32(b[base+l.status:], uint32(s.status))
	}
	binary.LittleEndian.PutUint32(b[l.procnum:], uint32(len(slots)))
	return b
}

// testPod returns the Pod of the "main" container, with one more container
// status for each sibling container ID.
func testPod(siblings ...string) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: testPodUID}}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", ContainerID: "containerd://" + testCID,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	for i, id := range siblings {
		pod.Status.InitContainerStatuses = append(pod.Status.InitContainerStatuses,
			corev1.ContainerStatus{Name: fmt.Sprintf("side-%d", i), ContainerID: "containerd://" + id})
	}
	return pod
}

func v1Usage(uuids []string, slots ...testSlot) *ContainerUsage {
	return &ContainerUsage{PodUID: testPodUID, ContainerName: "main", Info: v1.CastSpec(regionBytes(v1Layout, uuids, slots))}
}

// fakeProcess writes the procfs files readGPUProcess reads.
func fakeProcess(t *testing.T, root string, hostPID uint32, nsPIDs, cgroup string) {
	t.Helper()
	dir := filepath.Join(root, strconv.FormatUint(uint64(hostPID), 10))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeStatus(t, root, hostPID, nsPIDs, "S (sleeping)", 1)
	if err := os.WriteFile(filepath.Join(dir, "cgroup"), []byte(cgroup), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeStatus writes the /proc/<pid>/status lines the inventory reads.
func writeStatus(t *testing.T, root string, hostPID uint32, nsPIDs, state string, threads int) {
	t.Helper()
	status := fmt.Sprintf("Name:\tpython3\nState:\t%s\n", state)
	if nsPIDs != "" {
		status += "NSpid:\t" + nsPIDs + "\n"
	}
	status += fmt.Sprintf("Threads:\t%d\n", threads)
	path := filepath.Join(root, strconv.FormatUint(uint64(hostPID), 10), "status")
	if err := os.WriteFile(path, []byte(status), 0o644); err != nil {
		t.Fatal(err)
	}
}

// gpus returns a devicePIDs function backed by a map, counting its calls.
func gpus(calls *int, byUUID map[string][]uint32) func(string) (map[uint32]struct{}, error) {
	return func(uuid string) (map[uint32]struct{}, error) {
		*calls++
		pids, ok := byUUID[uuid]
		if !ok {
			return nil, fmt.Errorf("GPU lookup %s: not found", uuid)
		}
		set := map[uint32]struct{}{}
		for _, p := range pids {
			set[p] = struct{}{}
		}
		return set, nil
	}
}

func TestLiveUsageLeavesOutExitedProcesses(t *testing.T) {
	mine := fmt.Sprintf(podCgroupFmt, "11111111_2222_3333_4444_555555555555", testCID)
	sibling := fmt.Sprintf(podCgroupFmt, "11111111_2222_3333_4444_555555555555", otherCID)
	other := fmt.Sprintf(podCgroupFmt, "99999999_8888_7777_6666_555555555555", otherCID)
	slots := []testSlot{
		{pid: 10, status: 1, total: []uint64{100}},  // running
		{pid: 20, status: 1, total: []uint64{1000}}, // killed, slot left behind
		{pid: 30, status: 0, total: []uint64{5000}}, // exited normally
		{pid: 40, status: 1},                        // no context yet
	}
	tests := []struct {
		name      string
		processes func(t *testing.T, root string)
		gpuPIDs   []uint32
		siblings  []string
		want      uint64
	}{
		{
			name:      "exited process is left out",
			processes: func(t *testing.T, root string) { fakeProcess(t, root, 1010, "1010\t10", mine) },
			gpuPIDs:   []uint32{1010},
			want:      100,
		},
		{
			name: "same PID in another Pod does not keep the slot",
			processes: func(t *testing.T, root string) {
				fakeProcess(t, root, 1010, "1010\t10", mine)
				fakeProcess(t, root, 2020, "2020\t20", other)
			},
			gpuPIDs: []uint32{1010, 2020},
			want:    100,
		},
		{
			name: "same PID in another container of the Pod does not keep the slot",
			processes: func(t *testing.T, root string) {
				fakeProcess(t, root, 1010, "1010\t10", mine)
				fakeProcess(t, root, 2020, "2020\t20", sibling)
			},
			gpuPIDs:  []uint32{1010, 2020},
			siblings: []string{otherCID},
			want:     100,
		},
		{
			name: "same PID in a container the Pod status does not show keeps the slot",
			processes: func(t *testing.T, root string) {
				fakeProcess(t, root, 1010, "1010\t10", mine)
				fakeProcess(t, root, 2020, "2020\t20", sibling)
			},
			gpuPIDs: []uint32{1010, 2020},
			want:    1100,
		},
		{
			name: "own container ID in the Pod status is not a sibling",
			processes: func(t *testing.T, root string) {
				fakeProcess(t, root, 1010, "1010\t10", mine)
			},
			gpuPIDs:  []uint32{1010},
			siblings: []string{otherCID},
			want:     100,
		},
		{
			name: "process with an unknown cgroup layout keeps the slot",
			processes: func(t *testing.T, root string) {
				fakeProcess(t, root, 1010, "1010\t10", mine)
				fakeProcess(t, root, 2020, "2020\t20", "0::/system.slice/unknown.scope\n")
			},
			gpuPIDs: []uint32{1010, 2020},
			want:    1100,
		},
		{
			name: "nested PID namespace uses the innermost PID",
			processes: func(t *testing.T, root string) {
				fakeProcess(t, root, 1010, "1010\t300\t10", mine)
			},
			gpuPIDs: []uint32{1010},
			want:    100,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			tt.processes(t, root)
			calls := 0
			inv := NewProcessInventoryForTest(gpus(&calls, map[string][]uint32{testGPU: tt.gpuPIDs}), root)
			c := v1Usage([]string{testGPU}, slots...)
			live, err := inv.LiveUsage(c, testPod(tt.siblings...))
			if err != nil {
				t.Fatal(err)
			}
			if got := live.DeviceMemoryTotal(0); got != tt.want {
				t.Errorf("DeviceMemoryTotal = %d, want %d", got, tt.want)
			}
			// The shared region is not changed for other readers.
			if got := c.Info.DeviceMemoryTotal(0); got != 1100 {
				t.Errorf("original DeviceMemoryTotal = %d, want 1100", got)
			}
		})
	}
}

// A process holding memory on the second GPU only is listed there.
func TestLiveUsageChecksEveryContainerGPU(t *testing.T) {
	root := t.TempDir()
	mine := fmt.Sprintf(podCgroupFmt, testPodUID, testCID)
	fakeProcess(t, root, 1010, "1010\t10", mine)
	calls := 0
	inv := NewProcessInventoryForTest(gpus(&calls, map[string][]uint32{testGPU: nil, secondGPU: {1010}}), root)
	c := v1Usage([]string{testGPU, secondGPU},
		testSlot{pid: 10, status: 1, total: []uint64{0, 300}},
		testSlot{pid: 20, status: 1, smUtil: []uint64{40}},
	)
	live, err := inv.LiveUsage(c, testPod())
	if err != nil {
		t.Fatal(err)
	}
	if got := live.DeviceMemoryTotal(1); got != 300 {
		t.Errorf("DeviceMemoryTotal(1) = %d, want 300", got)
	}
	if got := live.DeviceSmUtil(0); got != 0 {
		t.Errorf("DeviceSmUtil(0) = %d, want 0", got)
	}
	if calls != 2 {
		t.Errorf("listed %d GPUs, want 2", calls)
	}
}

func TestLiveUsageV0(t *testing.T) {
	root := t.TempDir()
	fakeProcess(t, root, 1010, "1010\t10", fmt.Sprintf(podCgroupFmt, testPodUID, testCID))
	calls := 0
	inv := NewProcessInventoryForTest(gpus(&calls, map[string][]uint32{testGPU: {1010}}), root)
	c := &ContainerUsage{PodUID: testPodUID, ContainerName: "main", Info: v0.CastSpec(regionBytes(v0Layout, []string{testGPU},
		[]testSlot{{pid: 10, status: 1, total: []uint64{100}}, {pid: 20, status: 1, total: []uint64{1000}}}))}
	if got := c.Info.DeviceMemoryTotal(0); got != 1100 {
		t.Fatalf("v0 layout mismatch: DeviceMemoryTotal = %d, want 1100", got)
	}
	live, err := inv.LiveUsage(c, testPod())
	if err != nil {
		t.Fatal(err)
	}
	if got := live.DeviceMemoryTotal(0); got != 100 {
		t.Errorf("DeviceMemoryTotal = %d, want 100", got)
	}
}

// Without a reliable process list every slot stays counted.
func TestLiveUsageKeepsSlotsWhenUndecided(t *testing.T) {
	mine := fmt.Sprintf(podCgroupFmt, testPodUID, testCID)
	slots := []testSlot{{pid: 10, status: 1, total: []uint64{100}}, {pid: 20, status: 1, total: []uint64{1000}}}
	tests := []struct {
		name      string
		uuids     []string
		gpuPIDs   map[string][]uint32
		processes func(t *testing.T, root string)
	}{
		{
			name:    "GPU process list fails",
			uuids:   []string{testGPU},
			gpuPIDs: map[string][]uint32{},
		},
		{
			name:    "one of the GPUs fails",
			uuids:   []string{testGPU, secondGPU},
			gpuPIDs: map[string][]uint32{testGPU: {1010}},
			processes: func(t *testing.T, root string) {
				fakeProcess(t, root, 1010, "1010\t10", mine)
			},
		},
		{
			name:    "no NSpid in status",
			uuids:   []string{testGPU},
			gpuPIDs: map[string][]uint32{testGPU: {1010}},
			processes: func(t *testing.T, root string) {
				fakeProcess(t, root, 1010, "", mine)
			},
		},
		{
			name:    "status cannot be read",
			uuids:   []string{testGPU},
			gpuPIDs: map[string][]uint32{testGPU: {1010}},
			processes: func(t *testing.T, root string) {
				if err := os.MkdirAll(filepath.Join(root, "1010", "status"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:    "no GPU UUID in the shared region",
			gpuPIDs: map[string][]uint32{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			if tt.processes != nil {
				tt.processes(t, root)
			}
			calls := 0
			inv := NewProcessInventoryForTest(gpus(&calls, tt.gpuPIDs), root)
			c := v1Usage(tt.uuids, slots...)
			live, err := inv.LiveUsage(c, testPod())
			if err == nil {
				t.Fatal("LiveUsage returned no error")
			}
			if got := live.DeviceMemoryTotal(0); got != 1100 {
				t.Errorf("DeviceMemoryTotal = %d, want 1100", got)
			}
		})
	}
}

func TestLiveUsageSkipsNVMLWithoutBusySlots(t *testing.T) {
	calls := 0
	inv := NewProcessInventoryForTest(gpus(&calls, nil), t.TempDir())
	for name, c := range map[string]*ContainerUsage{
		"idle slots":      v1Usage([]string{testGPU}, testSlot{pid: 10, status: 1}, testSlot{pid: 20, status: 0, total: []uint64{100}}),
		"whole-GPU usage": {PodUID: testPodUID, Info: &wholeGPUUsage{}},
		"empty v1 region": v1Usage(nil),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := inv.LiveUsage(c, testPod()); err != nil {
				t.Fatal(err)
			}
		})
	}
	if calls != 0 {
		t.Errorf("asked NVML %d times, want 0", calls)
	}
}

func TestInnermostPID(t *testing.T) {
	tests := []struct {
		status  string
		want    int32
		wantErr bool
	}{
		{status: "Name:\tx\nNSpid:\t42\n", want: 42},
		{status: "Name:\tx\nNSpid:\t4242\t7\n", want: 7},
		{status: "Name:\tx\n", wantErr: true},
		{status: "NSpid:\n", wantErr: true},
		{status: "NSpid:\tabc\n", wantErr: true},
	}
	for _, tt := range tests {
		got, err := innermostPID([]byte(tt.status))
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("innermostPID(%q) = %d, %v; want %d, error %v", tt.status, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestReadGPUProcessMissing(t *testing.T) {
	_, err := readGPUProcess(t.TempDir(), 1010)
	if !processExited(err) {
		t.Errorf("missing process: %v, want a not-exist error", err)
	}
	if processExited(errors.New("other")) {
		t.Error("processExited accepted an unrelated error")
	}
}

func TestBelongsElsewhere(t *testing.T) {
	siblings := siblingContainerIDs(testPod(otherCID), "main")
	if _, ok := siblings[testCID]; ok {
		t.Fatal("the container's own ID was taken as a sibling")
	}
	// cgroup v1 lists one path per hierarchy, some without any ID.
	v1Lines := "12:memory:/kubepods/besteffort/pod" + testPodUID + "/" + otherCID + "\n1:name=systemd:/\n"
	tests := []struct {
		name   string
		cgroup string
		want   bool
	}{
		{name: "own container", cgroup: fmt.Sprintf(podCgroupFmt, testPodUID, testCID), want: false},
		{name: "sibling container", cgroup: fmt.Sprintf(podCgroupFmt, testPodUID, otherCID), want: true},
		{name: "sibling container on cgroup v1", cgroup: v1Lines, want: true},
		{name: "own Pod without a container ID", cgroup: "0::/kubepods/besteffort/pod" + testPodUID + "\n", want: false},
		{name: "another Pod", cgroup: fmt.Sprintf(podCgroupFmt, otherPodUID, testCID), want: true},
		{name: "outside Kubernetes", cgroup: "0::/system.slice/docker-" + otherCID + ".scope\n", want: false},
		{name: "unknown layout", cgroup: "0::/\n", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			fakeProcess(t, root, 1010, "1010\t10", tt.cgroup)
			p, err := readGPUProcess(root, 1010)
			if err != nil {
				t.Fatal(err)
			}
			if got := p.belongsElsewhere(testPodUID, siblings); got != tt.want {
				t.Errorf("belongsElsewhere = %v, want %v (owners %+v)", got, tt.want, p.owners)
			}
		})
	}
}

func TestSiblingContainerIDs(t *testing.T) {
	if got := siblingContainerIDs(nil, "main"); len(got) != 0 {
		t.Errorf("nil Pod: %v, want none", got)
	}
	pod := testPod(otherCID)
	pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses,
		corev1.ContainerStatus{Name: "waiting"},
		corev1.ContainerStatus{Name: "bad", ContainerID: "containerd://not-an-id"})
	debugCID := strings.Repeat("d", 64)
	pod.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{Name: "debugger", ContainerID: "containerd://" + debugCID}}
	got := siblingContainerIDs(pod, "main")
	_, init := got[otherCID]
	_, debug := got[debugCID]
	if !init || !debug || len(got) != 2 {
		t.Errorf("siblingContainerIDs = %v, want %s and %s", got, otherCID, debugCID)
	}
}

// A PID NVML lists without a procfs entry has only exited if NVML stops
// listing it. procfs mounted with hidepid hides other users' live processes.
func TestLiveUsageRechecksPIDsMissingFromProcfs(t *testing.T) {
	root := t.TempDir()
	fakeProcess(t, root, 1010, "1010\t10", fmt.Sprintf(podCgroupFmt, testPodUID, testCID))
	slots := []testSlot{{pid: 10, status: 1, total: []uint64{100}}, {pid: 20, status: 1, total: []uint64{1000}}}

	// 2020 exits between the GPU inventory and the procfs read.
	calls := 0
	exiting := func(string) (map[uint32]struct{}, error) {
		calls++
		if calls == 1 {
			return map[uint32]struct{}{1010: {}, 2020: {}}, nil
		}
		return map[uint32]struct{}{1010: {}}, nil
	}
	live, err := NewProcessInventoryForTest(exiting, root).LiveUsage(v1Usage([]string{testGPU}, slots...), testPod())
	if err != nil {
		t.Fatal(err)
	}
	if got := live.DeviceMemoryTotal(0); got != 100 {
		t.Errorf("exited PID: DeviceMemoryTotal = %d, want 100", got)
	}

	// 2020 stays listed but has no visible procfs entry.
	hidden := func(string) (map[uint32]struct{}, error) {
		return map[uint32]struct{}{1010: {}, 2020: {}}, nil
	}
	live, err = NewProcessInventoryForTest(hidden, root).LiveUsage(v1Usage([]string{testGPU}, slots...), testPod())
	if err == nil {
		t.Fatal("a listed PID hidden from procfs returned no error")
	}
	if got := live.DeviceMemoryTotal(0); got != 1100 {
		t.Errorf("hidden PID: DeviceMemoryTotal = %d, want 1100", got)
	}
}

// The totals come from the slots as they were before NVML was asked. A process
// that had no context when NVML answered and allocates again right after is
// counted on the next collection, not left out with its new usage.
func TestLiveUsageCountsTheSlotsReadBeforeNVML(t *testing.T) {
	root := t.TempDir()
	fakeProcess(t, root, 1010, "1010\t10", fmt.Sprintf(podCgroupFmt, testPodUID, testCID))
	region := regionBytes(v1Layout, []string{testGPU}, []testSlot{
		{pid: 10, status: 1, total: []uint64{100}},
		{pid: 20, status: 1, total: []uint64{1000}},
	})
	c := &ContainerUsage{PodUID: testPodUID, ContainerName: "main", Info: v1.CastSpec(region)}
	slot := func(i int) []byte { return region[v1Layout.procs+i*v1Layout.slot:] }
	total := func(i int) []byte { return slot(i)[v1Layout.used+v1Layout.totalOff:] }
	inv := NewProcessInventoryForTest(func(string) (map[uint32]struct{}, error) {
		// While NVML answers, PID 20's slot is used again and PID 10
		// allocates more.
		binary.LittleEndian.PutUint64(total(1), 3000)
		binary.LittleEndian.PutUint64(total(0), 500)
		return map[uint32]struct{}{1010: {}}, nil
	}, root)
	live, err := inv.LiveUsage(c, testPod())
	if err != nil {
		t.Fatal(err)
	}
	if got := live.DeviceMemoryTotal(0); got != 100 {
		t.Errorf("DeviceMemoryTotal = %d, want the 100 read before NVML", got)
	}
	if got := c.Info.DeviceMemoryTotal(0); got != 3500 {
		t.Errorf("live DeviceMemoryTotal = %d, want 3500", got)
	}
}

// procfs is read again for every container: a PID can be reused between the
// GPU inventories of two containers.
func TestLiveUsageRereadsProcfsForEveryContainer(t *testing.T) {
	root := t.TempDir()
	fakeProcess(t, root, 1010, "1010\t10", fmt.Sprintf(podCgroupFmt, otherPodUID, testCID))
	inv := NewProcessInventoryForTest(func(string) (map[uint32]struct{}, error) {
		return map[uint32]struct{}{1010: {}}, nil
	}, root)
	other := v1Usage([]string{testGPU}, testSlot{pid: 10, status: 1, total: []uint64{100}})
	other.PodUID = otherPodUID
	if _, err := inv.LiveUsage(other, nil); err != nil {
		t.Fatal(err)
	}
	// Host PID 1010 is now a process of this container.
	fakeProcess(t, root, 1010, "1010\t10", fmt.Sprintf(podCgroupFmt, testPodUID, testCID))
	live, err := inv.LiveUsage(v1Usage([]string{testGPU}, testSlot{pid: 10, status: 1, total: []uint64{100}}), testPod())
	if err != nil {
		t.Fatal(err)
	}
	if got := live.DeviceMemoryTotal(0); got != 100 {
		t.Errorf("DeviceMemoryTotal = %d, want 100", got)
	}
}

// NVML stops listing a process once its last CUDA context is destroyed, while
// memory it got from cuMemCreate stays allocated until cuMemRelease. Only a
// process of the container with the slot's PID keeps the slot.
func TestLiveUsageKeepsProcessesNVMLDoesNotList(t *testing.T) {
	mine := fmt.Sprintf(podCgroupFmt, testPodUID, testCID)
	sandboxCID := strings.Repeat("e", 64)
	slots := []testSlot{{pid: 10, status: 1, total: []uint64{100}}, {pid: 20, status: 1, total: []uint64{1000}}}
	tests := []struct {
		name      string
		processes func(t *testing.T, root string)
		pod       func() *corev1.Pod
		want      uint64
	}{
		{
			name:      "process without a context keeps its slot",
			processes: func(t *testing.T, root string) { fakeProcess(t, root, 2020, "2020\t20", mine) },
			want:      1100,
		},
		{
			name: "zombie does not keep the slot",
			processes: func(t *testing.T, root string) {
				fakeProcess(t, root, 2020, "2020\t20", mine)
				writeStatus(t, root, 2020, "2020\t20", "Z (zombie)", 1)
			},
			want: 100,
		},
		{
			name: "zombie leader with running threads keeps the slot",
			processes: func(t *testing.T, root string) {
				fakeProcess(t, root, 2020, "2020\t20", mine)
				writeStatus(t, root, 2020, "2020\t20", "Z (zombie)", 3)
			},
			want: 1100,
		},
		{
			name: "same PID in another container of the Pod does not keep the slot",
			processes: func(t *testing.T, root string) {
				fakeProcess(t, root, 2020, "2020\t20", fmt.Sprintf(podCgroupFmt, testPodUID, otherCID))
			},
			pod:  func() *corev1.Pod { return testPod(otherCID) },
			want: 100,
		},
		{
			name: "same PID in the Pod sandbox does not keep the slot",
			processes: func(t *testing.T, root string) {
				fakeProcess(t, root, 2020, "2020\t20", fmt.Sprintf(podCgroupFmt, testPodUID, sandboxCID))
			},
			want: 100,
		},
		{
			name: "same PID in another Pod does not keep the slot",
			processes: func(t *testing.T, root string) {
				fakeProcess(t, root, 2020, "2020\t20", fmt.Sprintf(podCgroupFmt, otherPodUID, testCID))
			},
			want: 100,
		},
		{
			name: "container that does not run keeps no slot",
			pod: func() *corev1.Pod {
				pod := testPod()
				pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
				return pod
			},
			want: 100,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			fakeProcess(t, root, 1010, "1010\t10", mine)
			if tt.processes != nil {
				tt.processes(t, root)
			}
			pod := testPod()
			if tt.pod != nil {
				pod = tt.pod()
			}
			calls := 0
			inv := NewProcessInventoryForTest(gpus(&calls, map[string][]uint32{testGPU: {1010}}), root)
			live, err := inv.LiveUsage(v1Usage([]string{testGPU}, slots...), pod)
			if err != nil {
				t.Fatal(err)
			}
			if got := live.DeviceMemoryTotal(0); got != tt.want {
				t.Errorf("DeviceMemoryTotal = %d, want %d", got, tt.want)
			}
		})
	}
}

// When procfs cannot show whether the container still runs a process with the
// slot's PID, every slot stays counted.
func TestLiveUsageKeepsSlotsWithoutContainerProcesses(t *testing.T) {
	slots := []testSlot{{pid: 10, status: 1, total: []uint64{100}}, {pid: 20, status: 1, total: []uint64{1000}}}
	tests := []struct {
		name string
		pod  func() *corev1.Pod
	}{
		{name: "no process of the running container in procfs", pod: func() *corev1.Pod { return testPod() }},
		{name: "container missing from the Pod status", pod: func() *corev1.Pod {
			pod := testPod()
			pod.Status.ContainerStatuses = nil
			return pod
		}},
		{name: "no Pod", pod: func() *corev1.Pod { return nil }},
		{name: "unknown runtime ID", pod: func() *corev1.Pod {
			pod := testPod()
			pod.Status.ContainerStatuses[0].ContainerID = "containerd://not-an-id"
			return pod
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			// A process outside Kubernetes and the sandbox share the PIDs.
			fakeProcess(t, root, 10, "10", "0::/system.slice/cron.service\n")
			fakeProcess(t, root, 3030, "3030\t20", fmt.Sprintf(podCgroupFmt, testPodUID, strings.Repeat("e", 64)))
			calls := 0
			inv := NewProcessInventoryForTest(gpus(&calls, map[string][]uint32{testGPU: nil}), root)
			live, err := inv.LiveUsage(v1Usage([]string{testGPU}, slots...), tt.pod())
			if err == nil {
				t.Fatal("LiveUsage returned no error")
			}
			if got := live.DeviceMemoryTotal(0); got != 1100 {
				t.Errorf("DeviceMemoryTotal = %d, want 1100", got)
			}
		})
	}
}

func TestTaskExited(t *testing.T) {
	tests := []struct {
		status string
		want   bool
	}{
		{status: "State:\tS (sleeping)\nThreads:\t1\n", want: false},
		{status: "State:\tZ (zombie)\nThreads:\t1\n", want: true},
		{status: "State:\tX (dead)\nThreads:\t0\n", want: true},
		{status: "State:\tZ (zombie)\nThreads:\t4\n", want: false},
		{status: "State:\tZ (zombie)\n", want: false},
		{status: "Threads:\t1\n", want: false},
	}
	for _, tt := range tests {
		if got := taskExited([]byte(tt.status)); got != tt.want {
			t.Errorf("taskExited(%q) = %v, want %v", tt.status, got, tt.want)
		}
	}
}
