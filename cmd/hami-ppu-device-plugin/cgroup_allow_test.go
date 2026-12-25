package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseMajors(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"235,507,510,511", []string{"235", "507", "510", "511"}},
		{"235", []string{"235"}},
		{" 235 , 510 ", []string{"235", "510"}},
		{"", nil},
		{"235,", []string{"235"}},
	} {
		got := parseMajors(tc.in)
		if len(got) != len(tc.want) {
			t.Errorf("parseMajors(%q) = %v, want %v", tc.in, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("parseMajors(%q)[%d] = %q, want %q", tc.in, i, got[i], tc.want[i])
			}
		}
	}
}

func TestAllowWritesRulePerMajor(t *testing.T) {
	dir := t.TempDir()
	scope := filepath.Join(dir, "cri-containerd-abc0.scope")
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatal(err)
	}
	a := NewCgroupAllower(dir, []string{"235", "510"}, time.Second)
	a.allow(scope)
	data, err := os.ReadFile(filepath.Join(scope, "devices.allow"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), "c 235:* rwm\nc 510:* rwm\n"; got != want {
		t.Errorf("devices.allow = %q, want %q", got, want)
	}
}

func TestAllowSkipsAlreadyAllowed(t *testing.T) {
	dir := t.TempDir()
	scope := filepath.Join(dir, "cri-containerd-abc1.scope")
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatal(err)
	}
	// 已含全部目标 major：不写 devices.allow（幂等跳过）。
	if err := os.WriteFile(filepath.Join(scope, "devices.list"), []byte("c 1:3 rwm\nc 235:* rwm\nc 510:* rwm\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := NewCgroupAllower(dir, []string{"235", "510"}, time.Second)
	a.allow(scope)
	if _, err := os.Stat(filepath.Join(scope, "devices.allow")); !os.IsNotExist(err) {
		t.Errorf("devices.allow should not be written when all majors already allowed, stat err=%v", err)
	}
}

// 已含部分 major（如 PPU 235）时，仅追加缺失 major（如 RDMA 231），
// 已放行的不重复写。2026-12-24 逐 major 补齐语义。
func TestAllowAppendsOnlyMissingMajor(t *testing.T) {
	dir := t.TempDir()
	scope := filepath.Join(dir, "cri-containerd-abc2.scope")
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scope, "devices.list"), []byte("c 235:* rwm\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := NewCgroupAllower(dir, []string{"235", "231"}, time.Second)
	a.allow(scope)
	data, err := os.ReadFile(filepath.Join(scope, "devices.allow"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), "c 231:* rwm\n"; got != want {
		t.Errorf("devices.allow = %q, want %q", got, want)
	}
}

func TestAllowSkipsPrivilegedAllAllowed(t *testing.T) {
	dir := t.TempDir()
	scope := filepath.Join(dir, "cri-containerd-priv.scope")
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scope, "devices.list"), []byte("a *:* rwm\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := NewCgroupAllower(dir, []string{"235", "510"}, time.Second)
	a.allow(scope)
	if _, err := os.Stat(filepath.Join(scope, "devices.allow")); !os.IsNotExist(err) {
		t.Errorf("devices.allow should not be written for a *:* scopes (privileged), stat err=%v", err)
	}
}

func TestSweepRecursiveFindsNestedScopes(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "kubepods-besteffort.slice",
		"kubepods-besteffort-poddeadbeef.slice", "cri-containerd-111.scope")
	top := filepath.Join(dir, "cri-containerd-222.scope")
	for _, s := range []string{nested, top} {
		if err := os.MkdirAll(s, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	a := NewCgroupAllower(dir, []string{"235"}, time.Second)
	a.sweep()
	for _, s := range []string{nested, top} {
		data, err := os.ReadFile(filepath.Join(s, "devices.allow"))
		if err != nil || !strings.Contains(string(data), "c 235:* rwm") {
			t.Errorf("nested scope %s not allowed (err=%v)", s, err)
		}
	}
}

func TestRunSkipsMissingRoot(t *testing.T) {
	done := make(chan struct{})
	a := NewCgroupAllower(filepath.Join(t.TempDir(), "no-such-root"), []string{"235"}, 10*time.Millisecond)
	go func() {
		a.Run(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run should return immediately when root is missing")
	}
}

func TestRunAllowsNewScopeWithinInterval(t *testing.T) {
	dir := t.TempDir()
	a := NewCgroupAllower(dir, []string{"235"}, 50*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		a.Run(ctx)
		close(done)
	}()
	scope := filepath.Join(dir, "cri-containerd-333.scope")
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if data, err := os.ReadFile(filepath.Join(scope, "devices.allow")); err == nil && strings.Contains(string(data), "c 235:* rwm") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("new scope not allowed within interval")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
