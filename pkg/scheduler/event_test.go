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
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	v1core "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
)

func TestRecordAllocationDecodeFailureEvent(t *testing.T) {
	recorder := record.NewFakeRecorder(1)
	s := &Scheduler{eventRecorder: recorder}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"}}

	s.recordAllocationDecodeFailureEvent(pod, "node-a", fmt.Errorf("invalid allocation annotation"))

	select {
	case event := <-recorder.Events:
		assert.Contains(t, event, corev1.EventTypeWarning)
		assert.Contains(t, event, EventReasonAllocationDecodeFailed)
		assert.Contains(t, event, "node-a")
	case <-time.After(time.Second):
		t.Fatal("expected allocation decode failure event")
	}
}

func TestRecordScheduleBindingResultEvent(t *testing.T) {
	tests := []struct {
		name          string
		pod           *corev1.Pod
		eventReason   string
		nodeResult    []string
		schedulerErr  error
		wantEventType string
	}{
		{
			name: "no pod",
			pod:  nil,
		},
		{
			name: "schedule success",
			pod: &corev1.Pod{
				TypeMeta: metav1.TypeMeta{
					Kind: "Pod",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
				},
			},
			nodeResult:    []string{"node-1"},
			schedulerErr:  nil,
			wantEventType: corev1.EventTypeNormal,
		},
		{
			name: "schedule failed",
			pod: &corev1.Pod{
				TypeMeta: metav1.TypeMeta{
					Kind: "Pod",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
				},
			},
			eventReason:   "FailedBinding",
			schedulerErr:  fmt.Errorf("schedule failed"),
			wantEventType: corev1.EventTypeWarning,
		},
	}
	for _, test := range tests {
		fakeClient := fake.NewClientset()
		eventBroadcaster := record.NewBroadcaster()
		eventBroadcaster.StartRecordingToSink(&v1core.EventSinkImpl{Interface: fakeClient.CoreV1().Events(metav1.NamespaceAll)})

		s := &Scheduler{
			kubeClient:    fakeClient,
			eventRecorder: eventBroadcaster.NewRecorder(runtime.NewScheme(), corev1.EventSource{Component: "test-fake-scheduler"}),
		}

		t.Run(test.name, func(t *testing.T) {
			s.recordScheduleBindingResultEvent(test.pod, test.eventReason, test.nodeResult, test.schedulerErr)

			var events *corev1.EventList
			var err error

			if test.pod != nil {
				for range 5 {
					events, err = fakeClient.CoreV1().Events(test.pod.Namespace).List(context.Background(), metav1.ListOptions{})
					if err != nil {
						if len(events.Items) > 0 {
							break
						}
					}
					time.Sleep(100 * time.Millisecond)
				}
				if err != nil {
					t.Errorf("get event list err: %v", err)
				}
				event := events.Items[0]
				if test.schedulerErr != nil {
					assert.Equal(t, corev1.EventTypeWarning, event.Type)
				} else {
					assert.Equal(t, corev1.EventTypeNormal, event.Type)
				}
			} else {
				events, _ = fakeClient.CoreV1().Events(metav1.NamespaceAll).List(context.Background(), metav1.ListOptions{})
				assert.Empty(t, events.Items)
			}
		})
	}
}

