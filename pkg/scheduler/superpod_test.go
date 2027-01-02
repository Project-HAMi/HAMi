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
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"gotest.tools/v3/assert"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	appslisters "k8s.io/client-go/listers/apps/v1"
	batchlisters "k8s.io/client-go/listers/batch/v1"
	listerscorev1 "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// singleNodeReason is the reason a filter that rejects one whole node writes.
func singleNodeReason(reason string) string {
	return common.GenReason(map[string]int{reason: 1}, 1)
}

func resetSuperpodTestDevices(t *testing.T) {
	t.Helper()
	err := initTestDevices(t, &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "hami.io/gpu",
			ResourceMemoryName:           "hami.io/gpumem",
			ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
			ResourceCoreName:             "hami.io/gpucores",
			DefaultMemory:                0,
			DefaultCores:                 0,
			DefaultGPUNum:                1,
		},
	})
	assert.NilError(t, err)
}

func newSuperpodTestListers(t *testing.T, objects ...runtime.Object) (appslisters.ReplicaSetLister, appslisters.StatefulSetLister, batchlisters.JobLister) {
	t.Helper()
	replicaSets := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	statefulSets := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	jobs := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, obj := range objects {
		var indexer cache.Indexer
		switch obj := obj.(type) {
		case *appsv1.ReplicaSet:
			indexer = replicaSets
		case *appsv1.StatefulSet:
			indexer = statefulSets
		case *batchv1.Job:
			indexer = jobs
		default:
			t.Fatalf("unsupported test object type %T", obj)
		}
		assert.NilError(t, indexer.Add(obj))
	}
	return appslisters.NewReplicaSetLister(replicaSets), appslisters.NewStatefulSetLister(statefulSets), batchlisters.NewJobLister(jobs)
}

func TestEnsureSuperpodInformers(t *testing.T) {
	stopCh := make(chan struct{})
	defer close(stopCh)

	s := &Scheduler{
		informerFactory: informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0),
		stopCh:          stopCh,
	}
	if s.replicaSetLister != nil || s.statefulSetLister != nil || s.jobLister != nil {
		t.Fatal("SuperPod listers should not be initialized before the policy is used")
	}
	if err := s.ensureSuperpodInformers(); err != nil {
		t.Fatalf("ensureSuperpodInformers() error = %v", err)
	}
	if s.replicaSetLister == nil || s.statefulSetLister == nil || s.jobLister == nil {
		t.Fatal("expected all SuperPod controller listers to be initialized")
	}
}

func TestEnsureSuperpodInformersBoundsSyncWait(t *testing.T) {
	stopCh := make(chan struct{})
	defer close(stopCh)

	clientset := fake.NewSimpleClientset()
	clientset.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		<-stopCh
		return true, nil, errors.New("informer stopped")
	})
	s := &Scheduler{
		informerFactory:         informers.NewSharedInformerFactory(clientset, 0),
		stopCh:                  stopCh,
		superpodInformerTimeout: 30 * time.Millisecond,
	}

	err := s.ensureSuperpodInformers()
	assert.ErrorContains(t, err, "within 30ms")
	assert.Assert(t, !s.superpodInformersSynced)
}

func TestFilterSyncsSuperpodInformersOutsideAllocLock(t *testing.T) {
	resetSuperpodTestDevices(t)

	s := NewScheduler()
	t.Cleanup(s.Stop)
	pod := makeGPUPod("pod", "default", "", 1)
	pod.Labels[util.TaskIDLabel] = "task-1"
	pod.Annotations = map[string]string{
		util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicySuperpod.String(),
	}
	s.podLister = newTestPodLister(t, pod)

	clientset := fake.NewSimpleClientset()
	s.kubeClient = clientset
	s.informerFactory = informers.NewSharedInformerFactory(clientset, 0)
	replicaSetListStarted := make(chan struct{}, 1)
	clientset.PrependReactor("list", "replicasets", func(k8stesting.Action) (bool, runtime.Object, error) {
		select {
		case replicaSetListStarted <- struct{}{}:
		default:
		}
		<-s.stopCh
		return true, nil, errors.New("informer stopped")
	})

	filterDone := make(chan error, 1)
	go func() {
		_, err := s.Filter(extenderv1.ExtenderArgs{
			Pod:       pod,
			NodeNames: &[]string{},
		})
		filterDone <- err
	}()

	select {
	case <-replicaSetListStarted:
	case <-time.After(time.Second):
		t.Fatal("Filter did not start the SuperPod ReplicaSet informer")
	}

	if !s.allocLock.TryLock() {
		t.Fatal("Filter held allocLock while waiting for SuperPod informer sync")
	}
	s.allocLock.Unlock()

	s.Stop()
	select {
	case err := <-filterDone:
		assert.Assert(t, err != nil)
	case <-time.After(time.Second):
		t.Fatal("Filter did not return after informer sync was stopped")
	}
}

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

// makeGPUPod builds a pod that requests n GPU(s) via the hami.io/gpu resource
// limit, matching the device config registered in TestMain.
func makeGPUPod(name, namespace, taskID string, gpuCount int64) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       types.UID(name + "-uid"),
			Labels:    map[string]string{},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "worker",
					Image: "busybox",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"hami.io/gpu":      *resource.NewQuantity(gpuCount, resource.BinarySI),
							"hami.io/gpucores": *resource.NewQuantity(30, resource.BinarySI),
							"hami.io/gpumem":   *resource.NewQuantity(1000, resource.BinarySI),
						},
					},
				},
			},
		},
	}
}

// makeNodeWithLabels creates a corev1.Node with the given name and labels.
func makeNodeWithLabels(name string, labels map[string]string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: labels,
		},
	}
}

// makeNodeUsage creates a NodeUsage with one healthy GPU device that has
// count total shares and used shares already consumed.
func makeNodeUsage(name string, labels map[string]string, count, used int64) *NodeUsage {
	node := makeNodeWithLabels(name, labels)
	return &NodeUsage{
		Node:     node,
		NodeInfo: &device.NodeInfo{ID: name, Node: node},
		Devices: policy.DeviceUsageList{
			DeviceLists: []*policy.DeviceListsScore{
				{Device: &device.DeviceUsage{
					ID:           name + "-gpu0",
					Type:         nvidia.NvidiaGPUDevice,
					DeviceVendor: nvidia.NvidiaGPUDevice,
					Count:        count,
					Used:         used,
					Totalmem:     8000,
					Health:       true,
				}},
			},
		},
	}
}

func makeNodeUsageWithPhysicalCount(name string, labels map[string]string, physicalCount int, virtualCount, used int64) *NodeUsage {
	devices := make([]*device.DeviceUsage, physicalCount)
	for i := range devices {
		devices[i] = &device.DeviceUsage{
			ID:           fmt.Sprintf("%s-gpu%d", name, i),
			Type:         nvidia.NvidiaGPUDevice,
			DeviceVendor: nvidia.NvidiaGPUDevice,
			Count:        virtualCount,
			Used:         used,
			Totalmem:     8000,
			Totalcore:    100,
			Health:       true,
		}
	}
	return makeNodeUsageMultiDevices(name, labels, devices)
}

// makeNodeUsageMultiDevices creates a NodeUsage with multiple healthy GPU devices.
func makeNodeUsageMultiDevices(name string, labels map[string]string, devices []*device.DeviceUsage) *NodeUsage {
	list := make([]*policy.DeviceListsScore, 0, len(devices))
	for _, d := range devices {
		list = append(list, &policy.DeviceListsScore{Device: d})
	}
	node := makeNodeWithLabels(name, labels)
	return &NodeUsage{
		Node:     node,
		NodeInfo: &device.NodeInfo{ID: name, Node: node},
		Devices: policy.DeviceUsageList{
			DeviceLists: list,
		},
	}
}

// makeGPUDeviceInfo creates a healthy nvidia DeviceInfo with count shares.
func makeGPUDeviceInfo(id string, index uint, count int64) device.DeviceInfo {
	return device.DeviceInfo{
		ID:           id,
		Index:        index,
		Count:        count,
		Devmem:       8000,
		Devcore:      100,
		Mode:         "hami",
		Type:         nvidia.NvidiaGPUDevice,
		Health:       true,
		DeviceVendor: nvidia.NvidiaGPUDevice,
	}
}

// newSuperpodTestScheduler builds a Scheduler wired with a real nodeManager
// and podManager, mirroring the production initialization path, so
// getNodesUsage/collectSuperpodCapacities run against a genuine node
// snapshot instead of degrading on a nil manager.
func newSuperpodTestScheduler() *Scheduler {
	return &Scheduler{
		nodeManager: newNodeManager(),
		podManager:  device.NewPodManager(),
		podLister:   listerscorev1.NewPodLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})),
	}
}

// registerSuperpodNode adds a node with the requested number of physical GPUs,
// each advertising virtualCount allocatable shares.
func (s *Scheduler) registerSuperpodNode(name string, labels map[string]string, physicalCount int, virtualCount int64) {
	devices := make([]device.DeviceInfo, physicalCount)
	for i := range devices {
		devices[i] = makeGPUDeviceInfo(fmt.Sprintf("%s-gpu%d", name, i), uint(i), virtualCount)
	}
	s.addNode(name, &device.NodeInfo{
		ID:   name,
		Node: makeNodeWithLabels(name, labels),
		Devices: map[string][]device.DeviceInfo{
			nvidia.NvidiaGPUDevice: devices,
		},
	})
}

func newTestPodLister(t *testing.T, pods ...*corev1.Pod) listerscorev1.PodLister {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, pod := range pods {
		assert.NilError(t, indexer.Add(pod))
	}
	return listerscorev1.NewPodLister(indexer)
}

// ---------------------------------------------------------------------------
// superpodContext.TaskAnchored
// ---------------------------------------------------------------------------

func TestSuperpodContext_TaskAnchored(t *testing.T) {
	t.Run("default context is not anchored", func(t *testing.T) {
		ctx := &superpodContext{}
		assert.Equal(t, false, ctx.TaskAnchored)
	})

	t.Run("empty superpods not anchored", func(t *testing.T) {
		ctx := &superpodContext{
			Superpods: map[string]struct{}{},
		}
		assert.Equal(t, false, ctx.TaskAnchored)
	})

	t.Run("explicitly anchored is true", func(t *testing.T) {
		ctx := &superpodContext{
			TaskAnchored: true,
			Superpods:    map[string]struct{}{"sp-1": {}},
		}
		assert.Equal(t, true, ctx.TaskAnchored)
	})

	t.Run("anchored with empty preferred racks still true", func(t *testing.T) {
		ctx := &superpodContext{
			TaskAnchored:   true,
			Superpods:      map[string]struct{}{"sp-1": {}},
			PreferredRacks: map[string]struct{}{},
		}
		assert.Equal(t, true, ctx.TaskAnchored)
	})
}

