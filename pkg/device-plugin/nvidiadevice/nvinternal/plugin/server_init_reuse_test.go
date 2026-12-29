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

package plugin

import (
	"testing"

	v1 "github.com/NVIDIA/k8s-device-plugin/api/config/v1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

const (
	reuseGPUA = "GPU-03f69c50-207a-2038-9b45-23cac89cb67a"
	reuseGPUB = "GPU-03f69c50-207a-2038-9b45-23cac89cb67b"
	reuseGPUC = "GPU-03f69c50-207a-2038-9b45-23cac89cb67c"
)

// initReusePod has an init container on GPU A that has been allocated, and an
// app container on the given GPUs that waits for its Allocate call.
func initReusePod(t *testing.T, sidecar bool, app string) *corev1.Pod {
	t.Helper()
	setupInRequestDevices(t)
	previous, ok := device.SupportDevices[nvidia.NvidiaGPUDevice]
	device.SupportDevices[nvidia.NvidiaGPUDevice] = "hami.io/vgpu-devices-allocated"
	t.Cleanup(func() {
		if ok {
			device.SupportDevices[nvidia.NvidiaGPUDevice] = previous
		} else {
			delete(device.SupportDevices, nvidia.NvidiaGPUDevice)
		}
	})
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", UID: "uid", Annotations: map[string]string{
			"hami.io/vgpu-devices-to-allocate": ";" + app + ";",
			"hami.io/vgpu-devices-allocated":   reuseGPUA + ",NVIDIA,2000,0:;" + app + ";",
		}},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "init"}},
			Containers:     []corev1.Container{{Name: "app"}},
		},
	}
	if sidecar {
		always := corev1.ContainerRestartPolicyAlways
		pod.Spec.InitContainers[0].RestartPolicy = &always
	}
	setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)
	previousPreferred := enableGetPreferredAllocation
	enableGetPreferredAllocation = true
	t.Cleanup(func() { enableGetPreferredAllocation = previousPreferred })
	return pod
}

// Kubelet gives the replicas of a finished init container to the containers
// after it without asking the plugin. The container must still get the GPU on
// which the scheduler accounts for it.
func TestAllocateKeepsAnnotatedGPUWhenKubeletReusesInitReplica(t *testing.T) {
	const onB = reuseGPUB + ",NVIDIA,12000,0:"
	const onBAndC = onB + reuseGPUC + ",NVIDIA,3000,0:"
	tests := []struct {
		name    string
		sidecar bool
		app     string
		kubelet []string
		visible string
		limits  []string
	}{
		{name: "replica of the init container", app: onB, kubelet: []string{reuseGPUA + "-3"}, visible: reuseGPUB, limits: []string{"12000m"}},
		{name: "one reused and one new replica", app: onBAndC, kubelet: []string{reuseGPUA + "-3", reuseGPUB + "-0"},
			visible: reuseGPUC + "," + reuseGPUB, limits: []string{"3000m", "12000m"}},
		{name: "GPU chosen by the Topology Manager", app: onB, kubelet: []string{reuseGPUC + "-0"}, visible: reuseGPUC, limits: []string{"12000m"}},
		{name: "a sidecar keeps its replica", sidecar: true, app: onB, kubelet: []string{reuseGPUA + "-4"}, visible: reuseGPUA, limits: []string{"12000m"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			initReusePod(t, tt.sidecar, tt.app)
			plugin := newTestPlugin(t)
			plugin.config.Flags.Plugin.DeviceIDStrategy = ptr(v1.DeviceIDStrategyUUID)
			response, err := plugin.Allocate(t.Context(), &kubeletdevicepluginv1beta1.AllocateRequest{
				ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{{DevicesIds: tt.kubelet}},
			})
			require.NoError(t, err)
			envs := response.ContainerResponses[0].Envs
			require.Equal(t, tt.visible, envs[deviceListEnvVar])
			limits := []string{envs["CUDA_DEVICE_MEMORY_LIMIT_0"]}
			if len(tt.kubelet) > 1 {
				limits = append(limits, envs["CUDA_DEVICE_MEMORY_LIMIT_1"])
			}
			require.Equal(t, tt.limits, limits)
		})
	}
}

// When the reused replica does not cover the request, kubelet asks for the
// rest and insists on the reused one.
func TestGetPreferredAllocationWithReusedInitReplica(t *testing.T) {
	const onBAndC = reuseGPUB + ",NVIDIA,12000,0:" + reuseGPUC + ",NVIDIA,3000,0:"
	tests := []struct {
		name      string
		sidecar   bool
		available []string
		want      []string
	}{
		{name: "both GPUs free", available: []string{reuseGPUA + "-3", reuseGPUA + "-4", reuseGPUB + "-0", reuseGPUC + "-0"},
			want: []string{reuseGPUA + "-3", reuseGPUB + "-0"}},
		{name: "one GPU free", available: []string{reuseGPUA + "-3", reuseGPUA + "-4", reuseGPUC + "-0"},
			want: []string{reuseGPUA + "-3", reuseGPUC + "-0"}},
		{name: "no GPU free", available: []string{reuseGPUA + "-3", reuseGPUA + "-4"}},
		{name: "not reused from a sidecar", sidecar: true, available: []string{reuseGPUA + "-3", reuseGPUB + "-0", reuseGPUC + "-0"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			initReusePod(t, tt.sidecar, onBAndC)
			t.Setenv(util.NodeNameEnvName, "node")
			response, err := (&NvidiaDevicePlugin{}).GetPreferredAllocation(t.Context(), &kubeletdevicepluginv1beta1.PreferredAllocationRequest{
				ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerPreferredAllocationRequest{{
					AvailableDeviceIDs: tt.available, MustIncludeDeviceIDs: []string{reuseGPUA + "-3"}, AllocationSize: 2,
				}},
			})
			require.NoError(t, err)
			if tt.want == nil {
				require.Empty(t, response.ContainerResponses)
				return
			}
			require.Len(t, response.ContainerResponses, 1)
			require.Equal(t, tt.want, response.ContainerResponses[0].DeviceIDs)
		})
	}
}
