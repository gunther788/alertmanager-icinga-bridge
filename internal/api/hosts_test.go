// SPDX-License-Identifier: BSD-3-Clause

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/icinga2"
)

// fakeIcinga is a minimal stateful stand-in for the Icinga API
type fakeIcinga struct {
	mu       sync.Mutex
	hosts    map[string]map[string]any
	services map[string]map[string]any
	results  []map[string]any
	requests []string
}

func newFakeIcinga() *fakeIcinga {
	return &fakeIcinga{hosts: map[string]map[string]any{}, services: map[string]map[string]any{}}
}

func (f *fakeIcinga) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	path, _ := url.PathUnescape(r.URL.EscapedPath())
	f.requests = append(f.requests, r.Method+" "+path)

	var body map[string]any

	data, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(data, &body)

	switch {
	case path == "/v1/actions/process-check-result/":
		f.results = append(f.results, body)
	case strings.HasPrefix(path, "/v1/objects/hosts/"):
		name := strings.TrimPrefix(path, "/v1/objects/hosts/")
		f.object(w, r, f.hosts, name, body)
	case strings.HasPrefix(path, "/v1/objects/services/"):
		name := strings.TrimPrefix(path, "/v1/objects/services/")
		host, _, _ := strings.Cut(name, "!")

		if _, ok := f.hosts[host]; !ok && r.Method == http.MethodPut {
			http.Error(w, `{"error": 500, "status": "Host does not exist"}`, http.StatusInternalServerError)
			return
		}

		f.object(w, r, f.services, name, body)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeIcinga) object(w http.ResponseWriter, r *http.Request, objects map[string]map[string]any, name string, body map[string]any) {
	switch method(r) {
	case http.MethodGet:
		attrs, ok := objects[name]
		if !ok {
			http.NotFound(w, r)
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{map[string]any{"attrs": attrs}}})
	case http.MethodPut:
		if _, ok := objects[name]; ok {
			http.Error(w, `{"status": "Object already exists."}`, http.StatusInternalServerError)
			return
		}

		attrs, _ := body["attrs"].(map[string]any)
		objects[name] = map[string]any{"name": name, "vars": map[string]any{}}
		setAttrs(objects[name], attrs)
	case http.MethodPost:
		attrs, _ := body["attrs"].(map[string]any)
		setAttrs(objects[name], attrs)
	}
}

// setAttrs stores attributes like Icinga: "vars.x" goes to vars, null clears it
func setAttrs(object, attrs map[string]any) {
	vars, _ := object["vars"].(map[string]any)

	for k, v := range attrs {
		if name, ok := strings.CutPrefix(k, "vars."); ok {
			if v == nil {
				delete(vars, name)
			} else {
				vars[name] = v
			}

			continue
		}

		object[k] = v
	}
}

// stubInventory maps "cluster/project" and "cluster" to hosts
type stubInventory map[string]string

func (s stubInventory) HostFor(labels map[string]string) (string, bool, error) {
	if host, ok := s[labels["cluster"]+"/"+labels["project"]]; ok && labels["project"] != "" {
		return host, true, nil
	}

	host, ok := s[labels["cluster"]]

	return host, ok, nil
}

func newHostListener(t *testing.T, ts *httptest.Server) *Listener {
	t.Helper()

	cfg := testConfig(ts.URL)
	cfg.BearerTokens = []string{"t"}

	client := icinga2.NewClient(cfg, testLogger())

	return NewListener(cfg, testLogger(), client).WithInventory(stubInventory{
		"xraydmz2":         "xraydmz2",
		"xraydmz2/p-q2v7w": "xraydmz2-system",
		"xraydmz2/system":  "xraydmz2-system",
	})
}

func clusterAlert(alertname, cluster, project string) Alert {
	labels := map[string]string{
		"alertname": alertname,
		"severity":  "critical",
		"cluster":   cluster,
	}

	if project != "" {
		labels["project"] = project
	}

	return Alert{
		Status:      "firing",
		Labels:      labels,
		Annotations: map[string]string{"message": alertname + " is firing"},
	}
}

