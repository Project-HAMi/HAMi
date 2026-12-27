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
	"slices"
	"testing"
	"time"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/remotegpu"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// Fit reads who holds a remote card from the fleet and not from the node usage,
// so Preempt has to leave its victims out of both.
func TestRemoteGPU_PreemptFreesTheCardsOfItsVictims(t *testing.T) {
	holder := func(name, node string, priority int32, mem, cores int64) *corev1.Pod {
		pod := remoteGPUPod(name, 1, mem)
		pod.Spec.NodeName, pod.Spec.Priority = node, &priority
		pod.Annotations = map[string]string{
			util.AssignedNodeAnnotations: node,
			remotegpu.AllocatedAnnos: device.EncodePodSingleDevice(device.PodSingleDevice{
				{{UUID: "gpu-a/GPU-a", Type: remotegpu.RemoteGPUCommonWord, Usedmem: mem, Usedcores: cores}},
			}),
		}
		return pod
	}
	for _, tc := range []struct {
		name    string
		mem     int64 // what the preemptor asks for, 0 for a whole card
		holders []*corev1.Pod
		want    []string // victims on cpu-1, nil if the node is left out
	}{
		{"whole card", 0, []*corev1.Pod{holder("low", "cpu-1", 10, 40000, 100)}, []string{"uid-low"}},
		{"only the least important share", 20000, []*corev1.Pod{
			holder("mid", "cpu-1", 500, 20000, 0), holder("low", "cpu-1", 10, 20000, 0),
		}, []string{"uid-low"}},
		{"every share for a whole card", 0, []*corev1.Pod{
			holder("mid", "cpu-1", 500, 20000, 0), holder("low", "cpu-1", 10, 20000, 0),
		}, []string{"uid-mid", "uid-low"}},
		{"holder of a higher priority", 0, []*corev1.Pod{holder("high", "cpu-1", 2000, 40000, 100)}, nil},
		{"holder on another client node", 0, []*corev1.Pod{holder("far", "cpu-2", 10, 40000, 100)}, nil},
		{"share on another client node", 0, []*corev1.Pod{
			holder("low", "cpu-1", 10, 20000, 0), holder("far", "cpu-2", 10, 20000, 0),
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := lupineServerNode("gpu-a", "127.0.0.1", []*device.DeviceInfo{fleetGPU("GPU-a", 40000)})
			cpu1, cpu2 := gpulessNode("cpu-1"), gpulessNode("cpu-2")
			pod, priority := remoteGPUPod("urgent", 1, tc.mem), int32(1000)
			pod.Spec.Priority = &priority
			objects := []runtime.Object{server, cpu1, cpu2, pod}
			for _, h := range tc.holders {
				objects = append(objects, h)
			}
			setupRemoteGPUScheduler(t, objects...)
			previousLib := remotegpu.RemoteGPULibImage
			remotegpu.RemoteGPULibImage = "hami:test" // lets pods share a card
			t.Cleanup(func() { remotegpu.RemoteGPULibImage = previousLib })
			s := remoteGPUBindScheduler(t, []*corev1.Node{server, cpu1, cpu2}, append(tc.holders, pod)...)
			withBudgets(t, s)
			for _, h := range tc.holders {
				s.onAddPod(h)
			}
			filter := func() *extenderv1.ExtenderFilterResult {
				res, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &[]string{cpu1.Name}})
				assert.NilError(t, err)
				return res
			}
			assert.Assert(t, filter().NodeNames == nil, "the card is taken")

			res, err := s.Preempt(extenderv1.ExtenderPreemptionArgs{
				Pod:                   pod,
				NodeNameToMetaVictims: map[string]*extenderv1.MetaVictims{cpu1.Name: {}},
			})
			assert.NilError(t, err)
			answer, kept := res.NodeNameToMetaVictims[cpu1.Name]
			assert.Equal(t, kept, tc.want != nil, "cpu-1 must be in the answer only if evicting there helps")
			if !kept {
				return
			}
			var got []string
			for _, victim := range answer.Pods {
				got = append(got, victim.UID)
			}
			assert.DeepEqual(t, got, tc.want)

			// The simulation changes nothing: the card is free only once the
			// victims are really gone.
			assert.Assert(t, filter().NodeNames == nil, "the victims still hold the card")
			for _, h := range tc.holders {
				if slices.Contains(got, string(h.UID)) {
					assert.NilError(t, client.KubeClient.CoreV1().Pods(h.Namespace).Delete(t.Context(), h.Name, metav1.DeleteOptions{}))
					s.onDelPod(h)
				}
			}
			time.Sleep(1100 * time.Millisecond) // the pool's limit on forced refreshes
			placed := filter()
			assert.Assert(t, placed.NodeNames != nil, "%v", placed.FailedNodes)
			assert.DeepEqual(t, *placed.NodeNames, []string{cpu1.Name})
		})
	}
}