func TestPrepareSuperpodContext(t *testing.T) {
	task := makeGPUPod("task", "default", "", 1)
	task.Labels[util.TaskIDLabel] = "task-1"
	s := &Scheduler{
		podLister: newTestPodLister(t, task),
		nodeLister: newTestNodeLister(t,
			makeNodeWithLabels("sp-node-1", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"}),
			makeNodeWithLabels("sp-node-2", map[string]string{util.SuperPodIDLabel: "sp-2", util.RackIDLabel: "rack-B"}),
			makeNodeWithLabels("plain-node", nil),
		),
	}

	t.Run("inactive policy skips context", func(t *testing.T) {
		assert.Assert(t, s.prepareSuperpodContext(task, util.NodeSchedulerPolicyBinpack.String()) == nil)
	})

	t.Run("missing task id skips context", func(t *testing.T) {
		pod := makeGPUPod("task", "default", "", 1)
		assert.Assert(t, s.prepareSuperpodContext(pod, util.NodeSchedulerPolicySuperpod.String()) == nil)
	})

	t.Run("collects anchored superpods and racks from active task pods", func(t *testing.T) {
		other := makeGPUPod("other", "default", "", 1)
		other.Labels[util.TaskIDLabel] = "task-1"
		other.Spec.NodeName = "sp-node-2"

		annotated := makeGPUPod("annotated", "default", "", 1)
		annotated.Labels[util.TaskIDLabel] = "task-1"
		annotated.Spec.NodeName = "plain-node"
		annotated.Annotations = map[string]string{util.AssignedNodeAnnotations: "sp-node-1"}

		self := makeGPUPod("self", "default", "", 1)
		self.Labels[util.TaskIDLabel] = "task-1"
		self.UID = task.UID
		self.Spec.NodeName = "sp-node-2"

		pending := makeGPUPod("pending", "default", "", 1)
		pending.Labels[util.TaskIDLabel] = "task-1"

		missingNode := makeGPUPod("missing-node", "default", "", 1)
		missingNode.Labels[util.TaskIDLabel] = "task-1"
		missingNode.Spec.NodeName = "deleted-node"

		terminating := makeGPUPod("terminating", "default", "", 1)
		terminating.Labels[util.TaskIDLabel] = "task-1"
		terminating.Spec.NodeName = "sp-node-2"
		now := metav1.Now()
		terminating.DeletionTimestamp = &now

		plain := makeGPUPod("plain", "default", "", 1)
		plain.Labels[util.TaskIDLabel] = "task-1"
		plain.Spec.NodeName = "plain-node"

		s.podLister = newTestPodLister(t, task, other, annotated, self, pending, missingNode, terminating, plain)
		ctx := s.prepareSuperpodContext(task, util.NodeSchedulerPolicySuperpod.String())

		assert.Assert(t, ctx != nil)
		assert.Equal(t, "task-1", ctx.TaskID)
		assert.Assert(t, ctx.TaskAnchored)
		assert.DeepEqual(t, ctx.Superpods, map[string]struct{}{"sp-1": {}, "sp-2": {}})
		assert.DeepEqual(t, ctx.PreferredRacks, map[string]struct{}{"rack-A": {}, "rack-B": {}})
	})

	t.Run("ignores succeeded and failed task pods when finding anchors", func(t *testing.T) {
		for _, phase := range []corev1.PodPhase{corev1.PodSucceeded, corev1.PodFailed} {
			t.Run(string(phase), func(t *testing.T) {
				finished := makeGPUPod("finished", "default", "", 1)
				finished.Labels[util.TaskIDLabel] = "task-1"
				finished.Spec.NodeName = "sp-node-2"
				finished.Status.Phase = phase
				s.podLister = newTestPodLister(t, task, finished)

				ctx := s.prepareSuperpodContext(task, util.NodeSchedulerPolicySuperpod.String())

				assert.Assert(t, ctx != nil)
				assert.Assert(t, !ctx.TaskAnchored)
				assert.Equal(t, 0, len(ctx.Superpods))
				assert.Equal(t, 0, len(ctx.PreferredRacks))
			})
		}
	})

	t.Run("prefers PodManager reservation before informer assignment", func(t *testing.T) {
		sibling := makeGPUPod("sibling", "default", "", 1)
		sibling.Labels[util.TaskIDLabel] = "task-1"
		s.podLister = newTestPodLister(t, task, sibling)
		s.podManager = device.NewPodManager()
		assert.Assert(t, s.podManager.AddPod(sibling, "sp-node-2", nil))

		ctx := s.prepareSuperpodContext(task, util.NodeSchedulerPolicySuperpod.String())

		assert.Assert(t, ctx != nil)
		assert.Assert(t, ctx.TaskAnchored)
		assert.DeepEqual(t, ctx.Superpods, map[string]struct{}{"sp-2": {}})
		assert.DeepEqual(t, ctx.PreferredRacks, map[string]struct{}{"rack-B": {}})
	})
}

// ---------------------------------------------------------------------------
// countFittingPods
// ---------------------------------------------------------------------------

func TestCountFittingPods(t *testing.T) {
	resetSuperpodTestDevices(t)

	count := func(t *testing.T, node *NodeUsage, pod *corev1.Pod) int64 {
		t.Helper()
		requests, err := device.Resourcereqs(pod)
		assert.NilError(t, err)
		got := (&Scheduler{}).countFittingPods(node, pod, requests, math.MaxInt64)
		return got
	}

	t.Run("counts complete pod fits constrained by core and memory", func(t *testing.T) {
		node := makeNodeUsageWithPhysicalCount("n1", nil, 1, 10, 0)
		pod := makeGPUPod("pod", "default", "task-1", 1)

		assert.Equal(t, int64(3), count(t, node, pod))
		assert.Equal(t, int64(0), node.Devices.DeviceLists[0].Device.Used)
	})

	t.Run("unhealthy devices do not contribute superpod capacity", func(t *testing.T) {
		node := makeNodeUsageWithPhysicalCount("n1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 2, 10, 0)
		node.Devices.DeviceLists[1].Device.Health = false
		pod := makeGPUPod("pod", "default", "task-1", 1)
		capacity := count(t, node, pod)
		nodes := map[string]*NodeUsage{"n1": node}
		failed := map[string]string{}
		ctx := &superpodContext{totalPods: 4, superpodCapacities: map[string]int64{"sp-1": capacity}}
		(&Scheduler{}).rejectNodesBySuperpod(ctx, pod, &nodes, failed)
		assert.Equal(t, capacity, int64(3))
		assert.Equal(t, singleNodeReason(common.SuperpodInsufficientCapacity), failed["n1"])
	})

	t.Run("rejects aggregate shares that cannot satisfy one complete pod", func(t *testing.T) {
		node := makeNodeUsageWithPhysicalCount("n1", nil, 1, 10, 0)
		pod := makeGPUPod("pod", "default", "task-1", 2)

		assert.Equal(t, int64(0), count(t, node, pod))
	})

	t.Run("counts multi-device pod allocations", func(t *testing.T) {
		node := makeNodeUsageWithPhysicalCount("n1", nil, 3, 1, 0)
		pod := makeGPUPod("pod", "default", "task-1", 2)

		assert.Equal(t, int64(1), count(t, node, pod))
	})

	t.Run("does not reuse a GPU twice for each multi-GPU pod", func(t *testing.T) {
		node := makeNodeUsageWithPhysicalCount("n1", nil, 1, 3, 0)
		node.Devices.DeviceLists = append(node.Devices.DeviceLists, &policy.DeviceListsScore{
			Device: &device.DeviceUsage{
				ID:           "n1-gpu1",
				Type:         nvidia.NvidiaGPUDevice,
				DeviceVendor: nvidia.NvidiaGPUDevice,
				Count:        1,
				Totalmem:     8000,
				Totalcore:    100,
				Health:       true,
			},
		})
		pod := makeGPUPod("pod", "default", "task-1", 2)

		assert.Equal(t, int64(1), count(t, node, pod))
	})

	t.Run("does not count devices from unrequested vendors", func(t *testing.T) {
		node := makeNodeUsageWithPhysicalCount("n1", nil, 1, 10, 0)
		node.Devices.DeviceLists = append(node.Devices.DeviceLists, &policy.DeviceListsScore{
			Device: &device.DeviceUsage{
				ID:           "n1-unrequested",
				Type:         nvidia.NvidiaGPUDevice + " compatible model",
				DeviceVendor: "unrequested-vendor",
				Count:        100,
				Totalmem:     8000,
				Totalcore:    100,
				Health:       true,
			},
		})
		pod := makeGPUPod("pod", "default", "task-1", 1)

		assert.Equal(t, int64(3), count(t, node, pod))
	})

	t.Run("percentage memory fits at the same MB boundary as NVIDIA Fit", func(t *testing.T) {
		node := makeNodeUsageWithPhysicalCount("n1", nil, 1, 10, 1)
		gpu := node.Devices.DeviceLists[0].Device
		gpu.Totalmem = 8192
		gpu.Usedmem = 8192 - 2703 // 33% of 8192 MB is charged as 2703 MB.
		pod := makeGPUPod("pod", "superpod-percent-rounding", "", 1)
		limits := pod.Spec.Containers[0].Resources.Limits
		delete(limits, "hami.io/gpumem")
		limits["hami.io/gpumem-percentage"] = resource.MustParse("33")

		requests, err := device.Resourcereqs(pod)
		assert.NilError(t, err)
		backend := device.GetDevices()[nvidia.NvidiaGPUDevice]
		fit, _, reason := backend.Fit([]*device.DeviceUsage{gpu}, requests[0][nvidia.NvidiaGPUDevice], pod, node.NodeInfo, nil)
		assert.Assert(t, fit, "%s", reason)
		assert.Equal(t, int64(1), count(t, node, pod))

		gpu.Usedmem++
		assert.Equal(t, int64(0), count(t, node, pod))
	})

	t.Run("caps device capacity by host resource limit", func(t *testing.T) {
		node := makeNodeUsageWithPhysicalCount("n1", nil, 1, 10, 0)
		pod := makeGPUPod("pod", "default", "task-1", 1)
		requests, err := device.Resourcereqs(pod)
		assert.NilError(t, err)

		got := (&Scheduler{}).countFittingPods(node, pod, requests, 2)

		assert.Equal(t, int64(2), got)
	})

	t.Run("pod without device requests has no finite capacity", func(t *testing.T) {
		node := makeNodeUsageWithPhysicalCount("n1", nil, 1, 10, 0)
		pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "cpu"}}}}

		assert.Equal(t, int64(0), count(t, node, pod))
	})

	t.Run("cgroup time-slicing ignores gpucores when estimating capacity", func(t *testing.T) {
		node := makeNodeUsageMultiDevices("n1", nil, []*device.DeviceUsage{
			{
				ID: "n1-gpu0", Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice,
				Count: 10, Totalmem: 8192, Totalcore: 100, Health: true, Mode: nvidia.CgroupMode,
				CustomInfo: map[string]any{nvidia.CgroupComputeModeKey: nvidia.CgroupComputeTimeSlicing},
			},
		})
		pod := makeGPUPod("pod", "default", "task-1", 1)
		limits := pod.Spec.Containers[0].Resources.Limits
		limits["hami.io/gpumem"] = resource.MustParse("1024")
		limits["hami.io/gpucores"] = resource.MustParse("100")

		assert.Equal(t, int64(8), count(t, node, pod))
	})

	t.Run("cgroup mps-v3 still counts gpucores when estimating capacity", func(t *testing.T) {
		node := makeNodeUsageMultiDevices("n1", nil, []*device.DeviceUsage{
			{
				ID: "n1-gpu0", Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice,
				Count: 10, Totalmem: 8192, Totalcore: 100, Health: true, Mode: nvidia.CgroupMode,
				CustomInfo: map[string]any{nvidia.CgroupComputeModeKey: nvidia.CgroupComputeMPSV3},
			},
		})
		pod := makeGPUPod("pod", "default", "task-1", 1)
		limits := pod.Spec.Containers[0].Resources.Limits
		limits["hami.io/gpumem"] = resource.MustParse("1024")
		limits["hami.io/gpucores"] = resource.MustParse("100")

		assert.Equal(t, int64(1), count(t, node, pod))
	})

	t.Run("cgroup multi-GPU pods only count equal memory cards", func(t *testing.T) {
		node := makeNodeUsageMultiDevices("n1", nil, []*device.DeviceUsage{
			{ID: "n1-gpu0", Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice, Count: 1, Totalmem: 24 * 1024, Totalcore: 100, Health: true, Mode: nvidia.CgroupMode},
			{ID: "n1-gpu1", Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice, Count: 1, Totalmem: 48 * 1024, Totalcore: 100, Health: true, Mode: nvidia.CgroupMode},
		})
		pod := makeGPUPod("pod", "default", "task-1", 2)
		limits := pod.Spec.Containers[0].Resources.Limits
		delete(limits, "hami.io/gpumem")
		limits["hami.io/gpumem-percentage"] = resource.MustParse("50")

		assert.Equal(t, int64(0), count(t, node, pod))

		node.Devices.DeviceLists[1].Device.Totalmem = 24 * 1024
		assert.Equal(t, int64(1), count(t, node, pod))
	})
}

func TestFilterSuperpodEphemeralStorage(t *testing.T) {
	resetSuperpodTestDevices(t)
	pod := makeGPUPod("worker", "default", "task", 1)
	pod.Labels[util.TaskIDLabel] = "task"
	pod.Labels[util.SuperpodTotalRequestLabel] = "2"
	pod.Annotations = map[string]string{util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicySuperpod.String()}
	node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp"})
	node.Status.Allocatable = corev1.ResourceList{"hami.io/gpu": resource.MustParse("20")}
	resident := makeGPUPod("resident", "default", "", 1)
	// The resident leaves 7Gi. Each worker peaks at 1Gi sidecar + 2Gi setup + 1Gi overhead.
	storage := func(q string) corev1.ResourceList {
		return corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse(q)}
	}
	node.Status.Allocatable[corev1.ResourceEphemeralStorage] = resource.MustParse("10Gi")
	resident.Spec.Containers[0].Resources.Requests = storage("3Gi")
	pod.Spec.Containers[0].Resources.Requests = storage("1Gi")
	pod.Spec.Overhead = storage("1Gi")
	always := corev1.ContainerRestartPolicyAlways
	pod.Spec.InitContainers = []corev1.Container{
		{Name: "sidecar", Image: "busybox", RestartPolicy: &always, Resources: corev1.ResourceRequirements{Requests: storage("1Gi")}},
		{Name: "setup", Image: "busybox", Resources: corev1.ResourceRequirements{Requests: storage("2Gi")}},
	}

	s := schedulerWithPods(t, pod, resident)
	t.Cleanup(s.Stop)
	previous := client.KubeClient
	client.KubeClient = s.kubeClient
	t.Cleanup(func() { client.KubeClient = previous })
	s.superpodInformersSynced = true
	s.nodeLister = newTestNodeLister(t, node)
	s.addNode(node.Name, &device.NodeInfo{
		ID: node.Name, Node: node,
		Devices: map[string][]device.DeviceInfo{
			nvidia.NvidiaGPUDevice: {makeGPUDeviceInfo("gpu0", 0, 10), makeGPUDeviceInfo("gpu1", 1, 10)},
		},
	})
	names := []string{node.Name}
	first, err := s.Filter(extenderv1.ExtenderArgs{Pod: resident, NodeNames: &names})
	assert.NilError(t, err)
	reservation, ok := s.podManager.GetPod(resident)
	assert.Assert(t, ok, "resident was not reserved: %v", first.FailedNodes)
	assert.Equal(t, reservation.NodeID, node.Name)

	result, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &names})
	assert.NilError(t, err)
	assert.Equal(t, singleNodeReason(common.SuperpodInsufficientCapacity), result.FailedNodes[node.Name])
	assert.Assert(t, result.NodeNames == nil || len(*result.NodeNames) == 0)
	_, reserved := s.podManager.GetPod(pod)
	assert.Assert(t, !reserved, "rejected worker retained a reservation")
}

func TestFilterSuperpodPodLimit(t *testing.T) {
	resetSuperpodTestDevices(t)
	pod := makeGPUPod("worker", "default", "task", 1)
	pod.Labels[util.TaskIDLabel] = "task"
	pod.Labels[util.SuperpodTotalRequestLabel] = "2"
	pod.Annotations = map[string]string{util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicySuperpod.String()}
	node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp"})
	node.Status.Allocatable = corev1.ResourceList{"hami.io/gpu": resource.MustParse("20")}
	resident := makeGPUPod("resident", "default", "", 1)
	node.Status.Allocatable[corev1.ResourcePods] = resource.MustParse("2")

	s := schedulerWithPods(t, pod, resident)
	t.Cleanup(s.Stop)
	previous := client.KubeClient
	client.KubeClient = s.kubeClient
	t.Cleanup(func() { client.KubeClient = previous })
	s.superpodInformersSynced = true
	s.nodeLister = newTestNodeLister(t, node)
	s.addNode(node.Name, &device.NodeInfo{
		ID: node.Name, Node: node,
		Devices: map[string][]device.DeviceInfo{
			nvidia.NvidiaGPUDevice: {makeGPUDeviceInfo("gpu0", 0, 10), makeGPUDeviceInfo("gpu1", 1, 10)},
		},
	})
	names := []string{node.Name}
	first, err := s.Filter(extenderv1.ExtenderArgs{Pod: resident, NodeNames: &names})
	assert.NilError(t, err)
	reservation, ok := s.podManager.GetPod(resident)
	assert.Assert(t, ok, "resident was not reserved: %v", first.FailedNodes)
	assert.Equal(t, reservation.NodeID, node.Name)

	recorder := record.NewFakeRecorder(10)
	s.eventRecorder = recorder
	result, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &names})
	assert.NilError(t, err)
	assert.Equal(t, singleNodeReason(common.SuperpodInsufficientCapacity), result.FailedNodes[node.Name])
	assert.Assert(t, result.NodeNames == nil || len(*result.NodeNames) == 0)
	_, reserved := s.podManager.GetPod(pod)
	assert.Assert(t, !reserved, "rejected worker retained a reservation")
	// The pod's event names the superpod reason and the node it rejected.
	want := fmt.Sprintf("1 nodes %s(%s)", common.SuperpodInsufficientCapacity, node.Name)
	found := false
	for len(recorder.Events) > 0 {
		found = strings.Contains(<-recorder.Events, want) || found
	}
	assert.Assert(t, found, "no FilteringFailed event with %q", want)
}

