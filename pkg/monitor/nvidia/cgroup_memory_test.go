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
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	mock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/Project-HAMi/HAMi/pkg/device"
	nv "github.com/Project-HAMi/HAMi/pkg/device/nvidia"
)

const (
	mib = uint64(1) << 20
	// sidecarCID is a second container of the Pod of testCID.
	sidecarCID = "1111111111111111111111111111111111111111111111111111111111111111"
)

// cgroupTestPod returns a Pod whose running "main" container shares the GPUs.
func cgroupTestPod(uid, runtimeID string, gpus ...string) *corev1.Pod {
	var devices device.ContainerDevices
	for _, uuid := range gpus {
		devices = append(devices, device.ContainerDevice{UUID: uuid, Type: nv.NvidiaGPUDevice, Usedmem: 4096})
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "pod-" + uid[:8], UID: types.UID(uid), Annotations: wholeGPUAnnotation(devices)},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: "main", ContainerID: "containerd://" + runtimeID,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}},
	}
}

// cgroupTestContainer returns the "main" container of cgroupTestPod.
func cgroupTestContainer(uid, runtimeID string, gpus ...string) cgroupContainer {
	pod := cgroupTestPod(uid, runtimeID, gpus...)
	c := cgroupContainer{pod: pod, name: "main", runtimeID: runtimeID}
	for _, uuid := range gpus {
		c.devices = append(c.devices, device.ContainerDevice{UUID: uuid, Usedmem: 4096})
	}
	return c
}

func cgroupDeviceInfo(uuid, mode string, custom map[string]any) *device.DeviceInfo {
	return &device.DeviceInfo{ID: uuid, Mode: mode, CustomInfo: custom}
}

func TestUnmonitoredContainers(t *testing.T) {
	const key = testPodUID + "_main"
	for _, tc := range []struct {
		name      string
		change    func(pod *corev1.Pod)
		monitored map[string]struct{}
		cacheDir  bool
		want      []string
	}{
		{name: "running container", want: []string{key}},
		{name: "already reported", monitored: map[string]struct{}{key: {}}},
		{name: "HAMi-core container that has not used the GPU yet", cacheDir: true},
		{name: "waiting container", change: func(p *corev1.Pod) {
			p.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{}}
		}},
		{name: "terminated container", change: func(p *corev1.Pod) {
			p.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
		}},
		{name: "no container status", change: func(p *corev1.Pod) { p.Status.ContainerStatuses = nil }},
		{name: "no runtime ID", change: func(p *corev1.Pod) { p.Status.ContainerStatuses[0].ContainerID = "" }},
		{name: "failed Pod with a stale container status", change: func(p *corev1.Pod) { p.Status.Phase = corev1.PodFailed }},
		{name: "no allocation", change: func(p *corev1.Pod) { p.Annotations = nil }},
		{name: "container without a GPU", change: func(p *corev1.Pod) {
			p.Annotations = wholeGPUAnnotation(device.ContainerDevices{})
		}},
		{name: "malformed allocation", change: func(p *corev1.Pod) {
			p.Annotations = map[string]string{nv.AllocatedDevicesAnnotation: testGPU + ",NVIDIA,many,0:;"}
		}},
		{name: "allocation for a container the Pod does not have", change: func(p *corev1.Pod) { p.Spec.Containers = nil }},
		{name: "sidecar", change: func(p *corev1.Pod) {
			gpu := device.ContainerDevices{{UUID: testGPU, Type: nv.NvidiaGPUDevice, Usedmem: 4096}}
			p.Annotations = wholeGPUAnnotation(gpu, device.ContainerDevices{})
			p.Spec.InitContainers = []corev1.Container{{Name: "sidecar"}}
			p.Status.InitContainerStatuses = []corev1.ContainerStatus{{
				Name: "sidecar", ContainerID: "containerd://" + otherCID,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}}
		}, want: []string{testPodUID + "_sidecar"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &ContainerLister{containerPath: t.TempDir()}
			if tc.cacheDir {
				assert.NilError(t, os.Mkdir(filepath.Join(l.containerPath, key), 0o755))
			}
			pod := cgroupTestPod(testPodUID, testCID, testGPU)
			if tc.change != nil {
				tc.change(pod)
			}
			var got []string
			for _, c := range l.unmonitoredContainers([]*corev1.Pod{pod}, tc.monitored) {
				got = append(got, c.key())
			}
			assert.DeepEqual(t, got, tc.want)
		})
	}
}

