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

package scheduler

import (
	"fmt"
	"io"
	"math/rand"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

func scaleTopologyNodes(n int) []*corev1.Node {
	nodes := make([]*corev1.Node, n)
	for i := range nodes {
		rack := i / 8
		super := rack / 8
		nodes[i] = &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("node%d", i),
			Labels: map[string]string{
				"test-tier-1": fmt.Sprintf("rack-%d", rack),
				"test-tier-2": fmt.Sprintf("super-%d", super),
				"test-tier-3": "fabric",
			},
		}}
	}
	return nodes
}

func quietSchedulerLogs(t *testing.T) {
	t.Helper()
	klog.LogToStderr(false)
	klog.SetOutput(io.Discard)
	t.Cleanup(func() {
		klog.SetOutput(os.Stderr)
		klog.LogToStderr(true)
	})
}

func occupyGPU(c *gangCluster, pod *corev1.Pod, node string, gpu int) {
	c.t.Helper()
	pod.Spec.NodeName = node
	require.NoError(c.t, c.pods.Update(pod))
	require.True(c.t, c.s.podManager.AddPod(pod, node, device.PodDevices{
		nvidia.NvidiaGPUDevice: {{{UUID: fmt.Sprintf("%s-gpu-%d", node, gpu), Type: nvidia.NvidiaGPUDevice, Usedmem: 100, Usedcores: 100, Slots: 1}}},
	}))
}

func TestGangFirstFilter500Nodes(t *testing.T) {
	quietSchedulerLogs(t)
	nodes := scaleTopologyNodes(500)
	for _, size := range []int{2, 8, 16} {
		cluster := newGangCluster(t, nodes, 8)
		gang := cluster.gang(fmt.Sprintf("wide-%d", size), size, 2, 100)
		start := time.Now()
		node, errMsg := cluster.result(gang[0])
		elapsed := time.Since(start)
		t.Logf("first Filter of a %d-member gang on 500 nodes took %s, node=%q err=%q", size, elapsed, node, errMsg)
		require.NotEmpty(t, node, "the first member of a %d-member gang must fit on an idle 500-node fabric", size)
		require.Less(t, elapsed, 5*time.Second, "first Filter of a %d-member gang on 500 nodes took %s; the earlier measurement was 2 to 5 seconds", size, elapsed)
	}
}

func TestGangBinpackHeterogeneousFitsOnPartialNode(t *testing.T) {
	quietSchedulerLogs(t)
	c := newGangCluster(t, scaleTopologyNodes(11), 3)
	fillPartialSeed183(c)
	gang := binpackGang(c, "g-binpack", []int64{50, 50, 100})
	require.True(t, rackSequentialFits(c, "rack-0", gang), "binpack must pack 50+50+100 onto node7")
	node, errMsg := c.result(gang[0])
	require.NotEmpty(t, node, "a binpack gang that sequential Fit can host must pass Filter, err=%q", errMsg)
	require.Equal(t, "node7", node)
}

func TestGangMixedClusterFitsAreAccepted(t *testing.T) {
	quietSchedulerLogs(t)
	trials := 6400
	if testing.Short() {
		trials = 200
	}
	falseRejects := 0
	checked := 0
	for seed := 1; seed <= trials; seed++ {
		rng := rand.New(rand.NewSource(int64(seed)))
		nodeCount := 8 + rng.Intn(9)
		gpus := 2 + rng.Intn(3)
		c := newGangCluster(t, scaleTopologyNodes(nodeCount), gpus)

		slots := make([][2]int, 0, nodeCount*gpus)
		for i := 0; i < nodeCount; i++ {
			for g := 0; g < gpus; g++ {
				slots = append(slots, [2]int{i, g})
			}
		}
		rng.Shuffle(len(slots), func(i, j int) { slots[i], slots[j] = slots[j], slots[i] })
		size := 2 + rng.Intn(3)
		leave := size + rng.Intn(2)
		if leave > len(slots) {
			leave = len(slots)
		}
		occupied := 0
		for _, slot := range slots[leave:] {
			occupyGPU(c, c.pod(fmt.Sprintf("occ-%d-%d-%d", seed, slot[0], slot[1]), "", 0, 0, 100), c.nodeNames[slot[0]], slot[1])
			occupied++
		}

		cores := make([]int64, size)
		gang := make([]*corev1.Pod, size)
		group := fmt.Sprintf("g-%d", seed)
		binpack := rng.Intn(2) == 0
		for i := range gang {
			cores[i] = 50
			if rng.Intn(2) == 0 {
				cores[i] = 100
			}
			gang[i] = c.pod(fmt.Sprintf("%s-%d", group, i), group, size, 1, cores[i])
			if binpack {
				gang[i].Annotations[util.GPUSchedulerPolicyAnnotationKey] = util.GPUSchedulerPolicyBinpack.String()
				require.NoError(t, c.pods.Update(gang[i]))
			}
		}
		node, errMsg := c.result(gang[0])
		if node != "" {
			continue
		}
		if !anyRackSequentialFits(c, gang) {
			continue
		}
		checked++
		falseRejects++
		t.Logf("seed %d: gang size=%d cores=%v binpack=%v nodes=%d gpus=%d occupied=%d rejected (%s) but sequential Fit can still place the gang in one rack",
			seed, size, cores, binpack, nodeCount, gpus, occupied, errMsg)
	}
	t.Logf("found %d sequential-fit rejects out of %d trials, false rejects=%d", checked, trials, falseRejects)
	require.Zero(t, falseRejects, "a gang that sequential Fit can still host in one rack must not be rejected")
}