func TestSuperpodRetainsInitReservation(t *testing.T) {
	resetSuperpodTestDevices(t)
	for _, tc := range []struct {
		name, total string
		wantFree    int64
	}{
		{"sole running replica", "1", 1},
		{"pending sibling", "2", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			running := makeGPUPod("running", "default", "a", 1)
			running.Labels[util.TaskIDLabel] = "a"
			running.Labels[util.SuperpodTotalRequestLabel] = tc.total
			running.Annotations = map[string]string{util.SuperpodAdmittedTotalAnnotation: tc.total}
			running.Spec.InitContainers = running.Spec.Containers
			running.Spec.Containers = []corev1.Container{{Name: "app", Image: "busybox"}}
			pods := []*corev1.Pod{running}
			if tc.total == "2" {
				pending := running.DeepCopy()
				pending.Name, pending.UID = "pending", "pending-uid"
				pending.Status.Phase = corev1.PodPending
				pods = append(pods, pending)
			}
			running.Spec.NodeName = "n"
			running.Status.Phase = corev1.PodRunning
			running.Status.InitContainerStatuses = []corev1.ContainerStatus{{
				Name: "worker", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
			}}
			s := schedulerWithPods(t, pods...)
			t.Cleanup(s.Stop)
			node := makeNodeWithLabels("n", map[string]string{util.SuperPodIDLabel: "sp"})
			node.Status.Allocatable = corev1.ResourceList{corev1.ResourcePods: resource.MustParse("2"), "hami.io/gpu": resource.MustParse("10")}
			s.nodeLister = newTestNodeLister(t, node)
			s.addNode("n", &device.NodeInfo{ID: "n", Node: node, Devices: map[string][]device.DeviceInfo{
				nvidia.NvidiaGPUDevice: {makeGPUDeviceInfo("gpu0", 0, 10)},
			}})
			raw := device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "gpu0", Usedmem: 1000, Usedcores: 30}}, nil}}
			s.podManager.AddPod(running, "n", device.CollapseInitContainerUsage(running, raw))

			incoming := makeGPUPod("incoming", "default", "b", 1)
			incoming.Labels[util.TaskIDLabel] = "b"
			spids := map[string]struct{}{"sp": {}}
			capacity, err := s.collectSuperpodCapacities(spids, incoming)
			assert.NilError(t, err)
			assert.Equal(t, tc.wantFree, capacity["sp"])

			// A zero capacity alone could hide an extra reservation after clamping.
			_, overall, _, err := s.getNodesUsage(nil, nil)
			assert.NilError(t, err)
			reserved, err := s.collectAnchoredTaskReservations(spids, *overall, incoming)
			assert.NilError(t, err)
			assert.Equal(t, 1-tc.wantFree, reserved["sp"])
		})
	}
}

func TestFilterSuperpodSidecarShares(t *testing.T) {
	resetSuperpodTestDevices(t)
	pod := makeGPUPod("worker", "default", "task", 1)
	pod.Labels[util.TaskIDLabel] = "task"
	pod.Labels[util.SuperpodTotalRequestLabel] = "4"
	pod.Annotations = map[string]string{util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicySuperpod.String()}
	node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp"})
	node.Status.Allocatable = corev1.ResourceList{"hami.io/gpu": resource.MustParse("20")}
	always := corev1.ContainerRestartPolicyAlways
	sidecar := *pod.Spec.Containers[0].DeepCopy()
	sidecar.Name = "inference"
	sidecar.RestartPolicy = &always
	pod.Spec.InitContainers = []corev1.Container{sidecar}
	replica := pod.DeepCopy()
	replica.Name, replica.UID = "worker-2", "worker-2-uid"

	s := schedulerWithPods(t, pod, replica)
	t.Cleanup(s.Stop)
	previous := client.KubeClient
	client.KubeClient = s.kubeClient
	t.Cleanup(func() { client.KubeClient = previous })
	s.superpodInformersSynced = true
	s.nodeLister = newTestNodeLister(t, node)
	s.addNode(node.Name, &device.NodeInfo{
		ID: node.Name, Node: node,
		Devices: map[string][]device.DeviceInfo{
			nvidia.NvidiaGPUDevice: {makeGPUDeviceInfo("gpu0", 0, 10), makeGPUDeviceInfo("gpu1", 1, 10)},
		},
	})
	names := []string{node.Name}
	for _, worker := range []*corev1.Pod{pod, replica} {
		result, err := s.Filter(extenderv1.ExtenderArgs{Pod: worker, NodeNames: &names})
		assert.NilError(t, err)
		assert.Assert(t, result.NodeNames != nil, "worker rejected: %v", result.FailedNodes)
		assert.DeepEqual(t, *result.NodeNames, names)
		reservation, ok := s.podManager.GetPod(worker)
		assert.Assert(t, ok, "missing reservation for %s", worker.Name)
		assert.Equal(t, reservation.NodeID, node.Name)
	}
}

func TestSuperpodSidecarOverlapsLaterInit(t *testing.T) {
	resetSuperpodTestDevices(t)
	pod := makeGPUPod("worker", "default", "task", 1)
	always := corev1.ContainerRestartPolicyAlways
	sidecar := *pod.Spec.Containers[0].DeepCopy()
	sidecar.Name = "inference"
	sidecar.RestartPolicy = &always
	pod.Spec.InitContainers = []corev1.Container{sidecar}
	init := makeGPUPod("setup", "default", "task", 2).Spec.Containers[0]
	init.Name = "setup"
	pod.Spec.InitContainers = append(pod.Spec.InitContainers, init)
	assertSingleSuperpodPodRequest(t, pod, 3)
}

func TestHostResourceFitLimits(t *testing.T) {
	current := makeGPUPod("current", "default", "task-1", 1)
	current.Spec.Containers[0].Resources.Requests = corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("1"),
		corev1.ResourceMemory: resource.MustParse("2Gi"),
	}
	existing := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "existing", Namespace: "default"},
		Spec: corev1.PodSpec{
			NodeName: "n1",
			Containers: []corev1.Container{{
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
				}},
			}},
		},
	}
	node := makeNodeWithLabels("n1", nil)
	node.Status.Allocatable = corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("4"),
		corev1.ResourceMemory: resource.MustParse("8Gi"),
	}
	s := &Scheduler{podLister: newTestPodLister(t, existing)}

	limits, err := s.hostResourceFitLimits(current, map[string]*NodeUsage{
		"n1": {Node: node},
	})

	assert.NilError(t, err)
	assert.Equal(t, int64(3), limits["n1"])
}

// n1 lists the resource and n2 does not. The cached nodes list nothing yet.
func TestHostResourceFitLimitsOtherResources(t *testing.T) {
	resetSuperpodTestDevices(t)
	for _, tc := range []struct {
		name     string
		resource corev1.ResourceName
		capacity string
		n1, n2   int64
	}{
		{"hugepages", "hugepages-2Mi", "3", 2, 0},
		{"hugepages no node has", "hugepages-1Gi", "", 0, 0},
		{"extended resource", "rdma/hca", "3", 2, 0},
		{"extended resource in the domain of a backend", "hami.io/hca", "3", 2, 0},
		{"extended resource no node lists", "example.com/priority", "", math.MaxInt64, math.MaxInt64},
		{"backend resource", "hami.io/gpucores", "3", math.MaxInt64, math.MaxInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			one := corev1.ResourceList{tc.resource: resource.MustParse("1")}
			current, resident := makeGPUPod("new", "default", "task-1", 1), makeGPUPod("resident", "default", "", 1)
			current.Spec.Containers[0].Resources.Requests, resident.Spec.Containers[0].Resources.Requests = one, one
			resident.Spec.NodeName = "n1"
			live := makeNodeWithLabels("n1", nil)
			if tc.capacity != "" {
				live.Status.Allocatable = corev1.ResourceList{tc.resource: resource.MustParse(tc.capacity)}
			}
			s := &Scheduler{podLister: newTestPodLister(t, resident), nodeLister: newTestNodeLister(t, live)}
			limits, err := s.hostResourceFitLimits(current, map[string]*NodeUsage{
				"n1": {Node: makeNodeWithLabels("n1", nil)}, "n2": {Node: makeNodeWithLabels("n2", nil)},
			})
			assert.NilError(t, err)
			assert.DeepEqual(t, limits, map[string]int64{"n1": tc.n1, "n2": tc.n2})
		})
	}
}

func TestHostResourceFitLimitsPendingDownsize(t *testing.T) {
	current := makeGPUPod("new", "default", "task-1", 1)
	current.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}
	existing := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "running", Namespace: "default"},
		Spec: corev1.PodSpec{NodeName: "n1", Containers: []corev1.Container{{
			Name: "worker", Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			},
		}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{
			Name: "worker", AllocatedResources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3")},
		}}},
	}
	node := makeNodeWithLabels("n1", nil)
	node.Status.Allocatable = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}
	s := &Scheduler{podLister: newTestPodLister(t, existing)}
	limits, err := s.hostResourceFitLimits(current, map[string]*NodeUsage{"n1": {Node: node}})
	assert.NilError(t, err)
	assert.Equal(t, int64(1), limits["n1"])
}

func TestHostResourceFitLimitsPodLevelResize(t *testing.T) {
	cpu := func(value string) corev1.ResourceList {
		return corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(value)}
	}
	current := makeGPUPod("new", "default", "task-1", 1)
	current.Spec.Containers[0].Resources.Requests = cpu("1")
	node := makeNodeWithLabels("n1", nil)
	node.Status.Allocatable = cpu("4")

	for _, tc := range []struct {
		name       string
		request    string
		overhead   corev1.ResourceList
		allocated  string
		infeasible bool
		wantSlots  int64
	}{
		{name: "pending downsize", request: "1", allocated: "3", wantSlots: 1},
		{name: "allocation includes overhead", request: "1", overhead: cpu("1"), allocated: "2", wantSlots: 2},
		{name: "downsize with overhead", request: "1", overhead: cpu("1"), allocated: "3", wantSlots: 1},
		{name: "upscale with overhead", request: "3", overhead: cpu("1"), allocated: "2", wantSlots: 0},
		{name: "infeasible upscale", request: "3", overhead: cpu("1"), allocated: "2", infeasible: true, wantSlots: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			existing := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "running", Namespace: "default"},
				Spec: corev1.PodSpec{
					NodeName:   "n1",
					Containers: []corev1.Container{{Name: "worker"}},
					Resources:  &corev1.ResourceRequirements{Requests: cpu(tc.request)},
					Overhead:   tc.overhead,
				},
				Status: corev1.PodStatus{
					Phase:              corev1.PodRunning,
					AllocatedResources: cpu(tc.allocated),
					Resources:          &corev1.ResourceRequirements{Requests: cpu(tc.allocated)},
				},
			}
			if tc.infeasible {
				existing.Status.Conditions = []corev1.PodCondition{{
					Type: corev1.PodResizePending, Status: corev1.ConditionTrue, Reason: corev1.PodReasonInfeasible,
				}}
			}
			s := &Scheduler{podLister: newTestPodLister(t, existing)}
			limits, err := s.hostResourceFitLimits(current, map[string]*NodeUsage{"n1": {Node: node}})
			assert.NilError(t, err)
			assert.DeepEqual(t, limits, map[string]int64{"n1": tc.wantSlots})
		})
	}
}

func TestHostResourceFitLimitsPodLifecycle(t *testing.T) {
	now := metav1.Now()
	for _, tc := range []struct {
		name        string
		phase       corev1.PodPhase
		terminating bool
		bound       bool
		cached      bool
		cacheOnly   bool
		memoryOnly  bool
		want        int64
		wantSlots   int64
	}{
		{name: "bound running", phase: corev1.PodRunning, bound: true, want: 2, wantSlots: 1},
		{name: "bound terminating", phase: corev1.PodRunning, terminating: true, bound: true, want: 2, wantSlots: 1},
		{name: "bound terminating memory", phase: corev1.PodRunning, terminating: true, bound: true, memoryOnly: true, want: 2, wantSlots: 1},
		{name: "bound terminating in both caches", phase: corev1.PodRunning, terminating: true, bound: true, cached: true, want: 2, wantSlots: 1},
		{name: "bound terminating cache only", phase: corev1.PodRunning, terminating: true, bound: true, cached: true, cacheOnly: true, want: 2, wantSlots: 1},
		{name: "unbound active reservation", phase: corev1.PodPending, cached: true, want: 2, wantSlots: 1},
		{name: "unbound terminating reservation", phase: corev1.PodPending, terminating: true, cached: true, want: 4, wantSlots: 2},
		{name: "terminal pod", phase: corev1.PodSucceeded, bound: true, cached: true, want: 4, wantSlots: 2},
		{name: "failed pod", phase: corev1.PodFailed, bound: true, cached: true, want: 4, wantSlots: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "new", Namespace: "default"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi")}}}}}}
			existing := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "existing", Namespace: "default", UID: "existing"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("2Gi")}}}}}, Status: corev1.PodStatus{Phase: tc.phase}}
			if tc.memoryOnly {
				existing.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("0")
			}
			if tc.terminating {
				existing.DeletionTimestamp = &now
			}
			if tc.bound {
				existing.Spec.NodeName = "n1"
			}
			node := makeNodeWithLabels("n1", nil)
			node.Status.Allocatable = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("4Gi")}
			s := &Scheduler{podLister: newTestPodLister(t), podManager: device.NewPodManager()}
			if !tc.cacheOnly {
				s.podLister = newTestPodLister(t, existing)
			}
			if tc.cached {
				s.podManager.AddPod(existing, "n1", nil)
			}
			limits, err := s.hostResourceFitLimits(current, map[string]*NodeUsage{"n1": {Node: node}})
			assert.NilError(t, err)
			assert.Equal(t, tc.want, limits["n1"])

			node.Status.Allocatable = corev1.ResourceList{corev1.ResourcePods: resource.MustParse("2")}
			limits, err = s.hostResourceFitLimits(current, map[string]*NodeUsage{"n1": {Node: node}})
			assert.NilError(t, err)
			assert.Equal(t, tc.wantSlots, limits["n1"])
		})
	}
}

