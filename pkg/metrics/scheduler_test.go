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

package metrics

import (
	"strings"
	"testing"

	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
)

func TestSchedulerOutcomeMetrics(t *testing.T) {
	m := NewSchedulerOutcomeMetrics()
	m.ObserveAllocation("filter", "NVIDIA")
	m.ObserveAllocationFailure("filter", "NVIDIA", FailureReasonNoFit)
	m.ObserveBindRollback("bind", "NVIDIA", FailureReasonBind)

	want := strings.NewReader(`
# HELP hami_scheduler_allocations_total Successful HAMi device allocations.
# TYPE hami_scheduler_allocations_total counter
hami_scheduler_allocations_total{device_type="NVIDIA",failure_reason="none",phase="filter"} 1
# HELP hami_scheduler_allocation_failures_total HAMi device allocation failures.
# TYPE hami_scheduler_allocation_failures_total counter
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="no_fit",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="internal",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="annotation_patch",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="lookup",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="identity",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="lock",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="annotation_patch",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="bind",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="device_plugin",phase="allocate"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="timeout",phase="allocate"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="no_fit",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="internal",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="annotation_patch",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="lookup",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="identity",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="lock",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="annotation_patch",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="bind",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="device_plugin",phase="allocate"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="timeout",phase="allocate"} 0
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="no_fit",phase="filter"} 1
# HELP hami_scheduler_bind_rollbacks_total HAMi bind operations that released a reservation after failure.
# TYPE hami_scheduler_bind_rollbacks_total counter
hami_scheduler_bind_rollbacks_total{device_type="NVIDIA",failure_reason="bind",phase="bind"} 1
hami_scheduler_bind_rollbacks_total{device_type="mixed",failure_reason="annotation_patch",phase="bind"} 0
hami_scheduler_bind_rollbacks_total{device_type="mixed",failure_reason="bind",phase="bind"} 0
hami_scheduler_bind_rollbacks_total{device_type="mixed",failure_reason="lock",phase="bind"} 0
hami_scheduler_bind_rollbacks_total{device_type="unknown",failure_reason="annotation_patch",phase="bind"} 0
hami_scheduler_bind_rollbacks_total{device_type="unknown",failure_reason="bind",phase="bind"} 0
hami_scheduler_bind_rollbacks_total{device_type="unknown",failure_reason="lock",phase="bind"} 0
`)
	if err := promtestutil.CollectAndCompare(m, want,
		"hami_scheduler_allocations_total",
		"hami_scheduler_allocation_failures_total",
		"hami_scheduler_bind_rollbacks_total",
	); err != nil {
		t.Fatalf("unexpected scheduler outcome metrics:\n%s", err)
	}
}

func TestSchedulerFailureReasons(t *testing.T) {
	m := NewSchedulerOutcomeMetrics()
	for _, reason := range []SchedulerFailureReason{
		FailureReasonNoFit,
		FailureReasonLookup,
		FailureReasonIdentity,
		FailureReasonLock,
		FailureReasonAnnotationPatch,
		FailureReasonBind,
		FailureReasonInternal,
		FailureReasonConflict,
		FailureReasonDevicePlugin,
		FailureReasonTimeout,
	} {
		m.ObserveAllocationFailure("filter", "NVIDIA", reason)
	}

	want := strings.NewReader(`
# HELP hami_scheduler_allocation_failures_total HAMi device allocation failures.
# TYPE hami_scheduler_allocation_failures_total counter
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="no_fit",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="internal",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="annotation_patch",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="lookup",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="identity",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="lock",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="annotation_patch",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="bind",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="device_plugin",phase="allocate"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="timeout",phase="allocate"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="no_fit",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="internal",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="annotation_patch",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="lookup",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="identity",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="lock",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="annotation_patch",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="bind",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="device_plugin",phase="allocate"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="timeout",phase="allocate"} 0
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="annotation_patch",phase="filter"} 1
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="bind",phase="filter"} 1
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="conflict",phase="filter"} 1
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="device_plugin",phase="filter"} 1
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="identity",phase="filter"} 1
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="internal",phase="filter"} 1
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="lock",phase="filter"} 1
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="lookup",phase="filter"} 1
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="no_fit",phase="filter"} 1
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="timeout",phase="filter"} 1
`)
	if err := promtestutil.CollectAndCompare(m, want, "hami_scheduler_allocation_failures_total"); err != nil {
		t.Fatalf("unexpected failure reasons:\n%s", err)
	}
}

