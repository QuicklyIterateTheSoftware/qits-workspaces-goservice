package projectmemory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/redact"
)

// The daemon's doors and its limits.
const (
	listPath    = "memory-files"
	contentPath = "memory-files/content"

	maxFiles   = 1000
	maxContent = 1 << 20
	maxName    = 255

	// codeNoSuchFile is the code of its 404 about a file.
	codeNoSuchFile = "NO_SUCH_MEMORY_FILE"
	// wireTime is a file's time on the wire.
	wireTime = "2006-01-02T15:04:05.000Z"
)

// What the daemon may answer beside a success.
var (
	// ErrNoDoors: the daemon is older than the memory files.
	ErrNoDoors = errors.New("the daemon does not know the memory files")
	// ErrChanged: the file is not, or no longer, what the call expected.
	ErrChanged = errors.New("the file changed meanwhile")
	// ErrNoFile: there is no such file.
	ErrNoFile = errors.New("there is no such file")
	// errUnanswered: the daemon did not answer, so the next call would not be answered either.
	errUnanswered = errors.New("the daemon did not answer")
	// errBinary: the file holds a NUL. It is no text, whatever its name says, and is left alone.
	errBinary   = errors.New("the file is no text")
	errNotFound = errors.New("the daemon answered 404")
)

// Daemon calls a workspace's daemon. *daemonhost.Client is one.
type Daemon interface {
	Do(ctx context.Context, workspaceID int64, req daemonhost.Request) (*daemonhost.Answer, error)
}

// Volume is the memory files on the sessions volume of one workspace, through its daemon's doors
// (qits-workspace-godaemon). Every answer is checked before it is believed. No error holds any content.
type Volume struct {
	Daemon      Daemon
	WorkspaceID int64
}

// Listing is what a volume has.
type Listing struct {
	VolumeID uuid.UUID
	// Complete is false when a file may be there that is not listed.
	Complete bool
	Files    []File
	// Skipped are paths that are there and cannot be synced.
	Skipped []string
}

// File is a memory file: its path is <folder>/<file>. SHA256 is of its content with the platform tokens masked.
type File struct {
	Path     string
	SHA256   string
	Modified time.Time
}

