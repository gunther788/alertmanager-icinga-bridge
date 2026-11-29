// SPDX-License-Identifier: BSD-3-Clause

package hosts

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"testing"

	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/icinga2"
)

type fakeLister struct {
	hosts  []icinga2.Host
	err    error
	filter icinga2.QueryFilter
}

func (f *fakeLister) GetHosts(_ context.Context, filter icinga2.QueryFilter) ([]icinga2.Host, error) {
	f.filter = filter

	return f.hosts, f.err
}

func newTestInventory(t *testing.T, hosts ...icinga2.Host) (*Inventory, *fakeLister) {
	t.Helper()

	lister := &fakeLister{hosts: hosts}
	inv := NewInventory(Config{ClusterLabel: "cluster", ProjectLabel: "project"}, lister, slog.New(slog.NewTextHandler(io.Discard, nil)))

	return inv, lister
}

func host(name string, vars icinga2.Vars) icinga2.Host {
	return icinga2.Host{Name: name, Vars: vars}
}

func TestHostFor(t *testing.T) {
	inv, lister := newTestInventory(t,
		host("xraydmz2", icinga2.Vars{"cluster": "xraydmz2"}),
		host("xraydmz2-system", icinga2.Vars{"cluster": "xraydmz2", "project": "system", "project_id": "p-q2v7w"}),
		host("xraydmz2-apps", icinga2.Vars{"cluster": "xraydmz2", "project": "apps", "project_id": []any{"p-aaaaa", "p-bbbbb"}}),
		host("xraydmz3-system", icinga2.Vars{"cluster": "xraydmz3", "project": "system", "project_id": "p-q2v7w"}),
	)

	if _, _, err := inv.HostFor(map[string]string{"cluster": "xraydmz2"}); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("want ErrNotLoaded before the first refresh, got %v", err)
	}

	if err := inv.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	if lister.filter.Filter != `typeof(host.vars.cluster) == String && host.vars.cluster != ""` ||
		!reflect.DeepEqual(lister.filter.Attrs, []string{"name", "vars"}) {
		t.Errorf("unexpected query %+v", lister.filter)
	}

	testCases := map[string]struct {
		labels   map[string]string
		wantHost string
		wantOK   bool
	}{
		"project ID":                       {map[string]string{"cluster": "xraydmz2", "project": "p-q2v7w"}, "xraydmz2-system", true},
		"readable project name":            {map[string]string{"cluster": "xraydmz2", "project": "system"}, "xraydmz2-system", true},
		"one of several project IDs":       {map[string]string{"cluster": "xraydmz2", "project": "p-bbbbb"}, "xraydmz2-apps", true},
		"same project ID in other cluster": {map[string]string{"cluster": "xraydmz3", "project": "p-q2v7w"}, "xraydmz3-system", true},
		"cluster-wide alert":               {map[string]string{"cluster": "xraydmz2"}, "xraydmz2", true},
		"project without a host":           {map[string]string{"cluster": "xraydmz2", "project": "p-zzzzz"}, "xraydmz2", true},
		"project host, no cluster host":    {map[string]string{"cluster": "xraydmz3"}, "", false},
		"unknown cluster":                  {map[string]string{"cluster": "other", "project": "p-q2v7w"}, "", false},
		"no cluster label":                 {map[string]string{"project": "p-q2v7w"}, "", false},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			got, ok, err := inv.HostFor(tc.labels)
			if err != nil || got != tc.wantHost || ok != tc.wantOK {
				t.Fatalf("want %q %v, got %q %v %v", tc.wantHost, tc.wantOK, got, ok, err)
			}
		})
	}
}

func TestClusters(t *testing.T) {
	inv, _ := newTestInventory(t,
		host("xraydmz2", icinga2.Vars{"cluster": "xraydmz2", "alertmanager": map[string]any{
			"url":      "https://alertmanager.xraydmz2.prod.example.com/",
			"labels":   map[string]any{"env": "prod", "cluster": "ignored"},
			"filter":   []any{`severity=~"warning|critical"`},
			"receiver": "icinga",
		}}),
		host("xraydmz3", icinga2.Vars{"cluster": "xraydmz3"}),
		host("broken", icinga2.Vars{"cluster": "broken", "alertmanager": map[string]any{"url": "alertmanager.example.com"}}),
		// A second host for the same cluster is ignored
		host("xraydmz2-old", icinga2.Vars{"cluster": "xraydmz2"}),
	)

	if err := inv.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	clusters := inv.Clusters()
	if len(clusters) != 3 {
		t.Fatalf("want 3 clusters, got %+v", clusters)
	}

	if clusters[0].Name != "broken" || clusters[0].Alertmanager != nil {
		t.Errorf("an invalid vars.alertmanager must be ignored, got %+v", clusters[0])
	}

	am := clusters[1].Alertmanager
	if clusters[1].Host != "xraydmz2" || am == nil {
		t.Fatalf("unexpected %+v", clusters[1])
	}

	if am.URL != "https://alertmanager.xraydmz2.prod.example.com" ||
		!reflect.DeepEqual(am.Labels, map[string]string{"cluster": "xraydmz2", "env": "prod"}) ||
		!reflect.DeepEqual(am.Filter, []string{`severity=~"warning|critical"`}) ||
		am.Receiver == nil || *am.Receiver != "icinga" {
		t.Errorf("unexpected Alertmanager %+v", am)
	}

	if clusters[2].Name != "xraydmz3" || clusters[2].Alertmanager != nil {
		t.Errorf("unexpected %+v", clusters[2])
	}
}

func TestRefresh_ErrorKeepsPreviousHosts(t *testing.T) {
	inv, lister := newTestInventory(t, host("xraydmz2", icinga2.Vars{"cluster": "xraydmz2"}))

	if err := inv.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	lister.err = errors.New("boom")

	if err := inv.Refresh(context.Background()); err == nil {
		t.Fatal("want the error")
	}

	if got, ok, _ := inv.HostFor(map[string]string{"cluster": "xraydmz2"}); !ok || got != "xraydmz2" {
		t.Fatalf("the previous hosts must be kept, got %q %v", got, ok)
	}
}
