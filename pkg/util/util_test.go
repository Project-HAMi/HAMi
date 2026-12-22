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

package util

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Project-HAMi/HAMi/pkg/util/client"
	"github.com/Project-HAMi/HAMi/pkg/util/nodelock"
)

var inRequestDevices map[string]string

func init() {
	inRequestDevices = make(map[string]string)
	inRequestDevices["NVIDIA"] = "hami.io/vgpu-devices-to-allocate"
}
func TestRemoveAnnotation(t *testing.T) {
	client.KubeClient = fake.NewClientset()
	client.KubeClient.CoreV1().Nodes().Create(context.TODO(), &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-worker2"},
	}, metav1.CreateOptions{})
	type args struct {
		devType string
		nn      string
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
	}{
		{
			name: "node not found",
			args: args{
				devType: "huawei.com/Ascend910",
				nn:      "node-worker1",
			},
			wantErr: true,
		},
		{
			name: "remove annotations",
			args: args{
				devType: "huawei.com/Ascend910",
				nn:      "node-worker2",
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := MarkAnnotationsToDelete(tt.args.devType, tt.args.nn); (err != nil) != tt.wantErr {
				t.Errorf("RemoveAnnotation() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestGetPendingPod(t *testing.T) {
	client.KubeClient = fake.NewClientset()
	// Create test node and pod

	podList := []*corev1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pending-pod",
				Namespace: "default",
				Annotations: map[string]string{
					BindTimeAnnotations:     "2024-01-01T00:00:00Z",
					DeviceBindPhase:         DeviceBindAllocating,
					AssignedNodeAnnotations: "test-node-0",
				},
			},
			Spec: corev1.PodSpec{NodeName: "test-node-0"},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "ignore-pod-0",
				Namespace:   "default",
				Annotations: map[string]string{},
			},
			Spec: corev1.PodSpec{NodeName: "test-node-0"},
			Status: corev1.PodStatus{
				Phase: corev1.PodFailed,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "ignore-pod-1",
				Namespace:   "default",
				Annotations: map[string]string{},
			},
			Spec: corev1.PodSpec{NodeName: "test-node-0"},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ignore-pod-2",
				Namespace: "default",
				Annotations: map[string]string{
					BindTimeAnnotations:     "2024-01-01T00:00:00Z",
					AssignedNodeAnnotations: "test-node-0",
				},
			},
			Spec: corev1.PodSpec{NodeName: "test-node-0"},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ignore-pod-3",
				Namespace: "default",
				Annotations: map[string]string{
					BindTimeAnnotations:     "2024-01-01T00:00:00Z",
					DeviceBindPhase:         "",
					AssignedNodeAnnotations: "test-node-2",
				},
			},
			Spec: corev1.PodSpec{NodeName: "test-node-2"},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ignore-pod-4",
				Namespace: "default",
				Annotations: map[string]string{
					BindTimeAnnotations: "2024-01-01T00:00:00Z",
					DeviceBindPhase:     DeviceBindAllocating,
				},
			},
			Spec: corev1.PodSpec{NodeName: "test-node-2"},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
			},
		},
	}

	for _, pod := range podList {
		client.KubeClient.CoreV1().Pods("default").Create(context.TODO(), pod, metav1.CreateOptions{})
	}

	node0 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-node-0",
			Annotations: map[string]string{},
		},
	}
	client.KubeClient.CoreV1().Nodes().Create(context.TODO(), node0, metav1.CreateOptions{})

	allocatedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "allocated-pod",
			Namespace: "default",
			Annotations: map[string]string{
				DeviceBindPhase:         DeviceBindAllocating,
				AssignedNodeAnnotations: "test-node-1",
			},
		},
		Spec: corev1.PodSpec{NodeName: "test-node-1"},
		Status: corev1.PodStatus{
			Phase: corev1.PodPhase(corev1.PodInitialized),
		},
	}
	client.KubeClient.CoreV1().Pods("default").Create(context.TODO(), allocatedPod, metav1.CreateOptions{})

	node1 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node-1",
			Annotations: map[string]string{
				nodelock.NodeLockKey: nodelock.GenerateNodeLockKeyByPod(allocatedPod),
			},
		},
	}
	client.KubeClient.CoreV1().Nodes().Create(context.TODO(), node1, metav1.CreateOptions{})

	tests := []struct {
		name    string
		node    string
		wantErr bool
		want    *corev1.Pod
	}{
		{
			// test-node-0 carries no lock. A pending pod whose own annotations
			// name the node used to be served from here, which is how one pod's
			// devices reached another (issue #3076).
			name:    "node without a lock serves nothing",
			node:    "test-node-0",
			wantErr: true,
		},
		{
			name:    "find allocated pod",
			node:    "test-node-1",
			wantErr: false,
			want:    allocatedPod,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := GetPendingPod(context.TODO(), tt.node)
			if (err != nil) != tt.wantErr {
				t.Errorf("GetPendingPod() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr {
				assert.Equal(t, got.Name, tt.want.Name)
			}
		})
	}
}

