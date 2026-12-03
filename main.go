// SPDX-License-Identifier: BSD-3-Clause

// Package main parses the CLI flags and starts the various components
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/api"
	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/config"
	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/gc"
	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/hosts"
	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/icinga2"
	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/poller"

	"github.com/alecthomas/kong"
)

var (
	// These get filled at build time with the proper values.
	version = "development"
	commit  = "HEAD"
)

// buildVersion creates a string that contains the executable's version
func buildVersion() string {
	result := version

	if commit != "" {
		result = fmt.Sprintf("%s\ncommit: %s", result, commit)
	}

	return result
}

func main() {
	var cli config.CLI
	// Create and parse CLI flags
	kong.Parse(&cli,
		kong.Name("alertmanager-icinga-bridge"),
		kong.Description(`The Alertmanager to Icinga bridge can receive alerts from the Prometheus Alertmanager's generic webhook receiver and creates Icinga Services for these alerts.`),
		kong.Vars{"version": buildVersion()},
	)

	// Central logger that we pass to the components
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cli.Loglevel}))
	slog.SetDefault(logger)

	cfg, errConfig := config.NewConfigFromCLI(&cli)

	if errConfig != nil {
		logger.Error("Could not load configuration", "component", "main", "error", errConfig.Error())
		os.Exit(1)
	}

	cfg.UserAgent = config.BuildUserAgent(version, cfg.ID)

	// Create a central context to propagate a shutdown
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Create Icinga Client
	icingaClient := icinga2.NewClient(cfg, logger)

	logger.Info("Starting alertmanager-icinga-bridge", "version", version, "commit", commit, "user_agent", cfg.UserAgent, "component", "main")

	// The cluster and project hosts, read from Icinga
	inventory := hosts.NewInventory(hosts.Config{
		ClusterLabel: cfg.ClusterLabel,
		ProjectLabel: cfg.ProjectLabel,
	}, icingaClient, logger)

	go inventory.Run(ctx, cfg.HostRefreshInterval)
	go refreshOnHangup(ctx, logger, inventory)

	// Create and start the Service Garbage Collector
	garbagecol := gc.NewGarbageCollector(cfg, logger, icingaClient)
	garbagecol.Start(ctx)

	// Create and start the API Listener
	listener := api.NewListener(cfg, logger, icingaClient).WithInventory(inventory)

	// Poll the Alertmanagers of the cluster hosts and reconcile Icinga with their active alerts
	alertmanagers := &poller.AlertmanagerClient{UserAgent: cfg.UserAgent, HTTP: &http.Client{
		Timeout:   20 * time.Second,
		Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: cfg.PollTLSConfig},
	}}

	poll := poller.New(poller.Config{
		ID:               cfg.ID,
		ClusterLabel:     cfg.ClusterLabel,
		Interval:         cfg.PollInterval,
		Filter:           cfg.PollFilter,
		Receiver:         cfg.PollReceiver,
		ResolveAfter:     cfg.PollResolveAfter,
		SyncSilences:     cfg.PollSilences,
		Concurrency:      cfg.PollConcurrency,
		ServiceTemplates: cfg.IcingaTemplates,
	}, alertmanagers, listener, icingaClient, inventory, logger)

	go poll.Run(ctx)

	//nolint: noinlineerr
	if err := listener.Run(ctx); err != nil {
		logger.Error("Listener has finished with an error", "component", "main", "error", err.Error())
	} else {
		logger.Info("Listener has finished", "component", "main")
	}
}

// refreshOnHangup re-reads the hosts from Icinga whenever the process receives SIGHUP
func refreshOnHangup(ctx context.Context, logger *slog.Logger, inventory *hosts.Inventory) {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)

	defer signal.Stop(hup)

	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
			logger.Info("Received SIGHUP, reading the hosts from Icinga", "component", "main")
			inventory.Trigger()
		}
	}
}
