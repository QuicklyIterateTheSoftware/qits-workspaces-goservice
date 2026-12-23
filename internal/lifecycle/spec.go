package lifecycle

import (
	"fmt"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
)

// plane is the Java WorkspaceAddressPlane: the public domain a container
// reaches the platform by. Every host is <app>.qits.<domain>.
type plane struct{ domain string }

// newPlane folds the domain, refusing one no container could dial home to:
// blank, without a dot, or local (EDGE_PLANE_UNCONFIGURED).
func newPlane(domain string) (plane, error) {
	d := strings.Trim(strings.ToLower(strings.TrimSpace(domain)), ".")
	if d == "" || !strings.Contains(d, ".") || d == "localhost" || strings.HasSuffix(d, ".localhost") {
		return plane{}, fmt.Errorf("%s: QITS_DOMAIN '%s' is not a public domain", codeEdgeUnconfigured, strings.TrimSpace(domain))
	}
	return plane{domain: d}, nil
}

func (p plane) host(app string) string { return app + ".qits." + p.domain }

// workKey is the work volume a row's leases share: ws-<rowId>.
func workKey(rowID int64) string { return "ws-" + strconv.FormatInt(rowID, 10) }

// composeSpec is the Java RunnerWorkspaceSpecs.compose over
// WorkspaceContainerFactory: the image, the env a workspace-daemon dials home
// with, its identity, its token, the git identity and the cache homes, and
// the limits. HOME, CLAUDE_CONFIG_DIR and BUILDKIT_HOST are qits-system's
// policy and never sent.
//
// Project gives the container the session files of its own project only
// (qits-4739). The caller refuses a repository without one, and forPerson
// takes it off an ad-hoc lease.
//
// anchors is the platform CA bundle held now (QITS_TRUST_ANCHORS), left out
// when blank. The container's qits-trust-init installs it in every trust
// store; without it the egress proxy stays off, and hosts that qits-egress
// fronts with a platform-CA certificate fail TLS (qits-2525). It is read only
// for a new lease, so a CA rotation never changes a held lease's spec.
func composeSpec(s config.Lifecycle, p plane, row workspaceRow, repo Repository, anchors, agentConfigJSON string) leases.LeaseSpec {
	id := strconv.FormatInt(row.ID, 10)
	env := map[string]string{
		"TZ":                                      s.Timezone,
		"QITS_WORKSPACE_DAEMON_URL":               "wss://" + p.host(s.DaemonHost) + "/workspaces/daemon/" + id,
		"QITS_PLATFORM_MCP_URL":                   "https://" + p.host("mcp") + "/mcp",
		"QITS_WORKSPACE_DAEMON_GIT_BASE_URL":      "https://" + p.host("githost") + "/git",
		"QITS_WORKSPACE_DAEMON_API_BASE_PATH":     "/workspaces/container/" + id + "/",
		"QITS_WORKSPACE_DAEMON_WORKSPACE_ID":      row.WorkspaceID,
		"QITS_WORKSPACE_DAEMON_REPOSITORY_ID":     row.RepositoryID,
		"QITS_WORKSPACE_DAEMON_PROJECT_ID":        repo.ProjectID,
		"QITS_WORKSPACE_DAEMON_REPO_NAME":         repo.Name,
		"QITS_WORKSPACE_DAEMON_AUTO_PUSH_ENABLED": strconv.FormatBool(s.AutoPush),
		"QITS_WORKSPACE_DAEMON_API_TOKEN":         s.DaemonAPIToken,
		"GIT_AUTHOR_NAME":                         "qits",
		"GIT_AUTHOR_EMAIL":                        "qits@local",
		"GIT_COMMITTER_NAME":                      "qits",
		"GIT_COMMITTER_EMAIL":                     "qits@local",
		"KIMI_CODE_HOME":                          "/claude-home/.kimi-code",
		"MAVEN_OPTS":                              "-Dmaven.repo.local=/caches/m2",
		"npm_config_store_dir":                    "/caches/pnpm/store",
		"QITS_DOMAIN":                             p.domain,
	}
	// Told only where it is not the domain's (qits-4830): every other
	// platform's workspaces keep the environment they have.
	if s.GoModulePrefix != "" && s.GoModulePrefix != "qits."+p.domain {
		env["QITS_GO_MODULE_PREFIX"] = s.GoModulePrefix
	}
	if row.Token != "" {
		env["QITS_TOKEN"] = row.Token
		env["QITS_TOKEN_SUBJECT"] = row.TokenSubject
		env["GIT_CONFIG_GLOBAL"] = "/etc/qits-gitconfig"
		env["QITS_GIT_AUTH_HOST"] = p.host("githost")
	}
	if strings.TrimSpace(anchors) != "" {
		env["QITS_TRUST_ANCHORS"] = anchors
	}
	if strings.TrimSpace(agentConfigJSON) != "" {
		env["QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION"] = agentConfigJSON
		env["QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION_PATH"] = AgentConfigurationPath
	}
	if row.ProjectAgents {
		// The project's agents read one checkout, which the daemon keeps at the newest release.
		env["QITS_WORKSPACE_DAEMON_CHECKOUT"] = "release"
	}
	limits := &leases.Limits{Memory: s.MemoryLimit, MemorySwap: s.MemorySwapLimit, CPUs: s.CPUs, PidsLimit: s.PidsLimit}
	adj := s.OOMScoreAdj
	limits.OOMScoreAdj = &adj
	return leases.LeaseSpec{
		Image:  "registry." + "qits." + p.domain + "/qits/workspace:" + s.ImageVersion,
		Env:    env,
		User:   "1000",
		Limits: limits,
		// The same id a desk's lease names, so both see one project's sessions.
		Project: repo.ProjectID,
	}
}

// workspaceRow is what composeSpec reads of a row.
type workspaceRow struct {
	ID           int64
	WorkspaceID  string
	RepositoryID string
	Token        string
	TokenSubject string
	// ProjectAgents: the workspace a project's own agents share (qits-4851).
	ProjectAgents bool
}
