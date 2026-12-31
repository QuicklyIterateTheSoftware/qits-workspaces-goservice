package docker

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The build's own Dockerfile pins a calver of qits/workspace, and the
// embedded copy is the file on disk.
func TestTheDockerfilePinsTheWorkspaceImage(t *testing.T) {
	raw, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != dockerfile {
		t.Fatal("the embedded Dockerfile is not the one on disk")
	}
	v, err := WorkspaceVersion()
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^\d{4}\.\d{3,4}\.\d{1,6}$`).MatchString(v) {
		t.Fatalf("not a released version: %q", v)
	}
	want := "ARG " + WorkspaceArg + "=registry.qits.${QITS_DOMAIN}/" + WorkspaceImage + ":" + v + "\n"
	if !strings.Contains(dockerfile, want) {
		t.Fatalf("the pin is not the one line the bump train edits: want %q", want)
	}
}

// The build's own Dockerfile pins a calver of qits-platform-access-mcp-service for /usr/local/bin/qits (qits-6045).
func TestTheDockerfilePinsTheQitsCLIImage(t *testing.T) {
	re := regexp.MustCompile(`(?m)^ARG QITS_CLI_IMAGE=registry\.qits\.\$\{QITS_DOMAIN\}/qits/qits-platform-access-mcp-service:(\d{4}\.\d{3,4}\.\d{1,6})$`)
	m := re.FindStringSubmatch(dockerfile)
	if len(m) != 2 {
		t.Fatalf("Dockerfile must declare ARG QITS_CLI_IMAGE=registry.qits.${QITS_DOMAIN}/qits/qits-platform-access-mcp-service:<calver>")
	}
	if !strings.Contains(dockerfile, "FROM ${QITS_CLI_IMAGE} AS qits-cli\n") {
		t.Fatalf("Dockerfile must define the qits-cli stage from QITS_CLI_IMAGE")
	}
	if !strings.Contains(dockerfile, "COPY --from=qits-cli --chown=1001:root --chmod=0755 /work/qits /usr/local/bin/qits\n") {
		t.Fatalf("Dockerfile must copy /work/qits from qits-cli to /usr/local/bin/qits")
	}
}

func TestThePinsShape(t *testing.T) {
	for file, want := range map[string]string{
		"ARG WORKSPACE_IMAGE=registry.qits.${QITS_DOMAIN}/qits/workspace:2026.1213.221832\n": "2026.1213.221832",
		"ARG A=1 WORKSPACE_IMAGE=localhost:5000/qits/workspace:v1":                           "v1",
		"arg WORKSPACE_IMAGE=qits/workspace:v2\r\n":                                          "v2",
	} {
		if got, err := workspaceVersion(file); err != nil || got != want {
			t.Errorf("%q: %q %v", file, got, err)
		}
	}
	for _, file := range []string{
		"",
		"ARG WORKSPACE_IMAGE",
		"ARG WORKSPACE_IMAGE=registry.qits.x/qits/workspace",
		"ARG WORKSPACE_IMAGE=registry.qits.x/qits/workspace-base:1",
		"ARG WORKSPACE_IMAGE=registry.qits.x/qits/project-agent:1",
		"ARG WORKSPACE_IMAGE=registry.qits.x/qits/workspace:${V}",
		"ARG WORKSPACE_IMAGE=qits/workspace:1\nARG WORKSPACE_IMAGE=qits/workspace:2",
		"# ARG WORKSPACE_IMAGE=qits/workspace:1",
	} {
		if got, err := workspaceVersion(file); err == nil {
			t.Errorf("%q: read %q", file, got)
		}
	}
}
