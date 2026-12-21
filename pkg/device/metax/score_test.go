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

package metax

import (
	"testing"
)

func TestLinkDeviceScore(t *testing.T) {
	for _, ts := range []struct {
		name     string
		from     *LinkDevice
		to       *LinkDevice
		expected int
	}{
		{
			name:     "same uuid returns zero even in same link zone",
			from:     &LinkDevice{uuid: "GPU-1", linkZone: 1},
			to:       &LinkDevice{uuid: "GPU-1", linkZone: 1},
			expected: 0,
		},
		{
			name:     "from unknown link zone returns zero",
			from:     &LinkDevice{uuid: "GPU-1", linkZone: 0},
			to:       &LinkDevice{uuid: "GPU-2", linkZone: 1},
			expected: 0,
		},
		{
			name:     "to unknown link zone returns zero",
			from:     &LinkDevice{uuid: "GPU-1", linkZone: 1},
			to:       &LinkDevice{uuid: "GPU-2", linkZone: 0},
			expected: 0,
		},
		{
			name:     "both unknown link zone returns zero",
			from:     &LinkDevice{uuid: "GPU-1", linkZone: 0},
			to:       &LinkDevice{uuid: "GPU-2", linkZone: 0},
			expected: 0,
		},
		{
			name:     "same non-zero link zone returns DirectLinkScore",
			from:     &LinkDevice{uuid: "GPU-1", linkZone: 2},
			to:       &LinkDevice{uuid: "GPU-2", linkZone: 2},
			expected: DirectLinkScore,
		},
		{
			name:     "different non-zero link zones return zero",
			from:     &LinkDevice{uuid: "GPU-1", linkZone: 1},
			to:       &LinkDevice{uuid: "GPU-2", linkZone: 2},
			expected: 0,
		},
	} {
		t.Run(ts.name, func(t *testing.T) {
			got := ts.from.score(ts.to)
			if got != ts.expected {
				t.Errorf("LinkDevice.score() = %d, expected %d", got, ts.expected)
			}
		})
	}
}

func TestLinkDevicesScore(t *testing.T) {
	for _, ts := range []struct {
		name     string
		devs     LinkDevices
		expected int
	}{
		{
			name:     "nil slice returns zero",
			devs:     nil,
			expected: 0,
		},
		{
			name:     "empty slice returns zero",
			devs:     LinkDevices{},
			expected: 0,
		},
		{
			name: "single device returns zero",
			devs: LinkDevices{
				{uuid: "GPU-1", linkZone: 1},
			},
			expected: 0,
		},
		{
			name: "two devices in same zone",
			devs: LinkDevices{
				{uuid: "GPU-1", linkZone: 1},
				{uuid: "GPU-2", linkZone: 1},
			},
			expected: DirectLinkScore,
		},
		{
			name: "duplicate uuid in same zone scores zero",
			devs: LinkDevices{
				{uuid: "GPU-1", linkZone: 1},
				{uuid: "GPU-1", linkZone: 1},
			},
			expected: 0,
		},
		{
			name: "three devices in same zone sum pairwise",
			devs: LinkDevices{
				{uuid: "GPU-1", linkZone: 1},
				{uuid: "GPU-2", linkZone: 1},
				{uuid: "GPU-3", linkZone: 1},
			},
			expected: 3 * DirectLinkScore,
		},
		{
			name: "four devices in same zone sum pairwise",
			devs: LinkDevices{
				{uuid: "GPU-1", linkZone: 1},
				{uuid: "GPU-2", linkZone: 1},
				{uuid: "GPU-3", linkZone: 1},
				{uuid: "GPU-4", linkZone: 1},
			},
			expected: 6 * DirectLinkScore,
		},
		{
			name: "mixed three devices two same zone one different",
			devs: LinkDevices{
				{uuid: "GPU-1", linkZone: 1},
				{uuid: "GPU-2", linkZone: 1},
				{uuid: "GPU-3", linkZone: 2},
			},
			expected: DirectLinkScore,
		},
		{
			name: "four devices across two zones",
			devs: LinkDevices{
				{uuid: "GPU-1", linkZone: 1},
				{uuid: "GPU-2", linkZone: 1},
				{uuid: "GPU-3", linkZone: 2},
				{uuid: "GPU-4", linkZone: 2},
			},
			expected: 2 * DirectLinkScore,
		},
		{
			name: "mixed devices with unknown link zone",
			devs: LinkDevices{
				{uuid: "GPU-1", linkZone: 0},
				{uuid: "GPU-2", linkZone: 1},
				{uuid: "GPU-3", linkZone: 1},
				{uuid: "GPU-4", linkZone: 0},
			},
			expected: DirectLinkScore,
		},
	} {
		t.Run(ts.name, func(t *testing.T) {
			got := ts.devs.Score()
			if got != ts.expected {
				t.Errorf("LinkDevices.Score() = %d, expected %d", got, ts.expected)
			}
		})
	}
}

func TestLinkDevicesString(t *testing.T) {
	for _, ts := range []struct {
		name     string
		devs     LinkDevices
		expected string
	}{
		{
			name:     "empty slice",
			devs:     LinkDevices{},
			expected: "[]",
		},
		{
			name: "single device",
			devs: LinkDevices{
				{uuid: "GPU-1", linkZone: 1},
			},
			expected: "[{GPU-1 1}]",
		},
		{
			name: "multiple devices",
			devs: LinkDevices{
				{uuid: "GPU-1", linkZone: 1},
				{uuid: "GPU-2", linkZone: 1},
			},
			expected: "[{GPU-1 1}{GPU-2 1}]",
		},
	} {
		t.Run(ts.name, func(t *testing.T) {
			got := ts.devs.String()
			if got != ts.expected {
				t.Errorf("LinkDevices.String() = %q, expected %q", got, ts.expected)
			}
		})
	}
}
