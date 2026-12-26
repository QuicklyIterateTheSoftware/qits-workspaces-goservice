package projectmemory

import (
	"net/url"
	"regexp"
	"strings"
)

// indexFile is the index of a memory folder, which almost every save changes.
const indexFile = "MEMORY.md"

// link is the target of a Markdown link: [text](target), [text](<target>), [text](target "title").
var link = regexp.MustCompile(`\]\(\s*<?([^)>\s]+)[^)]*\)`)

// linked are the files of the index's own folder that a text links to.
func linked(text string) []string {
	var out []string
	for _, m := range link.FindAllStringSubmatch(text, -1) {
		target, _, _ := strings.Cut(m[1], "#")
		name, err := url.PathUnescape(strings.TrimPrefix(target, "./"))
		if err == nil && validFile(name) {
			out = append(out, name)
		}
	}
	return out
}

// mergeIndex is an index both sides changed: the newer text, and at its end those lines of the older one
// that link to a file which is still held and which the newer text does not link. It is pure, and merging
// its result with either text again changes nothing.
func mergeIndex(newer, older string, stillHeld func(file string) bool) string {
	has := map[string]bool{}
	for _, f := range linked(newer) {
		has[f] = true
	}
	var add []string
	for line := range strings.SplitSeq(older, "\n") {
		for _, f := range linked(line) {
			if !has[f] && stillHeld(f) {
				add = append(add, strings.TrimSuffix(line, "\r"))
				break
			}
		}
	}
	if len(add) == 0 {
		return newer
	}
	if newer != "" && !strings.HasSuffix(newer, "\n") {
		newer += "\n"
	}
	return newer + strings.Join(add, "\n") + "\n"
}
