package config

import (
	"os"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/docker"
)

// set gives every required setting a value.
func set(t *testing.T) {
	t.Helper()
	for _, name := range Required {
		t.Setenv(name, "x")
	}
	t.Setenv("QITS_HTTP_ADDR", "")
	t.Setenv("QITS_WORKSPACES_DB_RETRY_DEADLINE", "")
	t.Setenv("QITS_DOMAIN", "example.test")
	for _, name := range lifecycleSettings {
		t.Setenv(name, "")
	}
}

// lifecycleSettings are the lifecycle's settings (qits-3341), all optional.
var lifecycleSettings = []string{
	"QITS_SYSTEM_URL", "QITS_PROJECTS_URL", "QITS_WORKSPACES_RELEASE_URL", "QITS_WORKSPACES_DAEMON_HOST", "QITS_WORKSPACES_IMAGE_VERSION_OVERRIDE",
	"QITS_WORKSPACES_TIMEZONE", "QITS_WORKSPACE_DAEMON_API_TOKEN", "QITS_WORKSPACES_AUTO_PUSH_ENABLED",
	"QITS_WORKSPACES_TELEMETRY_ENABLED",
	"QITS_WORKSPACES_MEMORY_LIMIT", "QITS_WORKSPACES_MEMORY_SWAP_LIMIT", "QITS_WORKSPACES_CPUS",
	"QITS_WORKSPACES_PIDS_LIMIT", "QITS_WORKSPACES_OOM_SCORE_ADJ", "QITS_WORKSPACES_LEASE_RECONCILE_INTERVAL",
	"QITS_WORKSPACES_PROVISION_CONNECT_TIMEOUT", "QITS_WORKSPACES_ADHOC_REPORT_GRACE", "QITS_WORKSPACES_LATE_DAEMON_GRACE",
	// The git host and the mirrors (qits-3347, split cache in qits-6000).
	"QITS_GITHOST_URL", "QITS_WORKSPACES_DATA_DIR", "QITS_WORKSPACES_GIT_CACHE_DIR", "QITS_GIT_AUTHOR_NAME", "QITS_GIT_AUTHOR_EMAIL",
	"QITS_WORKSPACES_GIT_NETWORK_TIMEOUT", "QITS_WORKSPACES_GIT_MIRROR_FRESHNESS",
	// nodes-control (qits-5341).
	"QITS_WORKSPACES_NODES_URL", "QITS_WORKSPACES_CONTAINER_MEMORY_MB", "QITS_WORKSPACES_PROJECT_CONTAINER_MEMORY_MB", "QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_MB", "QITS_WORKSPACES_NODE_VOLUMES",
	"QITS_WORKSPACES_CONTAINER_RECONCILE_INTERVAL", "QITS_WORKSPACES_PREPARE_TIMEOUT",
	"QITS_WORKSPACES_FILL_MEMORY_MB", "QITS_WORKSPACES_FILL_TIMEOUT", "QITS_WORKSPACES_DIRECTORY_SWEEP_INTERVAL",
}

// The git settings' defaults are the Java service's; the git host's address
// comes from QITS_DOMAIN when not set.
func TestGitDefaults(t *testing.T) {
	set(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := Git{HostURL: "https://githost.qits.example.test", CacheDir: DefaultGitCacheDir, DataDir: DefaultDataDir, AuthorName: "qits",
		AuthorEmail: "qits@local", NetworkTimeout: 120 * time.Second, Freshness: 5 * time.Second}
	if c.Git != want {
		t.Fatalf("defaults: %+v", c.Git)
	}
	t.Setenv("QITS_GITHOST_URL", "http://githost.internal:8080/")
	t.Setenv("QITS_WORKSPACES_DATA_DIR", "/srv/workspaces")
	t.Setenv("QITS_WORKSPACES_GIT_CACHE_DIR", "/srv/git-cache")
	if c, err = Load(); err != nil {
		t.Fatal(err)
	}
	if c.Git.HostURL != "http://githost.internal:8080" || c.Git.CacheDir != "/srv/git-cache" || c.Git.DataDir != "/srv/workspaces" {
		t.Fatalf("settings: %+v", c.Git)
	}
	if c.Sessions.TranscriptRoot != "/srv/workspaces/transcripts" {
		t.Fatalf("transcript root should stay under data dir: %q", c.Sessions.TranscriptRoot)
	}
}

// A git setting that cannot be read stops the start, named.
func TestGitRefusesBadSettings(t *testing.T) {
	for name, value := range map[string]string{
		"QITS_GITHOST_URL":                     "ftp://githost",
		"QITS_GIT_AUTHOR_NAME":                 "qits\nInjected: yes",
		"QITS_GIT_AUTHOR_EMAIL":                "<qits@local>",
		"QITS_WORKSPACES_GIT_NETWORK_TIMEOUT":  "soon",
		"QITS_WORKSPACES_GIT_MIRROR_FRESHNESS": "fresh",
	} {
		t.Run(name, func(t *testing.T) {
			set(t)
			t.Setenv(name, value)
			_, err := Load()
			key := name
			if strings.HasPrefix(name, "QITS_GIT_AUTHOR") {
				key = "QITS_GIT_AUTHOR_NAME"
			}
			if err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("%s=%s: %v", name, value, err)
			}
		})
	}
}

