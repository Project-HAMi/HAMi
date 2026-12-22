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

package scheduler

import (
	"fmt"
	"io"
	"os"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// Benchmarks for the scoring path Filter runs on every scheduling attempt.
// They exist to give a reproducible baseline for changes to scoreNode and
// calcScoreWithOptions, whose cost grows with candidate-node count: scoreNode
// deep-copies the whole NodeUsage once for the app containers and once more
// per non-sidecar init container, and calcScoreWithOptions scores candidates
// concurrently. Allocation counts matter as much as wall time here, so every
// benchmark reports them.
//
// TestMain registers the real NVIDIA backend for this package, so these
// measure the production Fit implementation rather than a stub.

const (
	benchDeviceCount     = 10
	benchDeviceTotalMem  = 8192
	benchDeviceTotalCore = 100
	benchMemreq          = 1024
	benchCoresreq        = 10
)

// quietKlog silences klog for the duration of a benchmark. Fit logs once per
// container request at Info level, so writing those lines out would otherwise
// dominate both the timing and the allocation counts. SetOutput alone is not
// enough: klog defaults to logtostderr, which writes to stderr directly and
// never consults the configured output.
func quietKlog(b *testing.B) {
	b.Helper()
	klog.LogToStderr(false)
	klog.SetOutput(io.Discard)
	b.Cleanup(func() {
		klog.SetOutput(os.Stderr)
		klog.LogToStderr(true)
	})
}

// newBenchmarkNodes builds nodeCount nodes carrying gpusPerNode idle NVIDIA
// devices each. NodeInfo is populated so scoreNode reads it directly instead
// of reaching for the node lister, which keeps the benchmark to the scoring
// path.
func newBenchmarkNodes(nodeCount, gpusPerNode int) *map[string]*NodeUsage {
	nodes := make(map[string]*NodeUsage, nodeCount)
	for i := range nodeCount {
		nodeName := fmt.Sprintf("node-%d", i)
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
		deviceLists := make([]*policy.DeviceListsScore, 0, gpusPerNode)
		for j := range gpusPerNode {
			dev := makeDevice(
				fmt.Sprintf("%s-gpu-%d", nodeName, j),
				j%2, // spread devices over two NUMA nodes.
				nvidia.NvidiaGPUDevice,
				0, benchDeviceCount, benchDeviceTotalMem, 0, 0, benchDeviceTotalCore,
			)
			deviceLists = append(deviceLists, &policy.DeviceListsScore{Device: dev})
		}
		nodes[nodeName] = &NodeUsage{
			Node:     node,
			NodeInfo: &device.NodeInfo{ID: nodeName, Node: node},
			Devices: policy.DeviceUsageList{
				Policy:      util.GPUSchedulerPolicyBinpack.String(),
				DeviceLists: deviceLists,
			},
		}
	}
	return &nodes
}

// newBenchmarkPod returns a pod with initContainers non-sidecar init
// containers and a single app container. Init containers are left without a
// RestartPolicy so util.IsSidecarContainer treats them as regular init
// containers, which is the shape that makes scoreNode take an extra
// NodeUsage copy per container.
func newBenchmarkPod(initContainers int) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "bench-pod", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app"}},
		},
	}
	for i := range initContainers {
		pod.Spec.InitContainers = append(pod.Spec.InitContainers,
			corev1.Container{Name: fmt.Sprintf("init-%d", i)})
	}
	return pod
}

// newBenchmarkRequests mirrors what device.Resourcereqs produces for a pod
// built by newBenchmarkPod: one entry per init container first, then one per
// app container, each asking for a single NVIDIA device.
func newBenchmarkRequests(initContainers int) device.PodDeviceRequests {
	request := device.ContainerDeviceRequest{
		Nums:     1,
		Type:     nvidia.NvidiaGPUDevice,
		Memreq:   benchMemreq,
		Coresreq: benchCoresreq,
	}
	reqs := make(device.PodDeviceRequests, 0, initContainers+1)
	for range initContainers + 1 {
		reqs = append(reqs, device.ContainerDeviceRequests{nvidia.NvidiaGPUDevice: request})
	}
	return reqs
}

// BenchmarkCalcScore measures the whole candidate-node scoring pass across
// cluster sizes.
//
// The fixture is rebuilt on every iteration because scoring is not read-only:
// applyPeakUsage writes the resulting usage back onto the input NodeUsage, so
// reusing one fixture would accumulate usage until the devices stopped fitting
// and the benchmark quietly switched to measuring the rejection path. The
// rebuild happens with the timer stopped so it is excluded from both the time
// and the allocation figures.
func BenchmarkCalcScore(b *testing.B) {
	sizes := []struct {
		nodes       int
		gpusPerNode int
	}{
		{nodes: 10, gpusPerNode: 4},
		{nodes: 100, gpusPerNode: 8},
		{nodes: 1000, gpusPerNode: 8},
	}

	quietKlog(b)

	scheduler := &Scheduler{}
	pod := newBenchmarkPod(0)
	requests := newBenchmarkRequests(0)

	for _, size := range sizes {
		b.Run(fmt.Sprintf("nodes=%d/gpus=%d", size.nodes, size.gpusPerNode), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				nodes := newBenchmarkNodes(size.nodes, size.gpusPerNode)
				failedNodes := make(map[string]string)
				b.StartTimer()

				if _, err := scheduler.calcScoreWithOptions(nodes, requests, pod, failedNodes, false, false); err != nil {
					b.Fatalf("calcScoreWithOptions returned an error: %v", err)
				}
			}
		})
	}
}

