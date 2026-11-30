// SPDX-License-Identifier: BSD-3-Clause

// Package api provides the HTTP handler that exposes the bride's HTTP API
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/config"
	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/icinga2"
)

var (
	errNotAMappingKey     = errors.New("key does meet the mappable pattern")
	errUnknownMappingType = errors.New("unknown type")
	mappingKeyPattern     = regexp.MustCompile("^icinga_([a-z]+)_(.*)$")
	serviceNamePattern    = regexp.MustCompile(`^[-+_.:,a-zA-Z0-9 %]{1,128}$`)
)

// Maximum number of bytes to accept as JSON. 100MB should be more than enough
const maxBytesToAccept = 100 << 20

// Listener represents the daemon's API
type Listener struct {
	mux                  http.Handler
	config               *config.Config
	logger               *slog.Logger
	icingaClient         *icinga2.Client
	inventory            HostLookup
	serviceNameValidator *regexp.Regexp
	locks                serviceLocks
	severityLevels       map[string]int
	notesTextGetter      AlertFieldGetter
	notesURLGetter       AlertFieldGetter
	pluginOutputGetter   AlertFieldGetter
	hostNameGetter       AlertFieldGetter
	hostCheckGetter      AlertFieldGetter
	zoneGetter           AlertFieldGetter
	templatesGetter      AlertFieldGetter
}

// HostLookup finds the Icinga host for alert labels; implemented by hosts.Inventory
type HostLookup interface {
	HostFor(labels map[string]string) (string, bool, error)
}

// Timeout for handling a single alert at the Icinga API
const alertTimeout = 20 * time.Second

// NewListener returns a new Listener based on the given configuration
func NewListener(config *config.Config, logger *slog.Logger, icingaClient *icinga2.Client) *Listener {
	l := &Listener{
		config:               config,
		logger:               logger,
		icingaClient:         icingaClient,
		serviceNameValidator: serviceNamePattern,
		notesTextGetter:      AnnotationsGetter(config.NotesTextAnnotations),
		notesURLGetter:       AnnotationsGetter(config.NotesURLAnnotations),
		hostNameGetter:       LabelsGetter(config.IcingaHostObjectLabels),
		hostCheckGetter:      LabelsGetter(config.IcingaHostCheckLabels),
		zoneGetter:           LabelsGetter(config.IcingaHostZoneLabels),
		templatesGetter:      LabelsGetter(config.IcingaHostTemplateLabels),
	}

	if config.PluginOutputByStates {
		l.pluginOutputGetter = AnnotationsPrefixGetter(config.PluginOutputAnnotations)
	} else {
		l.pluginOutputGetter = AnnotationsGetter(config.PluginOutputAnnotations)
	}

	l.severityLevels = map[string]int{
		"normal":   0,
		"warning":  1,
		"critical": 2,
	}

	for k, v := range config.CustomSeverityLevels {
		l.severityLevels[strings.ToLower(k)] = int(v)
	}

	mux := http.NewServeMux()
	// Register all handler functions here to have a central overview of the API
	mux.HandleFunc("GET /healthz", l.handleHealthy)
	mux.HandleFunc("POST /webhook", authHandler(l.handleIncomingAlert, config.BearerTokens...))

	l.mux = mux

	return l
}

// WithInventory lets the listener put alerts on the cluster and project hosts in Icinga
func (l *Listener) WithInventory(inventory HostLookup) *Listener {
	l.inventory = inventory

	return l
}

