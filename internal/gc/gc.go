// SPDX-License-Identifier: BSD-3-Clause

// Package gc provides the garbage collector that handles cleanup at the Icinga API
package gc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"time"

	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/config"
	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/hosts"
	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/icinga2"
)

// GarbageCollector handles regular synchronization with Icinga
type GarbageCollector struct {
	mutex        sync.Mutex
	running      bool
	serviceQuery icinga2.QueryFilter
	serviceName  string
	now          func() time.Time
	config       *config.Config
	logger       *slog.Logger
	icingaClient *icinga2.Client
}

// NewGarbageCollector returns a new GarbageCollector based on the configuration
func NewGarbageCollector(config *config.Config, logger *slog.Logger, icingaClient *icinga2.Client) *GarbageCollector {
	s := &GarbageCollector{
		config:       config,
		logger:       logger,
		icingaClient: icingaClient,
		serviceQuery: icinga2.QueryFilter{
			Filter: fmt.Sprintf(`service.vars.bridge_uuid == "%s"`, config.ID),
		},
		serviceName: fmt.Sprintf("%s!%s", config.IcingaHostname, config.HeartbeatService),
		now:         time.Now,
	}

	return s
}

// Start starts this Syncher
func (g *GarbageCollector) Start(ctx context.Context) {
	go func() {
		g.logger.Debug("Starting garbage collection", "component", "gc")
		g.start(ctx)
	}()
	go func() {
		g.logger.Debug("Starting heartbeat ticker", "component", "gc")
		g.heartbeat(ctx)
	}()
}

func (g *GarbageCollector) start(ctx context.Context) {
	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt)
	defer cancel()

	ticker := time.NewTicker(g.config.GCInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			g.logger.Info("GarbageCollector received shutdown", "component", "gc")
			return
		case <-ticker.C:
			g.mutex.Lock()

			if g.running {
				g.mutex.Unlock()
				g.logger.Warn("Previous sync still running", "component", "gc")

				continue
			}

			g.running = true
			g.mutex.Unlock()

			go func() {
				defer func() {
					g.mutex.Lock()
					g.running = false
					g.mutex.Unlock()
				}()

				ctxIcinga, cancelIcinga := context.WithTimeout(ctx, gcTimeout)
				defer cancelIcinga()

				g.collect(ctxIcinga)
			}()
		}
	}
}

// Timeout for one garbage collection run
const gcTimeout = 5 * time.Minute

// collect removes services that are no longer needed
func (g *GarbageCollector) collect(ctx context.Context) {
	g.logger.Debug("Removing services from Icinga", "component", "gc")

	services, errSvc := g.icingaClient.GetServices(ctx, g.serviceQuery)

	if errSvc != nil {
		g.logger.Error("Could not fetch services for removal from Icinga", "component", "gc", "error", errSvc.Error())
		return
	}

	for _, svc := range services {
		_, errSvcRemove := g.removeServiceIfRequired(ctx, svc)

		if errSvcRemove != nil {
			g.logger.Error("Could not remove service from Icinga", "component", "gc", "service", svc.Name, "error", errSvcRemove.Error())
		}
	}

	g.logger.Debug("Removed services from Icinga", "component", "gc")
}

func (g *GarbageCollector) heartbeat(ctx context.Context) {
	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt)
	defer cancel()

	ticker := time.NewTicker(g.config.HeartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			g.logger.Info("Heartbeat received shutdown", "component", "gc")
			return
		case <-ticker.C:
			g.logger.Debug("Sending heartbeat to Icinga", "component", "gc")

			ctxIcinga, cancelIcinga := context.WithTimeout(ctx, 20*time.Second)
			errBeat := g.sendHeartbeat(ctxIcinga)

			cancelIcinga()

			if errBeat != nil {
				// Skip this tick, we will try next time
				continue
			}

			g.logger.Info("Successfully sent heartbeat to Icinga", "component", "gc", "service", g.serviceName)
			g.logger.Debug("Sent heartbeat to Icinga", "component", "gc")
		}
	}
}

// sendHeartbeat submits the heartbeat result
func (g *GarbageCollector) sendHeartbeat(ctx context.Context) error {
	// Get the heartbeat service for the bridge host, creating it (and the host) if needed
	svc, errSvc := g.icingaClient.GetService(ctx, g.serviceName)

	if errors.Is(errSvc, icinga2.ErrNotFound) {
		errSvc = g.createBridgeObjects(ctx)
		if errSvc == nil {
			svc, errSvc = g.icingaClient.GetService(ctx, g.serviceName)
		}
	}

	if errSvc != nil {
		g.logger.Error("Could not fetch heartbeat service from Icinga", "component", "gc", "error", errSvc.Error())
		return errSvc
	}

	action := icinga2.Action{
		ExitStatus:   0,
		Filter:       fmt.Sprintf("host.name==%q && service.name==%q", svc.HostName, svc.Name),
		Type:         "Service",
		PluginOutput: fmt.Sprintf("alertmanager-icinga-bridge %s is running (last heartbeat at %s)", g.config.ID, time.Now().Format(time.RFC3339)),
	}

	errProcess := g.icingaClient.ProcessCheckResult(ctx, action)

	if errProcess != nil {
		g.logger.Error("Could not process-check-result for heartbeat", "component", "gc", "error", errProcess.Error())
		return errProcess
	}

	return nil
}