// BenchmarkScoreNode measures a single node in isolation, without the
// concurrent fan-out, while varying the number of non-sidecar init
// containers. Each one costs an additional NodeUsage deep copy, so the
// spread across these cases is the per-init-container scoring cost.
func BenchmarkScoreNode(b *testing.B) {
	quietKlog(b)

	scheduler := &Scheduler{}
	weights := util.DefaultDeviceScoringWeights()
	nodePolicy := util.NodeSchedulerPolicyBinpack.String()

	for _, initContainers := range []int{0, 1, 4} {
		b.Run(fmt.Sprintf("initContainers=%d", initContainers), func(b *testing.B) {
			pod := newBenchmarkPod(initContainers)
			requests := newBenchmarkRequests(initContainers)

			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				nodes := *newBenchmarkNodes(1, 8)
				node := nodes["node-0"]
				b.StartTimer()

				result := scheduler.scoreNode("node-0", node, requests, pod, nodePolicy, nil, weights)
				if result.err != nil {
					b.Fatalf("scoreNode returned an error: %v", result.err)
				}
				if result.score == nil {
					b.Fatalf("scoreNode did not fit the pod: %s", result.reason)
				}
			}
		})
	}
}

// TestBenchmarkScoreFixturesFit keeps the benchmark fixtures on the successful
// scheduling path. Without this check, a fixture change could make a benchmark
// measure rejection handling instead of score calculation.
func TestBenchmarkScoreFixturesFit(t *testing.T) {
	scheduler := &Scheduler{}
	pod := newBenchmarkPod(0)
	requests := newBenchmarkRequests(0)

	nodes := newBenchmarkNodes(2, 4)
	scores, err := scheduler.calcScoreWithOptions(nodes, requests, pod, make(map[string]string), false, false)
	if err != nil {
		t.Fatalf("calcScoreWithOptions returned an error: %v", err)
	}
	if len(scores.NodeList) != 2 {
		t.Fatalf("calcScoreWithOptions returned %d fitting nodes, want 2", len(scores.NodeList))
	}

	nodes = newBenchmarkNodes(1, 4)
	result := scheduler.scoreNode("node-0", (*nodes)["node-0"], requests, pod,
		util.NodeSchedulerPolicyBinpack.String(), nil, util.DefaultDeviceScoringWeights())
	if result.err != nil {
		t.Fatalf("scoreNode returned an error: %v", result.err)
	}
	if result.score == nil {
		t.Fatalf("scoreNode did not fit the benchmark pod: %s", result.reason)
	}
}

// benchTenantPod includes nested fields to exercise Pod copying costs.
func benchTenantPod(index int) *corev1.Pod {
	envs := make([]corev1.EnvVar, 0, 20)
	for i := range 20 {
		envs = append(envs, corev1.EnvVar{Name: fmt.Sprintf("ENV_%d", i), Value: fmt.Sprintf("value-%d-%d", index, i)})
	}
	mounts := make([]corev1.VolumeMount, 0, 6)
	for i := range 6 {
		mounts = append(mounts, corev1.VolumeMount{Name: fmt.Sprintf("vol-%d", i), MountPath: fmt.Sprintf("/mnt/%d", i)})
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        fmt.Sprintf("tenant-pod-%d", index),
			Namespace:   "default",
			UID:         k8stypes.UID(fmt.Sprintf("tenant-uid-%d", index)),
			Labels:      map[string]string{"app": "train", "release": "v1", "team": "ml"},
			Annotations: map[string]string{util.AssignedNodeAnnotations: "node-0"},
		},
		Spec: corev1.PodSpec{
			NodeName:   "node-0",
			Containers: []corev1.Container{{Name: "main", Image: "example.com/train:v1", Env: envs, VolumeMounts: mounts}},
			Volumes:    []corev1.Volume{{Name: "vol-0"}, {Name: "vol-1"}},
		},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "main", Image: "example.com/train:v1", Ready: true}},
		},
	}
}

// occupyBenchmarkNode marks every device on the node as hosting podsPerGPU
// tenants, the way getNodesUsage does when it replays cached allocations.
func occupyBenchmarkNode(node *NodeUsage, podsPerGPU int) {
	index := 0
	for _, deviceList := range node.Devices.DeviceLists {
		dev := deviceList.Device
		for range podsPerGPU {
			dev.PodInfos = append(dev.PodInfos, &device.PodInfo{Pod: benchTenantPod(index), NodeID: node.NodeInfo.ID})
			dev.Used++
			dev.Usedmem += benchMemreq
			dev.Usedcores += benchCoresreq
			index++
		}
	}
}

