// Copyright 2026 The HAMi Authors.
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	spec "github.com/NVIDIA/k8s-device-plugin/api/config/v1"
	"golang.org/x/sys/unix"
	cdspec "tags.cncf.io/container-device-interface/specs-go"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/cudainfo"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

const (
	mpsV3ContainerPipe = "/run/hami-mps"
	mpsV3StateVersion  = 620
)

type mpsV3Allocation struct {
	Version        int                  `json:"version,omitempty"`
	ComputeMode    string               `json:"computeMode,omitempty"`
	SMPolicy       nvidia.MPSV3SMPolicy `json:"smPolicy,omitzero"`
	PodUID         string               `json:"podUID"`
	Container      string               `json:"container"`
	GPUs           []string             `json:"gpus"`
	Memory         int64                `json:"memoryMiB"`
	Percent        int64                `json:"percent"`
	SMCount        int64                `json:"smCount,omitempty"`
	Prepared       bool                 `json:"prepared"`
	CleanupPending bool                 `json:"cleanupPending,omitempty"`
	Server         string               `json:"server"`
	Namespace      string               `json:"namespace"`
}

type mpsV3Manager struct {
	policy           nvidia.MPSV3NodeConfig
	mu               sync.Mutex
	healthMu         sync.Mutex
	root             string
	binary           string
	cdiRoot          string
	lock             *os.File
	run              func(context.Context, ...string) (string, error)
	allocations      map[string]mpsV3Allocation
	geometry         map[string]nvidia.MPSV3Geometry
	healthy          atomic.Bool
	incompatibleGPUs map[string]bool
	unhealthyGPUs    atomic.Pointer[map[string]bool]
	generation       uint64 // Protected by mu. Changes before allocation mutations.
	daemonFailures   int    // Protected by mu.

	deviceAllocations atomic.Pointer[map[string]mpsV3Allocation] // Immutable snapshot for device registration.
}

func newMPSV3Manager() *mpsV3Manager {
	root := os.Getenv("HAMI_MPS_V3_ROOT")
	if root == "" {
		root = "/var/run/hami/mps-v3"
	}
	binary := os.Getenv("HAMI_MPS_V3_BINARY")
	if binary == "" {
		binary = "nvidia-cuda-mps-control"
	}
	m := &mpsV3Manager{
		root: root, binary: binary, cdiRoot: "/var/run/cdi", allocations: make(map[string]mpsV3Allocation),
		policy: nvidia.MPSV3NodeConfig{ComputeMode: nvidia.MPSV3NamespaceCap},
	}
	m.run = func(ctx context.Context, args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, m.binary, append([]string{"-p", "3"}, args...)...)
		env := os.Environ()
		for _, key := range []string{"CUDA_MPS_PROTOCOL_VERSION", "CUDA_MPS_PIPE_DIRECTORY", "CUDA_MPS_LOG_DIRECTORY", "CUDA_VISIBLE_DEVICES", "CUDA_MPS_ACTIVE_THREAD_PERCENTAGE", "CUDA_MPS_SM_PARTITION", "CUDA_MPS_PINNED_DEVICE_MEM_LIMIT"} {
			env = slices.DeleteFunc(env, func(e string) bool { return strings.HasPrefix(e, key+"=") })
		}
		cmd.Env = append(env, "CUDA_MPS_PROTOCOL_VERSION=3", "CUDA_MPS_PIPE_DIRECTORY="+filepath.Join(m.root, "pipe"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("MPS v3 %v: %w: %s", args, err, strings.TrimSpace(string(out)))
		}
		return strings.TrimSpace(string(out)), nil
	}
	return m
}