func TestRecordScheduleFilterResultEvent(t *testing.T) {
	tests := []struct {
		name          string
		pod           *corev1.Pod
		eventReason   string
		successMsg    string
		schedulerErr  error
		wantEventType string
	}{
		{
			name: "no pod",
			pod:  nil,
		},
		{
			name: "schedule success",
			pod: &corev1.Pod{
				TypeMeta: metav1.TypeMeta{
					Kind: "Pod",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
				},
			},
			successMsg:    "find fit node(node-1)",
			schedulerErr:  nil,
			wantEventType: corev1.EventTypeNormal,
		},
		{
			name: "schedule failed",
			pod: &corev1.Pod{
				TypeMeta: metav1.TypeMeta{
					Kind: "Pod",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
				},
			},
			eventReason:   "FailedBinding",
			schedulerErr:  fmt.Errorf("schedule failed"),
			wantEventType: corev1.EventTypeWarning,
		},
	}
	for _, test := range tests {
		fakeClient := fake.NewClientset()
		eventBroadcaster := record.NewBroadcaster()
		eventBroadcaster.StartRecordingToSink(&v1core.EventSinkImpl{Interface: fakeClient.CoreV1().Events(metav1.NamespaceAll)})

		s := &Scheduler{
			kubeClient:    fakeClient,
			eventRecorder: eventBroadcaster.NewRecorder(runtime.NewScheme(), corev1.EventSource{Component: "test-fake-scheduler"}),
		}

		t.Run(test.name, func(t *testing.T) {
			s.recordScheduleFilterResultEvent(test.pod, test.eventReason, test.successMsg, test.schedulerErr)

			var events *corev1.EventList
			var err error

			if test.pod != nil {
				for range 5 {
					events, err = fakeClient.CoreV1().Events(test.pod.Namespace).List(context.Background(), metav1.ListOptions{})
					if err != nil {
						if len(events.Items) > 0 {
							break
						}
					}
					time.Sleep(100 * time.Millisecond)
				}
				if err != nil {
					t.Errorf("get event list err: %v", err)
				}
				event := events.Items[0]
				if test.schedulerErr != nil {
					assert.Equal(t, corev1.EventTypeWarning, event.Type)
				} else {
					assert.Equal(t, corev1.EventTypeNormal, event.Type)
				}
			} else {
				events, _ = fakeClient.CoreV1().Events(metav1.NamespaceAll).List(context.Background(), metav1.ListOptions{})
				assert.Empty(t, events.Items)
			}
		})
	}
}

func TestQuotaKeyNotEnforcedEvents(t *testing.T) {
	previous := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = previous })
	device.DevicesMap = map[string]device.Devices{
		nvidia.NvidiaGPUDevice: nvidia.InitNvidiaDevice(nvidia.NvidiaConfig{
			ResourceCountName: "nvidia.com/gpu", ResourceMemoryName: "nvidia.com/gpumem", ResourceCoreName: "nvidia.com/gpucores",
		}),
	}
	recorder := record.NewFakeRecorder(10)
	s := &Scheduler{eventRecorder: recorder, quotaManager: &device.QuotaManager{Quotas: map[string]*device.DeviceQuota{}}}
	events := func() []string {
		var got []string
		for len(recorder.Events) > 0 {
			got = append(got, <-recorder.Events)
		}
		return got
	}
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu", Namespace: "team-a"},
		Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
			"limits.nvidia.com/gpu":       resource.MustParse("4"),
			"limits.nvidia.com/gpumemory": resource.MustParse("8000"),
			"limits.nvidia.com/gpumem":    resource.MustParse("8000"),
		}},
	}
	countWarning := "Warning QuotaKeyNotEnforced limits.nvidia.com/gpu is not enforced; use requests.nvidia.com/gpu to limit the device count"
	typoWarning := "Warning QuotaKeyNotEnforced limits.nvidia.com/gpumemory is not enforced; HAMi enforces only device memory and core resources"

	s.onAddQuota(quota)
	assert.Equal(t, []string{countWarning, typoWarning}, events())

	// The quota controller rewrites the status on every pod event.
	status := quota.DeepCopy()
	status.Status.Used = corev1.ResourceList{"limits.nvidia.com/gpu": resource.MustParse("1")}
	s.onUpdateQuota(quota, status)
	assert.Empty(t, events())

	// A relist can deliver a recreated quota as an update.
	recreated := status.DeepCopy()
	recreated.UID = "recreated"
	s.onUpdateQuota(status, recreated)
	assert.Equal(t, []string{countWarning, typoWarning}, events())

	fixed := status.DeepCopy()
	delete(fixed.Spec.Hard, "limits.nvidia.com/gpumemory")
	s.onUpdateQuota(status, fixed)
	assert.Equal(t, []string{countWarning}, events())

	delete(fixed.Spec.Hard, "limits.nvidia.com/gpu")
	s.onUpdateQuota(status, fixed)
	assert.Empty(t, events())

	s.eventRecorder = nil
	s.onAddQuota(quota)
}
