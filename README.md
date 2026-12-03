# Alertmanager-Icinga-Bridge

One bridge brings the alerts of many Prometheus Alertmanagers (e.g. one per Kubernetes cluster) into
Icinga 2. The hosts are managed in Icinga, with the dependencies between them: a host per cluster and per
cluster and project. Every alert becomes an Icinga service on the host matching its `cluster` and
`project` labels. The bridge polls each cluster's Alertmanager API to keep Icinga in sync with the active
alerts and silences, and/or receives Alertmanager notifications on a webhook.

This is a fork of [NETWAYS/alertmanager-icinga-bridge](https://github.com/NETWAYS/alertmanager-icinga-bridge),
itself a fork of [vshn/signalilo](https://github.com/vshn/signalilo).

## Overview

You define the hosts (see [Hosts in Icinga](#hosts-in-icinga)):

| Host | Variables |
| ---- | --------- |
| `xraydmz2` (cluster host) | `vars.cluster = "xraydmz2"`, optionally `vars.alertmanager = { url = "https://alertmanager.xraydmz2…" }` |
| `xraydmz2-system` (project host, `<cluster>-<readable project name>`) | `vars.cluster = "xraydmz2"`, `vars.project = "system"`, `vars.project_id = "p-q2v7w"` |
| `alertmanager-bridge` (`--icinga-hostname`) | none needed |

The bridge puts each alert on a host:

| Alert labels | Icinga host |
| ------------ | ----------- |
| `cluster=xraydmz2`, `project=p-q2v7w` (Rancher project ID) | `xraydmz2-system` (matches `vars.project_id`) |
| `cluster=xraydmz2`, `project=system` (readable name) | `xraydmz2-system` (matches `vars.project`) |
| `cluster=xraydmz2` (no `project`, e.g. `Watchdog`) | `xraydmz2` |
| `cluster=xraydmz2`, `project=p-unknown` (no project host) | `xraydmz2` |
| no `cluster` label, or a cluster without a host | `alertmanager-bridge` |
| `icinga_use_host=MyHost` | `MyHost` (must exist; takes precedence) |

The bridge creates and maintains services, never hosts:

* **A service per alertname** on each host, e.g. `xraydmz2-system!KubePodCrashLooping`, with all firing
  alerts of that name (state from their `severity` labels), removed again some time after it turned OK.
* **`<cluster host>!alertmanager`** for each cluster host with `vars.alertmanager`: whether that
  Alertmanager can be polled.
* **`alertmanager-bridge!health`**: turns CRITICAL when the bridge stops.
* **Downtimes** for silenced alerts.

Every service it creates carries `vars.bridge_uuid = <--id>`: that is how the bridge tells its services
from others on the same hosts (apply rules, the Director, another bridge with a different `--id`), which it
never changes or removes. Hosts need no such variable.

## Installation

### RPM

[`alertmanager-icinga-bridge.spec`](alertmanager-icinga-bridge.spec) builds the package; the GitLab
pipeline ([`.gitlab-ci.yml`](.gitlab-ci.yml)) only includes the shared mock template
(`ops/packages/templates`, `.gitlab-ci-mock.yml`), which builds the source RPM and the RPM with mock
(currently for `epel-9`) and publishes them to the repository. The GitLab project has to be named
`alertmanager-icinga-bridge`, as the template looks for `${CI_PROJECT_NAME}.spec`.

`mock --buildsrpm --sources=<checkout>` copies the checkout into the SOURCES directory; the spec packs it
into its source tarball there (with the commit, shown by `--version`). Go modules and, as EL9's Go is older
than `go.mod` requires, the Go toolchain are downloaded during the build (mock runs with `--enable-network`;
set `GOPROXY`/`GOSUMDB` for a private proxy).

The spec's `Version` and `Release` are the package version: bump them for every change that should reach
the repository, as each pipeline builds whatever the spec says.

To build by hand from a checkout:

```bash
dnf install rpm-build systemd-rpm-macros golang
rpmbuild -ba --define "_sourcedir $PWD" alertmanager-icinga-bridge.spec
```

The package installs:

* `/usr/bin/alertmanager-icinga-bridge`
* `alertmanager-icinga-bridge.service`, running as the `alertmanager-icinga-bridge` user;
  `systemctl reload` re-reads the hosts from Icinga
* `/etc/alertmanager-icinga-bridge/` (group `alertmanager-icinga-bridge`) with
  * `environment` (mode 0600): the settings as environment variables
  * put the webhook TLS certificate and key here, too
* the example Icinga configuration and example files under `/usr/share/doc/alertmanager-icinga-bridge`

```bash
dnf install alertmanager-icinga-bridge
vi /etc/alertmanager-icinga-bridge/environment
systemctl enable --now alertmanager-icinga-bridge
```

### Container

`make build-image` builds a container image from the [`Dockerfile`](Dockerfile); configure it with the
same environment variables.

## Quick start

1. Define the hosts in Icinga: `alertmanager-bridge`, a host per cluster (with `vars.alertmanager` to
   poll its Alertmanager) and a host per project you want to see separately. Load the templates and the
   API user from [`contrib/icinga2-example.conf`](contrib/icinga2-example.conf) and adjust `k8s` (the
   bridge's `--id`) and the password.
2. Set at least these in `/etc/alertmanager-icinga-bridge/environment`:

   ```
   ALERTMANAGER_ICINGA_BRIDGE_ID=k8s
   ALERTMANAGER_ICINGA_BRIDGE_ICINGA_URL=https://localhost:5665
   ALERTMANAGER_ICINGA_BRIDGE_ICINGA_USERNAME=alertmanager-bridge
   ALERTMANAGER_ICINGA_BRIDGE_ICINGA_PASSWORD='CHANGEME'
   ALERTMANAGER_ICINGA_BRIDGE_ICINGA_CA=/var/lib/icinga2/certs/ca.crt
   ALERTMANAGER_ICINGA_BRIDGE_SERVICE_TEMPLATE=alertmanager-service
   ALERTMANAGER_ICINGA_BRIDGE_POLL_FILTER='severity=~"warning|critical"'
   ```

   systemd strips quotes and interprets backslashes in this file; quote values with special characters
   in single quotes.
3. `systemctl enable --now alertmanager-icinga-bridge`

The same settings are available as command line flags (see [Configuration](#configuration)).

## Hosts in Icinga

The bridge reads every host with a `vars.cluster` from Icinga at startup, every `--host-refresh-interval`
(default 1m) and on `SIGHUP` (`systemctl reload`). It never creates, changes or removes hosts, so they and
their dependencies (e.g. project hosts depending on their cluster host) are yours to manage in the Icinga
configuration or the Director. [`contrib/icinga2-example.conf`](contrib/icinga2-example.conf) has examples.

* **Cluster host**: `vars.cluster`, no `vars.project`. Alerts of the cluster without a matching project
  host land here. With `vars.alertmanager`, the bridge polls that Alertmanager:

  ```
  vars.alertmanager = {
    url = "https://alertmanager.xraydmz2.prod.example.com"
    labels = { env = "prod" }                       // optional, set on every polled alert
    filter = [ "severity=~\"warning|critical\"" ]   // optional, in addition to --poll-filter
    receiver = "icinga"                             // optional, overrides --poll-receiver
  }
  ```

* **Project host**, named `<cluster>-<readable project name>`: `vars.cluster`, `vars.project` (the readable
  name) and `vars.project_id` (the Rancher project ID, or an array of them).

An alert's `cluster` label (`--cluster-label`) is matched against `vars.cluster`, its `project` label
(`--project-label`) against `vars.project_id` and `vars.project`. If two hosts claim the same cluster or
project, the first by name is used and a warning is logged. Alerts without a cluster label, and alerts of
a cluster without a host, go to `--icinga-hostname`. A webhook alert for a cluster whose hosts were not
read yet fails, so Alertmanager retries it.

With polling, the cluster label (and the `labels` of `vars.alertmanager`) are set on every alert of that
Alertmanager. Webhook alerts must carry the cluster label themselves, e.g. as a Prometheus external label.

### Rancher project IDs and readable names

Rancher identifies a project by an ID such as `p-q2v7w`. Here the IDs are predefined to match the
applications, so the same ID is used in every cluster that runs the application: an ID alone does not
identify a project in Rancher, only together with its cluster. The readable name is what people use.

The bridge therefore always matches the cluster first and the project within it: an alert with
`cluster=xraydmz3, project=p-q2v7w` goes to the project host with `vars.cluster = "xraydmz3"` and that ID,
never to `xraydmz2`'s, and to the cluster host `xraydmz3` if that cluster has no such project host.
Within one cluster, the IDs and readable names of all project hosts must be distinct; if two hosts claim
the same one, the first by name is used and a warning is logged.

| Where | Uses | Why |
| ----- | ---- | --- |
| alert label `project` | ID (as Rancher's monitoring sets it), or a name if your rules set one | the bridge matches both |
| `vars.project_id` on the project host | ID (or an array of IDs) | to match the alerts, together with `vars.cluster` |
| `vars.project` on the project host | name | to match alerts that carry the name, and for apply rules, host groups and notifications (`host.vars.project == "system"` across all clusters) |
| host name `<cluster>-<name>` | name | readable, and the same scheme in every cluster |
| `vars.label_project` on the services | whatever the alert carried (usually the ID) | the raw alert; the name is on the host |

So the ID is needed in exactly one place, `vars.project_id`, to connect the alerts to the host; everything
people see and configure uses the readable name. If a project's ID changes, update `vars.project_id`
(until then, its alerts land on the cluster host). Alerts with the new ID get new services on the project
host; the services of the old ID are resolved once their alerts are gone and then cleaned up.

## Polling Alertmanagers

The bridge polls the Alertmanager of every cluster host with `vars.alertmanager` (`GET /api/v2/alerts`,
no credentials needed) and reconciles Icinga with it.

Every `--poll-interval` (default 1m), for each Alertmanager (`--poll-concurrency` at a time):

* **Active alerts** (including silenced ones, but not inhibited ones, which Alertmanager does not notify
  about either) become services as described above. A result is only submitted if Icinga does not already
  show it, so a quiet poll costs one Alertmanager request and no Icinga writes; heartbeat alerts are always
  submitted.
* **Labels**: the cluster label (from `vars.cluster`) and the `labels` of `vars.alertmanager` are set on
  every alert, overriding the alert's own values. The services of this Alertmanager are those whose
  `vars.label_cluster` is the host's cluster.
* **Gone alerts**: a non-OK service of this Alertmanager whose alert was missing in `--poll-resolve-after`
  polls in a row (default 2) is set to OK. Nothing is resolved while the Alertmanager cannot be polled.
* **Silences** become fixed downtimes until the silence ends, with the author
  `alertmanager-icinga-bridge/<id>` and the silence in the comment, once all alerts of a service are
  silenced; downtimes of expired or deleted silences are removed (`--no-poll-silences` turns this off).
* **Reachability**: the service `alertmanager` on the cluster host is OK with the number of alerts as
  perfdata, CRITICAL (hard after 3 failed polls) if the Alertmanager cannot be polled, and UNKNOWN if the
  bridge stops polling. Remove it by hand when you remove `vars.alertmanager`.

Choose what to poll with `--poll-filter` (Alertmanager matchers such as `severity=~"warning|critical"`,
repeatable; per Alertmanager `filter`) and `--poll-receiver` (a regular expression for the receivers the
alerts are routed to; per Alertmanager `receiver`), as alerts with an unknown severity become UNKNOWN in
Icinga. Use `--poll-ca-file` for an internal CA.

## Webhook

Polling notices changes within `--poll-interval`; the webhook (`POST /webhook`) delivers Alertmanager's
notifications immediately. Both can be combined, polling then corrects what the webhook misses (an alert
silenced while firing never sends "resolved", notifications sent while the bridge is down are lost).

Every Alertmanager sends its notifications with a bearer token; `--bearer-token` can be repeated (or given
comma-separated in `ALERTMANAGER_ICINGA_BRIDGE_BEARER_TOKEN`), so each cluster can get its own token and be
revoked separately. Without tokens, the webhook accepts nothing. Listen on a reachable address
(`--listen-addr 0.0.0.0:8888`) and enable TLS (`--tls-cert-path`, `--tls-key-path`). `GET /healthz` returns
HTTP 200 while the listener runs.

Alertmanager configuration in each cluster:

```yaml
route:
  receiver: icinga
receivers:
- name: icinga
  webhook_configs:
  - url: https://icinga.example.com:8888/webhook
    send_resolved: true
    http_config:
      authorization:
        credentials_file: /etc/alertmanager/secrets/icinga-bridge-token
```

If one alert of a notification fails, the others are still processed and the bridge answers with
HTTP 500, so Alertmanager retries the notification.

## Alerts and services

All alerts with the same `alertname` on a host share one service named after it, e.g.
`KubePodCrashLooping` for the crash looping pods of a project. The service holds its alerts in
`vars.alerts`, by Alertmanager fingerprint (state, text, labels, annotations), and shows them together:

* **State**: the worst state of its firing alerts (CRITICAL, UNKNOWN, WARNING); silenced alerts only count
  if all of them are silenced. OK once all alerts are resolved.
* **Output**: with one alert its text; with several, the text of the worst one followed by `(+N more)`, then
  a line per alert, e.g.

  ```
  Pod default/api is crash looping on cluster xraydmz2. (+1 more)
  [CRITICAL] Pod default/api is crash looping on cluster xraydmz2.
  [WARNING] Pod default/web is crash looping on cluster xraydmz2.
  ```

* **Variables and notes**: from the labels and annotations all its alerts share; those that differ (e.g.
  `pod`) are only in `vars.alerts`.

Webhook notifications are merged into `vars.alerts` (firing alerts are added, resolved ones removed);
polling replaces it with the alerts the Alertmanager reports.

Alert fields:
* `generatorURL`: the service's `action_url`

Alert labels:
* `alertname`: the service's `display_name` (**required**; `--display-name-as-service-name` uses the
  service name instead)
* `severity`: the state; `warning` and `critical`, `normal` (OK), or values set with
  `--custom-severity-levels` (e.g. `info=0`); others become UNKNOWN (**required**)

Alert annotations:
* `description`: the alert's text in the plugin output (`--plugin-output-annotations`, default
  `description,message`: the first one the alert has)
* `message`: the text of alerts without a `description`
* `summary`: the service's `notes` (`--notes-text-annotations`, default `summary,description`: the first
  one all alerts of the service share)
* `runbook_url`: the service's `notes_url` (`--notes-url-annotations`)

A plugin output or notes text ending in `on cluster .` gets the alert's `cluster` label inserted
(`on cluster xraydmz2.`): alert rules often reference a `cluster` label that is only added after the rule
was evaluated, as an external label or as a label of a polled Alertmanager.

### Plugin output

The plugin output is the first of the `--plugin-output-annotations` (default `description,message`) that
the alert has. With `--plugin-output-by-states`, the state name is appended to the annotation name first
(`message_ok`, `message_warning`, `message_critical`, `message_unknown`), falling back to the plain name.

### Custom variables

The labels and annotations all alerts of a service share are set as custom variables, prefixed with
`label_` and `annotation_` (all of them while the service has a single alert).
Labels and annotations named `icinga_<type>_<name>` are also set as `<name>`, with the types `number` and
`string`; an annotation wins over a label of the same name.

| Alert      | Icinga      |
| ---------- | ----------- |
| Label: `foo: bar` | Custom Var: `label_foo = bar` |
| Annotation: `foo: bar` | Custom Var: `annotation_foo = bar` |
| Label: `icinga_string_foo: bar` | Custom Var: `foo = bar` |
| Label: `icinga_number_foo: 123` | Custom Var: `foo = 123` |

`--static-service-vars` adds variables to every service.

### Overrides per alert

| Alert label | Effect |
| ----------- | ------ |
| `icinga_use_host: MyHost` | Put the service on this existing host instead of the derived one (the API user needs permissions for it) |
| `icinga_use_host_check: "true"` | Together with `icinga_use_host`: set that host's state instead (firing: DOWN, resolved: UP) |
| `icinga_use_zone: MyZone` | Zone of the service (must exist) |
| `icinga_use_template: MyTemplate` | Additional template of the service (must exist) |

### Heartbeat alerts

An alert with a label `heartbeat` set to a [Go duration](https://pkg.go.dev/time#ParseDuration) (e.g.
`heartbeat: "24h"`) becomes an active dummy check with that interval plus 10%: every alert result resets it
to OK, and if none arrives in time it takes the alert's severity. Use it for `Watchdog` / dead man's switch
alerts. Garbage collection removes such services only while they are in a downtime.

## Cleanup

Every `--gc-interval` (default 15m):

* **Services** of the bridge (`vars.bridge_uuid` matches `--id`) are removed when they are OK and their
  last state change was more than `vars.keep_for` (from `--keep-for`, default 168h, stored in seconds)
  ago. The bridge's own services (`health`, `alertmanager`) are kept.
* **Hosts** are never removed.

## Self-monitoring

Every `--heartbeat-interval` (default 1m), the bridge submits OK to `alertmanager-bridge!health`
(`--icinga-hostname`, `--heartbeat-service`). The host has to exist; the bridge creates the service if it
does not, which turns CRITICAL when no result arrived for three intervals. A service of the bridge under a
previous name (`heartbeat` before 0.6.1) is removed by the garbage collection. With polling, every
Alertmanager's `alertmanager` service shows whether it can be polled.

## Icinga configuration

[`contrib/icinga2-example.conf`](contrib/icinga2-example.conf) has the hosts, a dependency of the project
hosts on their cluster host, templates, host groups and an API user whose permissions are limited to the
hosts with a `vars.cluster` and `alertmanager-bridge`. The API user needs:

* `objects/query/*` (hosts, services, downtimes)
* `objects/create/service`, `objects/modify/service`, `objects/delete/service`
* `actions/process-check-result`
* for polling with silences: `actions/schedule-downtime`, `actions/remove-downtime`

Do not use `disable_checks` in dependencies: Icinga ignores passive results, which is all the bridge
sends, for unreachable objects.

## Configuration

All flags can also be set with the environment variables shown. The bridge respects `HTTP_PROXY`,
`HTTPS_PROXY` and `NO_PROXY`. It identifies itself to the Icinga and Alertmanager APIs with the user agent
`alertmanager-icinga-bridge/<version> (id <--id>)`, e.g. `alertmanager-icinga-bridge/0.6.2 (id k8s)`, which
Icinga logs with every request.

```
Flags:
  -h, --help                       Show context-sensitive help.
      --id=STRING                  Instance ID ($ALERTMANAGER_ICINGA_BRIDGE_ID)
      --loglevel=info              Loglevel (debug, info, warn, error)
                                   ($ALERTMANAGER_ICINGA_BRIDGE_LOGLEVEL)
      --version                    Print version information and quit
      --icinga-url=ICINGA-URL,...
                                   Icinga API URL (can be repeated)
                                   ($ALERTMANAGER_ICINGA_BRIDGE_ICINGA_URL)
      --icinga-hostname="alertmanager-bridge"
                                   Icinga host of the bridge itself
                                   (must exist): its health service
                                   and alerts without a cluster host
                                   ($ALERTMANAGER_ICINGA_BRIDGE_ICINGA_HOSTNAME)
      --disable-keep-alives        Disable HTTP keepalives
                                   ($ALERTMANAGER_ICINGA_BRIDGE_DISABLE_KEEPALIVES)
      --display-name-as-service-name
                                   Set the Icinga service display
                                   name to the generated service name
                                   ($ALERTMANAGER_ICINGA_BRIDGE_DISPLAY_NAME_AS_SERVICE_NAME)
      --icinga-insecure-tls        Skip Icinga TLS verification
                                   ($ALERTMANAGER_ICINGA_BRIDGE_ICINGA_INSECURE_TLS)
      --icinga-ca-file=STRING      Path of a custom CA certificate to
                                   use when connecting to the Icinga API
                                   ($ALERTMANAGER_ICINGA_BRIDGE_ICINGA_CA)
      --icinga-password=STRING     Icinga API password
                                   ($ALERTMANAGER_ICINGA_BRIDGE_ICINGA_PASSWORD)
      --icinga-user=STRING         Icinga API username
                                   ($ALERTMANAGER_ICINGA_BRIDGE_ICINGA_USERNAME)
      --custom-severity-levels=KEY=VALUE;...
                                   Add or override the default mapping
                                   of severity levels to service states
                                   (severity_level=service_state)
                                   ($ALERTMANAGER_ICINGA_BRIDGE_ALERTMANAGER_CUSTOM_SEVERITY_LEVELS)
      --gc-interval=15m            Interval to check for and
                                   remove created services
                                   ($ALERTMANAGER_ICINGA_BRIDGE_GC_INTERVAL)
      --heartbeat-interval=1m      Interval for the bridge
                                   self-monitoring service heartbeat
                                   ($ALERTMANAGER_ICINGA_BRIDGE_HEARTBEAT_INTERVAL)
      --heartbeat-service="health"
                                   The name of the bridge self-monitoring
                                   service on --icinga-hostname
                                   ($ALERTMANAGER_ICINGA_BRIDGE_HEARTBEAT_SERVICE)
      --listen-addr="127.0.0.1:8888"
                                   Listening address for the
                                   incoming Alertmanager requests
                                   ($ALERTMANAGER_ICINGA_BRIDGE_LISTEN_ADDR)
      --bearer-token=BEARER-TOKEN,...
                                   Bearer token for the webhook (can be
                                   repeated, e.g. one per Alertmanager;
                                   without any, the webhook accepts nothing)
                                   ($ALERTMANAGER_ICINGA_BRIDGE_BEARER_TOKEN)
      --tls-cert-path=STRING       Path of a certificate file for
                                   TLS-enabled webhook endpoint (full chain)
                                   ($ALERTMANAGER_ICINGA_BRIDGE_TLS_CERT)
      --tls-key-path=STRING        Path of a private key file for
                                   TLS-enabled webhook endpoint
                                   ($ALERTMANAGER_ICINGA_BRIDGE_TLS_KEY)
      --check-command="dummy"      Specify Icinga check command
                                   during service creation
                                   ($ALERTMANAGER_ICINGA_BRIDGE_SERVICE_CHECKS_COMMAND)
      --active-checks              Create Icinga services as active checks
                                   ($ALERTMANAGER_ICINGA_BRIDGE_SERVICE_CHECKS_ACTIVE)
      --plugin-output-by-states    Enable dynamic selection of plugin
                                   output annotation based on service state
                                   ($ALERTMANAGER_ICINGA_BRIDGE_PLUGINOUTPUT_BY_STATES)
      --max-check-attempts=1       The maximum number of checks which are
                                   executed before changing to a hard state
                                   ($ALERTMANAGER_ICINGA_BRIDGE_SERVICE_MAX_CHECK_ATTEMPTS)
      --templates=generic-service,...
                                   Create Icinga services with the
                                   given template (can be repeated)
                                   ($ALERTMANAGER_ICINGA_BRIDGE_SERVICE_TEMPLATE)
      --icinga-host-object-labels=icinga_use_host,...
                                   List of Labels depicting the Icinga
                                   Host object to associate the alert
                                   service with (uses --icinga-hostname
                                   if no label is found on alerts)
                                   ($ALERTMANAGER_BRIDGE_ICINGA_HOST_OBJECT_LABELS)
      --icinga-host-check-labels=icinga_use_host_check,...
                                   List of Labels to be used to associate
                                   the incoming alert with the Icinga
                                   Host object instead of a Service object
                                   ($ALERTMANAGER_BRIDGE_ICINGA_HOST_CHECK_LABELS)
      --icinga-host-zone-labels=icinga_use_zone,...
                                   List of Labels to be used to set the zone
                                   attribute of the Icinga service object
                                   ($ALERTMANAGER_BRIDGE_ICINGA_HOST_ZONE_LABELS)
      --icinga-host-template-labels=icinga_use_template,...
                                   List of Labels to be used to set the
                                   included template for the Icinga service
                                   object (in addition to --templates)
                                   ($ALERTMANAGER_BRIDGE_ICINGA_HOST_TEMPLATE_LABELS)
      --plugin-output-annotations=description,message,...
                                   Annotations for the plugin
                                   output of the Icinga service;
                                   the first one the alert has is used
                                   ($ALERTMANAGER_ICINGA_BRIDGE_PLUGINOUTPUT_ANNOTATIONS)
      --notes-text-annotations=summary,description,...
                                   Annotations for the notes of
                                   the Icinga service; the first
                                   one all its alerts share is used
                                   ($ALERTMANAGER_BRIDGE_NOTES_TEXT_ANNOTATIONS)
      --notes-url-annotations=runbook_url,...
                                   List of Annotations to be used to set
                                   the notes URL for the Icinga service
                                   ($ALERTMANAGER_BRIDGE_NOTES_URL_ANNOTATIONS)
      --checks-interval=12h        Interval (in seconds) to be used for
                                   Icinga check_interval and retry_interval
                                   ($ALERTMANAGER_ICINGA_BRIDGE_SERVICE_CHECKS_INTERVAL)
      --keep-for=168h              How long to keep created alerts
                                   around after they have been resolved
                                   ($ALERTMANAGER_ICINGA_BRIDGE_KEEP_FOR)
      --static-service-vars=KEY=VALUE;...
                                   Custom variable to be set for created Icinga
                                   services (variable=value, can be repeated)
                                   ($ALERTMANAGER_ICINGA_BRIDGE_STATIC_SERVICE_VAR)
      --cluster-label="cluster"    Alert label matched against
                                   vars.cluster of the Icinga hosts
                                   ($ALERTMANAGER_ICINGA_BRIDGE_CLUSTER_LABEL)
      --project-label="project"    Alert label matched against vars.project_id
                                   (Rancher project ID) or vars.project
                                   (readable name) of the Icinga hosts
                                   ($ALERTMANAGER_ICINGA_BRIDGE_PROJECT_LABEL)
      --host-refresh-interval=1m
                                   How often the cluster and project hosts
                                   are read from Icinga (also on SIGHUP)
                                   ($ALERTMANAGER_ICINGA_BRIDGE_HOST_REFRESH_INTERVAL)
      --poll-interval=1m           Interval between polls of the Alertmanagers
                                   (vars.alertmanager of the cluster hosts)
                                   ($ALERTMANAGER_ICINGA_BRIDGE_POLL_INTERVAL)
      --poll-filter=POLL-FILTER    Alertmanager matcher the polled alerts must
                                   match, e.g. severity=~"warning|critical"
                                   (can be repeated)
                                   ($ALERTMANAGER_ICINGA_BRIDGE_POLL_FILTER)
      --poll-receiver=STRING       Only poll alerts routed to receivers
                                   matching this regular expression
                                   ($ALERTMANAGER_ICINGA_BRIDGE_POLL_RECEIVER)
      --poll-resolve-after=2       Resolve a service once its alert was
                                   missing in this many polls in a row
                                   ($ALERTMANAGER_ICINGA_BRIDGE_POLL_RESOLVE_AFTER)
      --[no-]poll-silences         Mirror silences of polled
                                   alerts as Icinga downtimes
                                   ($ALERTMANAGER_ICINGA_BRIDGE_POLL_SILENCES)
      --poll-concurrency=8         Number of Alertmanagers
                                   polled at the same time
                                   ($ALERTMANAGER_ICINGA_BRIDGE_POLL_CONCURRENCY)
      --poll-ca-file=STRING        Path of a CA certificate for the
                                   Alertmanager URLs (default: system CAs)
                                   ($ALERTMANAGER_ICINGA_BRIDGE_POLL_CA)
      --poll-insecure-tls          Skip TLS verification of
                                   the Alertmanager URLs
                                   ($ALERTMANAGER_ICINGA_BRIDGE_POLL_INSECURE_TLS)
```