// Every client node offers the same remote cards, so what a preemption frees
// for the nominated pod must not go to a less important pod on another node.
func TestRemoteGPU_NominatedPodKeepsItsCardOnEveryNode(t *testing.T) {
	const card = 40000
	for _, tc := range []struct {
		name          string
		mem           int64 // what the nominated pod asks for, 0 for a whole card
		far           int64 // what a pod on cpu-2 holds, if any
		priority      int32
		other         int64 // what the other pod asks for
		wantOther     bool
		wantNominated bool
	}{
		{name: "whole card", priority: 10, wantNominated: true},
		{name: "same priority", priority: 1000, wantNominated: true},
		{name: "higher priority", priority: 2000, wantOther: true},
		{name: "share next to another pod does not fit", mem: 20000, far: 10000, priority: 10, other: 15000, wantNominated: true},
		{name: "share next to another pod fits", mem: 20000, far: 10000, priority: 10, other: 10000, wantOther: true, wantNominated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := lupineServerNode("gpu-a", "127.0.0.1", []*device.DeviceInfo{fleetGPU("GPU-a", card)})
			cpu1, cpu2 := gpulessNode("cpu-1"), gpulessNode("cpu-2")
			withPriority := func(pod *corev1.Pod, priority int32) *corev1.Pod {
				pod.Spec.Priority = &priority
				return pod
			}
			holder := func(name, node string, mem int64) *corev1.Pod {
				pod := withPriority(remoteGPUPod(name, 1, mem), 10)
				pod.Spec.NodeName = node
				pod.Annotations = map[string]string{
					util.AssignedNodeAnnotations: node,
					remotegpu.AllocatedAnnos: device.EncodePodSingleDevice(device.PodSingleDevice{
						{{UUID: "gpu-a/GPU-a", Type: remotegpu.RemoteGPUCommonWord, Usedmem: mem}},
					}),
				}
				return pod
			}
			urgent := withPriority(remoteGPUPod("urgent", 1, tc.mem), 1000)
			urgent.Status.NominatedNodeName = cpu1.Name
			other := withPriority(remoteGPUPod("other", 1, tc.other), tc.priority)
			victim := holder("victim", cpu1.Name, card-tc.far)
			pods := []*corev1.Pod{urgent, other, victim}
			if tc.far > 0 {
				pods = append(pods, holder("far", cpu2.Name, tc.far))
			}
			objects := []runtime.Object{server, cpu1, cpu2}
			for _, pod := range pods {
				objects = append(objects, pod)
			}
			setupRemoteGPUScheduler(t, objects...)
			previousLib := remotegpu.RemoteGPULibImage
			remotegpu.RemoteGPULibImage = "hami:test" // lets pods share a card
			t.Cleanup(func() { remotegpu.RemoteGPULibImage = previousLib })
			s := remoteGPUBindScheduler(t, []*corev1.Node{server, cpu1, cpu2}, pods...)
			withBudgets(t, s)
			for _, pod := range pods[2:] {
				s.onAddPod(pod)
			}
			fits := func(pod *corev1.Pod, node string) bool {
				res, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &[]string{node}})
				assert.NilError(t, err)
				return res.NodeNames != nil
			}
			res, err := s.Preempt(extenderv1.ExtenderPreemptionArgs{
				Pod: urgent, NodeNameToMetaVictims: map[string]*extenderv1.MetaVictims{cpu1.Name: {}},
			})
			assert.NilError(t, err)
			assert.Equal(t, len(res.NodeNameToMetaVictims[cpu1.Name].Pods), 1)
			assert.NilError(t, client.KubeClient.CoreV1().Pods(victim.Namespace).Delete(t.Context(), victim.Name, metav1.DeleteOptions{}))
			s.onDelPod(victim)
			time.Sleep(1100 * time.Millisecond) // the pool's limit on forced refreshes

			assert.Equal(t, fits(other, cpu2.Name), tc.wantOther)
			assert.Equal(t, fits(urgent, cpu1.Name), tc.wantNominated)
		})
	}
}
