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

package scheduler

import (
	"testing"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
)

// The quota manager and the device registry are package level, so a test that
// changes them and leaves them changed decides what a later test sees. These
// helpers hand each test its own state and put the default one back.

// defaultTestDeviceConfig is the device config TestMain registers and that
// initTestDevices restores.
func defaultTestDeviceConfig() *config.Config {
	return &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "hami.io/gpu",
			ResourceMemoryName:           "hami.io/gpumem",
			ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
			ResourceCoreName:             "hami.io/gpucores",
			DefaultMemory:                0,
			DefaultCores:                 0,
			DefaultGPUNum:                1,
		},
	}
}

// initTestDevices registers cfg for the test and registers the TestMain
// devices again when the test ends.
func initTestDevices(t *testing.T, cfg *config.Config) error {
	t.Helper()
	t.Cleanup(func() {
		if err := config.InitDevicesWithConfig(defaultTestDeviceConfig()); err != nil {
			t.Errorf("restore the default devices: %v", err)
		}
	})
	return config.InitDevicesWithConfig(cfg)
}

// resetQuotaManager gives the test an empty quota manager and empties it
// again when the test ends. Every Scheduler shares device.NewQuotaManager().
func resetQuotaManager(t *testing.T) {
	t.Helper()
	qm := device.NewQuotaManager()
	qm.Reset()
	t.Cleanup(qm.Reset)
}