// TestGetPendingPodIgnoresHandWrittenAnnotations guards the fix for issue
// #3076. GetPendingPod used to fall back to picking a pending pod out of the
// node's list by hami.io/bind-time, hami.io/bind-phase and hami.io/vgpu-node
// alone, none of which need more rbac than creating the pod. Writing the node
// lock does. Only the lock now decides, so a pod that carries the annotations
// without one is no longer served, whether it wrote them itself or gained them
// through a path admission does not see (issue #3041).
func TestGetPendingPodIgnoresHandWrittenAnnotations(t *testing.T) {
	client.KubeClient = fake.NewClientset()

	// Nothing about this pod says the scheduler produced it: no NodeName set
	// by a Binding, no bind-phase transition through PatchPodAnnotations. It
	// is exactly what a hand-written manifest, or a post-create PATCH, would
	// produce.
	handWritten := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hand-written",
			Namespace: "default",
			Annotations: map[string]string{
				BindTimeAnnotations:     "2024-01-01T00:00:00Z",
				DeviceBindPhase:         DeviceBindAllocating,
				AssignedNodeAnnotations: "gpu-node-1",
			},
		},
		Spec:   corev1.PodSpec{NodeName: "gpu-node-1"},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
	if _, err := client.KubeClient.CoreV1().Pods("default").Create(context.TODO(), handWritten, metav1.CreateOptions{}); err != nil {
		t.Fatalf("failed to seed the pod: %v", err)
	}
	if _, err := client.KubeClient.CoreV1().Nodes().Create(context.TODO(), &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-node-1"},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("failed to seed the node: %v", err)
	}

	got, err := GetPendingPod(context.TODO(), "gpu-node-1")
	if err == nil {
		t.Fatalf("GetPendingPod() served %s, which no node lock names", got.Name)
	}
}

// TestGetPendingPodRejectsPodTheLockWasNotTakenFor covers a lock that names a
// pod by namespace and name only. The failing cases are pods that carry the
// name the lock records but are not the pod the scheduler locked this node for,
// so their allocation must not be served here and their bind phase must not be
// touched. The passing cases are pods that are.
func TestGetPendingPodRejectsPodTheLockWasNotTakenFor(t *testing.T) {
	const node = "gpu-node-1"
	lockTime := time.Now().Add(-time.Minute)
	locked := func(mutate func(*corev1.Pod)) *corev1.Pod {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "locked",
				Namespace:         "default",
				CreationTimestamp: metav1.NewTime(lockTime.Add(-time.Minute)),
				Annotations: map[string]string{
					DeviceBindPhase:         DeviceBindAllocating,
					AssignedNodeAnnotations: node,
				},
			},
			Spec:   corev1.PodSpec{NodeName: node},
			Status: corev1.PodStatus{Phase: corev1.PodPending},
		}
		if mutate != nil {
			mutate(pod)
		}
		return pod
	}

	tests := []struct {
		name    string
		pod     *corev1.Pod
		wantErr string
	}{
		{
			name: "pod the lock was taken for",
			pod:  locked(nil),
		},
		{
			name: "pod bound to another node",
			pod: locked(func(p *corev1.Pod) {
				p.Spec.NodeName = "gpu-node-2"
			}),
			wantErr: `which is bound to node "gpu-node-2"`,
		},
		{
			name: "pod not bound yet",
			pod: locked(func(p *corev1.Pod) {
				p.Spec.NodeName = ""
			}),
			wantErr: `which is bound to node ""`,
		},
		{
			name: "pod the scheduler assigned to another node",
			pod: locked(func(p *corev1.Pod) {
				p.Annotations[AssignedNodeAnnotations] = "gpu-node-2"
			}),
			wantErr: `which the scheduler assigned to node "gpu-node-2"`,
		},
		{
			name: "pod that already finished allocating",
			pod: locked(func(p *corev1.Pod) {
				p.Annotations[DeviceBindPhase] = DeviceBindSuccess
			}),
			wantErr: `whose bind phase is "success"`,
		},
		{
			name: "pod without a bind phase",
			pod: locked(func(p *corev1.Pod) {
				delete(p.Annotations, DeviceBindPhase)
			}),
			wantErr: `whose bind phase is ""`,
		},
		{
			// A StatefulSet replacement scheduled to the same node keeps the
			// lock its predecessor left, with the predecessor's timestamp.
			name: "pod recreated under the same name after the lock was taken",
			pod: locked(func(p *corev1.Pod) {
				p.CreationTimestamp = metav1.NewTime(lockTime.Add(time.Minute))
			}),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client.KubeClient = fake.NewClientset(tt.pod, &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: node,
					Annotations: map[string]string{
						nodelock.NodeLockKey: lockTime.Format(time.RFC3339Nano) + nodelock.NodeLockSep +
							"default" + nodelock.NodeLockSep + "locked",
					},
				},
			})
			got, err := GetPendingPod(context.TODO(), node)
			if tt.wantErr == "" {
				assert.NilError(t, err)
				assert.Equal(t, got.Name, "locked")
				return
			}
			assert.ErrorContains(t, err, tt.wantErr)
			assert.Assert(t, got == nil)
		})
	}
}

