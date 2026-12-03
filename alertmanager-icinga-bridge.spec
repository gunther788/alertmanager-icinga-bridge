# Built by the GitLab pipeline (template ops/packages/templates,
# .gitlab-ci-mock.yml): "mock --buildsrpm --sources=<checkout>" copies the
# whole checkout into the SOURCES directory, where this spec packs it into
# Source0 (see below), and the RPM is then rebuilt from the source RPM.
# By hand, the same works with:
#
#   rpmbuild -ba --define "_sourcedir $PWD" alertmanager-icinga-bridge.spec
#
# Go modules (and, if the distribution's Go is older than go.mod requires,
# the Go toolchain) are downloaded during the build, so it needs network
# access (mock --enable-network) unless the tarball contains a vendor
# directory. GOPROXY and GOSUMDB can point to a private proxy.
#
# Bump Version (or Release) for every change that should reach the
# repository; the pipeline builds whatever the spec says.
#
# Optional defines: pkg_commit (shown by --version, default: the commit of
# the checkout); "--without check" skips the tests.

%global debug_package %{nil}
%global service alertmanager-icinga-bridge

%{!?_pkgdocdir: %global _pkgdocdir %{_docdir}/%{name}-%{version}}

%bcond_without check

# Distribution Go packages set GOTOOLCHAIN=local (and may set GOPROXY=direct)
# in their go.env; settings from the build environment win over these defaults.
%global go_env \
export CGO_ENABLED=0 \
export GOTOOLCHAIN="${GOTOOLCHAIN:-auto}" \
export GOPROXY="${GOPROXY:-https://proxy.golang.org,direct}" \
export GOSUMDB="${GOSUMDB:-sum.golang.org}" \
if [ -d vendor ]; then export GOFLAGS="-mod=vendor -trimpath"; else export GOFLAGS="-mod=readonly -trimpath"; fi

Name:           alertmanager-icinga-bridge
Version:        0.6.2
Release:        1%{?dist}
Summary:        Bridge from Prometheus Alertmanager webhooks to Icinga 2

# The bridge is BSD-3-Clause, internal/icinga2 is Apache-2.0;
# linked in: kong (MIT)
License:        BSD-3-Clause AND Apache-2.0 AND MIT
URL:            https://github.com/NETWAYS/alertmanager-icinga-bridge
Source0:        %{name}-%{version}.tar.gz

# When the SOURCES directory is a copy of the checkout (it contains go.mod),
# pack it into Source0, with the commit from .git in a file COMMIT. When the
# source RPM is rebuilt, SOURCES holds only the tarball and this does nothing.
%(cd "%{_sourcedir}" 2>/dev/null && test -f go.mod && test -f %{name}.spec && {
    head=$(cat .git/HEAD 2>/dev/null)
    case "$head" in ("ref: "*) head=$(cat ".git/${head#ref: }" 2>/dev/null) ;; esac
    echo "${head:-unknown}" > COMMIT
    tmp=$(mktemp)
    tar -czf "$tmp" --exclude=./.git --exclude='./%{name}-*.tar.*' --exclude='./*.rpm' \
        --exclude=./rpmbuild --exclude=./.go \
        --transform 's,^\.,%{name}-%{version},' . &&
        mv "$tmp" %{name}-%{version}.tar.gz
    rm -f "$tmp"
} >/dev/null 2>&1)

# Shell expression, evaluated during the build
%{!?pkg_commit: %global pkg_commit $(cat COMMIT 2>/dev/null || echo unknown)}

# Any Go that can switch toolchains (>= 1.21), see above
BuildRequires:  golang >= 1.21
BuildRequires:  systemd-rpm-macros
Requires(pre):  shadow-utils
%{?systemd_requires}

%description
Receives alerts from the generic webhook receiver of one or many Prometheus
Alertmanagers and submits them to Icinga 2 as passive check results. Hosts
can be derived from alert labels (e.g. cluster and project) and are created
in Icinga on demand.

%prep
%autosetup -p1

%build
%{go_env}
go build \
    -ldflags "-s -w -B gobuildid -X main.version=%{version} -X main.commit=%{pkg_commit}" \
    -o %{name} .

%if %{with check}
%check
%{go_env}
go test ./...
%endif

%install
install -D -m 0755 %{name} %{buildroot}%{_bindir}/%{name}
install -D -m 0644 packaging/systemd/%{service}.service %{buildroot}%{_unitdir}/%{service}.service
install -D -m 0644 packaging/systemd/%{service}.sysusers %{buildroot}%{_sysusersdir}/%{name}.conf
install -d -m 0750 %{buildroot}%{_sysconfdir}/%{name}
install -m 0600 packaging/systemd/%{service}.environment %{buildroot}%{_sysconfdir}/%{name}/environment

%pre
getent group %{name} >/dev/null || groupadd -r %{name}
getent passwd %{name} >/dev/null || \
    useradd -r -g %{name} -d / -s /sbin/nologin -c "Alertmanager Icinga Bridge" %{name}