func TestManageIcingaResults_InventoryHosts(t *testing.T) {
	icinga := newFakeIcinga()
	for _, h := range []string{"unittest", "xraydmz2", "xraydmz2-system"} {
		icinga.hosts[h] = map[string]any{"name": h}
	}

	ts := httptest.NewServer(icinga)
	defer ts.Close()

	l := newHostListener(t, ts)

	payload := WebhookPayload{Alerts: []Alert{
		clusterAlert("PodCrashLooping", "xraydmz2", "p-q2v7w"), // Rancher project ID
		clusterAlert("PodPending", "xraydmz2", "system"),       // readable name
		clusterAlert("Watchdog", "xraydmz2", ""),               // cluster-wide
		clusterAlert("Quota", "xraydmz2", "p-unknown"),         // project without a host
		clusterAlert("Elsewhere", "other", ""),                 // cluster without a host
		{Status: "firing", Labels: map[string]string{"alertname": "NoCluster", "severity": "warning"}},
	}}

	if err := l.manageIcingaResults(context.Background(), payload); err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"PodCrashLooping": "xraydmz2-system",
		"PodPending":      "xraydmz2-system",
		"Watchdog":        "xraydmz2",
		"Quota":           "xraydmz2",
		"Elsewhere":       "unittest",
		"NoCluster":       "unittest",
	}

	for name := range icinga.services {
		host, service, _ := strings.Cut(name, "!")
		alertname, _, _ := strings.Cut(service, "_")

		if want[alertname] != host {
			t.Errorf("%s: want host %s, got %s", alertname, want[alertname], host)
		}

		delete(want, alertname)
	}

	if len(want) != 0 {
		t.Errorf("missing services: %v", want)
	}

	for _, req := range icinga.requests {
		if strings.HasPrefix(req, "PUT /v1/objects/hosts/") {
			t.Errorf("the bridge must not create hosts: %s", req)
		}
	}
}

type notLoaded struct{}

func (notLoaded) HostFor(map[string]string) (string, bool, error) {
	return "", false, errors.New("not loaded")
}

func TestManageIcingaResults_InventoryNotLoaded(t *testing.T) {
	icinga := newFakeIcinga()
	icinga.hosts["unittest"] = map[string]any{"name": "unittest"}

	ts := httptest.NewServer(icinga)
	defer ts.Close()

	cfg := testConfig(ts.URL)
	l := NewListener(cfg, testLogger(), icinga2.NewClient(cfg, testLogger())).WithInventory(notLoaded{})

	err := l.manageIcingaResults(context.Background(), WebhookPayload{Alerts: []Alert{clusterAlert("A", "xraydmz2", "")}})
	if err == nil || len(icinga.services) != 0 {
		t.Fatalf("alerts must fail (so Alertmanager retries) until the hosts are known, got %v and %v", err, icinga.services)
	}
}

func TestManageIcingaResults_ExplicitHostWins(t *testing.T) {
	icinga := newFakeIcinga()
	icinga.hosts["MyHost"] = map[string]any{"name": "MyHost"}

	ts := httptest.NewServer(icinga)
	defer ts.Close()

	l := newHostListener(t, ts)

	alert := clusterAlert("Down", "xraydmz2", "p-q2v7w")
	alert.Labels["icinga_use_host"] = "MyHost"

	if err := l.manageIcingaResults(context.Background(), WebhookPayload{Alerts: []Alert{alert}}); err != nil {
		t.Fatal(err)
	}

	for name := range icinga.services {
		if name != "MyHost!Down" {
			t.Errorf("unexpected service %s", name)
		}
	}
}

func TestManageIcingaResults_ContinuesAfterFailure(t *testing.T) {
	icinga := newFakeIcinga()
	icinga.hosts["xraydmz2"] = map[string]any{"name": "xraydmz2"}

	ts := httptest.NewServer(icinga)
	defer ts.Close()

	l := newHostListener(t, ts)

	payload := WebhookPayload{Alerts: []Alert{
		// The fallback host "unittest" does not exist, so this one fails
		{Status: "firing", Labels: map[string]string{"alertname": "NoCluster", "severity": "warning"}},
		clusterAlert("PodPending", "xraydmz2", ""),
	}}

	err := l.manageIcingaResults(context.Background(), payload)
	if err == nil || !strings.Contains(err.Error(), "alert NoCluster") {
		t.Fatalf("want an error for NoCluster, got %v", err)
	}

	if len(icinga.results) != 1 {
		t.Fatalf("the second alert must still be processed, got %d results", len(icinga.results))
	}
}