func TestGetAllocatePodByNode(t *testing.T) {
	client.KubeClient = fake.NewClientset()

	emptyPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "",
			Namespace: "",
		},
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod0",
			Namespace: "default",
		},
	}
	client.KubeClient.CoreV1().Pods("default").Create(context.TODO(), pod, metav1.CreateOptions{})

	emptyNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-node-0",
			Annotations: map[string]string{},
		},
	}
	client.KubeClient.CoreV1().Nodes().Create(context.TODO(), emptyNode, metav1.CreateOptions{})

	node0 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node-1",
			Annotations: map[string]string{
				nodelock.NodeLockKey: nodelock.GenerateNodeLockKeyByPod(emptyPod),
			},
		},
	}
	client.KubeClient.CoreV1().Nodes().Create(context.TODO(), node0, metav1.CreateOptions{})

	node1 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node-2",
			Annotations: map[string]string{
				nodelock.NodeLockKey: nodelock.GenerateNodeLockKeyByPod(pod),
			},
		},
	}
	client.KubeClient.CoreV1().Nodes().Create(context.TODO(), node1, metav1.CreateOptions{})

	tests := []struct {
		name    string
		node    string
		wantErr bool
		want    *corev1.Pod
	}{
		{
			name:    "node not found",
			node:    "non-existent",
			wantErr: true,
			want:    nil,
		},
		{
			name:    "Missing NodeLockKey Annotation",
			node:    "test-node-0",
			wantErr: false,
			want:    nil,
		},
		{
			name:    "Missing ns and name",
			node:    "test-node-1",
			wantErr: false,
			want:    nil,
		},
		{
			name:    "finding allocated pod",
			node:    "test-node-2",
			wantErr: false,
			want:    pod,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := GetAllocatePodByNode(context.TODO(), tt.node)
			if (err != nil) != tt.wantErr {
				t.Errorf("GetAllocatePodByNode() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr && got != nil {
				assert.Equal(t, got.Name, tt.want.Name)
			}
		})
	}
}
func TestPatchPodAnnotations(t *testing.T) {
	client.KubeClient = fake.NewClientset()

	// Create test pod
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
		},
	}

	client.KubeClient.CoreV1().Pods("default").Create(context.TODO(), pod, metav1.CreateOptions{})

	tests := []struct {
		name        string
		pod         *corev1.Pod
		annotations map[string]string
		wantErr     bool
	}{
		{
			name: "patch with valid annotations",
			pod:  pod,
			annotations: map[string]string{
				"test-key":              "test-value",
				AssignedNodeAnnotations: "node1",
			},
			wantErr: false,
		},
		{
			name: "patch non-existent pod",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "non-existent",
					Namespace: "default",
				},
			},
			annotations: map[string]string{
				"test-key": "test-value",
			},
			wantErr: true,
		},
		{
			name: "patch nil pod",
			pod:  nil,
			annotations: map[string]string{
				"test-key": "test-value",
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := PatchPodAnnotations(tt.pod, tt.annotations)
			if (err != nil) != tt.wantErr {
				t.Errorf("PatchPodAnnotations() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func Test_IsPodInTerminatedState(t *testing.T) {
	tests := []struct {
		name string
		args *corev1.Pod
		want bool
	}{
		{
			name: "pod in failed state",
			args: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodFailed,
				},
			},
			want: true,
		},
		{
			name: "pod in succeeded state",
			args: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodSucceeded,
				},
			},
			want: true,
		},
		{
			name: "pod in running state",
			args: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			want: false,
		},
		{
			name: "pod in pending state",
			args: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
				},
			},
			want: false,
		},
		{
			name: "pod in unknown state",
			args: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodUnknown,
				},
			},
			want: false,
		},
		{
			name: "pod is nil",
			args: nil,
			want: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := IsPodInTerminatedState(test.args)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestIsPodGroupMember(t *testing.T) {
	podGroupName := "my-training-job"
	emptyPodGroupName := ""

	tests := []struct {
		name string
		pod  *corev1.Pod
		want bool
	}{
		{
			name: "nil pod",
			pod:  nil,
			want: false,
		},
		{
			name: "no group membership at all",
			pod:  &corev1.Pod{},
			want: false,
		},
		{
			name: "scheduler-plugins Coscheduling label present",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{PodGroupLabel: podGroupName},
				},
			},
			want: true,
		},
		{
			name: "coscheduling label present but empty",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{PodGroupLabel: ""},
				},
			},
			want: false,
		},
		{
			name: "native GenericWorkload PodGroup via Spec.SchedulingGroup",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					SchedulingGroup: &corev1.PodSchedulingGroup{
						PodGroupName: &podGroupName,
					},
				},
			},
			want: true,
		},
		{
			name: "Spec.SchedulingGroup set but PodGroupName nil",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					SchedulingGroup: &corev1.PodSchedulingGroup{},
				},
			},
			want: false,
		},
		{
			name: "Spec.SchedulingGroup set but PodGroupName empty",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					SchedulingGroup: &corev1.PodSchedulingGroup{
						PodGroupName: &emptyPodGroupName,
					},
				},
			},
			want: false,
		},
		{
			name: "both coscheduling label and native SchedulingGroup present",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{PodGroupLabel: podGroupName},
				},
				Spec: corev1.PodSpec{
					SchedulingGroup: &corev1.PodSchedulingGroup{
						PodGroupName: &podGroupName,
					},
				},
			},
			want: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := IsPodGroupMember(test.pod)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestPatchPodLabels(t *testing.T) {
	client.KubeClient = fake.NewClientset()

	// Create test pod
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			Labels:    map[string]string{},
		},
	}

	client.KubeClient.CoreV1().Pods("default").Create(context.TODO(), pod, metav1.CreateOptions{})

	tests := []struct {
		name      string
		namespace string
		podName   string
		labels    map[string]string
		wantErr   bool
	}{
		{
			name:      "patch with valid labels",
			namespace: "default",
			podName:   "test-pod",
			labels: map[string]string{
				HAMiRoleLabel: HAMiRoleLabelValueLeader,
			},
			wantErr: false,
		},
		{
			name:      "update existing label",
			namespace: "default",
			podName:   "test-pod",
			labels: map[string]string{
				HAMiRoleLabel: HAMiRoleLabelValueFollower,
			},
			wantErr: false,
		},
		{
			name:      "add multiple labels",
			namespace: "default",
			podName:   "test-pod",
			labels: map[string]string{
				"test-key1": "test-value1",
				"test-key2": "test-value2",
			},
			wantErr: false,
		},
		{
			name:      "patch non-existent pod",
			namespace: "default",
			podName:   "non-existent",
			labels: map[string]string{
				HAMiRoleLabel: HAMiRoleLabelValueLeader,
			},
			wantErr: true,
		},
		{
			name:      "patch non-existent namespace",
			namespace: "non-existent",
			podName:   "test-pod",
			labels: map[string]string{
				HAMiRoleLabel: HAMiRoleLabelValueLeader,
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := PatchPodLabels(tt.namespace, tt.podName, tt.labels)
			if (err != nil) != tt.wantErr {
				t.Errorf("PatchPodLabels() error = %v, wantErr %v", err, tt.wantErr)
			}
			// If success, verify the labels were patched
			if err == nil {
				updatedPod, getErr := client.KubeClient.CoreV1().Pods(tt.namespace).Get(context.TODO(), tt.podName, metav1.GetOptions{})
				if getErr != nil {
					t.Errorf("Failed to get updated pod: %v", getErr)
					return
				}
				for k, v := range tt.labels {
					if updatedPod.Labels[k] != v {
						t.Errorf("Label %s = %s, want %s", k, updatedPod.Labels[k], v)
					}
				}
			}
		})
	}
}

