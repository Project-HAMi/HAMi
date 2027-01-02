/*
 * Copyright (c) 2026, HAMi. All rights reserved.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy at http://www.apache.org/licenses/LICENSE-2.0
 */

package plugin

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
)

func TestMigManagerLifecycle(t *testing.T) {
	lib := &nvmlmock.Interface{
		InitFunc:           func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc:       func() nvml.Return { return nvml.SUCCESS },
		DeviceGetCountFunc: func() (int, nvml.Return) { return 0, nvml.SUCCESS },
	}
	m := newMigInstanceManager(lib)
	if len(lib.InitCalls()) != 0 {
		t.Fatal("construction initialized NVML")
	}
	if _, _, err := m.deviceInventory(); err == nil {
		t.Fatal("query before Init succeeded")
	}
	m.Shutdown()
	for cycle := 1; cycle <= 2; cycle++ {
		for i := 0; i < 2; i++ {
			if err := m.Init(); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < 3; i++ {
			if _, _, err := m.deviceInventory(); err != nil {
				t.Fatal(err)
			}
			if _, err := m.nvmlBusyGPUs(); err != nil {
				t.Fatal(err)
			}
			if err := m.Release("unknown"); err != nil {
				t.Fatal(err)
			}
		}
		if len(lib.InitCalls()) != cycle || len(lib.ShutdownCalls()) != cycle-1 {
			t.Fatal("operations changed NVML session ownership")
		}
		m.Shutdown()
		m.Shutdown()
		if len(lib.ShutdownCalls()) != cycle {
			t.Fatal("shutdown was not paired exactly once")
		}
		if err := m.Release("unknown"); err == nil {
			t.Fatal("operation after Shutdown succeeded")
		}
	}
}

func TestMigManagerInitFailureCanRetry(t *testing.T) {
	attempt := 0
	lib := &nvmlmock.Interface{
		InitFunc: func() nvml.Return {
			attempt++
			if attempt == 1 {
				return nvml.ERROR_LIBRARY_NOT_FOUND
			}
			return nvml.SUCCESS
		},
		ShutdownFunc: func() nvml.Return { return nvml.SUCCESS },
	}
	m := newMigInstanceManager(lib)
	if err := m.Init(); err == nil {
		t.Fatal("expected init failure")
	}
	m.Shutdown()
	if len(lib.ShutdownCalls()) != 0 {
		t.Fatal("shutdown after failed Init")
	}
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	m.Shutdown()
	if len(lib.ShutdownCalls()) != 1 {
		t.Fatal("retry did not acquire a session")
	}
}

func TestMigManagerShutdownDrainsQuery(t *testing.T) {
	entered, unblock := make(chan struct{}), make(chan struct{})
	var unblockOnce sync.Once
	release := func() { unblockOnce.Do(func() { close(unblock) }) }
	defer release()
	lib := &nvmlmock.Interface{
		InitFunc:     func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc: func() nvml.Return { return nvml.SUCCESS },
		DeviceGetCountFunc: func() (int, nvml.Return) {
			close(entered)
			<-unblock
			return 0, nvml.SUCCESS
		},
	}
	m := newMigInstanceManager(lib)
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	queryDone := make(chan error, 1)
	go func() { _, _, err := m.deviceInventory(); queryDone <- err }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("query did not enter NVML")
	}
	closed := make(chan struct{})
	go func() { m.Shutdown(); close(closed) }()
	deadline := time.After(time.Second)
	for {
		m.sessionMu.Lock()
		closing := m.closing != nil
		m.sessionMu.Unlock()
		if closing {
			break
		}
		select {
		case <-deadline:
			t.Fatal("shutdown did not close admission")
		case <-time.After(time.Millisecond):
		}
	}
	if err := m.Release("unknown"); err == nil {
		t.Fatal("closing manager admitted new work")
	}
	if err := m.Init(); err == nil {
		t.Fatal("Init succeeded while shutting down")
	}
	if len(lib.ShutdownCalls()) != 0 {
		t.Fatal("NVML closed while query was active")
	}
	second := make(chan struct{})
	go func() { m.Shutdown(); close(second) }()
	release()
	if err := <-queryDone; err != nil {
		t.Fatal(err)
	}
	for _, done := range []chan struct{}{closed, second} {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("Shutdown did not finish")
		}
	}
	if len(lib.ShutdownCalls()) != 1 {
		t.Fatal("concurrent Shutdown released twice")
	}
}

