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
	"context"
	"errors"
	"io"
	"math"
	"os"
	"strconv"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/klog/v2"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// Regression cases for #3830. Several fail on master on purpose.
// The default fixture has two GPUs with one share each.
func review3830Scheduler(t *testing.T, pods ...*corev1.Pod) *Scheduler {
	t.Helper()
	klog.LogToStderr(false)
	klog.SetOutput(io.Discard)
	t.Cleanup(func() { klog.SetOutput(os.Stderr); klog.LogToStderr(true) })
	resetSuperpodTestDevices(t)
	resetQuotaManager(t)
	previousPolicy := config.NodeSchedulerPolicy
	config.NodeSchedulerPolicy = "binpack"
	t.Cleanup(func() { config.NodeSchedulerPolicy = previousPolicy })
	node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp-1"})
	node.Status.Allocatable = corev1.ResourceList{corev1.ResourcePods: resource.MustParse("110")}
	s := schedulerWithPods(t, pods...)
	previousClient := client.KubeClient
	client.KubeClient = s.kubeClient
	t.Cleanup(func() { client.KubeClient = previousClient })
	t.Cleanup(s.Stop)
	s.superpodInformersSynced = true
	s.nodeLister = newTestNodeLister(t, node)
	s.addNode("n1", &device.NodeInfo{ID: "n1", Node: node, Devices: map[string][]device.DeviceInfo{
		nvidia.NvidiaGPUDevice: {makeGPUDeviceInfo("n1-gpu0", 0, 1), makeGPUDeviceInfo("n1-gpu1", 1, 1)},
	}})
	return s
}

func review3830Pod(name, namespace, task, total, policy string) *corev1.Pod {
	p := makeGPUPod(name, namespace, "", 1)
	p.Labels[util.TaskIDLabel] = task
	if total != "" {
		p.Labels[util.SuperpodTotalRequestLabel] = total
	}
	if policy != "" {
		p.Annotations = map[string]string{util.NodeSchedulerPolicyAnnotationKey: policy}
	}
	return p
}

func review3830Filter(t *testing.T, s *Scheduler, p *corev1.Pod) *extenderv1.ExtenderFilterResult {
	t.Helper()
	names := []string{"n1"}
	got, err := s.Filter(extenderv1.ExtenderArgs{Pod: p, NodeNames: &names})
	if err != nil {
		t.Fatalf("Filter: %v", err)
	}
	return got
}

