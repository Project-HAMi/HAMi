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

package device

import (
	"testing"

	"gotest.tools/v3/assert"
)

func TestDeviceInfoDeepCopyIsolation(t *testing.T) {
	orig := DeviceInfo{
		ID:           "GPU-0",
		Index:        0,
		Count:        10,
		Devmem:       16384,
		Devcore:      100,
		Type:         "NVIDIA",
		Numa:         1,
		Mode:         "mig",
		Health:       true,
		DeviceVendor: "NVIDIA",
		MIGProfiles: []MigProfile{
			{
				Name:       "1g.5gb",
				MemoryMB:   5120,
				Core:       14,
				SliceCount: 1,
				Placements: []MigPlacement{{Start: 0, Size: 1}},
			},
		},
		MIGTemplate: []Geometry{
			{{Name: "1g.5gb", Core: 14, Memory: 5120, Count: 1}},
		},
		CustomInfo: map[string]any{"driver": "550.54"},
		DevicePairScore: DevicePairScore{
			ID:     "GPU-0",
			Scores: map[string]int{"GPU-1": 100},
		},
	}

	copied := orig.DeepCopy()
	assert.DeepEqual(t, orig, copied)

	// Mutate nested slices and maps on the copy and verify original stays intact.
	copied.MIGProfiles[0].Name = "2g.10gb"
	copied.MIGProfiles[0].Placements[0].Size = 2
	copied.MIGTemplate[0][0].Count = 4
	copied.CustomInfo["driver"] = "560.00"
	copied.DevicePairScore.Scores["GPU-1"] = 10

	assert.Equal(t, orig.MIGProfiles[0].Name, "1g.5gb")
	assert.Equal(t, orig.MIGProfiles[0].Placements[0].Size, uint32(1))
	assert.Equal(t, orig.MIGTemplate[0][0].Count, int64(1))
	assert.Equal(t, orig.CustomInfo["driver"], "550.54")
	assert.Equal(t, orig.DevicePairScore.Scores["GPU-1"], 100)

	// Nil nested fields remain nil.
	empty := (DeviceInfo{ID: "GPU-empty"}).DeepCopy()
	assert.Assert(t, empty.MIGProfiles == nil)
	assert.Assert(t, empty.MIGTemplate == nil)
	assert.Assert(t, empty.CustomInfo == nil)
	assert.Assert(t, empty.DevicePairScore.Scores == nil)
}

func TestDeepCopyDeviceInfos(t *testing.T) {
	assert.Assert(t, DeepCopyDeviceInfos(nil) == nil)

	empty := DeepCopyDeviceInfos([]DeviceInfo{})
	assert.Assert(t, empty != nil)
	assert.Equal(t, len(empty), 0)

	orig := []DeviceInfo{
		{
			ID:         "GPU-0",
			CustomInfo: map[string]any{"k": "v0"},
			MIGProfiles: []MigProfile{
				{Name: "1g.5gb", Placements: []MigPlacement{{Start: 0, Size: 1}}},
			},
		},
	}

	copied := DeepCopyDeviceInfos(orig)
	assert.DeepEqual(t, orig, copied)

	copied[0].ID = "GPU-mutated"
	copied[0].CustomInfo["k"] = "v1"
	copied[0].MIGProfiles[0].Placements[0].Start = 3

	assert.Equal(t, orig[0].ID, "GPU-0")
	assert.Equal(t, orig[0].CustomInfo["k"], "v0")
	assert.Equal(t, orig[0].MIGProfiles[0].Placements[0].Start, uint32(0))
}
