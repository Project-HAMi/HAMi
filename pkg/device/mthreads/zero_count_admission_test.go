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

package mthreads

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func zeroCountContainer(limits, requests map[string]string) *corev1.Container {
	toList := func(m map[string]string) corev1.ResourceList {
		if m == nil {
			return nil
		}
		rl := corev1.ResourceList{}
		for k, v := range m {
			rl[corev1.ResourceName(k)] = resource.MustParse(v)
		}
		return rl
	}
	return &corev1.Container{Name: "ctr", Resources: corev1.ResourceRequirements{Limits: toList(limits), Requests: toList(requests)}}
}

type zeroCountCase struct {
	name             string
	limits, requests map[string]string
	wantErr          bool
}

func TestMutateAdmissionZeroCount(t *testing.T) {
	InitMthreadsDevice(MthreadsConfig{
		ResourceCountName:  "mthreads.com/vgpu",
		ResourceMemoryName: "mthreads.com/sgpu-memory",
		ResourceCoreName:   "mthreads.com/sgpu-core",
	})
	dev := &MthreadsDevices{}
	tests := []zeroCountCase{
		{name: "zero count in limits", limits: map[string]string{"mthreads.com/vgpu": "0"}},
		{name: "zero count in requests", requests: map[string]string{"mthreads.com/vgpu": "0"}},
		{name: "zero count with zero memory and cores", limits: map[string]string{"mthreads.com/vgpu": "0", "mthreads.com/sgpu-memory": "0", "mthreads.com/sgpu-core": "0"}},
		{name: "zero count with memory is still rejected", limits: map[string]string{"mthreads.com/vgpu": "0", "mthreads.com/sgpu-memory": "2"}, wantErr: true},
		{name: "zero count with cores is still rejected", limits: map[string]string{"mthreads.com/vgpu": "0", "mthreads.com/sgpu-core": "1"}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctr := zeroCountContainer(tt.limits, tt.requests)
			_, err := dev.MutateAdmission(ctr, &corev1.Pod{})
			if tt.wantErr {
				if err == nil {
					t.Fatal("MutateAdmission() admitted the container, want an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("MutateAdmission() error = %v, want the container admitted", err)
			}
			// Admission must agree with how the scheduler reads the request.
			req, err := dev.GenerateResourceRequests(ctr)
			if err != nil || req.Nums != 0 {
				t.Fatalf("GenerateResourceRequests() = %+v, %v; want no device", req, err)
			}
		})
	}
}
