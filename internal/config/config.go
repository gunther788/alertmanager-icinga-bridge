// SPDX-License-Identifier: BSD-3-Clause

// Package config provides the central configuration of the tool and the CLI options
package config

import (
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

type Config struct {
	GCInterval        time.Duration
	HeartbeatInterval time.Duration
	KeepFor           time.Duration
	ChecksInterval    time.Duration

	DisplayNameAsServiceName bool
	ActiveChecks             bool
	MaxCheckAttempts         float64

	LogLevel string
	// UserAgent is sent to the Icinga and Alertmanager APIs
	UserAgent        string
	ID               string
	CheckCommand     string
	HeartbeatService string

	StaticServiceVars    map[string]string
	CustomSeverityLevels map[string]StatusCode

	PluginOutputByStates bool
	BearerTokens         []string
	ListenAddr           string
	TLSCertPath          string
	TLSKeyPath           string

	PluginOutputAnnotations  []string
	IcingaHostObjectLabels   []string
	IcingaHostCheckLabels    []string
	IcingaHostZoneLabels     []string
	IcingaHostTemplateLabels []string
	NotesTextAnnotations     []string
	NotesURLAnnotations      []string

	IcingaDisableKeepAlives bool
	IcingaHostname          string
	IcingaUser              string
	IcingaPassword          string
	IcingaTemplates         []string
	IcingaURL               []string
	IcingaTLSConfig         *tls.Config

	ClusterLabel        string
	ProjectLabel        string
	HostRefreshInterval time.Duration

	PollInterval     time.Duration
	PollFilter       []string
	PollReceiver     string
	PollResolveAfter int
	PollSilences     bool
	PollConcurrency  int
	PollTLSConfig    *tls.Config
}

func NewConfigFromCLI(cli *CLI) (*Config, error) {
	conf := Config{
		ID:                       cli.ID,
		ActiveChecks:             cli.ActiveChecks,
		BearerTokens:             cli.BearerToken,
		CheckCommand:             cli.CheckCommand,
		ChecksInterval:           cli.ChecksInterval,
		GCInterval:               cli.GCInterval,
		DisplayNameAsServiceName: cli.DisplayNameAsServiceName,
		HeartbeatInterval:        cli.HeartbeatInterval,
		HeartbeatService:         cli.HeartbeatService,
		IcingaDisableKeepAlives:  cli.DisableKeepAlives,
		IcingaHostname:           cli.IcingaHostname,
		IcingaUser:               cli.IcingaUser,
		IcingaPassword:           cli.IcingaPassword,
		IcingaURL:                cli.IcingaURL,
		KeepFor:                  cli.KeepFor,
		ListenAddr:               cli.ListenAddr,
		IcingaTemplates:          cli.Templates,
		MaxCheckAttempts:         float64(cli.MaxCheckAttempts),
		PluginOutputByStates:     cli.PluginOutputByStates,
		PluginOutputAnnotations:  cli.PluginOutputAnnotations,
		IcingaHostObjectLabels:   cli.IcingaHostObjectLabels,
		IcingaHostCheckLabels:    cli.IcingaHostCheckLabels,
		IcingaHostZoneLabels:     cli.IcingaHostZoneLabels,
		IcingaHostTemplateLabels: cli.IcingaHostTemplateLabels,
		NotesTextAnnotations:     cli.NotesTextAnnotations,
		NotesURLAnnotations:      cli.NotesURLAnnotations,
		StaticServiceVars:        cli.StaticServiceVars,
		CustomSeverityLevels:     cli.CustomSeverityLevels,
		ClusterLabel:             cli.ClusterLabel,
		ProjectLabel:             cli.ProjectLabel,
		HostRefreshInterval:      cli.HostRefreshInterval,
		PollInterval:             cli.PollInterval,
		PollFilter:               nonEmpty(cli.PollFilter),
		PollReceiver:             cli.PollReceiver,
		PollResolveAfter:         cli.PollResolveAfter,
		PollSilences:             cli.PollSilences,
		PollConcurrency:          cli.PollConcurrency,
	}

	conf.BearerTokens = nonEmpty(conf.BearerTokens)

	if conf.PollInterval <= 0 || conf.HostRefreshInterval <= 0 {
		return &conf, errIntervals
	}

	if conf.ClusterLabel == "" {
		return &conf, errNoClusterLabel
	}

	conf.PollTLSConfig = &tls.Config{
		//nolint: gosec
		InsecureSkipVerify: cli.PollInsecureTLS,
	}

	if cli.PollCAFile != "" {
		pollTLS, errPollTLS := NewTLSConfig(&TLSConfig{
			InsecureSkipVerify: cli.PollInsecureTLS,
			CAFile:             cli.PollCAFile,
		})

		if errPollTLS != nil {
			return &conf, fmt.Errorf("error loading the Alertmanager TLS configuration %w", errPollTLS)
		}

		conf.PollTLSConfig = pollTLS
	}

	// Try to load the TLS configuration
	if cli.TLSCertPath != "" && cli.TLSKeyPath != "" {
		_, errTLS := NewTLSConfig(&TLSConfig{
			KeyFile:  cli.TLSKeyPath,
			CertFile: cli.TLSCertPath,
		})

		if errTLS != nil {
			return &conf, fmt.Errorf("error loading the TLS configuration %w", errTLS)
		}

		conf.TLSKeyPath = cli.TLSKeyPath
		conf.TLSCertPath = cli.TLSCertPath
	}

	conf.IcingaTLSConfig = &tls.Config{
		//nolint: gosec
		InsecureSkipVerify: cli.IcingaInsecureTLS,
	}

	if cli.IcingaCAFile != "" {
		icingaTLS, errIcingaTLS := NewTLSConfig(&TLSConfig{
			InsecureSkipVerify: cli.IcingaInsecureTLS,
			CAFile:             cli.IcingaCAFile,
		})

		if errIcingaTLS != nil {
			return &conf, fmt.Errorf("error loading the Icinga TLS configuration %w", errIcingaTLS)
		}

		conf.IcingaTLSConfig = icingaTLS
	}

	return &conf, nil
}

var (
	errIntervals      = errors.New("--poll-interval and --host-refresh-interval must be positive")
	errNoClusterLabel = errors.New("--cluster-label must not be empty")
)

// nonEmpty returns the trimmed, non-empty entries of the given list
func nonEmpty(list []string) []string {
	result := make([]string, 0, len(list))

	for _, s := range list {
		if s = strings.TrimSpace(s); s != "" {
			result = append(result, s)
		}
	}

	return result
}

// DefaultUserAgent is used when Config.UserAgent is empty
const DefaultUserAgent = "alertmanager-icinga-bridge"

// BuildUserAgent returns the user agent for a version and bridge ID,
// e.g. "alertmanager-icinga-bridge/0.6.1 (id k8s)"
func BuildUserAgent(version, id string) string {
	return fmt.Sprintf("%s/%s (id %s)", DefaultUserAgent, version, id)
}

// MapLogLevel returns the corresponding slog.Level given a string
func MapLogLevel(level string) slog.Level {
	switch level {
	case "debug":
		return slog.LevelDebug
	case "info":
		return slog.LevelInfo
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