// Exercise actual GI/CI creation, cache hits, adoption, and release through
// the borrowed library, rather than only counting empty operations.
func TestMigManagerAllocationUsesOneSession(t *testing.T) {
	placement := nvml.GpuInstancePlacement{Start: 0, Size: 1}
	ci := &nvmlmock.ComputeInstance{
		GetInfoFunc: func() (nvml.ComputeInstanceInfo, nvml.Return) { return nvml.ComputeInstanceInfo{Id: 2}, nvml.SUCCESS },
		DestroyFunc: func() nvml.Return { return nvml.SUCCESS },
	}
	gi := &nvmlmock.GpuInstance{
		GetInfoFunc: func() (nvml.GpuInstanceInfo, nvml.Return) {
			return nvml.GpuInstanceInfo{Id: 1, Placement: placement}, nvml.SUCCESS
		},
		GetComputeInstanceProfileInfoFunc: func(int, int) (nvml.ComputeInstanceProfileInfo, nvml.Return) {
			return nvml.ComputeInstanceProfileInfo{}, nvml.SUCCESS
		},
		CreateComputeInstanceFunc:  func(*nvml.ComputeInstanceProfileInfo) (nvml.ComputeInstance, nvml.Return) { return ci, nvml.SUCCESS },
		GetComputeInstanceByIdFunc: func(int) (nvml.ComputeInstance, nvml.Return) { return ci, nvml.SUCCESS },
		GetComputeInstancesFunc: func(*nvml.ComputeInstanceProfileInfo) ([]nvml.ComputeInstance, nvml.Return) {
			return []nvml.ComputeInstance{ci}, nvml.SUCCESS
		},
		DestroyFunc: func() nvml.Return { return nvml.SUCCESS },
	}
	migDev := &nvmlmock.Device{
		GetGpuInstanceIdFunc: func() (int, nvml.Return) { return 1, nvml.SUCCESS },
		GetUUIDFunc:          func() (string, nvml.Return) { return "MIG-test", nvml.SUCCESS },
	}
	dev := &nvmlmock.Device{
		GetUUIDFunc:    func() (string, nvml.Return) { return "GPU-test", nvml.SUCCESS },
		GetMigModeFunc: func() (int, int, nvml.Return) { return nvml.DEVICE_MIG_ENABLE, nvml.DEVICE_MIG_ENABLE, nvml.SUCCESS },
		GetGpuInstanceProfileInfoFunc: func(int) (nvml.GpuInstanceProfileInfo, nvml.Return) {
			return nvml.GpuInstanceProfileInfo{}, nvml.SUCCESS
		},
		GetGpuInstancePossiblePlacementsFunc: func(*nvml.GpuInstanceProfileInfo) ([]nvml.GpuInstancePlacement, nvml.Return) {
			return []nvml.GpuInstancePlacement{placement}, nvml.SUCCESS
		},
		CreateGpuInstanceWithPlacementFunc: func(*nvml.GpuInstanceProfileInfo, *nvml.GpuInstancePlacement) (nvml.GpuInstance, nvml.Return) {
			return gi, nvml.SUCCESS
		},
		GetMaxMigDeviceCountFunc:      func() (int, nvml.Return) { return 1, nvml.SUCCESS },
		GetMigDeviceHandleByIndexFunc: func(int) (nvml.Device, nvml.Return) { return migDev, nvml.SUCCESS },
		GetGpuInstanceByIdFunc:        func(int) (nvml.GpuInstance, nvml.Return) { return gi, nvml.SUCCESS },
		GetGpuInstancesFunc: func(*nvml.GpuInstanceProfileInfo) ([]nvml.GpuInstance, nvml.Return) {
			return []nvml.GpuInstance{gi}, nvml.SUCCESS
		},
	}
	lib := &nvmlmock.Interface{
		InitFunc:                   func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc:               func() nvml.Return { return nvml.SUCCESS },
		DeviceGetCountFunc:         func() (int, nvml.Return) { return 1, nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(int) (nvml.Device, nvml.Return) { return dev, nvml.SUCCESS },
	}
	m := newMigInstanceManager(lib)
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown()
	if index, err := m.gpuUUIDToIndex("GPU-test"); err != nil || index != 0 {
		t.Fatalf("gpuUUIDToIndex = %d, %v", index, err)
	}
	for i := 0; i < 2; i++ {
		result, err := m.EnsureAllocation(0, "1g.5gb", placement)
		if err != nil || result.MigUUID != "MIG-test" || result.Created != (i == 0) {
			t.Fatalf("EnsureAllocation = %+v, %v", result, err)
		}
	}
	if err := m.AdoptAllocation(0, "1g.5gb", "MIG-test", placement, 1, 2); err != nil {
		t.Fatal(err)
	}
	if err := m.ReconcileActiveAllocations(map[migAllocationKey]struct{}{allocationKey(0, "1g.5gb", placement): {}}); err != nil {
		t.Fatalf("active reconciliation failed: %v", err)
	}
	if err := m.ReconcileActiveAllocations(map[migAllocationKey]struct{}{}); err != nil {
		t.Fatalf("idle reconciliation failed: %v", err)
	}
	if state := m.byAllocation[allocationKey(0, "1g.5gb", placement)].State; state != migInstanceIdle {
		t.Fatalf("released allocation state = %s, want %s", state, migInstanceIdle)
	}
	if err := m.ReconcileActiveAllocations(map[migAllocationKey]struct{}{}); err != nil {
		t.Fatal(err)
	}
	if err := m.Release("MIG-test"); err != nil {
		t.Fatal(err)
	}
	if len(gi.DestroyCalls()) != 1 || len(ci.DestroyCalls()) != 1 {
		t.Fatal("release did not destroy GI and CI")
	}
	if len(lib.InitCalls()) != 1 || len(lib.ShutdownCalls()) != 0 {
		t.Fatal("allocation operations changed session ownership")
	}
	// Closing the session must never destroy an active allocation.
	if _, err := m.EnsureAllocation(0, "1g.5gb", placement); err != nil {
		t.Fatal(err)
	}
	m.Shutdown()
	if len(gi.DestroyCalls()) != 1 || len(ci.DestroyCalls()) != 1 {
		t.Fatal("Shutdown destroyed an allocation")
	}
	if len(lib.ShutdownCalls()) != 1 {
		t.Fatal("NVML was not shut down once")
	}
}

func TestDisableIdleGPUsTurnsOffMig(t *testing.T) {
	current, pending := nvml.DEVICE_MIG_ENABLE, nvml.DEVICE_MIG_ENABLE
	setCalls := 0
	dev := &nvmlmock.Device{
		GetMigModeFunc: func() (int, int, nvml.Return) { return current, pending, nvml.SUCCESS },
		SetMigModeFunc: func(n int) (nvml.Return, nvml.Return) {
			setCalls++
			if n != nvml.DEVICE_MIG_DISABLE {
				t.Fatalf("SetMigMode(%d)", n)
			}
			current, pending = nvml.DEVICE_MIG_DISABLE, nvml.DEVICE_MIG_DISABLE
			return nvml.SUCCESS, nvml.SUCCESS
		},
		GetGpuInstanceProfileInfoFunc: func(int) (nvml.GpuInstanceProfileInfo, nvml.Return) {
			return nvml.GpuInstanceProfileInfo{}, nvml.ERROR_NOT_SUPPORTED
		},
	}
	lib := &nvmlmock.Interface{
		InitFunc:                   func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc:               func() nvml.Return { return nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(int) (nvml.Device, nvml.Return) { return dev, nvml.SUCCESS },
	}
	m := newMigInstanceManager(lib)
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown()
	disabled, err := m.DisableIdleGPUs(1, nil, nil)
	if err != nil || len(disabled) != 1 || disabled[0] != 0 || setCalls != 1 {
		t.Fatalf("DisableIdleGPUs = %v, %v, setCalls=%d", disabled, err, setCalls)
	}
	if current != nvml.DEVICE_MIG_DISABLE {
		t.Fatal("hardware MIG mode was not disabled")
	}
}

func TestDisableIdleGPUsRequiresReset(t *testing.T) {
	afterSet := false
	dev := &nvmlmock.Device{
		GetMigModeFunc: func() (int, int, nvml.Return) {
			if afterSet {
				return nvml.DEVICE_MIG_ENABLE, nvml.DEVICE_MIG_DISABLE, nvml.SUCCESS
			}
			return nvml.DEVICE_MIG_ENABLE, nvml.DEVICE_MIG_ENABLE, nvml.SUCCESS
		},
		SetMigModeFunc: func(int) (nvml.Return, nvml.Return) {
			afterSet = true
			return nvml.SUCCESS, nvml.SUCCESS
		},
		GetGpuInstanceProfileInfoFunc: func(int) (nvml.GpuInstanceProfileInfo, nvml.Return) {
			return nvml.GpuInstanceProfileInfo{}, nvml.ERROR_NOT_SUPPORTED
		},
	}
	lib := &nvmlmock.Interface{
		InitFunc:                   func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc:               func() nvml.Return { return nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(int) (nvml.Device, nvml.Return) { return dev, nvml.SUCCESS },
	}
	m := newMigInstanceManager(lib)
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown()
	_, err := m.DisableIdleGPUs(1, nil, nil)
	if err == nil {
		t.Fatal("expected pending-reset error")
	}
	if !errors.Is(err, errMigModeNeedsReset) {
		t.Fatalf("DisableIdleGPUs error = %v, want errors.Is(errMigModeNeedsReset)", err)
	}
	if !strings.Contains(err.Error(), "reboot the VM") || !strings.Contains(err.Error(), nvidiaMIGGettingStartedURL) {
		t.Fatalf("operator guidance missing from error: %v", err)
	}
}

func TestDisableIdleGPUsUnsupportedIsNoop(t *testing.T) {
	setCalls := 0
	dev := &nvmlmock.Device{
		GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED },
		SetMigModeFunc: func(int) (nvml.Return, nvml.Return) {
			setCalls++
			return nvml.SUCCESS, nvml.SUCCESS
		},
	}
	lib := &nvmlmock.Interface{
		InitFunc:                   func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc:               func() nvml.Return { return nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(int) (nvml.Device, nvml.Return) { return dev, nvml.SUCCESS },
	}
	m := newMigInstanceManager(lib)
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown()
	disabled, err := m.DisableIdleGPUs(1, nil, nil)
	if err != nil || len(disabled) != 1 || setCalls != 0 {
		t.Fatalf("DisableIdleGPUs = %v, %v, setCalls=%d", disabled, err, setCalls)
	}
}

func TestDisableIdleGPUsAlreadyPendingMatchesResetSentinel(t *testing.T) {
	setCalls := 0
	dev := &nvmlmock.Device{
		GetMigModeFunc: func() (int, int, nvml.Return) {
			return nvml.DEVICE_MIG_ENABLE, nvml.DEVICE_MIG_DISABLE, nvml.SUCCESS
		},
		SetMigModeFunc: func(int) (nvml.Return, nvml.Return) {
			setCalls++
			return nvml.SUCCESS, nvml.SUCCESS
		},
	}
	lib := &nvmlmock.Interface{
		InitFunc:                   func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc:               func() nvml.Return { return nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(int) (nvml.Device, nvml.Return) { return dev, nvml.SUCCESS },
	}
	m := newMigInstanceManager(lib)
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown()
	_, err := m.DisableIdleGPUs(1, nil, nil)
	if err == nil || setCalls != 0 {
		t.Fatalf("DisableIdleGPUs = %v, setCalls=%d", err, setCalls)
	}
	if !errors.Is(err, errMigModeNeedsReset) {
		t.Fatalf("pending disable must match reset sentinel: %v", err)
	}
	wrapped := fmt.Errorf("disable MIG for hami-core: %w", err)
	if !errors.Is(wrapped, errMigModeNeedsReset) {
		t.Fatal("sentinel must survive wrapping")
	}
}

func TestDisableIdleGPUsBusyMIGFails(t *testing.T) {
	setCalls := 0
	dev := &nvmlmock.Device{
		GetMigModeFunc: func() (int, int, nvml.Return) {
			return nvml.DEVICE_MIG_ENABLE, nvml.DEVICE_MIG_ENABLE, nvml.SUCCESS
		},
		SetMigModeFunc: func(int) (nvml.Return, nvml.Return) {
			setCalls++
			return nvml.SUCCESS, nvml.SUCCESS
		},
	}
	lib := &nvmlmock.Interface{
		InitFunc:                   func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc:               func() nvml.Return { return nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(int) (nvml.Device, nvml.Return) { return dev, nvml.SUCCESS },
	}
	m := newMigInstanceManager(lib)
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown()
	_, err := m.DisableIdleGPUs(1, map[int]struct{}{0: {}}, nil)
	if err == nil || !strings.Contains(err.Error(), "in use") || setCalls != 0 {
		t.Fatalf("DisableIdleGPUs error = %v, setCalls=%d", err, setCalls)
	}
	if errors.Is(err, errMigModeNeedsReset) {
		t.Fatalf("in-use GPU must not match reset sentinel: %v", err)
	}
}