func mpsV3Name(prefix, key string) string {
	sum := sha256.Sum256([]byte(key))
	return fmt.Sprintf("%s_%x", prefix, sum[:12])
}
func (m *mpsV3Manager) statePath() string { return filepath.Join(m.root, "allocations.json") }
func atomicMPSFile(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".mps-v3-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(mode); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
func (m *mpsV3Manager) save() error {
	data, err := json.Marshal(m.allocations)
	if err != nil {
		return err
	}
	if err := atomicMPSFile(m.statePath(), data, 0600); err != nil {
		return err
	}
	m.publishDeviceAllocations()
	return nil
}

func (m *mpsV3Manager) publishDeviceAllocations() {
	snapshot := maps.Clone(m.allocations)
	m.deviceAllocations.Store(&snapshot)
}

func (m *mpsV3Manager) load() error {
	data, err := os.ReadFile(m.statePath())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var saved map[string]mpsV3Allocation
	if err = json.Unmarshal(data, &saved); err != nil {
		return fmt.Errorf("read MPS allocation state: %w", err)
	}
	for key, a := range saved {
		if a.Version != mpsV3StateVersion {
			return fmt.Errorf("unrecognized MPS allocation state version %d", a.Version)
		}
		if (a.ComputeMode != nvidia.MPSV3NamespaceCap && a.ComputeMode != nvidia.MPSV3ServerTimeslice) ||
			(a.SMCount > 0 && a.ComputeMode != nvidia.MPSV3NamespaceCap) || (a.SMCount == 0 && a.SMPolicy.Elastic()) {
			return fmt.Errorf("invalid MPS compute policy in allocation state for %q", key)
		}
		if key != a.Namespace || a.PodUID == "" || a.Container == "" || a.Namespace != mpsV3Name("ns", a.PodUID+"/"+a.Container) || len(a.GPUs) == 0 || !slices.IsSorted(a.GPUs) || a.Server != a.serverName() || a.Memory <= 0 || a.Percent < 1 || a.Percent > 100 || a.SMCount < 0 {
			return fmt.Errorf("invalid MPS allocation state for %q", key)
		}
		for i, id := range a.GPUs {
			if !validMPSGPU(id) || i > 0 && id == a.GPUs[i-1] {
				return fmt.Errorf("invalid GPU in MPS state")
			}
		}
	}
	if saved != nil {
		m.allocations = saved
	}
	m.publishDeviceAllocations()
	return nil
}
func (a mpsV3Allocation) serverName() string {
	key := strings.Join(a.GPUs, ",")
	if a.ComputeMode == nvidia.MPSV3ServerTimeslice {
		key = a.PodUID + "/" + a.Container + "/" + key
	}
	return mpsV3Name("srv", key)
}

func (m *mpsV3Manager) close() {
	if m.lock != nil {
		_ = m.lock.Close()
		m.lock = nil
	}
}
func (m *mpsV3Manager) start(ctx context.Context, live map[string]bool) (resultErr error) {
	if !filepath.IsAbs(m.root) || filepath.Clean(m.root) != m.root || m.root == "/" {
		return fmt.Errorf("MPS root must be an absolute clean dedicated host path")
	}
	for _, p := range []string{m.root, m.cdiRoot} {
		if err := os.MkdirAll(p, 0755); err != nil {
			return err
		}
	}
	var err error
	m.lock, err = os.OpenFile(filepath.Join(m.root, "manager.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer func() {
		if resultErr != nil {
			m.close()
		}
	}()
	if err = unix.Flock(int(m.lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("another MPS manager owns %s: %w", m.root, err)
	}
	if err = m.load(); err != nil {
		return err
	}
	if err = m.recover(ctx, live); err != nil {
		return err
	}
	m.healthy.Store(true)
	return nil
}

func (m *mpsV3Manager) recover(ctx context.Context, live map[string]bool) error {
	for _, a := range m.allocations {
		if live[a.PodUID] && a.ComputeMode != m.policy.ComputeMode {
			return fmt.Errorf("MPS allocation %s uses a different compute mode; drain the node first", a.Namespace)
		}
	}
	if _, err := m.run(ctx, "compute-policy", "get", "timeslice"); err != nil {
		return fmt.Errorf("cannot connect to externally managed r620 MPS daemon at %s: %w", filepath.Join(m.root, "pipe"), err)
	}
	names, err := m.serverNames(ctx)
	if err != nil {
		return err
	}
	owned := make(map[string]bool, len(m.allocations))
	for _, a := range m.allocations {
		owned[a.Server] = true
	}
	for _, name := range names {
		if !owned[name] {
			return fmt.Errorf("unowned MPS server %s in the dedicated daemon; drain the node first", name)
		}
	}
	for _, a := range m.allocations {
		if live[a.PodUID] && a.Prepared {
			if err = m.checkComputePolicy(ctx); err != nil {
				return err
			}
			break
		}
	}
	if _, err = m.run(ctx, "context-share", "set", "default_socket=off"); err != nil {
		return err
	}
	unhealthy := make(map[string]bool)
	for key, a := range m.allocations {
		var allocationErr error
		if !live[a.PodUID] || !a.Prepared || a.CleanupPending {
			allocationErr = m.release(ctx, key)
		} else if allocationErr = m.check(ctx, a); allocationErr == nil {
			allocationErr = m.publish(a)
		}
		if allocationErr != nil {
			klog.ErrorS(allocationErr, "Failed to recover MPS allocation", "namespace", key)
			for _, gpu := range a.GPUs {
				unhealthy[gpu] = true
			}
		}
	}
	if err := m.configureComputePolicy(ctx); err != nil {
		return err
	}
	m.unhealthyGPUs.Store(&unhealthy)
	return nil
}

func (m *mpsV3Manager) wait(ctx context.Context, check func() error) error {
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		err := check()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return err
		case <-tick.C:
		}
	}
}
func (m *mpsV3Manager) serverReady(ctx context.Context, server string) error {
	return m.wait(ctx, func() error {
		status, err := m.run(ctx, "server", "get", server, "status")
		if err != nil {
			return err
		}
		if status != "Ready" {
			return fmt.Errorf("MPS server %s status %q", server, status)
		}
		return nil
	})
}

func (m *mpsV3Manager) createServer(ctx context.Context, a mpsV3Allocation) error {
	if _, err := m.run(ctx, "server", "create", a.Server, "--uid=0", "--locality-domains=false", "--allowed-devices="+strings.Join(a.GPUs, ",")); err != nil {
		return err
	}
	return m.serverReady(ctx, a.Server)
}
func (m *mpsV3Manager) checkServer(ctx context.Context, a mpsV3Allocation) error {
	status, err := m.run(ctx, "server", "get", a.Server, "status")
	if err != nil {
		return err
	}
	if status != "Ready" {
		return fmt.Errorf("MPS server %s is %s", a.Server, status)
	}
	allowed, err := m.run(ctx, "server", "get", a.Server, "allowed-devices")
	if err != nil {
		return err
	}
	ids := strings.Split(allowed, ",")
	for i := range ids {
		ids[i] = strings.TrimSpace(ids[i])
	}
	slices.Sort(ids)
	if !slices.Equal(ids, a.GPUs) {
		return fmt.Errorf("MPS server GPU set changed")
	}
	return nil
}

func (m *mpsV3Manager) check(ctx context.Context, a mpsV3Allocation) error {
	if err := m.checkServer(ctx, a); err != nil {
		return err
	}
	out, err := m.run(ctx, "namespace", "get", a.Namespace, a.Server, "active-thread-percentage")
	if err != nil {
		return err
	}
	want := a.Percent
	if a.SMCount > 0 || a.ComputeMode == nvidia.MPSV3ServerTimeslice {
		want = 100
	}
	p, err := strconv.ParseFloat(out, 64)
	if err != nil || p != float64(want) {
		return fmt.Errorf("MPS namespace %s has unexpected compute limit %q", a.Namespace, out)
	}
	if a.ComputeMode == nvidia.MPSV3ServerTimeslice {
		value, err := m.run(ctx, "server", "get", a.Server, "timeslice-pct")
		if err != nil {
			return err
		}
		if value != strconv.FormatInt(a.Percent, 10) {
			return fmt.Errorf("MPS server %s has unexpected timeslice percentage %q", a.Server, value)
		}
	}
	if err := m.checkPartitions(ctx, a); err != nil {
		return err
	}
	info, err := os.Stat(filepath.Join(m.root, "pipe", a.Server, a.Namespace, "control"))
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("MPS namespace socket missing")
	}
	return nil
}
func sameMPSRequest(a, b mpsV3Allocation) bool {
	a.Prepared = false
	b.Prepared = false
	a.CleanupPending = false
	b.CleanupPending = false
	return reflect.DeepEqual(a, b)
}

type mpsV3AllocationConflict struct {
	error
	allocations []mpsV3Allocation
}

type mpsV3PartitionCreateError struct {
	gpu string
	err error
}

func (e *mpsV3PartitionCreateError) Error() string { return e.err.Error() }
func (e *mpsV3PartitionCreateError) Unwrap() error { return e.err }

