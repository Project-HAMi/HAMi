/*
 * SPDX-License-Identifier: Apache-2.0
 *
 * The HAMi Contributors require contributions made to
 * this file be licensed under the Apache-2.0 license or a
 * compatible open source license.
 */
package cdi

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/NVIDIA/go-nvlib/pkg/nvlib/device"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	mock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/NVIDIA/nvidia-container-toolkit/pkg/nvcdi"
	nvcdispec "github.com/NVIDIA/nvidia-container-toolkit/pkg/nvcdi/spec"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	cdspec "tags.cncf.io/container-device-interface/specs-go"
)

func TestUnavailableAvailableParents(t *testing.T) {
	for _, tc := range []struct {
		name    string
		results []nvml.Return
		want    []string
		fail    bool
	}{
		{"healthy", []nvml.Return{nvml.SUCCESS, nvml.SUCCESS}, []string{"GPU-0", "GPU-1"}, false},
		{"lost", []nvml.Return{nvml.SUCCESS, nvml.ERROR_GPU_IS_LOST, nvml.SUCCESS}, []string{"GPU-0", "GPU-2"}, false},
		{"all lost", []nvml.Return{nvml.ERROR_GPU_IS_LOST}, nil, true},
		{"permission error", []nvml.Return{nvml.ERROR_NO_PERMISSION}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lib := &mock.Interface{DeviceGetCountFunc: func() (int, nvml.Return) { return len(tc.results), nvml.SUCCESS }, DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
				if tc.results[i] != nvml.SUCCESS {
					return nil, tc.results[i]
				}
				return &mock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }, GetUUIDFunc: func() (string, nvml.Return) { return fmt.Sprintf("GPU-%d", i), nvml.SUCCESS }}, nvml.SUCCESS
			}}
			ids, err := (&cdiHandler{nvmllib: lib, devicelib: device.New(lib, device.WithVerifySymbols(false))}).availableParentGPUUUIDs()
			if tc.fail {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, ids)
			}
		})
	}
}

type unavailableTestRedirectSpec struct {
	nvcdispec.Interface
	dir       string
	savedPath string
}

func (s *unavailableTestRedirectSpec) Save(path string) error {
	s.savedPath = filepath.Join(s.dir, filepath.Base(path))
	return s.Interface.Save(s.savedPath)
}

type unavailableTestSpecGenerator struct {
	dir       string
	ids       []string
	generated *unavailableTestRedirectSpec
}

func (g *unavailableTestSpecGenerator) GetSpec(ids ...string) (nvcdispec.Interface, error) {
	g.ids = append([]string(nil), ids...)
	devices := make([]cdspec.Device, 0, len(ids))
	for _, id := range ids {
		var index int
		if _, err := fmt.Sscanf(id, "GPU-%d", &index); err != nil {
			return nil, err
		}
		devices = append(devices, cdspec.Device{Name: id, ContainerEdits: cdspec.ContainerEdits{DeviceNodes: []*cdspec.DeviceNode{{Path: fmt.Sprintf("/dev/nvidia%d", index), Type: "c", Major: 195, Minor: int64(index)}}}})
	}
	spec, err := nvcdispec.New(nvcdispec.WithVendor("nvidia.com"), nvcdispec.WithClass("gpu"), nvcdispec.WithDeviceSpecs(devices))
	if err != nil {
		return nil, err
	}
	g.generated = &unavailableTestRedirectSpec{Interface: spec, dir: g.dir}
	return g.generated, nil
}

func TestUnavailableDynamicCDISpecContainsOnlyAccessibleParents(t *testing.T) {
	g := &unavailableTestSpecGenerator{dir: t.TempDir()}
	lib := &mock.Interface{DeviceGetCountFunc: func() (int, nvml.Return) { return 3, nvml.SUCCESS }, DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
		if i == 1 {
			return nil, nvml.ERROR_GPU_IS_LOST
		}
		return &mock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }, GetUUIDFunc: func() (string, nvml.Return) { return fmt.Sprintf("GPU-%d", i), nvml.SUCCESS }}, nvml.SUCCESS
	}}
	h := &cdiHandler{nvmllib: lib, devicelib: device.New(lib, device.WithVerifySymbols(false)), logger: logrus.New(), vendor: "nvidia.com", driverRoot: "/", targetDriverRoot: "/", devRoot: "/", targetDevRoot: "/", dynamicMIGMode: true, cdilibs: map[string]nvcdi.SpecGenerator{"gpu": g}}
	require.NoError(t, h.CreateSpecFile())
	require.Equal(t, []string{"GPU-0", "GPU-2"}, g.ids)
	data, err := os.ReadFile(g.generated.savedPath)
	require.NoError(t, err)
	var saved cdspec.Spec
	require.NoError(t, json.Unmarshal(data, &saved))
	require.Equal(t, "nvidia.com/gpu", saved.Kind)
	require.Len(t, saved.Devices, 2)
	require.Equal(t, "GPU-0", saved.Devices[0].Name)
	require.Equal(t, "GPU-2", saved.Devices[1].Name)
	require.Equal(t, "/dev/nvidia2", saved.Devices[1].ContainerEdits.DeviceNodes[0].Path)
	require.Equal(t, int64(2), saved.Devices[1].ContainerEdits.DeviceNodes[0].Minor)
}