func TestSchedulerAllocationDuration(t *testing.T) {
	m := NewSchedulerOutcomeMetrics()
	m.ObserveAllocationDuration("NVIDIA", 2.5)

	want := strings.NewReader(`
# HELP hami_scheduler_allocation_duration_seconds HAMi device allocation duration from bind to success.
# TYPE hami_scheduler_allocation_duration_seconds histogram
hami_scheduler_allocation_duration_seconds_bucket{device_type="NVIDIA",le="1"} 0
hami_scheduler_allocation_duration_seconds_bucket{device_type="NVIDIA",le="2"} 0
hami_scheduler_allocation_duration_seconds_bucket{device_type="NVIDIA",le="3"} 1
hami_scheduler_allocation_duration_seconds_bucket{device_type="NVIDIA",le="4"} 1
hami_scheduler_allocation_duration_seconds_bucket{device_type="NVIDIA",le="5"} 1
hami_scheduler_allocation_duration_seconds_bucket{device_type="NVIDIA",le="6"} 1
hami_scheduler_allocation_duration_seconds_bucket{device_type="NVIDIA",le="8"} 1
hami_scheduler_allocation_duration_seconds_bucket{device_type="NVIDIA",le="10"} 1
hami_scheduler_allocation_duration_seconds_bucket{device_type="NVIDIA",le="20"} 1
hami_scheduler_allocation_duration_seconds_bucket{device_type="NVIDIA",le="30"} 1
hami_scheduler_allocation_duration_seconds_bucket{device_type="NVIDIA",le="45"} 1
hami_scheduler_allocation_duration_seconds_bucket{device_type="NVIDIA",le="60"} 1
hami_scheduler_allocation_duration_seconds_bucket{device_type="NVIDIA",le="120"} 1
hami_scheduler_allocation_duration_seconds_bucket{device_type="NVIDIA",le="180"} 1
hami_scheduler_allocation_duration_seconds_bucket{device_type="NVIDIA",le="240"} 1
hami_scheduler_allocation_duration_seconds_bucket{device_type="NVIDIA",le="300"} 1
hami_scheduler_allocation_duration_seconds_bucket{device_type="NVIDIA",le="+Inf"} 1
hami_scheduler_allocation_duration_seconds_sum{device_type="NVIDIA"} 2.5
hami_scheduler_allocation_duration_seconds_count{device_type="NVIDIA"} 1
`)
	if err := promtestutil.CollectAndCompare(m, want, "hami_scheduler_allocation_duration_seconds"); err != nil {
		t.Fatalf("unexpected allocation duration:\n%s", err)
	}
}

func TestSchedulerInitDeviceType(t *testing.T) {
	m := NewSchedulerOutcomeMetrics()
	m.InitDeviceType("NVIDIA")

	want := strings.NewReader(`
# HELP hami_scheduler_allocations_total Successful HAMi device allocations.
# TYPE hami_scheduler_allocations_total counter
hami_scheduler_allocations_total{device_type="NVIDIA",failure_reason="none",phase="allocate"} 0
hami_scheduler_allocations_total{device_type="NVIDIA",failure_reason="none",phase="bind"} 0
hami_scheduler_allocations_total{device_type="NVIDIA",failure_reason="none",phase="filter"} 0
# HELP hami_scheduler_allocation_failures_total HAMi device allocation failures.
# TYPE hami_scheduler_allocation_failures_total counter
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="no_fit",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="internal",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="annotation_patch",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="lookup",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="identity",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="lock",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="annotation_patch",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="bind",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="device_plugin",phase="allocate"} 0
hami_scheduler_allocation_failures_total{device_type="mixed",failure_reason="timeout",phase="allocate"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="no_fit",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="internal",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="annotation_patch",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="lookup",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="identity",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="lock",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="annotation_patch",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="bind",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="device_plugin",phase="allocate"} 0
hami_scheduler_allocation_failures_total{device_type="unknown",failure_reason="timeout",phase="allocate"} 0
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="annotation_patch",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="annotation_patch",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="bind",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="device_plugin",phase="allocate"} 0
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="identity",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="internal",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="lock",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="lookup",phase="bind"} 0
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="no_fit",phase="filter"} 0
hami_scheduler_allocation_failures_total{device_type="NVIDIA",failure_reason="timeout",phase="allocate"} 0
`)
	if err := promtestutil.CollectAndCompare(m, want,
		"hami_scheduler_allocations_total",
		"hami_scheduler_allocation_failures_total",
	); err != nil {
		t.Fatalf("unexpected initial outcome metrics:\n%s", err)
	}
	if got := promtestutil.CollectAndCount(m, "hami_scheduler_allocation_duration_seconds"); got != 1 {
		t.Fatalf("allocation duration histograms = %d, want 1", got)
	}
}