// Run starts the Listener
func (l *Listener) Run(ctx context.Context) error {
	server := &http.Server{
		Addr:        l.config.ListenAddr,
		Handler:     l.mux,
		ReadTimeout: 10 * time.Second,
		IdleTimeout: 30 * time.Second,
	}

	// We start ListenAndServe in a goroutine here so that
	// the main routine can handle the signals and defer the shutdown properly.
	go func() {
		l.logger.Info("Started Listener", "component", "listener", "port", l.config.ListenAddr)

		var errServe error

		if l.config.TLSCertPath != "" && l.config.TLSKeyPath != "" {
			l.logger.Info("Using TLS", "component", "listener", "key", l.config.TLSKeyPath, "cert", l.config.TLSCertPath)
			errServe = server.ListenAndServeTLS(l.config.TLSCertPath, l.config.TLSKeyPath)
		} else {
			errServe = server.ListenAndServe()
		}

		if !errors.Is(errServe, http.ErrServerClosed) {
			l.logger.Error("HTTP server error", "component", "listener", "error", errServe.Error())
		}

		l.logger.Info("Received Shutdown. Stopped serving new connections.", "component", "listener")
	}()

	// The signal channel will block until we registered signals are received.
	// We will then use a context with a timeout to shutdown the application gracefully.
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan

	ctxShutdown, shutdownCancel := context.WithTimeout(ctx, 20*time.Second)
	defer shutdownCancel()

	// We are using Shutdown() with a timeout to gracefully
	// shut down the server without interrupting any active connections.
	errShut := server.Shutdown(ctxShutdown)

	if errShut != nil {
		l.logger.Error("HTTP shutdown error", "component", "listener", "error", errShut.Error())
		return errShut
	}

	l.logger.Info("Completed shutdown", "component", "listener")

	return nil
}

// authHandler is a Middleware for handling authorization.
// We currently only need Bearer token authorization, since we don't have complex actions in the API.
func authHandler(f func(http.ResponseWriter, *http.Request), expectedTokens ...string) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Get the Authorization Header from the request
		authHeader := r.Header.Get("Authorization")

		scheme, receivedToken, found := strings.Cut(authHeader, " ")

		if !found || !strings.EqualFold(scheme, "Bearer") || receivedToken == "" {
			http.Error(w, "unauthorized. missing or malformed authorization header", http.StatusUnauthorized)
			return
		}

		if !validToken(receivedToken, expectedTokens) {
			http.Error(w, "unauthorized. invalid token", http.StatusUnauthorized)
			return
		}

		// Pass down the request to the next middleware or handler
		f(w, r)
	})
}

// validToken compares the token against all expected tokens in constant time
func validToken(received string, expected []string) bool {
	valid := false

	for _, token := range expected {
		if token != "" && subtle.ConstantTimeCompare([]byte(received), []byte(token)) == 1 {
			valid = true
		}
	}

	return valid
}

// Plan is the Icinga check result an alert maps to
type Plan struct {
	// HostName is the Icinga host of the result
	HostName string
	// ServiceName is the short service name; empty for host check results
	ServiceName string
	// DisplayName of the service
	DisplayName string
	// ExitStatus and PluginOutput of the result
	ExitStatus   icinga2.ExitStatus
	PluginOutput string
	// HostCheck is set for alerts that set the host check result (icinga_use_host_check)
	HostCheck bool
	// Heartbeat is set for alerts with a "heartbeat" label, which must be submitted every time
	Heartbeat bool
	// Instances are the alerts of the service (see Aggregate); stored in vars.alerts
	Instances map[string]Instance
}

// FullName returns the Icinga name of the checkable, "host!service" for services
func (p *Plan) FullName() string {
	if p.HostCheck {
		return p.HostName
	}

	return p.HostName + "!" + p.ServiceName
}

// PlanAlert computes the check result for an alert without changing anything in Icinga.
func (l *Listener) PlanAlert(_ context.Context, alert *Alert) (Plan, error) {
	displayName, ok := alert.Labels["alertname"]

	if !ok {
		l.logger.Warn("alert does not have label 'alertname'", "alert", alert)
	}

	hostName, useHostCheck, errHost := l.hostFor(alert)
	if errHost != nil {
		return Plan{}, errHost
	}

	// Get the exitcode of the alert
	exitCode := severityToExitCode(alert.Status, alert.Labels["severity"], l.severityLevels, useHostCheck)

	plan := Plan{
		HostName:  hostName,
		HostCheck: useHostCheck,
		// Get the Plugin Output from the first Annotation we find that has some data
		PluginOutput: withCluster(l.pluginOutputGetter.GetField(alert, exitCode), alert.Labels),
		ExitStatus:   exitCode,
		DisplayName:  displayName,
	}

	if useHostCheck {
		return plan, nil
	}

	_, plan.Heartbeat = alert.Labels["heartbeat"]

	// All alerts with the same alertname on a host share one service
	plan.ServiceName = displayName

	if !l.serviceNameValidator.MatchString(plan.ServiceName) {
		return plan, fmt.Errorf("service name '%v' does not match Icinga constraints", plan.ServiceName)
	}

	if l.config.DisplayNameAsServiceName {
		plan.DisplayName = plan.ServiceName
	}

	return plan, nil
}

