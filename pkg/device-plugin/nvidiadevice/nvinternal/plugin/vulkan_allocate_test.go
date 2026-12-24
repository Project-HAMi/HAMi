/*
 * Copyright (c) 2026, HAMi.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package plugin

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

func hasMount(mounts []*kubeletdevicepluginv1beta1.Mount, containerPath string) bool {
	for _, m := range mounts {
		if m.ContainerPath == containerPath {
			return true
		}
	}
	return false
}

// allocateVulkanContainer runs Allocate for one container with the given env
// on a node where vgpu-init.sh installed the Vulkan layer files.
func allocateVulkanContainer(t *testing.T, env []corev1.EnvVar) *kubeletdevicepluginv1beta1.ContainerAllocateResponse {
	t.Helper()
	setupInRequestDevices(t)
	plugin := newTestPlugin(t)
	root := t.TempDir()
	prev := hostHookPath
	hostHookPath = root
	t.Cleanup(func() { hostHookPath = prev })
	require.NoError(t, os.MkdirAll(filepath.Join(root, "vgpu", "vulkan", "implicit_layer.d"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "vgpu", "libvgpu_vk.so"), nil, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "vgpu", "vulkan", "implicit_layer.d", "hami.json"), nil, 0o644))

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			UID:       "pod-uid",
			Annotations: map[string]string{
				"hami.io/vgpu-devices-to-allocate": "GPU-aaa,NVIDIA,3000,50:;",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c0", Env: env}}},
	}
	setupFakeClient(t, pod)
	mockAllocateGlobals(t, pod)

	response, err := plugin.Allocate(context.Background(), &kubeletdevicepluginv1beta1.AllocateRequest{
		ContainerRequests: []*kubeletdevicepluginv1beta1.ContainerAllocateRequest{
			{DevicesIds: []string{"GPU-aaa-0"}},
		},
	})
	require.NoError(t, err)
	require.Len(t, response.ContainerResponses, 1)
	return response.ContainerResponses[0]
}

func TestAllocate_VulkanLayer(t *testing.T) {
	t.Run("compute container gets preload and layer", func(t *testing.T) {
		resp := allocateVulkanContainer(t, []corev1.EnvVar{
			{Name: "NVIDIA_DRIVER_CAPABILITIES", Value: "compute,utility,graphics"},
		})
		require.True(t, hasLdSoPreloadMount(resp.Mounts))
		require.True(t, hasMount(resp.Mounts, vulkanManifestContainerPath))
		require.Equal(t, "3000m", resp.Envs["CUDA_DEVICE_MEMORY_LIMIT_0"])
	})

	t.Run("graphics-only container gets the layer without preload", func(t *testing.T) {
		resp := allocateVulkanContainer(t, []corev1.EnvVar{
			{Name: "NVIDIA_DRIVER_CAPABILITIES", Value: "graphics,utility"},
		})
		require.False(t, hasLdSoPreloadMount(resp.Mounts))
		require.True(t, hasMount(resp.Mounts, vulkanManifestContainerPath))
		require.True(t, hasMount(resp.Mounts, hostHookPath+"/vgpu/libvgpu_vk.so"))
		require.Equal(t, "3000m", resp.Envs["CUDA_DEVICE_MEMORY_LIMIT_0"])
	})

	t.Run("CUDA_DISABLE_CONTROL skips preload and layer", func(t *testing.T) {
		resp := allocateVulkanContainer(t, []corev1.EnvVar{
			{Name: "CUDA_DISABLE_CONTROL", Value: "true"},
		})
		require.False(t, hasLdSoPreloadMount(resp.Mounts))
		require.False(t, hasMount(resp.Mounts, vulkanManifestContainerPath))
	})
}

func TestNeedsCUDAPreload(t *testing.T) {
	cases := map[string]bool{
		"":                         true,
		"  ":                       true,
		"all":                      true,
		"compute":                  true,
		"utility, compute":         true,
		"compute,utility,graphics": true,
		"graphics":                 false,
		"graphics,utility":         false,
		"utility,graphics,display": false,
		"video":                    false,
	}
	for caps, want := range cases {
		env := []corev1.EnvVar{{Name: "NVIDIA_DRIVER_CAPABILITIES", Value: caps}}
		require.Equal(t, want, needsCUDAPreload(env), "capabilities %q", caps)
	}
	require.True(t, needsCUDAPreload(nil), "unset capabilities")
}
