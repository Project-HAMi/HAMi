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
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Project-HAMi/HAMi/pkg/device"
	nv "github.com/Project-HAMi/HAMi/pkg/device/nvidia"
)

const legacyTestGPU = "GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"

// legacyAnnotationCases holds one pod allocation written before v2.9.0, which
// has no init container slot, and the same allocation in the current layout.
var legacyAnnotationCases = []struct {
	name       string
	annotation string
}{
	{name: "annotation written before v2.9.0", annotation: legacyTestGPU + ",NVIDIA,81920,100:;"},
	{name: "current annotation layout", annotation: ";" + legacyTestGPU + ",NVIDIA,81920,100:;"},
}

func legacyTestPod(annotation string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "trainer",
			Namespace:   "default",
			UID:         "uid-legacy",
			Annotations: map[string]string{nv.AllocatedDevicesAnnotation: annotation},
		},
		Spec: corev1.PodSpec{
			NodeName:       "node-a",
			InitContainers: []corev1.Container{{Name: "init"}},
			Containers:     []corev1.Container{{Name: "app"}},
		},
	}
}

func legacyTestNVML() *mock.Interface {
	gpu := &mock.Device{
		GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) {
			return nvml.Memory{Total: 80 << 30, Used: 30 << 30}, nvml.SUCCESS
		},
		GetUtilizationRatesFunc: func() (nvml.Utilization, nvml.Return) {
			return nvml.Utilization{Gpu: 77}, nvml.SUCCESS
		},
		IsMigDeviceHandleFunc: func() (bool, nvml.Return) { return false, nvml.SUCCESS },
	}
	return &mock.Interface{
		InitFunc:                  func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc:              func() nvml.Return { return nvml.SUCCESS },
		DeviceGetHandleByUUIDFunc: func(string) (nvml.Device, nvml.Return) { return gpu, nvml.SUCCESS },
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
			pod := legacyTestPod(tc.annotation)
			l := &ContainerLister{
				containerPath: t.TempDir(),
				containers:    map[string]*ContainerUsage{},
				podLister:     newTestPodLister(pod),
				wholeGPU: &wholeGPUState{
					nvmllib:         legacyTestNVML(),
					nvmlInitialized: true,
					verdicts:        make(map[string]wholeGPUVerdict),
					firstSeenAt:     make(map[string]time.Time),
					physTotalMiB:    func(string) (int64, bool) { return 81920, true },
					getNodeDevices: func() (map[string]*device.DeviceInfo, error) {
						return map[string]*device.DeviceInfo{legacyTestGPU: {ID: legacyTestGPU, Devmem: 81920, Devcore: 100}}, nil
					},
				},
			}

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
			nv.RegisterAnnos: device.MarshalNodeDevices([]*device.DeviceInfo{{ID: legacyTestGPU, Devmem: 81920, Devcore: 100}}),
		},
	}}
	for _, tc := range legacyAnnotationCases {
		t.Run(tc.name, func(t *testing.T) {
			pod := legacyTestPod(tc.annotation)
			report, err := RunWholeGPUDryRun(context.Background(), fake.NewClientset(node, pod), legacyTestNVML(), "node-a", WholeGPUDryRunOptions{})
			assert.NilError(t, err)
			assert.Equal(t, len(report.Containers), 1)
			assert.Equal(t, report.Containers[0].Container, "app")
		})
	}
}