func TestTimeSlicedCgroup(t *testing.T) {
	timeSlicing := map[string]any{nv.CgroupComputeModeKey: nv.CgroupComputeTimeSlicing}
	shared := cgroupDeviceInfo(secondGPU, nv.CgroupMode, timeSlicing)
	for _, tc := range []struct {
		name  string
		first *device.DeviceInfo
		want  bool
	}{
		{"time-slicing", cgroupDeviceInfo(testGPU, nv.CgroupMode, timeSlicing), true},
		{"default compute mode", cgroupDeviceInfo(testGPU, nv.CgroupMode, nil), true},
		{"mps-v3", cgroupDeviceInfo(testGPU, nv.CgroupMode, map[string]any{nv.CgroupComputeModeKey: nv.CgroupComputeMPSV3}), false},
		{"unknown compute mode", cgroupDeviceInfo(testGPU, nv.CgroupMode, map[string]any{nv.CgroupComputeModeKey: "new"}), false},
		{"hami-core", cgroupDeviceInfo(testGPU, nv.HamiCoreMode, nil), false},
		{"mode not registered", cgroupDeviceInfo(testGPU, "", nil), false},
		{"mig", cgroupDeviceInfo(testGPU, nv.MigMode, nil), false},
		{"GPU not registered", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registered := map[string]*device.DeviceInfo{testGPU: tc.first, secondGPU: shared}
			assert.Equal(t, timeSlicedCgroup(device.ContainerDevices{{UUID: testGPU}, {UUID: secondGPU}}, registered), tc.want)
		})
	}
}

// cgroupGPU is what NVML lists on a GPU: the memory in MiB of each compute and
// graphics PID.
type cgroupGPU struct {
	compute, graphics map[uint32]uint64
	err               nvml.Return
}

func cgroupLookup(gpus map[string]cgroupGPU) func(string) (nvml.Device, nvml.Return) {
	list := func(pids map[uint32]uint64, ret nvml.Return) func() ([]nvml.ProcessInfo, nvml.Return) {
		return func() ([]nvml.ProcessInfo, nvml.Return) {
			var processes []nvml.ProcessInfo
			for pid, used := range pids {
				if used != memoryNotAvailable {
					used *= mib
				}
				processes = append(processes, nvml.ProcessInfo{Pid: pid, UsedGpuMemory: used})
			}
			return processes, ret
		}
	}
	return func(uuid string) (nvml.Device, nvml.Return) {
		gpu, ok := gpus[uuid]
		if !ok {
			return nil, nvml.ERROR_GPU_IS_LOST
		}
		return &mock.Device{
			GetComputeRunningProcessesFunc:  list(gpu.compute, gpu.err),
			GetGraphicsRunningProcessesFunc: list(gpu.graphics, nvml.SUCCESS),
		}, nvml.SUCCESS
	}
}

// cgroupProc returns a procfs in which each PID has the cgroup file.
func cgroupProc(t *testing.T, cgroups map[uint32]string) string {
	t.Helper()
	root := t.TempDir()
	for pid, cgroup := range cgroups {
		fakeProcess(t, root, pid, fmt.Sprintf("%d\t1", pid), cgroup)
	}
	return root
}

func podCgroup(uid, runtimeID string) string { return fmt.Sprintf(podCgroupFmt, uid, runtimeID) }

