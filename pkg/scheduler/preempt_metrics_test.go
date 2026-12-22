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

// Preempt counts every request as a success or as a failure with its reason,
// and observes how long the answer took. It tells the pod about an answer
// that cannot help it, or that adds victims.
func Test_Preempt_RecordsOutcome(t *testing.T) {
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
		request func(t *testing.T) (*Scheduler, extenderv1.ExtenderPreemptionArgs)
		wantErr string
		// wantType is the device type that is counted, and wantReason the
		// failure reason. A success has no reason.
		wantType   string
		wantReason string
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
			wantType:   "NVIDIA",
			wantEvents: []string{"Normal PreemptionVictimsAdded Added 2 victim(s) for devices on 1 of 2 candidate node(s)"},
		},
		{
			name: "the devices fit without more victims",
			request: func(t *testing.T) (*Scheduler, extenderv1.ExtenderPreemptionArgs) {
				s, pod := devicePreemptor(t)
				return s, on(pod, moveNodeX)
			},
			wantType: "NVIDIA",
		},
		{
			name: "the request has no candidate node",
			request: func(t *testing.T) (*Scheduler, extenderv1.ExtenderPreemptionArgs) {
				s, pod := devicePreemptor(t)
				return s, on(pod)
			},
			wantType: "NVIDIA",
		},
		{
			name: "the pod asks for no HAMi device",
			request: func(t *testing.T) (*Scheduler, extenderv1.ExtenderPreemptionArgs) {
				pod := preemptorPod()
				return preemptScheduler(t, pod), on(pod, moveNodeX)
			},
			wantType: "unknown",
		},
		{
			name: "the devices fit on no candidate node",
			request: func(t *testing.T) (*Scheduler, extenderv1.ExtenderPreemptionArgs) {
				s, pod := devicePreemptor(t)
				track(t, s, holding(trackedOn(moveNodeX, "busy", 2000), 8000))
				return s, on(pod, moveNodeX)
			},
			wantType:   "NVIDIA",
			wantReason: "no_fit",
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
			wantType:   "NVIDIA",
			wantReason: "internal",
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
			wantType:   "unknown",
			wantReason: "lookup",
		},
		{
			name: "the request has no pod",
			request: func(t *testing.T) (*Scheduler, extenderv1.ExtenderPreemptionArgs) {
				return NewScheduler(), on(nil, moveNodeX)
			},
			wantErr:    "missing pod",
			wantType:   "unknown",
			wantReason: "internal",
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

			want := fmt.Sprintf(`
# HELP hami_scheduler_preemptions_total Successful HAMi preemption requests.
# TYPE hami_scheduler_preemptions_total counter
hami_scheduler_preemptions_total{device_type=%q,failure_reason="none",phase="preempt"} 1
`, tt.wantType)
			if tt.wantReason != "" {
				want = fmt.Sprintf(`
# HELP hami_scheduler_preemption_failures_total HAMi preemption request failures.
# TYPE hami_scheduler_preemption_failures_total counter
hami_scheduler_preemption_failures_total{device_type=%q,failure_reason=%q,phase="preempt"} 1
`, tt.wantType, tt.wantReason)
			}
			assert.NilError(t, promtestutil.CollectAndCompare(s.GetAllocationMetrics(), strings.NewReader(want),
				"hami_scheduler_preemptions_total", "hami_scheduler_preemption_failures_total"))
			out, err := promtestutil.CollectAndFormat(s.GetAllocationMetrics(), expfmt.TypeTextPlain, "hami_scheduler_preemption_duration_seconds")
			assert.NilError(t, err)
			count := fmt.Sprintf("hami_scheduler_preemption_duration_seconds_count{device_type=%q} 1\n", tt.wantType)
			assert.Assert(t, strings.Contains(string(out), count), "got:\n%s", out)
			assert.DeepEqual(t, recordedEvents(recorder), tt.wantEvents)
		})
	}
}
