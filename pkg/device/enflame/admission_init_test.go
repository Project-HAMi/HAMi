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

package enflame

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// The Enflame device plugin finds the container an Allocate call is for among
// the pod's regular containers only, so a vGCU slice asked for by an init
// container is never served and the pod fails on its node.
func TestMutateAdmissionDeniesInitContainerVGCU(t *testing.T) {
	dev := InitEnflameDevice(EnflameConfig{
		ResourceNameDRSGCU: "enflame.com/drs-gcu",
		ResourceNameMemory: "enflame.com/gcu-memory",
		ResourceNameCore:   "enflame.com/gcu-core",
	})
	limits := func(kv ...string) corev1.ResourceRequirements {
		l := corev1.ResourceList{}
		for i := 0; i < len(kv); i += 2 {
			l[corev1.ResourceName(kv[i])] = resource.MustParse(kv[i+1])
		}
		return corev1.ResourceRequirements{Limits: l}
	}

	for _, tc := range []struct {
		name      string
		resources corev1.ResourceRequirements
		denied    bool
	}{
		{name: "drs slice", resources: limits("enflame.com/drs-gcu", "3"), denied: true},
		{name: "memory and cores", resources: limits("enflame.com/gcu-memory", "20480", "enflame.com/gcu-core", "40"), denied: true},
		{name: "memory only", resources: limits("enflame.com/gcu-memory", "20480"), denied: true},
		{name: "zero drs count", resources: limits("enflame.com/drs-gcu", "0")},
		{name: "no enflame resources", resources: limits("cpu", "1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{Name: "init", Resources: tc.resources}},
				Containers:     []corev1.Container{{Name: "main"}},
			}}
			_, err := dev.MutateAdmission(&pod.Spec.InitContainers[0], pod)
			if !tc.denied {
				if err != nil {
					t.Fatalf("init container was denied: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("init container asking for a vGCU slice was admitted")
			}
			if !strings.Contains(err.Error(), `"init"`) {
				t.Errorf("error %q does not name the container", err)
			}
		})
	}

	t.Run("regular container", func(t *testing.T) {
		pod := &corev1.Pod{Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "init"}},
			Containers:     []corev1.Container{{Name: "main", Resources: limits("enflame.com/drs-gcu", "3")}},
		}}
		found, err := dev.MutateAdmission(&pod.Spec.Containers[0], pod)
		if err != nil || !found {
			t.Fatalf("regular container: found=%v err=%v", found, err)
		}
	})

	t.Run("no pod", func(t *testing.T) {
		ctr := &corev1.Container{Name: "main", Resources: limits("enflame.com/drs-gcu", "3")}
		if _, err := dev.MutateAdmission(ctr, nil); err != nil {
			t.Fatalf("container without a pod was denied: %v", err)
		}
	})
}