func (m *mpsV3Manager) ensure(ctx context.Context, a mpsV3Allocation) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, gpu := range a.GPUs {
		if !m.gpuHealthy(gpu) {
			return false, fmt.Errorf("MPS v3 is unhealthy on %s", gpu)
		}
	}
	if a.ComputeMode != m.policy.ComputeMode {
		return false, fmt.Errorf("Pod MPS mode %q does not match node mode %q", a.ComputeMode, m.policy.ComputeMode)
	}
	if old, ok := m.allocations[a.Namespace]; ok {
		if !sameMPSRequest(old, a) {
			return false, fmt.Errorf("MPS allocation identity reused with different limits")
		}
		if !old.Prepared || old.CleanupPending {
			return false, fmt.Errorf("previous MPS allocation is incomplete; waiting for cleanup")
		}
		if err := m.check(ctx, old); err != nil {
			return false, err
		}
		return false, m.publish(old)
	}
	shared := false
	var conflict mpsV3AllocationConflict
	for _, other := range m.allocations {
		if other.Server == a.Server && other.Prepared && a.ComputeMode == nvidia.MPSV3NamespaceCap {
			shared = true
		}
		for _, gpu := range a.GPUs {
			if !slices.Contains(other.GPUs, gpu) {
				continue
			}
			if other.CleanupPending {
				return false, fmt.Errorf("MPS v3 cleanup is pending on %s", gpu)
			}
			switch {
			case a.ComputeMode != other.ComputeMode || (a.SMCount > 0) != (other.SMCount > 0):
				conflict.error = fmt.Errorf("cannot mix static SM and percentage sharing on GPU %s", gpu)
				conflict.allocations = append(conflict.allocations, other)
			case !slices.Equal(a.GPUs, other.GPUs):
				conflict.error = fmt.Errorf("GPU %s already belongs to another GPU set", gpu)
				conflict.allocations = append(conflict.allocations, other)
			}
			break
		}
	}
	if conflict.error != nil {
		return false, &conflict
	}
	if len(filepath.Join(m.root, "pipe", a.Server, a.Namespace, "control")) >= 104 {
		return false, fmt.Errorf("MPS namespace socket path too long; shorten HAMI_MPS_V3_ROOT")
	}
	if a.SMCount > 0 {
		for _, gpu := range a.GPUs {
			g := m.geometry[gpu]
			if err := a.SMPolicy.Validate(g, a.SMCount); err != nil {
				return false, err
			}
			charge, err := g.Percent(a.SMCount)
			if err != nil {
				return false, err
			}
			if charge != a.Percent {
				return false, fmt.Errorf("SM allocation has incorrect scheduler compute charge")
			}
		}
	}
	servers, err := m.serverNames(ctx)
	if err != nil {
		return false, err
	}
	exists := slices.Contains(servers, a.Server)
	if exists != shared {
		return false, fmt.Errorf("MPS server %s presence does not match recorded ownership", a.Server)
	}
	if shared {
		if err := m.checkServer(ctx, a); err != nil {
			return false, err
		}
		names, err := m.namespaceNames(ctx, a.Server)
		if err != nil {
			return false, err
		}
		if slices.Contains(names, a.Namespace) {
			return false, fmt.Errorf("unowned MPS namespace %s already exists", a.Namespace)
		}
		if a.SMCount > 0 {
			for _, gpu := range a.GPUs {
				part, err := m.partition(ctx, a, gpu)
				if err != nil {
					return false, err
				}
				if part.Status != "" {
					return false, fmt.Errorf("unowned MPS partition %s already exists on %s", m.partitionName(a, gpu), gpu)
				}
			}
		}
	}
	if !exists {
		if err := m.ensureComputePolicy(ctx, servers); err != nil {
			return false, err
		}
	}
	// Persist intent before creating allocation resources. Rollback derives all resource
	// names from this record, including partitions created just before a crash.
	m.generation++
	m.allocations[a.Namespace] = a
	if err := m.save(); err != nil {
		delete(m.allocations, a.Namespace)
		return false, err
	}
	if !exists {
		if err := m.createServer(ctx, a); err != nil {
			return true, err
		}
	}
	if a.SMCount > 0 {
		if err := m.checkGeometry(ctx, a); err != nil {
			return true, err
		}
	}
	if a.ComputeMode == nvidia.MPSV3ServerTimeslice {
		if _, err = m.run(ctx, "server", "set", a.Server, "--timeslice-pct="+strconv.FormatInt(a.Percent, 10)); err != nil {
			return true, err
		}
	}
	if _, err = m.run(ctx, "namespace", "create", a.Namespace, "--server="+a.Server); err != nil {
		return true, err
	}
	percent := a.Percent
	if a.SMCount > 0 || a.ComputeMode == nvidia.MPSV3ServerTimeslice {
		percent = 100
	}
	if _, err = m.run(ctx, "namespace", "set", a.Namespace, "--server="+a.Server, "--active-thread-percentage="+strconv.FormatInt(percent, 10)); err != nil {
		return true, err
	}
	if a.SMCount > 0 {
		for _, gpu := range a.GPUs {
			chunks, remainder, _ := m.geometry[gpu].Partition(a.SMCount)
			args := []string{"sm-partition", "create", m.partitionName(a, gpu), "--server=" + a.Server,
				"--device=" + gpu, "--chunks=" + strconv.FormatInt(chunks, 10),
				"--include-remainder=" + strconv.FormatBool(remainder), "--shareable=" + strconv.FormatBool(a.SMPolicy.Shareable)}
			if a.SMPolicy.MaxChunks != "" {
				args = append(args, "--max-chunks="+a.SMPolicy.MaxChunks)
			}
			if _, err = m.run(ctx, args...); err != nil {
				if ctx.Err() == nil && strings.Contains(strings.ToLower(err.Error()), "not enough free chunks") {
					return true, &mpsV3PartitionCreateError{gpu: gpu, err: err}
				}
				return true, err
			}
			if _, err = m.run(ctx, "namespace", "set", a.Namespace, "--server="+a.Server, "--device="+gpu, "--sm-partition="+m.partitionName(a, gpu)); err != nil {
				return true, err
			}
		}
	}
	if err = m.wait(ctx, func() error { return m.check(ctx, a) }); err != nil {
		return true, err
	}
	a.Prepared = true
	m.allocations[a.Namespace] = a
	if err = m.publish(a); err != nil {
		return true, err
	}
	if err = m.save(); err != nil {
		return true, err
	}
	return true, nil
}
func (m *mpsV3Manager) configureComputePolicy(ctx context.Context) error {
	names, err := m.serverNames(ctx)
	if err != nil {
		return err
	}
	return m.ensureComputePolicy(ctx, names)
}

func (m *mpsV3Manager) ensureComputePolicy(ctx context.Context, servers []string) error {
	err := m.checkComputePolicy(ctx)
	if len(servers) == 0 && errors.Is(err, errMPSPolicyMismatch) {
		yield, err := m.run(ctx, "compute-policy", "get", "timeslice-yield-level")
		if err != nil {
			return err
		}
		switch yield {
		case "unset":
		case "1", "2":
			if m.policy.TimesliceYieldLevel == nil {
				return fmt.Errorf("MPS yield level is %s; drain the node and restart the external daemon to restore the default", yield)
			}
		default:
			return fmt.Errorf("unexpected r620 compute policy yield level %q", yield)
		}
		args := []string{"compute-policy", "set", "--timeslice=" + m.desiredTimeslice()}
		if m.policy.TimesliceYieldLevel != nil {
			args = append(args, "--timeslice-yield-level="+strconv.Itoa(*m.policy.TimesliceYieldLevel))
		}
		if _, err := m.run(ctx, args...); err != nil {
			return err
		}
		return m.checkComputePolicy(ctx)
	}
	return err
}

func (m *mpsV3Manager) desiredTimeslice() string {
	if m.policy.ComputeMode == nvidia.MPSV3ServerTimeslice {
		return m.policy.Timeslice
	}
	return "default"
}

var errMPSPolicyMismatch = errors.New("MPS compute policy mismatch")

func (m *mpsV3Manager) checkComputePolicy(ctx context.Context) error {
	timeslice, err := m.run(ctx, "compute-policy", "get", "timeslice")
	if err != nil {
		return fmt.Errorf("query MPS timeslice: %w", err)
	}
	switch timeslice {
	case "default", "short", "medium", "long":
	default:
		return fmt.Errorf("unexpected r620 compute policy timeslice %q", timeslice)
	}
	wantTimeslice := m.desiredTimeslice()
	if timeslice != wantTimeslice {
		return fmt.Errorf("%w: timeslice is %q, expected %q; drain and restart the daemon", errMPSPolicyMismatch, timeslice, wantTimeslice)
	}
	yield, err := m.run(ctx, "compute-policy", "get", "timeslice-yield-level")
	if err != nil {
		return fmt.Errorf("query MPS yield level: %w", err)
	}
	switch yield {
	case "unset", "1", "2":
	default:
		return fmt.Errorf("unexpected r620 compute policy yield level %q", yield)
	}
	wantYield := "unset"
	if m.policy.TimesliceYieldLevel != nil {
		wantYield = strconv.Itoa(*m.policy.TimesliceYieldLevel)
	}
	if yield != wantYield {
		return fmt.Errorf("%w: timeslice yield level is %q, expected %q; drain and restart the daemon", errMPSPolicyMismatch, yield, wantYield)
	}
	return nil
}