// Lock serializes the changes to one service; call the returned function to unlock
func (l *Listener) Lock(fullName string) func() {
	return l.locks.lock(fullName)
}

// ApplyPlan creates or updates the service of a planned (and aggregated) result and submits
// the result. The caller holds Lock for the service.
func (l *Listener) ApplyPlan(ctx context.Context, plan Plan, alert *Alert) error {
	icingaAction := icinga2.Action{
		ExitStatus:   plan.ExitStatus,
		PluginOutput: plan.PluginOutput,
	}

	if plan.HostCheck { // nolint: nestif
		l.logger.Debug("Using host check for process-check-result", "component", "listener", "alert", alert)

		icingaAction.Filter = fmt.Sprintf("host.name==%q", plan.HostName)
		icingaAction.Type = "Host"
	} else {
		l.logger.Debug("Using service check for process-check-result", "component", "listener", "host", plan.HostName, "alert", alert)

		// The service's variables and notes come from what its alerts share
		rep := *alert
		if len(plan.Instances) > 0 {
			rep = representative(plan.Instances)
		}

		svc, errUpsert := l.updateOrCreateService(ctx, plan, rep)

		if errUpsert != nil {
			return errUpsert
		}

		// If we got an empty service object, the service was not
		// created, don't try to call process-check-result
		if svc.Name == "" {
			l.logger.Debug("Not processing resolved heartbeat alert", "component", "listener", "alertname", plan.DisplayName)

			return nil
		}

		// heartbeat alerts will use exit code OK since they always fire and the active check will set it to not OK
		if plan.Heartbeat {
			icingaAction.ExitStatus = icinga2.ExitStatusOK
		}

		icingaAction.Filter = fmt.Sprintf("host.name==%q && service.name==%q", svc.HostName, svc.Name)
		icingaAction.Type = "Service"
	}

	return l.icingaClient.ProcessCheckResult(ctx, icingaAction)
}

// handleHealthy handles health checks
func (l *Listener) handleHealthy(w http.ResponseWriter, _ *http.Request) {
	l.logger.Debug("Handling health check", "component", "listener")

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)

	fmt.Fprint(w, `{"status": "ok"}`)

	l.logger.Debug("Handled health check", "component", "listener")
}

// handleIncomingAlert handles the incoming alerts from the Alertmanager
func (l *Listener) handleIncomingAlert(w http.ResponseWriter, r *http.Request) {
	l.logger.Debug("Handling incoming alert", "component", "listener")

	// We're only reading a maximum just to be safe.
	body := http.MaxBytesReader(w, r.Body, maxBytesToAccept)

	var payload WebhookPayload

	errDecode := json.NewDecoder(body).Decode(&payload)

	if errDecode != nil {
		l.logger.Error("Received invalid JSON", "component", "listener", "error", errDecode.Error())
		http.Error(w, "invalid JSON:"+errDecode.Error(), http.StatusBadRequest)

		return
	}

	errManage := l.manageIcingaResults(r.Context(), payload)

	if errManage != nil {
		l.logger.Error("Could not manage Icinga results for incoming alert", "component", "listener", "error", errManage.Error())
		http.Error(w, "Could not manage Icinga results for incoming alert", http.StatusInternalServerError)

		return
	}

	w.WriteHeader(http.StatusOK)

	// Transform and handle with icingaClient
	l.logger.Debug("Handled incoming alert", "component", "listener")
}