// TestSchedulerPreemptionMetrics covers the metrics of the preempt path.
func TestSchedulerPreemptionMetrics(t *testing.T) {
	m := NewSchedulerOutcomeMetrics()
	m.InitDeviceType("NVIDIA")
	if got := promtestutil.CollectAndCount(m, "hami_scheduler_preemption_duration_seconds"); got != 1 {
		t.Fatalf("preemption duration histograms = %d, want 1", got)
	}

	m.ObservePreemption("unknown")
	m.ObservePreemption("unknown")
	m.ObservePreemptionFailure("NVIDIA", FailureReasonNoFit)
	m.ObservePreemptionFailure("unknown", FailureReasonLookup)
	m.ObservePreemptionDuration("NVIDIA", 0.25)
	m.ObservePreemptionDuration("NVIDIA", 2)
	m.ObservePreemptionDuration("NVIDIA", 0.5)

	if err := promtestutil.CollectAndCompare(m, strings.NewReader(`
# HELP hami_scheduler_preemptions_total Successful HAMi preemption requests.
# TYPE hami_scheduler_preemptions_total counter
hami_scheduler_preemptions_total{device_type="NVIDIA",failure_reason="none",phase="preempt"} 0
hami_scheduler_preemptions_total{device_type="unknown",failure_reason="none",phase="preempt"} 2
# HELP hami_scheduler_preemption_failures_total HAMi preemption request failures.
# TYPE hami_scheduler_preemption_failures_total counter
hami_scheduler_preemption_failures_total{device_type="NVIDIA",failure_reason="internal",phase="preempt"} 0
hami_scheduler_preemption_failures_total{device_type="NVIDIA",failure_reason="lookup",phase="preempt"} 0
hami_scheduler_preemption_failures_total{device_type="NVIDIA",failure_reason="no_fit",phase="preempt"} 1
hami_scheduler_preemption_failures_total{device_type="unknown",failure_reason="lookup",phase="preempt"} 1
# HELP hami_scheduler_preemption_duration_seconds Time HAMi takes to answer a preemption request.
# TYPE hami_scheduler_preemption_duration_seconds histogram
hami_scheduler_preemption_duration_seconds_bucket{device_type="NVIDIA",le="0.005"} 0
hami_scheduler_preemption_duration_seconds_bucket{device_type="NVIDIA",le="0.01"} 0
hami_scheduler_preemption_duration_seconds_bucket{device_type="NVIDIA",le="0.025"} 0
hami_scheduler_preemption_duration_seconds_bucket{device_type="NVIDIA",le="0.05"} 0
hami_scheduler_preemption_duration_seconds_bucket{device_type="NVIDIA",le="0.1"} 0
hami_scheduler_preemption_duration_seconds_bucket{device_type="NVIDIA",le="0.25"} 1
hami_scheduler_preemption_duration_seconds_bucket{device_type="NVIDIA",le="0.5"} 2
hami_scheduler_preemption_duration_seconds_bucket{device_type="NVIDIA",le="1"} 2
hami_scheduler_preemption_duration_seconds_bucket{device_type="NVIDIA",le="2.5"} 3
hami_scheduler_preemption_duration_seconds_bucket{device_type="NVIDIA",le="5"} 3
hami_scheduler_preemption_duration_seconds_bucket{device_type="NVIDIA",le="10"} 3
hami_scheduler_preemption_duration_seconds_bucket{device_type="NVIDIA",le="30"} 3
hami_scheduler_preemption_duration_seconds_bucket{device_type="NVIDIA",le="+Inf"} 3
hami_scheduler_preemption_duration_seconds_sum{device_type="NVIDIA"} 2.75
hami_scheduler_preemption_duration_seconds_count{device_type="NVIDIA"} 3
`),
		"hami_scheduler_preemptions_total",
		"hami_scheduler_preemption_failures_total",
		"hami_scheduler_preemption_duration_seconds",
	); err != nil {
		t.Fatalf("unexpected preemption metrics:\n%s", err)
	}
}

