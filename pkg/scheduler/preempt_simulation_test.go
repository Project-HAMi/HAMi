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
	"math/rand"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	k8stypes "k8s.io/apimachinery/pkg/types"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
)

func comparePreemptionModes(t *testing.T, s *Scheduler, pod *corev1.Pod, node string, pods []*device.PodInfo, proposed *extenderv1.MetaVictims, budgets *disruptionBudgets) {
	t.Helper()
	requests, err := device.Resourcereqs(pod)
	if err != nil {
		t.Fatal(err)
	}
	a, ad, av, af := s.selectVictimsMode(pod, requests, node, pods, proposed, budgets, false)
	b, bd, bv, bf := s.selectVictimsMode(pod, requests, node, pods, proposed, budgets, true)
	if !reflect.DeepEqual(a, b) || !reflect.DeepEqual(ad, bd) || av != bv || af != bf {
		t.Fatalf("reference: %v %v %d %t; incremental: %v %v %d %t", a, ad, av, af, b, bd, bv, bf)
	}
}

func TestPreemptionSimulationDifferential(t *testing.T) {
	s, pod := devicePreemptor(t)
	r := rand.New(rand.NewSource(19))
	for iteration := range 100 {
		pod.Spec.Containers[0].Resources.Limits[moveMem] = *resource.NewQuantity(int64(1000+r.Intn(6000)), resource.DecimalSI)
		var pods []*device.PodInfo
		for i := range 1 + r.Intn(20) {
			p := trackedOn(moveNodeX, fmt.Sprintf("victim-%d", i), int32(r.Intn(999)))
			p.Devices[nvidia.NvidiaGPUDevice][0][0].Usedmem = int64(100 + r.Intn(2000))
			if i%2 == 0 {
				p.Labels = map[string]string{"app": "protected"}
			}
			pods = append(pods, p)
		}
		proposed := &extenderv1.MetaVictims{}
		if len(pods) > 2 && iteration%2 == 0 {
			proposed.Pods = append(proposed.Pods, &extenderv1.MetaPod{UID: string(pods[0].UID)})
		}
		budgets := newDisruptionBudgets([]*policyv1.PodDisruptionBudget{budgetFor("protected", int32(iteration%3))})
		comparePreemptionModes(t, s, pod, moveNodeX, pods, proposed, budgets)
	}
}

func TestPreemptionSimulationFallbacks(t *testing.T) {
	s, pod := devicePreemptor(t)
	requests, err := device.Resourcereqs(pod)
	if err != nil {
		t.Fatal(err)
	}
	addMigCard(s)
	mig := []*device.PodInfo{onMigSlice("one", 10, 0), onMigSlice("two", 20, 2)}
	if s.newPreemptionSimulation(pod, requests, migNode, mig, map[k8stypes.UID]struct{}{}) != nil {
		t.Fatal("MIG must fall back")
	}
	comparePreemptionModes(t, s, pod, migNode, mig, &extenderv1.MetaVictims{}, newDisruptionBudgets(nil))
	p := trackedOn(moveNodeX, "overlap", 10)
	duplicate := reservationFor(p.Pod, moveNodeX, plannedDevices{devices: p.Devices})
	pods := []*device.PodInfo{p, duplicate}
	if s.newPreemptionSimulation(pod, requests, moveNodeX, pods, map[k8stypes.UID]struct{}{}) != nil {
		t.Fatal("overlap must fall back")
	}
	comparePreemptionModes(t, s, pod, moveNodeX, pods, &extenderv1.MetaVictims{}, newDisruptionBudgets(nil))
}

func TestPreemptionSimulationIsolation(t *testing.T) {
	s, pod := devicePreemptor(t)
	pods := []*device.PodInfo{trackedOn(moveNodeX, "first", 10), trackedOn(moveNodeX, "second", 20)}
	requests, err := device.Resourcereqs(pod)
	if err != nil {
		t.Fatal(err)
	}
	gone := map[k8stypes.UID]struct{}{pods[0].UID: {}, pods[1].UID: {}}
	beforePod := pod.DeepCopy()
	beforeVictim := pods[0].DeepCopy()
	beforeDevices := pods[0].Devices.DeepCopy()
	beforeNode, err := s.GetNode(moveNodeX)
	if err != nil {
		t.Fatal(err)
	}
	sim := s.newPreemptionSimulation(pod, requests, moveNodeX, pods, gone)
	if sim == nil {
		t.Fatal("ordinary NVIDIA scenario unexpectedly fell back")
	}
	original := sim.usage.DeepCopy()
	rollback := sim.restore(pods[0])
	sim.fit()
	rollback()
	afterNode, err := s.GetNode(moveNodeX)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(original, sim.usage) || !reflect.DeepEqual(beforePod, pod) || !reflect.DeepEqual(beforeVictim, pods[0].Pod) || !reflect.DeepEqual(beforeDevices, pods[0].Devices) || !reflect.DeepEqual(beforeNode, afterNode) {
		t.Fatal("simulation or rollback mutated its input")
	}
}

func TestPreemptionSimulationRefreshesChangedNode(t *testing.T) {
	s, pod := devicePreemptor(t)
	requests, err := device.Resourcereqs(pod)
	if err != nil {
		t.Fatal(err)
	}
	sim := s.newPreemptionSimulation(pod, requests, moveNodeX, nil, nil)
	if sim == nil {
		t.Fatal("expected incremental simulation")
	}
	_, fits, current := sim.fitIfCurrent(nil, nil)
	if !fits || !current {
		t.Fatal("expected initial fit on cached node")
	}
	updated := testNodeInfo(moveNodeX, 1)
	updated.Devices[nvidia.NvidiaGPUDevice][0].Devmem = 500
	done := make(chan struct{})
	go func() { s.addNode(moveNodeX, updated); close(done) }()
	<-done
	got, fits, current := sim.fitIfCurrent(nil, nil)
	expected, expectedFits := s.fitsWithout(pod, requests, moveNodeX, nil, nil)
	if current || fits || fits != expectedFits || !reflect.DeepEqual(got, expected) {
		t.Fatalf("changed node: current=%v fit=%v reference=%v", current, fits, expectedFits)
	}
}
