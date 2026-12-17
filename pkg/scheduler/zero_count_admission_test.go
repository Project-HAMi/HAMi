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
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device/awsneuron"
	"github.com/Project-HAMi/HAMi/pkg/device/enflame"
	"github.com/Project-HAMi/HAMi/pkg/device/mthreads"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
)

// A zero device count asks for no device, so the webhook must admit the pod
// for every backend, not only the ones whose admission already allowed it.
func TestWebhookAdmitsZeroDeviceCounts(t *testing.T) {
	if err := config.InitDevicesWithConfig(&config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName: "nvidia.com/gpu", ResourceMemoryName: "nvidia.com/gpumem",
			ResourceCoreName: "nvidia.com/gpucores",
		},
		MthreadsConfig: mthreads.MthreadsConfig{
			ResourceCountName: "mthreads.com/vgpu", ResourceMemoryName: "mthreads.com/sgpu-memory",
			ResourceCoreName: "mthreads.com/sgpu-core",
		},
		AWSNeuronConfig: awsneuron.AWSNeuronConfig{
			ResourceCountName: "aws.amazon.com/neuron", ResourceCoreName: "aws.amazon.com/neuroncore",
		},
		EnflameConfig: enflame.EnflameConfig{
			ResourceNameDRSGCU: "enflame.com/drs-gcu", ResourceNameMemory: "enflame.com/gcu-memory",
			ResourceNameCore: "enflame.com/gcu-core",
		},
	}); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}
	for _, name := range []string{"nvidia.com/gpu", "mthreads.com/vgpu", "aws.amazon.com/neuron", "enflame.com/drs-gcu"} {
		t.Run(name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "zero-count", Namespace: "zero-count-test"},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "main",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{corev1.ResourceName(name): resource.MustParse("0")},
					},
				}}},
			}
			if resp := admitPod(t, pod); !resp.Allowed {
				t.Fatalf("pod asking for zero %s was denied: %v", name, resp.Result)
			}
		})
	}
}
