package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/docker"
)

// ImageVersionOverride is the emergency override of the workspace image's
// version. The version is the WORKSPACE_IMAGE pin in docker/Dockerfile, which
// qits-maintenance bumps when qits-workspace-daemon releases (qits-3931); this
// setting replaces it only to roll workspaces to another image without a
// release, and every start that honours it logs so. Delete it once the pin
// has caught up, or no bump will ever reach the workspaces again.
const ImageVersionOverride = "QITS_WORKSPACES_IMAGE_VERSION_OVERRIDE"

// Lifecycle is what the workspace lifecycle reads (qits-3341): where
// qits-system, qits-projects and the edge are, what a workspace container is
// made of, and how often the sweeps run. Every setting has the Java service's
// default; only the addresses have none without QITS_DOMAIN.
type Lifecycle struct {
	// Domain is QITS_DOMAIN. A blank or local one fails every start with
	// EDGE_PLANE_UNCONFIGURED, as in Java: no container could dial home.
	Domain string
	// GoModulePrefix is QITS_GO_MODULE_PREFIX, empty when unset: the prefix
	// the sources' go.mod files carry, on a platform of another domain than
	// theirs (qits-4823). A workspace is told it where it is not the domain's.
	GoModulePrefix string
	// SystemURL is qits-system's origin (QITS_SYSTEM_URL, else
	// https://system.qits.$QITS_DOMAIN).
	SystemURL string
	// ProjectsURL is qits-projects' origin (QITS_PROJECTS_URL, else
	// https://projects.qits.$QITS_DOMAIN).
	ProjectsURL string
	// ReleaseURL is qits-release's origin (QITS_WORKSPACES_RELEASE_URL, else
	// https://release.qits.$QITS_DOMAIN): release-request and branch-delivery
	// waits read it. qits-projects no longer serves them.
	ReleaseURL string
	// DaemonHost is the host a workspace daemon dials home to, under
	// qits.$QITS_DOMAIN (QITS_WORKSPACES_DAEMON_HOST, default workspaces: this
	// service's host).
	DaemonHost string
	// ImageVersion is the workspace image's tag: the WORKSPACE_IMAGE pin of
	// docker/Dockerfile, unless ImageVersionOverride replaces it.
	ImageVersion string
	// Timezone is the container's TZ (QITS_WORKSPACES_TIMEZONE, default UTC).
	Timezone string
	// DaemonAPIToken is the token the daemon's API expects: Config.DaemonAPIToken
	// (QITS_WORKSPACE_DAEMON_API_TOKEN), the one setting both sides read.
	DaemonAPIToken string
	// AutoPush is QITS_WORKSPACE_DAEMON_AUTO_PUSH_ENABLED in the container
	// (QITS_WORKSPACES_AUTO_PUSH_ENABLED, default true).
	AutoPush bool
	// Telemetry is QITS_WORKSPACE_DAEMON_TELEMETRY in the container, never on
	// a person's own machine (QITS_WORKSPACES_TELEMETRY_ENABLED, default true).
	Telemetry bool
	// The container's limits (QITS_WORKSPACES_MEMORY_LIMIT 6g,
	// _MEMORY_SWAP_LIMIT 8g, _PIDS_LIMIT and _CPUS unset, _OOM_SCORE_ADJ 600).
	MemoryLimit, MemorySwapLimit, CPUs string
	PidsLimit                          *int64
	OOMScoreAdj                        int
	// The sweeps and waits, with the Java defaults.
	LeaseReconcile          time.Duration // QITS_WORKSPACES_LEASE_RECONCILE_INTERVAL, 30s
	LeaselessGrace          time.Duration // QITS_WORKSPACES_LEASELESS_GRACE, 5m
	ResolverRefresh         time.Duration // QITS_WORKSPACES_RESOLVER_REFRESH_INTERVAL, 5m
	RefreshSettle           time.Duration // QITS_WORKSPACES_REFRESH_SETTLE, 60s
	RefreshCooldown         time.Duration // QITS_WORKSPACES_REFRESH_COOLDOWN, 30m
	LoginReconcile          time.Duration // QITS_WORKSPACES_LOGIN_RECONCILE_INTERVAL, 5m
	CommissionReconcile     time.Duration // QITS_WORKSPACES_COMMISSION_RECONCILE_INTERVAL, 1h
	CommissionPatience      time.Duration // QITS_WORKSPACES_COMMISSION_PATIENCE, 30s
	ProvisionConnectTimeout time.Duration // QITS_WORKSPACES_PROVISION_CONNECT_TIMEOUT, 30s
	// AdhocConnectTimeout is the same wait for a workspace on a person's own machine (qits-4755).
	AdhocConnectTimeout time.Duration // QITS_WORKSPACES_ADHOC_CONNECT_TIMEOUT, 5m
	// AdhocReportGrace is how long a claimed ad-hoc lease kept here lives without a report of its CLI (qits-5350).
	AdhocReportGrace time.Duration // QITS_WORKSPACES_ADHOC_REPORT_GRACE, 10m
	// AdhocLeasesHere: a new ad-hoc lease is kept here, not at qits-system
	// (QITS_WORKSPACES_ADHOC_LEASES_HERE, default false). Those that are kept
	// here already work with either value. It is off at first because a deploy
	// is start-first: the older process asks qits-system about every lease and
	// would take one it does not know for ended. So the release that turns it on
	// must come after one that knows them.
	AdhocLeasesHere  bool
	ProvisionTimeout time.Duration // QITS_WORKSPACES_PROVISION_TIMEOUT, 15m
	// AgentConfigurationPatience is how long a start waits out a qits-projects that does not answer
	// the agent configuration (qits-5154).
	AgentConfigurationPatience time.Duration // QITS_WORKSPACES_AGENT_CONFIGURATION_PATIENCE, 15s
}

