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
	"bytes"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"go.yaml.in/yaml/v3"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
)

const migNameWarning = "in migProfileAllowlist is matched by slice count to the profile NVML calls"

// driverProfileName is what the driver answers for one GPU instance profile ID.
type driverProfileName struct {
	name string
	ret  nvml.Return
}

// stubDriverProfileNames replaces only the driver call and returns the profile
// IDs the driver was asked for. The symbol check, the return code, the "MIG "
// prefix and the empty name all run through the real code.
func stubDriverProfileNames(t *testing.T, answers map[int]driverProfileName) *[]int {
	t.Helper()
	asked := &[]int{}
	saved := gpuInstanceProfileInfoV2
	gpuInstanceProfileInfoV2 = func(_ nvml.Device, profileID int) (nvml.GpuInstanceProfileInfo_v2, nvml.Return) {
		*asked = append(*asked, profileID)
		var info nvml.GpuInstanceProfileInfo_v2
		answer, ok := answers[profileID]
		if !ok {
			return info, nvml.ERROR_NOT_SUPPORTED
		}
		for i := range len(answer.name) {
			info.Name[i] = int8(answer.name[i])
		}
		return info, answer.ret
	}
	reportedMigProfileNames.Clear()
	t.Cleanup(func() {
		gpuInstanceProfileInfoV2 = saved
		reportedMigProfileNames.Clear()
	})
	return asked
}

// driverLib is an NVML library whose driver has only the versioned profile
// query, or every symbol but that one.
func driverLib(hasQuery bool) nvml.Interface {
	return &nvmlmock.Interface{
		ExtensionsFunc: func() nvml.ExtendedInterface {
			return &nvmlmock.ExtendedInterface{
				LookupSymbolFunc: func(symbol string) error {
					if hasQuery == (symbol == "nvmlDeviceGetGpuInstanceProfileInfoV") {
						return nil
					}
					return errors.New("undefined symbol: " + symbol)
				},
			}
		},
	}
}

// captureKlog collects what klog writes during the test.
func captureKlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	logs := &bytes.Buffer{}
	t.Cleanup(func() {
		klog.SetOutput(os.Stderr)
		klog.LogToStderr(true)
	})
	// Every line is also written to the outputs of the lower severities, so
	// the INFO output alone receives each line once.
	klog.SetOutput(io.Discard)
	klog.SetOutputBySeverity("INFO", logs)
	klog.LogToStderr(false)
	return logs
}

// migNameWarnings ends the capture and returns the name warnings among the
// captured log lines.
func migNameWarnings(logs *bytes.Buffer) []string {
	klog.SetOutputBySeverity("INFO", io.Discard)
	var warnings []string
	for line := range strings.SplitSeq(logs.String(), "\n") {
		if strings.Contains(line, migNameWarning) {
			warnings = append(warnings, line)
		}
	}
	return warnings
}

// migNameTestDevice reports the 1g and 7g profiles with the memory sizes of
// an A100 80GB, and a 4g profile whose placements cannot be read.
func migNameTestDevice() *nvmlmock.Device {
	infos := map[int]nvml.GpuInstanceProfileInfo{
		nvml.GPU_INSTANCE_PROFILE_1_SLICE: {SliceCount: 1, InstanceCount: 7, MultiprocessorCount: 14, MemorySizeMB: 9728},
		nvml.GPU_INSTANCE_PROFILE_4_SLICE: {SliceCount: 4, InstanceCount: 1, MultiprocessorCount: 56, MemorySizeMB: 40192},
		nvml.GPU_INSTANCE_PROFILE_7_SLICE: {SliceCount: 7, InstanceCount: 1, MultiprocessorCount: 98, MemorySizeMB: 80896},
	}
	return &nvmlmock.Device{
		GetGpuInstanceProfileInfoFunc: func(profileID int) (nvml.GpuInstanceProfileInfo, nvml.Return) {
			info, ok := infos[profileID]
			if !ok {
				return nvml.GpuInstanceProfileInfo{}, nvml.ERROR_NOT_SUPPORTED
			}
			return info, nvml.SUCCESS
		},
		GetGpuInstancePossiblePlacementsFunc: func(info *nvml.GpuInstanceProfileInfo) ([]nvml.GpuInstancePlacement, nvml.Return) {
			if info.SliceCount == 4 {
				return nil, nvml.ERROR_NO_PERMISSION
			}
			return []nvml.GpuInstancePlacement{{Start: 0, Size: info.SliceCount}}, nvml.SUCCESS
		},
	}
}

