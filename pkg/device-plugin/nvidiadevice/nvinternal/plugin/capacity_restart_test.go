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
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/rm"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func TestRemoteStopCancelsRegistrationRequests(t *testing.T) {
	t.Setenv("ENABLE_TOPOLOGY_SCORE", "false")
	oldInit, oldShutdown := nvmlInit, nvml.Shutdown
	oldClient, oldName := client.KubeClient, util.NodeName
	t.Cleanup(func() {
		nvmlInit, nvml.Shutdown = oldInit, oldShutdown
		client.KubeClient, util.NodeName = oldClient, oldName
	})
	nvmlInit = func() nvml.Return { return nvml.SUCCESS }
	nvml.Shutdown = func() nvml.Return { return nvml.SUCCESS }
	util.NodeName = "node"

	for _, tc := range []struct {
		name           string
		reportCapacity bool
	}{
		{name: "capacity patch", reportCapacity: true},
		{name: "warning event", reportCapacity: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			releaseRequest := func() { releaseOnce.Do(func() { close(release) }) }
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/nodes/node" && r.Method == http.MethodGet {
					_ = json.NewEncoder(w).Encode(corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}})
					return
				}
				if (tc.reportCapacity && r.URL.Path == "/api/v1/nodes/node/status" && r.Method == http.MethodPatch) ||
					(!tc.reportCapacity && r.URL.Path == "/api/v1/namespaces/default/events" && r.Method == http.MethodGet) {
					_, _ = io.Copy(io.Discard, r.Body)
					close(entered)
					select {
					case <-r.Context().Done():
						close(canceled)
					case <-release:
					}
					return
				}
				if r.URL.Path == "/api/v1/nodes/node" && r.Method == http.MethodPatch {
					http.Error(w, "annotation patch failed", http.StatusInternalServerError)
					return
				}
				http.Error(w, "unexpected request", http.StatusNotFound)
			}))
			cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			client.KubeClient = cs
			p := &NvidiaDevicePlugin{
				ctx: context.Background(), operatingMode: nvidia.RemoteMode,
				schedulerConfig: nvidia.NvidiaConfig{NodeDefaultConfig: nvidia.NodeDefaultConfig{ReportNodeCapacity: &tc.reportCapacity}},
				rm:              &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices { return rm.Devices{} }},
			}
			t.Cleanup(func() {
				releaseRequest()
				_ = p.Stop()
				srv.CloseClientConnections()
				srv.Close()
			})
			if err := p.Start(""); err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("registration request did not reach server")
			}
			stopped := make(chan error, 1)
			go func() { stopped <- p.Stop() }()
			select {
			case <-canceled:
			case <-time.After(3 * time.Second):
				t.Fatal("registration request was not canceled")
			}
			select {
			case err := <-stopped:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("Stop did not drain the registration worker")
			}
		})
	}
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