func mpsV3CSV(out string) ([][]string, error) {
	reader := csv.NewReader(strings.NewReader(out))
	reader.FieldsPerRecord = -1
	return reader.ReadAll()
}

func validMPSV3Name(name string) bool {
	return name != "" && len(name) <= 64 && strings.IndexFunc(name, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_')
	}) == -1
}

func (m *mpsV3Manager) serverNames(ctx context.Context) ([]string, error) {
	out, err := m.run(ctx, "server", "list", "--format=csv,noheader")
	if err != nil {
		return nil, err
	}
	rows, err := mpsV3CSV(out)
	if err != nil {
		return nil, fmt.Errorf("read r620 server inventory: %w", err)
	}
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		// r620 emits the GPU and context ID lists as comma-separated
		// fields, so a multi-GPU row can have extra CSV fields.
		if len(row) < 8 || !validMPSV3Name(row[0]) || slices.Contains(names, row[0]) || !filepath.IsAbs(row[4]) {
			return nil, fmt.Errorf("unexpected r620 server inventory row %q", row)
		}
		if _, err := strconv.ParseUint(row[1], 10, 32); err != nil {
			return nil, fmt.Errorf("unexpected r620 server UID %q", row[1])
		}
		fields := strings.Split(strings.Join(row[5:len(row)-1], ","), ",")
		gpuCount := 0
		for gpuCount < len(fields) && validMPSGPU(fields[gpuCount]) {
			gpuCount++
		}
		if gpuCount == 0 || gpuCount == len(fields) {
			return nil, fmt.Errorf("unexpected r620 server device/context fields %q", fields)
		}
		for _, id := range fields[gpuCount:] {
			if id == "-" || id == "x" {
				continue
			}
			if _, err := strconv.ParseUint(id, 10, 64); err != nil {
				return nil, fmt.Errorf("unexpected r620 server context ID %q", id)
			}
		}
		weight := row[len(row)-1]
		if weight != "unset" {
			value, err := strconv.ParseUint(weight, 10, 8)
			if err != nil || value > 100 {
				return nil, fmt.Errorf("unexpected r620 server timeslice %q", weight)
			}
		}
		names = append(names, row[0])
	}
	return names, nil
}

func (m *mpsV3Manager) serverExists(ctx context.Context, name string) (bool, error) {
	names, err := m.serverNames(ctx)
	return slices.Contains(names, name), err
}

func (m *mpsV3Manager) namespaceNames(ctx context.Context, server string) ([]string, error) {
	out, err := m.run(ctx, "namespace", "list", "--server="+server, "--format=csv,noheader")
	if err != nil {
		return nil, err
	}
	rows, err := mpsV3CSV(out)
	if err != nil {
		return nil, fmt.Errorf("read r620 namespace inventory: %w", err)
	}
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		// r620 emits a row per GPU assignment, so names may repeat.
		if len(row) != 11 || !validMPSV3Name(row[0]) || row[1] != server || !filepath.IsAbs(row[8]) {
			return nil, fmt.Errorf("unexpected r620 namespace inventory row %q", row)
		}
		if !(row[9] == "-" && row[10] == "-") && !(validMPSGPU(row[9]) && validMPSV3Name(row[10])) {
			return nil, fmt.Errorf("unexpected r620 namespace assignment in inventory row %q", row)
		}
		names = append(names, row[0])
	}
	return names, nil
}

type mpsV3Partition struct {
	Status    string
	ID        string
	SMs       int64
	Chunks    int64
	Remainder bool
	Shareable bool
	MaxChunks string
}

func (m *mpsV3Manager) partitionName(a mpsV3Allocation, gpu string) string {
	return mpsV3Name("sm", a.Namespace+"/"+gpu)
}

func (m *mpsV3Manager) partition(ctx context.Context, a mpsV3Allocation, gpu string) (mpsV3Partition, error) {
	out, err := m.run(ctx, "sm-partition", "list", "--server="+a.Server, "--device="+gpu, "--format=csv,noheader", "--all")
	if err != nil {
		return mpsV3Partition{}, err
	}
	rows, err := mpsV3CSV(out)
	if err != nil {
		return mpsV3Partition{}, fmt.Errorf("read r620 SM partition inventory: %w", err)
	}
	var found mpsV3Partition
	for _, row := range rows {
		// 620.70.06 includes CONTRACT TIMEOUT immediately before STATUS.
		if len(row) != 11 || row[0] != a.Server || row[1] != gpu {
			return mpsV3Partition{}, fmt.Errorf("unexpected r620 SM partition inventory row %q", row)
		}
		if row[2] == "-" && row[9] == "unallocated" {
			continue
		}
		if !validMPSV3Name(row[2]) || (row[9] != "configured" && row[9] != "created") {
			return mpsV3Partition{}, fmt.Errorf("unexpected r620 SM partition name or status: %q", row)
		}
		if row[2] != m.partitionName(a, gpu) {
			continue
		}
		if found.Status != "" {
			return mpsV3Partition{}, fmt.Errorf("duplicate r620 SM partition %s", row[2])
		}
		chunks, chunkErr := strconv.ParseInt(row[3], 10, 64)
		remainder, remainderErr := strconv.ParseBool(row[5])
		shareable, shareableErr := strconv.ParseBool(row[6])
		if chunkErr != nil || chunks <= 0 || remainderErr != nil || shareableErr != nil {
			return mpsV3Partition{}, fmt.Errorf("invalid r620 SM partition configuration: %q", row)
		}
		maxChunks := row[7]
		if maxChunks == "-" || maxChunks == "0" {
			maxChunks = ""
		} else if maxChunks != "unlimited" {
			if value, err := strconv.ParseUint(maxChunks, 10, 32); err != nil || value == 0 {
				return mpsV3Partition{}, fmt.Errorf("invalid r620 SM partition max chunks %q", maxChunks)
			}
		}
		found = mpsV3Partition{Status: row[9], ID: row[10], Chunks: chunks, Remainder: remainder, Shareable: shareable, MaxChunks: maxChunks}
		if found.Status == "created" {
			sms, err := strconv.ParseInt(row[4], 10, 64)
			if err != nil || sms <= 0 || found.ID == "" || found.ID == "-" {
				return mpsV3Partition{}, fmt.Errorf("invalid r620 live SM partition: %q", row)
			}
			found.SMs = sms
		}
	}
	return found, nil
}

