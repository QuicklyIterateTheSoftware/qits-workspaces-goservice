package config

import (
	"strings"
	"testing"
	"time"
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
	"QITS_SYSTEM_URL", "QITS_PROJECTS_URL", "QITS_WORKSPACES_DAEMON_HOST", "QITS_WORKSPACES_IMAGE_VERSION_OVERRIDE",
	"QITS_WORKSPACES_TIMEZONE", "QITS_WORKSPACES_DAEMON_API_TOKEN", "QITS_WORKSPACES_AUTO_PUSH_ENABLED",
	"QITS_WORKSPACES_MEMORY_LIMIT", "QITS_WORKSPACES_MEMORY_SWAP_LIMIT", "QITS_WORKSPACES_CPUS",
	"QITS_WORKSPACES_PIDS_LIMIT", "QITS_WORKSPACES_OOM_SCORE_ADJ", "QITS_WORKSPACES_LEASE_RECONCILE_INTERVAL",
	"QITS_WORKSPACES_PROVISION_CONNECT_TIMEOUT",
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
		l.DaemonHost != "workspaces-go" || l.ImageVersion != WorkspaceImageVersion || l.Timezone != "UTC" ||
		!l.AutoPush || l.MemoryLimit != "6g" || l.MemorySwapLimit != "8g" || l.PidsLimit != nil || l.OOMScoreAdj != 600 ||
		l.LeaseReconcile != 30*time.Second || l.LoginReconcile != 5*time.Minute || l.ResolverRefresh != 5*time.Minute ||
		l.CommissionReconcile != time.Hour || l.ProvisionConnectTimeout != 30*time.Second {
		t.Fatalf("defaults: %+v", l)
	}
	t.Setenv("QITS_SYSTEM_URL", "http://system.internal:8080/")
	t.Setenv("QITS_WORKSPACES_PIDS_LIMIT", "4096")
	t.Setenv("QITS_WORKSPACES_AUTO_PUSH_ENABLED", "FALSE")
	if c, err = Load(); err != nil {
		t.Fatal(err)
	}
	if c.Lifecycle.SystemURL != "http://system.internal:8080" || *c.Lifecycle.PidsLimit != 4096 || c.Lifecycle.AutoPush {
		t.Fatalf("settings: %+v", c.Lifecycle)
	}
}

// A lifecycle setting that cannot be read stops the start, named.
func TestLifecycleRefusesBadSettings(t *testing.T) {
	for name, value := range map[string]string{
		"QITS_WORKSPACES_DAEMON_HOST":              "a.b",
		"QITS_WORKSPACES_AUTO_PUSH_ENABLED":        "maybe",
		"QITS_WORKSPACES_PIDS_LIMIT":               "-1",
		"QITS_WORKSPACES_OOM_SCORE_ADJ":            "5000",
		"QITS_WORKSPACES_LEASE_RECONCILE_INTERVAL": "soon",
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
