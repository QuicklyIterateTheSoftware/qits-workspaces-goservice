package config

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// DefaultDataDir is the service's own tree, on the volume mounted at /data
// (QITS_WORKSPACES_DATA_DIR, as the Java image sets it).
const DefaultDataDir = "/data/workspaces"

// Sessions is what the prompt drafts, their images and the transcript store read (qits-3345).
type Sessions struct {
	// TranscriptRoot is where the daemons' transcripts are kept
	// (QITS_WORKSPACES_TRANSCRIPT_STORE_ROOT, default <QITS_WORKSPACES_DATA_DIR>/transcripts).
	TranscriptRoot string
	// DraftMaxBytes caps a draft's content and serialized prompt together
	// (QITS_WORKSPACES_PROMPT_DRAFT_MAX_BYTES, default 2097152).
	DraftMaxBytes int64
	// AttachmentMaxBytes caps one image (QITS_WORKSPACES_PROMPT_ATTACHMENT_MAX_BYTES, default
	// 2097152).
	AttachmentMaxBytes int64
}

func loadSessions() (Sessions, error) {
	s := Sessions{TranscriptRoot: get("QITS_WORKSPACES_TRANSCRIPT_STORE_ROOT",
		filepath.Join(get("QITS_WORKSPACES_DATA_DIR", DefaultDataDir), "transcripts"))}
	var err error
	if s.DraftMaxBytes, err = bytesSetting("QITS_WORKSPACES_PROMPT_DRAFT_MAX_BYTES", 2<<20); err != nil {
		return s, err
	}
	if s.AttachmentMaxBytes, err = bytesSetting("QITS_WORKSPACES_PROMPT_ATTACHMENT_MAX_BYTES", 2<<20); err != nil {
		return s, err
	}
	return s, nil
}

// bytesSetting is a positive byte count of at most 64 MiB, the Java service's body limit.
func bytesSetting(name string, def int64) (int64, error) {
	v := strings.TrimSpace(get(name, ""))
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 || n > 64<<20 {
		return def, fmt.Errorf("%s: %q is not a byte count from 1 to 67108864", name, v)
	}
	return n, nil
}