// The device inventory reports physical SMs and static partition chunks.
func (m *mpsV3Manager) checkGeometry(ctx context.Context, a mpsV3Allocation) error {
	out, err := m.run(ctx, "device", "list", "--server="+a.Server, "--format=csv,noheader")
	if err != nil {
		return err
	}
	rows, err := mpsV3CSV(out)
	if err != nil {
		return err
	}
	seen := make(map[string]bool, len(a.GPUs))
	for _, row := range rows {
		if len(row) != 8 || row[1] != a.Server || !slices.Contains(a.GPUs, row[3]) || seen[row[3]] {
			return fmt.Errorf("unexpected r620 device inventory row %q", row)
		}
		geometry := m.geometry[row[3]]
		if geometry.Chunk <= 0 || row[5] != strconv.FormatInt(geometry.SMs, 10) || row[6] != strconv.FormatInt(geometry.SMs/geometry.Chunk, 10) {
			return fmt.Errorf("MPS driver SM geometry differs from scheduler geometry on %s: %s SMs, %s chunks", row[3], row[5], row[6])
		}
		seen[row[3]] = true
	}
	if len(seen) != len(a.GPUs) {
		return fmt.Errorf("incomplete MPS device inventory for %s", a.Server)
	}
	return nil
}

func (m *mpsV3Manager) checkPartitions(ctx context.Context, a mpsV3Allocation) error {
	out, err := m.run(ctx, "namespace", "get", a.Namespace, a.Server, "sm-partitions")
	if err != nil {
		return err
	}
	expected := make(map[string]string, len(a.GPUs))
	if a.SMCount > 0 {
		for _, gpu := range a.GPUs {
			expected[gpu] = m.partitionName(a, gpu)
		}
	}
	if out != "" {
		for line := range strings.SplitSeq(out, "\n") {
			gpu, partition, ok := strings.Cut(strings.TrimSpace(line), ":")
			if !ok || expected[gpu] == "" || expected[gpu] != partition {
				return fmt.Errorf("unexpected MPS namespace partition assignment %q", line)
			}
			delete(expected, gpu)
		}
	}
	if len(expected) != 0 {
		return fmt.Errorf("MPS namespace %s is missing SM partition assignments", a.Namespace)
	}
	if a.SMCount == 0 {
		return nil
	}
	for _, gpu := range a.GPUs {
		chunks, remainder, err := m.geometry[gpu].Partition(a.SMCount)
		if err != nil {
			return err
		}
		part, err := m.partition(ctx, a, gpu)
		if err != nil {
			return err
		}
		if part.Status != "created" || part.Chunks != chunks || part.Remainder != remainder ||
			part.Shareable != a.SMPolicy.Shareable || part.MaxChunks != a.SMPolicy.MaxChunks ||
			(!a.SMPolicy.Elastic() && part.SMs != a.SMCount) {
			return fmt.Errorf("MPS SM partition configuration changed on %s", gpu)
		}
	}
	return nil
}

func (m *mpsV3Manager) release(ctx context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.allocations[key]
	if !ok {
		return nil
	}
	m.generation++
	if !a.CleanupPending {
		pending := a
		pending.CleanupPending = true
		m.allocations[key] = pending
		if err := m.save(); err != nil {
			m.allocations[key] = a
			return err
		}
		a = pending
	}
	exists, err := m.serverExists(ctx, a.Server)
	if err != nil {
		return err
	}
	var names []string
	if exists {
		// Namespace deletion is non-forced. The daemon protects live clients,
		// and removing the namespace releases its partition references.
		names, err = m.namespaceNames(ctx, a.Server)
		if err != nil {
			return err
		}
		if slices.Contains(names, a.Namespace) {
			if _, err = m.run(ctx, "namespace", "delete", a.Namespace, "--server="+a.Server); err != nil {
				return err
			}
		}
	}
	if a.Prepared {
		a.Prepared = false
		m.allocations[key] = a
		if err := m.save(); err != nil {
			a.Prepared = true
			m.allocations[key] = a
			return err
		}
	}
	if exists {
		if a.SMCount > 0 {
			for _, gpu := range a.GPUs {
				part, err := m.partition(ctx, a, gpu)
				if err != nil {
					return err
				}
				if part.Status != "" {
					if _, err = m.run(ctx, "sm-partition", "delete", m.partitionName(a, gpu), "--server="+a.Server, "--device="+gpu); err != nil {
						return err
					}
				}
			}
		}
		last := true
		for key, other := range m.allocations {
			if key != a.Namespace && other.Server == a.Server {
				last = false
			}
		}
		if last {
			for _, name := range names {
				if name != "default" && name != a.Namespace {
					return fmt.Errorf("unowned MPS namespace %s on server %s", name, a.Server)
				}
			}
			if _, err = m.run(ctx, "server", "delete", a.Server); err != nil {
				return err
			}
		}
	}
	if err = m.removeCDI(a); err != nil {
		return err
	}
	delete(m.allocations, key)
	if err = m.save(); err != nil {
		m.allocations[key] = a
	}
	return err
}
func (m *mpsV3Manager) cdiPath(key string) string {
	return filepath.Join(m.cdiRoot, "hami-mps-v3-"+key+".json")
}
func (m *mpsV3Manager) removeCDI(a mpsV3Allocation) error {
	data, err := os.ReadFile(m.cdiPath(a.Namespace))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var spec cdspec.Spec
	if json.Unmarshal(data, &spec) != nil || spec.Kind != "hami.io/mps-v3" || len(spec.Devices) != 1 || spec.Devices[0].Name != a.Namespace {
		return fmt.Errorf("refusing to remove unowned MPS CDI file %s", a.Namespace)
	}
	return os.Remove(m.cdiPath(a.Namespace))
}
func (m *mpsV3Manager) allocationEnvs(a mpsV3Allocation) map[string]string {
	env := map[string]string{"NVIDIA_GPU_MEMORY_REQUEST": strconv.FormatInt(a.Memory, 10), "NVIDIA_GPU_MEMORY_LIMIT": strconv.FormatInt(a.Memory, 10), "CUDA_MPS_PIPE_DIRECTORY": mpsV3ContainerPipe}
	return env
}
func (m *mpsV3Manager) cdiSpec(a mpsV3Allocation) ([]byte, error) {
	env := m.allocationEnvs(a)
	var edits []string
	for key, val := range env {
		edits = append(edits, key+"="+val)
	}
	slices.Sort(edits)
	spec := cdspec.Spec{
		Version: "0.6.0", Kind: "hami.io/mps-v3",
		Devices: []cdspec.Device{{Name: a.Namespace, ContainerEdits: cdspec.ContainerEdits{
			Env: edits,
			Mounts: []*cdspec.Mount{{
				HostPath: filepath.Join(m.root, "pipe", a.Server, a.Namespace), ContainerPath: mpsV3ContainerPipe,
				Options: []string{"bind", "ro"},
			}},
		}}},
	}
	return json.Marshal(spec)
}

func (m *mpsV3Manager) publish(a mpsV3Allocation) error {
	data, err := m.cdiSpec(a)
	if err != nil {
		return err
	}
	if old, err := os.ReadFile(m.cdiPath(a.Namespace)); err == nil {
		if string(old) == string(data) {
			return nil
		}
		return fmt.Errorf("refusing to replace mismatched MPS CDI allocation %s", a.Namespace)
	} else if !os.IsNotExist(err) {
		return err
	}
	return atomicMPSFile(m.cdiPath(a.Namespace), data, 0644)
}
func (m *mpsV3Manager) checkPublishedAllocation(ctx context.Context, a mpsV3Allocation) error {
	if err := m.check(ctx, a); err != nil {
		return err
	}
	expected, err := m.cdiSpec(a)
	if err != nil {
		return err
	}
	actual, err := os.ReadFile(m.cdiPath(a.Namespace))
	if err != nil {
		return err
	}
	if string(actual) != string(expected) {
		return fmt.Errorf("MPS CDI allocation %s differs from persisted state", a.Namespace)
	}
	return nil
}

