// SPDX-License-Identifier: BSD-3-Clause

package config

import (
	"errors"
	"log/slog"
	"time"

	"github.com/alecthomas/kong"
)

var (
	errStatusCodeOutOfBounds = errors.New("status code must be between 0 and 3 (inclusive)")
	errLogLevelOutOfBounds   = errors.New("log level must be one of debug, info, warn, or error")
)

// StatusSet is a custom wrapper around the label-severity map so that it can
// implement the Validate interface for Kong
type StatusSet map[string]StatusCode

func (ss StatusSet) Validate() error {
	for _, v := range ss {
		err := v.Validate()

		if err != nil {
			return err
		}
	}

	return nil
}

type StatusCode int

func (sc StatusCode) Validate() error {
	if 0 > sc || sc > 3 {
		return errStatusCodeOutOfBounds
	}

	return nil
}

type LogLevel int

func (ll LogLevel) Validate() error {
	switch sl := slog.Level(ll); sl {
	case slog.LevelDebug:
		return nil
	case slog.LevelInfo:
		return nil
	case slog.LevelWarn:
		return nil
	case slog.LevelError:
		return nil
	default:
		return errLogLevelOutOfBounds
	}
}

// UnmarshalText implements [encoding.TextUnmarshaler]. It uses [slog.Level.UnmarshalText]
// for the actual parsing.
func (ll *LogLevel) UnmarshalText(data []byte) error {
	var sl slog.Level

	err := sl.UnmarshalText(data)
	if err != nil {
		return err
	}

	*ll = LogLevel(sl)

	return nil
}

// Level implements [slog.Leveler].
func (ll LogLevel) Level() slog.Level {
	return slog.Level(ll)
}