// pinned is the workspace image version docker/Dockerfile pins.
func pinned(t *testing.T) string {
	t.Helper()
	v, err := docker.WorkspaceVersion()
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// The workspace image's version is the pin, and the emergency override
// replaces it only when set and well-formed (qits-3931).
func TestTheImageVersionIsThePinUnlessOverridden(t *testing.T) {
	set(t)
	c, err := Load()
	if err != nil || c.Lifecycle.ImageVersion != pinned(t) {
		t.Fatalf("pinned: %q %v", c.Lifecycle.ImageVersion, err)
	}
	t.Setenv(ImageVersionOverride, " 2026.1201.1 ")
	if c, err = Load(); err != nil || c.Lifecycle.ImageVersion != "2026.1201.1" {
		t.Fatalf("override: %q %v", c.Lifecycle.ImageVersion, err)
	}
	for _, bad := range []string{"qits/workspace:1", "1@sha256:x", "${V}", "a b"} {
		t.Setenv(ImageVersionOverride, bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), ImageVersionOverride) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

// The lifecycle's defaults are the Java service's; the addresses come from
// QITS_DOMAIN when not set.
func TestLifecycleDefaults(t *testing.T) {
	set(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	l := c.Lifecycle
	if l.SystemURL != "https://system.qits.example.test" || l.ProjectsURL != "https://projects.qits.example.test" ||
		l.ReleaseURL != "https://release.qits.example.test" || l.DaemonHost != "workspaces" || l.ImageVersion != pinned(t) || l.Timezone != "UTC" ||
		!l.AutoPush || !l.Telemetry || l.MemoryLimit != "6g" || l.MemorySwapLimit != "8g" || l.PidsLimit != nil || l.OOMScoreAdj != 600 ||
		l.LeaseReconcile != 30*time.Second || l.LoginReconcile != 5*time.Minute || l.ResolverRefresh != 5*time.Minute ||
		l.CommissionReconcile != time.Hour || l.ProvisionConnectTimeout != 30*time.Second || l.AdhocConnectTimeout != 5*time.Minute ||
		l.AdhocReportGrace != 10*time.Minute || l.LateDaemonGrace != 5*time.Minute {
		t.Fatalf("defaults: %+v", l)
	}
	t.Setenv("QITS_SYSTEM_URL", "http://system.internal:8080/")
	t.Setenv("QITS_WORKSPACES_PIDS_LIMIT", "4096")
	t.Setenv("QITS_WORKSPACES_AUTO_PUSH_ENABLED", "FALSE")
	t.Setenv("QITS_WORKSPACES_TELEMETRY_ENABLED", "false")
	t.Setenv("QITS_WORKSPACES_ADHOC_REPORT_GRACE", "90s")
	t.Setenv("QITS_WORKSPACES_LATE_DAEMON_GRACE", "0")
	if c, err = Load(); err != nil {
		t.Fatal(err)
	}
	if c.Lifecycle.SystemURL != "http://system.internal:8080" || *c.Lifecycle.PidsLimit != 4096 || c.Lifecycle.AutoPush || c.Lifecycle.Telemetry ||
		c.Lifecycle.AdhocReportGrace != 90*time.Second || c.Lifecycle.LateDaemonGrace != 0 {
		t.Fatalf("settings: %+v", c.Lifecycle)
	}
}

// nodes-control's settings (qits-5341): its address from QITS_DOMAIN, none without one, 6 GiB per
// container, and an operator's volume names by node.
func TestNodesControlSettings(t *testing.T) {
	set(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	l := c.Lifecycle
	if l.NodesURL != "https://nodes.example.test" || l.ContainerMemoryMb != 6144 || l.ProjectContainerMemoryMb != 3072 || l.WorkerContainerMemoryMb != 10240 || len(l.NodeVolumes) != 0 ||
		l.ContainerReconcile != 10*time.Second || l.PrepareTimeout != 2*time.Minute {
		t.Fatalf("defaults: %+v", l)
	}
	t.Setenv("QITS_WORKSPACES_NODES_URL", "http://nodes.internal:8080/")
	t.Setenv("QITS_WORKSPACES_CONTAINER_MEMORY_MB", "8192")
	t.Setenv("QITS_WORKSPACES_PROJECT_CONTAINER_MEMORY_MB", "4096")
	t.Setenv("QITS_WORKSPACES_NODE_VOLUMES", `{"ws-proof":{"m2":"maven_cache","pnpm":"pnpm_cache"}}`)
	if c, err = Load(); err != nil {
		t.Fatal(err)
	}
	v := c.Lifecycle.NodeVolumes["ws-proof"]
	if c.Lifecycle.NodesURL != "http://nodes.internal:8080" || c.Lifecycle.ContainerMemoryMb != 8192 || c.Lifecycle.ProjectContainerMemoryMb != 4096 || c.Lifecycle.WorkerContainerMemoryMb != 10240 || v.M2 != "maven_cache" || v.Pnpm != "pnpm_cache" || v.Credential != "" {
		t.Fatalf("settings: %+v", c.Lifecycle)
	}
	for name, value := range map[string]string{
		"QITS_WORKSPACES_CONTAINER_MEMORY_MB":         "8",
		"QITS_WORKSPACES_PROJECT_CONTAINER_MEMORY_MB": "3g",
		"QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_MB":  "none",
		"QITS_WORKSPACES_NODE_VOLUMES":                `{"ws-proof":{"cache":"x"}}`,
		"QITS_WORKSPACES_NODES_URL":                   "ftp://nodes",
	} {
		t.Run(name, func(t *testing.T) {
			set(t)
			t.Setenv(name, value)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("%s=%s: %v", name, value, err)
			}
		})
	}
}

// A lifecycle setting that cannot be read stops the start, named.
func TestLifecycleRefusesBadSettings(t *testing.T) {
	for name, value := range map[string]string{
		"QITS_WORKSPACES_DAEMON_HOST":              "a.b",
		"QITS_WORKSPACES_AUTO_PUSH_ENABLED":        "maybe",
		"QITS_WORKSPACES_TELEMETRY_ENABLED":        "maybe",
		"QITS_WORKSPACES_PIDS_LIMIT":               "-1",
		"QITS_WORKSPACES_OOM_SCORE_ADJ":            "5000",
		"QITS_WORKSPACES_LEASE_RECONCILE_INTERVAL": "soon",
		"QITS_WORKSPACES_LATE_DAEMON_GRACE":        "-1m",
		"QITS_WORKSPACES_FILL_TIMEOUT":             "10m",
		"QITS_SYSTEM_URL":                          "ftp://system",
	} {
		t.Run(name, func(t *testing.T) {
			set(t)
			t.Setenv(name, value)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("%s=%s: %v", name, value, err)
			}
		})
	}
	set(t)
	t.Setenv("QITS_DOMAIN", "")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_SYSTEM_URL") {
		t.Fatalf("no address: %v", err)
	}
}

func TestLoadDefaults(t *testing.T) {
	set(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != ":8080" || c.DBRetryDeadline != 15*time.Second {
		t.Fatalf("defaults: %+v", c)
	}
}

func TestLoadReadsSettings(t *testing.T) {
	set(t)
	t.Setenv("QITS_HTTP_ADDR", "127.0.0.1:9000")
	for in, want := range map[string]time.Duration{"20s": 20 * time.Second, "20S": 20 * time.Second, "PT1M": time.Minute} {
		t.Setenv("QITS_WORKSPACES_DB_RETRY_DEADLINE", in)
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.Addr != "127.0.0.1:9000" || c.DBRetryDeadline != want {
			t.Fatalf("%s: %+v", in, c)
		}
	}
}

// Each required setting that is missing or blank stops the start, and the
// error names it.
func TestLoadRefusesAMissingSetting(t *testing.T) {
	for _, name := range Required {
		for _, value := range []string{"", "  "} {
			t.Run(name+"="+value, func(t *testing.T) {
				set(t)
				t.Setenv(name, value)
				_, err := Load()
				if err == nil || !strings.Contains(err.Error(), name) {
					t.Fatalf("got %v, want an error naming %s", err, name)
				}
			})
		}
	}
}

// With nothing set, the error names every required setting at once.
func TestLoadNamesEveryMissingSetting(t *testing.T) {
	for _, name := range Required {
		t.Setenv(name, "")
	}
	_, err := Load()
	if err == nil {
		t.Fatal("started without settings")
	}
	for _, name := range Required {
		if !strings.Contains(err.Error(), name) {
			t.Fatalf("%v does not name %s", err, name)
		}
	}
}

func TestLoadRefusesABadDuration(t *testing.T) {
	for _, v := range []string{"soon", "-5s", "0s"} {
		set(t)
		t.Setenv("QITS_WORKSPACES_DB_RETRY_DEADLINE", v)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_WORKSPACES_DB_RETRY_DEADLINE") {
			t.Fatalf("%q: %v", v, err)
		}
	}
}

// Direct ingress (qits-3260): on by default, each part a setting; a value
// that is not a boolean refuses to start.
func TestTheIngressSettings(t *testing.T) {
	set(t)
	names := []string{"QITS_INGRESS_TLS_ENABLED", "QITS_INGRESS_AUTH_ENABLED", "QITS_INGRESS_CORS_ENABLED"}
	for _, k := range append(names, "QITS_HTTPS_ADDR") {
		t.Setenv(k, "")
	}
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != ":8080" || c.TLSAddr != ":443" || c.Ingress != (Ingress{TLS: true, Gate: true, CORS: true}) {
		t.Fatalf("%+v %+v", c.TLSAddr, c.Ingress)
	}
	t.Setenv("QITS_HTTPS_ADDR", ":9443")
	for _, k := range names {
		t.Setenv(k, "false")
	}
	if c, err := Load(); err != nil || c.TLSAddr != ":9443" || c.Ingress != (Ingress{}) {
		t.Fatalf("%+v %v", c.Ingress, err)
	}
	for _, k := range names {
		t.Setenv(k, "off-ish")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), k) {
			t.Fatalf("%s: %v", k, err)
		}
		t.Setenv(k, "")
	}
}

// The Go module prefix is empty unless it is set (qits-4830), and a value that
// could make foreign modules the platform's own stops the start.
func TestGoModulePrefix(t *testing.T) {
	set(t)
	t.Setenv("QITS_GO_MODULE_PREFIX", "") // restores the caller's value after the test
	os.Unsetenv("QITS_GO_MODULE_PREFIX")
	if c, err := Load(); err != nil || c.Lifecycle.GoModulePrefix != "" {
		t.Fatalf("unset: %q, %v", c.Lifecycle.GoModulePrefix, err)
	}
	t.Setenv("QITS_GO_MODULE_PREFIX", " qits.a-b.example.org ")
	if c, err := Load(); err != nil || c.Lifecycle.GoModulePrefix != "qits.a-b.example.org" {
		t.Fatalf("set: %q, %v", c.Lifecycle.GoModulePrefix, err)
	}
	for _, bad := range []string{"", " ", "github.com", "qits.org", "qits.example.org/", "qits.Example.org", "qits.example.org,github.com", "qits.*.org"} {
		t.Setenv("QITS_GO_MODULE_PREFIX", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_GO_MODULE_PREFIX") {
			t.Errorf("%q: %v, want an error that names the setting", bad, err)
		}
	}
}
