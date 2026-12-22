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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gotest.tools/v3/assert"
)

func TestHTTPBusyDevices(t *testing.T) {
	t.Run("fetches and parses the metrics endpoint", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Check(t, r.Method == http.MethodGet, "method = %q, want GET", r.Method)
			assert.Check(t, r.URL.Path == "/metrics", "path = %q, want /metrics", r.URL.Path)
			_, _ = w.Write([]byte("lupine_monitor_nvml_up 1\n" +
				"lupine_client_device_memory_used_bytes{device_uuid=\"GPU-0\",client_id=\"client-a\"} 1\n" +
				"lupine_client_device_memory_used_bytes{device_uuid=\"GPU-0\",client_id=\"client-b\"} 1\n"))
		}))
		defer server.Close()

		got, err := httpBusyDevices(context.Background(), strings.TrimPrefix(server.URL, "http://"))
		assert.NilError(t, err)
		want := map[string][]string{"GPU-0": {"client-a", "client-b"}}
		assert.DeepEqual(t, got, want)
	})

	t.Run("rejects a non-200 response", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "metrics unavailable", http.StatusServiceUnavailable)
		}))
		defer server.Close()

		got, err := httpBusyDevices(context.Background(), strings.TrimPrefix(server.URL, "http://"))
		assert.ErrorContains(t, err, "503 Service Unavailable")
		assert.Assert(t, got == nil, "devices = %#v, want nil on failure", got)
	})

	t.Run("propagates a canceled request", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		defer server.Close()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		got, err := httpBusyDevices(ctx, strings.TrimPrefix(server.URL, "http://"))
		assert.ErrorIs(t, err, context.Canceled)
		assert.Assert(t, got == nil, "devices = %#v, want nil on failure", got)
	})
}
