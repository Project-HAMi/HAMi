/*
Copyright 2024 The HAMi Authors.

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

package main

import (
	"fmt"
	"strings"

	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/plugin"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"

	spec "github.com/NVIDIA/k8s-device-plugin/api/config/v1"
	cli "github.com/urfave/cli/v2"
	"k8s.io/klog/v2"
)

// deprecatedFlags are accepted so that existing command lines keep working,
// but nothing reads them. Their settings come from the device config file.
// They are string flags so that the help shows no default and a value that
// no longer parses as a number does not stop the plugin from starting.
var deprecatedFlags = []string{
	"node-name",
	"device-split-count",
	"device-memory-scaling",
	"device-cores-scaling",
	"resource-name",
}

// deprecatedFlagsSet returns the deprecated flags that were set on the
// command line or through their environment variables.
func deprecatedFlagsSet(c *cli.Context) []string {
	var set []string
	for _, name := range deprecatedFlags {
		if c.IsSet(name) {
			set = append(set, name)
		}
	}
	return set
}

func addFlags() []cli.Flag {
	addition := []cli.Flag{
		&cli.StringFlag{
			Name:    "node-name",
			Usage:   "Deprecated and ignored: the node name is read from the NODE_NAME environment variable",
			EnvVars: []string{"NodeName"},
		},
		&cli.StringFlag{
			Name:    "device-split-count",
			Usage:   "Deprecated and ignored: set deviceSplitCount in the device config file (devices.nvidia.deviceSplitCount)",
			EnvVars: []string{"DEVICE_SPLIT_COUNT"},
		},
		&cli.StringFlag{
			Name:    "device-memory-scaling",
			Usage:   "Deprecated and ignored: set deviceMemoryScaling in the device config file (devices.nvidia.deviceMemoryScaling)",
			EnvVars: []string{"DEVICE_MEMORY_SCALING"},
		},
		&cli.StringFlag{
			Name:    "device-cores-scaling",
			Usage:   "Deprecated and ignored: set deviceCoreScaling in the device config file (devices.nvidia.deviceCoreScaling)",
			EnvVars: []string{"DEVICE_CORES_SCALING"},
		},
		&cli.BoolFlag{
			Name:    "disable-core-limit",
			Value:   false,
			Usage:   "If set, the core utilization limit will be ignored",
			EnvVars: []string{"DISABLE_CORE_LIMIT"},
		},
		&cli.StringFlag{
			Name:  "resource-name",
			Usage: "Deprecated and ignored: set resourceCountName in the device config file (devices.nvidia.resourceCountName)",
		},
		&cli.BoolFlag{
			Name:    "report-node-capacity",
			Value:   false,
			Usage:   "If set, memory and core resources will be reported to node capacity and allocatable",
			EnvVars: []string{"REPORT_NODE_CAPACITY"},
		},
	}
	return addition
}

// updateFromCLIFlag conditionally updates the config flag at 'pflag' to the value of the CLI flag with name 'flagName'.
func updateFromCLIFlag[T any](pflag **T, c *cli.Context, flagName string) {
	if c.IsSet(flagName) || *pflag == (*T)(nil) {
		switch flag := any(pflag).(type) {
		case **string:
			*flag = new(c.String(flagName))
		case **[]string:
			*flag = new(c.StringSlice(flagName))
		case **bool:
			*flag = new(c.Bool(flagName))
		case **float64:
			*flag = new(c.Float64(flagName))
		case **uint:
			*flag = new(c.Uint(flagName))
		default:
			panic(fmt.Errorf("unsupported flag type for %v: %T", flagName, flag))
		}
	}
}

func generateDeviceConfigFromNvidia(cfg *spec.Config, c *cli.Context, flags []cli.Flag) (nvidia.DeviceConfig, error) {
	devcfg := nvidia.DeviceConfig{
		Config:           cfg,
		DisableCoreLimit: c.Bool("disable-core-limit"),
	}

	klog.Infoln("flags=", flags)
	for _, flag := range flags {
		for _, n := range flag.Names() {
			// Common flags
			if strings.Compare(n, "config-file") == 0 {
				updateFromCLIFlag(&plugin.ConfigFile, c, n)
			}
		}
	}

	for _, name := range deprecatedFlagsSet(c) {
		klog.Warningf("--%s is deprecated and has no effect; see its --help text for the replacement", name)
	}

	config, err := config.LoadConfig(*plugin.ConfigFile)
	if err != nil {
		return devcfg, fmt.Errorf("failed to load device config file %s: %w", *plugin.ConfigFile, err)
	}
	if c.IsSet("report-node-capacity") || c.Bool("report-node-capacity") {
		reportCap := c.Bool("report-node-capacity")
		devcfg.ReportNodeCapacity = &reportCap
	}
	devcfg.ResourceName = &config.NvidiaConfig.ResourceCountName
	klog.Infoln("reading config=", config.NvidiaConfig.ResourceCountName, "devcfg", *devcfg.ResourceName, "configfile=", *plugin.ConfigFile)
	return devcfg, nil
}