type CLI struct {
	// General
	ID       string           `kong:"required,env='ALERTMANAGER_ICINGA_BRIDGE_ID',help='Instance ID'"`
	Loglevel LogLevel         `kong:"default='info',env='ALERTMANAGER_ICINGA_BRIDGE_LOGLEVEL',help='Loglevel (debug, info, warn, error)'"`
	Version  kong.VersionFlag `kong:"help='Print version information and quit'"`

	// Icinga Client
	IcingaURL                []string `kong:"required,env='ALERTMANAGER_ICINGA_BRIDGE_ICINGA_URL',help='Icinga API URL (can be repeated)'"`
	IcingaHostname           string   `kong:"default='alertmanager-bridge',env='ALERTMANAGER_ICINGA_BRIDGE_ICINGA_HOSTNAME',help='Icinga host of the bridge itself (must exist): heartbeat service and alerts without a cluster host'"`
	DisableKeepAlives        bool     `kong:"default=false,env='ALERTMANAGER_ICINGA_BRIDGE_DISABLE_KEEPALIVES',help='Disable HTTP keepalives'"`
	DisplayNameAsServiceName bool     `kong:"default=false,env='ALERTMANAGER_ICINGA_BRIDGE_DISPLAY_NAME_AS_SERVICE_NAME',help='Set the Icinga service display name to the generated service name'"`
	IcingaInsecureTLS        bool     `kong:"default=false,env='ALERTMANAGER_ICINGA_BRIDGE_ICINGA_INSECURE_TLS',help='Skip Icinga TLS verification'"`
	IcingaCAFile             string   `kong:"env='ALERTMANAGER_ICINGA_BRIDGE_ICINGA_CA',help='Path of a custom CA certificate to use when connecting to the Icinga API'"`
	IcingaPassword           string   `kong:"required,env='ALERTMANAGER_ICINGA_BRIDGE_ICINGA_PASSWORD',help='Icinga API password'"`
	IcingaUser               string   `kong:"required,env='ALERTMANAGER_ICINGA_BRIDGE_ICINGA_USERNAME',help='Icinga API username'"`

	CustomSeverityLevels StatusSet `kong:"env='ALERTMANAGER_ICINGA_BRIDGE_ALERTMANAGER_CUSTOM_SEVERITY_LEVELS',help='Add or override the default mapping of severity levels to service states (severity_level=service_state)'"`

	// Garbage Collector
	GCInterval        time.Duration `kong:"default='15m',env='ALERTMANAGER_ICINGA_BRIDGE_GC_INTERVAL',help='Interval to check for and remove created services'"`
	HeartbeatInterval time.Duration `kong:"default='1m',env='ALERTMANAGER_ICINGA_BRIDGE_HEARTBEAT_INTERVAL',help='Interval for the bridge self-monitoring service heartbeat'"`
	HeartbeatService  string        `kong:"default='heartbeat',env='ALERTMANAGER_ICINGA_BRIDGE_HEARTBEAT_SERVICE',help='The name for the bridge self-monitoring service'"`

	// Alertmanager Webhook Receiver
	ListenAddr           string   `kong:"default='127.0.0.1:8888',env='ALERTMANAGER_ICINGA_BRIDGE_LISTEN_ADDR',help='Listening address for the incoming Alertmanager requests'"`
	BearerToken          []string `kong:"env='ALERTMANAGER_ICINGA_BRIDGE_BEARER_TOKEN',help='Bearer token for the webhook (can be repeated, e.g. one per Alertmanager; without any, the webhook accepts nothing)'"`
	TLSCertPath          string   `kong:"env='ALERTMANAGER_ICINGA_BRIDGE_TLS_CERT',help='Path of a certificate file for TLS-enabled webhook endpoint (full chain)'"`
	TLSKeyPath           string   `kong:"env='ALERTMANAGER_ICINGA_BRIDGE_TLS_KEY',help='Path of a private key file for TLS-enabled webhook endpoint'"`
	CheckCommand         string   `kong:"default='dummy',env='ALERTMANAGER_ICINGA_BRIDGE_SERVICE_CHECKS_COMMAND',help='Specify Icinga check command during service creation'"`
	ActiveChecks         bool     `kong:"default=false,env='ALERTMANAGER_ICINGA_BRIDGE_SERVICE_CHECKS_ACTIVE',help='Create Icinga services as active checks'"`
	PluginOutputByStates bool     `kong:"default=false,env='ALERTMANAGER_ICINGA_BRIDGE_PLUGINOUTPUT_BY_STATES',help='Enable dynamic selection of plugin output annotation based on service state'"`
	MaxCheckAttempts     int      `kong:"default=1,env='ALERTMANAGER_ICINGA_BRIDGE_SERVICE_MAX_CHECK_ATTEMPTS',help='The maximum number of checks which are executed before changing to a hard state'"`
	Templates            []string `kong:"default='generic-service',env='ALERTMANAGER_ICINGA_BRIDGE_SERVICE_TEMPLATE',help='Create Icinga services with the given template (can be repeated)'"`

	IcingaHostObjectLabels   []string `kong:"default='icinga_use_host',env='ALERTMANAGER_BRIDGE_ICINGA_HOST_OBJECT_LABELS',help='List of Labels depicting the Icinga Host object to associate the alert service with (uses --icinga-hostname if no label is found on alerts)'"`
	IcingaHostCheckLabels    []string `kong:"default='icinga_use_host_check',env='ALERTMANAGER_BRIDGE_ICINGA_HOST_CHECK_LABELS',help='List of Labels to be used to associate the incoming alert with the Icinga Host object instead of a Service object'"`
	IcingaHostZoneLabels     []string `kong:"default='icinga_use_zone',env='ALERTMANAGER_BRIDGE_ICINGA_HOST_ZONE_LABELS',help='List of Labels to be used to set the zone attribute of the Icinga service object'"`
	IcingaHostTemplateLabels []string `kong:"default='icinga_use_template',env='ALERTMANAGER_BRIDGE_ICINGA_HOST_TEMPLATE_LABELS',help='List of Labels to be used to set the included template for the Icinga service object (in addition to --templates)'"`
	PluginOutputAnnotations  []string `kong:"default='description,message',env='ALERTMANAGER_ICINGA_BRIDGE_PLUGINOUTPUT_ANNOTATIONS',help='Annotations for the plugin output of the Icinga service; the first one the alert has is used'"`
	NotesTextAnnotations     []string `kong:"default='description',env='ALERTMANAGER_BRIDGE_NOTES_TEXT_ANNOTATIONS',help='List of Annotations to be used to set the notes text for the Icinga service'"`
	NotesURLAnnotations      []string `kong:"default='runbook_url',env='ALERTMANAGER_BRIDGE_NOTES_URL_ANNOTATIONS',help='List of Annotations to be used to set the notes URL for the Icinga service'"`
	AlertFingerprintExcludes []string `kong:"default='severity',env='ALERTMANAGER_ICINGA_BRIDGE_ALERT_FINGERPRINT_EXCLUDES',help='Alert labels to exclude from calculating the fingerprint (can be repeated)'"`

	ChecksInterval    time.Duration     `kong:"default='12h',env='ALERTMANAGER_ICINGA_BRIDGE_SERVICE_CHECKS_INTERVAL',help='Interval (in seconds) to be used for Icinga check_interval and retry_interval'"`
	KeepFor           time.Duration     `kong:"default='168h',env='ALERTMANAGER_ICINGA_BRIDGE_KEEP_FOR',help='How long to keep created alerts around after they have been resolved'"`
	StaticServiceVars map[string]string `kong:"env='ALERTMANAGER_ICINGA_BRIDGE_STATIC_SERVICE_VAR',help='Custom variable to be set for created Icinga services (variable=value, can be repeated)'"`

	// Hosts in Icinga
	ClusterLabel        string        `kong:"default='cluster',env='ALERTMANAGER_ICINGA_BRIDGE_CLUSTER_LABEL',help='Alert label matched against vars.cluster of the Icinga hosts'"`
	ProjectLabel        string        `kong:"default='project',env='ALERTMANAGER_ICINGA_BRIDGE_PROJECT_LABEL',help='Alert label matched against vars.project_id (Rancher project ID) or vars.project (readable name) of the Icinga hosts'"`
	HostRefreshInterval time.Duration `kong:"default='1m',env='ALERTMANAGER_ICINGA_BRIDGE_HOST_REFRESH_INTERVAL',help='How often the cluster and project hosts are read from Icinga (also on SIGHUP)'"`

	// Polling the Alertmanagers in vars.alertmanager of the cluster hosts
	PollInterval     time.Duration `kong:"default='1m',env='ALERTMANAGER_ICINGA_BRIDGE_POLL_INTERVAL',help='Interval between polls of the Alertmanagers (vars.alertmanager of the cluster hosts)'"`
	PollFilter       []string      `kong:"sep='none',env='ALERTMANAGER_ICINGA_BRIDGE_POLL_FILTER',help='Alertmanager matcher the polled alerts must match, e.g. severity=~\"warning|critical\" (can be repeated)'"`
	PollReceiver     string        `kong:"env='ALERTMANAGER_ICINGA_BRIDGE_POLL_RECEIVER',help='Only poll alerts routed to receivers matching this regular expression'"`
	PollResolveAfter int           `kong:"default='2',env='ALERTMANAGER_ICINGA_BRIDGE_POLL_RESOLVE_AFTER',help='Resolve a service once its alert was missing in this many polls in a row'"`
	PollSilences     bool          `kong:"default='true',negatable,env='ALERTMANAGER_ICINGA_BRIDGE_POLL_SILENCES',help='Mirror silences of polled alerts as Icinga downtimes'"`
	PollConcurrency  int           `kong:"default='8',env='ALERTMANAGER_ICINGA_BRIDGE_POLL_CONCURRENCY',help='Number of Alertmanagers polled at the same time'"`
	PollCAFile       string        `kong:"env='ALERTMANAGER_ICINGA_BRIDGE_POLL_CA',help='Path of a CA certificate for the Alertmanager URLs (default: system CAs)'"`
	PollInsecureTLS  bool          `kong:"default=false,env='ALERTMANAGER_ICINGA_BRIDGE_POLL_INSECURE_TLS',help='Skip TLS verification of the Alertmanager URLs'"`
}