// goPrefixRule is a prefix QITS_GO_MODULE_PREFIX takes, the rule of
// qits-artifacts and qits-release: qits.<a domain of two labels or more>, as
// every source names its modules.
var goPrefixRule = regexp.MustCompile(`^qits(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?){2,}$`)

// loadLifecycle reads the Lifecycle settings. An address that can be had
// neither from its own setting nor from QITS_DOMAIN stops the start.
func loadLifecycle() (Lifecycle, error) {
	l := Lifecycle{
		Domain:          get("QITS_DOMAIN", ""),
		DaemonHost:      get("QITS_WORKSPACES_DAEMON_HOST", "workspaces"),
		Timezone:        get("QITS_WORKSPACES_TIMEZONE", "UTC"),
		MemoryLimit:     get("QITS_WORKSPACES_MEMORY_LIMIT", "6g"),
		MemorySwapLimit: get("QITS_WORKSPACES_MEMORY_SWAP_LIMIT", "8g"),
		CPUs:            get("QITS_WORKSPACES_CPUS", ""),
	}
	// Set but blank is refused too: it is a value that went missing.
	if v, ok := os.LookupEnv("QITS_GO_MODULE_PREFIX"); ok {
		if l.GoModulePrefix = strings.TrimSpace(v); !goPrefixRule.MatchString(l.GoModulePrefix) {
			return l, fmt.Errorf("QITS_GO_MODULE_PREFIX %q is not a module prefix such as qits.example.org", v)
		}
	}
	var err error
	if l.ImageVersion, err = imageVersion(); err != nil {
		return l, err
	}
	if l.SystemURL, err = origin("QITS_SYSTEM_URL", "system", l.Domain); err != nil {
		return l, err
	}
	if l.ProjectsURL, err = origin("QITS_PROJECTS_URL", "projects", l.Domain); err != nil {
		return l, err
	}
	if l.ReleaseURL, err = origin("QITS_WORKSPACES_RELEASE_URL", "release", l.Domain); err != nil {
		return l, err
	}
	if !hostLabel(l.DaemonHost) {
		return l, fmt.Errorf("QITS_WORKSPACES_DAEMON_HOST: %q is not a host name label", l.DaemonHost)
	}
	if l.AutoPush, err = onOff("QITS_WORKSPACES_AUTO_PUSH_ENABLED", "true"); err != nil {
		return l, err
	}
	if l.Telemetry, err = onOff("QITS_WORKSPACES_TELEMETRY_ENABLED", "true"); err != nil {
		return l, err
	}
	if l.AdhocLeasesHere, err = onOff("QITS_WORKSPACES_ADHOC_LEASES_HERE", "false"); err != nil {
		return l, err
	}
	if v := get("QITS_WORKSPACES_PIDS_LIMIT", ""); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return l, fmt.Errorf("QITS_WORKSPACES_PIDS_LIMIT: %q is not a positive number", v)
		}
		l.PidsLimit = &n
	}
	if l.OOMScoreAdj, err = strconv.Atoi(get("QITS_WORKSPACES_OOM_SCORE_ADJ", "600")); err != nil || l.OOMScoreAdj < -1000 || l.OOMScoreAdj > 1000 {
		return l, fmt.Errorf("QITS_WORKSPACES_OOM_SCORE_ADJ: not a number from -1000 to 1000")
	}
	for _, d := range []struct {
		to   *time.Duration
		name string
		def  time.Duration
	}{
		{&l.LeaseReconcile, "QITS_WORKSPACES_LEASE_RECONCILE_INTERVAL", 30 * time.Second},
		{&l.LeaselessGrace, "QITS_WORKSPACES_LEASELESS_GRACE", 5 * time.Minute},
		{&l.ResolverRefresh, "QITS_WORKSPACES_RESOLVER_REFRESH_INTERVAL", 5 * time.Minute},
		{&l.RefreshSettle, "QITS_WORKSPACES_REFRESH_SETTLE", 60 * time.Second},
		{&l.RefreshCooldown, "QITS_WORKSPACES_REFRESH_COOLDOWN", 30 * time.Minute},
		{&l.LoginReconcile, "QITS_WORKSPACES_LOGIN_RECONCILE_INTERVAL", 5 * time.Minute},
		{&l.CommissionReconcile, "QITS_WORKSPACES_COMMISSION_RECONCILE_INTERVAL", time.Hour},
		{&l.CommissionPatience, "QITS_WORKSPACES_COMMISSION_PATIENCE", 30 * time.Second},
		{&l.AgentConfigurationPatience, "QITS_WORKSPACES_AGENT_CONFIGURATION_PATIENCE", 15 * time.Second},
		{&l.ProvisionConnectTimeout, "QITS_WORKSPACES_PROVISION_CONNECT_TIMEOUT", 30 * time.Second},
		{&l.AdhocConnectTimeout, "QITS_WORKSPACES_ADHOC_CONNECT_TIMEOUT", 5 * time.Minute},
		{&l.AdhocReportGrace, "QITS_WORKSPACES_ADHOC_REPORT_GRACE", 10 * time.Minute},
		{&l.ProvisionTimeout, "QITS_WORKSPACES_PROVISION_TIMEOUT", 15 * time.Minute},
	} {
		if *d.to, err = duration(d.name, d.def); err != nil {
			return l, err
		}
	}
	return l, nil
}

