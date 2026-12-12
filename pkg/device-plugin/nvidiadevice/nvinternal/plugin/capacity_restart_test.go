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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/rm"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func TestRemoteRegistrationDoesNotOverwriteNewerCapacity(t *testing.T) {
	t.Setenv("ENABLE_TOPOLOGY_SCORE", "false")
	oldInit, oldShutdown, oldHandle := nvmlInit, nvml.Shutdown, nvml.DeviceGetHandleByUUID
	oldClient, oldName := client.KubeClient, util.NodeName
	defer func() {
		nvmlInit, nvml.Shutdown, nvml.DeviceGetHandleByUUID = oldInit, oldShutdown, oldHandle
		client.KubeClient, util.NodeName = oldClient, oldName
	}()
	nvmlInit = func() nvml.Return { return nvml.SUCCESS }
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	nvml.DeviceGetHandleByUUID = func(string) (nvml.Device, nvml.Return) {
		return &nvmlmock.Device{
			GetIndexFunc:      func() (int, nvml.Return) { return 0, nvml.SUCCESS },
			GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) { return nvml.Memory{Total: 8 << 30}, nvml.SUCCESS },
			GetNameFunc:       func() (string, nvml.Return) { return "Tesla T4", nvml.SUCCESS },
			GetPciInfoFunc:    func() (nvml.PciInfo, nvml.Return) { return nvml.PciInfo{}, nvml.ERROR_UNKNOWN },
		}, nvml.SUCCESS
	}
	var mu sync.Mutex
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", ResourceVersion: "1"}}
	rv := 1
	count := 0
	oldConflict := false
	failAnnotations := false
	entered, canceled, release, oldDone, newDone := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once, eventOnce, enteredOnce sync.Once
	eventEntered, eventCanceled, eventRelease := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseOld := func() { once.Do(func() { close(release) }) }
	releaseEvent := func() { eventOnce.Do(func() { close(eventRelease) }) }

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/default/events" {
			enteredOnce.Do(func() { close(eventEntered) })
			select {
			case <-eventRelease:
			case <-r.Context().Done():
				close(eventCanceled)
			}
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if r.Method == http.MethodGet {
			mu.Lock()
			defer mu.Unlock()
			_ = json.NewEncoder(w).Encode(node)
			return
		}
		if r.Method == http.MethodPatch && r.URL.Path == "/api/v1/nodes/node/status" {
			var p struct {
				Metadata struct {
					ResourceVersion string `json:"resourceVersion"`
				} `json:"metadata"`
				Status corev1.NodeStatus `json:"status"`
			}
			if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			mu.Lock()
			count++
			n := count
			mu.Unlock()
			if n == 1 {
				close(entered)
				go func() {
					<-r.Context().Done()
					close(canceled)
				}()
				select {
				case <-release:
				case <-time.After(5 * time.Second):
					http.Error(w, "timeout", 500)
					return
				}
			}
			mu.Lock()
			if p.Metadata.ResourceVersion != "" && p.Metadata.ResourceVersion != node.ResourceVersion {
				if n == 1 {
					oldConflict = true
				}
				mu.Unlock()
				http.Error(w, "conflict", 409)
				if n == 1 {
					close(oldDone)
				}
				return
			}
			node.Status.Capacity = p.Status.Capacity
			node.Status.Allocatable = p.Status.Allocatable
			rv++
			node.ResourceVersion = fmt.Sprint(rv)
			snapshot := node.DeepCopy()
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(snapshot)
			if n == 1 {
				close(oldDone)
			} else if n == 2 {
				close(newDone)
			}
			return
		}
		if r.Method == http.MethodPatch {
			mu.Lock()
			defer mu.Unlock()
			if failAnnotations {
				http.Error(w, "annotation patch failed", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(node)
			return
		}
		http.Error(w, "unexpected", 404)
	}))
	var plugins []*NvidiaDevicePlugin
	defer func() {
		releaseOld()
		releaseEvent()
		for _, p := range plugins {
			p.cancelRun()
		}
		for _, p := range plugins {
			done := make(chan struct{})
			go func() { p.workers.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Error("registration worker did not exit during cleanup")
			}
		}
		srv.CloseClientConnections()
		srv.Close()
	}()
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	client.KubeClient = cs
	util.NodeName = "node"
	makePlugin := func(scale float64) *NvidiaDevicePlugin {
		enabled := true
		p := &NvidiaDevicePlugin{ctx: context.Background(), operatingMode: nvidia.RemoteMode, schedulerConfig: nvidia.NvidiaConfig{NodeDefaultConfig: nvidia.NodeDefaultConfig{ReportNodeCapacity: &enabled, DeviceMemoryScaling: &scale}}, rm: &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices {
			return rm.Devices{"GPU-0": &rm.Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-0", Health: "Healthy"}}}
		}}}
		plugins = append(plugins, p)
		if err := p.Start(""); err != nil {
			t.Fatal(err)
		}
		return p
	}
	wait := func(ch <-chan struct{}, name string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatalf("timeout: %s", name)
		}
	}
	stop := func(p *NvidiaDevicePlugin) {
		t.Helper()
		stopped := make(chan error, 1)
		go func() { stopped <- p.Stop() }()
		select {
		case err := <-stopped:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Stop blocked on registration")
		}
	}
	old := makePlugin(1)
	wait(entered, "old patch entered")
	oldStopped := make(chan error, 1)
	go func() { oldStopped <- old.Stop() }()
	wait(canceled, "old HTTP request canceled before server released")
	select {
	case err := <-oldStopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("old worker did not exit before server released")
	}
	newer := makePlugin(2)
	wait(newDone, "new capacity patched")
	mu.Lock()
	newVal := node.Status.Capacity["nvidia.com/gpumem"]
	mu.Unlock()
	if newVal.Value() != 16384 {
		t.Fatalf("new capacity = %d MiB, want 16384", newVal.Value())
	}
	releaseOld()
	wait(oldDone, "old patch returned")
	mu.Lock()
	finalVal := node.Status.Capacity["nvidia.com/gpumem"]
	finalAllocatable := node.Status.Allocatable["nvidia.com/gpumem"]
	rejected := oldConflict
	mu.Unlock()

	stop(newer)
	if finalVal.Value() != 16384 {
		t.Fatalf("old registration overwrote newer capacity: got %d, want 16384", finalVal.Value())
	}
	if finalAllocatable.Value() != 16384 || !rejected {
		t.Fatalf("allocatable = %d, stale write rejected = %t; want 16384 and true", finalAllocatable.Value(), rejected)
	}

	mu.Lock()
	failAnnotations = true
	mu.Unlock()
	warningPlugin := makePlugin(2)
	wait(eventEntered, "registration warning event request entered")
	stop(warningPlugin)
	wait(eventCanceled, "warning event request canceled during shutdown")
}

func TestRemoteStopWaitsForRegistrationWorker(t *testing.T) {
	originalInit := nvmlInit
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseWorker := func() { releaseOnce.Do(func() { close(release) }) }
	nvmlInit = func() nvml.Return {
		close(entered)
		<-release
		return nvml.ERROR_UNKNOWN
	}
	p := &NvidiaDevicePlugin{
		ctx:           context.Background(),
		operatingMode: nvidia.RemoteMode,
		rm:            &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices { return rm.Devices{} }},
	}
	t.Cleanup(func() {
		releaseWorker()
		_ = p.Stop()
		nvmlInit = originalInit
	})
	if err := p.Start(""); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("registration worker did not enter NVML")
	}
	ctx := p.operationContext()
	stopped := make(chan error, 1)
	go func() { stopped <- p.Stop() }()
	select {
	case <-ctx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not cancel registration")
	}
	select {
	case err := <-stopped:
		t.Fatalf("Stop returned while registration was blocked: %v", err)
	case <-time.After(250 * time.Millisecond):
	}
	releaseWorker()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not return after registration exited")
	}
}
