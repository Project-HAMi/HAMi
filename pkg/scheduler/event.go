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
	"fmt"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	v1core "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"
)

// Define events for ResourceBinding, ResourceFilter objects and their associated resources.
const (
	// EventReasonFilteringFailed indicates that filtering failed.
	EventReasonFilteringFailed = "FilteringFailed"
	// EventReasonFilteringSucceed indicates that filtering succeed.
	EventReasonFilteringSucceed = "FilteringSucceed"

	// EventReasonBindingFailed indicates that  binding failed.
	EventReasonBindingFailed = "BindingFailed"
	// EventReasonBindingSucceed indicates that  binding succeed.
	EventReasonBindingSucceed = "BindingSucceed"

	// EventReasonNumaRefitFailed indicates that a NUMA refit failed.
	EventReasonNumaRefitFailed = "NumaRefitFailed"
	// EventReasonNumaRefitSucceed indicates that a NUMA refit succeeded.
	EventReasonNumaRefitSucceed = "NumaRefitSucceed"

	// EventReasonPreemptionFailed indicates that preemption failed.
	EventReasonPreemptionFailed = "PreemptionFailed"
	// EventReasonPreemptionVictimsAdded indicates that victims were added.
	EventReasonPreemptionVictimsAdded = "PreemptionVictimsAdded"

	// EventReasonAllocationDecodeFailed indicates that a live Pod allocation
	// annotation could not be decoded during scheduler accounting.
	EventReasonAllocationDecodeFailed = "AllocationDecodeFailed"

	// EventReasonReservationHeld indicates that a GPUReservation is held.
	EventReasonReservationHeld = "ReservationHeld"
	// EventReasonReservationReleased indicates that a GPUReservation was released.
	EventReasonReservationReleased = "ReservationReleased"

	// EventReasonQuotaKeyNotEnforced indicates that a ResourceQuota has a device key that neither HAMi nor Kubernetes enforces.
	EventReasonQuotaKeyNotEnforced = "QuotaKeyNotEnforced"
)

func (s *Scheduler) addAllEventHandlers() {

	eventBroadcaster := record.NewBroadcaster()
	eventBroadcaster.StartStructuredLogging(0)
	eventBroadcaster.StartRecordingToSink(&v1core.EventSinkImpl{Interface: s.kubeClient.CoreV1().Events(metav1.NamespaceAll)})
	schema := runtime.NewScheme()

	_ = clientgoscheme.AddToScheme(schema)
	s.eventRecorder = eventBroadcaster.NewRecorder(schema, corev1.EventSource{Component: config.SchedulerName})
}

func (s *Scheduler) recordScheduleBindingResultEvent(pod *corev1.Pod, eventReason string, nodeResult []string, schedulerErr error) {
	if pod == nil {
		return
	}
	if schedulerErr == nil {
		successMsg := fmt.Sprintf("Successfully binding node %v to %v/%v", nodeResult, pod.Namespace, pod.Name)
		s.eventRecorder.Event(pod, corev1.EventTypeNormal, eventReason, successMsg)
	} else {
		s.eventRecorder.Event(pod, corev1.EventTypeWarning, eventReason, schedulerErr.Error())
	}
}

// recordNumaRefitResultEvent emits the outcome of a NUMA refit on the pod.
func (s *Scheduler) recordNumaRefitResultEvent(pod *corev1.Pod, successMsg string, refitErr error) {
	// eventRecorder maybe  nil
	if pod == nil || s.eventRecorder == nil {
		return
	}
	if refitErr == nil {
		s.eventRecorder.Event(pod, corev1.EventTypeNormal, EventReasonNumaRefitSucceed, successMsg)
	} else {
		s.eventRecorder.Event(pod, corev1.EventTypeWarning, EventReasonNumaRefitFailed, refitErr.Error())
	}
}

// recordPreemptionResultEvent emits the outcome of a preemption on the pod.
func (s *Scheduler) recordPreemptionResultEvent(pod *corev1.Pod, successMsg string, preemptErr error) {
	if pod == nil || s.eventRecorder == nil {
		return
	}
	if preemptErr == nil {
		s.eventRecorder.Event(pod, corev1.EventTypeNormal, EventReasonPreemptionVictimsAdded, successMsg)
	} else {
		s.eventRecorder.Event(pod, corev1.EventTypeWarning, EventReasonPreemptionFailed, preemptErr.Error())
	}
}

// recordAllocationDecodeFailureEvent reports an allocation that could not be
// reconstructed without changing candidate-node selection.
func (s *Scheduler) recordAllocationDecodeFailureEvent(pod *corev1.Pod, nodeName string, decodeErr error) {
	if pod == nil || s.eventRecorder == nil || decodeErr == nil {
		return
	}
	s.eventRecorder.Eventf(pod, corev1.EventTypeWarning, EventReasonAllocationDecodeFailed,
		"Failed to decode HAMi allocated-device annotations for node %q: %v", nodeName, decodeErr)
}

// recordReservationPhaseEvent emits an event on the GPUReservation when its
// phase transitions to Held or Released.
func (s *Scheduler) recordReservationPhaseEvent(r *gpuReservation, status gpuReservationStatus) {
	if r == nil || s.eventRecorder == nil {
		return
	}
	ref := &corev1.ObjectReference{
		APIVersion: "hami.io/v1alpha1",
		Kind:       "GPUReservation",
		Namespace:  r.Namespace,
		Name:       r.Name,
		UID:        r.UID,
	}
	switch status.Phase {
	case reservationHeld:
		s.eventRecorder.Event(ref, corev1.EventTypeNormal, EventReasonReservationHeld, "GPU reservation is held")
	case reservationReleased:
		s.eventRecorder.Event(ref, corev1.EventTypeNormal, EventReasonReservationReleased, status.Message)
	}
}

// recordUnenforcedQuotaEvents warns on the ResourceQuota about each device key that limits nothing.
func (s *Scheduler) recordUnenforcedQuotaEvents(quota *corev1.ResourceQuota) {
	if quota == nil || s.eventRecorder == nil {
		return
	}
	for _, limit := range device.UnenforcedLimits(quota) {
		hint := "HAMi enforces only device memory and core resources"
		if limit.Count {
			hint = fmt.Sprintf("use requests.%s to limit the device count", limit.Resource)
		}
		s.eventRecorder.Eventf(quota, corev1.EventTypeWarning, EventReasonQuotaKeyNotEnforced,
			"limits.%s is not enforced; %s", limit.Resource, hint)
	}
}

func (s *Scheduler) recordScheduleFilterResultEvent(pod *corev1.Pod, eventReason string, successMsg string, schedulerErr error) {
	// eventRecorder maybe  nil
	if pod == nil || s.eventRecorder == nil {
		return
	}
	if schedulerErr == nil {
		s.eventRecorder.Event(pod, corev1.EventTypeNormal, eventReason, successMsg)
	} else {
		s.eventRecorder.Event(pod, corev1.EventTypeWarning, eventReason, schedulerErr.Error())
	}
}