func TestReadCgroupMemory(t *testing.T) {
	mine, neighbour := podCgroup(testPodUID, testCID), podCgroup(otherPodUID, otherCID)
	root := cgroupProc(t, map[uint32]string{
		100: mine,
		// crun moves the container below its scope.
		101: "0::/kubepods.slice/kubepods-pod" + testPodUID + ".slice/crio-" + testCID + ".scope/container\n",
		200: neighbour,
		// A private cgroup namespace shows a sibling Pod without kubepods, and
		// cgroup v1 repeats the path for each controller.
		201: "5:memory:/../pod" + otherPodUID + "/" + otherCID + "\n4:cpu:/../pod" + otherPodUID + "/" + otherCID + "\n",
		// A container of the same Pod that has no GPU allocated.
		300: podCgroup(testPodUID, sidecarCID),
		400: "0::/system.slice/nvidia-persistenced.service\n",
	})
	lookup := cgroupLookup(map[string]cgroupGPU{
		testGPU: {
			compute: map[uint32]uint64{100: 100, 101: 20, 200: 300, 300: 7, 400: 9},
			// A process in both lists is counted once.
			graphics: map[uint32]uint64{100: 100, 201: 50},
		},
		// The neighbour is idle here: this zero was read, so it is reported.
		secondGPU: {compute: map[uint32]uint64{100: 1}},
	})
	first := cgroupTestContainer(testPodUID, testCID, testGPU, secondGPU)
	second := cgroupTestContainer(otherPodUID, otherCID, testGPU, secondGPU)

	got, err := readCgroupMemory(lookup, root, []cgroupContainer{first, second})
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []CgroupMemoryUsage{
		{Pod: first.pod, Container: "main", Index: 0, UUID: testGPU, Used: 120 * mib, Limit: 4096 * mib},
		{Pod: first.pod, Container: "main", Index: 1, UUID: secondGPU, Used: mib, Limit: 4096 * mib},
		{Pod: second.pod, Container: "main", Index: 0, UUID: testGPU, Used: 350 * mib, Limit: 4096 * mib},
		{Pod: second.pod, Container: "main", Index: 1, UUID: secondGPU, Used: 0, Limit: 4096 * mib},
	})
}

// Two containers of one Pod share a GPU. Each gets the usage of its own
// processes and, in bytes, the limit its allocation records in MiB.
func TestReadCgroupMemoryOfContainersInOnePod(t *testing.T) {
	gpu := func(mem int64) device.ContainerDevices {
		return device.ContainerDevices{{UUID: testGPU, Type: nv.NvidiaGPUDevice, Usedmem: mem}}
	}
	pod := cgroupTestPod(testPodUID, testCID, testGPU)
	pod.Annotations = wholeGPUAnnotation(gpu(4096), gpu(1000))
	pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "worker"})
	pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{
		Name: "worker", ContainerID: "containerd://" + sidecarCID,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	})
	root := cgroupProc(t, map[uint32]string{100: podCgroup(testPodUID, testCID), 101: podCgroup(testPodUID, sidecarCID)})
	lookup := cgroupLookup(map[string]cgroupGPU{testGPU: {compute: map[uint32]uint64{100: 300, 101: 50}}})
	l := &ContainerLister{containerPath: t.TempDir()}

	got, err := readCgroupMemory(lookup, root, l.unmonitoredContainers([]*corev1.Pod{pod}, nil))
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []CgroupMemoryUsage{
		{Pod: pod, Container: "main", UUID: testGPU, Used: 300 * mib, Limit: 4096 * mib},
		{Pod: pod, Container: "worker", UUID: testGPU, Used: 50 * mib, Limit: 1000 * mib},
	})
}

func TestReadCgroupMemoryOmitsWhatItCannotRead(t *testing.T) {
	root := cgroupProc(t, map[uint32]string{
		100: podCgroup(testPodUID, testCID),
		200: podCgroup(otherPodUID, otherCID),
	})
	broken := cgroupTestContainer(testPodUID, testCID, testGPU)
	healthy := cgroupTestContainer(otherPodUID, otherCID, secondGPU)
	want := []CgroupMemoryUsage{{Pod: healthy.pod, Container: "main", UUID: secondGPU, Used: mib, Limit: 4096 * mib}}
	readable := cgroupGPU{compute: map[uint32]uint64{200: 1}}

	for _, tc := range []struct {
		name      string
		container cgroupContainer
		gpus      map[string]cgroupGPU
		wantErr   string
	}{
		{"GPU lost", broken, map[string]cgroupGPU{secondGPU: readable}, "GPU lookup"},
		{"process list unreadable", broken, map[string]cgroupGPU{
			testGPU: {err: nvml.ERROR_UNKNOWN}, secondGPU: readable,
		}, "process inventory"},
		// PID 999 stays listed on the GPU but has no procfs entry, so the sum
		// for this GPU would miss its memory.
		{"process hidden from procfs", broken, map[string]cgroupGPU{
			testGPU: {compute: map[uint32]uint64{100: 1, 999: 1}}, secondGPU: readable,
		}, "not visible in procfs"},
		{"process memory not reported", broken, map[string]cgroupGPU{
			testGPU: {compute: map[uint32]uint64{100: memoryNotAvailable}}, secondGPU: readable,
		}, "does not report the memory"},
		// An unknown cgroup layout must not read as an idle container.
		{"container without a process in procfs", cgroupTestContainer(testPodUID, sidecarCID, testGPU), map[string]cgroupGPU{
			testGPU: {}, secondGPU: readable,
		}, "no process found in procfs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readCgroupMemory(cgroupLookup(tc.gpus), root, []cgroupContainer{tc.container, healthy})
			assert.ErrorContains(t, err, tc.wantErr)
			assert.DeepEqual(t, got, want)
		})
	}
}