// ---------------------------------------------------------------------------
// singleSuperpodPodRequest
// ---------------------------------------------------------------------------

func assertSingleSuperpodPodRequest(t *testing.T, pod *corev1.Pod, expected int64) {
	t.Helper()
	got, err := singleSuperpodPodRequest(pod)
	assert.NilError(t, err)
	assert.Equal(t, expected, got)
}

func TestSingleSuperpodPodRequest(t *testing.T) {
	resetSuperpodTestDevices(t)

	t.Run("nil pod returns 0", func(t *testing.T) {
		assertSingleSuperpodPodRequest(t, nil, 0)
	})

	t.Run("pod with no containers returns 0", func(t *testing.T) {
		pod := &corev1.Pod{}
		assertSingleSuperpodPodRequest(t, pod, 0)
	})

	t.Run("single container requesting 1 GPU", func(t *testing.T) {
		pod := makeGPUPod("test-pod", "default", "task-1", 1)
		assertSingleSuperpodPodRequest(t, pod, 1)
	})

	t.Run("single container requesting 2 GPUs", func(t *testing.T) {
		pod := makeGPUPod("test-pod", "default", "task-1", 2)
		assertSingleSuperpodPodRequest(t, pod, 2)
	})

	t.Run("two app containers sum requests", func(t *testing.T) {
		pod := &corev1.Pod{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Limits: corev1.ResourceList{
								"hami.io/gpu": *resource.NewQuantity(1, resource.BinarySI),
							},
						},
					},
					{
						Resources: corev1.ResourceRequirements{
							Limits: corev1.ResourceList{
								"hami.io/gpu": *resource.NewQuantity(2, resource.BinarySI),
							},
						},
					},
				},
			},
		}
		assertSingleSuperpodPodRequest(t, pod, 3)
	})

	t.Run("init container max wins over app total", func(t *testing.T) {
		pod := &corev1.Pod{
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Limits: corev1.ResourceList{
								"hami.io/gpu": *resource.NewQuantity(4, resource.BinarySI),
							},
						},
					},
				},
				Containers: []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Limits: corev1.ResourceList{
								"hami.io/gpu": *resource.NewQuantity(1, resource.BinarySI),
							},
						},
					},
				},
			},
		}
		assertSingleSuperpodPodRequest(t, pod, 4)
	})

	t.Run("app total wins over init max", func(t *testing.T) {
		pod := &corev1.Pod{
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Limits: corev1.ResourceList{
								"hami.io/gpu": *resource.NewQuantity(1, resource.BinarySI),
							},
						},
					},
				},
				Containers: []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Limits: corev1.ResourceList{
								"hami.io/gpu": *resource.NewQuantity(2, resource.BinarySI),
							},
						},
					},
					{
						Resources: corev1.ResourceRequirements{
							Limits: corev1.ResourceList{
								"hami.io/gpu": *resource.NewQuantity(2, resource.BinarySI),
							},
						},
					},
				},
			},
		}
		assertSingleSuperpodPodRequest(t, pod, 4)
	})

	t.Run("invalid fractional GPU count returns an error", func(t *testing.T) {
		pod := makeGPUPod("test-pod", "default", "task-1", 1)
		pod.Spec.Containers[0].Resources.Limits["hami.io/gpu"] = resource.MustParse("1.5")
		_, err := singleSuperpodPodRequest(pod)
		assert.Assert(t, err != nil)
	})
}

// ---------------------------------------------------------------------------
// rejectNodesBySuperpod
// ---------------------------------------------------------------------------

