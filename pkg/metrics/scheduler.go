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

import "github.com/prometheus/client_golang/prometheus"

// SchedulerOutcomeMetrics records scheduler allocation, recovery and
// preemption outcomes.
// All label values are controlled by the scheduler and must remain bounded.
type SchedulerOutcomeMetrics struct {
	allocations        *prometheus.CounterVec
	allocationFailures *prometheus.CounterVec
	bindRollbacks      *prometheus.CounterVec
	allocationDuration *prometheus.HistogramVec
	preemptions        *prometheus.CounterVec
	preemptionFailures *prometheus.CounterVec
	preemptionDuration *prometheus.HistogramVec
}

var schedulerOutcomeLabels = []string{"phase", "device_type", "failure_reason"}

// allocationDurationBuckets stop at the default node lock timeout (5m);
// bind-time has whole-second precision.
var allocationDurationBuckets = []float64{1, 2, 3, 4, 5, 6, 8, 10, 20, 30, 45, 60, 120, 180, 240, 300}

// preemptionDurationBuckets stop at the default extender HTTP timeout (30s).
var preemptionDurationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

// SchedulerFailureReason is the bounded set of failure_reason label values.
type SchedulerFailureReason string

const (
	FailureReasonNone            SchedulerFailureReason = "none"
	FailureReasonNoFit           SchedulerFailureReason = "no_fit"
	FailureReasonLookup          SchedulerFailureReason = "lookup"
	FailureReasonIdentity        SchedulerFailureReason = "identity"
	FailureReasonLock            SchedulerFailureReason = "lock"
	FailureReasonAnnotationPatch SchedulerFailureReason = "annotation_patch"
	FailureReasonBind            SchedulerFailureReason = "bind"
	FailureReasonInternal        SchedulerFailureReason = "internal"
	FailureReasonConflict        SchedulerFailureReason = "conflict"
	FailureReasonDevicePlugin    SchedulerFailureReason = "device_plugin"
	FailureReasonTimeout         SchedulerFailureReason = "timeout"
)

// allocationFailureReasons lists the failure reasons each allocation phase can report.
var allocationFailureReasons = map[string][]SchedulerFailureReason{
	"filter":   {FailureReasonNoFit, FailureReasonInternal, FailureReasonAnnotationPatch},
	"bind":     {FailureReasonLookup, FailureReasonIdentity, FailureReasonLock, FailureReasonAnnotationPatch, FailureReasonBind},
	"allocate": {FailureReasonDevicePlugin, FailureReasonTimeout},
}

// preemptPhase is the phase label of the preemption counters.
const preemptPhase = "preempt"

// preemptionFailureReasons lists the failure reasons of a preemption request.
var preemptionFailureReasons = []SchedulerFailureReason{FailureReasonNoFit, FailureReasonLookup, FailureReasonInternal}

// newSchedulerCounter creates an outcome counter with the shared label contract.
func newSchedulerCounter(name, help string) *prometheus.CounterVec {
	return prometheus.NewCounterVec(prometheus.CounterOpts{Name: name, Help: help}, schedulerOutcomeLabels)
}

// NewSchedulerOutcomeMetrics creates the metrics used by the scheduler.
func NewSchedulerOutcomeMetrics() *SchedulerOutcomeMetrics {
	m := &SchedulerOutcomeMetrics{
		allocations:        newSchedulerCounter("hami_scheduler_allocations_total", "Successful HAMi device allocations."),
		allocationFailures: newSchedulerCounter("hami_scheduler_allocation_failures_total", "HAMi device allocation failures."),
		bindRollbacks:      newSchedulerCounter("hami_scheduler_bind_rollbacks_total", "HAMi bind operations that released a reservation after failure."),
		allocationDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "hami_scheduler_allocation_duration_seconds",
			Help:    "HAMi device allocation duration from bind to success.",
			Buckets: allocationDurationBuckets,
		}, []string{"device_type"}),
		preemptions:        newSchedulerCounter("hami_scheduler_preemptions_total", "Successful HAMi preemption requests."),
		preemptionFailures: newSchedulerCounter("hami_scheduler_preemption_failures_total", "HAMi preemption request failures."),
		preemptionDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "hami_scheduler_preemption_duration_seconds",
			Help:    "Time HAMi takes to answer a preemption request.",
			Buckets: preemptionDurationBuckets,
		}, []string{"device_type"}),
	}
	for _, deviceType := range []string{"unknown", "mixed"} {
		m.initAllocationFailures(deviceType)
		m.initBindRollbacks(deviceType)
	}
	return m
}