// manageIcingaResults talks to the Icinga API to manage the results for the incoming alerts.
// Alerts for the same service are merged into it together. A failing service does not stop
// the others; all errors are returned together so that Alertmanager retries the notification.
func (l *Listener) manageIcingaResults(ctx context.Context, payload WebhookPayload) error {
	l.logger.Debug("Managing Icinga results", "component", "listener", "alerts", len(payload.Alerts))

	var errs []error

	groups := map[string][]planned{}
	order := []string{}

	for i := range payload.Alerts {
		alert := &payload.Alerts[i]

		plan, errPlan := l.PlanAlert(ctx, alert)
		if errPlan != nil {
			l.logger.Error("Could not handle alert", "component", "listener", "alertname", alert.Labels["alertname"], "labels", alert.Labels, "error", errPlan.Error())
			errs = append(errs, fmt.Errorf("alert %s: %w", alert.Labels["alertname"], errPlan))

			continue
		}

		name := plan.FullName()
		if _, ok := groups[name]; !ok {
			order = append(order, name)
		}

		groups[name] = append(groups[name], planned{plan: plan, alert: alert})
	}

	for _, name := range order {
		errGroup := l.applyWebhookGroup(ctx, name, groups[name])
		if errGroup != nil {
			alertname := groups[name][0].alert.Labels["alertname"]

			l.logger.Error("Could not handle alert", "component", "listener", "alertname", alertname, "service", name, "error", errGroup.Error())
			errs = append(errs, fmt.Errorf("alert %s: %w", alertname, errGroup))
		}
	}

	l.logger.Debug("Managed Icinga results", "component", "listener")

	return errors.Join(errs...)
}

// planned is an alert with its planned result
type planned struct {
	plan  Plan
	alert *Alert
}

// applyWebhookGroup merges the webhook alerts of one service into its vars.alerts
// (firing alerts are added or updated, resolved ones removed) and submits the result
func (l *Listener) applyWebhookGroup(ctx context.Context, name string, entries []planned) error {
	ctx, cancel := context.WithTimeout(ctx, alertTimeout)
	defer cancel()

	if entries[0].plan.HostCheck {
		for _, e := range entries {
			errApply := l.ApplyPlan(ctx, e.plan, e.alert)
			if errApply != nil {
				return errApply
			}
		}

		return nil
	}

	unlock := l.Lock(name)
	defer unlock()

	existing, errGet := l.icingaClient.GetService(ctx, name)
	if errGet != nil && !errors.Is(errGet, icinga2.ErrNotFound) {
		return fmt.Errorf("could not fetch service from Icinga: %w", errGet)
	}

	instances := InstancesFromVars(existing.Vars)

	var resolvedText string

	for _, e := range entries {
		key := InstanceKey(e.alert)

		if e.alert.Status == alertStatusResolved {
			delete(instances, key)

			resolvedText = e.plan.PluginOutput

			continue
		}

		instances[key] = l.InstanceOf(e.alert, e.plan)
	}

	// Nothing fires and there is nothing to resolve
	if errors.Is(errGet, icinga2.ErrNotFound) && len(instances) == 0 {
		return nil
	}

	last := entries[len(entries)-1]

	return l.ApplyPlan(ctx, Aggregate(last.plan, instances, resolvedText), last.alert)
}

// hostFor returns the Icinga host for an alert and whether it is an explicitly named
// host whose host check the alert may set. All hosts must exist in Icinga.
func (l *Listener) hostFor(alert *Alert) (string, bool, error) {
	// An explicitly named host (icinga_use_host) wins; it must exist beforehand
	if value := l.hostNameGetter.GetField(alert, 0); value != "" {
		useHostCheck, _ := strconv.ParseBool(l.hostCheckGetter.GetField(alert, 0))

		return value, useHostCheck, nil
	}

	// The project or cluster host, or --icinga-hostname if there is none
	if l.inventory != nil {
		hostName, ok, errHost := l.inventory.HostFor(alert.Labels)
		if errHost != nil {
			return "", false, errHost
		}

		if ok {
			return hostName, false, nil
		}
	}

	return l.config.IcingaHostname, false, nil
}