func (m *mpsV3Manager) deviceInfo(gpu string) map[string]any {
	info := map[string]any{nvidia.MPSV3GeometryKey: m.geometry[gpu], nvidia.MPSV3ComputeModeKey: m.policy.ComputeMode}
	snapshot := m.deviceAllocations.Load()
	if snapshot == nil {
		return info
	}
	for _, a := range *snapshot {
		if slices.Contains(a.GPUs, gpu) {
			info[nvidia.MPSV3GPUSetKey] = slices.Clone(a.GPUs)
			break
		}
	}
	return info
}
func validMPSGPU(id string) bool {
	return strings.HasPrefix(id, "GPU-") && !strings.ContainsAny(id, "/, \t\n\r")
}

func mpsV3AllocationFor(pod *corev1.Pod, ctr *corev1.Container, devs device.ContainerDevices) (mpsV3Allocation, error) {
	a := mpsV3Allocation{}
	if pod == nil || pod.UID == "" || ctr == nil || ctr.Name == "" || len(devs) == 0 {
		return a, fmt.Errorf("MPS allocation requires Pod UID, container and devices")
	}
	a.PodUID = string(pod.UID)
	a.Container = ctr.Name
	a.Memory = devs[0].Usedmem
	var err error
	a.ComputeMode, a.SMCount, a.SMPolicy, err = nvidia.MPSV3Request(pod.Annotations)
	a.Version = mpsV3StateVersion
	if err != nil {
		return a, err
	}
	a.Percent = devs[0].Usedcores
	if a.Percent == 0 {
		a.Percent = 100
	}
	if a.Memory <= 0 || a.Percent < 1 || a.Percent > 100 {
		return a, fmt.Errorf("invalid MPS memory or compute limit")
	}
	for _, d := range devs {
		p := d.Usedcores
		if p == 0 {
			p = 100
		}
		if d.Usedmem != a.Memory || p != a.Percent {
			return a, fmt.Errorf("mps-v3 requires equal memory and compute limits on every GPU")
		}
		if !validMPSGPU(d.UUID) || slices.Contains(a.GPUs, d.UUID) {
			return a, fmt.Errorf("invalid or duplicate physical GPU %q", d.UUID)
		}
		a.GPUs = append(a.GPUs, d.UUID)
	}
	slices.Sort(a.GPUs)
	a.Server = a.serverName()
	a.Namespace = mpsV3Name("ns", a.PodUID+"/"+a.Container)
	// Also validate Pods that bypassed admission or did not explicitly opt in to MPS.
	return a, nvidia.ValidateMPSV3Environment(ctr)
}

// ensureMPSV3Allocation runs under applyMutex, which also serializes background cleanup.
func (plugin *NvidiaDevicePlugin) ensureMPSV3Allocation(ctx context.Context, a mpsV3Allocation) (bool, error) {
	m := plugin.mpsV3
	if err := plugin.refreshMPSV3ForAllocation(ctx, a); err != nil {
		return false, err
	}
	created, err := m.ensure(ctx, a)
	if partitionErr, ok := errors.AsType[*mpsV3PartitionCreateError](err); ok {
		return plugin.retryMPSV3AfterPartitionFailure(ctx, a, partitionErr)
	}
	var conflict *mpsV3AllocationConflict
	if !errors.As(err, &conflict) {
		return created, err
	}

	pods, listErr := plugin.listLiveNodePodSnapshot()
	if listErr != nil {
		return false, fmt.Errorf("%w: cannot confirm conflicting Pods: %w", err, listErr)
	}
	live := liveMPSV3PodUIDs(pods)
	for _, old := range conflict.allocations {
		if old.PodUID == a.PodUID || live[old.PodUID] {
			return false, err
		}
	}

	cleanupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, old := range conflict.allocations {
		if releaseErr := m.release(cleanupCtx, old.Namespace); releaseErr != nil {
			return false, fmt.Errorf("%w: release stale MPS namespace %s: %w", err, old.Namespace, releaseErr)
		}
	}
	return m.ensure(ctx, a)
}

// refreshMPSV3ForAllocation retries confirmed-absent pending cleanup before
// rechecking health. The caller holds applyMutex throughout.
func (plugin *NvidiaDevicePlugin) refreshMPSV3ForAllocation(ctx context.Context, a mpsV3Allocation) error {
	m := plugin.mpsV3
	if a.SMCount == 0 || !m.healthy.Load() {
		return nil
	}
	unhealthy := false
	for _, gpu := range a.GPUs {
		if m.incompatibleGPUs[gpu] {
			return nil
		}
		unhealthy = unhealthy || !m.gpuHealthy(gpu)
	}
	m.mu.Lock()
	var pending []mpsV3Allocation
	for _, old := range m.allocations {
		if old.PodUID == a.PodUID || !old.CleanupPending || old.SMCount == 0 {
			continue
		}
		for _, gpu := range a.GPUs {
			if slices.Contains(old.GPUs, gpu) {
				pending = append(pending, old)
				break
			}
		}
	}
	m.mu.Unlock()
	if !unhealthy && len(pending) == 0 {
		return nil
	}
	if len(pending) > 0 {
		if plugin.listLiveNodePodsContext == nil {
			return fmt.Errorf("request-scoped Pod confirmation is not configured")
		}
		pods, err := plugin.listLiveNodePodsContext(ctx)
		if err != nil {
			return fmt.Errorf("cannot confirm pending MPS Pods: %w", err)
		}
		present := make(map[string]bool, len(pods))
		for _, pod := range pods {
			if pod != nil {
				present[string(pod.UID)] = true
			}
		}
		cleanupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		var releaseErr error
		for _, old := range pending {
			if !present[old.PodUID] {
				if err := m.release(cleanupCtx, old.Namespace); err != nil {
					releaseErr = errors.Join(releaseErr, fmt.Errorf("release pending MPS namespace %s: %w", old.Namespace, err))
				}
			}
		}
		if releaseErr != nil {
			return releaseErr
		}
		for _, gpu := range a.GPUs {
			unhealthy = unhealthy || !m.gpuHealthy(gpu)
		}
	}
	if !unhealthy {
		return nil
	}
	m.mu.Lock()
	snapshot := maps.Clone(m.allocations)
	generation := m.generation
	m.mu.Unlock()
	healthCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return plugin.refreshMPSV3Health(healthCtx, snapshot, generation, a.GPUs)
}

