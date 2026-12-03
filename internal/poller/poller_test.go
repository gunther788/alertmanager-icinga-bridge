// SPDX-License-Identifier: BSD-3-Clause

package poller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/api"
	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/config"
	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/hosts"
	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/icinga2"
)

var filterPattern = regexp.MustCompile(`^host\.name=="([^"]*)" && service\.name=="([^"]*)"$`)

// fakeIcinga keeps hosts, services, check results and downtimes in memory
type fakeIcinga struct {
	mu        sync.Mutex
	hosts     map[string]map[string]any // name -> vars
	services  map[string]map[string]any
	downtimes map[string]icinga2.Downtime
	results   map[string]int
	nextID    int
}

func newFakeIcinga() *fakeIcinga {
	return &fakeIcinga{
		hosts:     map[string]map[string]any{"bridge": {}},
		services:  map[string]map[string]any{},
		downtimes: map[string]icinga2.Downtime{},
		results:   map[string]int{},
	}
}

func (f *fakeIcinga) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	path, _ := url.PathUnescape(r.URL.EscapedPath())

	var body map[string]any

	data, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(data, &body)

	switch {
	case path == "/v1/objects/services/" && method(r) == http.MethodGet:
		results := []any{}
		for _, attrs := range f.services {
			results = append(results, map[string]any{"attrs": attrs})
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	case path == "/v1/objects/downtimes/":
		results := []any{}
		for _, d := range f.downtimes {
			results = append(results, map[string]any{"attrs": d})
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	case path == "/v1/objects/hosts/" && method(r) == http.MethodGet:
		// The inventory asks for the hosts with a vars.cluster
		results := []any{}
		for name, vars := range f.hosts {
			if _, ok := vars["cluster"]; ok {
				results = append(results, map[string]any{"attrs": map[string]any{"name": name, "vars": vars}})
			}
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	case strings.HasPrefix(path, "/v1/objects/hosts/"):
		name := strings.TrimPrefix(path, "/v1/objects/hosts/")

		if _, ok := f.hosts[name]; !ok || method(r) != http.MethodGet {
			http.NotFound(w, r)
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{map[string]any{"attrs": map[string]any{"name": name}}}})
	case strings.HasPrefix(path, "/v1/objects/services/"):
		f.service(w, r, strings.TrimPrefix(path, "/v1/objects/services/"), body)
	case path == "/v1/actions/process-check-result/":
		f.processCheckResult(w, body)
	case path == "/v1/actions/schedule-downtime/":
		m := filterPattern.FindStringSubmatch(body["filter"].(string))
		f.nextID++
		name := fmt.Sprintf("dt%d", f.nextID)
		f.downtimes[m[1]+"!"+m[2]+"!"+name] = icinga2.Downtime{
			FullName: m[1] + "!" + m[2] + "!" + name, Name: name, HostName: m[1], ServiceName: m[2],
			Author: body["author"].(string), Comment: body["comment"].(string), EndTime: body["end_time"].(float64),
		}
	case path == "/v1/actions/remove-downtime/":
		delete(f.downtimes, body["downtime"].(string))
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeIcinga) service(w http.ResponseWriter, r *http.Request, name string, body map[string]any) {
	switch method(r) {
	case http.MethodGet:
		attrs, ok := f.services[name]
		if !ok {
			http.NotFound(w, r)
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{map[string]any{"attrs": attrs}}})
	case http.MethodPut, http.MethodPost:
		host, short, _ := strings.Cut(name, "!")
		if _, ok := f.hosts[host]; !ok {
			http.Error(w, "host does not exist", http.StatusInternalServerError)
			return
		}

		attrs, ok := f.services[name]
		if !ok {
			attrs = map[string]any{"name": short, "host_name": host, "state": 0.0, "vars": map[string]any{}}
			f.services[name] = attrs
		}

		newAttrs, _ := body["attrs"].(map[string]any)
		for k, v := range newAttrs {
			if varName, isVar := strings.CutPrefix(k, "vars."); isVar {
				attrs["vars"].(map[string]any)[varName] = v
			}
		}
	}
}

func (f *fakeIcinga) processCheckResult(w http.ResponseWriter, body map[string]any) {
	m := filterPattern.FindStringSubmatch(body["filter"].(string))
	if m == nil {
		http.Error(w, "unsupported filter", http.StatusBadRequest)
		return
	}

	name := m[1] + "!" + m[2]

	attrs, ok := f.services[name]
	if !ok {
		http.NotFound(w, nil)
		return
	}

	attrs["state"] = body["exit_status"]
	attrs["last_check_result"] = map[string]any{"exit_status": body["exit_status"], "output": body["plugin_output"]}
	f.results[name]++
}

// fakeAlertmanager serves a configurable list of alerts and silences
type fakeAlertmanager struct {
	mu       sync.Mutex
	alerts   []GettableAlert
	silences []Silence
	down     bool
	queries  []url.Values
}

func (a *fakeAlertmanager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.down {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}

	switch r.URL.Path {
	case "/api/v2/alerts":
		a.queries = append(a.queries, r.URL.Query())
		_ = json.NewEncoder(w).Encode(a.alerts)
	case "/api/v2/silences":
		_ = json.NewEncoder(w).Encode(a.silences)
	default:
		http.NotFound(w, r)
	}
}

func amAlert(alertname, severity string, silencedBy ...string) GettableAlert {
	a := GettableAlert{
		Labels:      map[string]string{"alertname": alertname, "severity": severity, "namespace": "default"},
		Annotations: map[string]string{"message": alertname + " fires"},
	}
	a.Status.State = "active"
	a.Status.SilencedBy = silencedBy

	return a
}

type env struct {
	icinga *fakeIcinga
	am     *fakeAlertmanager
	poller *Poller
}

func setup(t *testing.T) *env {
	t.Helper()

	icinga := newFakeIcinga()
	am := &fakeAlertmanager{}

	icingaServer := httptest.NewServer(icinga)
	amServer := httptest.NewServer(am)

	t.Cleanup(icingaServer.Close)
	t.Cleanup(amServer.Close)

	// The hosts are managed outside the bridge
	icinga.hosts["xraydmz2"] = map[string]any{
		"cluster": "xraydmz2",
		"alertmanager": map[string]any{
			"url":    amServer.URL + "/",
			"labels": map[string]any{"env": "prod"},
			"filter": []any{`namespace="default"`},
		},
	}
	icinga.hosts["xraydmz2-system"] = map[string]any{"cluster": "xraydmz2", "project": "system", "project_id": "p-q2v7w"}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{
		IcingaURL:               []string{icingaServer.URL},
		ID:                      "unittest",
		IcingaHostname:          "bridge",
		PluginOutputAnnotations: []string{"message"},
		IcingaHostObjectLabels:  []string{"icinga_use_host"},
		IcingaHostCheckLabels:   []string{"icinga_use_host_check"},
	}

	client := icinga2.NewClient(cfg, logger)

	inventory := hosts.NewInventory(hosts.Config{ClusterLabel: "cluster", ProjectLabel: "project"}, client, logger)
	if err := inventory.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	listener := api.NewListener(cfg, logger, client).WithInventory(inventory)

	p := New(Config{
		ID:           "unittest",
		Interval:     time.Minute,
		Filter:       []string{`severity=~"warning|critical"`},
		ResolveAfter: 2,
		SyncSilences: true,
		Concurrency:  2,
	}, &AlertmanagerClient{HTTP: amServer.Client()}, listener, client, inventory, logger)

	p.now = func() time.Time { return time.Unix(1700000000, 0) }

	return &env{icinga: icinga, am: am, poller: p}
}

// alertServices returns the alert services by alertname
func (e *env) alertServices(t *testing.T) map[string]map[string]any {
	t.Helper()

	e.icinga.mu.Lock()
	defer e.icinga.mu.Unlock()

	result := map[string]map[string]any{}

	for name, attrs := range e.icinga.services {
		vars, _ := attrs["vars"].(map[string]any)
		if alertname, ok := vars["label_alertname"].(string); ok {
			result[alertname] = attrs
			result[alertname]["full_name"] = name
		}
	}

	return result
}

func (e *env) results(name string) int {
	e.icinga.mu.Lock()
	defer e.icinga.mu.Unlock()

	return e.icinga.results[name]
}

func (e *env) health(t *testing.T) (float64, string) {
	t.Helper()

	e.icinga.mu.Lock()
	defer e.icinga.mu.Unlock()

	attrs, ok := e.icinga.services["xraydmz2!alertmanager"]
	if !ok {
		t.Fatalf("no health service; services: %v", e.icinga.services)
	}

	cr, _ := attrs["last_check_result"].(map[string]any)

	return attrs["state"].(float64), fmt.Sprint(cr["output"])
}

func TestPoll(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	quota := amAlert("ResourceQuota", "warning")
	quota.Labels["project"] = "p-q2v7w"

	e.am.alerts = []GettableAlert{
		amAlert("PodCrashLooping", "critical"),
		amAlert("PodPending", "warning", "silence-1"),
		quota,
	}
	// The target's labels override the alert's own
	e.am.alerts[0].Labels["cluster"] = "wrong"
	e.am.silences = []Silence{{ID: "silence-1", CreatedBy: "alice", Comment: "maintenance", EndsAt: time.Unix(1700003600, 0)}}
	e.am.silences[0].Status.State = "active"

	e.poller.Poll(ctx)

	q := e.am.queries[0]
	if q.Get("active") != "true" || q.Get("silenced") != "true" || q.Get("inhibited") != "false" ||
		strings.Join(q["filter"], " ") != `severity=~"warning|critical" namespace="default"` {
		t.Errorf("unexpected query %v", q)
	}

	services := e.alertServices(t)
	if len(services) != 3 {
		t.Fatalf("want 3 alert services, got %v", services)
	}

	// The project ID label puts the alert on the project host; vars.alertmanager.labels are added
	quotaVars, _ := services["ResourceQuota"]["vars"].(map[string]any)
	if services["ResourceQuota"]["host_name"] != "xraydmz2-system" || quotaVars["label_env"] != "prod" {
		t.Errorf("unexpected ResourceQuota service %v", services["ResourceQuota"])
	}

	crash := services["PodCrashLooping"]
	if crash["host_name"] != "xraydmz2" || crash["state"] != 2.0 {
		t.Errorf("unexpected PodCrashLooping service %v", crash)
	}

	if services["PodPending"]["state"] != 1.0 {
		t.Errorf("unexpected PodPending service %v", services["PodPending"])
	}

	if state, output := e.health(t); state != 0 || !strings.Contains(output, "3 active alerts (1 silenced)") {
		t.Errorf("unexpected health %v %q", state, output)
	}

	if len(e.icinga.downtimes) != 1 {
		t.Fatalf("want 1 downtime, got %v", e.icinga.downtimes)
	}

	for _, d := range e.icinga.downtimes {
		if d.Author != "alertmanager-icinga-bridge/unittest" || d.EndTime != 1700003600 ||
			!strings.Contains(d.Comment, "(silence silence-1) by alice: maintenance") ||
			d.HostName+"!"+d.ServiceName != services["PodPending"]["full_name"] {
			t.Errorf("unexpected downtime %+v", d)
		}
	}

	crashName := crash["full_name"].(string)
	pendingName := services["PodPending"]["full_name"].(string)

	// Nothing changed: no new results for the alert services, no new downtimes
	e.poller.Poll(ctx)

	if e.results(crashName) != 1 || e.results(pendingName) != 1 {
		t.Errorf("unchanged alerts must not be resubmitted, got %d and %d", e.results(crashName), e.results(pendingName))
	}

	if len(e.icinga.downtimes) != 1 {
		t.Errorf("want 1 downtime, got %v", e.icinga.downtimes)
	}

	// PodCrashLooping is gone, the silence expired
	e.am.alerts = []GettableAlert{amAlert("PodPending", "warning"), quota}
	e.am.silences = nil

	e.poller.Poll(ctx)

	if len(e.icinga.downtimes) != 0 {
		t.Errorf("the downtime of the expired silence must be removed, got %v", e.icinga.downtimes)
	}

	if state := e.alertServices(t)["PodCrashLooping"]["state"]; state != 2.0 {
		t.Errorf("must not resolve after one missing poll, got state %v", state)
	}

	e.poller.Poll(ctx)

	crash = e.alertServices(t)["PodCrashLooping"]
	if crash["state"] != 0.0 || !strings.Contains(fmt.Sprint(crash["last_check_result"]), "no longer active") {
		t.Errorf("must be resolved after two missing polls, got %v", crash)
	}
}

func TestPoll_AlertmanagerDown(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	e.am.alerts = []GettableAlert{amAlert("PodCrashLooping", "critical")}
	e.poller.Poll(ctx)

	e.am.down = true

	for range 3 {
		e.poller.Poll(ctx)
	}

	if state := e.alertServices(t)["PodCrashLooping"]["state"]; state != 2.0 {
		t.Errorf("nothing may be resolved while the Alertmanager is down, got state %v", state)
	}

	if state, output := e.health(t); state != 2 || !strings.Contains(output, "cannot be polled") {
		t.Errorf("unexpected health %v %q", state, output)
	}

	e.icinga.mu.Lock()
	vars := e.icinga.services["xraydmz2!alertmanager"]["vars"].(map[string]any)
	e.icinga.mu.Unlock()

	if vars["bridge_kind"] != "alertmanager" || vars["dummy_state"] != 3.0 {
		t.Errorf("unexpected health service vars %v", vars)
	}
}

// method returns the HTTP method, honouring X-HTTP-Method-Override
func method(r *http.Request) string {
	if m := r.Header.Get("X-HTTP-Method-Override"); m != "" {
		return m
	}

	return r.Method
}

func TestPoll_OneServicePerAlertname(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	pod := func(name, severity string, silencedBy ...string) GettableAlert {
		a := amAlert("KubePodCrashLooping", severity, silencedBy...)
		a.Labels["pod"] = name
		a.Fingerprint = "fp-" + name
		a.Annotations["message"] = "Pod " + name + " is crash looping"

		return a
	}

	e.am.alerts = []GettableAlert{pod("web", "warning"), pod("api", "critical", "silence-1")}
	e.am.silences = []Silence{{ID: "silence-1", CreatedBy: "alice", Comment: "known", EndsAt: time.Unix(1700003600, 0)}}
	e.am.silences[0].Status.State = "active"

	e.poller.Poll(ctx)

	services := e.alertServices(t)
	if len(services) != 1 {
		t.Fatalf("want one service, got %v", services)
	}

	svc := services["KubePodCrashLooping"]
	name := svc["full_name"].(string)
	vars := svc["vars"].(map[string]any)

	// The silenced CRITICAL alert does not count while another one is not silenced
	if name != "xraydmz2!KubePodCrashLooping" || svc["state"] != 1.0 || len(vars["alerts"].(map[string]any)) != 2 {
		t.Errorf("unexpected service %v", svc)
	}

	if len(e.icinga.downtimes) != 0 {
		t.Errorf("no downtime while not all alerts are silenced, got %v", e.icinga.downtimes)
	}

	// Unchanged: nothing is resubmitted
	e.poller.Poll(ctx)

	if e.results(name) != 1 {
		t.Errorf("want 1 result, got %d", e.results(name))
	}

	// All silenced: a downtime
	e.am.alerts = []GettableAlert{pod("web", "warning", "silence-1"), pod("api", "critical", "silence-1")}
	e.poller.Poll(ctx)

	if len(e.icinga.downtimes) != 1 {
		t.Errorf("want a downtime when all alerts are silenced, got %v", e.icinga.downtimes)
	}

	// One alert left: the service shrinks, it is not resolved
	e.am.alerts = []GettableAlert{pod("web", "warning")}
	e.am.silences = nil
	e.poller.Poll(ctx)

	svc = e.alertServices(t)["KubePodCrashLooping"]
	if svc["state"] != 1.0 || len(svc["vars"].(map[string]any)["alerts"].(map[string]any)) != 1 || len(e.icinga.downtimes) != 0 {
		t.Errorf("unexpected service %v, downtimes %v", svc, e.icinga.downtimes)
	}

	// All gone: resolved after two polls, and the alerts are forgotten
	e.am.alerts = nil
	e.poller.Poll(ctx)
	e.poller.Poll(ctx)

	svc = e.alertServices(t)["KubePodCrashLooping"]
	if svc["state"] != 0.0 || len(svc["vars"].(map[string]any)["alerts"].(map[string]any)) != 0 {
		t.Errorf("want OK without alerts, got %v", svc)
	}
}

func TestAlertmanagerClient_UserAgent(t *testing.T) {
	var got string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("User-Agent")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer ts.Close()

	c := &AlertmanagerClient{HTTP: ts.Client(), UserAgent: "alertmanager-icinga-bridge/0.6.2 (id k8s)"}
	if _, err := c.Alerts(context.Background(), ts.URL, nil, ""); err != nil {
		t.Fatal(err)
	}

	if got != "alertmanager-icinga-bridge/0.6.2 (id k8s)" {
		t.Fatalf("unexpected user agent %q", got)
	}
}