func TestRejectNodesBySuperpod(t *testing.T) {
	task := makeGPUPod("task-pod", "default", "task-1", 1)
	ctx := &superpodContext{TaskID: "task-1"}

	t.Run("reads current superpod label when cached node is stale", func(t *testing.T) {
		nodes := map[string]*NodeUsage{
			"node-sp1": makeNodeUsage("node-sp1", nil, 10, 0),
		}
		failed := map[string]string{}
		ctx.Superpods = map[string]struct{}{"sp-1": {}}
		ctx.TaskAnchored = true
		s := &Scheduler{
			nodeLister: newTestNodeLister(t,
				makeNodeWithLabels("node-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}),
			),
		}

		rejected := s.rejectNodesBySuperpod(ctx, task, &nodes, failed)

		assert.Equal(t, 0, rejected)
		assert.Assert(t, nodes["node-sp1"] != nil)
	})

	t.Run("anchored rejects nodes without superpod label", func(t *testing.T) {
		nodes := map[string]*NodeUsage{
			"node-plain": makeNodeUsage("node-plain", map[string]string{}, 10, 0),
			"node-sp1":   makeNodeUsage("node-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 10, 0),
		}
		failed := map[string]string{}
		ctx.Superpods = map[string]struct{}{"sp-1": {}}
		ctx.TaskAnchored = true

		rejected := (&Scheduler{}).rejectNodesBySuperpod(ctx, task, &nodes, failed)

		assert.Equal(t, 1, rejected)
		assert.Equal(t, 1, len(nodes))
		assert.Assert(t, nodes["node-sp1"] != nil)
		assert.Equal(t, singleNodeReason(common.SuperpodNodeOutside), failed["node-plain"])
	})

	t.Run("anchored rejects nodes in different superpod", func(t *testing.T) {
		nodes := map[string]*NodeUsage{
			"node-sp1": makeNodeUsage("node-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 10, 0),
			"node-sp2": makeNodeUsage("node-sp2", map[string]string{util.SuperPodIDLabel: "sp-2"}, 10, 0),
		}
		failed := map[string]string{}
		ctx.Superpods = map[string]struct{}{"sp-1": {}}
		ctx.TaskAnchored = true

		rejected := (&Scheduler{}).rejectNodesBySuperpod(ctx, task, &nodes, failed)

		assert.Equal(t, 1, rejected)
		assert.Equal(t, 1, len(nodes))
		assert.Assert(t, nodes["node-sp1"] != nil)
		assert.Equal(t, singleNodeReason(common.SuperpodMismatch), failed["node-sp2"])
	})

	t.Run("anchored keeps nodes in task superpod", func(t *testing.T) {
		nodes := map[string]*NodeUsage{
			"node-sp1a": makeNodeUsage("node-sp1a", map[string]string{util.SuperPodIDLabel: "sp-1"}, 10, 0),
			"node-sp1b": makeNodeUsage("node-sp1b", map[string]string{util.SuperPodIDLabel: "sp-1"}, 10, 0),
		}
		failed := map[string]string{}
		ctx.Superpods = map[string]struct{}{"sp-1": {}}
		ctx.TaskAnchored = true

		rejected := (&Scheduler{}).rejectNodesBySuperpod(ctx, task, &nodes, failed)

		assert.Equal(t, 0, rejected)
		assert.Equal(t, 2, len(nodes))
	})

	t.Run("unanchored rejects superpod with insufficient capacity", func(t *testing.T) {
		nodes := map[string]*NodeUsage{
			"node-sp1": makeNodeUsage("node-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 10, 0),
			"node-sp2": makeNodeUsage("node-sp2", map[string]string{util.SuperPodIDLabel: "sp-2"}, 10, 0),
		}
		failed := map[string]string{}
		ctx.Superpods = map[string]struct{}{}
		ctx.TaskAnchored = false
		ctx.podRequest = 1
		ctx.totalPods = 10
		ctx.superpodCapacities = map[string]int64{"sp-1": 5, "sp-2": 20}

		rejected := (&Scheduler{}).rejectNodesBySuperpod(ctx, task, &nodes, failed)

		assert.Equal(t, 1, rejected)
		assert.Equal(t, 1, len(nodes))
		assert.Assert(t, nodes["node-sp2"] != nil)
		assert.Equal(t, singleNodeReason(common.SuperpodInsufficientCapacity), failed["node-sp1"])
	})

	t.Run("unanchored keeps superpod with sufficient capacity", func(t *testing.T) {
		nodes := map[string]*NodeUsage{
			"node-sp1": makeNodeUsage("node-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 10, 0),
		}
		failed := map[string]string{}
		ctx.Superpods = map[string]struct{}{}
		ctx.TaskAnchored = false
		ctx.podRequest = 1
		ctx.totalPods = 10
		ctx.superpodCapacities = map[string]int64{"sp-1": 15}

		rejected := (&Scheduler{}).rejectNodesBySuperpod(ctx, task, &nodes, failed)

		assert.Equal(t, 0, rejected)
		assert.Equal(t, 1, len(nodes))
	})

	t.Run("binpack chooses the smallest superpod that fits", func(t *testing.T) {
		task := makeGPUPod("task-pod", "default", "task-1", 1)
		task.Annotations = map[string]string{
			util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicyBinpack.String(),
		}
		nodes := map[string]*NodeUsage{
			"node-too-small": makeNodeUsage("node-too-small", map[string]string{util.SuperPodIDLabel: "sp-small"}, 10, 0),
			"node-best-fit":  makeNodeUsage("node-best-fit", map[string]string{util.SuperPodIDLabel: "sp-fit"}, 10, 0),
			"node-larger":    makeNodeUsage("node-larger", map[string]string{util.SuperPodIDLabel: "sp-large"}, 10, 0),
		}
		failed := map[string]string{}
		ctx := &superpodContext{
			TaskAnchored:       false,
			totalPods:          10,
			superpodCapacities: map[string]int64{"sp-small": 5, "sp-fit": 12, "sp-large": 30},
		}

		rejected := (&Scheduler{}).rejectNodesBySuperpod(ctx, task, &nodes, failed)

		assert.Equal(t, 2, rejected)
		assert.Assert(t, nodes["node-best-fit"] != nil)
		assert.Assert(t, nodes["node-too-small"] == nil)
		assert.Assert(t, nodes["node-larger"] == nil)
		assert.Equal(t, singleNodeReason(common.SuperpodInsufficientCapacity), failed["node-too-small"])
		assert.Equal(t, singleNodeReason(common.SuperpodNotBestFit), failed["node-larger"])
	})

	t.Run("spread keeps all superpods that fit", func(t *testing.T) {
		task := makeGPUPod("task-pod", "default", "task-1", 1)
		task.Annotations = map[string]string{
			util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicySpread.String(),
		}
		nodes := map[string]*NodeUsage{
			"node-sp1": makeNodeUsage("node-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 10, 0),
			"node-sp2": makeNodeUsage("node-sp2", map[string]string{util.SuperPodIDLabel: "sp-2"}, 10, 0),
		}
		ctx := &superpodContext{
			TaskAnchored:       false,
			totalPods:          10,
			superpodCapacities: map[string]int64{"sp-1": 12, "sp-2": 30},
		}

		rejected := (&Scheduler{}).rejectNodesBySuperpod(ctx, task, &nodes, map[string]string{})

		assert.Equal(t, 0, rejected)
		assert.Equal(t, 2, len(nodes))
	})

	t.Run("unanchored rejects nodes without superpod label", func(t *testing.T) {
		// Nodes without a superpodid label are rejected in both anchored and
		// unanchored modes: superpod-aware scheduling only considers nodes
		// carrying a superpod label.
		nodes := map[string]*NodeUsage{
			"node-plain": makeNodeUsage("node-plain", map[string]string{}, 10, 0),
		}
		failed := map[string]string{}
		ctx.Superpods = map[string]struct{}{}
		ctx.TaskAnchored = false
		ctx.podRequest = 1
		ctx.totalPods = 10
		ctx.superpodCapacities = map[string]int64{}

		rejected := (&Scheduler{}).rejectNodesBySuperpod(ctx, task, &nodes, failed)

		assert.Equal(t, 1, rejected)
		assert.Equal(t, 0, len(nodes))
		assert.Equal(t, singleNodeReason(common.SuperpodNodeOutside), failed["node-plain"])
	})

	t.Run("unanchored with zero totalPods keeps all superpod nodes", func(t *testing.T) {
		nodes := map[string]*NodeUsage{
			"node-sp1": makeNodeUsage("node-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 1, 0),
		}
		failed := map[string]string{}
		ctx.Superpods = map[string]struct{}{}
		ctx.TaskAnchored = false
		ctx.podRequest = 1
		ctx.totalPods = 0
		ctx.superpodCapacities = map[string]int64{"sp-1": 0}

		rejected := (&Scheduler{}).rejectNodesBySuperpod(ctx, task, &nodes, failed)

		assert.Equal(t, 0, rejected)
		assert.Equal(t, 1, len(nodes))
	})
}

// ---------------------------------------------------------------------------
// collectRackFittingPods
// ---------------------------------------------------------------------------

func TestCollectRackFittingPods(t *testing.T) {
	resetSuperpodTestDevices(t)
	ctx := &superpodContext{
		TaskID:          "task-1",
		RackFittingPods: make(map[string]map[string]int64),
	}

	t.Run("accumulates fitting pod counts per rack and superpod", func(t *testing.T) {
		ctx.RackFittingPods = make(map[string]map[string]int64)
		nodes := map[string]*NodeUsage{
			"n1": makeNodeUsageWithPhysicalCount("n1", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"}, 2, 10, 0),
			"n2": makeNodeUsageWithPhysicalCount("n2", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"}, 2, 10, 0),
			"n3": makeNodeUsageWithPhysicalCount("n3", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-B"}, 1, 10, 0),
			"n4": makeNodeUsageWithPhysicalCount("n4", map[string]string{util.SuperPodIDLabel: "sp-2", util.RackIDLabel: "rack-A"}, 1, 10, 0),
		}
		task := makeGPUPod("pod", "default", "task-1", 1)

		assert.NilError(t, (&Scheduler{}).collectRackFittingPods(ctx, task, &nodes))

		// Each physical GPU can fit three copies of the complete pod request.
		assert.Equal(t, int64(12), ctx.RackFittingPods["sp-1"]["rack-A"])
		assert.Equal(t, int64(3), ctx.RackFittingPods["sp-1"]["rack-B"])
		assert.Equal(t, int64(3), ctx.RackFittingPods["sp-2"]["rack-A"])
	})

	t.Run("skips nodes without superpod or rack label", func(t *testing.T) {
		ctx.RackFittingPods = make(map[string]map[string]int64)
		nodes := map[string]*NodeUsage{
			"n1": makeNodeUsage("n1", map[string]string{util.RackIDLabel: "rack-A"}, 10, 0),
			"n2": makeNodeUsage("n2", map[string]string{util.SuperPodIDLabel: "sp-1"}, 10, 0),
			"n3": makeNodeUsage("n3", map[string]string{}, 10, 0),
		}
		task := makeGPUPod("pod", "default", "task-1", 1)

		assert.NilError(t, (&Scheduler{}).collectRackFittingPods(ctx, task, &nodes))

		assert.Equal(t, 0, len(ctx.RackFittingPods))
	})

	t.Run("counts only complete multi-device pod fits", func(t *testing.T) {
		ctx.RackFittingPods = make(map[string]map[string]int64)
		nodes := map[string]*NodeUsage{
			"n1": makeNodeUsageWithPhysicalCount("n1", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"}, 4, 1, 0),
			"n2": makeNodeUsageWithPhysicalCount("n2", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"}, 10, 1, 0),
		}
		task := makeGPUPod("pod", "default", "task-1", 2)

		assert.NilError(t, (&Scheduler{}).collectRackFittingPods(ctx, task, &nodes))

		// Four GPUs fit two pods and ten GPUs fit five; each counted pod
		// consumes both requested GPUs.
		assert.Equal(t, int64(7), ctx.RackFittingPods["sp-1"]["rack-A"])
	})

	t.Run("counts only devices with enough free memory for the pod", func(t *testing.T) {
		ctx.RackFittingPods = make(map[string]map[string]int64)
		labels := map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"}
		lowMemory := makeNodeUsageWithPhysicalCount("low-memory", labels, 1, 20, 0)
		lowMemory.Devices.DeviceLists[0].Device.Usedmem = 7500
		enoughMemory := makeNodeUsageWithPhysicalCount("enough-memory", labels, 1, 10, 0)
		enoughMemory.Devices.DeviceLists[0].Device.Usedmem = 6000
		nodes := map[string]*NodeUsage{
			"low-memory":    lowMemory,
			"enough-memory": enoughMemory,
		}
		task := makeGPUPod("pod", "default", "task-1", 1)

		assert.NilError(t, (&Scheduler{}).collectRackFittingPods(ctx, task, &nodes))

		assert.Equal(t, int64(2), ctx.RackFittingPods["sp-1"]["rack-A"])
	})

	t.Run("checks percentage memory requests against each device", func(t *testing.T) {
		ctx.RackFittingPods = make(map[string]map[string]int64)
		labels := map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"}
		underPercent := makeNodeUsageWithPhysicalCount("under-percent", labels, 1, 20, 0)
		underPercent.Devices.DeviceLists[0].Device.Usedmem = 2500
		overPercent := makeNodeUsageWithPhysicalCount("over-percent", labels, 1, 10, 0)
		overPercent.Devices.DeviceLists[0].Device.Usedmem = 1500
		nodes := map[string]*NodeUsage{
			"under-percent": underPercent,
			"over-percent":  overPercent,
		}
		task := makeGPUPod("pod", "default", "task-1", 1)
		delete(task.Spec.Containers[0].Resources.Limits, "hami.io/gpumem")
		task.Spec.Containers[0].Resources.Limits["hami.io/gpumem-percentage"] = *resource.NewQuantity(75, resource.BinarySI)

		assert.NilError(t, (&Scheduler{}).collectRackFittingPods(ctx, task, &nodes))

		assert.Equal(t, int64(1), ctx.RackFittingPods["sp-1"]["rack-A"])
	})

	t.Run("nodes with no fitting pod capacity contribute no pods", func(t *testing.T) {
		ctx.RackFittingPods = make(map[string]map[string]int64)
		nodes := map[string]*NodeUsage{
			"n1": makeNodeUsage("n1", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"}, 0, 0),
		}
		task := makeGPUPod("pod", "default", "task-1", 1)

		assert.NilError(t, (&Scheduler{}).collectRackFittingPods(ctx, task, &nodes))

		assert.Equal(t, 0, len(ctx.RackFittingPods))
	})

	t.Run("skips nil node entries", func(t *testing.T) {
		ctx.RackFittingPods = make(map[string]map[string]int64)
		nodes := map[string]*NodeUsage{
			"nil-node": nil,
			"n1":       makeNodeUsageWithPhysicalCount("n1", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"}, 1, 10, 0),
		}
		task := makeGPUPod("pod", "default", "task-1", 1)

		assert.NilError(t, (&Scheduler{}).collectRackFittingPods(ctx, task, &nodes))

		assert.Equal(t, int64(3), ctx.RackFittingPods["sp-1"]["rack-A"])
	})
}

// ---------------------------------------------------------------------------
// applySuperpodRackBoost
// ---------------------------------------------------------------------------

func TestApplySuperpodRackBoost(t *testing.T) {
	t.Run("nil context returns base score", func(t *testing.T) {
		node := makeNodeWithLabels("n1", map[string]string{util.RackIDLabel: "rack-A"})
		score := applySuperpodRackBoost(nil, node, "n1", 5.0, util.NodeSchedulerPolicyBinpack.String())
		assert.Equal(t, float32(5.0), score)
	})

	t.Run("node without rack label returns base score", func(t *testing.T) {
		ctx := &superpodContext{TaskAnchored: true, Superpods: map[string]struct{}{"sp-1": {}}}
		node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp-1"})
		score := applySuperpodRackBoost(ctx, node, "n1", 5.0, util.NodeSchedulerPolicyBinpack.String())
		assert.Equal(t, float32(5.0), score)
	})

	t.Run("anchored binpack boosts preferred rack", func(t *testing.T) {
		ctx := &superpodContext{
			TaskAnchored:   true,
			Superpods:      map[string]struct{}{"sp-1": {}},
			PreferredRacks: map[string]struct{}{"rack-A": {}},
		}
		node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"})
		score := applySuperpodRackBoost(ctx, node, "n1", 5.0, util.NodeSchedulerPolicyBinpack.String())
		assert.Equal(t, float32(5.0+superpodRackBoost), score)
	})

	t.Run("anchored spread subtracts boost for preferred rack", func(t *testing.T) {
		oldBoost := superpodRackBoost
		superpodRackBoost = 100
		t.Cleanup(func() { superpodRackBoost = oldBoost })

		ctx := &superpodContext{
			TaskAnchored:   true,
			Superpods:      map[string]struct{}{"sp-1": {}},
			PreferredRacks: map[string]struct{}{"rack-A": {}},
		}
		node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"})
		score := applySuperpodRackBoost(ctx, node, "n1", 5.0, util.NodeSchedulerPolicySpread.String())
		assert.Equal(t, float32(2.5), score)
	})

	t.Run("anchored binpack-first chain keeps the boost", func(t *testing.T) {
		ctx := &superpodContext{
			TaskAnchored:   true,
			PreferredRacks: map[string]struct{}{"rack-A": {}},
		}
		node := makeNodeWithLabels("n1", map[string]string{util.RackIDLabel: "rack-A"})
		score := applySuperpodRackBoost(ctx, node, "n1", 5.0, "binpack,spread")
		assert.Equal(t, float32(5.0+superpodRackBoost), score)
	})

	t.Run("anchored non-preferred rack keeps base score", func(t *testing.T) {
		ctx := &superpodContext{
			TaskAnchored:   true,
			Superpods:      map[string]struct{}{"sp-1": {}},
			PreferredRacks: map[string]struct{}{"rack-A": {}},
		}
		node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-B"})
		score := applySuperpodRackBoost(ctx, node, "n1", 5.0, util.NodeSchedulerPolicyBinpack.String())
		assert.Equal(t, float32(5.0), score)
	})

	t.Run("first pod proportional boost for largest rack", func(t *testing.T) {
		ctx := &superpodContext{
			TaskAnchored: false,
			Superpods:    map[string]struct{}{},
			podRequest:   1,
			RackFittingPods: map[string]map[string]int64{
				"sp-1": {"rack-A": 30, "rack-B": 10},
			},
		}
		node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"})
		score := applySuperpodRackBoost(ctx, node, "n1", 5.0, util.NodeSchedulerPolicyBinpack.String())
		// rack-A has the most fitting pods, so it gets the full boost.
		expectedBoost := superpodRackBoost
		assert.Equal(t, float32(5.0+expectedBoost), score)
	})

	t.Run("first pod proportional boost across superpods", func(t *testing.T) {
		ctx := &superpodContext{
			TaskAnchored: false,
			Superpods:    map[string]struct{}{},
			podRequest:   1,
			RackFittingPods: map[string]map[string]int64{
				"sp-1": {"rack-A": 30, "rack-B": 10},
				"sp-2": {"rack-C": 20},
			},
		}
		node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"})
		score := applySuperpodRackBoost(ctx, node, "n1", 5.0, util.NodeSchedulerPolicyBinpack.String())
		// cross-superpod denominator: rack-A 30/30 full boost
		assert.Equal(t, float32(5.0+superpodRackBoost), score)

		node2 := makeNodeWithLabels("n2", map[string]string{util.SuperPodIDLabel: "sp-2", util.RackIDLabel: "rack-C"})
		score2 := applySuperpodRackBoost(ctx, node2, "n2", 5.0, util.NodeSchedulerPolicyBinpack.String())
		// rack-C 20/30 of maxRackFittingPods
		expectedBoost2 := superpodRackBoost * float32(20) / float32(30)
		assert.Equal(t, float32(5.0+expectedBoost2), score2)
	})

	t.Run("first pod rack with no fitting pods gets no boost", func(t *testing.T) {
		ctx := &superpodContext{
			TaskAnchored: false,
			Superpods:    map[string]struct{}{},
			RackFittingPods: map[string]map[string]int64{
				"sp-1": {"rack-A": 0, "rack-B": 30},
			},
		}
		node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"})
		score := applySuperpodRackBoost(ctx, node, "n1", 5.0, util.NodeSchedulerPolicyBinpack.String())
		// rack-A has no fitting pod capacity, so it gets no rack preference.
		assert.Equal(t, float32(5.0), score)
	})

	t.Run("first pod boost is proportional to fitting pod count", func(t *testing.T) {
		ctx := &superpodContext{
			RackFittingPods: map[string]map[string]int64{
				"sp-1": {"rack-A": 2, "rack-B": 4},
			},
		}
		node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"})
		score := applySuperpodRackBoost(ctx, node, "n1", 5.0, util.NodeSchedulerPolicyBinpack.String())
		assert.Equal(t, float32(5.0+superpodRackBoost/2), score)
	})

	t.Run("first pod no rack counts for superpod returns base", func(t *testing.T) {
		ctx := &superpodContext{
			TaskAnchored:    false,
			Superpods:       map[string]struct{}{},
			podRequest:      1,
			RackFittingPods: map[string]map[string]int64{},
		}
		node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"})
		score := applySuperpodRackBoost(ctx, node, "n1", 5.0, util.NodeSchedulerPolicyBinpack.String())
		assert.Equal(t, float32(5.0), score)
	})

	t.Run("first pod node without superpod label returns base", func(t *testing.T) {
		ctx := &superpodContext{
			TaskAnchored:    false,
			Superpods:       map[string]struct{}{},
			podRequest:      1,
			RackFittingPods: map[string]map[string]int64{"sp-1": {"rack-A": 20}},
		}
		node := makeNodeWithLabels("n1", map[string]string{util.RackIDLabel: "rack-A"})
		score := applySuperpodRackBoost(ctx, node, "n1", 5.0, util.NodeSchedulerPolicyBinpack.String())
		assert.Equal(t, float32(5.0), score)
	})

	t.Run("first pod spread subtracts proportional boost", func(t *testing.T) {
		oldBoost := superpodRackBoost
		superpodRackBoost = 100
		t.Cleanup(func() { superpodRackBoost = oldBoost })

		ctx := &superpodContext{
			TaskAnchored: false,
			Superpods:    map[string]struct{}{},
			podRequest:   1,
			RackFittingPods: map[string]map[string]int64{
				"sp-1": {"rack-A": 20, "rack-B": 20},
			},
		}
		node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"})
		score := applySuperpodRackBoost(ctx, node, "n1", 5.0, util.NodeSchedulerPolicySpread.String())
		assert.Equal(t, float32(2.5), score)
	})

	t.Run("spread caps boost without flattening scores", func(t *testing.T) {
		boost := float32(util.Weight) * 2
		higher := applyRackBoostToScore(5, boost, true)
		lower := applyRackBoostToScore(4, boost, true)
		assert.Equal(t, float32(2.5), higher)
		assert.Equal(t, float32(2), lower)
		assert.Assert(t, lower < higher)
	})

	t.Run("spread boosts zero and negative scores", func(t *testing.T) {
		boost := float32(util.Weight) * 2
		assert.Equal(t, -boost, applyRackBoostToScore(0, boost, true))
		assert.Equal(t, float32(-10)-boost, applyRackBoostToScore(-10, boost, true))
	})

	t.Run("spread keeps idle preferred rack ahead of idle rack elsewhere", func(t *testing.T) {
		boost := float32(2)
		preferredRackScore := applyRackBoostToScore(0, boost, true)
		otherRackScore := float32(0)
		assert.Equal(t, float32(-2), preferredRackScore)
		assert.Assert(t, preferredRackScore < otherRackScore)
	})

	t.Run("first pod binpack-first chain keeps proportional boost", func(t *testing.T) {
		ctx := &superpodContext{
			podRequest: 1,
			RackFittingPods: map[string]map[string]int64{
				"sp-1": {"rack-A": 20, "rack-B": 10},
			},
		}
		node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"})
		score := applySuperpodRackBoost(ctx, node, "n1", 5.0, "binpack,spread")
		assert.Equal(t, float32(5.0+superpodRackBoost), score)
	})

	t.Run("first pod all fitting pods in same rack gets full boost", func(t *testing.T) {
		ctx := &superpodContext{
			TaskAnchored: false,
			Superpods:    map[string]struct{}{},
			podRequest:   1,
			RackFittingPods: map[string]map[string]int64{
				"sp-1": {"rack-A": 40},
			},
		}
		node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"})
		score := applySuperpodRackBoost(ctx, node, "n1", 5.0, util.NodeSchedulerPolicyBinpack.String())
		// rack-A has all fitting pods, so it gets the full boost.
		assert.Equal(t, float32(5.0+superpodRackBoost), score)
	})
}

func TestResolveSuperpodRackBoost(t *testing.T) {
	tests := []struct {
		name string
		env  string
		want float32
	}{
		{name: "unset uses default", env: "", want: float32(util.Weight)},
		{name: "valid override is trimmed and parsed", env: " 2.5 ", want: 2.5},
		{name: "invalid override uses default", env: "invalid", want: float32(util.Weight)},
		{name: "zero override uses default", env: "0", want: float32(util.Weight)},
		{name: "negative override uses default", env: "-1", want: float32(util.Weight)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HAMI_SUPERPOD_RACK_BOOST", tt.env)
			assert.Equal(t, tt.want, resolveSuperpodRackBoost())
		})
	}
}

// ---------------------------------------------------------------------------
// resolveSuperpodTotalRequest
// ---------------------------------------------------------------------------

func TestResolveSuperpodTotalRequest(t *testing.T) {
	resetSuperpodTestDevices(t)

	s := &Scheduler{}

	assertTotalRequest := func(task *corev1.Pod, single, expected int64) {
		t.Helper()
		got, err := s.resolveSuperpodTotalRequest(task, single)
		assert.NilError(t, err)
		assert.Equal(t, expected, got)
	}

	t.Run("nil task returns 0", func(t *testing.T) {
		assertTotalRequest(nil, 1, 0)
	})

	t.Run("zero single returns 0", func(t *testing.T) {
		pod := makeGPUPod("pod", "default", "task-1", 1)
		assertTotalRequest(pod, 0, 0)
	})

	t.Run("negative single returns 0", func(t *testing.T) {
		pod := makeGPUPod("pod", "default", "task-1", 1)
		assertTotalRequest(pod, -1, 0)
	})

	t.Run("explicit label takes highest priority", func(t *testing.T) {
		pod := makeGPUPod("pod", "default", "task-1", 1)
		pod.Labels[util.SuperpodTotalRequestLabel] = "42"
		assertTotalRequest(pod, 1, 42)
	})

	t.Run("same-task ReplicaSets are aggregated", func(t *testing.T) {
		replicas := int32(3)
		template := makeGPUPod("template", "default", "", 2)
		rs := &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "worker",
				Namespace: "default",
				Labels:    map[string]string{util.TaskIDLabel: "task-1"},
			},
			Spec: appsv1.ReplicaSetSpec{
				Replicas: &replicas,
				Template: corev1.PodTemplateSpec{Spec: template.Spec},
			},
		}
		s.replicaSetLister, _, _ = newSuperpodTestListers(t, rs)
		pod := makeGPUPod("pod", "default", "", 1)
		pod.Labels[util.TaskIDLabel] = "task-1"
		assertTotalRequest(pod, 1, 3)
		s.replicaSetLister = nil
	})

	t.Run("explicit share label rounds up to whole pods", func(t *testing.T) {
		pod := makeGPUPod("pod", "default", "task-1", 2)
		pod.Labels[util.SuperpodTotalRequestLabel] = "5"
		assertTotalRequest(pod, 2, 3)
	})

	t.Run("invalid label value falls through", func(t *testing.T) {
		pod := makeGPUPod("pod", "default", "task-1", 1)
		pod.Labels[util.SuperpodTotalRequestLabel] = "not-a-number"
		// No kubeClient, no owner refs → falls back to single
		assertTotalRequest(pod, 1, 1)
	})

	t.Run("zero label value falls through", func(t *testing.T) {
		pod := makeGPUPod("pod", "default", "task-1", 1)
		pod.Labels[util.SuperpodTotalRequestLabel] = "0"
		// No kubeClient, no owner refs → falls back to single
		assertTotalRequest(pod, 1, 1)
	})

	t.Run("negative label value falls through", func(t *testing.T) {
		pod := makeGPUPod("pod", "default", "task-1", 1)
		pod.Labels[util.SuperpodTotalRequestLabel] = "-5"
		// No kubeClient, no owner refs → falls back to single
		assertTotalRequest(pod, 1, 1)
	})

	t.Run("fallback to single pod request when nothing else available", func(t *testing.T) {
		pod := makeGPUPod("pod", "default", "task-1", 1)
		// No label, no kubeClient, no owner refs
		assertTotalRequest(pod, 1, 1)
	})

	t.Run("fallback to single pod request without taskid label", func(t *testing.T) {
		pod := makeGPUPod("pod", "default", "", 1)
		// No label, no taskid → falls back to single
		assertTotalRequest(pod, 1, 1)
	})
}

// ---------------------------------------------------------------------------
// resolveTaskIDSuperpodTotal
// ---------------------------------------------------------------------------

func TestResolveTaskIDSuperpodTotal(t *testing.T) {
	resetSuperpodTestDevices(t)

	t.Run("nil clientset returns 0", func(t *testing.T) {
		total, err := resolveTaskIDSuperpodTotal(nil, "default", "task-1")
		assert.NilError(t, err)
		assert.Equal(t, int64(0), total)
	})

	t.Run("empty taskID returns 0", func(t *testing.T) {
		total, err := resolveTaskIDSuperpodTotal(nil, "default", "")
		assert.NilError(t, err)
		assert.Equal(t, int64(0), total)
	})

	t.Run("whitespace taskID returns 0", func(t *testing.T) {
		total, err := resolveTaskIDSuperpodTotal(nil, "default", "   ")
		assert.NilError(t, err)
		assert.Equal(t, int64(0), total)
	})

	t.Run("aggregates positive replica counts and skips empty templates", func(t *testing.T) {
		two := int32(2)
		zero := int32(0)
		withRequest := makeGPUPod("template", "default", "", 3)
		withoutRequest := &corev1.Pod{}
		replicaSetLister, _, _ := newSuperpodTestListers(t,
			&appsv1.ReplicaSet{
				ObjectMeta: metav1.ObjectMeta{Name: "workers-a", Namespace: "default", Labels: map[string]string{util.TaskIDLabel: "task-1"}},
				Spec:       appsv1.ReplicaSetSpec{Replicas: &two, Template: corev1.PodTemplateSpec{Spec: withRequest.Spec}},
			},
			&appsv1.ReplicaSet{
				ObjectMeta: metav1.ObjectMeta{Name: "workers-zero", Namespace: "default", Labels: map[string]string{util.TaskIDLabel: "task-1"}},
				Spec:       appsv1.ReplicaSetSpec{Replicas: &zero, Template: corev1.PodTemplateSpec{Spec: withRequest.Spec}},
			},
			&appsv1.ReplicaSet{
				ObjectMeta: metav1.ObjectMeta{Name: "workers-empty", Namespace: "default", Labels: map[string]string{util.TaskIDLabel: "task-1"}},
				Spec:       appsv1.ReplicaSetSpec{Replicas: &two, Template: corev1.PodTemplateSpec{Spec: withoutRequest.Spec}},
			},
			&appsv1.ReplicaSet{
				ObjectMeta: metav1.ObjectMeta{Name: "workers-unspecified", Namespace: "default", Labels: map[string]string{util.TaskIDLabel: "task-1"}},
				Spec:       appsv1.ReplicaSetSpec{Template: corev1.PodTemplateSpec{Spec: withRequest.Spec}},
			},
		)

		total, err := resolveTaskIDSuperpodTotal(replicaSetLister, "default", "task-1")
		assert.NilError(t, err)
		assert.Equal(t, int64(2), total)
	})

	t.Run("replicas of an unreadable template are counted", func(t *testing.T) {
		invalidPod := makeGPUPod("invalid-template", "default", "", 1)
		invalidPod.Spec.Containers[0].Resources.Limits["hami.io/gpu"] = resource.MustParse("1.5")
		validPod := makeGPUPod("valid-template", "default", "", 1)
		one := int32(1)
		two := int32(2)

		onlyInvalidLister, _, _ := newSuperpodTestListers(t, &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{Name: "invalid", Namespace: "default", Labels: map[string]string{util.TaskIDLabel: "task-1"}},
			Spec:       appsv1.ReplicaSetSpec{Replicas: &one, Template: corev1.PodTemplateSpec{Spec: invalidPod.Spec}},
		})
		total, err := resolveTaskIDSuperpodTotal(onlyInvalidLister, "default", "task-1")
		assert.NilError(t, err)
		assert.Equal(t, int64(1), total)

		mixedLister, _, _ := newSuperpodTestListers(t,
			&appsv1.ReplicaSet{
				ObjectMeta: metav1.ObjectMeta{Name: "invalid", Namespace: "default", Labels: map[string]string{util.TaskIDLabel: "task-1"}},
				Spec:       appsv1.ReplicaSetSpec{Replicas: &one, Template: corev1.PodTemplateSpec{Spec: invalidPod.Spec}},
			},
			&appsv1.ReplicaSet{
				ObjectMeta: metav1.ObjectMeta{Name: "valid", Namespace: "default", Labels: map[string]string{util.TaskIDLabel: "task-1"}},
				Spec:       appsv1.ReplicaSetSpec{Replicas: &two, Template: corev1.PodTemplateSpec{Spec: validPod.Spec}},
			},
		)
		total, err = resolveTaskIDSuperpodTotal(mixedLister, "default", "task-1")
		assert.NilError(t, err)
		assert.Equal(t, int64(3), total)
	})
}

func TestSuperpodOwnerReplicas(t *testing.T) {
	resetSuperpodTestDevices(t)
	replicas := int32(3)
	zero := int32(0)
	four := int32(4)
	two := int32(2)

	tests := []struct {
		name      string
		kind      string
		object    runtime.Object
		wantTotal int64
		wantFound bool
	}{
		{
			name: "ReplicaSet",
			kind: "ReplicaSet",
			object: &appsv1.ReplicaSet{
				ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default"},
				Spec:       appsv1.ReplicaSetSpec{Replicas: &replicas},
			},
			wantTotal: 3,
			wantFound: true,
		},
		{
			name: "StatefulSet",
			kind: "StatefulSet",
			object: &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default"},
				Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
			},
			wantTotal: 3,
			wantFound: true,
		},
		{
			name: "Job",
			kind: "Job",
			object: &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default"},
				Spec:       batchv1.JobSpec{Parallelism: &replicas},
			},
			wantTotal: 3,
			wantFound: true,
		},
		{
			name: "Job parallelism is capped at its completions",
			kind: "Job",
			object: &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default"},
				Spec:       batchv1.JobSpec{Parallelism: &four, Completions: &two},
			},
			wantTotal: 2,
			wantFound: true,
		},
		{
			name: "Job counts only the completions still outstanding",
			kind: "Job",
			object: &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default"},
				Spec:       batchv1.JobSpec{Parallelism: &four, Completions: &four},
				Status:     batchv1.JobStatus{Succeeded: 3},
			},
			wantTotal: 1,
			wantFound: true,
		},
		{
			name: "Job without completions keeps its parallelism",
			kind: "Job",
			object: &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default"},
				Spec:       batchv1.JobSpec{Parallelism: &four},
				Status:     batchv1.JobStatus{Succeeded: 3},
			},
			wantTotal: 4,
			wantFound: true,
		},
		{
			name: "Job with every completion done is not considered resolved",
			kind: "Job",
			object: &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default"},
				Spec:       batchv1.JobSpec{Parallelism: &two, Completions: &two},
				Status:     batchv1.JobStatus{Succeeded: 2},
			},
		},
		{
			name: "zero replicas are not considered resolved",
			kind: "ReplicaSet",
			object: &appsv1.ReplicaSet{
				ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default"},
				Spec:       appsv1.ReplicaSetSpec{Replicas: &zero},
			},
		},
		{
			name: "ReplicaSet with unspecified replicas",
			kind: "ReplicaSet",
			object: &appsv1.ReplicaSet{
				ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default"},
			},
		},
		{
			name: "StatefulSet with zero replicas",
			kind: "StatefulSet",
			object: &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default"},
				Spec:       appsv1.StatefulSetSpec{Replicas: &zero},
			},
		},
		{
			name: "StatefulSet with unspecified replicas",
			kind: "StatefulSet",
			object: &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default"},
			},
		},
		{
			name: "Job with zero parallelism",
			kind: "Job",
			object: &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default"},
				Spec:       batchv1.JobSpec{Parallelism: &zero},
			},
		},
		{
			name: "Job with unspecified parallelism",
			kind: "Job",
			object: &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default"},
			},
		},
		{
			name: "unsupported owner kind",
			kind: "Deployment",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := []runtime.Object{}
			if tt.object != nil {
				objects = append(objects, tt.object)
			}
			task := makeGPUPod("pod", "default", "", 2)
			task.OwnerReferences = []metav1.OwnerReference{{Kind: tt.kind, Name: "owner"}}
			rsLister, stsLister, jobLister := newSuperpodTestListers(t, objects...)
			s := &Scheduler{replicaSetLister: rsLister, statefulSetLister: stsLister, jobLister: jobLister}

			total, found, err := s.superpodOwnerReplicas(task)
			assert.NilError(t, err)
			assert.Equal(t, tt.wantTotal, total)
			assert.Equal(t, tt.wantFound, found)
		})
	}

	t.Run("missing owner or client is unresolved", func(t *testing.T) {
		task := makeGPUPod("pod", "default", "", 1)
		total, found, err := (&Scheduler{}).superpodOwnerReplicas(task)
		assert.NilError(t, err)
		assert.Equal(t, int64(0), total)
		assert.Assert(t, !found)

		task.OwnerReferences = []metav1.OwnerReference{{Kind: "Job", Name: "owner"}}
		total, found, err = (&Scheduler{}).superpodOwnerReplicas(task)
		assert.NilError(t, err)
		assert.Equal(t, int64(0), total)
		assert.Assert(t, !found)
	})

	t.Run("invalid pod request is returned", func(t *testing.T) {
		job := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default"},
			Spec:       batchv1.JobSpec{Parallelism: &replicas},
		}
		task := makeGPUPod("pod", "default", "", 1)
		task.Spec.Containers[0].Resources.Limits["hami.io/gpu"] = resource.MustParse("1.5")
		task.OwnerReferences = []metav1.OwnerReference{{Kind: "Job", Name: "owner"}}
		rsLister, stsLister, jobLister := newSuperpodTestListers(t, job)
		s := &Scheduler{replicaSetLister: rsLister, statefulSetLister: stsLister, jobLister: jobLister}
		_, _, err := s.superpodOwnerReplicas(task)
		assert.Assert(t, err != nil)
	})

	t.Run("NotFound owner lookup remains eligible for fallback", func(t *testing.T) {
		task := makeGPUPod("pod", "default", "", 1)
		task.OwnerReferences = []metav1.OwnerReference{{Kind: "Job", Name: "missing"}}
		rsLister, stsLister, jobLister := newSuperpodTestListers(t)
		s := &Scheduler{replicaSetLister: rsLister, statefulSetLister: stsLister, jobLister: jobLister}

		total, found, err := s.superpodOwnerReplicas(task)
		assert.NilError(t, err)
		assert.Equal(t, int64(0), total)
		assert.Assert(t, !found)

		total, err = s.resolveSuperpodTotalRequest(task, 1)
		assert.NilError(t, err)
		assert.Equal(t, int64(1), total)
	})
}

