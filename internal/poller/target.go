// SPDX-License-Identifier: BSD-3-Clause

package poller

import "github.com/NETWAYS/alertmanager-icinga-bridge/internal/hosts"

// Target is an Alertmanager whose active alerts are polled: the vars.alertmanager
// of a cluster host
type Target struct {
	// Name is the cluster name
	Name string
	// Host is the cluster host, which gets the health service
	Host string
	// URL is the base URL of the Alertmanager, e.g. https://alertmanager.xraydmz2.prod.example.com
	URL string
	// Labels are set on every alert of this Alertmanager (overriding the alert's own
	// values) and identify the services that belong to it; they include the cluster label.
	Labels map[string]string
	// Filter holds additional Alertmanager matchers, e.g. severity=~"warning|critical".
	Filter []string
	// Receiver is a regular expression for the receivers of the alerts to poll;
	// it overrides --poll-receiver.
	Receiver *string
}

// targetsOf returns the Alertmanagers of the cluster hosts
func targetsOf(clusters []hosts.Cluster) []Target {
	targets := make([]Target, 0, len(clusters))

	for _, c := range clusters {
		if c.Alertmanager == nil {
			continue
		}

		targets = append(targets, Target{
			Name:     c.Name,
			Host:     c.Host,
			URL:      c.Alertmanager.URL,
			Labels:   c.Alertmanager.Labels,
			Filter:   c.Alertmanager.Filter,
			Receiver: c.Alertmanager.Receiver,
		})
	}

	return targets
}
