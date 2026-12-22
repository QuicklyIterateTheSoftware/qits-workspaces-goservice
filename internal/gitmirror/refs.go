package gitmirror

import (
	"fmt"
	"regexp"
	"strings"
)

// The checks every operation runs on what a caller names, before git sees
// it. Each argument also goes after --end-of-options, so git never reads it
// as an option; the checks make the refusal an *Error with a clear message
// instead of a git failure.

// checkRefName refuses a branch, tag or full ref name that git's
// check-ref-format would refuse, or that starts with '-'.
func checkRefName(what, name string) error {
	bad := func(why string) error { return fail(fmt.Sprintf("%q is not a valid %s: %s", name, what, why), nil) }
	switch {
	case name == "":
		return bad("it is empty")
	case strings.HasPrefix(name, "-"):
		return bad("it starts with '-'")
	case name == "@":
		return bad("it is '@'")
	case strings.HasSuffix(name, "/"), strings.HasSuffix(name, "."):
		return bad("it ends with '/' or '.'")
	case strings.Contains(name, ".."), strings.Contains(name, "@{"), strings.Contains(name, "//"):
		return bad("it holds '..', '@{' or '//'")
	}
	for _, c := range name {
		if c < 0x20 || c == 0x7f || strings.ContainsRune(" ~^:?*[\\", c) {
			return bad("it holds a space, a control character or one of ~^:?*[\\")
		}
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return bad("a part starts with '.' or ends with '.lock'")
		}
	}
	return nil
}

// checkRev refuses a revision (a ref, a sha, HEAD, rev^{commit}) that is
// empty, starts with '-' or holds whitespace or a control character.
func checkRev(rev string) error {
	if rev == "" || strings.HasPrefix(rev, "-") {
		return fail(fmt.Sprintf("%q is not a revision: it is empty or starts with '-'", rev), nil)
	}
	for _, c := range rev {
		if c <= 0x20 || c == 0x7f {
			return fail(fmt.Sprintf("%q is not a revision: it holds whitespace or a control character", rev), nil)
		}
	}
	return nil
}

// checkRevs is checkRev for each rev.
func checkRevs(revs ...string) error {
	for _, rev := range revs {
		if err := checkRev(rev); err != nil {
			return err
		}
	}
	return nil
}

var fullSha = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// checkSpec refuses a push that could do more than its refs say: a source
// starting with '+' (a forced update) or holding ':', a destination that is
// not a valid full ref, a delete that names no commit, an update that names
// one (git would read it as leave to force), or an option with a control
// character.
func checkSpec(spec PushSpec) error {
	if len(spec.Refs) == 0 {
		return fail("A push needs at least one ref", nil)
	}
	for _, ref := range spec.Refs {
		if ref.Source == "" && !fullSha.MatchString(ref.Expected) {
			return fail(fmt.Sprintf("The delete of %q names no full commit sha it expects, but %q", ref.Destination, ref.Expected), nil)
		}
		if ref.Source != "" {
			if ref.Expected != "" {
				return fail(fmt.Sprintf("The push to %q names an expected commit; only a delete may", ref.Destination), nil)
			}
			if strings.HasPrefix(ref.Source, "+") || strings.Contains(ref.Source, ":") {
				return fail(fmt.Sprintf("%q is not a push source: a '+' would force it", ref.Source), nil)
			}
			if err := checkRev(ref.Source); err != nil {
				return err
			}
		}
		if !strings.HasPrefix(ref.Destination, "refs/") {
			return fail(fmt.Sprintf("%q is not a full ref", ref.Destination), nil)
		}
		if err := checkRefName("ref", ref.Destination); err != nil {
			return err
		}
	}
	for _, option := range spec.Options {
		for _, c := range option {
			if c < 0x20 || c == 0x7f {
				return fail(fmt.Sprintf("%q is not a push option: it holds a control character", option), nil)
			}
		}
	}
	return nil
}