// ---------------------------------------------------------------------------
// applySuperpodFilter (integration-level: nil context short-circuit)
// ---------------------------------------------------------------------------

func TestApplySuperpodFilter_NilContext(t *testing.T) {
	nodes := map[string]*NodeUsage{
		"n1": makeNodeUsage("n1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 10, 0),
	}
	failed := map[string]string{}
	// nil context should be a no-op
	(&Scheduler{}).applySuperpodFilter(nil, makeGPUPod("pod", "default", "task-1", 1), &nodes, failed)
	assert.Equal(t, 1, len(nodes))
	assert.Equal(t, 0, len(failed))
}

func TestApplySuperpodFilter_InvalidPodRequest(t *testing.T) {
	resetSuperpodTestDevices(t)
	pod := makeGPUPod("pod", "default", "task-1", 1)
	pod.Spec.Containers[0].Resources.Limits["hami.io/gpu"] = resource.MustParse("1.5")
	nodes := map[string]*NodeUsage{
		"n1": makeNodeUsage("n1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 10, 0),
	}

	err := (&Scheduler{}).applySuperpodFilter(
		&superpodContext{TaskID: "task-1"},
		pod,
		&nodes,
		map[string]string{},
	)
	assert.Assert(t, err != nil)
	assert.Equal(t, 1, len(nodes))
}

func TestCalcScoreWithOptions_SuperpodFilterError(t *testing.T) {
	resetSuperpodTestDevices(t)
	task := makeGPUPod("pod", "default", "", 1)
	task.Labels[util.TaskIDLabel] = "task-1"
	task.Annotations = map[string]string{util.NodeSchedulerPolicyAnnotationKey: "superpod"}
	task.Spec.Containers[0].Resources.Limits["hami.io/gpu"] = resource.MustParse("1.5")
	s := &Scheduler{podLister: newTestPodLister(t, task)}
	nodes := map[string]*NodeUsage{}

	result, err := s.calcScoreWithOptions(&nodes, nil, task, map[string]string{}, false, false)
	assert.Assert(t, err != nil)
	assert.Assert(t, result == nil)
}

func TestCalcScoreWithOptions_NodeScoringError(t *testing.T) {
	s := newSuperpodTestScheduler()
	task := makeGPUPod("pod", "default", "", 1)
	nodes := map[string]*NodeUsage{
		"missing": makeNodeUsage("missing", nil, 1, 0),
	}
	nodes["missing"].NodeInfo = nil
	failed := map[string]string{}

	result, err := s.calcScoreWithOptions(&nodes, nil, task, failed, false, false)
	assert.Assert(t, err != nil)
	assert.Assert(t, result != nil)
	assert.Equal(t, 0, len(result.NodeList))
	assert.Assert(t, failed["missing"] != "")
}

// ---------------------------------------------------------------------------
// applySuperpodFilter (unanchored: capacity filter + rack counting order)
// ---------------------------------------------------------------------------

func TestApplySuperpodFilter_UnanchoredCapacityFilter(t *testing.T) {
	resetSuperpodTestDevices(t)

	// Real scenario: a fully wired scheduler whose nodeManager holds the
	// same nodes as the candidate set, so collectSuperpodCapacities runs
	// the genuine getNodesUsage full-snapshot path and computes real
	// per-superpod capacities.
	t.Run("real node snapshot filters superpods by capacity", func(t *testing.T) {
		s := newSuperpodTestScheduler()
		ctx := &superpodContext{
			TaskID:          "task-1",
			TaskAnchored:    false,
			Superpods:       map[string]struct{}{},
			PreferredRacks:  map[string]struct{}{},
			RackFittingPods: make(map[string]map[string]int64),
		}
		// The task declares 60 GPU shares in total via the explicit label,
		// and a single pod requests 1 GPU share. No kubeClient and no owner refs are
		// needed because the label takes the highest priority.
		pod := makeGPUPod("pod", "default", "task-1", 1)
		pod.Labels[util.SuperpodTotalRequestLabel] = "60"

		// A 30-core request allows three shares per device: sp-1 has
		// capacity 15 < 60; sp-2 has capacity 60 and is kept.
		// plain node: no superpod label, rejected (superpod-aware scheduling
		// only considers superpod nodes).
		s.registerSuperpodNode("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 5, 10)
		s.registerSuperpodNode("n-sp2a", map[string]string{util.SuperPodIDLabel: "sp-2"}, 10, 10)
		s.registerSuperpodNode("n-sp2b", map[string]string{util.SuperPodIDLabel: "sp-2"}, 10, 10)

		// Candidate nodes mirror the registered snapshot.
		nodes := map[string]*NodeUsage{
			"n-sp1":   makeNodeUsageWithPhysicalCount("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 5, 10, 0),
			"n-sp2a":  makeNodeUsageWithPhysicalCount("n-sp2a", map[string]string{util.SuperPodIDLabel: "sp-2"}, 10, 10, 0),
			"n-sp2b":  makeNodeUsageWithPhysicalCount("n-sp2b", map[string]string{util.SuperPodIDLabel: "sp-2"}, 10, 10, 0),
			"n-plain": makeNodeUsage("n-plain", map[string]string{}, 10, 0),
		}
		failed := map[string]string{}

		s.applySuperpodFilter(ctx, pod, &nodes, failed)

		// sp-1 is too small for the whole task: its node is rejected.
		assert.Assert(t, nodes["n-sp1"] == nil, "node of a superpod with insufficient capacity should be rejected")
		assert.Equal(t, singleNodeReason(common.SuperpodInsufficientCapacity), failed["n-sp1"])
		// sp-2 can hold the whole task: both of its nodes survive.
		assert.Assert(t, nodes["n-sp2a"] != nil, "node of a sufficient superpod should survive")
		assert.Assert(t, nodes["n-sp2b"] != nil, "node of a sufficient superpod should survive")
		// The plain node (no superpod label) is rejected: superpod-aware
		// scheduling only considers nodes carrying a superpod label.
		assert.Assert(t, nodes["n-plain"] == nil, "plain node should be rejected under the superpod policy")
		assert.Equal(t, singleNodeReason(common.SuperpodNodeOutside), failed["n-plain"])
		assert.Equal(t, 2, len(nodes))
	})

	t.Run("full snapshot counts nodes outside the candidate set", func(t *testing.T) {
		s := newSuperpodTestScheduler()
		ctx := &superpodContext{
			TaskID:          "task-1",
			TaskAnchored:    false,
			Superpods:       map[string]struct{}{},
			PreferredRacks:  map[string]struct{}{},
			RackFittingPods: make(map[string]map[string]int64),
		}
		pod := makeGPUPod("pod", "default", "task-1", 1)
		pod.Labels[util.SuperpodTotalRequestLabel] = "120"
		pod.Spec.Containers[0].Resources.Limits["hami.io/gpucores"] = *resource.NewQuantity(1, resource.BinarySI)
		pod.Spec.Containers[0].Resources.Limits["hami.io/gpumem"] = *resource.NewQuantity(500, resource.BinarySI)

		// sp-1's capacity is spread across two nodes: only one of them is in
		// the candidate set. The full snapshot must still see both, so sp-1
		// has capacity for 120 complete pod copies and its candidate survives.
		s.registerSuperpodNode("n-sp1a", map[string]string{util.SuperPodIDLabel: "sp-1"}, 6, 10)
		s.registerSuperpodNode("n-sp1b", map[string]string{util.SuperPodIDLabel: "sp-1"}, 6, 10)

		nodes := map[string]*NodeUsage{
			"n-sp1a": makeNodeUsageWithPhysicalCount("n-sp1a", map[string]string{util.SuperPodIDLabel: "sp-1"}, 6, 10, 0),
		}
		failed := map[string]string{}

		s.applySuperpodFilter(ctx, pod, &nodes, failed)

		assert.Assert(t, nodes["n-sp1a"] != nil,
			"candidate node should survive when the superpod's full capacity (including non-candidate nodes) fits the task")
		assert.Equal(t, 1, len(nodes))
		assert.Equal(t, 0, len(failed))
	})

	t.Run("cordoned nodes do not contribute capacity", func(t *testing.T) {
		s := newSuperpodTestScheduler()
		s.registerSuperpodNode("n-sp1-available", map[string]string{util.SuperPodIDLabel: "sp-1"}, 6, 10)
		s.registerSuperpodNode("n-sp1-cordoned", map[string]string{util.SuperPodIDLabel: "sp-1"}, 6, 10)
		cordoned, err := s.GetNode("n-sp1-cordoned")
		assert.NilError(t, err)
		cordoned.Node.Spec.Unschedulable = true
		s.addNode("n-sp1-cordoned", cordoned)

		pod := makeGPUPod("pod", "default", "task-1", 1)
		pod.Spec.Containers[0].Resources.Limits["hami.io/gpucores"] = *resource.NewQuantity(1, resource.BinarySI)
		pod.Spec.Containers[0].Resources.Limits["hami.io/gpumem"] = *resource.NewQuantity(500, resource.BinarySI)
		capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, pod)

		assert.NilError(t, err)
		assert.Equal(t, int64(60), capacities["sp-1"])
	})

	t.Run("node affinity and untolerated taints exclude capacity", func(t *testing.T) {
		s := newSuperpodTestScheduler()
		eligibleLabels := map[string]string{
			util.SuperPodIDLabel: "sp-1",
			"capacity-eligible":  "true",
			"zone":               "a",
		}
		affinityMismatchLabels := map[string]string{
			util.SuperPodIDLabel: "sp-1",
			"capacity-eligible":  "true",
			"zone":               "b",
		}
		s.registerSuperpodNode("n-eligible", eligibleLabels, 6, 10)
		s.registerSuperpodNode("n-affinity-mismatch", affinityMismatchLabels, 6, 10)
		s.registerSuperpodNode("n-untolerated", eligibleLabels, 6, 10)

		taintedNode, err := s.GetNode("n-untolerated")
		assert.NilError(t, err)
		taintedNode.Node.Spec.Taints = []corev1.Taint{{
			Key:    "dedicated",
			Value:  "other-workload",
			Effect: corev1.TaintEffectNoSchedule,
		}}
		s.addNode("n-untolerated", taintedNode)

		pod := makeGPUPod("pod", "default", "task-1", 1)
		pod.Spec.Containers[0].Resources.Limits["hami.io/gpucores"] = *resource.NewQuantity(1, resource.BinarySI)
		pod.Spec.Containers[0].Resources.Limits["hami.io/gpumem"] = *resource.NewQuantity(500, resource.BinarySI)
		pod.Spec.NodeSelector = map[string]string{"capacity-eligible": "true"}
		pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{
					MatchExpressions: []corev1.NodeSelectorRequirement{{
						Key:      "zone",
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{"a"},
					}},
				}},
			},
		}}

		capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, pod)
		assert.NilError(t, err)
		assert.Equal(t, int64(60), capacities["sp-1"])

		pod.Spec.Tolerations = []corev1.Toleration{{
			Key:      "dedicated",
			Operator: corev1.TolerationOpEqual,
			Value:    "other-workload",
			Effect:   corev1.TaintEffectNoSchedule,
		}}
		capacities, err = s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, pod)
		assert.NilError(t, err)
		assert.Equal(t, int64(120), capacities["sp-1"])
	})

	t.Run("remaining demand of an anchored task is reserved", func(t *testing.T) {
		s := newSuperpodTestScheduler()
		s.registerSuperpodNode("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 8, 1)

		anchored := makeGPUPod("anchored", "default", "task-anchored", 1)
		anchored.Labels[util.TaskIDLabel] = "task-anchored"
		anchored.Labels[util.SuperpodTotalRequestLabel] = "4"
		anchored.Annotations = map[string]string{util.SuperpodAdmittedTotalAnnotation: "4"}
		anchored.Spec.NodeName = "n-sp1"
		scheduling := makeGPUPod("scheduling", "default", "task-new", 1)
		scheduling.Labels[util.TaskIDLabel] = "task-new"
		scheduling.Labels[util.SuperpodTotalRequestLabel] = "6"
		scheduling.Spec.NodeName = "n-sp1"
		s.podLister = newTestPodLister(t, anchored, scheduling)
		assert.Assert(t, s.podManager.AddPod(anchored, "n-sp1", device.PodDevices{
			nvidia.NvidiaGPUDevice: device.PodSingleDevice{
				device.ContainerDevices{{UUID: "n-sp1-gpu0", Type: nvidia.NvidiaGPUDevice}},
			},
		}))

		ctx := &superpodContext{
			TaskID:          "task-new",
			Superpods:       map[string]struct{}{},
			PreferredRacks:  map[string]struct{}{},
			RackFittingPods: make(map[string]map[string]int64),
		}
		nodes := map[string]*NodeUsage{
			"n-sp1": makeNodeUsageWithPhysicalCount("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1"}, 8, 1, 0),
		}
		failed := map[string]string{}

		err := s.applySuperpodFilter(ctx, scheduling, &nodes, failed)

		assert.NilError(t, err)
		// Seven complete pod copies fit in the snapshot. One anchored replica
		// is allocated, so its remaining three replicas are reserved, leaving
		// capacity for four new-task replicas.
		assert.Equal(t, int64(4), ctx.superpodCapacities["sp-1"])
		assert.Assert(t, nodes["n-sp1"] == nil, "new task must not consume capacity reserved for the anchored task")
		assert.Equal(t, singleNodeReason(common.SuperpodInsufficientCapacity), failed["n-sp1"])
	})

	t.Run("empty superpod set returns an empty capacity map", func(t *testing.T) {
		capacities, err := newSuperpodTestScheduler().collectSuperpodCapacities(nil, nil)
		assert.NilError(t, err)
		assert.Assert(t, capacities != nil)
		assert.Equal(t, 0, len(capacities))
	})

	// Note: there is deliberately no "nil node manager" subtest here.
	// collectSuperpodCapacities requires a fully initialized Scheduler with
	// a real nodeManager (getNodesUsage → ListNodes dereferences it), so
	// every unanchored-mode test must use newSuperpodTestScheduler().
}