func Test_IsPodTerminating(t *testing.T) {
	now := metav1.Now()
	tests := []struct {
		name string
		args *corev1.Pod
		want bool
	}{
		{
			name: "pod with deletion timestamp (terminating)",
			args: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					DeletionTimestamp: &now,
				},
			},
			want: true,
		},
		{
			name: "pod without deletion timestamp (normal)",
			args: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{},
			},
			want: false,
		},
		{
			name: "pod is nil",
			args: nil,
			want: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := IsPodTerminating(test.args)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestGetGPUSchedulerPolicyByPod(t *testing.T) {
	tests := []struct {
		name          string
		defaultPolicy string
		pod           *corev1.Pod
		want          string
	}{
		{"nil pod", "binpack", nil, "binpack"},
		{"no annotation", "binpack", &corev1.Pod{}, "binpack"},
		{"other annotations", "binpack", &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{"other-annotation": "value"},
			},
		}, "binpack"},
		{"with annotation", "binpack", &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{GPUSchedulerPolicyAnnotationKey: "spread"},
			},
		}, "spread"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, GetGPUSchedulerPolicyByPod(tt.defaultPolicy, tt.pod))
		})
	}
}

func TestPolicyContains(t *testing.T) {
	tests := []struct {
		name   string
		policy string
		target SchedulerPolicyName
		want   bool
	}{
		{"single value match", "mutex", GPUSchedulerPolicyMutex, true},
		{"single value no match", "spread", GPUSchedulerPolicyMutex, false},
		{"empty policy", "", GPUSchedulerPolicyMutex, false},
		{"comma list match first", "mutex,spread", GPUSchedulerPolicyMutex, true},
		{"comma list match last", "spread,numa,mutex", GPUSchedulerPolicyMutex, true},
		{"comma list no match", "binpack,spread", GPUSchedulerPolicyMutex, false},
		{"comma list with spaces", "mutex, spread, numa", GPUSchedulerPolicyNuma, true},
		{"chain of sort keys, no filter", "binpack,spread,numa", GPUSchedulerPolicyTopology, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, PolicyContains(tt.policy, tt.target))
		})
	}
}

func TestSchedulerPolicyName_String(t *testing.T) {
	tests := []struct {
		policy SchedulerPolicyName
		want   string
	}{
		{NodeSchedulerPolicyBinpack, "binpack"},
		{NodeSchedulerPolicySpread, "spread"},
		{GPUSchedulerPolicyTopology, "topology-aware"},
		{SchedulerPolicyName("custom"), "custom"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.policy.String())
		})
	}
}

func TestEmitNodeWarningEvent(t *testing.T) {
	const (
		nodeName = "test-node"
		nodeUID  = types.UID("test-uid-1234")
		reason   = "AsymmetricGPUP2PLink"
		msg1     = "first message"
		msg2     = "updated message"
	)
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName,
			UID:  nodeUID,
		},
	}
	dedupWindow := time.Hour

	t.Run("no existing event creates new event", func(t *testing.T) {
		client.KubeClient = fake.NewClientset()

		EmitNodeWarningEvent(node, reason, msg1, dedupWindow)

		events, err := client.KubeClient.CoreV1().Events(corev1.NamespaceDefault).List(
			context.TODO(), metav1.ListOptions{})
		assert.NilError(t, err)
		assert.Equal(t, 1, len(events.Items))
		assert.Equal(t, reason, events.Items[0].Reason)
		assert.Equal(t, msg1, events.Items[0].Message)
		assert.Equal(t, int32(1), events.Items[0].Count)
		assert.Equal(t, corev1.EventTypeWarning, events.Items[0].Type)
	})

	t.Run("existing event within dedupWindow updates count and message", func(t *testing.T) {
		past := metav1.NewTime(time.Now().Add(-30 * time.Minute)) // within 1h window
		existing := &corev1.Event{
			ObjectMeta: metav1.ObjectMeta{
				Name:      nodeName + "-existing",
				Namespace: corev1.NamespaceDefault,
			},
			InvolvedObject: corev1.ObjectReference{
				Kind: "Node",
				Name: nodeName,
				UID:  nodeUID,
			},
			Reason:         reason,
			Message:        msg1,
			Type:           corev1.EventTypeWarning,
			Count:          3,
			FirstTimestamp: past,
			LastTimestamp:  past,
		}
		client.KubeClient = fake.NewClientset(existing)

		EmitNodeWarningEvent(node, reason, msg2, dedupWindow)

		events, err := client.KubeClient.CoreV1().Events(corev1.NamespaceDefault).List(
			context.TODO(), metav1.ListOptions{})
		assert.NilError(t, err)
		// Must still be exactly one event, no new object created.
		assert.Equal(t, 1, len(events.Items))
		assert.Equal(t, int32(4), events.Items[0].Count)
		assert.Equal(t, msg2, events.Items[0].Message)
	})

	t.Run("existing event outside dedupWindow creates new event", func(t *testing.T) {
		old := metav1.NewTime(time.Now().Add(-2 * time.Hour)) // outside 1h window
		existing := &corev1.Event{
			ObjectMeta: metav1.ObjectMeta{
				Name:      nodeName + "-old",
				Namespace: corev1.NamespaceDefault,
			},
			InvolvedObject: corev1.ObjectReference{
				Kind: "Node",
				Name: nodeName,
				UID:  nodeUID,
			},
			Reason:         reason,
			Message:        msg1,
			Type:           corev1.EventTypeWarning,
			Count:          1,
			FirstTimestamp: old,
			LastTimestamp:  old,
		}
		client.KubeClient = fake.NewClientset(existing)

		EmitNodeWarningEvent(node, reason, msg2, dedupWindow)

		events, err := client.KubeClient.CoreV1().Events(corev1.NamespaceDefault).List(
			context.TODO(), metav1.ListOptions{})
		assert.NilError(t, err)
		// Old event still present plus one new event.
		assert.Equal(t, 2, len(events.Items))
	})
}