exit 0

%post
%systemd_post %{service}.service

%posttrans
# Up to 0.2.0 the settings were /etc/sysconfig/%{service}.
# Edited ones are left as .rpmsave by the upgrade: move them to the new names
# and keep the new defaults as .rpmnew. The service was already restarted by
# the old package with the defaults, so restart it again if it runs.
migrated=
migrate() {
    [ -f "$1" ] || return 0
    [ -e "$2" ] && cp -p "$2" "$2.rpmnew"
    cp -p "$1" "$2.tmp" || { rm -f "$2.tmp"; return 0; }
    chmod --reference="$2.rpmnew" "$2.tmp" 2>/dev/null
    mv -f "$2.tmp" "$2" && rm -f "$1" && migrated=1
    echo "warning: moved $1 to $2" >&2
}
migrate %{_sysconfdir}/sysconfig/%{service}.rpmsave %{_sysconfdir}/%{name}/environment
if [ -n "$migrated" ] && [ -d /run/systemd/system ]; then
    systemctl try-restart %{service}.service >/dev/null 2>&1 || :
fi
exit 0

%preun
%systemd_preun %{service}.service

%postun
%systemd_postun_with_restart %{service}.service

%files
%license LICENSE
%doc README.md contrib/icinga2-example.conf
%{_bindir}/%{name}
%{_unitdir}/%{service}.service
%{_sysusersdir}/%{name}.conf
%config(noreplace) %{_sysconfdir}/%{name}/environment
%dir %attr(0750,root,%{name}) %{_sysconfdir}/%{name}

%changelog
* Thu Dec 03 2026 alertmanager-icinga-bridge maintainers - 0.6.2-1
- User agent with version and ID: alertmanager-icinga-bridge/<version> (id <id>)

* Mon Nov 30 2026 alertmanager-icinga-bridge maintainers - 0.6.1-1
- The bridge's self-monitoring service is called "health" (was
  "heartbeat"); the old one is removed by the garbage collection

* Mon Nov 30 2026 alertmanager-icinga-bridge maintainers - 0.6.0-1
- One service per alertname and host, named after the alertname, with all
  its firing alerts in vars.alerts: worst state, a line per alert,
  shared labels/annotations as variables; --alert-fingerprint-excludes
  is gone; notes from the summary annotation
- Fix: updates of existing services were rejected by Icinga (host_name
  cannot be modified) without an error; failures reported in Icinga's
  results are now errors

* Sun Nov 29 2026 alertmanager-icinga-bridge maintainers - 0.5.0-1
- Hosts are managed in Icinga: the bridge reads the hosts with
  vars.cluster (and vars.project, vars.project_id) and only attaches
  services to them; it no longer creates or removes hosts
- The Alertmanagers to poll come from vars.alertmanager of the cluster
  hosts; host-mapping.yml and alertmanagers.yml are gone
- systemctl reload re-reads the hosts from Icinga

* Fri Nov 27 2026 alertmanager-icinga-bridge maintainers - 0.4.0-1
- The description annotation is the plugin output (default
  --plugin-output-annotations=description,message)
- "on cluster ." at the end of the output and notes gets the alert's
  cluster label

* Fri Nov 27 2026 alertmanager-icinga-bridge maintainers - 0.3.2-1
- vars.keep_for of services is in seconds (was nanoseconds); older values
  are still understood
- Example Icinga configuration documents the service variables

* Fri Nov 27 2026 alertmanager-icinga-bridge maintainers - 0.3.1-1
- Send API queries with a body as POST with X-HTTP-Method-Override: GET
- Log when an Icinga endpoint answers with HTTP 5xx and the next one is tried

* Fri Nov 27 2026 alertmanager-icinga-bridge maintainers - 0.3.0-1
- The bridge host is called alertmanager-bridge by default and is created,
  with its heartbeat service, if missing
- --host-labels defaults to cluster,project
- The default environment file polls alertmanagers.yml and no longer
  enables a placeholder webhook token
- One example Icinga configuration for the multi-cluster setup

* Fri Nov 27 2026 alertmanager-icinga-bridge maintainers - 0.2.2-1
- Report Icinga API errors (e.g. HTTP 401) when looking up single hosts
  and services instead of "no objects found"

* Fri Nov 27 2026 alertmanager-icinga-bridge maintainers - 0.2.1-1
- Settings in /etc/alertmanager-icinga-bridge/environment (was
  /etc/sysconfig/alertmanager-icinga-bridge), host-mapping.yml and
  alertmanagers.yml (were *.yaml); existing files are carried over

* Fri Nov 27 2026 alertmanager-icinga-bridge maintainers - 0.2.0-1
- Poll Alertmanagers (--alertmanagers-file): reconcile services with the
  active alerts, mirror silences as downtimes, report reachability

* Thu Nov 26 2026 alertmanager-icinga-bridge maintainers - 0.1.0-1
- First package: hosts derived from alert labels, systemd unit,
  environment file and host mapping file