// retryMPSV3AfterPartitionFailure runs under applyMutex, as does allocation
// and reconciler cleanup. Only confirmed absent Pods may be reclaimed.
func (plugin *NvidiaDevicePlugin) retryMPSV3AfterPartitionFailure(ctx context.Context, a mpsV3Allocation, partitionErr *mpsV3PartitionCreateError) (bool, error) {
	m := plugin.mpsV3
	m.mu.Lock()
	var candidates []mpsV3Allocation
	for _, old := range m.allocations {
		if old.PodUID != a.PodUID && (old.Prepared || old.CleanupPending) && old.SMCount > 0 && slices.Contains(old.GPUs, partitionErr.gpu) {
			candidates = append(candidates, old)
		}
	}
	m.mu.Unlock()
	if len(candidates) == 0 {
		return true, partitionErr
	}
	if plugin.listLiveNodePodsContext == nil {
		return true, fmt.Errorf("%w: request-scoped Pod confirmation is not configured", partitionErr)
	}
	pods, err := plugin.listLiveNodePodsContext(ctx)
	if err != nil {
		return true, fmt.Errorf("%w: cannot confirm stale Pods: %w", partitionErr, err)
	}
	present := make(map[string]bool, len(pods))
	for _, pod := range pods {
		if pod != nil {
			present[string(pod.UID)] = true
		}
	}
	var stale []mpsV3Allocation
	for _, old := range candidates {
		if !present[old.PodUID] {
			stale = append(stale, old)
		}
	}
	if len(stale) == 0 {
		return true, partitionErr
	}
	cleanupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// The failed attempt persisted its own intent and may have created resources.
	if err := m.release(cleanupCtx, a.Namespace); err != nil {
		return true, fmt.Errorf("%w: release failed allocation: %w", partitionErr, err)
	}
	var releaseErr error
	for _, old := range stale {
		if err := m.release(cleanupCtx, old.Namespace); err != nil {
			releaseErr = errors.Join(releaseErr, fmt.Errorf("release stale MPS namespace %s: %w", old.Namespace, err))
		}
	}
	if releaseErr != nil {
		return false, errors.Join(partitionErr, releaseErr)
	}
	if err := plugin.refreshMPSV3ForAllocation(ctx, a); err != nil {
		return false, err
	}
	return m.ensure(ctx, a)
}

func (plugin *NvidiaDevicePlugin) allocateMPSV3(ctx context.Context, pod *corev1.Pod, ctr *corev1.Container, devs device.ContainerDevices, response *kubeletdevicepluginv1beta1.ContainerAllocateResponse) (string, bool, error) {
	if plugin.mpsV3 == nil {
		return "", false, fmt.Errorf("MPS v3 manager is not initialized")
	}
	a, err := mpsV3AllocationFor(pod, ctr, devs)
	if err != nil {
		return "", false, err
	}
	for _, d := range devs {
		total, ok := plugin.registeredMemoryMB(d.UUID)
		if !ok || d.Usedmem > total {
			return "", false, fmt.Errorf("MPS allocation exceeds physical GPU memory")
		}
	}
	created, err := plugin.ensureMPSV3Allocation(ctx, a)
	if err != nil {
		return a.Namespace, created, err
	}
	plugin.mpsV3.mu.Lock()
	a = plugin.mpsV3.allocations[a.Namespace]
	plugin.mpsV3.mu.Unlock()
	for key, value := range plugin.mpsV3.allocationEnvs(a) {
		response.Envs[key] = value
	}
	cdiID := "hami.io/mps-v3=" + a.Namespace
	if plugin.deviceListStrategies.Includes(spec.DeviceListStrategyCDICRI) {
		response.CdiDevices = append(response.CdiDevices, &kubeletdevicepluginv1beta1.CDIDevice{Name: cdiID})
	}
	if plugin.deviceListStrategies.Includes(spec.DeviceListStrategyCDIAnnotations) {
		annos, err := plugin.getCDIDeviceAnnotations("mps-v3", cdiID)
		if err != nil {
			return a.Namespace, created, err
		}
		if response.Annotations == nil {
			response.Annotations = make(map[string]string)
		}
		for k, v := range annos {
			response.Annotations[k] = v
		}
	}
	return a.Namespace, created, nil
}

func (plugin *NvidiaDevicePlugin) startMPSV3() error {
	if os.Getenv("HAMI_MPS_V3_ENABLED") != "true" {
		return fmt.Errorf("mps-v3 requires devicePlugin.mpsV3.enabled and its host mounts")
	}
	if !plugin.deviceListStrategies.AnyCDIEnabled() || !plugin.deviceListStrategies.AllCDIEnabled() {
		return fmt.Errorf("mps-v3 requires exclusively CDI device-list strategies")
	}
	if plugin.schedulerConfig.DeviceMemoryScaling == nil || *plugin.schedulerConfig.DeviceMemoryScaling != 1 || plugin.schedulerConfig.DeviceCoreScaling == nil || *plugin.schedulerConfig.DeviceCoreScaling != 1 {
		return fmt.Errorf("mps-v3 requires memory and core scaling of 1")
	}
	if plugin.config.Flags.Plugin.DeviceIDStrategy == nil || *plugin.config.Flags.Plugin.DeviceIDStrategy != spec.DeviceIDStrategyUUID {
		return fmt.Errorf("mps-v3 requires UUID device ID strategy")
	}
	if plugin.listLiveNodePods == nil {
		return fmt.Errorf("mps-v3 requires authoritative node Pod listing")
	}
	checker, ok := plugin.cdiHandler.(interface{ ValidateMemoryLimitsHooks([]string) error })
	if !ok {
		return fmt.Errorf("CDI handler cannot validate CUDA memory hooks")
	}
	ids := plugin.uniqueDeviceIDsFromAnnotatedDeviceIDs(plugin.rm.Devices().GetIDs())
	if err := checker.ValidateMemoryLimitsHooks(ids); err != nil {
		return err
	}
	driver, ret := plugin.migMgr.nvmllib.SystemGetDriverVersion()
	if ret != nvml.SUCCESS {
		return fmt.Errorf("query NVIDIA driver version: %s", nvml.ErrorString(ret))
	}
	major, _, _ := strings.Cut(driver, ".")
	version, err := strconv.Atoi(major)
	if err != nil || version != 620 {
		return fmt.Errorf("mps-v3 requires NVIDIA driver branch r620, got %q", driver)
	}
	var config nvidia.MPSV3NodeConfig
	if plugin.schedulerConfig.MPSV3 != nil {
		config = *plugin.schedulerConfig.MPSV3
	}
	policy, err := config.Resolve()
	if err != nil {
		return err
	}
	plugin.mpsV3 = newMPSV3Manager()
	plugin.mpsV3.policy = policy
	geometry, err := cudainfo.Geometry()
	if err != nil {
		return err
	}
	plugin.mpsV3.geometry = geometry
	for _, id := range ids {
		if geometry[id].SMs <= 0 {
			return fmt.Errorf("CUDA geometry missing for allocated GPU %s", id)
		}
	}
	pods, err := plugin.listLiveNodePods()
	if err != nil {
		return err
	}
	live := make(map[string]bool)
	for _, pod := range pods {
		if pod != nil && !util.IsPodInTerminatedState(pod) {
			live[string(pod.UID)] = true
		}
	}
	if policy.ComputeMode == nvidia.MPSV3ServerTimeslice {
		plugin.mpsV3.incompatibleGPUs = incompatibleMPSV3TimesliceGPUs(plugin.migMgr.nvmllib, ids)
	} else {
		warnMPSV3NamespaceComputeMode(plugin.migMgr.nvmllib, ids)
	}
	return plugin.mpsV3.start(plugin.operationContext(), live)
}