func TestDiscoverMigProfileNames(t *testing.T) {
	const one, seven = nvml.GPU_INSTANCE_PROFILE_1_SLICE, nvml.GPU_INSTANCE_PROFILE_7_SLICE
	tests := []struct {
		name         string
		allowlist    []string
		driver       map[int]driverProfileName
		oldDriver    bool
		wantNames    []string
		wantMemoryMB []int64
		wantWarnings int
	}{
		{
			name:         "NVML names replace the allowlist names and lose the MIG prefix",
			allowlist:    []string{"1g.10gb", "7g.79gb"},
			driver:       map[int]driverProfileName{one: {name: "MIG 1g.10gb"}, seven: {name: "MIG 7g.80gb"}},
			wantNames:    []string{"1g.10gb", "7g.80gb"},
			wantMemoryMB: []int64{9728, 80896},
			wantWarnings: 1,
		},
		{
			name:         "allowlist name when the query fails",
			allowlist:    []string{"1g.10gb", "7g.79gb"},
			driver:       map[int]driverProfileName{one: {name: "MIG 1g.10gb"}, seven: {name: "MIG 7g.80gb", ret: nvml.ERROR_NOT_SUPPORTED}},
			wantNames:    []string{"1g.10gb", "7g.79gb"},
			wantMemoryMB: []int64{9728, 80896},
		},
		{
			name:         "allowlist name when the NVML name has another slice key",
			allowlist:    []string{"7g.79gb"},
			driver:       map[int]driverProfileName{seven: {name: "MIG 1g.10gb"}},
			wantNames:    []string{"7g.79gb"},
			wantMemoryMB: []int64{80896},
		},
		{
			name:         "allowlist names on a driver without the query",
			allowlist:    []string{"1g.10gb", "7g.79gb"},
			driver:       map[int]driverProfileName{one: {name: "MIG 1g.10gb"}, seven: {name: "MIG 7g.80gb"}},
			oldDriver:    true,
			wantNames:    []string{"1g.10gb", "7g.79gb"},
			wantMemoryMB: []int64{9728, 80896},
		},
		{
			name:         "aliases collapse into the NVML name, each wrong name warns, later profiles are kept",
			allowlist:    []string{"1g.9gb", "1g.20gb", "7g.79gb", "1g.10gb", "7g.80gb"},
			driver:       map[int]driverProfileName{one: {name: "MIG 1g.10gb"}, seven: {name: "MIG 7g.80gb"}},
			wantNames:    []string{"1g.10gb", "7g.80gb"},
			wantMemoryMB: []int64{9728, 80896},
			wantWarnings: 3,
		},
		{
			name:         "a variant name gets the NVML name of the profile its slice count selects",
			allowlist:    []string{"1g.10gb+me"},
			driver:       map[int]driverProfileName{one: {name: "MIG 1g.10gb"}},
			wantNames:    []string{"1g.10gb"},
			wantMemoryMB: []int64{9728},
			wantWarnings: 1,
		},
		{
			name:         "a profile the GPU lacks or cannot place is neither registered nor warned about",
			allowlist:    []string{"2g.24gb", "4g.47gb", "7g.80gb"},
			driver:       map[int]driverProfileName{nvml.GPU_INSTANCE_PROFILE_4_SLICE: {name: "MIG 4g.40gb"}, seven: {name: "MIG 7g.80gb"}},
			wantNames:    []string{"7g.80gb"},
			wantMemoryMB: []int64{80896},
		},
		{
			name:         "aliases of one slice key stay apart without an NVML name",
			allowlist:    []string{"1g.10gb", "1g.20gb"},
			wantNames:    []string{"1g.10gb", "1g.20gb"},
			wantMemoryMB: []int64{9728, 9728},
		},
		{
			name:         "a repeated allowlist name is registered once",
			allowlist:    []string{"1g.10gb", "1g.10gb"},
			wantNames:    []string{"1g.10gb"},
			wantMemoryMB: []int64{9728},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			asked := stubDriverProfileNames(t, tt.driver)
			logs := captureKlog(t)
			plugin := &NvidiaDevicePlugin{
				migMgr: newMigInstanceManager(driverLib(!tt.oldDriver)),
				schedulerConfig: nvidia.NvidiaConfig{MigProfileAllowlist: []device.AllowedMigProfiles{
					{Models: []string{"A100-SXM4-80GB"}, Profiles: tt.allowlist},
				}},
			}
			// Registration repeats, and a later round must not warn again.
			for round := range 3 {
				var names []string
				var memoryMB []int64
				for _, profile := range plugin.discoverMigProfiles(migNameTestDevice(), "NVIDIA A100-SXM4-80GB") {
					names = append(names, profile.Name)
					memoryMB = append(memoryMB, profile.MemoryMB)
				}
				if !slices.Equal(names, tt.wantNames) || !slices.Equal(memoryMB, tt.wantMemoryMB) {
					t.Fatalf("round %d: profiles = %v with %v MB, want %v with %v MB", round, names, memoryMB, tt.wantNames, tt.wantMemoryMB)
				}
			}
			if tt.oldDriver != (len(*asked) == 0) {
				t.Fatalf("driver without the query = %v, but it was asked for profiles %v", tt.oldDriver, *asked)
			}
			if got := migNameWarnings(logs); len(got) != tt.wantWarnings {
				t.Fatalf("%d name warnings, want %d:\n%s", len(got), tt.wantWarnings, logs.String())
			}
		})
	}
}

