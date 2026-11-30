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
	"strings"
	"testing"
	"time"

	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/expfmt"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"
)

// recordedEvents returns the events recorder has got so far.
func recordedEvents(recorder *record.FakeRecorder) []string {
	var events []string
	for {
		select {
		case event := <-recorder.Events:
			events = append(events, event)
		default:
			return events
		}
	}
}

// Preempt counts every request by its result, and observes how long the
// answer took. It tells the pod about an answer that cannot help it, or that
// adds victims.
func Test_Preempt_RecordsResult(t *testing.T) {
	on := func(pod *corev1.Pod, nodes ...string) extenderv1.ExtenderPreemptionArgs {
		args := extenderv1.ExtenderPreemptionArgs{Pod: pod, NodeNameToMetaVictims: map[string]*extenderv1.MetaVictims{}}
		for _, node := range nodes {
			args.NodeNameToMetaVictims[node] = &extenderv1.MetaVictims{}
		}
		return args
	}
	tests := []struct {
		name string
		// request prepares a scheduler, and returns it with the request.
		request    func(t *testing.T) (*Scheduler, extenderv1.ExtenderPreemptionArgs)
		wantErr    string
		wantLabels string
		wantEvents []string
	}{
		{
			name: "victims are added",
			request: func(t *testing.T) (*Scheduler, extenderv1.ExtenderPreemptionArgs) {
				s, pod := devicePreemptor(t)
				// 92 MiB are free on node-x, so both low pods have to go.
				track(t, s,
					holding(trackedOn(moveNodeX, "busy", 2000), 6900),
					holding(trackedOn(moveNodeX, "low-a", 10), 600),
					holding(trackedOn(moveNodeX, "low-b", 10), 600))
				return s, on(pod, moveNodeX, moveNodeY)
			},
			wantLabels: `device_type="NVIDIA",result="victims_added"`,
			wantEvents: []string{"Normal PreemptionVictimsAdded Added 2 victim(s) for devices on 1 of 2 candidate node(s)"},
		},
		{
			name: "the devices fit without more victims",
			request: func(t *testing.T) (*Scheduler, extenderv1.ExtenderPreemptionArgs) {
				s, pod := devicePreemptor(t)
				return s, on(pod, moveNodeX)
			},
			wantLabels: `device_type="NVIDIA",result="unchanged"`,
		},
		{
			name: "the request has no candidate node",
			request: func(t *testing.T) (*Scheduler, extenderv1.ExtenderPreemptionArgs) {
				s, pod := devicePreemptor(t)
				return s, on(pod)
			},
			wantLabels: `device_type="NVIDIA",result="unchanged"`,
		},
		{
			name: "the devices fit on no candidate node",
			request: func(t *testing.T) (*Scheduler, extenderv1.ExtenderPreemptionArgs) {
				s, pod := devicePreemptor(t)
				track(t, s, holding(trackedOn(moveNodeX, "busy", 2000), 8000))
				return s, on(pod, moveNodeX)
			},
			wantLabels: `device_type="NVIDIA",result="no_fit"`,
			wantEvents: []string{"Warning PreemptionFailed devices fit on none of the 1 candidate node(s), even without lower priority pods"},
		},
		{
			name: "the PodDisruptionBudgets cannot be read",
			request: func(t *testing.T) (*Scheduler, extenderv1.ExtenderPreemptionArgs) {
				s, pod := devicePreemptor(t)
				s.pdbSynced = func() bool { return false }
				return s, on(pod, moveNodeX)
			},
			wantErr:    "not synced",
			wantLabels: `device_type="NVIDIA",result="error"`,
			wantEvents: []string{"Warning PreemptionFailed the PodDisruptionBudget cache is not synced, check the RBAC of the scheduler for poddisruptionbudgets"},
		},
		{
			// The pod of the request is not the live pod, so it gets no event.
			name: "the request is for another pod",
			request: func(t *testing.T) (*Scheduler, extenderv1.ExtenderPreemptionArgs) {
				s, pod := devicePreemptor(t)
				other := pod.DeepCopy()
				other.UID = "another-uid"
				return s, on(other, moveNodeX)
			},
			wantErr:    "UID",
			wantLabels: `device_type="unknown",result="error"`,
		},
		{
			name: "the request has no pod",
			request: func(t *testing.T) (*Scheduler, extenderv1.ExtenderPreemptionArgs) {
				return NewScheduler(), on(nil, moveNodeX)
			},
			wantErr:    "missing pod",
			wantLabels: `device_type="unknown",result="error"`,
		},
		{
			name: "the pod asks for no HAMi device",
			request: func(t *testing.T) (*Scheduler, extenderv1.ExtenderPreemptionArgs) {
				pod := preemptorPod()
				return preemptScheduler(t, pod), on(pod, moveNodeX)
			},
			wantLabels: `device_type="unknown",result="unchanged"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, args := tt.request(t)
			recorder := record.NewFakeRecorder(4)
			s.eventRecorder = recorder

			_, err := s.Preempt(args)
			if tt.wantErr == "" {
				assert.NilError(t, err)
			} else {
				assert.ErrorContains(t, err, tt.wantErr)
			}

			assert.NilError(t, promtestutil.CollectAndCompare(s.GetAllocationMetrics(), strings.NewReader(fmt.Sprintf(`
# HELP hami_scheduler_preemption_requests_total Preemption requests HAMi answered, by result.
# TYPE hami_scheduler_preemption_requests_total counter
hami_scheduler_preemption_requests_total{%s} 1
`, tt.wantLabels)), "hami_scheduler_preemption_requests_total"))
			out, err := promtestutil.CollectAndFormat(s.GetAllocationMetrics(), expfmt.TypeTextPlain, "hami_scheduler_preemption_duration_seconds")
			assert.NilError(t, err)
			assert.Assert(t, strings.Contains(string(out), "hami_scheduler_preemption_duration_seconds_count 1\n"), "got:\n%s", out)
			assert.DeepEqual(t, recordedEvents(recorder), tt.wantEvents)
		})
	}
}

// wantPreemptionPlans checks the plans gauge and the count of plans that
// timed out.
func wantPreemptionPlans(t *testing.T, s *Scheduler, plans, expired int) {
	t.Helper()
	assert.NilError(t, promtestutil.CollectAndCompare(s.GetAllocationMetrics(), strings.NewReader(fmt.Sprintf(`
# HELP hami_scheduler_preemption_plans Pods that have a preemption plan.
# TYPE hami_scheduler_preemption_plans gauge
hami_scheduler_preemption_plans %d
# HELP hami_scheduler_preemption_plans_expired_total Preemption plans dropped because they timed out.
# TYPE hami_scheduler_preemption_plans_expired_total counter
hami_scheduler_preemption_plans_expired_total %d
`, plans, expired)), "hami_scheduler_preemption_plans", "hami_scheduler_preemption_plans_expired_total"))
}

// The plans gauge follows the plans Preempt keeps, and a plan that timed out
// is counted.
func Test_Preempt_CountsPlans(t *testing.T) {
	// planned returns a scheduler with a plan for high, which is nominated to
	// node-x, and a pod of a lower priority that asks for more than is free.
	planned := func(t *testing.T) (*Scheduler, *corev1.Pod, *corev1.Pod) {
		t.Helper()
		high, other := asking("high", 1000, 4500), asking("other", 10, 5000)
		s := nominationScheduler(t, high, other)
		low := holding(trackedOn(moveNodeX, "low", 10), 8000)
		track(t, s, low)
		wantPreemptionPlans(t, s, 0, 0)
		preemptOn(t, s, high, moveNodeX, "low")
		s.podManager.DelPod(low.Pod)
		high.Status.NominatedNodeName = moveNodeX
		return s, high, other
	}

	t.Run("a plan is counted while it is kept", func(t *testing.T) {
		s, _, other := planned(t)
		wantPreemptionPlans(t, s, 1, 0)
		assert.Assert(t, !filterOn(t, s, other, moveNodeX))
		wantPreemptionPlans(t, s, 1, 0)
	})

	t.Run("it goes when the pod gets its devices", func(t *testing.T) {
		s, high, _ := planned(t)
		assert.Assert(t, filterOn(t, s, high, moveNodeX))
		wantPreemptionPlans(t, s, 0, 0)
	})

	t.Run("it goes when an answer names no victim", func(t *testing.T) {
		s, high, _ := planned(t)
		preemptOn(t, s, high, moveNodeX)
		wantPreemptionPlans(t, s, 0, 0)
	})

	t.Run("it goes when the pod is no longer waiting", func(t *testing.T) {
		s, high, other := planned(t)
		high.Spec.NodeName = moveNodeY
		assert.Assert(t, filterOn(t, s, other, moveNodeX))
		wantPreemptionPlans(t, s, 0, 0)
	})

	t.Run("a plan that timed out is counted", func(t *testing.T) {
		s, high, other := planned(t)
		s.preemptionPlans[high.UID].at = time.Now().Add(-preemptionPlanTimeout - time.Second)
		assert.Equal(t, len(s.nominatedReservations(other)), 0)
		wantPreemptionPlans(t, s, 0, 1)
	})
}
