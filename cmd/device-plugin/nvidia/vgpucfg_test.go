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
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	spec "github.com/NVIDIA/k8s-device-plugin/api/config/v1"
	cli "github.com/urfave/cli/v2"

	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/plugin"
)

func newTestConfigFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("{}"), 0644); err != nil {
		t.Fatalf("failed to write test config file: %v", err)
	}
	return path
}

func newReportNodeCapacityContext(t *testing.T, set bool, value bool) *cli.Context {
	t.Helper()
	app := &cli.App{Flags: addFlags()}
	flagSet := flag.NewFlagSet("test", flag.ContinueOnError)
	flagSet.Bool("report-node-capacity", false, "")
	if set {
		if err := flagSet.Set("report-node-capacity", boolString(value)); err != nil {
			t.Fatalf("failed to set report-node-capacity flag: %v", err)
		}
	}
	return cli.NewContext(app, flagSet, nil)
}

func boolString(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

func TestGenerateDeviceConfigFromNvidiaReportNodeCapacity(t *testing.T) {
	tests := []struct {
		name         string
		ctx          func(t *testing.T) *cli.Context
		wantCapacity *bool
	}{
		{
			name: "flag explicitly set to true",
			ctx: func(t *testing.T) *cli.Context {
				return newReportNodeCapacityContext(t, true, true)
			},
			wantCapacity: new(true),
		},
		{
			name: "flag not set, defaults to false",
			ctx: func(t *testing.T) *cli.Context {
				return newReportNodeCapacityContext(t, false, false)
			},
			wantCapacity: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configPath := newTestConfigFile(t)
			plugin.ConfigFile = &configPath

			devcfg, err := generateDeviceConfigFromNvidia(&spec.Config{}, tt.ctx(t), nil)
			if err != nil {
				t.Fatalf("generateDeviceConfigFromNvidia() error = %v", err)
			}

			if tt.wantCapacity == nil {
				if devcfg.ReportNodeCapacity != nil {
					t.Errorf("ReportNodeCapacity = %v, want nil", *devcfg.ReportNodeCapacity)
				}
				return
			}
			if devcfg.ReportNodeCapacity == nil || *devcfg.ReportNodeCapacity != *tt.wantCapacity {
				t.Errorf("ReportNodeCapacity = %v, want %v", devcfg.ReportNodeCapacity, *tt.wantCapacity)
			}
		})
	}
}

func TestGenerateDeviceConfigFromNvidiaDisableCoreLimit(t *testing.T) {
	tests := []struct {
		name string
		args []string
		env  string
		want bool
	}{
		{name: "unset defaults to false"},
		{name: "CLI true", args: []string{"--disable-core-limit=true"}, want: true},
		{name: "CLI false", args: []string{"--disable-core-limit=false"}},
		{name: "bare CLI flag", args: []string{"--disable-core-limit"}, want: true},
		{name: "environment true", env: "true", want: true},
		{name: "environment false", env: "false"},
		{name: "CLI false overrides environment true", args: []string{"--disable-core-limit=false"}, env: "true"},
		{name: "CLI true overrides environment false", args: []string{"--disable-core-limit=true"}, env: "false", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DISABLE_CORE_LIMIT", tt.env)
			previous := plugin.ConfigFile
			t.Cleanup(func() { plugin.ConfigFile = previous })
			configPath := newTestConfigFile(t)
			plugin.ConfigFile = &configPath
			cfg := &spec.Config{}
			called := false
			app := &cli.App{
				Flags: addFlags(),
				Action: func(c *cli.Context) error {
					called = true
					got, err := generateDeviceConfigFromNvidia(cfg, c, nil)
					if err != nil {
						return err
					}
					if got.DisableCoreLimit != tt.want {
						t.Errorf("DisableCoreLimit = %v, want %v", got.DisableCoreLimit, tt.want)
					}
					if got.Config != cfg {
						t.Error("upstream NVIDIA config was not preserved")
					}
					return nil
				},
			}
			if err := app.Run(append([]string{"test"}, tt.args...)); err != nil {
				t.Fatalf("parse CLI and generate config: %v", err)
			}
			if !called {
				t.Fatal("CLI action was not called")
			}
		})
	}
}

