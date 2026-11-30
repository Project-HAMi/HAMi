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
	allocations            *prometheus.CounterVec
	allocationFailures     *prometheus.CounterVec
	bindRollbacks          *prometheus.CounterVec
	allocationDuration     *prometheus.HistogramVec
	preemptions            *prometheus.CounterVec
	preemptionDuration     prometheus.Histogram
	preemptionPlans        prometheus.Gauge
	expiredPreemptionPlans prometheus.Counter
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

// PreemptionResult is the bounded set of result label values.
type PreemptionResult string

const (
	// PreemptionUnchanged is an answer that adds no victim.
	PreemptionUnchanged PreemptionResult = "unchanged"
	// PreemptionVictimsAdded is an answer that adds victims for devices.
	PreemptionVictimsAdded PreemptionResult = "victims_added"
	// PreemptionNoFit is an answer that leaves out every candidate node.
	PreemptionNoFit PreemptionResult = "no_fit"
	// PreemptionError is a request that is rejected with an error.
	PreemptionError PreemptionResult = "error"
)

// preemptionResults lists every result a preemption request can have.
var preemptionResults = []PreemptionResult{PreemptionUnchanged, PreemptionVictimsAdded, PreemptionNoFit, PreemptionError}

// newSchedulerCounter creates an outcome counter with the shared label contract.
func newSchedulerCounter(name, help string) *prometheus.CounterVec {
	return prometheus.NewCounterVec(prometheus.CounterOpts{Name: name, Help: help}, schedulerOutcomeLabels)
}

// NewSchedulerOutcomeMetrics creates the metrics used by the scheduler.
func NewSchedulerOutcomeMetrics() *SchedulerOutcomeMetrics {
	return &SchedulerOutcomeMetrics{
		allocations:        newSchedulerCounter("hami_scheduler_allocations_total", "Successful HAMi device allocations."),
		allocationFailures: newSchedulerCounter("hami_scheduler_allocation_failures_total", "HAMi device allocation failures."),
		bindRollbacks:      newSchedulerCounter("hami_scheduler_bind_rollbacks_total", "HAMi bind operations that released a reservation after failure."),
		allocationDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "hami_scheduler_allocation_duration_seconds",
			Help:    "HAMi device allocation duration from bind to success.",
			Buckets: allocationDurationBuckets,
		}, []string{"device_type"}),
		preemptions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "hami_scheduler_preemption_requests_total",
			Help: "Preemption requests HAMi answered, by result.",
		}, []string{"device_type", "result"}),
		preemptionDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "hami_scheduler_preemption_duration_seconds",
			Help:    "Time HAMi takes to answer a preemption request.",
			Buckets: preemptionDurationBuckets,
		}),
		preemptionPlans: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "hami_scheduler_preemption_plans",
			Help: "Pods that have a preemption plan.",
		}),
		expiredPreemptionPlans: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "hami_scheduler_preemption_plans_expired_total",
			Help: "Preemption plans dropped because they timed out.",
		}),
	}
}

// labels builds the bounded labels shared by every scheduler outcome counter.
func (m *SchedulerOutcomeMetrics) labels(phase, deviceType string, reason SchedulerFailureReason) prometheus.Labels {
	return prometheus.Labels{"phase": phase, "device_type": deviceType, "failure_reason": string(reason)}
}

// InitDeviceType exports zero values for the outcomes of a device type, so
// rate() sees the first increase of each series.
func (m *SchedulerOutcomeMetrics) InitDeviceType(deviceType string) {
	for phase, reasons := range allocationFailureReasons {
		m.allocations.With(m.labels(phase, deviceType, FailureReasonNone)).Add(0)
		for _, reason := range reasons {
			m.allocationFailures.With(m.labels(phase, deviceType, reason)).Add(0)
		}
	}
	m.allocationDuration.WithLabelValues(deviceType)
	for _, result := range preemptionResults {
		m.preemptions.WithLabelValues(deviceType, string(result)).Add(0)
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

// ObservePreemption records the answer to one preemption request and the
// seconds it took.
func (m *SchedulerOutcomeMetrics) ObservePreemption(deviceType string, result PreemptionResult, seconds float64) {
	m.preemptions.WithLabelValues(deviceType, string(result)).Inc()
	m.preemptionDuration.Observe(seconds)
}

// SetPreemptionPlans records how many pods have a preemption plan.
func (m *SchedulerOutcomeMetrics) SetPreemptionPlans(plans int) {
	m.preemptionPlans.Set(float64(plans))
}

// ObservePreemptionPlanExpired records a preemption plan that timed out.
func (m *SchedulerOutcomeMetrics) ObservePreemptionPlanExpired() {
	m.expiredPreemptionPlans.Inc()
}

// Collect implements prometheus.Collector.
func (m *SchedulerOutcomeMetrics) Collect(ch chan<- prometheus.Metric) {
	m.allocations.Collect(ch)
	m.allocationFailures.Collect(ch)
	m.bindRollbacks.Collect(ch)
	m.allocationDuration.Collect(ch)
	m.preemptions.Collect(ch)
	m.preemptionDuration.Collect(ch)
	m.preemptionPlans.Collect(ch)
	m.expiredPreemptionPlans.Collect(ch)
}

// Describe implements prometheus.Collector.
func (m *SchedulerOutcomeMetrics) Describe(ch chan<- *prometheus.Desc) {
	m.allocations.Describe(ch)
	m.allocationFailures.Describe(ch)
	m.bindRollbacks.Describe(ch)
	m.allocationDuration.Describe(ch)
	m.preemptions.Describe(ch)
	m.preemptionDuration.Describe(ch)
	m.preemptionPlans.Describe(ch)
	m.expiredPreemptionPlans.Describe(ch)
}