// labels builds the bounded labels shared by every scheduler outcome counter.
func (m *SchedulerOutcomeMetrics) labels(phase, deviceType string, reason SchedulerFailureReason) prometheus.Labels {
	return prometheus.Labels{"phase": phase, "device_type": deviceType, "failure_reason": string(reason)}
}

// InitDeviceType exports zero values for the outcomes of a device type, so
// rate() sees the first increase of each series.
func (m *SchedulerOutcomeMetrics) InitDeviceType(deviceType string) {
	for phase := range allocationFailureReasons {
		m.allocations.With(m.labels(phase, deviceType, FailureReasonNone)).Add(0)
	}
	m.initAllocationFailures(deviceType)
	m.initBindRollbacks(deviceType)
	m.allocationDuration.WithLabelValues(deviceType)
	m.preemptions.With(m.labels(preemptPhase, deviceType, FailureReasonNone)).Add(0)
	for _, reason := range preemptionFailureReasons {
		m.preemptionFailures.With(m.labels(preemptPhase, deviceType, reason)).Add(0)
	}
	m.preemptionDuration.WithLabelValues(deviceType)
}

// initAllocationFailures exports zero values for each supported phase and reason.
func (m *SchedulerOutcomeMetrics) initAllocationFailures(deviceType string) {
	for phase, reasons := range allocationFailureReasons {
		for _, reason := range reasons {
			m.allocationFailures.With(m.labels(phase, deviceType, reason)).Add(0)
		}
	}
}

// initBindRollbacks exports the reasons recorded by the bind rollback path.
func (m *SchedulerOutcomeMetrics) initBindRollbacks(deviceType string) {
	for _, reason := range []SchedulerFailureReason{FailureReasonLock, FailureReasonAnnotationPatch, FailureReasonBind} {
		m.bindRollbacks.With(m.labels("bind", deviceType, reason)).Add(0)
	}
}

// ObserveAllocation records a successful allocation.
func (m *SchedulerOutcomeMetrics) ObserveAllocation(phase, deviceType string) {
	m.allocations.With(m.labels(phase, deviceType, FailureReasonNone)).Inc()
}

// ObserveAllocationFailure records a failed allocation using a bounded reason.
func (m *SchedulerOutcomeMetrics) ObserveAllocationFailure(phase, deviceType string, reason SchedulerFailureReason) {
	m.allocationFailures.With(m.labels(phase, deviceType, reason)).Inc()
}

// ObserveBindRollback records a bind failure that released its reservation.
func (m *SchedulerOutcomeMetrics) ObserveBindRollback(phase, deviceType string, reason SchedulerFailureReason) {
	m.bindRollbacks.With(m.labels(phase, deviceType, reason)).Inc()
}

// ObserveAllocationDuration records the seconds from bind to device plugin success.
func (m *SchedulerOutcomeMetrics) ObserveAllocationDuration(deviceType string, seconds float64) {
	m.allocationDuration.With(prometheus.Labels{"device_type": deviceType}).Observe(seconds)
}

// ObservePreemption records a successful preemption request.
func (m *SchedulerOutcomeMetrics) ObservePreemption(deviceType string) {
	m.preemptions.With(m.labels(preemptPhase, deviceType, FailureReasonNone)).Inc()
}

// ObservePreemptionFailure records a failed preemption using a bounded reason.
func (m *SchedulerOutcomeMetrics) ObservePreemptionFailure(deviceType string, reason SchedulerFailureReason) {
	m.preemptionFailures.With(m.labels(preemptPhase, deviceType, reason)).Inc()
}

// ObservePreemptionDuration records the seconds a preemption request took.
func (m *SchedulerOutcomeMetrics) ObservePreemptionDuration(deviceType string, seconds float64) {
	m.preemptionDuration.With(prometheus.Labels{"device_type": deviceType}).Observe(seconds)
}

// Collect implements prometheus.Collector.
func (m *SchedulerOutcomeMetrics) Collect(ch chan<- prometheus.Metric) {
	m.allocations.Collect(ch)
	m.allocationFailures.Collect(ch)
	m.bindRollbacks.Collect(ch)
	m.allocationDuration.Collect(ch)
	m.preemptions.Collect(ch)
	m.preemptionFailures.Collect(ch)
	m.preemptionDuration.Collect(ch)
}

// Describe implements prometheus.Collector.
func (m *SchedulerOutcomeMetrics) Describe(ch chan<- *prometheus.Desc) {
	m.allocations.Describe(ch)
	m.allocationFailures.Describe(ch)
	m.bindRollbacks.Describe(ch)
	m.allocationDuration.Describe(ch)
	m.preemptions.Describe(ch)
	m.preemptionFailures.Describe(ch)
	m.preemptionDuration.Describe(ch)
}