func fillPartialSeed183(c *gangCluster) {
	c.t.Helper()
	for i, node := range c.nodeNames {
		free := map[int]bool{}
		if node == "node7" {
			free[1], free[2] = true, true
		}
		if node == "node10" {
			free[1] = true
		}
		for g := 0; g < 3; g++ {
			if free[g] {
				continue
			}
			occupyGPU(c, c.pod(fmt.Sprintf("occ-%d-%d", i, g), "", 0, 0, 100), node, g)
		}
	}
}

func binpackGang(c *gangCluster, group string, cores []int64) []*corev1.Pod {
	c.t.Helper()
	gang := make([]*corev1.Pod, len(cores))
	for i, core := range cores {
		gang[i] = c.pod(fmt.Sprintf("%s-%d", group, i), group, len(cores), 1, core)
		gang[i].Annotations[util.GPUSchedulerPolicyAnnotationKey] = util.GPUSchedulerPolicyBinpack.String()
		require.NoError(c.t, c.pods.Update(gang[i]))
		live, err := c.api.CoreV1().Pods("default").Get(c.t.Context(), gang[i].Name, metav1.GetOptions{})
		require.NoError(c.t, err)
		live.Annotations = gang[i].Annotations
		_, err = c.api.CoreV1().Pods("default").Update(c.t.Context(), live, metav1.UpdateOptions{})
		require.NoError(c.t, err)
	}
	return gang
}

func anyRackSequentialFits(c *gangCluster, gang []*corev1.Pod) bool {
	c.t.Helper()
	racks := map[string]struct{}{}
	for _, node := range c.nodes {
		racks[node.Labels["test-tier-1"]] = struct{}{}
	}
	for rack := range racks {
		if rackSequentialFits(c, rack, gang) {
			return true
		}
	}
	return false
}

func rackSequentialFits(c *gangCluster, rack string, gang []*corev1.Pod) bool {
	c.t.Helper()
	names := make([]string, 0)
	for _, node := range c.nodes {
		if node.Labels["test-tier-1"] == rack {
			names = append(names, node.Name)
		}
	}
	if len(names) == 0 || len(gang) == 0 {
		return false
	}
	usage, _, _, err := c.s.nodesUsageFrom(&names, gang[0], c.s.podManager.ListPodsInfo(), nil)
	require.NoError(c.t, err)
	copies := make(map[string]*NodeUsage, len(names))
	for _, name := range names {
		if (*usage)[name] != nil {
			copies[name] = (*usage)[name].DeepCopy()
		}
	}
	for _, pod := range gang {
		reqs, err := device.Resourcereqs(pod)
		require.NoError(c.t, err)
		weights, err := util.GetDeviceScoringWeightsByPod(pod)
		require.NoError(c.t, err)
		placed := false
		for _, name := range names {
			if copies[name] == nil {
				continue
			}
			sim := copies[name].DeepCopy()
			result := c.s.scoreNode(name, sim, reqs, pod, resolveNodeSchedulerPolicy(pod), resolvePreferredNodeAffinity(pod), weights)
			if result.err != nil || result.score == nil {
				continue
			}
			copies[name] = sim
			placed = true
			break
		}
		if !placed {
			return false
		}
	}
	return true
}
