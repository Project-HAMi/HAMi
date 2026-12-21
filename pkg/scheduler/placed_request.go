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
	corev1 "k8s.io/api/core/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// changedPlacedRequest reports a request annotation or label that an update
// adds, changes or removes on a pod the scheduler has placed. A backend reads
// these from the pods already on a device to decide which pods may join it or
// what to allocate, so a changed value would let in a pod the placed one keeps
// out. Nothing in HAMi writes them after a pod is created. Before placement
// they can still be fixed.
func changedPlacedRequest(oldPod, newPod *corev1.Pod) (string, bool) {
	if oldPod.Annotations[util.AssignedNodeAnnotations] == "" || usesOtherScheduler(oldPod) {
		return "", false
	}
	for _, dev := range device.GetDevices() {
		reader, ok := dev.(device.PlacedRequestReader)
		if !ok || !podUsesDevice(oldPod, dev) {
			continue
		}
		for _, key := range reader.PlacedRequestAnnotations() {
			if valueChanged(oldPod.Annotations, newPod.Annotations, key) {
				return "annotation " + key, true
			}
		}
		for _, key := range reader.PlacedRequestLabels() {
			if valueChanged(oldPod.Labels, newPod.Labels, key) {
				return "label " + key, true
			}
		}
	}
	return "", false
}

// podUsesDevice reports whether a container of the pod asks dev for a device.
func podUsesDevice(pod *corev1.Pod, dev device.Devices) bool {
	for _, containers := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for i := range containers {
			if containerUsesDevice(dev, &containers[i]) {
				return true
			}
		}
	}
	return false
}

func valueChanged(oldValues, newValues map[string]string, key string) bool {
	oldValue, oldFound := oldValues[key]
	value, found := newValues[key]
	return oldFound != found || oldValue != value
}
