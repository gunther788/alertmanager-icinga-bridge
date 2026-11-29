// SPDX-License-Identifier: BSD-3-Clause

// Package hosts keeps an inventory of the Icinga hosts that alerts are attached
// to. The hosts (and the dependencies between them) are managed outside the
// bridge; it reads them from Icinga by their custom variables:
//
//	object Host "xraydmz2" {                  // cluster host
//	  vars.cluster = "xraydmz2"
//	  vars.alertmanager = {                   // optional: poll this Alertmanager
//	    url = "https://alertmanager.xraydmz2.prod.example.com"
//	    labels = { env = "prod" }             // optional
//	    filter = [ "severity=~\"warning|critical\"" ] // optional
//	    receiver = "icinga"                   // optional
//	  }
//	}
//
//	object Host "xraydmz2-system" {           // project host
//	  vars.cluster = "xraydmz2"
//	  vars.project = "system"                 // readable name
//	  vars.project_id = "p-q2v7w"             // Rancher project ID(s): string or array
//	}
package hosts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/icinga2"
)

// Host variables read by the inventory
const (
	VarCluster      = "cluster"
	VarProject      = "project"
	VarProjectID    = "project_id"
	VarAlertmanager = "alertmanager"
	// VarBridgeUUID holds the ID of the bridge instance on the services it creates.
	VarBridgeUUID = "bridge_uuid"
)

// ErrNotLoaded is returned until the inventory was read from Icinga once.
var ErrNotLoaded = errors.New("the host inventory has not been read from Icinga yet")

// Alertmanager is the Alertmanager of a cluster host (vars.alertmanager)
type Alertmanager struct {
	URL string
	// Labels are set on every polled alert; they always include the cluster label.
	Labels   map[string]string
	Filter   []string
	Receiver *string
}

// Cluster is a cluster host
type Cluster struct {
	// Name of the cluster (vars.cluster)
	Name string
	// Host is the Icinga host name
	Host string
	// Alertmanager to poll, nil if none is configured
	Alertmanager *Alertmanager
}

// HostLister is the part of the Icinga client the inventory needs
type HostLister interface {
	GetHosts(ctx context.Context, filter icinga2.QueryFilter) ([]icinga2.Host, error)
}

// Config configures the inventory
type Config struct {
	// ClusterLabel and ProjectLabel are the alert labels matched against the hosts
	ClusterLabel string
	ProjectLabel string
}

// Inventory maps alert labels to Icinga hosts
type Inventory struct {
	cfg    Config
	client HostLister
	logger *slog.Logger

	mu       sync.RWMutex
	loaded   bool
	clusters map[string]Cluster
	// projects maps cluster -> project ID or readable name -> host
	projects map[string]map[string]string

	trigger chan struct{}
	ready   chan struct{}
}

// NewInventory returns an empty inventory; call Refresh or Run to load it.
func NewInventory(cfg Config, client HostLister, logger *slog.Logger) *Inventory {
	return &Inventory{
		cfg:      cfg,
		client:   client,
		logger:   logger,
		clusters: map[string]Cluster{},
		projects: map[string]map[string]string{},
		trigger:  make(chan struct{}, 1),
		ready:    make(chan struct{}),
	}
}

// Ready is closed once the inventory was read from Icinga.
func (i *Inventory) Ready() <-chan struct{} {
	return i.ready
}

// Run refreshes the inventory every interval and whenever Trigger is called.
// It returns when the context is cancelled.
func (i *Inventory) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	retry := time.NewTimer(0)
	defer retry.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-i.trigger:
		case <-retry.C:
		}

		err := i.Refresh(ctx)
		if err != nil {
			i.logger.Error("Could not read the hosts from Icinga", "component", "hosts", "error", err.Error())

			// Retry soon until the first refresh succeeded
			if !i.Loaded() {
				retry.Reset(10 * time.Second)
			}
		}
	}
}

// Trigger asks Run for a refresh, e.g. on SIGHUP.
func (i *Inventory) Trigger() {
	select {
	case i.trigger <- struct{}{}:
	default:
	}
}

// Loaded reports whether the inventory was read from Icinga at least once.
func (i *Inventory) Loaded() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()

	return i.loaded
}