// BenchmarkScoreNodeOccupied measures one node whose devices already host
// other pods. Their PodInfos ride along in the NodeUsage copy scoreNode
// takes, so the spread across these cases is what resident pods cost per
// candidate node.
func BenchmarkScoreNodeOccupied(b *testing.B) {
	quietKlog(b)

	scheduler := &Scheduler{}
	weights := util.DefaultDeviceScoringWeights()
	nodePolicy := util.NodeSchedulerPolicyBinpack.String()
	pod := newBenchmarkPod(0)
	requests := newBenchmarkRequests(0)

	for _, podsPerGPU := range []int{0, 2, 4} {
		b.Run(fmt.Sprintf("podsPerGPU=%d", podsPerGPU), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				nodes := *newBenchmarkNodes(1, 8)
				node := nodes["node-0"]
				occupyBenchmarkNode(node, podsPerGPU)
				b.StartTimer()

				result := scheduler.scoreNode("node-0", node, requests, pod, nodePolicy, nil, weights)
				if result.err != nil {
					b.Fatalf("scoreNode returned an error: %v", result.err)
				}
				if result.score == nil {
					b.Fatalf("scoreNode did not fit the pod: %s", result.reason)
				}
			}
		})
	}
}

// newBenchmarkScheduler builds a Scheduler whose node cache holds nodeCount
// nodes of gpusPerNode devices each, and whose pod cache holds podCount pods
// spread across them, each holding one device.
func newBenchmarkScheduler(nodeCount, gpusPerNode, podCount int) *Scheduler {
	nodeManager := newNodeManager()
	nodeNames := make([]string, 0, nodeCount)
	for i := range nodeCount {
		nodeName := fmt.Sprintf("node-%d", i)
		nodeNames = append(nodeNames, nodeName)
		nodeManager.addNode(nodeName, testNodeInfo(nodeName, gpusPerNode))
	}

	podManager := device.NewPodManager()
	for i := range podCount {
		nodeName := nodeNames[i%nodeCount]
		podManager.AddPod(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("pod-%d", i),
				Namespace: "default",
				UID:       k8stypes.UID(fmt.Sprintf("uid-%d", i)),
			},
		}, nodeName, device.PodDevices{
			nvidia.NvidiaGPUDevice: device.PodSingleDevice{
				device.ContainerDevices{{
					UUID:      fmt.Sprintf("%s-gpu-%d", nodeName, i%gpusPerNode),
					Type:      nvidia.NvidiaGPUDevice,
					Usedmem:   benchMemreq,
					Usedcores: benchCoresreq,
				}},
			},
		})
	}

	return &Scheduler{nodeManager: nodeManager, podManager: podManager}
}

// BenchmarkGetNodesUsage measures rebuilding the usage snapshot, which Filter
// does once per scheduling attempt. It passes a single candidate node, which is
// the shape Filter uses when kube-scheduler has already narrowed the field, so
// the figures show how much of the cost is proportional to the whole cluster
// rather than to the candidates.
func BenchmarkGetNodesUsage(b *testing.B) {
	sizes := []struct {
		nodes       int
		gpusPerNode int
		pods        int
	}{
		{nodes: 50, gpusPerNode: 8, pods: 1000},
		{nodes: 100, gpusPerNode: 16, pods: 5000},
	}

	quietKlog(b)

	for _, size := range sizes {
		b.Run(fmt.Sprintf("nodes=%d/gpus=%d/pods=%d", size.nodes, size.gpusPerNode, size.pods), func(b *testing.B) {
			scheduler := newBenchmarkScheduler(size.nodes, size.gpusPerNode, size.pods)
			task := newBenchmarkPod(0)
			candidates := []string{"node-0"}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if _, _, _, err := scheduler.getNodesUsage(&candidates, task); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkCandidatePodSnapshots keeps candidate-node occupancy fixed while
// varying unrelated pods, and includes all nodes as a control.
func BenchmarkCandidatePodSnapshots(b *testing.B) {
	quietKlog(b)
	for _, remotePods := range []int{0, 1000, 5000} {
		b.Run(fmt.Sprintf("remote=%d", remotePods), func(b *testing.B) {
			s := newBenchmarkScheduler(501, 8, 0)
			nodes := make([]string, 501)
			for i := range nodes {
				nodes[i] = fmt.Sprintf("node-%d", i)
			}
			for i := range 50 + remotePods {
				node := nodes[0]
				if i >= 50 {
					node = nodes[1+(i-50)/10]
				}
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pod-%d", i), Namespace: "default", UID: k8stypes.UID(fmt.Sprintf("uid-%d", i))}}
				s.podManager.AddPod(pod, node, device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: fmt.Sprintf("%s-gpu-%d", node, i%8), Type: nvidia.NvidiaGPUDevice, Usedmem: benchMemreq, Usedcores: benchCoresreq}}}})
			}
			for _, tc := range []struct {
				name  string
				nodes []string
			}{{"candidate", nodes[:1]}, {"all", nodes}} {
				b.Run(tc.name, func(b *testing.B) {
					task := newBenchmarkPod(0)
					b.ReportAllocs()
					b.ResetTimer()
					for range b.N {
						if _, _, _, err := s.getNodesUsage(&tc.nodes, task); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}
