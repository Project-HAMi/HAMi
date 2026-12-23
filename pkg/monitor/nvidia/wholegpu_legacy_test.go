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

package nvidia

import (
	"context"
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Project-HAMi/HAMi/pkg/device"
	nv "github.com/Project-HAMi/HAMi/pkg/device/nvidia"
)

// legacyAnnotationCases holds a whole GPU of newWholeGPUTestLister's registry
// allocated to the app container, once in the layout written before v2.9.0,
// which has no init container slot, and once in the current layout.
var legacyAnnotationCases = func() []struct {
	name   string
	annots map[string]string
} {
	app := device.ContainerDevices{{UUID: "GPU-1", Type: nv.NvidiaGPUDevice, Usedmem: 8000, Usedcores: 100}}
	return []struct {
		name   string
		annots map[string]string
	}{
		{name: "annotation written before v2.9.0", annots: wholeGPUAnnotation(app)},
		{name: "current annotation layout", annots: wholeGPUAnnotation(device.ContainerDevices{}, app)},
	}
}()

func legacyTestPod(annots map[string]string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "trainer", Namespace: "default", UID: "uid-legacy", Annotations: annots},
		Spec: corev1.PodSpec{
			NodeName:       "node-a",
			InitContainers: []corev1.Container{{Name: "init"}},
			Containers:     []corev1.Container{{Name: "app"}},
		},
	}
}

// TestWholeGPULegacyAnnotationMapsToAppContainer checks that a whole GPU in an
// annotation written before v2.9.0 is reported under the app container, not
// under the init container that the unaligned slot index points at.
func TestWholeGPULegacyAnnotationMapsToAppContainer(t *testing.T) {
	orig := wholeGPUDisableHAMiCore
	wholeGPUDisableHAMiCore = true
	t.Cleanup(func() { wholeGPUDisableHAMiCore = orig })

	for _, tc := range legacyAnnotationCases {
		t.Run(tc.name, func(t *testing.T) {
			pod := legacyTestPod(tc.annots)
			l := newWholeGPUTestLister(t.TempDir(), pod)
			assert.NilError(t, l.Update())

			app, ok := l.containers[string(pod.UID)+"_app"]
			assert.Assert(t, ok, "whole GPU usage must be keyed by the app container")
			assert.Equal(t, app.ContainerName, "app")
			_, ok = l.containers[string(pod.UID)+"_init"]
			assert.Assert(t, !ok, "whole GPU usage must not be keyed by the init container")
		})
	}
}

// TestWholeGPUDryRunLegacyAnnotationMapsToAppContainer checks the same mapping
// in the dry-run report.
func TestWholeGPUDryRunLegacyAnnotationMapsToAppContainer(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "node-a",
		Annotations: map[string]string{
			nv.RegisterAnnos: device.MarshalNodeDevices([]*device.DeviceInfo{{ID: "GPU-1", Devmem: 8000, Devcore: 100}}),
		},
	}}
	for _, tc := range legacyAnnotationCases {
		t.Run(tc.name, func(t *testing.T) {
			pod := legacyTestPod(tc.annots)
			report, err := RunWholeGPUDryRun(context.Background(), fake.NewClientset(node, pod), successfulWholeGPUNVML("GPU-1"), "node-a", WholeGPUDryRunOptions{})
			assert.NilError(t, err)
			assert.Equal(t, len(report.Containers), 1)
			assert.Equal(t, report.Containers[0].Container, "app")
		})
	}
}