func TestDeprecatedFlagsSet(t *testing.T) {
	tests := []struct {
		name string
		args []string
		env  map[string]string
		want []string
	}{
		{name: "none set"},
		{name: "NODE_NAME alone is not the deprecated flag", env: map[string]string{"NODE_NAME": "n1"}},
		{
			name: "CLI flags",
			args: []string{"--node-name=n1", "--device-split-count=4", "--device-memory-scaling=2", "--device-cores-scaling=2", "--resource-name=nvidia.com/vgpu"},
			want: []string{"node-name", "device-split-count", "device-memory-scaling", "device-cores-scaling", "resource-name"},
		},
		{
			name: "environment variables",
			env:  map[string]string{"NodeName": "n1", "DEVICE_SPLIT_COUNT": "4", "DEVICE_MEMORY_SCALING": "2", "DEVICE_CORES_SCALING": "2"},
			want: []string{"node-name", "device-split-count", "device-memory-scaling", "device-cores-scaling"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, k := range []string{"NODE_NAME", "NodeName", "DEVICE_SPLIT_COUNT", "DEVICE_MEMORY_SCALING", "DEVICE_CORES_SCALING"} {
				t.Setenv(k, tt.env[k])
				if _, ok := tt.env[k]; !ok {
					os.Unsetenv(k)
				}
			}
			var got []string
			app := &cli.App{
				Flags: addFlags(),
				Action: func(c *cli.Context) error {
					got = deprecatedFlagsSet(c)
					return nil
				},
			}
			if err := app.Run(append([]string{"test"}, tt.args...)); err != nil {
				t.Fatalf("parse CLI: %v", err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("deprecatedFlagsSet() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGenerateDeviceConfigFromNvidiaIgnoresDeprecatedFlags(t *testing.T) {
	previous := plugin.ConfigFile
	t.Cleanup(func() { plugin.ConfigFile = previous })
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte("nvidia:\n  resourceCountName: nvidia.com/gpu\n"), 0644); err != nil {
		t.Fatalf("failed to write test config file: %v", err)
	}
	plugin.ConfigFile = &configPath
	app := &cli.App{
		Flags: addFlags(),
		Action: func(c *cli.Context) error {
			got, err := generateDeviceConfigFromNvidia(&spec.Config{}, c, nil)
			if err != nil {
				return err
			}
			if *got.ResourceName != "nvidia.com/gpu" {
				t.Errorf("ResourceName = %q, want the config file value nvidia.com/gpu", *got.ResourceName)
			}
			return nil
		},
	}
	if err := app.Run([]string{"test", "--resource-name=nvidia.com/vgpu", "--device-split-count=4"}); err != nil {
		t.Fatalf("parse CLI and generate config: %v", err)
	}
}

func TestGenerateDeviceConfigFromNvidiaReturnsLoadError(t *testing.T) {
	previous := plugin.ConfigFile
	t.Cleanup(func() { plugin.ConfigFile = previous })
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	plugin.ConfigFile = &missing
	app := &cli.App{
		Flags: addFlags(),
		Action: func(c *cli.Context) error {
			_, err := generateDeviceConfigFromNvidia(&spec.Config{}, c, nil)
			return err
		},
	}
	err := app.Run([]string{"test"})
	if err == nil {
		t.Fatal("expected an error for a missing config file")
	}
	if !strings.Contains(err.Error(), missing) || strings.Contains(err.Error(), "ascend") {
		t.Errorf("error = %q, want it to name %s and not mention ascend", err, missing)
	}
}

func TestDeprecatedFlagsHelpShowsNoDefault(t *testing.T) {
	var out strings.Builder
	app := &cli.App{Name: "test", Flags: addFlags(), Writer: &out}
	if err := app.Run([]string{"test", "--help"}); err != nil {
		t.Fatalf("render help: %v", err)
	}
	for _, name := range deprecatedFlags {
		var line string
		for l := range strings.SplitSeq(out.String(), "\n") {
			if strings.Contains(l, "--"+name+" ") {
				line = l
				break
			}
		}
		if line == "" {
			t.Errorf("--%s is missing from the help output", name)
			continue
		}
		if !strings.Contains(line, "Deprecated and ignored") {
			t.Errorf("--%s help does not say it is deprecated: %q", name, line)
		}
		if strings.Contains(line, "(default:") {
			t.Errorf("--%s help shows a default: %q", name, line)
		}
	}
}

func TestDeprecatedNumericFlagsAcceptAnyValue(t *testing.T) {
	var got []string
	app := &cli.App{
		Flags: addFlags(),
		Action: func(c *cli.Context) error {
			got = deprecatedFlagsSet(c)
			return nil
		},
	}
	if err := app.Run([]string{"test", "--device-split-count=abc", "--device-memory-scaling=", "--device-cores-scaling=x"}); err != nil {
		t.Fatalf("an ignored flag must not fail parsing: %v", err)
	}
	want := []string{"device-split-count", "device-memory-scaling", "device-cores-scaling"}
	if !slices.Equal(got, want) {
		t.Errorf("deprecatedFlagsSet() = %v, want %v", got, want)
	}
}
