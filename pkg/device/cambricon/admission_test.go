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

package cambricon

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/Project-HAMi/HAMi/pkg/device"
)

func smluContainer(name string, limits map[string]string) corev1.Container {
	list := corev1.ResourceList{}
	for k, v := range limits {
		list[corev1.ResourceName(k)] = resource.MustParse(v)
	}
	return corev1.Container{Name: name, Resources: corev1.ResourceRequirements{Limits: list}}
}

// The Cambricon device plugin creates one dynamic sMLU per pod and refuses a
// pod in which more than one container asks for MLU cores or memory.
func TestMutateAdmissionRefusesTwoSmluContainers(t *testing.T) {
	InitMLUDevice(CambriconConfig{
		ResourceCountName:  "cambricon.com/mlu",
		ResourceMemoryName: "cambricon.com/mlu.smlu.vmemory",
		ResourceCoreName:   "cambricon.com/mlu.smlu.vcore",
	})
	smlu := map[string]string{"cambricon.com/mlu": "1", "cambricon.com/mlu.smlu.vmemory": "8", "cambricon.com/mlu.smlu.vcore": "20"}
	noCount := map[string]string{"cambricon.com/mlu.smlu.vmemory": "4"}
	zeroCount := map[string]string{"cambricon.com/mlu": "0", "cambricon.com/mlu.smlu.vmemory": "4"}
	tests := []struct {
		name       string
		containers []corev1.Container
		initCtrs   []corev1.Container
		wantErr    string
	}{
		{
			name:       "one sMLU container",
			containers: []corev1.Container{smluContainer("a", smlu), smluContainer("b", nil)},
		},
		{
			name:       "two sMLU containers",
			containers: []corev1.Container{smluContainer("a", smlu), smluContainer("b", smlu)},
			wantErr:    "only one container",
		},
		{
			name: "second container asks for memory only",
			containers: []corev1.Container{
				smluContainer("a", smlu),
				smluContainer("b", map[string]string{"cambricon.com/mlu": "1", "cambricon.com/mlu.smlu.vmemory": "4"}),
			},
			wantErr: "only one container",
		},
		{
			name: "second container asks for whole MLUs only",
			containers: []corev1.Container{
				smluContainer("a", smlu),
				smluContainer("b", map[string]string{"cambricon.com/mlu": "1"}),
			},
		},
		{
			name: "zero memory and cores do not count",
			containers: []corev1.Container{
				smluContainer("a", smlu),
				smluContainer("b", map[string]string{"cambricon.com/mlu": "1", "cambricon.com/mlu.smlu.vmemory": "0", "cambricon.com/mlu.smlu.vcore": "0"}),
			},
		},
		{
			// The plugin looks at the regular containers only.
			name:       "an init container with an sMLU",
			initCtrs:   []corev1.Container{smluContainer("init", smlu)},
			containers: []corev1.Container{smluContainer("a", smlu)},
			wantErr:    "init container init cannot request",
		},
		{
			name:       "only an init container with an sMLU",
			initCtrs:   []corev1.Container{smluContainer("init", smlu)},
			containers: []corev1.Container{smluContainer("a", nil)},
			wantErr:    "init container init cannot request",
		},
		{
			name:       "an init container with whole MLUs only",
			initCtrs:   []corev1.Container{smluContainer("init", map[string]string{"cambricon.com/mlu": "1"})},
			containers: []corev1.Container{smluContainer("a", smlu)},
		},
		{
			name:       "no count beside a whole MLU container",
			containers: []corev1.Container{smluContainer("whole", map[string]string{"cambricon.com/mlu": "1"}), smluContainer("a", noCount)},
			wantErr:    "container a requests Cambricon MLU memory or cores without cambricon.com/mlu",
		},
		{
			name:       "no count before a whole MLU container",
			containers: []corev1.Container{smluContainer("a", noCount), smluContainer("whole", map[string]string{"cambricon.com/mlu": "1"})},
			wantErr:    "container a requests Cambricon MLU memory or cores without cambricon.com/mlu",
		},
		{
			name:       "no count beside a whole MLU init container",
			initCtrs:   []corev1.Container{smluContainer("init", map[string]string{"cambricon.com/mlu": "1"})},
			containers: []corev1.Container{smluContainer("a", noCount)},
			wantErr:    "container a requests Cambricon MLU memory or cores without cambricon.com/mlu",
		},
		{
			name:       "zero count beside a whole MLU container",
			containers: []corev1.Container{smluContainer("whole", map[string]string{"cambricon.com/mlu": "1"}), smluContainer("a", zeroCount)},
			wantErr:    "container a requests Cambricon MLU memory or cores without cambricon.com/mlu",
		},
		{
			name:       "no count and no other MLU container",
			containers: []corev1.Container{smluContainer("a", noCount), smluContainer("b", nil)},
		},
		{
			name:       "zero count and no other MLU container",
			containers: []corev1.Container{smluContainer("a", zeroCount)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{Spec: corev1.PodSpec{InitContainers: tt.initCtrs, Containers: tt.containers}}
			dev := &CambriconDevices{}
			var err error
			for i := range pod.Spec.InitContainers {
				if _, e := dev.MutateAdmission(&pod.Spec.InitContainers[i], pod); e != nil {
					err = e
				}
			}
			for i := range pod.Spec.Containers {
				if _, e := dev.MutateAdmission(&pod.Spec.Containers[i], pod); e != nil {
					err = e
				}
			}
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// The device plugin sizes the pod's one sMLU from the profile, so it has to be
// the one of the container that asks for it, wherever that container is listed.
func TestPatchAnnotationsProfileIsOfTheSmluContainer(t *testing.T) {
	InitMLUDevice(CambriconConfig{
		ResourceCountName:  "cambricon.com/mlu",
		ResourceMemoryName: "cambricon.com/mlu.smlu.vmemory",
		ResourceCoreName:   "cambricon.com/mlu.smlu.vcore",
	})
	t.Cleanup(resetResourceNames)
	smlu := smluContainer("smlu", map[string]string{"cambricon.com/mlu": "1", "cambricon.com/mlu.smlu.vmemory": "64", "cambricon.com/mlu.smlu.vcore": "50"})
	whole := smluContainer("whole", map[string]string{"cambricon.com/mlu": "1"})
	smluDev := device.ContainerDevices{{Idx: 0, UUID: "mlu-0", Type: "MLU", Usedmem: 16384, Usedcores: 50}}
	wholeDev := device.ContainerDevices{{Idx: 1, UUID: "mlu-1", Type: "MLU", Usedmem: 98304, Usedcores: 100}}
	tests := []struct {
		name       string
		initCtrs   []corev1.Container
		containers []corev1.Container
		devs       device.PodSingleDevice
		want       string
	}{
		{
			name:       "sMLU container first",
			containers: []corev1.Container{smlu, whole},
			devs:       device.PodSingleDevice{smluDev, wholeDev},
			want:       "0_50_64",
		},
		{
			name:       "whole MLU container first",
			containers: []corev1.Container{whole, smlu},
			devs:       device.PodSingleDevice{wholeDev, smluDev},
			want:       "0_50_64",
		},
		{
			name:       "whole MLU init container",
			initCtrs:   []corev1.Container{whole},
			containers: []corev1.Container{smlu},
			devs:       device.PodSingleDevice{wholeDev, smluDev},
			want:       "0_50_64",
		},
		{
			name:       "no sMLU container",
			containers: []corev1.Container{smluContainer("none", nil), whole},
			devs:       device.PodSingleDevice{{}, wholeDev},
			want:       "1_100_384",
		},
		{
			name:       "sMLU container without a device",
			containers: []corev1.Container{whole, smlu},
			devs:       device.PodSingleDevice{wholeDev, {}},
			want:       "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{Spec: corev1.PodSpec{InitContainers: tt.initCtrs, Containers: tt.containers}}
			annos := map[string]string{}
			(&CambriconDevices{}).PatchAnnotations(pod, &annos, device.PodDevices{CambriconMLUDevice: tt.devs})
			assert.Equal(t, tt.want, annos[DsmluProfile])
		})
	}
}