func TestMigProfileNameWarningPerModel(t *testing.T) {
	stubDriverProfileNames(t, map[int]driverProfileName{nvml.GPU_INSTANCE_PROFILE_7_SLICE: {name: "MIG 7g.80gb"}})
	logs := captureKlog(t)
	plugin := &NvidiaDevicePlugin{
		migMgr: newMigInstanceManager(driverLib(true)),
		schedulerConfig: nvidia.NvidiaConfig{MigProfileAllowlist: []device.AllowedMigProfiles{
			{Models: []string{"A100", "A800"}, Profiles: []string{"7g.79gb"}},
		}},
	}
	for _, model := range []string{"NVIDIA A100-SXM4-80GB", "NVIDIA A800-SXM4-80GB", "NVIDIA A100-SXM4-80GB"} {
		plugin.discoverMigProfiles(migNameTestDevice(), model)
	}
	warnings := migNameWarnings(logs)
	if len(warnings) != 2 {
		t.Fatalf("%d name warnings, want one for each of the two models:\n%s", len(warnings), logs.String())
	}
	for i, model := range []string{"NVIDIA A100-SXM4-80GB", "NVIDIA A800-SXM4-80GB"} {
		want := `MIG profile "7g.79gb" ` + migNameWarning + ` "7g.80gb" on ` + model + `; the NVML name is registered`
		if _, message, _ := strings.Cut(warnings[i], "] "); !strings.HasPrefix(warnings[i], "W") || message != want {
			t.Fatalf("name warning = %q, want a warning line with the message %q", warnings[i], want)
		}
	}
}

func TestNvmlMigProfileName(t *testing.T) {
	const seven = nvml.GPU_INSTANCE_PROFILE_7_SLICE
	for _, tt := range []struct {
		name     string
		driver   driverProfileName
		wantName string
		wantOK   bool
	}{
		{name: "name without the prefix kept", driver: driverProfileName{name: "7g.80gb"}, wantName: "7g.80gb", wantOK: true},
		{name: "empty name", driver: driverProfileName{name: ""}},
		{name: "prefix only", driver: driverProfileName{name: "MIG "}},
		{name: "query failed with a version mismatch", driver: driverProfileName{name: "MIG 7g.80gb", ret: nvml.ERROR_ARGUMENT_VERSION_MISMATCH}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stubDriverProfileNames(t, map[int]driverProfileName{seven: tt.driver})
			name, ok := nvmlMigProfileName(driverLib(true), &nvmlmock.Device{}, seven)
			if name != tt.wantName || ok != tt.wantOK {
				t.Fatalf("name = %q, %v; want %q, %v", name, ok, tt.wantName, tt.wantOK)
			}
		})
	}
}