func TestAuthHandler_MultipleTokens(t *testing.T) {
	handler := authHandler(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }, "cluster-a", "cluster-b")

	for token, want := range map[string]int{"cluster-a": 200, "cluster-b": 200, "cluster-c": 401, "": 401} {
		req := httptest.NewRequest(http.MethodPost, "/webhook", nil)
		req.Header.Set("Authorization", "Bearer "+token)

		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		if w.Code != want {
			t.Errorf("token %q: want %d, got %d", token, want, w.Code)
		}
	}
}

// method returns the HTTP method, honouring X-HTTP-Method-Override
func method(r *http.Request) string {
	if m := r.Header.Get("X-HTTP-Method-Override"); m != "" {
		return m
	}

	return r.Method
}

func TestPrepareService_KeepForInSeconds(t *testing.T) {
	cfg := testConfig("")
	cfg.KeepFor = 168 * time.Hour

	l := NewListener(cfg, testLogger(), nil)
	svc := l.prepareService("h", "s", "d", Alert{Labels: map[string]string{"alertname": "a"}}, 0, -1)

	if svc.Vars["keep_for"] != int64(604800) {
		t.Fatalf("want keep_for 604800 (seconds), got %v (%T)", svc.Vars["keep_for"], svc.Vars["keep_for"])
	}
}

func TestWithCluster(t *testing.T) {
	labels := map[string]string{"cluster": "xraydmz2"}

	for have, want := range map[string]string{
		"Pod default/web is crash looping on cluster .":    "Pod default/web is crash looping on cluster xraydmz2.",
		"Pod default/web is crash looping on cluster . \n": "Pod default/web is crash looping on cluster xraydmz2.",
		"Disk full on cluster xraydmz2.":                   "Disk full on cluster xraydmz2.",
		"on cluster . is not at the end":                   "on cluster . is not at the end",
		"":                                                 "",
	} {
		if got := withCluster(have, labels); got != want {
			t.Errorf("%q: want %q, got %q", have, want, got)
		}
	}

	if got := withCluster("Down on cluster .", map[string]string{}); got != "Down on cluster ." {
		t.Errorf("without a cluster label the text must stay, got %q", got)
	}
}

func TestPlanAlert_DescriptionAsOutput(t *testing.T) {
	cfg := testConfig("")
	cfg.PluginOutputAnnotations = []string{"description", "message"}

	l := NewListener(cfg, testLogger(), nil)

	alert := Alert{
		Status: "firing",
		Labels: map[string]string{"alertname": "KubePodCrashLooping", "severity": "warning", "cluster": "xraydmz2"},
		Annotations: map[string]string{
			"description": "Pod default/web is in waiting state (reason: CrashLoopBackOff) on cluster .",
			"summary":     "Pod is crash looping.",
		},
	}

	plan, err := l.PlanAlert(context.Background(), &alert)
	if err != nil {
		t.Fatal(err)
	}

	want := "Pod default/web is in waiting state (reason: CrashLoopBackOff) on cluster xraydmz2."
	if plan.PluginOutput != want {
		t.Errorf("output: want %q, got %q", want, plan.PluginOutput)
	}

	svc := l.prepareService("h", plan.ServiceName, plan.DisplayName, alert, plan.ExitStatus, -1)
	if svc.Notes != want {
		t.Errorf("notes: want %q, got %q", want, svc.Notes)
	}

	// Without a description, the message is used
	delete(alert.Annotations, "description")
	alert.Annotations["message"] = "Fallback"

	plan, _ = l.PlanAlert(context.Background(), &alert)
	if plan.PluginOutput != "Fallback" {
		t.Errorf("want the message as fallback, got %q", plan.PluginOutput)
	}
}
