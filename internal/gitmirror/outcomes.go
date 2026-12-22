package gitmirror

import (
	"strings"
)

// Error is a git operation the mirror could not carry out at all: a failed
// fetch, a worktree that could not be made, a commit git refused. It is
// Java's GitMirrorException.
//
// A conflicted merge, a tag name already taken and a refused push are not
// errors: they come back as MergeOutcome, TagOutcome and PushOutcome, because
// the caller answers each one differently.
type Error struct {
	Message string
	Err     error // the cause, or nil
}

func (e *Error) Error() string {
	if e.Err == nil {
		return e.Message
	}
	return e.Message + ": " + e.Err.Error()
}

func (e *Error) Unwrap() error { return e.Err }

func fail(msg string, err error) *Error { return &Error{Message: msg, Err: err} }

// AheadBehind is how far a branch is ahead of and behind another. Both nil
// (Unknown) means git could not compare them, most often a branch the mirror
// has not fetched yet. That is not InStep: a cleanup that read "unknown" as
// "in step" would delete unmerged work.
type AheadBehind struct {
	Ahead  *int
	Behind *int
}

// InStep is 0 ahead and 0 behind.
func InStep() AheadBehind { return counts(0, 0) }

// Unknown is a comparison git could not make.
func Unknown() AheadBehind { return AheadBehind{} }

// Known reports whether git could compare the two.
func (a AheadBehind) Known() bool { return a.Ahead != nil && a.Behind != nil }

func counts(ahead, behind int) AheadBehind { return AheadBehind{Ahead: &ahead, Behind: &behind} }

// Identity is who every commit the mirror makes is attributed to. It is
// passed both as environment (which beats every git config level, so an
// inherited GIT_AUTHOR_* cannot win) and as -c arguments (so the argv says
// it too).
type Identity struct {
	Name  string
	Email string
}

func (i Identity) env() []string {
	return []string{
		"GIT_AUTHOR_NAME=" + i.Name, "GIT_AUTHOR_EMAIL=" + i.Email,
		"GIT_COMMITTER_NAME=" + i.Name, "GIT_COMMITTER_EMAIL=" + i.Email,
	}
}

func (i Identity) inlineArgs() []string {
	return []string{"-c", "user.email=" + i.Email, "-c", "user.name=" + i.Name}
}

// MergeOutcome is what a merge (previewed or staged in a worktree) came to.
// A conflict is an answer: the caller turns it into a 409 with the files.
type MergeOutcome struct {
	Clean           bool
	ConflictedPaths []string // empty when clean
	Output          string   // git's own words
}

// TagOutcome is what `git tag -a` came to. AlreadyExists is the version
// uniqueness check: the mirror was refreshed from the host first, so its
// tags are the host's.
type TagOutcome struct {
	Created       bool
	AlreadyExists bool
	Output        string
}

// PushOutcome is what receive-pack said. A refused push is an answer; a push
// that never happened (no transport, a timeout) is an *Error.
type PushOutcome struct {
	Accepted bool // git exited 0
	Output   string
}

// SaysAlreadyExists reports git's words for a ref that is already there.
func (p PushOutcome) SaysAlreadyExists() bool {
	return strings.Contains(strings.ToLower(p.Output), "already exists")
}

// RemoteRefusal is the git host's reason from a "[remote rejected]" or
// "[remote failure]" line: the text in the trailing parentheses, else the
// whole line. "" when there is no such line.
func (p PushOutcome) RemoteRefusal() string {
	for _, line := range strings.Split(p.Output, "\n") {
		if !strings.Contains(line, "[remote rejected]") && !strings.Contains(line, "[remote failure]") {
			continue
		}
		open := strings.IndexByte(line, '(')
		end := strings.LastIndexByte(line, ')')
		if open >= 0 && end > open {
			return strings.TrimSpace(line[open+1 : end])
		}
		return strings.TrimSpace(line)
	}
	return ""
}

// SaysNotFastForward reports a push refused as not a fast-forward: a race
// lost to another writer.
func (p PushOutcome) SaysNotFastForward() bool {
	lower := strings.ToLower(p.Output)
	return strings.Contains(lower, "non-fast-forward") || strings.Contains(lower, "fetch first") ||
		strings.Contains(lower, "[rejected]")
}

// SaysMoved reports a delete refused because the branch is no longer at the
// commit it named: "stale info" when git saw it in the host's ref list, "but
// expected" (newer git: "incorrect old value") when the host found it while
// deleting.
func (p PushOutcome) SaysMoved() bool {
	return !p.Accepted && (strings.Contains(p.Output, "(stale info)") || strings.Contains(p.Output, "but expected") ||
		strings.Contains(p.Output, "(incorrect old value provided)"))
}

// Ref is one refspec. An empty Source deletes Destination, and only while it
// is at Expected, which a delete must name and nothing else may.
type Ref struct {
	Source      string
	Destination string
	Expected    string
}

// Update moves destination to source.
func Update(source, destination string) Ref { return Ref{Source: source, Destination: destination} }

// Branch moves refs/heads/<branch> to source.
func Branch(source, branch string) Ref { return Update(source, "refs/heads/"+branch) }

// Tag moves refs/tags/<tag> to source.
func Tag(source, tag string) Ref { return Update(source, "refs/tags/"+tag) }

// DeleteBranch removes refs/heads/<branch> while it is at commit, a full sha.
func DeleteBranch(branch, commit string) Ref {
	return Ref{Destination: "refs/heads/" + branch, Expected: commit}
}

func (r Ref) refspec() string { return r.Source + ":" + r.Destination }

// PushSpec is one `git push`: its refs, its push options and whether it is
// all or nothing. There is no force flag, on purpose: every push is a
// fast-forward compare-and-swap, so no caller can overwrite a release. A
// delete names the commit it expects (Ref.Expected).
type PushSpec struct {
	Refs    []Ref
	Options []string
	Atomic  bool
}

// Push is a push of refs, with no options, not atomic.
func Push(refs ...Ref) PushSpec { return PushSpec{Refs: refs} }

// WithOption is the same push carrying --push-option=<option>, which the git
// host's protection hook reads.
func (s PushSpec) WithOption(option string) PushSpec {
	s.Options = append(append([]string(nil), s.Options...), option)
	return s
}

// AsAtomic is the same push, all refs or none.
func (s PushSpec) AsAtomic() PushSpec {
	s.Atomic = true
	return s
}