func warnMPSV3NamespaceComputeMode(library nvml.Interface, ids []string) {
	for _, id := range ids {
		gpu, ret := library.DeviceGetHandleByUUID(id)
		if ret != nvml.SUCCESS {
			klog.Warningf("MPS namespace-cap: cannot look up GPU %s to verify EXCLUSIVE_PROCESS compute mode: %s", id, nvml.ErrorString(ret))
			continue
		}
		mode, ret := gpu.GetComputeMode()
		if ret != nvml.SUCCESS {
			klog.Warningf("MPS namespace-cap: cannot verify EXCLUSIVE_PROCESS compute mode on GPU %s: %s", id, nvml.ErrorString(ret))
			continue
		}
		if mode != nvml.COMPUTEMODE_EXCLUSIVE_PROCESS {
			klog.Warningf("MPS namespace-cap: GPU %s has compute mode %v; without EXCLUSIVE_PROCESS, direct CUDA contexts can bypass MPS compute limits", id, mode)
		}
	}
}

func incompatibleMPSV3TimesliceGPUs(library nvml.Interface, ids []string) map[string]bool {
	incompatible := make(map[string]bool)
	for _, id := range ids {
		gpu, ret := library.DeviceGetHandleByUUID(id)
		if ret != nvml.SUCCESS {
			klog.ErrorS(fmt.Errorf("%s", nvml.ErrorString(ret)), "Cannot query MPS timeslice GPU", "gpu", id)
			incompatible[id] = true
			continue
		}
		mode, ret := gpu.GetComputeMode()
		if ret != nvml.SUCCESS || mode != nvml.COMPUTEMODE_DEFAULT {
			klog.InfoS("MPS server-timeslice requires DEFAULT compute mode", "gpu", id, "mode", mode, "nvmlStatus", nvml.ErrorString(ret))
			incompatible[id] = true
		}
	}
	return incompatible
}

func (plugin *NvidiaDevicePlugin) runMPSV3Reconciler() {
	timer := time.NewTicker(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-plugin.runCtx.Done():
			return
		case <-timer.C:
		}
		plugin.reconcileMPSV3()
	}
}

func (m *mpsV3Manager) gpuHealthy(gpu string) bool {
	unhealthy := m.unhealthyGPUs.Load()
	return m.healthy.Load() && !m.incompatibleGPUs[gpu] && (unhealthy == nil || !(*unhealthy)[gpu])
}

// refreshMPSV3Health publishes only checks made against the current allocation generation.
func (plugin *NvidiaDevicePlugin) refreshMPSV3Health(ctx context.Context, snapshot map[string]mpsV3Allocation, generation uint64, gpus []string) error {
	m := plugin.mpsV3
	if !m.healthMu.TryLock() {
		return fmt.Errorf("MPS v3 health refresh in progress")
	}
	defer m.healthMu.Unlock()
	// Probe daemon liveness here; validate the policy before server creation.
	_, err := m.run(ctx, "compute-policy", "get", "timeslice")
	unhealthy := make(map[string]bool)
	if err != nil {
		klog.ErrorS(err, "MPS v3 daemon health check failed")
	} else {
		for _, a := range snapshot {
			if gpus != nil && !slices.ContainsFunc(a.GPUs, func(gpu string) bool { return slices.Contains(gpus, gpu) }) {
				continue
			}
			if a.CleanupPending {
				for _, gpu := range a.GPUs {
					if gpus == nil || slices.Contains(gpus, gpu) {
						unhealthy[gpu] = true
					}
				}
				continue
			}
			if !a.Prepared {
				continue
			}
			if checkErr := m.checkPublishedAllocation(ctx, a); checkErr != nil {
				klog.ErrorS(checkErr, "MPS v3 allocation health check failed", "namespace", a.Namespace)
				for _, gpu := range a.GPUs {
					if gpus == nil || slices.Contains(gpus, gpu) {
						unhealthy[gpu] = true
					}
				}
			}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	m.mu.Lock()
	if err == nil {
		if gpus == nil {
			m.daemonFailures = 0
			m.healthy.Store(true)
		}
		if generation == m.generation {
			if gpus != nil {
				merged := make(map[string]bool)
				if current := m.unhealthyGPUs.Load(); current != nil {
					maps.Copy(merged, *current)
				}
				for _, gpu := range gpus {
					delete(merged, gpu)
				}
				maps.Copy(merged, unhealthy)
				unhealthy = merged
			}
			m.unhealthyGPUs.Store(&unhealthy)
		}
	} else if gpus == nil && ctx.Err() == nil {
		m.daemonFailures++
		if m.daemonFailures >= 3 {
			m.healthy.Store(false)
		}
	}
	m.mu.Unlock()
	return err
}

func (plugin *NvidiaDevicePlugin) reconcileMPSV3() {
	m := plugin.mpsV3
	if !m.mu.TryLock() {
		return
	}
	snapshot := maps.Clone(m.allocations)
	generation := m.generation
	m.mu.Unlock()

	if err := plugin.refreshMPSV3Health(plugin.runCtx, snapshot, generation, nil); err != nil {
		return
	}

	cachedPods, cacheErr := plugin.listNodePodSnapshot()
	cached := liveMPSV3PodUIDs(cachedPods)
	needsConfirmation := false
	for _, a := range snapshot {
		if a.Prepared && !a.CleanupPending && (cacheErr != nil || !cached[a.PodUID]) {
			needsConfirmation = true
			break
		}
	}
	var confirmed map[string]bool
	if needsConfirmation {
		pods, err := plugin.listLiveNodePodSnapshot()
		if err == nil {
			confirmed = liveMPSV3PodUIDs(pods)
		}
	}
	for key, a := range snapshot {
		if a.Prepared && !a.CleanupPending && (cached[a.PodUID] || confirmed == nil || confirmed[a.PodUID]) {
			continue
		}
		if !plugin.applyMutex.TryLock() {
			return
		}
		m.mu.Lock()
		current, exists := m.allocations[key]
		same := generation == m.generation && exists && reflect.DeepEqual(current, a)
		m.mu.Unlock()
		if same {
			ctx, cancel := context.WithTimeout(plugin.runCtx, 5*time.Second)
			if err := m.release(ctx, key); err != nil {
				klog.ErrorS(err, "release stale MPS namespace", "namespace", key)
			}
			cancel()
			m.mu.Lock()
			generation = m.generation
			m.mu.Unlock()
		}
		plugin.applyMutex.Unlock()
	}
}

// Keep rollback failures visible; a failed cleanup must retain its saved intent.
func (plugin *NvidiaDevicePlugin) rollbackMPSV3(keys []string) {
	for _, key := range keys {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		err := plugin.mpsV3.release(ctx, key)
		cancel()
		if err != nil && !errors.Is(err, context.Canceled) {
			klog.ErrorS(err, "rollback MPS allocation", "namespace", key)
		}
	}
}

func liveMPSV3PodUIDs(pods []*corev1.Pod) map[string]bool {
	live := make(map[string]bool, len(pods))
	for _, pod := range pods {
		if pod != nil && !util.IsPodInTerminatedState(pod) {
			live[string(pod.UID)] = true
		}
	}
	return live
}