func TestUnavailableCDISkipsParentWithUnavailableName(t *testing.T) {
	lib := &mock.Interface{DeviceGetCountFunc: func() (int, nvml.Return) { return 2, nvml.SUCCESS }, DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
		if i == 0 {
			return &mock.Device{GetNameFunc: func() (string, nvml.Return) { return "", nvml.ERROR_GPU_IS_LOST }}, nvml.SUCCESS
		}
		return &mock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }, GetUUIDFunc: func() (string, nvml.Return) { return "GPU-1", nvml.SUCCESS }}, nvml.SUCCESS
	}}
	ids, err := (&cdiHandler{nvmllib: lib, devicelib: device.New(lib, device.WithVerifySymbols(false))}).availableParentGPUUUIDs()
	require.NoError(t, err)
	require.Equal(t, []string{"GPU-1"}, ids)
}

func TestUnavailableCDISkipsParentWithUnavailableMIGMode(t *testing.T) {
	lib := &mock.Interface{DeviceGetCountFunc: func() (int, nvml.Return) { return 3, nvml.SUCCESS }, DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
		return &mock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetUUIDFunc: func() (string, nvml.Return) { return fmt.Sprintf("GPU-%d", i), nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) {
			if i == 1 {
				return 0, 0, nvml.ERROR_RESET_REQUIRED
			}
			return 0, 0, nvml.ERROR_NOT_SUPPORTED
		}}, nvml.SUCCESS
	}}
	h := &cdiHandler{nvmllib: lib, devicelib: device.New(lib, device.WithVerifySymbols(false))}
	ids, err := h.availableParentGPUUUIDs()
	require.NoError(t, err)
	require.Equal(t, []string{"GPU-0", "GPU-2"}, ids)
}

type alwaysFailingSpecGenerator struct{ nvcdi.SpecGenerator }

func (f alwaysFailingSpecGenerator) GetSpec(...string) (nvcdispec.Interface, error) {
	return nil, fmt.Errorf("spec generator failure")
}
func TestUnavailableDynamicCDIPropagatesSpecError(t *testing.T) {
	lib := &mock.Interface{DeviceGetCountFunc: func() (int, nvml.Return) { return 1, nvml.SUCCESS }, DeviceGetHandleByIndexFunc: func(int) (nvml.Device, nvml.Return) {
		return &mock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }, GetUUIDFunc: func() (string, nvml.Return) { return "GPU-0", nvml.SUCCESS }}, nvml.SUCCESS
	}}
	h := &cdiHandler{nvmllib: lib, devicelib: device.New(lib, device.WithVerifySymbols(false)), logger: logrus.New(), vendor: "nvidia.com", dynamicMIGMode: true, cdilibs: map[string]nvcdi.SpecGenerator{"gpu": alwaysFailingSpecGenerator{}}}
	require.NotPanics(t, func() { err := h.CreateSpecFile(); require.ErrorContains(t, err, "spec generator failure") })
}

func TestUnavailableDynamicCDIDiscoveryErrors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		count      int
		uuidStatus nvml.Return
		want       string
	}{
		{"no parents", 0, nvml.SUCCESS, "requires at least one accessible parent GPU"},
		{"UUID denied", 1, nvml.ERROR_NO_PERMISSION, "get parent GPU 0 UUID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lib := &mock.Interface{DeviceGetCountFunc: func() (int, nvml.Return) { return tc.count, nvml.SUCCESS }, DeviceGetHandleByIndexFunc: func(int) (nvml.Device, nvml.Return) {
				return &mock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }, GetUUIDFunc: func() (string, nvml.Return) { return "", tc.uuidStatus }}, nvml.SUCCESS
			}}
			h := &cdiHandler{nvmllib: lib, devicelib: device.New(lib, device.WithVerifySymbols(false)), logger: logrus.New(), vendor: "nvidia.com", dynamicMIGMode: true, cdilibs: map[string]nvcdi.SpecGenerator{"gpu": alwaysFailingSpecGenerator{}}}
			require.ErrorContains(t, h.CreateSpecFile(), tc.want)
		})
	}
}
