// Package config reads the service's settings from the environment.
package config

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// Required are the settings the service cannot start without. The deployer
// injects them for the resources in .config/qits/deployments.yml. There is
// no default and no way to switch them off.
var Required = []string{
	"QITS_RESOURCE_DB_URL",
	"QITS_RESOURCE_EVENTSTREAM_URL",
	"QITS_RESOURCE_IDP_CLIENT_ID",
	"QITS_RESOURCE_IDP_CLIENT_SECRET",
}

// DefaultDaemonAPIToken is the daemon's bearer when none is configured.
const DefaultDaemonAPIToken = "qits-workspace-daemon"

// Config is every setting the service reads. Load fills it from the
// environment; tests build it directly.
type Config struct {
	// Addr is where the HTTP server listens (QITS_HTTP_ADDR, default :8080).
	Addr string
	// DBRetryDeadline is how long a database call waits out a database that
	// is not there yet (QITS_WORKSPACES_DB_RETRY_DEADLINE, default 15s;
	// "15S" and "PT15S" too).
	DBRetryDeadline time.Duration
	// DaemonAPIToken is the bearer every call into a workspace daemon
	// presents, the value the daemon's container is given
	// (QITS_WORKSPACE_DAEMON_API_TOKEN, default qits-workspace-daemon, as
	// qits.workspace.daemon-api-token in Java).
	DaemonAPIToken string
	// Lifecycle is the workspace lifecycle's settings (qits-3341).
	Lifecycle Lifecycle
	// Agents is the agent machinery's settings (qits-3344).
	Agents Agents
	// Git is the git host and the mirrors (qits-3347).
	Git Git
	// Sessions is the prompt drafts' and the transcript store's settings (qits-3345).
	Sessions Sessions
	// Waits is the declared waits' settings (qits-3346).
	Waits Waits
}

// Load reads the configuration from the environment. It refuses when a
// required setting is missing, naming every missing one.
func Load() (Config, error) {
	var missing []string
	for _, name := range Required {
		if strings.TrimSpace(os.Getenv(name)) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("missing required settings: %s", strings.Join(missing, ", "))
	}
	c := Config{
		Addr:           get("QITS_HTTP_ADDR", ":8080"),
		DaemonAPIToken: get("QITS_WORKSPACE_DAEMON_API_TOKEN", DefaultDaemonAPIToken),
	}
	var err error
	if c.DBRetryDeadline, err = duration("QITS_WORKSPACES_DB_RETRY_DEADLINE", 15*time.Second); err != nil {
		return Config{}, err
	}
	if c.Lifecycle, err = loadLifecycle(); err != nil {
		return Config{}, err
	}
	c.Lifecycle.DaemonAPIToken = c.DaemonAPIToken
	if c.Agents, err = loadAgents(); err != nil {
		return Config{}, err
	}
	if c.Git, err = loadGit(c.Lifecycle.Domain); err != nil {
		return Config{}, err
	}
	if c.Sessions, err = loadSessions(); err != nil {
		return Config{}, err
	}
	if c.Waits, err = loadWaits(c.Lifecycle.Domain); err != nil {
		return Config{}, err
	}
	return c, nil
}

func get(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

func duration(name string, def time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	// Quarkus spells durations 15S or PT15S.
	d, err := time.ParseDuration(strings.TrimPrefix(strings.ToLower(v), "pt"))
	if err != nil || d <= 0 {
		return def, fmt.Errorf("%s: %q is not a positive duration such as 15s or 1m", name, v)
	}
	return d, nil
}
