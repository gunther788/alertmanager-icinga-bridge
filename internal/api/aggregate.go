// SPDX-License-Identifier: BSD-3-Clause

package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"

	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/icinga2"
)

// VarAlerts is the service variable holding the alerts of a service, by fingerprint
const VarAlerts = "alerts"

// Instance is one alert of a service. All alerts with the same alertname on a host share
// one service; vars.alerts holds them by fingerprint.
type Instance struct {
	State        icinga2.ExitStatus `json:"state"`
	Text         string             `json:"text"`
	Labels       map[string]string  `json:"labels,omitempty"`
	Annotations  map[string]string  `json:"annotations,omitempty"`
	GeneratorURL string             `json:"generator_url,omitempty"`
	// SilencedBy holds the IDs of the silences of a polled alert
	SilencedBy []string `json:"silenced_by,omitempty"`
}

// InstanceKey identifies an alert: its Alertmanager fingerprint, else a hash of its labels
func InstanceKey(alert *Alert) string {
	if alert.Fingerprint != "" {
		return alert.Fingerprint
	}

	hash := sha256.Sum256([]byte(mapToStableString(alert.Labels, nil)))

	return hex.EncodeToString(hash[:])[:16]
}

// InstanceOf returns the instance of a firing alert, as planned with PlanAlert
func (l *Listener) InstanceOf(alert *Alert, plan Plan) Instance {
	return Instance{
		State:        plan.ExitStatus,
		Text:         plan.PluginOutput,
		Labels:       alert.Labels,
		Annotations:  alert.Annotations,
		GeneratorURL: alert.GeneratorURL,
	}
}

// InstancesFromVars reads vars.alerts of a service
func InstancesFromVars(vars icinga2.Vars) map[string]Instance {
	instances := map[string]Instance{}

	raw, ok := vars[VarAlerts]
	if !ok || raw == nil {
		return instances
	}

	data, err := json.Marshal(raw)
	if err == nil {
		_ = json.Unmarshal(data, &instances)
	}

	return instances
}

// rank orders states by how bad they are: CRITICAL, UNKNOWN, WARNING, OK
func rank(state icinga2.ExitStatus) int {
	switch state {
	case icinga2.ExitStatusCritical:
		return 3
	case icinga2.ExitStatusUnknown:
		return 2
	case icinga2.ExitStatusWarning:
		return 1
	default:
		return 0
	}
}

// sortedInstances returns the keys with alerts that are not silenced first, then by state
// (worst first), text and key
func sortedInstances(instances map[string]Instance) []string {
	keys := make([]string, 0, len(instances))
	for k := range instances {
		keys = append(keys, k)
	}

	sort.Slice(keys, func(a, b int) bool {
		x, y := instances[keys[a]], instances[keys[b]]

		if sx, sy := len(x.SilencedBy) > 0, len(y.SilencedBy) > 0; sx != sy {
			return !sx
		}

		if rank(x.State) != rank(y.State) {
			return rank(x.State) > rank(y.State)
		}

		if x.Text != y.Text {
			return x.Text < y.Text
		}

		return keys[a] < keys[b]
	})

	return keys
}

// Aggregate sets the result of a service to that of its alerts: the worst state of the
// alerts that are not silenced (of all, if all are silenced), and the text of the worst one
// with a line per alert below. Without alerts, the service is OK with resolvedText.
func Aggregate(plan Plan, instances map[string]Instance, resolvedText string) Plan {
	plan.Instances = instances

	if len(instances) == 0 {
		plan.ExitStatus = icinga2.ExitStatusOK
		plan.PluginOutput = resolvedText

		return plan
	}

	keys := sortedInstances(instances)
	worst := instances[keys[0]]

	plan.ExitStatus = worst.State
	plan.PluginOutput = worst.Text

	if len(keys) == 1 {
		return plan
	}

	var b strings.Builder

	fmt.Fprintf(&b, "%s (+%d more)", worst.Text, len(keys)-1)

	for _, k := range keys {
		inst := instances[k]

		suffix := ""
		if len(inst.SilencedBy) > 0 {
			suffix = " (silenced)"
		}

		fmt.Fprintf(&b, "\n[%s] %s%s", inst.State, inst.Text, suffix)
	}

	plan.PluginOutput = b.String()

	return plan
}

// representative returns an alert with the labels and annotations all instances share, and
// the generator URL of the worst one, for the service's variables, notes and URLs
func representative(instances map[string]Instance) Alert {
	keys := sortedInstances(instances)
	first := instances[keys[0]]

	alert := Alert{
		Status:       alertStatusFiring,
		Labels:       maps.Clone(first.Labels),
		Annotations:  maps.Clone(first.Annotations),
		GeneratorURL: first.GeneratorURL,
	}

	for _, k := range keys[1:] {
		inst := instances[k]
		keepCommon(alert.Labels, inst.Labels)
		keepCommon(alert.Annotations, inst.Annotations)
	}

	if alert.Labels == nil {
		alert.Labels = map[string]string{}
	}

	return alert
}

// keepCommon removes the entries of m that other does not have with the same value
func keepCommon(m, other map[string]string) {
	for k, v := range m {
		if other[k] != v {
			delete(m, k)
		}
	}
}

// serviceLocks serializes the read-merge-write of vars.alerts per service
type serviceLocks struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func (s *serviceLocks) lock(name string) func() {
	s.mu.Lock()

	if s.locks == nil {
		s.locks = map[string]*sync.Mutex{}
	}

	m, ok := s.locks[name]
	if !ok {
		m = &sync.Mutex{}
		s.locks[name] = m
	}

	s.mu.Unlock()

	m.Lock()

	return m.Unlock
}