func TestEmitNodeWarningEventWithContextListFailure(t *testing.T) {
	previous := client.KubeClient
	t.Cleanup(func() { client.KubeClient = previous })

	for _, tc := range []struct {
		name       string
		cancel     bool
		wantCreate bool
	}{
		{name: "canceled list", cancel: true},
		{name: "ordinary list error creates warning", wantCreate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := fake.NewClientset()
			client.KubeClient = cs
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cs.PrependReactor("list", "events", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
				if tc.cancel {
					cancel()
					return true, nil, context.Canceled
				}
				return true, nil, errors.New("list failed")
			})

			EmitNodeWarningEventWithContext(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}}, "Test", "warning", time.Minute)
			actions := cs.Actions()
			wantActions := 1
			if tc.wantCreate {
				wantActions++
			}
			assert.Equal(t, len(actions), wantActions)
			assert.Equal(t, actions[0].GetVerb(), "list")
			if tc.wantCreate {
				assert.Equal(t, actions[1].GetVerb(), "create")
			}
		})
	}
}

func TestIsSidecarContainer(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	other := corev1.ContainerRestartPolicy("Never")

	assert.Assert(t, !IsSidecarContainer(nil))
	assert.Assert(t, !IsSidecarContainer(&corev1.Container{Name: "c"}))
	assert.Assert(t, !IsSidecarContainer(&corev1.Container{Name: "c", RestartPolicy: &other}))
	assert.Assert(t, IsSidecarContainer(&corev1.Container{Name: "c", RestartPolicy: &always}))
}

func TestAllNonSidecarInitContainersSucceeded(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	sidecar := corev1.Container{Name: "sc", RestartPolicy: &always}
	initC := corev1.Container{Name: "init"} // nil restartPolicy → regular init

	term0 := corev1.ContainerStatus{Name: "init",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}}
	term1 := corev1.ContainerStatus{Name: "init",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}}
	running := corev1.ContainerStatus{Name: "init",
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}
	scRunning := corev1.ContainerStatus{Name: "sc",
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}
	// A crash-looping sidecar momentarily shows Terminated exit 0, the
	// exit-0 gap from the design. It must be irrelevant to the gate.
	scGap := corev1.ContainerStatus{Name: "sc",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}}

	cases := []struct {
		name   string
		spec   []corev1.Container
		status []corev1.ContainerStatus
		want   bool
	}{
		{"no init containers", nil, nil, false},
		{"init running, sidecar running", []corev1.Container{initC, sidecar}, []corev1.ContainerStatus{running, scRunning}, false},
		{"init exit0, sidecar running", []corev1.Container{initC, sidecar}, []corev1.ContainerStatus{term0, scRunning}, true},
		{"init exit0, sidecar in exit-0 gap", []corev1.Container{initC, sidecar}, []corev1.ContainerStatus{term0, scGap}, true},
		{"init running, sidecar in exit-0 gap must NOT open gate", []corev1.Container{initC, sidecar}, []corev1.ContainerStatus{running, scGap}, false},
		{"init nonzero exit holds", []corev1.Container{initC, sidecar}, []corev1.ContainerStatus{term1, scRunning}, false},
		{"all sidecars: gate immediately satisfied", []corev1.Container{sidecar}, []corev1.ContainerStatus{scRunning}, true},
		{"missing status for non-sidecar init", []corev1.Container{initC, sidecar}, []corev1.ContainerStatus{scRunning}, false},
		{"plain init pod, all exit0 (legacy behavior)", []corev1.Container{initC}, []corev1.ContainerStatus{term0}, true},
		{"plain init pod, still running (legacy behavior)", []corev1.Container{initC}, []corev1.ContainerStatus{running}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{
				Spec:   corev1.PodSpec{InitContainers: tc.spec},
				Status: corev1.PodStatus{InitContainerStatuses: tc.status},
			}
			got := AllNonSidecarInitContainersSucceeded(pod)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestPatchNodeLabels_NilNode(t *testing.T) {
	err := PatchNodeLabels(nil, map[string]string{"hami.io/test": "bar"})
	assert.ErrorContains(t, err, "node is nil")
}

func TestPatchNodeLabels_ValidNode(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node-labels",
		},
	}
	oldClient := client.KubeClient
	t.Cleanup(func() { client.KubeClient = oldClient })
	client.KubeClient = fake.NewClientset(node)

	err := PatchNodeLabels(node, map[string]string{"hami.io/lupine-server": ""})
	assert.NilError(t, err)

	updated, err := client.KubeClient.CoreV1().Nodes().Get(context.TODO(), "test-node-labels", metav1.GetOptions{})
	assert.NilError(t, err)
	value, ok := updated.Labels["hami.io/lupine-server"]
	assert.Assert(t, ok)
	assert.Equal(t, "", value)
}

