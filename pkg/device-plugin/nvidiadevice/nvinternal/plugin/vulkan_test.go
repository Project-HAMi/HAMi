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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/info"
)

func withHostHookPath(t *testing.T) string {
	t.Helper()
	prev := hostHookPath
	hostHookPath = t.TempDir()
	t.Cleanup(func() { hostHookPath = prev })
	require.NoError(t, os.MkdirAll(filepath.Join(hostHookPath, "vgpu", "vulkan", "implicit_layer.d"), 0o755))
	return hostHookPath
}

func touch(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte{}, 0o644))
}

func TestAppendVulkanLayerMounts(t *testing.T) {
	existing := []*kubeletdevicepluginv1beta1.Mount{{ContainerPath: "/a", HostPath: "/b"}}

	t.Run("no files leaves mounts unchanged", func(t *testing.T) {
		withHostHookPath(t)
		require.Equal(t, existing, appendVulkanLayerMounts(existing))
	})

	t.Run("library without manifest leaves mounts unchanged", func(t *testing.T) {
		root := withHostHookPath(t)
		touch(t, filepath.Join(root, "vgpu", "libvgpu_vk.so"))
		require.Equal(t, existing, appendVulkanLayerMounts(existing))
	})

	t.Run("manifest without library leaves mounts unchanged", func(t *testing.T) {
		root := withHostHookPath(t)
		touch(t, filepath.Join(root, "vgpu", "vulkan", "implicit_layer.d", "hami.json"))
		require.Equal(t, existing, appendVulkanLayerMounts(existing))
	})

	t.Run("library and manifest are mounted read-only", func(t *testing.T) {
		root := withHostHookPath(t)
		touch(t, filepath.Join(root, "vgpu", "libvgpu_vk.so"))
		manifest := filepath.Join(root, "vgpu", "vulkan", "implicit_layer.d", "hami.json")
		touch(t, manifest)

		got := appendVulkanLayerMounts(existing)
		require.Len(t, got, 3)
		require.Equal(t, existing[0], got[0])
		require.Equal(t, &kubeletdevicepluginv1beta1.Mount{
			ContainerPath: root + "/vgpu/libvgpu_vk.so",
			HostPath:      root + "/vgpu/libvgpu_vk.so",
			ReadOnly:      true,
		}, got[1])
		require.Equal(t, &kubeletdevicepluginv1beta1.Mount{
			ContainerPath: vulkanManifestContainerPath,
			HostPath:      manifest,
			ReadOnly:      true,
		}, got[2])
	})

	t.Run("versioned library is preferred", func(t *testing.T) {
		root := withHostHookPath(t)
		touch(t, filepath.Join(root, "vgpu", "libvgpu_vk.so"))
		versioned := filepath.Join(root, "vgpu", "libvgpu_vk.so."+info.GetVersion())
		touch(t, versioned)
		touch(t, filepath.Join(root, "vgpu", "vulkan", "implicit_layer.d", "hami.json"))

		got := appendVulkanLayerMounts(nil)
		require.Len(t, got, 2)
		require.Equal(t, versioned, got[0].HostPath)
		require.Equal(t, root+"/vgpu/libvgpu_vk.so", got[0].ContainerPath)
	})
}