// A Job runs at most its outstanding completions at once. The capacity filter
// must size the task the same way, or it rejects superpods that can hold every
// pod the Job will run and the pod stays Pending.
func TestApplySuperpodFilter_JobSizedByOutstandingCompletions(t *testing.T) {
	resetSuperpodTestDevices(t)
	four, two := int32(4), int32(2)
	tests := []struct {
		name      string
		job       batchv1.JobSpec
		succeeded int32
		// GPUs (one share each) on the node of sp-1 and sp-2; 0 means no node.
		sp1, sp2   int
		wantKept   []string
		wantReason map[string]string
	}{
		{
			name:     "parallelism above completions fits the completions",
			job:      batchv1.JobSpec{Parallelism: &four, Completions: &two},
			sp1:      2,
			wantKept: []string{"n-sp1"},
		},
		{
			name:      "a retried pod needs room only for itself",
			job:       batchv1.JobSpec{Parallelism: &four, Completions: &four},
			succeeded: 3,
			sp1:       1,
			wantKept:  []string{"n-sp1"},
		},
		{
			name:       "binpack picks the smallest superpod that holds the pods the Job runs",
			job:        batchv1.JobSpec{Parallelism: &four, Completions: &two},
			sp1:        2,
			sp2:        4,
			wantKept:   []string{"n-sp1"},
			wantReason: map[string]string{"n-sp2": common.SuperpodNotBestFit},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSuperpodTestScheduler()
			job := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "train", Namespace: "default"},
				Spec:       tt.job,
				Status:     batchv1.JobStatus{Succeeded: tt.succeeded},
			}
			rsLister, stsLister, jobLister := newSuperpodTestListers(t, job)
			s.replicaSetLister, s.statefulSetLister, s.jobLister = rsLister, stsLister, jobLister

			nodes := map[string]*NodeUsage{}
			for name, gpus := range map[string]int{"n-sp1": tt.sp1, "n-sp2": tt.sp2} {
				if gpus == 0 {
					continue
				}
				labels := map[string]string{util.SuperPodIDLabel: name[len("n-"):]}
				s.registerSuperpodNode(name, labels, gpus, 1)
				nodes[name] = makeNodeUsageWithPhysicalCount(name, labels, gpus, 1, 0)
			}
			pod := makeGPUPod("train-pod", "default", "train", 1)
			pod.Labels[util.TaskIDLabel] = "train"
			pod.OwnerReferences = []metav1.OwnerReference{{Kind: "Job", Name: "train"}}
			ctx := &superpodContext{
				TaskID:          "train",
				Superpods:       map[string]struct{}{},
				PreferredRacks:  map[string]struct{}{},
				RackFittingPods: make(map[string]map[string]int64),
			}
			failed := map[string]string{}

			assert.NilError(t, s.applySuperpodFilter(ctx, pod, &nodes, failed))

			for _, name := range tt.wantKept {
				assert.Assert(t, nodes[name] != nil, "%s should be kept, failed: %v", name, failed)
			}
			assert.Equal(t, len(tt.wantKept), len(nodes))
			for name, reason := range tt.wantReason {
				assert.Equal(t, singleNodeReason(reason), failed[name])
			}
		})
	}
}