func TestRemoveNodeLabels_ValidNode(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node-remove-labels",
			Labels: map[string]string{
				"hami.io/lupine-server": "",
			},
		},
	}
	oldClient := client.KubeClient
	t.Cleanup(func() { client.KubeClient = oldClient })
	client.KubeClient = fake.NewClientset(node)

	err := RemoveNodeLabels(node, "hami.io/lupine-server")
	assert.NilError(t, err)

	updated, err := client.KubeClient.CoreV1().Nodes().Get(context.TODO(), "test-node-remove-labels", metav1.GetOptions{})
	assert.NilError(t, err)
	_, hasLabel := updated.Labels["hami.io/lupine-server"]
	assert.Assert(t, !hasLabel)
}

func TestPatchNodeAnnotations_NilNode(t *testing.T) {
	err := PatchNodeAnnotations(nil, map[string]string{"hami.io/test": "bar"})
	assert.ErrorContains(t, err, "node is nil")
}

func TestPatchNodeAnnotations_ValidNode(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
		},
	}
	oldClient := client.KubeClient
	t.Cleanup(func() { client.KubeClient = oldClient })
	client.KubeClient = fake.NewClientset(node)

	err := PatchNodeAnnotations(node, map[string]string{"hami.io/test": "bar"})
	assert.NilError(t, err)

	updated, err := client.KubeClient.CoreV1().Nodes().Get(context.TODO(), "test-node", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, "bar", updated.Annotations["hami.io/test"])
}

func TestRemoveNodeAnnotation_NilNode(t *testing.T) {
	err := RemoveNodeAnnotation(nil, "hami.io/test")
	assert.ErrorContains(t, err, "node is nil")
}

func TestRemoveNodeAnnotation_ValidNode(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
			Annotations: map[string]string{
				"hami.io/test": "bar",
			},
		},
	}
	oldClient := client.KubeClient
	t.Cleanup(func() { client.KubeClient = oldClient })
	client.KubeClient = fake.NewClientset(node)

	err := RemoveNodeAnnotation(node, "hami.io/test")
	assert.NilError(t, err)

	updated, err := client.KubeClient.CoreV1().Nodes().Get(context.TODO(), "test-node", metav1.GetOptions{})
	assert.NilError(t, err)
	_, hasAnno := updated.Annotations["hami.io/test"]
	assert.Assert(t, !hasAnno)
}

func TestPatchNodeAnnotations_NilClient(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node"}}
	oldClient := client.KubeClient
	t.Cleanup(func() { client.KubeClient = oldClient })
	client.KubeClient = nil
	err := PatchNodeAnnotations(node, map[string]string{"hami.io/test": "bar"})
	assert.ErrorContains(t, err, "kubernetes client is not initialized")
}

func TestGetNode(t *testing.T) {
	tests := []struct {
		name        string
		setupClient func() kubernetes.Interface
		nodeName    string
		wantErr     bool
		checkNode   func(*testing.T, *corev1.Node)
		checkErr    func(*testing.T, error)
	}{
		{
			name: "empty node name",
			setupClient: func() kubernetes.Interface {
				return fake.NewClientset()
			},
			nodeName: "",
			wantErr:  true,
		},
		{
			name: "client not initialized",
			setupClient: func() kubernetes.Interface {
				return nil
			},
			nodeName: "test-node",
			wantErr:  true,
		},
		{
			name: "node not found",
			setupClient: func() kubernetes.Interface {
				clientset := fake.NewClientset()
				return clientset
			},
			nodeName: "non-existent-node",
			wantErr:  true,
			checkErr: func(t *testing.T, err error) {
				var statusErr *apierrors.StatusError
				if !errors.As(err, &statusErr) {
					t.Fatalf("errors.As(*StatusError) = false; want true (got type %T)", err)
				}
				if !apierrors.IsNotFound(statusErr) {
					t.Errorf("expected unwrapped error to be NotFound, got %v", statusErr)
				}
				if !apierrors.IsNotFound(err) {
					t.Errorf("apierrors.IsNotFound(wrappedErr) = false; wrapping with %%w is required to preserve the error chain")
				}
			},
		},
		{
			name: "success",
			setupClient: func() kubernetes.Interface {
				clientset := fake.NewClientset()
				clientset.CoreV1().Nodes().Create(context.TODO(), &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: "test-node"},
				}, metav1.CreateOptions{})
				return clientset
			},
			nodeName: "test-node",
			wantErr:  false,
			checkNode: func(t *testing.T, node *corev1.Node) {
				assert.Equal(t, node.Name, "test-node")
			},
		},
		{
			name: "unauthorized",
			setupClient: func() kubernetes.Interface {
				clientset := fake.NewClientset()
				clientset.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
					return true, nil, apierrors.NewUnauthorized("get nodes")
				})
				return clientset
			},
			nodeName: "test-node",
			wantErr:  true,
			checkErr: func(t *testing.T, err error) {
				var statusErr *apierrors.StatusError
				if !errors.As(err, &statusErr) {
					t.Fatalf("errors.As(*StatusError) = false; want true (got type %T)", err)
				}
				if !apierrors.IsUnauthorized(statusErr) {
					t.Errorf("expected unwrapped error to be Unauthorized, got %v", statusErr)
				}
				if !apierrors.IsUnauthorized(err) {
					t.Errorf("apierrors.IsUnauthorized(wrappedErr) = false; wrapping with %%w is required to preserve the error chain")
				}
			},
		},
		{
			name: "generic error",
			setupClient: func() kubernetes.Interface {
				clientset := fake.NewClientset()
				clientset.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
					return true, nil, apierrors.NewBadRequest("generic error")
				})
				return clientset
			},
			nodeName: "test-node",
			wantErr:  true,
			checkErr: func(t *testing.T, err error) {
				var statusErr *apierrors.StatusError
				if !errors.As(err, &statusErr) {
					t.Errorf("expected error to wrap *apierrors.StatusError, got %T", err)
					return
				}
				if !apierrors.IsBadRequest(statusErr) {
					t.Errorf("expected wrapped error to be BadRequest, got %v", statusErr)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			previousClient := client.KubeClient
			client.KubeClient = tt.setupClient()
			t.Cleanup(func() { client.KubeClient = previousClient })

			got, err := GetNode(tt.nodeName)
			if (err != nil) != tt.wantErr {
				t.Errorf("GetNode() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr && tt.checkErr != nil {
				tt.checkErr(t, err)
			}
			if !tt.wantErr && tt.checkNode != nil {
				tt.checkNode(t, got)
			}
		})
	}
}

