// Package config reads the service's settings from the environment.
package config

import (
	"fmt"
	"os"
	"strconv"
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
	// TLSAddr is where the HTTPS server listens when the deployer hands over
	// a certificate (QITS_HTTPS_ADDR, default :443).
	TLSAddr string
	// Ingress says which parts of direct ingress (qits-3260) are on when the
	// deployer hands over a certificate.
	Ingress Ingress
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
	// TUI is the web TUI session settings (qits-6045).
	TUI TUI
}

// Ingress are the switches of direct ingress (qits-3260). They act only
// when the deployer sets QITS_TLS_CERT_FILE and QITS_TLS_KEY_FILE
// (`tls: wildcard`): without the certificate nothing of direct ingress is on,
// whatever they say. Each is a setting, so it can be turned off without a
// release (`qits deployments settings set`).
type Ingress struct {
	// TLS: false keeps all of direct ingress off, the certificate
	// notwithstanding (QITS_INGRESS_TLS_ENABLED, default true).
	TLS bool
	// Gate: the credential check in front of the service, on both ports
	// (QITS_INGRESS_AUTH_ENABLED, default true).
	Gate bool
	// CORS: the edge's CORS rules (QITS_INGRESS_CORS_ENABLED, default true).
	CORS bool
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
		TLSAddr:        get("QITS_HTTPS_ADDR", ":443"),
		DaemonAPIToken: get("QITS_WORKSPACE_DAEMON_API_TOKEN", DefaultDaemonAPIToken),
	}
	var err error
	if c.Ingress.TLS, err = boolean("QITS_INGRESS_TLS_ENABLED", true); err != nil {
		return Config{}, err
	}
	if c.Ingress.Gate, err = boolean("QITS_INGRESS_AUTH_ENABLED", true); err != nil {
		return Config{}, err
	}
	if c.Ingress.CORS, err = boolean("QITS_INGRESS_CORS_ENABLED", true); err != nil {
		return Config{}, err
	}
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
	if c.TUI, err = loadTUI(); err != nil {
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

func boolean(name string, def bool) (bool, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def, fmt.Errorf("%s: %q is neither true nor false", name, v)
	}
	return b, nil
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