// updateOrCreateService either updates an existing service or creates a new service
func (l *Listener) updateOrCreateService(ctx context.Context, plan Plan, alert Alert) (icinga2.Service, error) {
	heartbeatInterval := time.Duration(-1)

	if val, ok := alert.Labels["heartbeat"]; ok {
		if alert.Status == alertStatusResolved {
			// Not processing resolved heartbeats
			return icinga2.Service{}, nil
		}

		interval, errParse := time.ParseDuration(val)

		if errParse != nil {
			return icinga2.Service{}, fmt.Errorf("unable to parse heartbeat interval: %w", errParse)
		}

		heartbeatInterval = interval
	}

	svc := l.prepareService(plan.HostName, plan.ServiceName, plan.DisplayName, alert, plan.ExitStatus, heartbeatInterval)
	svc.Vars[VarAlerts] = plan.Instances

	if plan.Instances == nil {
		svc.Vars[VarAlerts] = map[string]Instance{}
	}

	svcFullname := svc.FullName()

	existing, errGet := l.icingaClient.GetService(ctx, svcFullname)

	// There was an error, either no object or something went wrong
	if errGet != nil {
		if errors.Is(errGet, icinga2.ErrNotFound) {
			// No such object, we need to create one and then return
			l.logger.Debug("Creating new service for incoming alert", "component", "listener", "service", svcFullname)

			errCreate := l.icingaClient.CreateService(ctx, svc)

			if errCreate != nil {
				return svc, fmt.Errorf("unable to create service: %w", errCreate)
			}

			l.logger.Info("Successfully created service for incoming alert", "component", "listener", "service", svcFullname)

			return svc, nil
		}

		return svc, fmt.Errorf("update to fetch service status from Icinga: %w", errGet)
	}

	// Labels and annotations the alerts no longer share are cleared
	for k := range existing.Vars {
		if _, ok := svc.Vars[k]; !ok && (strings.HasPrefix(k, "label_") || strings.HasPrefix(k, "annotation_")) {
			svc.Vars[k] = nil
		}
	}

	// We got a service in Icinga that we can update
	// Templates needs to be ignored if the service is already created due to the Error:
	// Attribute 'templates' could not be set: Error: Attribute cannot be modified.
	svc.Templates = nil

	l.logger.Debug("Updating existing service for incoming alert", "component", "listener", "service", svcFullname)

	errUpdate := l.icingaClient.UpdateService(ctx, svc)

	if errUpdate != nil {
		return svc, fmt.Errorf("unable to update existing service: %w", errUpdate)
	}

	l.logger.Info("Successfully updated service for incoming alert", "component", "listener", "service", svcFullname)

	return svc, nil
}

// prepareService creates a service from the alert and other configured data
func (l *Listener) prepareService(hostName, serviceName, displayName string, alert Alert, status icinga2.ExitStatus, heartbeatInterval time.Duration) icinga2.Service {
	serviceVars := make(icinga2.Vars, 2+len(l.config.StaticServiceVars))

	serviceVars["bridge_uuid"] = l.config.ID
	// In seconds, like durations in Icinga
	serviceVars["keep_for"] = int64(l.config.KeepFor.Seconds())
	serviceVars = mapIcingaVariables(serviceVars, alert.Labels, "label_")
	serviceVars = mapIcingaVariables(serviceVars, alert.Annotations, "annotation_")
	// addStaticIcingaVariables merged the given map into the existing vars and does not override existing key
	for k, v := range l.config.StaticServiceVars {
		if _, ok := serviceVars[k]; !ok {
			serviceVars[k] = v
		}
	}

	svc := icinga2.Service{
		Name:               serviceName,
		DisplayName:        displayName,
		HostName:           hostName,
		CheckCommand:       l.config.CheckCommand,
		EnableActiveChecks: l.config.ActiveChecks,
		Notes:              withCluster(l.notesTextGetter.GetField(&alert, status), alert.Labels),
		ActionURL:          alert.GeneratorURL,
		NotesURL:           l.notesURLGetter.GetField(&alert, status),
		CheckInterval:      l.config.ChecksInterval.Seconds(),
		RetryInterval:      l.config.ChecksInterval.Seconds(),
		// We don't usually need soft states in Icinga, since the grace
		// periods are already managed by Prometheus/Alertmanager and relevant
		// config parameter defaults to 1, but is still tunable for other usecases
		MaxCheckAttempts: l.config.MaxCheckAttempts,
		Templates:        l.config.IcingaTemplates,
		Vars:             serviceVars,
	}

	if value := l.zoneGetter.GetField(&alert, status); value != "" {
		svc.Zone = value
	}

	if value := l.templatesGetter.GetField(&alert, status); value != "" {
		svc.Templates = append(svc.Templates, value)
	}

	// Check if this is a heartbeat service and adjust serviceData accordingly
	if heartbeatInterval.Seconds() > 0 {
		// Set dummy text to message annotation on alert
		svc.Vars["dummy_text"] = withCluster(l.pluginOutputGetter.GetField(&alert, status), alert.Labels)
		// Set exitStatus for missed heartbeat to Alert's severity
		svc.Vars["dummy_state"] = status
		// Add 10% onto requested check interval to allow some network latency for the check results
		svc.CheckInterval = heartbeatInterval.Seconds() * 1.1
		svc.RetryInterval = heartbeatInterval.Seconds() * 1.1
		// Enable active checks for heartbeat check
		svc.EnableActiveChecks = true
	}

	return svc
}