// ---------------------------------------------------------------------------
// applySuperpodFilter (anchored: convergence enforcement)
// ---------------------------------------------------------------------------

func TestApplySuperpodFilter_AnchoredRejectsOtherSuperpods(t *testing.T) {
	resetSuperpodTestDevices(t)

	ctx := &superpodContext{
		TaskID:          "task-1",
		TaskAnchored:    true,
		Superpods:       map[string]struct{}{"sp-1": {}},
		PreferredRacks:  map[string]struct{}{"rack-A": {}},
		RackFittingPods: make(map[string]map[string]int64),
	}
	pod := makeGPUPod("pod", "default", "task-1", 1)

	nodes := map[string]*NodeUsage{
		"n-sp1":   makeNodeUsage("n-sp1", map[string]string{util.SuperPodIDLabel: "sp-1", util.RackIDLabel: "rack-A"}, 10, 0),
		"n-sp2":   makeNodeUsage("n-sp2", map[string]string{util.SuperPodIDLabel: "sp-2", util.RackIDLabel: "rack-A"}, 10, 0),
		"n-plain": makeNodeUsage("n-plain", map[string]string{}, 10, 0),
	}
	failed := map[string]string{}

	(&Scheduler{}).applySuperpodFilter(ctx, pod, &nodes, failed)

	// Only sp-1 node should survive.
	assert.Equal(t, 1, len(nodes))
	assert.Assert(t, nodes["n-sp1"] != nil)
	assert.Equal(t, singleNodeReason(common.SuperpodMismatch), failed["n-sp2"])
	assert.Equal(t, singleNodeReason(common.SuperpodNodeOutside), failed["n-plain"])
}

// The hand-written inventory fixtures use the NVIDIA registration format and
// include both healthy and unhealthy devices.
func TestFilterSuperpodRejectsUnhealthyCapacity(t *testing.T) {
	resetSuperpodTestDevices(t)
	pod := makeGPUPod("worker", "superpod-health", "task", 1)
	pod.Labels[util.TaskIDLabel] = "task"
	pod.Labels[util.SuperpodTotalRequestLabel] = "4"
	pod.Annotations = map[string]string{util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicySuperpod.String()}
	pods := []*corev1.Pod{pod}
	for i := 1; i < 4; i++ {
		replica := pod.DeepCopy()
		replica.Name = fmt.Sprintf("worker-%d", i)
		replica.UID = types.UID(fmt.Sprintf("worker-%d-uid", i))
		pods = append(pods, replica)
	}
	s := schedulerWithPods(t, pods...)
	t.Cleanup(s.Stop)
	previousClient := client.KubeClient
	client.KubeClient = s.kubeClient
	t.Cleanup(func() { client.KubeClient = previousClient })
	s.superpodInformersSynced = true
	bad := makeNodeWithLabels("bad", map[string]string{util.SuperPodIDLabel: "bad-sp"})
	good := makeNodeWithLabels("good", map[string]string{util.SuperPodIDLabel: "good-sp"})
	bad.Annotations = map[string]string{nvidia.RegisterAnnos: `[{"id":"GPU-bad-0","count":10,"devmem":8192,"devcore":100,"type":"NVIDIA-Tesla T4","health":true},{"id":"GPU-bad-1","index":1,"count":10,"devmem":8192,"devcore":100,"type":"NVIDIA-Tesla T4"}]`}
	good.Annotations = map[string]string{nvidia.RegisterAnnos: `[{"id":"GPU-good-0","count":10,"devmem":8192,"devcore":100,"type":"NVIDIA-Tesla T4","health":true},{"id":"GPU-good-1","index":1,"count":10,"devmem":8192,"devcore":100,"type":"NVIDIA-Tesla T4","health":true},{"id":"GPU-good-2","index":2,"count":10,"devmem":8192,"devcore":100,"type":"NVIDIA-Tesla T4","health":true}]`}
	bad.Status.Allocatable = corev1.ResourceList{"hami.io/gpu": resource.MustParse("10")}
	good.Status.Allocatable = corev1.ResourceList{"hami.io/gpu": resource.MustParse("30")}
	s.nodeLister = newTestNodeLister(t, bad, good)
	backend := device.GetDevices()[nvidia.NvidiaGPUDevice]
	for _, node := range []*corev1.Node{bad, good} {
		infos, err := backend.GetNodeDevices(*node)
		assert.NilError(t, err)
		values := make([]device.DeviceInfo, 0, len(infos))
		for _, info := range infos {
			values = append(values, *info)
		}
		s.addNode(node.Name, &device.NodeInfo{ID: node.Name, Node: node, Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: values}})
	}
	names := []string{bad.Name, good.Name}
	for _, replica := range pods {
		result, err := s.Filter(extenderv1.ExtenderArgs{Pod: replica, NodeNames: &names})
		assert.NilError(t, err)
		assert.Assert(t, result.NodeNames != nil, "replica %s was not scheduled: %v", replica.Name, result.FailedNodes)
		assert.DeepEqual(t, *result.NodeNames, []string{good.Name})
		pi, ok := s.podManager.GetPod(replica)
		assert.Assert(t, ok, "replica %s has no reservation", replica.Name)
		assert.Equal(t, pi.NodeID, good.Name)
	}
}

func TestSuperpodReleasedAllocationDoesNotAnchorOrReserve(t *testing.T) {
	resetSuperpodTestDevices(t)
	resetQuotaManager(t)

	newTaskPod := func(name, taskID string) *corev1.Pod {
		pod := makeGPUPod(name, "default", taskID, 1)
		pod.UID = types.UID(name + "-uid")
		pod.Labels[util.TaskIDLabel] = taskID
		pod.Labels[util.SuperpodTotalRequestLabel] = "2"
		pod.Annotations = map[string]string{
			util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicySuperpod.String(),
		}
		return pod
	}

	a0 := newTaskPod("a-0", "task-a")
	a1 := newTaskPod("a-1", "task-a")
	b0 := newTaskPod("b-0", "task-b")

	s := schedulerWithPods(t, a0, b0)
	t.Cleanup(s.Stop)
	previousClient := client.KubeClient
	client.KubeClient = s.kubeClient
	t.Cleanup(func() { client.KubeClient = previousClient })

	node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp-1"})
	node.Status.Allocatable = corev1.ResourceList{corev1.ResourcePods: resource.MustParse("110")}
	s.superpodInformersSynced = true
	s.nodeLister = newTestNodeLister(t, node)
	s.addNode("n1", &device.NodeInfo{
		ID:   "n1",
		Node: node,
		Devices: map[string][]device.DeviceInfo{
			nvidia.NvidiaGPUDevice: {
				makeGPUDeviceInfo("n1-gpu0", 0, 1),
				makeGPUDeviceInfo("n1-gpu1", 1, 1),
			},
		},
	})
	names := []string{"n1"}

	// a-0 passes Filter on n1, then kube-scheduler gives up the cycle.
	got, err := s.Filter(extenderv1.ExtenderArgs{Pod: a0, NodeNames: &names})
	assert.NilError(t, err)
	assert.Assert(t, got.NodeNames != nil && len(*got.NodeNames) == 1)

	filtered, err := s.kubeClient.CoreV1().Pods("default").Get(context.Background(), "a-0", metav1.GetOptions{})
	assert.NilError(t, err)
	s.onUpdatePod(a0, filtered)
	failed := withSchedulingFailure(filtered, "Permit timeout")
	s.onUpdatePod(filtered, failed)

	// Keep the stale assigned-node annotation in the pod lister, simulating the
	// window before the cleanup patch reaches the informer.
	s.podLister = newTestPodLister(t, failed, b0)

	_, held := s.podManager.GetPod(failed)
	assert.Assert(t, !held, "allocation of a-0 should be released")
	assert.Assert(t, s.reservationReleased(failed))
	assert.Equal(t, "n1", failed.Annotations[util.AssignedNodeAnnotations])

	_, overall, _, err := s.getNodesUsage(nil, nil)
	assert.NilError(t, err)
	reservations, err := s.collectAnchoredTaskReservations(map[string]struct{}{"sp-1": {}}, *overall, b0)
	assert.NilError(t, err)
	assert.Equal(t, int64(0), reservations["sp-1"])

	got, err = s.Filter(extenderv1.ExtenderArgs{Pod: b0, NodeNames: &names})
	assert.NilError(t, err)
	assert.Assert(t, got.NodeNames != nil && len(*got.NodeNames) == 1, "b-0 should fit in sp-1 after a-0 was released, failed nodes: %v", got.FailedNodes)

	ctx := s.prepareSuperpodContext(a1, util.NodeSchedulerPolicySuperpod.String())
	assert.Assert(t, ctx != nil)
	assert.Assert(t, !ctx.TaskAnchored, "task-a should not be anchored by a released allocation, got superpods %v", ctx.Superpods)
}

func TestCountFittingPodsNumaBindMatchesFit(t *testing.T) {
	resetSuperpodTestDevices(t)
	nv := device.GetDevices()[nvidia.NvidiaGPUDevice]

	makeNumaNode := func(perNuma int) *NodeUsage {
		devices := make([]*device.DeviceUsage, 0, perNuma*2)
		for numa := range 2 {
			for idx := range perNuma {
				devices = append(devices, &device.DeviceUsage{
					ID:           fmt.Sprintf("n1-numa%d-gpu%d", numa, idx),
					Index:        uint(numa*perNuma + idx),
					Type:         nvidia.NvidiaGPUDevice,
					DeviceVendor: nvidia.NvidiaGPUDevice,
					Count:        1,
					Totalmem:     8000,
					Totalcore:    100,
					Numa:         numa,
					Health:       true,
				})
			}
		}
		return makeNodeUsageMultiDevices("n1", nil, devices)
	}

	for _, tc := range []struct {
		name     string
		perNuma  int
		numaBind string
		wantFit  int64
	}{
		{name: "1+1 equal GPUs across NUMA with numa-bind", perNuma: 1, numaBind: "true", wantFit: 0},
		{name: "3+3 equal GPUs across NUMA with numa-bind", perNuma: 3, numaBind: "true", wantFit: 2},
		{name: "3+3 equal GPUs across NUMA without numa-bind", perNuma: 3, numaBind: "false", wantFit: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := makeGPUPod("numa-pod", "default", "task-numa", 2)
			pod.Annotations = map[string]string{nvidia.NumaBind: tc.numaBind}
			pod.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
				"hami.io/gpu": *resource.NewQuantity(2, resource.BinarySI),
			}
			requests, err := device.Resourcereqs(pod)
			assert.NilError(t, err)

			fitNode := makeNumaNode(tc.perNuma)
			fitDevices := make([]*device.DeviceUsage, len(fitNode.Devices.DeviceLists))
			for i, ds := range fitNode.Devices.DeviceLists {
				fitDevices[i] = ds.Device
			}
			var fitted int64
			for {
				ok, selected, reason := nv.Fit(fitDevices, requests[0][nvidia.NvidiaGPUDevice], pod, fitNode.NodeInfo, &device.PodDevices{})
				if !ok {
					if tc.perNuma == 1 && tc.numaBind == "true" {
						assert.Assert(t, common.ParseReason(reason)[common.NumaNotFit] > 0, "expected NumaNotFit, got %q", reason)
					}
					break
				}
				for _, ctrDev := range selected[nvidia.NvidiaGPUDevice] {
					for _, d := range fitDevices {
						if d.ID == ctrDev.UUID {
							assert.NilError(t, nv.AddResourceUsage(pod, d, &ctrDev))
						}
					}
				}
				fitted++
			}
			assert.Equal(t, fitted, tc.wantFit)

			got := (&Scheduler{}).countFittingPods(makeNumaNode(tc.perNuma), pod, requests, math.MaxInt64)
			assert.Equal(t, got, fitted, "countFittingPods must match sequential Fit capacity")
		})
	}
}