// Refresh reads the cluster and project hosts from Icinga.
func (i *Inventory) Refresh(ctx context.Context) error {
	list, err := i.client.GetHosts(ctx, icinga2.QueryFilter{
		Filter: fmt.Sprintf(`typeof(host.vars.%[1]s) == String && host.vars.%[1]s != ""`, VarCluster),
		Attrs:  []string{"name", "vars"},
	})
	if err != nil {
		return err
	}

	// Sorted by name, so duplicates are resolved the same way every time
	sort.Slice(list, func(a, b int) bool { return list[a].Name < list[b].Name })

	clusters := map[string]Cluster{}
	projects := map[string]map[string]string{}

	for _, h := range list {
		cluster, _ := h.Vars[VarCluster].(string)
		project, _ := h.Vars[VarProject].(string)

		if project == "" {
			i.addCluster(clusters, h, cluster)
			continue
		}

		if projects[cluster] == nil {
			projects[cluster] = map[string]string{}
		}

		for _, key := range append([]string{project}, stringList(h.Vars[VarProjectID])...) {
			if other, ok := projects[cluster][key]; ok && other != h.Name {
				i.logger.Warn("Several hosts have the same cluster and project, using the first one", "component", "hosts",
					"cluster", cluster, "project", key, "hosts", []string{other, h.Name})

				continue
			}

			projects[cluster][key] = h.Name
		}
	}

	i.mu.Lock()
	first := !i.loaded
	i.clusters = clusters
	i.projects = projects
	i.loaded = true
	i.mu.Unlock()

	if first {
		close(i.ready)
	}

	if len(list) == 0 {
		i.logger.Warn("Found no hosts with vars.cluster in Icinga: check the hosts and the API user's permissions", "component", "hosts")
	} else {
		i.logger.Debug("Read hosts from Icinga", "component", "hosts", "clusters", len(clusters), "hosts", len(list))
	}

	return nil
}

// HostFor returns the host for alerts with these labels: the project host matching the
// cluster and project labels (Rancher project ID or readable name), else the cluster host.
// It returns false if there is no such host.
func (i *Inventory) HostFor(labels map[string]string) (string, bool, error) {
	i.mu.RLock()
	defer i.mu.RUnlock()

	if !i.loaded {
		return "", false, ErrNotLoaded
	}

	cluster := labels[i.cfg.ClusterLabel]
	if cluster == "" {
		return "", false, nil
	}

	if project := labels[i.cfg.ProjectLabel]; project != "" {
		if host, ok := i.projects[cluster][project]; ok {
			return host, true, nil
		}
	}

	c, ok := i.clusters[cluster]

	return c.Host, ok, nil
}

// Clusters returns the cluster hosts, sorted by cluster name.
func (i *Inventory) Clusters() []Cluster {
	i.mu.RLock()
	defer i.mu.RUnlock()

	result := make([]Cluster, 0, len(i.clusters))
	for _, c := range i.clusters {
		result = append(result, c)
	}

	sort.Slice(result, func(a, b int) bool { return result[a].Name < result[b].Name })

	return result
}

func (i *Inventory) addCluster(clusters map[string]Cluster, h icinga2.Host, cluster string) {
	if other, ok := clusters[cluster]; ok {
		i.logger.Warn("Several hosts are the host of the same cluster, using the first one", "component", "hosts",
			"cluster", cluster, "hosts", []string{other.Host, h.Name})

		return
	}

	c := Cluster{Name: cluster, Host: h.Name}

	if raw, ok := h.Vars[VarAlertmanager]; ok {
		am, err := parseAlertmanager(raw, i.cfg.ClusterLabel, cluster)
		if err != nil {
			i.logger.Warn("Ignoring invalid vars.alertmanager", "component", "hosts", "host", h.Name, "error", err.Error())
		} else {
			c.Alertmanager = am
		}
	}

	clusters[cluster] = c
}

// parseAlertmanager reads vars.alertmanager
func parseAlertmanager(raw any, clusterLabel, cluster string) (*Alertmanager, error) {
	dict, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("not a dictionary")
	}

	rawURL, _ := dict["url"].(string)
	u, err := url.Parse(rawURL)

	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("url %q is not an http(s) URL", rawURL)
	}

	am := &Alertmanager{
		URL:    strings.TrimRight(rawURL, "/"),
		Labels: map[string]string{},
		Filter: stringList(dict["filter"]),
	}

	if labels, ok := dict["labels"].(map[string]any); ok {
		for k, v := range labels {
			s, isString := v.(string)
			if !isString {
				return nil, fmt.Errorf("label %q is not a string", k)
			}

			am.Labels[k] = s
		}
	}

	// The cluster label always comes from the host
	am.Labels[clusterLabel] = cluster

	if receiver, ok := dict["receiver"].(string); ok {
		am.Receiver = &receiver
	}

	return am, nil
}

// stringList reads a string or an array of strings
func stringList(v any) []string {
	switch val := v.(type) {
	case string:
		if val == "" {
			return nil
		}

		return []string{val}
	case []any:
		result := make([]string, 0, len(val))

		for _, item := range val {
			if s, ok := item.(string); ok && s != "" {
				result = append(result, s)
			}
		}

		return result
	}

	return nil
}
