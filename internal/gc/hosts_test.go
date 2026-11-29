// SPDX-License-Identifier: BSD-3-Clause

package gc

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/icinga2"
)

func TestHeartbeat_CreatesService(t *testing.T) {
	var (
		mu         sync.Mutex
		hostExists = true
		hostPuts   int
		svcBody    map[string]any
		svcExists  bool
		results    int
	)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		path, _ := url.PathUnescape(r.URL.EscapedPath())

		switch {
		case path == "/v1/objects/hosts/alertmanager-bridge" && method(r) == http.MethodGet:
			if !hostExists {
				http.NotFound(w, r)
				return
			}

			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{map[string]any{"attrs": map[string]any{"name": "alertmanager-bridge"}}}})
		case strings.HasPrefix(path, "/v1/objects/hosts/") && r.Method == http.MethodPut:
			hostPuts++
		case path == "/v1/objects/services/alertmanager-bridge!heartbeat" && method(r) == http.MethodGet:
			if !svcExists {
				http.NotFound(w, r)
				return
			}

			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{map[string]any{"attrs": map[string]any{"name": "heartbeat", "host_name": "alertmanager-bridge"}}}})
		case path == "/v1/objects/services/alertmanager-bridge!heartbeat" && r.Method == http.MethodPut:
			_ = json.NewDecoder(r.Body).Decode(&svcBody)
			svcExists = true
		case path == "/v1/actions/process-check-result/":
			results++
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	config := testConfig(ts.URL)
	config.ID = "k8s"
	config.IcingaHostname = "alertmanager-bridge"
	config.HeartbeatInterval = time.Minute

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	g := NewGarbageCollector(config, logger, icinga2.NewClient(config, logger))

	if err := g.sendHeartbeat(context.Background()); err != nil {
		t.Fatal(err)
	}

	if hostPuts != 0 {
		t.Error("the bridge must not create hosts")
	}

	attrs, _ := svcBody["attrs"].(map[string]any)
	if attrs["vars.bridge_kind"] != "heartbeat" || attrs["check_interval"] != 180.0 || attrs["vars.dummy_state"] != 2.0 {
		t.Errorf("unexpected service %v", svcBody)
	}

	if results != 1 {
		t.Errorf("want 1 heartbeat result, got %d", results)
	}

	// Without the host, the heartbeat fails with a clear error
	hostExists, svcExists = false, false

	err := g.sendHeartbeat(context.Background())
	if err == nil || !strings.Contains(err.Error(), "does not exist in Icinga") {
		t.Errorf("want an error about the missing host, got %v", err)
	}
}

// method returns the HTTP method, honouring X-HTTP-Method-Override
func method(r *http.Request) string {
	if m := r.Header.Get("X-HTTP-Method-Override"); m != "" {
		return m
	}

	return r.Method
}