func TestPatchNodeStatusCapacity(t *testing.T) {
	fakeClient := fake.NewClientset()
	client.KubeClient = fakeClient
	nodeName := "capacity-node"

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName},
	}
	_, err := fakeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
	assert.NilError(t, err)

	resList := corev1.ResourceList{
		corev1.ResourceName("nvidia.com/gpumem"):   *resource.NewQuantity(65536, resource.DecimalSI),
		corev1.ResourceName("nvidia.com/gpucores"): *resource.NewQuantity(200, resource.DecimalSI),
	}

	err = PatchNodeStatusCapacity(node, resList)
	assert.NilError(t, err)

	updatedNode, err := fakeClient.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
	assert.NilError(t, err)

	gpuMem := updatedNode.Status.Capacity["nvidia.com/gpumem"]
	assert.Equal(t, gpuMem.Value(), int64(65536))
	gpuCores := updatedNode.Status.Capacity["nvidia.com/gpucores"]
	assert.Equal(t, gpuCores.Value(), int64(200))
}

func TestPatchNodeStatusCapacityEmptyResources(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "capacity-node-empty"}}
	err := PatchNodeStatusCapacity(node, corev1.ResourceList{})
	assert.NilError(t, err)
}

func TestPatchNodeStatusCapacityNilClient(t *testing.T) {
	previousClient := client.KubeClient
	client.KubeClient = nil
	t.Cleanup(func() { client.KubeClient = previousClient })

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "capacity-node-nil-client"}}
	resList := corev1.ResourceList{
		corev1.ResourceName("nvidia.com/gpumem"): *resource.NewQuantity(1024, resource.DecimalSI),
	}

	err := PatchNodeStatusCapacity(node, resList)
	assert.ErrorContains(t, err, "kubernetes client is not initialized")
}

func TestPatchNodeStatusCapacityPatchError(t *testing.T) {
	previousClient := client.KubeClient
	fakeClient := fake.NewClientset()
	client.KubeClient = fakeClient
	t.Cleanup(func() { client.KubeClient = previousClient })

	nodeName := "capacity-node-patch-error"
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
	_, err := fakeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
	assert.NilError(t, err)

	wantErr := fmt.Errorf("patch failed")
	fakeClient.PrependReactor("patch", "nodes", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, wantErr
	})

	resList := corev1.ResourceList{
		corev1.ResourceName("nvidia.com/gpumem"): *resource.NewQuantity(1024, resource.DecimalSI),
	}
	err = PatchNodeStatusCapacity(node, resList)
	assert.ErrorContains(t, err, wantErr.Error())
}

// A merge patch is addressed by name alone, so a patch computed for one pod
// can land on a different pod that later took the same name. Carrying the UID
// makes the write conditional: Kubernetes refuses an update that changes it.
func TestPatchPodAnnotationsPinsPodUID(t *testing.T) {
	fakeClient := fake.NewClientset()
	var patchBody []byte
	fakeClient.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		patch, ok := action.(k8stesting.PatchAction)
		if !ok {
			return false, nil, nil
		}
		patchBody = patch.GetPatch()
		return true, &corev1.Pod{}, nil
	})
	oldClient := client.KubeClient
	client.KubeClient = fakeClient
	t.Cleanup(func() { client.KubeClient = oldClient })

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-pod", Namespace: "team-a", UID: "gpu-pod-uid"},
	}
	assert.NilError(t, PatchPodAnnotations(pod, map[string]string{AssignedNodeAnnotations: "node-1"}))

	var patch struct {
		Metadata struct {
			UID types.UID `json:"uid"`
		} `json:"metadata"`
	}
	assert.NilError(t, json.Unmarshal(patchBody, &patch))
	assert.Equal(t, types.UID("gpu-pod-uid"), patch.Metadata.UID, "the patch does not pin the pod's UID")
}

