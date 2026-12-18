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

package remotegpu

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestHTTPBusyDevices(t *testing.T) {
	t.Run("fetches and parses the metrics endpoint", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				t.Errorf("method = %q, want GET", r.Method)
			}
			if r.URL.Path != "/metrics" {
				t.Errorf("path = %q, want /metrics", r.URL.Path)
			}
			_, _ = w.Write([]byte("lupine_monitor_nvml_up 1\n" +
				"lupine_client_device_memory_used_bytes{device_uuid=\"GPU-0\",client_id=\"client-a\"} 1\n" +
				"lupine_client_device_memory_used_bytes{device_uuid=\"GPU-0\",client_id=\"client-b\"} 1\n"))
		}))
		defer server.Close()

		got, err := httpBusyDevices(context.Background(), strings.TrimPrefix(server.URL, "http://"))
		if err != nil {
			t.Fatalf("httpBusyDevices() error = %v", err)
		}
		want := map[string][]string{"GPU-0": {"client-a", "client-b"}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("httpBusyDevices() = %#v, want %#v", got, want)
		}
	})

	t.Run("rejects a non-200 response", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "metrics unavailable", http.StatusServiceUnavailable)
		}))
		defer server.Close()

		got, err := httpBusyDevices(context.Background(), strings.TrimPrefix(server.URL, "http://"))
		if err == nil || !strings.Contains(err.Error(), "503 Service Unavailable") {
			t.Fatalf("httpBusyDevices() error = %v, want 503 Service Unavailable", err)
		}
		if got != nil {
			t.Fatalf("httpBusyDevices() devices = %#v, want nil on failure", got)
		}
	})

	t.Run("propagates a canceled request", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		defer server.Close()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		got, err := httpBusyDevices(ctx, strings.TrimPrefix(server.URL, "http://"))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("httpBusyDevices() error = %v, want context.Canceled", err)
		}
		if got != nil {
			t.Fatalf("httpBusyDevices() devices = %#v, want nil on failure", got)
		}
	})

	t.Run("propagates an NVML down response", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("lupine_monitor_nvml_up 0\n"))
		}))
		defer server.Close()

		got, err := httpBusyDevices(context.Background(), strings.TrimPrefix(server.URL, "http://"))
		if !errors.Is(err, errNVMLDown) {
			t.Fatalf("httpBusyDevices() error = %v, want errNVMLDown", err)
		}
		if got != nil {
			t.Fatalf("httpBusyDevices() devices = %#v, want nil on failure", got)
		}
	})
}