var (
	name = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	hash = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func validName(s string) bool {
	return len(s) <= maxName && name.MatchString(s) && s != "." && s != ".."
}

func validFile(s string) bool {
	return validName(s) && strings.HasSuffix(s, ".md") && !strings.HasPrefix(s, ".")
}

func validPath(p string) bool {
	folder, file, ok := strings.Cut(p, "/")
	return ok && validName(folder) && validFile(file)
}

func sha(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// List lists the files. What it cannot make sense of never reads as a file that is gone: a wrong
// entry makes its path a skipped one, and the listing an incomplete one when it names no path.
func (v Volume) List(ctx context.Context) (Listing, error) {
	a, err := v.do(ctx, http.MethodGet, listPath, nil, nil)
	if err == errNotFound { // no code: a daemon from before the doors
		err = ErrNoDoors
	}
	if err != nil {
		return Listing{}, err
	}
	var raw struct {
		VolumeID string            `json:"volumeId"`
		Complete bool              `json:"complete"`
		Files    []json.RawMessage `json:"files"`
		Skipped  []string          `json:"skipped"`
	}
	if a.JSON(&raw) != nil || raw.Files == nil {
		return Listing{}, errors.New("the daemon's list of the memory files cannot be read")
	}
	id, err := uuid.Parse(raw.VolumeID)
	if err != nil || id == uuid.Nil {
		return Listing{}, errors.New("the daemon's list of the memory files names no volume")
	}
	if len(raw.Files) > maxFiles {
		return Listing{}, fmt.Errorf("the daemon listed %d memory files, more than %d", len(raw.Files), maxFiles)
	}
	out := Listing{VolumeID: id, Complete: raw.Complete}
	skip := func(path string) {
		if validPath(path) {
			out.Skipped = append(out.Skipped, path)
		} else {
			out.Complete = false
		}
	}
	for _, p := range raw.Skipped {
		skip(p)
	}
	for _, entry := range raw.Files {
		var f struct {
			Path       string `json:"path"`
			SHA256     string `json:"sha256"`
			Size       int64  `json:"size"`
			ModifiedAt string `json:"modifiedAt"`
		}
		wrong := json.Unmarshal(entry, &f) != nil
		at, err := time.Parse(time.RFC3339Nano, f.ModifiedAt)
		if wrong || err != nil || !validPath(f.Path) || !hash.MatchString(f.SHA256) || f.Size < 0 || f.Size > maxContent {
			skip(f.Path)
			continue
		}
		out.Files = append(out.Files, File{Path: f.Path, SHA256: f.SHA256, Modified: at})
	}
	return out, nil
}

// Read reads one file, its tokens masked. ErrNoFile when it is not there.
func (v Volume) Read(ctx context.Context, path string) (File, []byte, error) {
	a, err := v.do(ctx, http.MethodGet, contentPath, url.Values{"path": {path}}, nil)
	if err != nil {
		return File{}, nil, err
	}
	var raw struct {
		Path       string  `json:"path"`
		SHA256     string  `json:"sha256"`
		ModifiedAt string  `json:"modifiedAt"`
		Content    *string `json:"content"`
	}
	// The JSON decoder would mend wrong UTF-8 in silence; the hash would then not match either.
	if !utf8.Valid(a.Body) || a.JSON(&raw) != nil || raw.Content == nil || raw.Path != path {
		return File{}, nil, errors.New("the daemon's answer is not that file")
	}
	if len(*raw.Content) > maxContent {
		return File{}, nil, fmt.Errorf("the file is over %d bytes", maxContent)
	}
	at, err := time.Parse(time.RFC3339Nano, raw.ModifiedAt)
	if err != nil {
		return File{}, nil, errors.New("the daemon named no modified time")
	}
	content := []byte(redact.Tokens(*raw.Content))
	if sha(content) != raw.SHA256 {
		return File{}, nil, errors.New("the content is not what its hash says")
	}
	if bytes.IndexByte(content, 0) >= 0 {
		return File{}, nil, errBinary
	}
	return File{Path: path, SHA256: raw.SHA256, Modified: at}, content, nil
}

// Write writes one file, which must still have the hash expected, or not be there when that is "".
// ErrChanged when it is not so; nothing was written then.
func (v Volume) Write(ctx context.Context, path string, content []byte, modified time.Time, expected string) error {
	body := struct {
		Path           string  `json:"path"`
		Content        string  `json:"content"`
		ModifiedAt     string  `json:"modifiedAt"`
		ExpectedSHA256 *string `json:"expectedSha256"`
	}{Path: path, Content: string(content), ModifiedAt: modified.UTC().Format(wireTime)}
	if expected != "" {
		body.ExpectedSHA256 = &expected
	}
	a, err := v.do(ctx, http.MethodPut, contentPath, nil, body)
	if err != nil {
		return err
	}
	var raw struct {
		SHA256 string `json:"sha256"`
	}
	if a.JSON(&raw) != nil || raw.SHA256 != sha(content) {
		return errors.New("the daemon did not confirm the content it was sent")
	}
	return nil
}

// Delete deletes one file, which must still have the hash expected: ErrChanged, or ErrNoFile, when not.
func (v Volume) Delete(ctx context.Context, path, expected string) error {
	_, err := v.do(ctx, http.MethodDelete, contentPath, url.Values{"path": {path}, "expectedSha256": {expected}}, nil)
	return err
}

func (v Volume) do(ctx context.Context, method, path string, query url.Values, body any) (*daemonhost.Answer, error) {
	a, err := v.Daemon.Do(ctx, v.WorkspaceID, daemonhost.Request{Method: method, Path: path, Query: query, Body: body})
	var unread *daemonhost.Unread
	switch {
	case errors.As(err, &unread):
		return nil, err // it answered, and this one answer is lost
	case err != nil:
		return nil, fmt.Errorf("%w: %w", errUnanswered, err)
	case a.Status == http.StatusOK:
		return a, nil
	case a.Status == http.StatusConflict:
		return nil, ErrChanged
	case a.Status == http.StatusNotFound:
		var e struct {
			Code string `json:"code"`
		}
		if _ = a.JSON(&e); e.Code == codeNoSuchFile {
			return nil, ErrNoFile
		}
		return nil, errNotFound
	}
	return nil, fmt.Errorf("the daemon answered %d", a.Status)
}
