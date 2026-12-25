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

package util

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/validate/content"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// labelCheckingClient returns a fake client holding pod that, like the API
// server, refuses a patch setting a label value Kubernetes does not allow.
func labelCheckingClient(t *testing.T, pod *corev1.Pod) *fake.Clientset {
	t.Helper()
	c := fake.NewClientset(pod)
	c.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		var patch struct {
			Metadata struct {
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
		}
		patchAction, ok := action.(k8stesting.PatchAction)
		if !ok {
			return false, nil, nil
		}
		if err := json.Unmarshal(patchAction.GetPatch(), &patch); err != nil {
			return true, nil, err
		}
		for key, value := range patch.Metadata.Labels {
			if errs := content.IsLabelValue(value); len(errs) > 0 {
				return true, nil, apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Pod").GroupKind(), pod.Name,
					field.ErrorList{field.Invalid(field.NewPath("metadata", "labels").Key(key), value, strings.Join(errs, "; "))})
			}
		}
		return false, nil, nil
	})
	oldClient := client.KubeClient
	client.KubeClient = c
	t.Cleanup(func() { client.KubeClient = oldClient })
	return c
}

func TestPatchPodAnnotationsLabelsTheNode(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "gpu-pod", Namespace: "default", UID: "gpu-pod-uid"}}
	c := labelCheckingClient(t, pod)

	assert.NilError(t, PatchPodAnnotations(pod, map[string]string{AssignedNodeAnnotations: "gpu-worker-1"}))
	got, err := c.CoreV1().Pods("default").Get(context.Background(), "gpu-pod", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, got.Annotations[AssignedNodeAnnotations], "gpu-worker-1")
	assert.Equal(t, got.Labels[AssignedNodeAnnotations], "gpu-worker-1")
}

// A node name may be 253 characters long, a label value only 63.
func TestPatchPodAnnotationsOnANodeNameTooLongForALabel(t *testing.T) {
	node := "gpu-worker-" + strings.Repeat("a", 60) + ".example.internal"
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "gpu-pod", Namespace: "default", UID: "gpu-pod-uid"}}
	c := labelCheckingClient(t, pod)

	assert.NilError(t, PatchPodAnnotations(pod, map[string]string{AssignedNodeAnnotations: node}))
	got, err := c.CoreV1().Pods("default").Get(context.Background(), "gpu-pod", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, got.Annotations[AssignedNodeAnnotations], node)
	_, labeled := got.Labels[AssignedNodeAnnotations]
	assert.Assert(t, !labeled, "the node name does not fit a label value")
}

// A pod filtered again onto such a node does not keep the label of the node it
// was filtered onto before.
func TestPatchPodAnnotationsDropsTheLabelOfAnEarlierNode(t *testing.T) {
	node := "gpu-worker-" + strings.Repeat("a", 60) + ".example.internal"
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "gpu-pod", Namespace: "default", UID: "gpu-pod-uid",
		Labels:      map[string]string{AssignedNodeAnnotations: "gpu-worker-1", "app": "train"},
		Annotations: map[string]string{AssignedNodeAnnotations: "gpu-worker-1"},
	}}
	c := labelCheckingClient(t, pod)

	assert.NilError(t, PatchPodAnnotations(pod, map[string]string{AssignedNodeAnnotations: node}))
	got, err := c.CoreV1().Pods("default").Get(context.Background(), "gpu-pod", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, got.Annotations[AssignedNodeAnnotations], node)
	_, labeled := got.Labels[AssignedNodeAnnotations]
	assert.Assert(t, !labeled, "the label still names gpu-worker-1")
	assert.Equal(t, got.Labels["app"], "train")
}