// TestPatchPodAnnotationsRejectsStaleUID covers delete-and-recreate: same
// name and namespace, new UID, and a caller still holding a patch built for
// the old one. The fake clientset does not enforce UID immutability like a
// real API server does, so the reactor below stands in for that check.
func TestPatchPodAnnotationsRejectsStaleUID(t *testing.T) {
	const (
		staleUID = types.UID("old-pod-uid")
		liveUID  = types.UID("new-pod-uid")
	)

	fakeClient := fake.NewClientset()
	live := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "gpu-pod",
			Namespace:   "team-a",
			UID:         liveUID,
			Annotations: map[string]string{"pre-existing": "untouched"},
		},
	}
	_, err := fakeClient.CoreV1().Pods(live.Namespace).Create(context.TODO(), live, metav1.CreateOptions{})
	assert.NilError(t, err)

	fakeClient.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		patchAction, ok := action.(k8stesting.PatchAction)
		if !ok {
			return false, nil, nil
		}
		var patch struct {
			Metadata struct {
				UID types.UID `json:"uid"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(patchAction.GetPatch(), &patch); err != nil {
			return false, nil, err
		}
		if patch.Metadata.UID != "" && patch.Metadata.UID != liveUID {
			return true, nil, apierrors.NewConflict(
				corev1.Resource("pods"), patchAction.GetName(),
				fmt.Errorf("Precondition failed: UID in precondition: %q, UID in object meta: %q", patch.Metadata.UID, liveUID),
			)
		}
		return false, nil, nil
	})
	oldClient := client.KubeClient
	client.KubeClient = fakeClient
	t.Cleanup(func() { client.KubeClient = oldClient })

	stalePodRef := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-pod", Namespace: "team-a", UID: staleUID},
	}
	patchErr := PatchPodAnnotations(stalePodRef, map[string]string{AssignedNodeAnnotations: "node-1"})
	assert.Assert(t, apierrors.IsConflict(patchErr), "a patch carrying a stale UID must return a conflict, got: %v", patchErr)

	current, err := fakeClient.CoreV1().Pods("team-a").Get(context.TODO(), "gpu-pod", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, liveUID, current.UID, "the recreated pod's identity changed")
	_, forged := current.Annotations[AssignedNodeAnnotations]
	assert.Equal(t, false, forged, "the stale patch landed on the pod that replaced the original")
	assert.Equal(t, "untouched", current.Annotations["pre-existing"])
}

func TestPatchPodAnnotationsAndDelete(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mig-pod",
			Namespace: "default",
			UID:       types.UID("pod-uid-1"),
			Annotations: map[string]string{
				"stale-key": "old-value",
				"keep-key":  "keep-value",
				"overwrite": "old",
			},
		},
	}
	fakeClient := fake.NewClientset(pod)
	oldClient := client.KubeClient
	client.KubeClient = fakeClient
	t.Cleanup(func() { client.KubeClient = oldClient })

	err := PatchPodAnnotationsAndDelete(
		pod,
		map[string]string{"new-key": "new-value", "overwrite": "new"},
		"stale-key",
		"overwrite",
	)
	assert.NilError(t, err)

	updated, err := fakeClient.CoreV1().Pods("default").Get(context.TODO(), "mig-pod", metav1.GetOptions{})
	assert.NilError(t, err)
	_, hasStale := updated.Annotations["stale-key"]
	assert.Equal(t, false, hasStale)
	assert.Equal(t, "keep-value", updated.Annotations["keep-key"])
	assert.Equal(t, "new-value", updated.Annotations["new-key"])
	assert.Equal(t, "new", updated.Annotations["overwrite"])
}

func TestPatchPodAnnotationsAndDeletePinsResourceVersion(t *testing.T) {
	livePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "mig-pod",
			Namespace:       "default",
			UID:             types.UID("pod-uid-1"),
			ResourceVersion: "20",
			Annotations: map[string]string{
				"hami.io/vgpu-mig-allocations": `[{"gpuUUID":"GPU-mig"}]`,
			},
		},
	}
	fakeClient := fake.NewClientset(livePod)
	var seenRV string
	fakeClient.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		patchAction := action.(k8stesting.PatchAction)
		var patch struct {
			Metadata struct {
				ResourceVersion string `json:"resourceVersion"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(patchAction.GetPatch(), &patch); err != nil {
			return false, nil, err
		}
		seenRV = patch.Metadata.ResourceVersion
		if patch.Metadata.ResourceVersion != "" && patch.Metadata.ResourceVersion != livePod.ResourceVersion {
			return true, nil, apierrors.NewConflict(
				corev1.Resource("pods"), patchAction.GetName(),
				fmt.Errorf("object has been modified"),
			)
		}
		return false, nil, nil
	})
	oldClient := client.KubeClient
	client.KubeClient = fakeClient
	t.Cleanup(func() { client.KubeClient = oldClient })

	stalePod := livePod.DeepCopy()
	stalePod.ResourceVersion = "10"
	err := PatchPodAnnotationsAndDelete(stalePod, map[string]string{AssignedNodeAnnotations: "node-core"}, "hami.io/vgpu-mig-allocations")
	assert.Assert(t, apierrors.IsConflict(err), "stale resourceVersion must be rejected with conflict, got: %v", err)
	assert.Equal(t, "10", seenRV)

	current, err := fakeClient.CoreV1().Pods("default").Get(context.TODO(), "mig-pod", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, `[{"gpuUUID":"GPU-mig"}]`, current.Annotations["hami.io/vgpu-mig-allocations"])
}