func TestBindRollbackCountersInitialized(t *testing.T) {
	m := NewSchedulerOutcomeMetrics()
	m.InitDeviceType("NVIDIA")
	want := strings.NewReader(`
# HELP hami_scheduler_bind_rollbacks_total HAMi bind operations that released a reservation after failure.
# TYPE hami_scheduler_bind_rollbacks_total counter
hami_scheduler_bind_rollbacks_total{device_type="NVIDIA",failure_reason="annotation_patch",phase="bind"} 0
hami_scheduler_bind_rollbacks_total{device_type="NVIDIA",failure_reason="bind",phase="bind"} 0
hami_scheduler_bind_rollbacks_total{device_type="NVIDIA",failure_reason="lock",phase="bind"} 0
hami_scheduler_bind_rollbacks_total{device_type="mixed",failure_reason="annotation_patch",phase="bind"} 0
hami_scheduler_bind_rollbacks_total{device_type="mixed",failure_reason="bind",phase="bind"} 0
hami_scheduler_bind_rollbacks_total{device_type="mixed",failure_reason="lock",phase="bind"} 0
hami_scheduler_bind_rollbacks_total{device_type="unknown",failure_reason="annotation_patch",phase="bind"} 0
hami_scheduler_bind_rollbacks_total{device_type="unknown",failure_reason="bind",phase="bind"} 0
hami_scheduler_bind_rollbacks_total{device_type="unknown",failure_reason="lock",phase="bind"} 0
`)
	if err := promtestutil.CollectAndCompare(m, want, "hami_scheduler_bind_rollbacks_total"); err != nil {
		t.Fatalf("rollback counters were not initialized: %v", err)
	}
	m.ObserveBindRollback("bind", "NVIDIA", FailureReasonLock)
	m.InitDeviceType("NVIDIA")
	if got := promtestutil.ToFloat64(m.bindRollbacks.With(m.labels("bind", "NVIDIA", FailureReasonLock))); got != 1 {
		t.Fatalf("reinitialization changed rollback count: got %v, want 1", got)
	}
}

func TestAllocationFailuresInitializeUnknownAndMixed(t *testing.T) {
	m := NewSchedulerOutcomeMetrics()
	if got := promtestutil.CollectAndCount(m, "hami_scheduler_allocation_failures_total"); got != 20 {
		t.Fatalf("initial allocation failure series = %d, want 20", got)
	}
	for _, deviceType := range []string{"unknown", "mixed"} {
		for phase, reasons := range allocationFailureReasons {
			for _, reason := range reasons {
				if got := promtestutil.ToFloat64(m.allocationFailures.With(m.labels(phase, deviceType, reason))); got != 0 {
					t.Fatalf("initial %s/%s/%s = %v, want 0", deviceType, phase, reason, got)
				}
				m.ObserveAllocationFailure(phase, deviceType, reason)
			}
		}
		m.InitDeviceType(deviceType)
		m.InitDeviceType(deviceType)
		for phase, reasons := range allocationFailureReasons {
			for _, reason := range reasons {
				if got := promtestutil.ToFloat64(m.allocationFailures.With(m.labels(phase, deviceType, reason))); got != 1 {
					t.Fatalf("reinitialized %s/%s/%s = %v, want 1", deviceType, phase, reason, got)
				}
			}
		}
	}
}
