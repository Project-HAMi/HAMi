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

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/monitor/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// idleThreshold is set by --idle-threshold. Zero turns the idle signal off.
var idleThreshold time.Duration

// idleSignal is nil unless --idle-threshold is set.
var idleSignal *idleTracker

const (
	idleEventReason   = "GPUIdle"
	activeEventReason = "GPUActive"
	idleEventSource   = "hami-vgpu-monitor"
	idleAPITimeout    = 10 * time.Second
)

// idleTracker marks Pods whose vGPU containers have launched no CUDA kernel
// for longer than threshold. The annotation on the Pod is its only state, so
// a restarted monitor neither repeats nor loses a transition, and the API is
// written only when a Pod becomes idle or active again.
type idleTracker struct {
	client    kubernetes.Interface
	threshold time.Duration
	nodeName  string
	now       func() time.Time
}

func newIdleTracker(client kubernetes.Interface, threshold time.Duration, nodeName string) *idleTracker {
	return &idleTracker{client: client, threshold: threshold, nodeName: nodeName, now: time.Now}
}

// lastKernelByPod returns, per Pod UID, the most recent kernel launch of its
// containers in Unix seconds, so a Pod is idle only when all its containers
// are. A Pod with a container that reports no launch time (a whole-GPU
// container without HAMi-core) is left out, since its activity is unknown.
// It reads the shared regions under the lister lock and copies the values
// out, so no API call runs while the mappings are pinned.
func lastKernelByPod(lister *nvidia.ContainerLister) map[string]int64 {
	lister.Lock()
	defer lister.UnLock()
	last := map[string]int64{}
	unknown := map[string]bool{}
	for _, c := range lister.ListContainers() {
		launched := c.Info.LastKernelTime()
		if launched <= 0 {
			unknown[c.PodUID] = true
			continue
		}
		if launched > last[c.PodUID] {
			last[c.PodUID] = launched
		}
	}
	for uid := range unknown {
		delete(last, uid)
	}
	return last
}

// sync annotates the Pods that became idle and clears the ones that launched
// a kernel again, with one Event for each change.
func (t *idleTracker) sync(ctx context.Context, lister *nvidia.ContainerLister) {
	last := lastKernelByPod(lister)
	if len(last) == 0 {
		return
	}
	pods, err := lister.PodLister().List(labels.Everything())
	if err != nil {
		klog.ErrorS(err, "Failed to list pods for the idle signal")
		return
	}
	now := t.now()
	for _, pod := range pods {
		launched, ok := last[string(pod.UID)]
		if !ok || pod.DeletionTimestamp != nil ||
			pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		since := time.Unix(launched, 0).UTC()
		idle := now.Sub(since) >= t.threshold
		marked, isMarked := pod.Annotations[util.GPUIdleSinceAnnotation]
		switch {
		case idle && !isMarked:
			value := since.Format(time.RFC3339)
			t.transition(ctx, pod, &value, idleEventReason, fmt.Sprintf(
				"No CUDA kernel launched since %s, longer than the idle threshold %s", value, t.threshold))
		case !idle && isMarked:
			t.transition(ctx, pod, nil, activeEventReason, fmt.Sprintf(
				"CUDA kernel launched at %s after being idle since %s", since.Format(time.RFC3339), marked))
		}
	}
}

// transition sets the annotation to value, or removes it when value is nil,
// and then records an Event. The patch carries the Pod UID, so it fails
// instead of marking a new Pod that took the same name. When the patch
// fails, no Event is sent and the next sync tries again.
func (t *idleTracker) transition(ctx context.Context, pod *corev1.Pod, value *string, reason, message string) {
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"uid":         pod.UID,
			"annotations": map[string]*string{util.GPUIdleSinceAnnotation: value},
		},
	})
	if err != nil {
		klog.ErrorS(err, "Failed to build the idle signal patch", "pod", klog.KObj(pod))
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, idleAPITimeout)
	defer cancel()
	if _, err := t.client.CoreV1().Pods(pod.Namespace).Patch(callCtx, pod.Name, k8stypes.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		klog.ErrorS(err, "Failed to update the idle signal", "pod", klog.KObj(pod), "reason", reason)
		return
	}
	klog.InfoS("Updated the idle signal", "pod", klog.KObj(pod), "reason", reason)
	now := metav1.NewTime(t.now())
	event := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{GenerateName: pod.Name + "-", Namespace: pod.Namespace},
		InvolvedObject: corev1.ObjectReference{
			APIVersion: "v1", Kind: "Pod", Name: pod.Name, Namespace: pod.Namespace, UID: pod.UID,
		},
		Type:           corev1.EventTypeNormal,
		Reason:         reason,
		Message:        message,
		Source:         corev1.EventSource{Component: idleEventSource, Host: t.nodeName},
		FirstTimestamp: now,
		LastTimestamp:  now,
		Count:          1,
	}
	if _, err := t.client.CoreV1().Events(pod.Namespace).Create(callCtx, event, metav1.CreateOptions{}); err != nil {
		klog.ErrorS(err, "Failed to record the idle signal event", "pod", klog.KObj(pod), "reason", reason)
	}
}