// emptyClusterPattern matches texts ending in "on cluster ." (with optional trailing
// whitespace): alert rules that reference a cluster label that is only added after
// the rule was evaluated (external labels, or the labels of a polled Alertmanager)
var emptyClusterPattern = regexp.MustCompile(`\bon cluster \.(\s*)$`)

// withCluster inserts the alert's cluster label into a text ending in "on cluster ."
func withCluster(text string, labels map[string]string) string {
	cluster := labels["cluster"]
	if cluster == "" {
		return text
	}

	return emptyClusterPattern.ReplaceAllLiteralString(text, "on cluster "+cluster+".")
}

// mapToStableString converts a map of alert labels to a string
// representation which is stable if the same map of alert labels is provided
// to subsequent calls of mapToStableString.
func mapToStableString(data map[string]string, excludes map[string]struct{}) string {
	pairs := make([]string, 0, len(data))
	for k, v := range data {
		if _, ok := excludes[k]; !ok {
			s := fmt.Sprintf("%s:%s ", k, v)
			pairs = append(pairs, s)
		}
	}

	sort.Strings(pairs)

	return strings.Join(pairs, "")
}

// severityToExitStatus computes an exit code which Icinga understands from
// an alert's status and severity label
func severityToExitCode(status string, severity string, severityLevels map[string]int, isHostCheck bool) icinga2.ExitStatus {
	// If it's a host check we only map firing to "down (1)" and resolved to "up (0)".
	// We're reusing the Warning/OK semantic here to keep things simple for now
	if isHostCheck {
		switch status {
		case alertStatusFiring:
			return icinga2.ExitStatusWarning
		case alertStatusResolved:
			return icinga2.ExitStatusOK
		default:
			return icinga2.ExitStatusWarning
		}
	}
	// Services are mapped depending on severity labels when the alert is firing
	switch status {
	case alertStatusFiring:
		code, ok := severityLevels[strings.ToLower(severity)]
		if !ok {
			return icinga2.ExitStatusUnknown
		}

		return icinga2.ExitStatus(code)
	case alertStatusResolved:
		return icinga2.ExitStatusOK
	default:
		return icinga2.ExitStatusUnknown
	}
}

func mapIcingaVariables(vars icinga2.Vars, labels map[string]string, prefix string) icinga2.Vars {
	for key, value := range labels {
		vars[prefix+key] = value

		subKey, subValue, err := mapIcingaVariable(key, value)

		if errors.Is(err, errNotAMappingKey) {
			continue
		}

		if err != nil {
			// Failed to map Icinga variable
			continue
		}

		vars[subKey] = subValue
	}

	return vars
}

func mapIcingaVariable(key, value string) (string, any, error) {
	matches := mappingKeyPattern.FindStringSubmatch(key)
	if len(matches) < 3 {
		return key, value, errNotAMappingKey
	}

	typ := matches[1]
	subKey := matches[2]

	switch typ {
	case "number":
		v, err := strconv.Atoi(value)

		if err != nil {
			return "", nil, err
		}

		return subKey, v, nil

	case "string":
		return subKey, value, nil
	}

	return "", nil, errUnknownMappingType
}
