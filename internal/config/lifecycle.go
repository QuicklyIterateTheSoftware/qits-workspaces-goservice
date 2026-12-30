package config

import (
	"encoding/json"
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
	// EgressURL is qits-egress's origin (QITS_EGRESS_URL, else
	// https://egress.qits.$QITS_DOMAIN): shared harness login status and
	// write-only credential hand-over (qits-5829).
	EgressURL string
	// SignInMemoryMb is the memory limit in MiB for short-lived sign-in containers
	// (QITS_WORKSPACES_SIGN_IN_MEMORY_MB, default 1024).
	SignInMemoryMb int
	// LoginIssues monitors qits-egress harness login health and files/resolves
	// qits-projects ISSUEs (qits-5829).
	LoginIssuesEnabled       bool
	LoginIssuesProjectSlug   string
	LoginIssuesConfirm       time.Duration
	LoginIssuesExpiryWarning time.Duration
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
	// LateDaemonGrace is how long after a missed ProvisionConnectTimeout nothing automatic starts the
	// workspace again or moves its agents, since its daemon may still connect (qits-5438); 0: not at all.
	LateDaemonGrace time.Duration // QITS_WORKSPACES_LATE_DAEMON_GRACE, 5m
	// AdhocConnectTimeout is the same wait for a workspace on a person's own machine (qits-4755).
	AdhocConnectTimeout time.Duration // QITS_WORKSPACES_ADHOC_CONNECT_TIMEOUT, 5m
	// AdhocReportGrace is how long a claimed ad-hoc lease lives without a report of its CLI (qits-5350).
	AdhocReportGrace time.Duration // QITS_WORKSPACES_ADHOC_REPORT_GRACE, 10m
	ProvisionTimeout time.Duration // QITS_WORKSPACES_PROVISION_TIMEOUT, 15m
	// AgentConfigurationPatience is how long a start waits out a qits-projects that does not answer
	// the agent configuration (qits-5154).
	AgentConfigurationPatience time.Duration // QITS_WORKSPACES_AGENT_CONFIGURATION_PATIENCE, 15s

	// The containers nodes-control places (qits-5341). Which nodes a new placement goes to is no
	// setting: it is the table placement_node, which the desk changes through the API.
	//
	// NodesURL is nodes-control's origin (QITS_WORKSPACES_NODES_URL, else https://nodes.$QITS_DOMAIN:
	// nodes-control serves the landing host of the project nodes).
	NodesURL string
	// ContainerMemoryMb is the most memory a workspace container may use there, swap included
	// (QITS_WORKSPACES_CONTAINER_MEMORY_MB, default 6144). A lease's container has MemoryLimit and
	// MemorySwapLimit instead.
	ContainerMemoryMb int
	// ProjectContainerMemoryMb is the same for a project workspace, the one with the desk
	// (QITS_WORKSPACES_PROJECT_CONTAINER_MEMORY_MB, default 3072, qits-5402).
	ProjectContainerMemoryMb int
	// WorkerContainerMemoryMb is the same for a worker's workspace
	// (QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_MB, default 10240, qits-5421).
	WorkerContainerMemoryMb int
	// WorkerContainerMemoryFloorMb is the lowest memory limit a worker container scales down to
	// (QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_FLOOR_MB, default 4096, qits-5866).
	WorkerContainerMemoryFloorMb int
	// WorkerContainerMemoryStepMb is the step size in MiB for scaling a worker container's memory limit
	// (QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_STEP_MB, default 1024, qits-5866).
	WorkerContainerMemoryStepMb int
	// NodeVolumes are the shared volumes a node names otherwise than the runner's defaults
	// (QITS_WORKSPACES_NODE_VOLUMES, JSON by node id or name, where only the id outlives a rename, e.g. {"buildbox": {"m2": "shared_m2"}}): where
	// an operator set QITS_SYSTEM_RUNNER_M2_VOLUME or _PNPM_VOLUME on that node's runner. The credential
	// volume is read from qits-system's target, and a name here wins over that too.
	NodeVolumes map[string]NodeVolumes
	// ContainerReconcile is how often the container watch compares the rows with nodes-control
	// (QITS_WORKSPACES_CONTAINER_RECONCILE_INTERVAL, 10s): nodes-control sends no events of containers.
	ContainerReconcile time.Duration
	// PrepareTimeout bounds the container that makes the shared volumes ready before a start
	// (QITS_WORKSPACES_PREPARE_TIMEOUT, 2m).
	PrepareTimeout time.Duration
	// FillMemoryMb and FillTimeout bound the filling container (QITS_WORKSPACES_FILL_MEMORY_MB, 1024;
	// QITS_WORKSPACES_FILL_TIMEOUT, 8m: the filling waits up to 4 for its lock, and the renaming before it 1).
	// Below 10 minutes: with the 9 of a pull before it the container watch gives the container up at 20.
	FillMemoryMb int
	FillTimeout  time.Duration
	// DirectorySweep is how often ended directories are renamed, and deleted once a week old
	// (QITS_WORKSPACES_DIRECTORY_SWEEP_INTERVAL, 10m).
	DirectorySweep time.Duration
}

// NodeVolumes are the Docker names of the shared volumes of one node; "" keeps the default.
type NodeVolumes struct {
	Credential string `json:"credential"`
	M2         string `json:"m2"`
	Pnpm       string `json:"pnpm"`
}

