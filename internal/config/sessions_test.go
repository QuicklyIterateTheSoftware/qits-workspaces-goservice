package config

import (
	"strings"
	"testing"
)

// sessionSettings are the prompt and transcript settings (qits-3345), all optional.
var sessionSettings = []string{"QITS_WORKSPACES_DATA_DIR", "QITS_WORKSPACES_TRANSCRIPT_STORE_ROOT",
	"QITS_WORKSPACES_PROMPT_DRAFT_MAX_BYTES", "QITS_WORKSPACES_PROMPT_ATTACHMENT_MAX_BYTES"}

func setSessions(t *testing.T) {
	t.Helper()
	set(t)
	for _, name := range sessionSettings {
		t.Setenv(name, "")
	}
}

// The defaults are the Java service's: the store under the data volume, 2 MiB limits.
func TestSessionsDefaults(t *testing.T) {
	setSessions(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if s := c.Sessions; s.TranscriptRoot != "/data/workspaces/transcripts" || s.DraftMaxBytes != 2097152 || s.AttachmentMaxBytes != 2097152 {
		t.Fatalf("%+v", s)
	}
}

func TestSessionsReadsSettings(t *testing.T) {
	setSessions(t)
	t.Setenv("QITS_WORKSPACES_DATA_DIR", "/srv/ws")
	t.Setenv("QITS_WORKSPACES_PROMPT_DRAFT_MAX_BYTES", "1024")
	t.Setenv("QITS_WORKSPACES_PROMPT_ATTACHMENT_MAX_BYTES", " 4096 ")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if s := c.Sessions; s.TranscriptRoot != "/srv/ws/transcripts" || s.DraftMaxBytes != 1024 || s.AttachmentMaxBytes != 4096 {
		t.Fatalf("%+v", s)
	}
	t.Setenv("QITS_WORKSPACES_TRANSCRIPT_STORE_ROOT", "/elsewhere")
	if c, _ := Load(); c.Sessions.TranscriptRoot != "/elsewhere" {
		t.Fatalf("%+v", c.Sessions)
	}
}

func TestSessionsRefusesABadLimit(t *testing.T) {
	for _, name := range sessionSettings[2:] {
		for _, v := range []string{"many", "0", "-1", "67108865"} {
			setSessions(t)
			t.Setenv(name, v)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("%s=%q: %v", name, v, err)
			}
		}
	}
}