// Value of vars.bridge_kind for the heartbeat service; the garbage collection keeps it
const kindHeartbeat = "heartbeat"

// errNoBridgeHost is returned if --icinga-hostname does not exist in Icinga
var errNoBridgeHost = errors.New("the host does not exist in Icinga; create it (e.g. object Host \"alertmanager-bridge\" with check_command = \"dummy\")")

// createBridgeObjects creates the heartbeat service on the bridge's own host
// (--icinga-hostname), which has to exist. An existing service is not changed.
func (g *GarbageCollector) createBridgeObjects(ctx context.Context) error {
	_, errHost := g.icingaClient.GetHost(ctx, g.config.IcingaHostname)
	if errors.Is(errHost, icinga2.ErrNotFound) {
		errHost = errNoBridgeHost
	}

	if errHost != nil {
		return fmt.Errorf("could not create the heartbeat service on %s: %w", g.config.IcingaHostname, errHost)
	}

	// Without a heartbeat for three intervals, the dummy check reports CRITICAL
	interval := (3 * g.config.HeartbeatInterval).Seconds()

	errSvc := g.icingaClient.CreateService(ctx, icinga2.Service{
		Name:               g.config.HeartbeatService,
		HostName:           g.config.IcingaHostname,
		DisplayName:        g.config.HeartbeatService,
		CheckCommand:       "dummy",
		EnableActiveChecks: true,
		CheckInterval:      interval,
		RetryInterval:      interval,
		MaxCheckAttempts:   1,
		Templates:          g.config.IcingaTemplates,
		Vars: icinga2.Vars{
			hosts.VarBridgeUUID: g.config.ID,
			"bridge_kind":       kindHeartbeat,
			"dummy_state":       icinga2.ExitStatusCritical,
			"dummy_text":        "No heartbeat received from alertmanager-icinga-bridge " + g.config.ID,
		},
	})
	if errSvc != nil {
		return fmt.Errorf("could not create the heartbeat service %s: %w", g.serviceName, errSvc)
	}

	g.logger.Info("Created the heartbeat service", "component", "gc", "service", g.serviceName)

	return nil
}

// removeServiceIfRequired removes the given service if applicable and reports whether it was removed
func (g *GarbageCollector) removeServiceIfRequired(ctx context.Context, service icinga2.Service) (bool, error) {
	// A self-monitoring service under a previous name (e.g. "heartbeat" before it became "health")
	if kind, _ := service.Vars["bridge_kind"].(string); kind == kindHeartbeat && service.FullName() != g.serviceName {
		return g.removeService(ctx, service)
	}

	// Services that are not alerts (e.g. the health service of a polled Alertmanager)
	if kind, ok := service.Vars["bridge_kind"]; ok {
		g.logger.Debug("Skipping service that is not an alert", "component", "gc", "service", service.Name, "kind", kind)
		return false, nil
	}

	_, heartbeat := service.Vars["label_heartbeat"]

	if heartbeat && !service.HasDowntime() {
		g.logger.Debug("Skipping heartbeat and not downtimed service", "component", "gc", "service", service.Name)
		return false, nil
	}

	if service.State > 0 && !heartbeat {
		g.logger.Debug("Skipping not-OK services that are not heartbeats", "component", "gc", "service", service.Name)
		return false, nil
	}

	if isSkipableDueToAge(service, g.config.KeepFor) {
		g.logger.Debug("Skipping service with smaller age than keep_for", "component", "gc", "service", service.Name)
		return false, nil
	}

	return g.removeService(ctx, service)
}

// removeService deletes a service
func (g *GarbageCollector) removeService(ctx context.Context, service icinga2.Service) (bool, error) {
	svcName := service.FullName()
	errDel := g.icingaClient.DeleteService(ctx, svcName)

	if errDel != nil {
		g.logger.Error("Could not remove service", "component", "gc", "service", svcName, "error", errDel.Error())
		return false, fmt.Errorf("could not remove service: %w", errDel)
	}

	g.logger.Info("Successfully removed service from Icinga", "component", "gc", "service", svcName)

	return true, nil
}

// Values of vars.keep_for at or above this are nanoseconds, as written up to 0.3.1
// (in seconds, this would be more than 30000 years)
const keepForNanosecondsThreshold = 1e12

// keepForDuration converts vars.keep_for: seconds, or nanoseconds from older versions
func keepForDuration(val float64) time.Duration {
	if val >= keepForNanosecondsThreshold {
		return time.Duration(int64(val))
	}

	return time.Duration(val * float64(time.Second))
}

// isSkipableDueToAge figures out if we can skip this service
func isSkipableDueToAge(service icinga2.Service, defaultKeepFor time.Duration) bool {
	keepForValue, ok := service.Vars["keep_for"]

	if !ok {
		return false
	}

	var keepFor time.Duration

	switch val := keepForValue.(type) {
	case float64:
		keepFor = keepForDuration(val)
	default:
		keepFor = defaultKeepFor
	}

	lastChangeTimestampInNs := int64(service.LastStateChange * 1e9)
	serviceAge := time.Since(time.Unix(0, lastChangeTimestampInNs))

	//nolint: staticcheck
	if serviceAge <= keepFor {
		return true
	}

	return false
}