// Only a container without a process on its GPU needs all of procfs.
func TestReadCgroupMemoryKeepsReadableContainersWhenProcfsIsNot(t *testing.T) {
	root := cgroupProc(t, map[uint32]string{200: podCgroup(otherPodUID, otherCID)})
	assert.NilError(t, os.MkdirAll(filepath.Join(root, "300", "cgroup"), 0o755))
	idle := cgroupTestContainer(testPodUID, testCID, testGPU, secondGPU)
	busy := cgroupTestContainer(otherPodUID, otherCID, secondGPU)
	lookup := cgroupLookup(map[string]cgroupGPU{testGPU: {}, secondGPU: {compute: map[uint32]uint64{200: 1}}})

	got, err := readCgroupMemory(lookup, root, []cgroupContainer{idle, busy})
	assert.ErrorContains(t, err, "PID 300")
	assert.Equal(t, strings.Count(err.Error(), "PID 300"), 1, "one failed read is one error")
	assert.DeepEqual(t, got, []CgroupMemoryUsage{{Pod: busy.pod, Container: "main", UUID: secondGPU, Used: mib, Limit: 4096 * mib}})
}

func TestReadCgroupMemorySkipsExitedProcess(t *testing.T) {
	root := cgroupProc(t, map[uint32]string{100: podCgroup(testPodUID, testCID)})
	calls := 0
	lookup := func(string) (nvml.Device, nvml.Return) {
		return &mock.Device{
			// PID 999 exits between the listing and the procfs read.
			GetComputeRunningProcessesFunc: func() ([]nvml.ProcessInfo, nvml.Return) {
				calls++
				processes := []nvml.ProcessInfo{{Pid: 100, UsedGpuMemory: mib}}
				if calls == 1 {
					processes = append(processes, nvml.ProcessInfo{Pid: 999, UsedGpuMemory: mib})
				}
				return processes, nvml.SUCCESS
			},
			GetGraphicsRunningProcessesFunc: func() ([]nvml.ProcessInfo, nvml.Return) { return nil, nvml.SUCCESS },
		}, nvml.SUCCESS
	}
	c := cgroupTestContainer(testPodUID, testCID, testGPU)

	got, err := readCgroupMemory(lookup, root, []cgroupContainer{c})
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []CgroupMemoryUsage{{Pod: c.pod, Container: "main", UUID: testGPU, Used: mib, Limit: 4096 * mib}})
}

func TestCgroupMemoryUsages(t *testing.T) {
	registration := func(mode string) map[string]string {
		return map[string]string{nv.RegisterAnnos: device.MarshalNodeDevices([]*device.DeviceInfo{cgroupDeviceInfo(testGPU, mode, nil)})}
	}
	pods := []*corev1.Pod{cgroupTestPod(testPodUID, testCID, testGPU)}

	t.Run("a node whose containers are all reported is not read", func(t *testing.T) {
		l := newListerForHTTP(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("read the node") }))
		got, err := l.CgroupMemoryUsages(pods, map[string]struct{}{testPodUID + "_main": {}})
		assert.NilError(t, err)
		assert.Equal(t, len(got), 0)
	})

	t.Run("containers in another mode are not a failure", func(t *testing.T) {
		got, err := serveNodeForTest(t, http.StatusOK, registration(nv.MigMode)).CgroupMemoryUsages(pods, nil)
		assert.NilError(t, err)
		assert.Equal(t, len(got), 0)
	})

	t.Run("an unreadable node is a failure", func(t *testing.T) {
		got, err := serveNodeForTest(t, http.StatusForbidden, nil).CgroupMemoryUsages(pods, nil)
		assert.ErrorContains(t, err, "failed to get node")
		assert.Equal(t, len(got), 0)
	})

	t.Run("a cgroup container that cannot be read is a failure, not zero", func(t *testing.T) {
		// The test has neither the fake GPU nor, on most machines, NVML.
		got, err := serveNodeForTest(t, http.StatusOK, registration(nv.CgroupMode)).CgroupMemoryUsages(pods, nil)
		assert.Assert(t, err != nil)
		assert.Equal(t, len(got), 0)
	})
}
