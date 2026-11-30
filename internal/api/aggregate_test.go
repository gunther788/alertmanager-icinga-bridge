// SPDX-License-Identifier: BSD-3-Clause

package api

import (
	"context"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/icinga2"
)

func TestAggregate(t *testing.T) {
	base := Plan{HostName: "h", ServiceName: "KubePodCrashLooping"}

	if got := Aggregate(base, nil, "Resolved"); got.ExitStatus != icinga2.ExitStatusOK || got.PluginOutput != "Resolved" {
		t.Errorf("without alerts: want OK, got %v %q", got.ExitStatus, got.PluginOutput)
	}

	one := map[string]Instance{"a": {State: icinga2.ExitStatusWarning, Text: "Pod web is crash looping"}}
	if got := Aggregate(base, one, ""); got.ExitStatus != icinga2.ExitStatusWarning || got.PluginOutput != "Pod web is crash looping" {
		t.Errorf("one alert: got %v %q", got.ExitStatus, got.PluginOutput)
	}

	several := map[string]Instance{
		"a": {State: icinga2.ExitStatusWarning, Text: "Pod web is crash looping"},
		"b": {State: icinga2.ExitStatusCritical, Text: "Pod api is crash looping"},
		"c": {State: icinga2.ExitStatusUnknown, Text: "Pod db is crash looping"},
		"d": {State: icinga2.ExitStatusCritical, Text: "Pod old is crash looping", SilencedBy: []string{"s1"}},
	}

	got := Aggregate(base, several, "")
	want := "Pod api is crash looping (+3 more)\n" +
		"[CRITICAL] Pod api is crash looping\n" +
		"[UNKNOWN] Pod db is crash looping\n" +
		"[WARNING] Pod web is crash looping\n" +
		"[CRITICAL] Pod old is crash looping (silenced)"

	if got.ExitStatus != icinga2.ExitStatusCritical || got.PluginOutput != want {
		t.Errorf("several alerts: got %v\n%s", got.ExitStatus, got.PluginOutput)
	}

	// The state comes from the alerts that are not silenced, unless all are
	silenced := map[string]Instance{
		"a": {State: icinga2.ExitStatusWarning, Text: "w"},
		"b": {State: icinga2.ExitStatusCritical, Text: "c", SilencedBy: []string{"s1"}},
	}
	if got := Aggregate(base, silenced, ""); got.ExitStatus != icinga2.ExitStatusWarning {
		t.Errorf("want WARNING from the alert that is not silenced, got %v", got.ExitStatus)
	}

	delete(silenced, "a")

	if got := Aggregate(base, silenced, ""); got.ExitStatus != icinga2.ExitStatusCritical {
		t.Errorf("all silenced: want CRITICAL, got %v", got.ExitStatus)
	}
}

func TestRepresentative(t *testing.T) {
	rep := representative(map[string]Instance{
		"a": {State: 1, Labels: map[string]string{"alertname": "X", "namespace": "default", "pod": "web"}, Annotations: map[string]string{"summary": "S", "description": "web"}, GeneratorURL: "u1"},
		"b": {State: 2, Labels: map[string]string{"alertname": "X", "namespace": "default", "pod": "api"}, Annotations: map[string]string{"summary": "S", "description": "api"}, GeneratorURL: "u2"},
	})

	if !reflect.DeepEqual(rep.Labels, map[string]string{"alertname": "X", "namespace": "default"}) ||
		!reflect.DeepEqual(rep.Annotations, map[string]string{"summary": "S"}) || rep.GeneratorURL != "u2" {
		t.Errorf("unexpected %+v", rep)
	}
}

func podAlert(status, pod, severity string) Alert {
	return Alert{
		Status:      status,
		Fingerprint: "fp-" + pod,
		Labels: map[string]string{
			"alertname": "KubePodCrashLooping", "severity": severity, "cluster": "xraydmz2",
			"namespace": "default", "pod": pod,
		},
		Annotations: map[string]string{
			"summary":     "Pod is crash looping.",
			"description": "Pod default/" + pod + " is crash looping on cluster .",
		},
	}
}

func TestManageIcingaResults_OneServicePerAlertname(t *testing.T) {
	icinga := newFakeIcinga()
	icinga.hosts["xraydmz2"] = map[string]any{"name": "xraydmz2"}

	ts := httptest.NewServer(icinga)
	defer ts.Close()

	l := newHostListener(t, ts)
	l.pluginOutputGetter = AnnotationsGetter{"description", "message"}
	l.notesTextGetter = AnnotationsGetter{"summary", "description"}

	ctx := context.Background()
	send := func(alerts ...Alert) {
		t.Helper()

		if err := l.manageIcingaResults(ctx, WebhookPayload{Alerts: alerts}); err != nil {
			t.Fatal(err)
		}
	}

	service := func() (map[string]any, map[string]any) {
		svc := icinga.services["xraydmz2!KubePodCrashLooping"]
		vars, _ := svc["vars"].(map[string]any)

		return svc, vars
	}

	// Two notifications (e.g. two Alertmanager groups), one alert each
	send(podAlert("firing", "web", "warning"))
	send(podAlert("firing", "api", "critical"))

	if len(icinga.services) != 1 {
		t.Fatalf("want one service, got %v", icinga.services)
	}

	svc, vars := service()

	last := icinga.results[len(icinga.results)-1]
	if last["exit_status"] != 2.0 || !strings.HasPrefix(last["plugin_output"].(string), "Pod default/api is crash looping on cluster xraydmz2. (+1 more)") {
		t.Errorf("unexpected result %v", last)
	}

	if alerts, _ := vars["alerts"].(map[string]any); len(alerts) != 2 {
		t.Errorf("want 2 alerts in vars.alerts, got %v", vars["alerts"])
	}

	if _, ok := vars["label_pod"]; ok || vars["label_namespace"] != "default" || svc["notes"] != "Pod is crash looping." {
		t.Errorf("only shared labels and the summary must be on the service, got %v, notes %q", vars, svc["notes"])
	}

	// One resolves: the other one decides
	send(podAlert("resolved", "api", "critical"))

	last = icinga.results[len(icinga.results)-1]
	if last["exit_status"] != 1.0 || last["plugin_output"] != "Pod default/web is crash looping on cluster xraydmz2." {
		t.Errorf("unexpected result %v", last)
	}

	if _, vars = service(); vars["label_pod"] != "web" {
		t.Errorf("with one alert left, its labels are on the service, got %v", vars)
	}

	// The last one resolves: OK, no alerts left
	send(podAlert("resolved", "web", "warning"))

	last = icinga.results[len(icinga.results)-1]
	if _, vars = service(); last["exit_status"] != 0.0 || len(vars["alerts"].(map[string]any)) != 0 {
		t.Errorf("want OK without alerts, got %v and %v", last, vars["alerts"])
	}

	// A resolved alert without a service creates none
	send(func() Alert { a := podAlert("resolved", "x", "warning"); a.Labels["alertname"] = "Gone"; return a }())

	if len(icinga.services) != 1 {
		t.Errorf("no service for an alert that only resolves, got %v", icinga.services)
	}
}