func TestNvmlMigProfileNameWithoutLibrary(t *testing.T) {
	asked := stubDriverProfileNames(t, map[int]driverProfileName{nvml.GPU_INSTANCE_PROFILE_7_SLICE: {name: "MIG 7g.80gb"}})
	if name, ok := nvmlMigProfileName(nil, &nvmlmock.Device{}, nvml.GPU_INSTANCE_PROFILE_7_SLICE); ok || name != "" {
		t.Fatalf("name = %q, %v; want no name without an NVML library", name, ok)
	}
	if len(*asked) != 0 {
		t.Fatalf("asked the driver for profiles %v without an NVML library", *asked)
	}
}

// The chart's default allowlist must register these GPUs under the names their
// drivers report, without a name warning. The names are the ones real GPUs
// registered for each slice count (drivers 620.70.10 and 595.112.07).
func TestChartMigAllowlistKeepsRecordedNVMLNames(t *testing.T) {
	raw, err := os.ReadFile("../../../../../charts/hami/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Devices struct {
			Nvidia struct {
				MigProfileAllowlist []device.AllowedMigProfiles `yaml:"migProfileAllowlist"`
			} `yaml:"nvidia"`
		} `yaml:"devices"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	dev := &nvmlmock.Device{
		GetGpuInstanceProfileInfoFunc: func(id int) (nvml.GpuInstanceProfileInfo, nvml.Return) {
			return nvml.GpuInstanceProfileInfo{Id: uint32(id)}, nvml.SUCCESS
		},
		GetGpuInstancePossiblePlacementsFunc: func(*nvml.GpuInstanceProfileInfo) ([]nvml.GpuInstancePlacement, nvml.Return) {
			return nil, nvml.SUCCESS
		},
	}
	for model, recorded := range map[string][]string{
		"NVIDIA A100-SXM4-80GB":                        {"1g.10gb", "2g.20gb", "3g.40gb", "4g.40gb", "7g.80gb"},
		"NVIDIA H100 80GB HBM3":                        {"1g.10gb", "2g.20gb", "3g.40gb", "4g.40gb", "7g.80gb"},
		"NVIDIA H200":                                  {"1g.18gb", "2g.35gb", "3g.71gb", "4g.71gb", "7g.141gb"},
		"NVIDIA RTX PRO 6000 Blackwell Server Edition": {"1g.24gb", "2g.48gb", "4g.96gb"},
	} {
		t.Run(model, func(t *testing.T) {
			driver := make(map[int]driverProfileName)
			for _, name := range recorded {
				driver[profileNameToGIProfileID[profileSliceKey(name)]] = driverProfileName{name: "MIG " + name}
			}
			stubDriverProfileNames(t, driver)
			logs := captureKlog(t)
			plugin := &NvidiaDevicePlugin{
				migMgr:          newMigInstanceManager(driverLib(true)),
				schedulerConfig: nvidia.NvidiaConfig{MigProfileAllowlist: values.Devices.Nvidia.MigProfileAllowlist},
			}
			var names []string
			for _, profile := range plugin.discoverMigProfiles(dev, nvidia.NormalizeDeviceModel(model)) {
				names = append(names, profile.Name)
			}
			if !slices.Equal(names, recorded) {
				t.Fatalf("registered %v, want the recorded NVML names %v", names, recorded)
			}
			if got := migNameWarnings(logs); len(got) != 0 {
				t.Fatalf("%d name warnings with the default allowlist, want none:\n%s", len(got), logs.String())
			}
		})
	}
}
