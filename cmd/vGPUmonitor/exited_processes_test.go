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

package main

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Project-HAMi/HAMi/pkg/monitor/nvidia"
	v1 "github.com/Project-HAMi/HAMi/pkg/monitor/nvidia/v1"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// testContainerID is the runtime ID of the "main" container.
const testContainerID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// v1Region returns a v1 shared region on one GPU whose slots hold the given
// device memory, keyed by container PID.
func v1Region(uuid string, used map[int32]uint64) []byte {
	const procs, slot, total, status, procnum = 1856, 1960, 8 + 32, 1928, 2008896
	b := make([]byte, v1.MinSize())
	binary.LittleEndian.PutUint32(b[0:], nvidia.SharedRegionMagicFlag)
	binary.LittleEndian.PutUint32(b[4:], 1)
	binary.LittleEndian.PutUint64(b[56:], 1)
	copy(b[64:], uuid)
	i := 0
	for pid, v := range used {
		base := procs + i*slot
		binary.LittleEndian.PutUint32(b[base:], uint32(pid))
		binary.LittleEndian.PutUint64(b[base+total:], v)
		binary.LittleEndian.PutUint32(b[base+status:], 1)
		i++
	}
	binary.LittleEndian.PutUint32(b[procnum:], uint32(i))
	return b
}

func collectMemoryUsed(t *testing.T, info nvidia.UsageInfo) float64 {
	t.Helper()
	nodeName := "test-node"
	t.Setenv(util.NodeNameEnvName, nodeName)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "p",
			Namespace: "default",
			UID:       "11111111-2222-3333-4444-555555555555",
			Labels:    map[string]string{util.AssignedNodeAnnotations: nodeName},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name:        "main",
			ContainerID: "containerd://" + testContainerID,
			State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}},
	}
	podInformer := informers.NewSharedInformerFactory(fake.NewSimpleClientset(pod), 0).Core().V1().Pods()
	if err := podInformer.Informer().GetIndexer().Add(pod); err != nil {
		t.Fatal(err)
	}
	lister := &nvidia.ContainerLister{}
	lister.SetContainersForTest(map[string]*nvidia.ContainerUsage{
		"main": {PodUID: string(pod.UID), ContainerName: "main", Info: info},
	})
	cc := ClusterManagerCollector{ClusterManager: &ClusterManager{PodLister: podInformer.Lister(), containerLister: lister}}
	ch := make(chan prometheus.Metric, 100)
	if err := cc.collectPodAndContainerInfo(ch); err != nil {
		t.Fatal(err)
	}
	close(ch)
	for m := range ch {
		if m.Desc() != ctrvGPUdesc {
			continue
		}
		pb := &dto.Metric{}
		if err := m.Write(pb); err != nil {
			t.Fatal(err)
		}
		return pb.GetGauge().GetValue()
	}
	t.Fatal("no hami_vgpu_memory_used_bytes sample")
	return 0
}

func TestCollectPodAndContainerInfoLeavesOutExitedProcesses(t *testing.T) {
	const gpu = "GPU-12345678-1234-1234-1234-123456789012"
	root := t.TempDir()
	dir := filepath.Join(root, "1010")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "status"), []byte("NSpid:\t1010\t10\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cgroup := "0::/kubepods.slice/kubepods-pod11111111_2222_3333_4444_555555555555.slice/cri-containerd-" +
		testContainerID + ".scope\n"
	if err := os.WriteFile(filepath.Join(dir, "cgroup"), []byte(cgroup), 0o644); err != nil {
		t.Fatal(err)
	}
	// PID 10 still runs on the GPU; PID 20 was killed and left its slot.
	info := v1.CastSpec(v1Region(gpu, map[int32]uint64{10: 100, 20: 1000}))

	orig := newProcessInventory
	t.Cleanup(func() { newProcessInventory = orig })

	newProcessInventory = func() (*nvidia.ProcessInventory, error) {
		return nvidia.NewProcessInventoryForTest(func(uuid string) (map[uint32]struct{}, error) {
			if uuid != gpu {
				t.Errorf("listed processes of %q, want %q", uuid, gpu)
			}
			return map[uint32]struct{}{1010: {}}, nil
		}, root), nil
	}
	if got := collectMemoryUsed(t, info); got != 100 {
		t.Errorf("with a process inventory: memory used = %v, want 100", got)
	}

	// Without one, for example outside the host PID namespace, every slot
	// stays counted.
	newProcessInventory = func() (*nvidia.ProcessInventory, error) {
		return nil, errors.New("not in the host PID namespace")
	}
	if got := collectMemoryUsed(t, info); got != 1100 {
		t.Errorf("without a process inventory: memory used = %v, want 1100", got)
	}
	if !inventoryUnavailableLogged.Load() {
		t.Error("an inventory outage was not marked as logged")
	}

	// A working inventory ends the outage, so the next one is logged again.
	newProcessInventory = func() (*nvidia.ProcessInventory, error) {
		return nvidia.NewProcessInventoryForTest(func(string) (map[uint32]struct{}, error) {
			return map[uint32]struct{}{1010: {}}, nil
		}, root), nil
	}
	collectMemoryUsed(t, info)
	if inventoryUnavailableLogged.Load() {
		t.Error("a working inventory did not reset the outage log")
	}
}
