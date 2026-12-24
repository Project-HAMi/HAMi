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

package config

import (
	"flag"
	"maps"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/ascend"
	"github.com/Project-HAMi/HAMi/pkg/device/iluvatar"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

func TestInitDevicesRejectsDuplicateCommonWord(t *testing.T) {
	// Initializing the full registry changes backend package globals; isolate it.
	if os.Getenv("HAMI_TEST_COMMONWORD_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestInitDevicesRejectsDuplicateCommonWord$", "-test.count=1")
		if coverDir := flag.Lookup("test.gocoverdir"); coverDir != nil && coverDir.Value.String() != "" {
			cmd.Args = append(cmd.Args, "-test.gocoverdir="+coverDir.Value.String())
		}
		cmd.Env = append(os.Environ(), "HAMI_TEST_COMMONWORD_CHILD=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}
	oldDevices, oldHandled := device.DevicesMap, device.DevicesToHandle
	oldRequests, oldSupport := maps.Clone(device.InRequestDevices), maps.Clone(device.SupportDevices)
	oldHandshakes := maps.Clone(util.HandshakeAnnos)
	t.Cleanup(func() {
		device.DevicesMap, device.DevicesToHandle = oldDevices, oldHandled
		device.InRequestDevices, device.SupportDevices = oldRequests, oldSupport
		util.HandshakeAnnos = oldHandshakes
	})
	fs := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
	iluvatar.ParseConfig(fs)
	if err := fs.Set("enable-iluvatar", "true"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fs.Set("enable-iluvatar", "false") })

	for _, tc := range []struct {
		name, secondWord string
		wantErr          bool
	}{
		{"distinct devices", "MR-V100A", false},
		{"duplicate devices", "MR-V100", true},
		{"collision with built-in backend", "NVIDIA", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			beforeRequests, beforeSupport := maps.Clone(device.InRequestDevices), maps.Clone(device.SupportDevices)
			beforeHandshakes := maps.Clone(util.HandshakeAnnos)
			beforeDevices, beforeHandled := maps.Clone(device.DevicesMap), append([]string(nil), device.DevicesToHandle...)
			err := InitDevicesWithConfig(&Config{IluvatarConfig: []iluvatar.IluvatarConfig{
				{CommonWord: "MR-V100", ChipName: "MR-V100", ResourceCountName: "iluvatar.ai/MR-V100-vgpu"},
				{CommonWord: tc.secondWord, ChipName: "MR-V100A", ResourceCountName: "iluvatar.ai/MR-V100A-vgpu"},
			}})
			if tc.wantErr && (err == nil || !strings.Contains(err.Error(), "duplicate device commonWord")) {
				t.Fatalf("expected duplicate commonWord error, got %v", err)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("distinct devices rejected: %v", err)
			}
			if tc.wantErr {
				require.Equal(t, beforeRequests, device.InRequestDevices)
				require.Equal(t, beforeSupport, device.SupportDevices)
				require.Equal(t, beforeHandshakes, util.HandshakeAnnos)
				require.Equal(t, beforeDevices, device.DevicesMap)
				require.Equal(t, beforeHandled, device.DevicesToHandle)
			} else {
				require.Contains(t, device.DevicesMap, "MR-V100")
				require.Contains(t, device.DevicesMap, tc.secondWord)
			}
		})
	}

	ascend.ParseConfig(fs)
	require.NoError(t, fs.Set("enable-ascend", "true"))
	t.Cleanup(func() { _ = fs.Set("enable-ascend", "false") })
	beforeRequests, beforeSupport := maps.Clone(device.InRequestDevices), maps.Clone(device.SupportDevices)
	beforeHandshakes := maps.Clone(util.HandshakeAnnos)
	err := InitDevicesWithConfig(&Config{
		VNPUs: ascend.VNPUs{Configs: []ascend.VNPUConfig{{CommonWord: "NVIDIA"}}},
	})
	require.ErrorContains(t, err, `duplicate device commonWord "NVIDIA"`)
	require.Equal(t, beforeRequests, device.InRequestDevices)
	require.Equal(t, beforeSupport, device.SupportDevices)
	require.Equal(t, beforeHandshakes, util.HandshakeAnnos)
	err = InitDevicesWithConfig(&Config{
		VNPUs:          ascend.VNPUs{Configs: []ascend.VNPUConfig{{CommonWord: "shared"}}},
		IluvatarConfig: []iluvatar.IluvatarConfig{{CommonWord: "shared"}},
	})
	require.ErrorContains(t, err, `duplicate device commonWord "shared"`)
	require.Equal(t, beforeRequests, device.InRequestDevices)
	require.Equal(t, beforeSupport, device.SupportDevices)
	require.Equal(t, beforeHandshakes, util.HandshakeAnnos)

	require.NoError(t, fs.Set("enable-ascend", "false"))
	require.NoError(t, fs.Set("enable-iluvatar", "false"))
	require.NoError(t, InitDevicesWithConfig(&Config{IluvatarConfig: []iluvatar.IluvatarConfig{{CommonWord: "NVIDIA"}}}))
}
