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

package e2e

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestParseAllocation(t *testing.T) {
	got, err := parseAllocation("u1,AMDGPU,1000,25:u2,AMDGPU,2048,50:;u3,AMDGPU,1,1:;")
	if err != nil {
		t.Fatal(err)
	}
	want := []allocated{{"u1", 1000, 25}, {"u2", 2048, 50}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %v, want %v (first container only)", got, want)
	}
	if _, err := parseAllocation("u1,AMDGPU,1000"); err == nil {
		t.Fatal("a device with fewer than four fields must be an error")
	}
	if got, err := parseAllocation(""); err != nil || len(got) != 0 {
		t.Fatalf("empty annotation: %v, %v", got, err)
	}
}

func TestParseCUMask(t *testing.T) {
	a, err := parseCUMask("HSA_CU_MASK=0:0-3,8\nLD_AUDIT=/hook.so\n")
	if err != nil || len(a) != 5 {
		t.Fatalf("got %v, %v", a, err)
	}
	b, err := parseCUMask("HSA_CU_MASK=0:4-7")
	if err != nil || len(b) != 4 {
		t.Fatalf("got %v, %v", b, err)
	}
	if n := cuMaskOverlap(a, b); n != 0 {
		t.Fatalf("disjoint masks overlap in %d CUs", n)
	}
	if b, err = parseCUMask("HSA_CU_MASK=0:2-8"); err != nil || cuMaskOverlap(a, b) != 3 {
		t.Fatalf("got %v, %v, want 3 shared CUs", b, err)
	}
	for _, bad := range []string{"", "HSA_CU_MASK=", "HSA_CU_MASK=0:", "HSA_CU_MASK=0:5-2", "HSA_CU_MASK=0:x", "HSA_CU_MASK=0:1-x"} {
		if got, err := parseCUMask(bad); err == nil {
			t.Fatalf("%q parsed as %v", bad, got)
		}
	}
}

func TestParseHipProbe(t *testing.T) {
	got, err := parseHipProbe("LD_AUDIT=/hook.so\nPROBE total=2147483648 hold=0 more=2 kernel=1\n")
	if want := (hipProbe{Total: 2147483648, Hold: hipSuccess, More: hipErrorOutOfMemory, Kernel: 1}); err != nil || got != want {
		t.Fatalf("got %+v, %v", got, err)
	}
	for _, bad := range []string{"", "garbage", "PROBE total=2147483648", "PROBE total=2147483648 hold=0 more=2"} {
		if _, err := parseHipProbe(bad); err == nil {
			t.Fatalf("no error for %q", bad)
		}
	}
}

func TestMemoryScaling(t *testing.T) {
	pod := func(args ...string) corev1.Pod {
		return corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Args: args}}}}
	}
	for _, tt := range []struct {
		pods []corev1.Pod
		want float64
	}{
		{nil, 1},
		{[]corev1.Pod{pod("-split_count=10")}, 1},
		{[]corev1.Pod{pod("sleep"), pod("-split_count=10", "-device_memory_scaling=1.5")}, 1.5},
		{[]corev1.Pod{pod("--device_memory_scaling", "2", "-v=4")}, 2},
		{[]corev1.Pod{pod("-device_memory_scaling=1e1")}, 10},
		{[]corev1.Pod{pod("-device_memory_scaling=x")}, 1},
	} {
		if got := memoryScaling(tt.pods); got != tt.want {
			t.Fatalf("scaling = %v, want %v", got, tt.want)
		}
	}
}