// onOff reads a setting that is true or false.
func onOff(name, def string) (bool, error) {
	v := strings.ToLower(get(name, def))
	if v != "true" && v != "false" {
		return false, fmt.Errorf("%s: %q is neither true nor false", name, v)
	}
	return v == "true", nil
}

// imageVersion is the pinned workspace image version, or the emergency
// override when one is set. A missing or malformed pin stops the start even
// under an override: the build file is broken, and the next bump would be too.
func imageVersion() (string, error) {
	pinned, err := docker.WorkspaceVersion()
	if err != nil {
		return "", fmt.Errorf("the workspace image pin: %w", err)
	}
	v := get(ImageVersionOverride, "")
	if v == "" {
		return pinned, nil
	}
	if strings.ContainsAny(v, " \t/:@$") {
		return "", fmt.Errorf("%s: %q is not an image tag", ImageVersionOverride, v)
	}
	if v != pinned {
		slog.Warn(ImageVersionOverride+" overrides the workspace image pin in docker/Dockerfile; workspaces launch the override, and no bump reaches them until the setting is deleted",
			"override", v, "pinned", pinned)
	}
	return v, nil
}

// origin is the setting name's value, else https://<app>.qits.<domain>.
func origin(name, app, domain string) (string, error) {
	if v := get(name, ""); v != "" {
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.User != nil {
			return "", fmt.Errorf("%s: %q is not an http(s) origin", name, v)
		}
		return strings.TrimRight(v, "/"), nil
	}
	if domain == "" {
		return "", fmt.Errorf("%s: no address, and no QITS_DOMAIN to derive one from", name)
	}
	return "https://" + app + ".qits." + domain, nil
}

func hostLabel(s string) bool {
	if s == "" || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}