// dockerVolume is a Docker volume name nodes-control takes as a shared one: none of its own (nodes-).
var dockerVolume = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,254}$`)

// nodeVolumes reads QITS_WORKSPACES_NODE_VOLUMES.
func nodeVolumes() (map[string]NodeVolumes, error) {
	const name = "QITS_WORKSPACES_NODE_VOLUMES"
	raw := get(name, "")
	if raw == "" {
		return nil, nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var out map[string]NodeVolumes
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("%s: not a JSON object of nodes, each with credential, m2 or pnpm: %v", name, err)
	}
	for node, v := range out {
		for _, vol := range []string{v.Credential, v.M2, v.Pnpm} {
			if vol != "" && (!dockerVolume.MatchString(vol) || strings.HasPrefix(vol, "nodes-")) {
				return nil, fmt.Errorf("%s: %q of the node %q is no shared Docker volume name", name, vol, node)
			}
		}
	}
	return out, nil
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
	if l.EgressURL, err = origin("QITS_EGRESS_URL", "egress", l.Domain); err != nil {
		return l, err
	}
	if l.NodesURL, err = nodesOrigin(l.Domain); err != nil {
		return l, err
	}
	for _, m := range []struct {
		name, byDefault string
		to              *int
	}{
		{"QITS_WORKSPACES_CONTAINER_MEMORY_MB", "6144", &l.ContainerMemoryMb},
		{"QITS_WORKSPACES_PROJECT_CONTAINER_MEMORY_MB", "3072", &l.ProjectContainerMemoryMb},
		{"QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_MB", "10240", &l.WorkerContainerMemoryMb},
		{"QITS_WORKSPACES_FILL_MEMORY_MB", "1024", &l.FillMemoryMb},
		{"QITS_WORKSPACES_SIGN_IN_MEMORY_MB", "1024", &l.SignInMemoryMb},
	} {
		if *m.to, err = strconv.Atoi(get(m.name, m.byDefault)); err != nil || *m.to < 16 || *m.to > 1048576 {
			return l, fmt.Errorf("%s: not a number of MiB from 16 to 1048576", m.name)
		}
	}
	for _, m := range []struct {
		name, byDefault string
		to              *int
	}{
		{"QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_FLOOR_MB", "4096", &l.WorkerContainerMemoryFloorMb},
		{"QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_STEP_MB", "1024", &l.WorkerContainerMemoryStepMb},
	} {
		if *m.to, err = strconv.Atoi(get(m.name, m.byDefault)); err != nil || *m.to <= 0 || *m.to > 1048576 {
			return l, fmt.Errorf("%s: not a positive number of MiB up to 1048576", m.name)
		}
	}
	if l.WorkerContainerMemoryFloorMb > l.WorkerContainerMemoryMb {
		return l, fmt.Errorf("QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_FLOOR_MB (%d) exceeds QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_MB (%d)",
			l.WorkerContainerMemoryFloorMb, l.WorkerContainerMemoryMb)
	}
	if l.NodeVolumes, err = nodeVolumes(); err != nil {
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
	if l.LoginIssuesEnabled, err = onOff("QITS_WORKSPACES_LOGIN_ISSUES_ENABLED", "true"); err != nil {
		return l, err
	}
	l.LoginIssuesProjectSlug = get("QITS_WORKSPACES_LOGIN_ISSUES_PROJECT_SLUG", "qits")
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
		{&l.ContainerReconcile, "QITS_WORKSPACES_CONTAINER_RECONCILE_INTERVAL", 10 * time.Second},
		{&l.PrepareTimeout, "QITS_WORKSPACES_PREPARE_TIMEOUT", 2 * time.Minute},
		{&l.FillTimeout, "QITS_WORKSPACES_FILL_TIMEOUT", 8 * time.Minute},
		{&l.DirectorySweep, "QITS_WORKSPACES_DIRECTORY_SWEEP_INTERVAL", 10 * time.Minute},
		{&l.LoginIssuesConfirm, "QITS_WORKSPACES_LOGIN_ISSUES_CONFIRM", 10 * time.Minute},
		{&l.LoginIssuesExpiryWarning, "QITS_WORKSPACES_LOGIN_ISSUES_EXPIRY_WARNING", 72 * time.Hour},
	} {
		if *d.to, err = duration(d.name, d.def); err != nil {
			return l, err
		}
	}
	if l.FillTimeout >= fillTimeoutLimit {
		return l, fmt.Errorf("QITS_WORKSPACES_FILL_TIMEOUT: %s is not below %s: with the pull of its image the container watch would give the filling container up", l.FillTimeout, fillTimeoutLimit)
	}
	if l.LateDaemonGrace, err = durationOrZero("QITS_WORKSPACES_LATE_DAEMON_GRACE", 5*time.Minute); err != nil {
		return l, err
	}
	return l, nil
}

// fillTimeoutLimit and the lifecycle's pullLimit are together below its containerOrphanAfter.
const fillTimeoutLimit = 10 * time.Minute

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

// nodesOrigin is nodes-control's origin: QITS_WORKSPACES_NODES_URL, else
// https://nodes.<domain>, the landing host of the project nodes, not one below qits; "" (no
// nodes-control, every workspace on leases) with neither.
func nodesOrigin(domain string) (string, error) {
	const name = "QITS_WORKSPACES_NODES_URL"
	if get(name, "") != "" {
		return origin(name, "", domain)
	}
	if domain == "" {
		// No nodes-control: every workspace is placed through a lease.
		return "", nil
	}
	return "https://nodes." + domain, nil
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