func review3830Admit(t *testing.T, s *Scheduler, p *corev1.Pod) *corev1.Pod {
	t.Helper()
	got := review3830Filter(t, s, p)
	if got.NodeNames == nil || len(*got.NodeNames) != 1 {
		t.Fatalf("setup Filter rejected pod: %+v", got)
	}
	if _, ok := s.podManager.GetPod(p); !ok {
		t.Fatal("successful Filter did not retain its actual allocation")
	}
	live, err := s.kubeClient.CoreV1().Pods(p.Namespace).Get(context.Background(), p.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if live.Annotations[util.AllocationIDAnnotation] == "" {
		t.Fatal("Filter did not persist allocation identity")
	}
	return live
}

func review3830Reservations(t *testing.T, s *Scheduler) (int64, map[string]*NodeUsage) {
	t.Helper()
	_, overall, _, err := s.getNodesUsage(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.collectAnchoredTaskReservations(map[string]struct{}{"sp-1": {}}, *overall, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r["sp-1"], *overall
}

// Actual Filter admits the ordinary holder without performing superpod admission.
func TestReview3830PolicylessPodCannotReserveFutureReplicas(t *testing.T) {
	holder := review3830Pod("ordinary", "team-a", "other", "1000000", "")
	incoming := review3830Pod("incoming", "team-b", "job", "1", "superpod")
	s := review3830Scheduler(t, holder, incoming)
	review3830Admit(t, s, holder)
	r, _ := review3830Reservations(t, s)
	got := review3830Filter(t, s, incoming)
	t.Logf("ordinary holder reservation=%d; incoming failed=%v", r, got.FailedNodes)
	if got.NodeNames == nil || len(*got.NodeNames) != 1 {
		t.Errorf("ordinary holder blocked one physically free GPU: %v", got.FailedNodes)
	}
}

// Both tasks really pass Filter with total=1. The subsequent mutable-label
// updates demonstrate that extreme totals do not require synthetic placement.
func TestReview3830ReservationOverflowCannotIncreaseCapacity(t *testing.T) {
	h1 := review3830Pod("one", "team-a", "one", "1", "superpod")
	h2 := review3830Pod("two", "team-a", "two", "1", "superpod")
	incoming := review3830Pod("incoming", "team-b", "job", "1", "superpod")
	s := review3830Scheduler(t, h1, h2, incoming)
	node, err := s.nodeLister.Get("n1")
	if err != nil {
		t.Fatal(err)
	}
	s.addNode("n1", &device.NodeInfo{ID: "n1", Node: node, Devices: map[string][]device.DeviceInfo{
		nvidia.NvidiaGPUDevice: {makeGPUDeviceInfo("n1-gpu0", 0, 1), makeGPUDeviceInfo("n1-gpu1", 1, 1), makeGPUDeviceInfo("n1-gpu2", 2, 1)},
	}})
	live1 := review3830Admit(t, s, h1)
	live2 := review3830Admit(t, s, h2)
	updated := make([]*corev1.Pod, 0, 3)
	for _, live := range []*corev1.Pod{live1, live2} {
		p := live.DeepCopy()
		p.Labels[util.SuperpodTotalRequestLabel] = strconv.FormatInt(math.MaxInt64, 10)
		s.onUpdatePod(live, p)
		updated = append(updated, p)
	}
	s.podLister = newTestPodLister(t, append(updated, incoming)...)
	r, _ := review3830Reservations(t, s)
	cap, err := s.collectSuperpodCapacities(map[string]struct{}{"sp-1": {}}, incoming)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("two real Filter admissions followed by label updates: reservation=%d; computed available=%d; physically free GPUs=1", r, cap["sp-1"])
	if r < 0 {
		t.Errorf("reservation wrapped below zero: %d", r)
	}
	if cap["sp-1"] > 1 {
		t.Errorf("reservation created capacity: %d > 1", cap["sp-1"])
	}
}

func TestReview3830RecordedTotalSurvivesLabelEdit(t *testing.T) {
	holder := review3830Pod("holder", "team-a", "job", "2", "superpod")
	s := review3830Scheduler(t, holder)
	live := review3830Admit(t, s, holder)
	before, _ := review3830Reservations(t, s)
	updated := live.DeepCopy()
	updated.Labels[util.SuperpodTotalRequestLabel] = "1000000"
	s.podLister = newTestPodLister(t, updated)
	s.onUpdatePod(live, updated)
	after, _ := review3830Reservations(t, s)
	t.Logf("actual Filter admitted total=2; outstanding before=%d after label edit=%d", before, after)
	if before != 1 {
		t.Fatalf("bad positive control: before=%d", before)
	}
	if after != before {
		t.Errorf("editable label rewrote a completed decision: before=%d after=%d", before, after)
	}
}

func TestReview3830RecordedTotalSurvivesDefaultPolicyChange(t *testing.T) {
	holder := review3830Pod("holder", "team-a", "job", "2", "")
	s := review3830Scheduler(t, holder)
	config.NodeSchedulerPolicy = "superpod"
	review3830Admit(t, s, holder)
	before, _ := review3830Reservations(t, s)
	config.NodeSchedulerPolicy = "binpack"
	after, _ := review3830Reservations(t, s)
	t.Logf("outstanding before default-policy change=%d after=%d", before, after)
	if before != 1 || after != 1 {
		t.Errorf("completed decision changed with default policy: before=%d after=%d", before, after)
	}
}

func TestReview3830PendingSiblingCannotChangeReservation(t *testing.T) {
	holder := review3830Pod("holder", "team-a", "job", "2", "superpod")
	s := review3830Scheduler(t, holder)
	live := review3830Admit(t, s, holder)
	pending := review3830Pod("pending", "team-a", "job", "1000000", "superpod")
	s.podLister = newTestPodLister(t, live, pending)
	_, overall := review3830Reservations(t, s)
	iterations := 4096
	if raw := os.Getenv("HAMI_REVIEW_ITERATIONS"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			iterations = n
		}
	}
	histogram := map[int64]int{}
	for range iterations {
		r, err := s.collectAnchoredTaskReservations(map[string]struct{}{"sp-1": {}}, overall, nil)
		if err != nil {
			t.Fatal(err)
		}
		histogram[r["sp-1"]]++
	}
	t.Logf("same unchanged snapshot; iterations=%d reservation histogram=%v", iterations, histogram)
	if histogram[1] != iterations {
		t.Errorf("unplaced sibling selected as admission authority: %v", histogram)
	}
}

func TestReview3830JoiningUncheckedAnchorValidatesOutstandingDemand(t *testing.T) {
	for _, tc := range []struct {
		total string
		fits  bool
	}{{"2", true}, {"3", false}, {"1000000", false}} {
		t.Run("total_"+tc.total, func(t *testing.T) {
			holder := review3830Pod("holder", "team-a", "job", "", "")
			incoming := review3830Pod("incoming", "team-a", "job", tc.total, "superpod")
			s := review3830Scheduler(t, holder, incoming)
			review3830Admit(t, s, holder)
			got := review3830Filter(t, s, incoming)
			fits := got.NodeNames != nil && len(*got.NodeNames) == 1
			t.Logf("unchecked placed=1; free=1; requested total=%s; accepted=%v; failures=%v", tc.total, fits, got.FailedNodes)
			if fits != tc.fits {
				t.Errorf("outstanding-demand decision: accepted=%v want=%v", fits, tc.fits)
			}
		})
	}
}

// Real admissions in different namespaces must remain distinct even when taskid matches.
func TestReview3830ValidReservationStillProtectsOtherNamespace(t *testing.T) {
	holder := review3830Pod("holder", "team-a", "job", "2", "superpod")
	incoming := review3830Pod("incoming", "team-b", "job", "1", "superpod")
	s := review3830Scheduler(t, holder, incoming)
	review3830Admit(t, s, holder)
	r, _ := review3830Reservations(t, s)
	got := review3830Filter(t, s, incoming)
	t.Logf("valid outstanding reservation=%d; other namespace failed=%v", r, got.FailedNodes)
	if r != 1 || got.FailedNodes["n1"] != common.SuperpodInsufficientCapacity {
		t.Errorf("valid reservation was lost or namespaces conflated: r=%d result=%+v", r, got)
	}
}

func TestReview3830FailedFilterLeavesNoAdmissionReservation(t *testing.T) {
	holder := review3830Pod("holder", "team-a", "job", "2", "superpod")
	s := review3830Scheduler(t, holder)
	cs, ok := s.kubeClient.(*fake.Clientset)
	if !ok {
		t.Fatalf("expected fake clientset, got %T", s.kubeClient)
	}
	cs.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("injected patch failure")
	})
	names := []string{"n1"}
	_, err := s.Filter(extenderv1.ExtenderArgs{Pod: holder, NodeNames: &names})
	if err == nil {
		t.Fatal("injected patch failure not observed")
	}
	if _, ok := s.podManager.GetPod(holder); ok {
		t.Error("failed Filter left a local allocation")
	}
	r, _ := review3830Reservations(t, s)
	if r != 0 {
		t.Errorf("failed Filter left reservation=%d", r)
	}
}
