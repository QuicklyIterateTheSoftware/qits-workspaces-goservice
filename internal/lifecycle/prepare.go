package lifecycle

import (
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
)

// What a container on nodes-control needs made ready on its node's shared volumes before it starts
// (qits-5341). A lease's runner did this with helpers of its own; nodes-control runs no command for
// anybody, so a start requests a short-lived preparation container of its own on the same node, which
// mounts the credential and session volumes whole and runs prepareScript.

// claudeHome is where the credential volume lands in a workspace container, and claudeConfigDir is
// Claude Code's config directory in it, which the runner used to set as CLAUDE_CONFIG_DIR.
const (
	claudeHome      = "/claude-home"
	claudeConfigDir = claudeHome + "/.claude"
)

// sessionFile is one path below /claude-home that a session writes, and the path of the same name in
// the session volume.
type sessionFile struct {
	// Path is relative to /claude-home.
	Path string
	// File is true for a file; else it is a directory.
	File bool
}

// sessionFiles is a copy of qits-system-runner-godaemon's slots.SessionFiles
// (internal/leases/slots/sessions.go, qits-4739), which says why each path is there and why the
// sign-in, the settings and the caches are not. A container on nodes-control mounts its project's
// session volume over exactly these paths, so both homes see one project's sessions while the move
// runs: change the two lists together until the runner is gone (qits-5346).
var sessionFiles = []sessionFile{
	{Path: ".claude/projects"},
	{Path: ".claude/file-history"},
	{Path: ".claude/paste-cache"},
	{Path: ".claude/sessions"},
	{Path: ".claude/session-env"},
	{Path: ".claude/shell-snapshots"},
	{Path: ".claude/plans"},
	{Path: ".claude/debug"},
	{Path: ".claude/todos"},
	{Path: ".claude/tasks"},
	{Path: ".claude/telemetry"},
	{Path: ".gemini/antigravity-cli/brain"},
	{Path: ".cache/claude-cli-nodejs"},
	{Path: ".claude/history.jsonl", File: true},
}

// sessionEntries is the session script's arguments: each ancestor directory once (outermost first),
// then every entry of sessionFiles, a directory ending in /. The runner's sessionEntries
// (internal/leases/sessions.go).
func sessionEntries() []string {
	var parents, entries []string
	for _, f := range sessionFiles {
		var chain []string
		for dir := path.Dir(f.Path); dir != "." && dir != "/"; dir = path.Dir(dir) {
			chain = append(chain, dir+"/")
		}
		for i := len(chain) - 1; i >= 0; i-- {
			if !slices.Contains(parents, chain[i]) {
				parents = append(parents, chain[i])
			}
		}
		if f.File {
			entries = append(entries, f.Path)
		} else {
			entries = append(entries, f.Path+"/")
		}
	}
	return append(parents, entries...)
}

// sessionsAt is where the preparation container mounts the session volume whole. The workspace image
// makes /workspace writable for any uid, and Docker gives a new, empty volume the owner and mode of the
// directory it is first mounted on, so uid 1000 needs no root here (the runner's helper does the same).
const sessionsAt = "/workspace"

// sessionScript makes the entries named by its arguments (a directory ends in /) on the credential
// volume, as mount points, and in the session volume: the runner's SessionFilesScript
// (internal/leases/sessions.go). It never changes what is there, and refuses a symlink, since a mount
// over it would land where it points. With sessions false only the credential volume is there.
func sessionScript(sessions bool) string {
	roots := claudeHome
	if sessions {
		roots += " " + sessionsAt
	}
	return `umask 077
for root in ` + roots + `; do
  for entry in "$@"; do
    path="$root/${entry%/}"
    if [ -L "$path" ]; then echo "$path is a symlink" >&2; exit 1; fi
    case "$entry" in
      */) [ -d "$path" ] || mkdir "$path" || [ -d "$path" ] ||
            { echo "could not make the directory $path" >&2; exit 1; } ;;
      *) [ -f "$path" ] || (set -C; : > "$path") || [ -f "$path" ] ||
            { echo "could not make the file $path" >&2; exit 1; } ;;
    esac
  done
done
umask 022
`
}

// --- Claude Code's first-run keys -----------------------------------------------------------------

// The first-run keys are a copy of qits-system-runner-godaemon's signin.FirstRunKeys
// (internal/signin/firstrun.go, qits-2088): the keys Claude Code asks a person about on its first
// interactive start (onboarding, the trust dialog for /workspace, the upsells, the theme), written into
// the credential volume so an agent starts straight into work. Only an absent key is written (absent or
// null), and a flag also where it reads false; a value somebody set is never overwritten. The runner
// writes them before each lease; the preparation container does it before each start on nodes.

// firstRunVersion is lastOnboardingVersion when claude --version answers nothing usable.
const firstRunVersion = "2.1.283"

const (
	firstRunConfig   = claudeConfigDir + "/.claude.json"
	firstRunSettings = claudeConfigDir + "/settings.json"
)

// cliVersion stands for the CLI's own version, read in the container.
type cliVersion struct{}

type firstRunKey struct {
	File      string
	Path      []string
	Value     any
	KeepFalse bool
}

var firstRunKeys = []firstRunKey{
	{File: firstRunConfig, Path: []string{"hasCompletedOnboarding"}, Value: true},
	{File: firstRunConfig, Path: []string{"lastOnboardingVersion"}, Value: cliVersion{}},
	{File: firstRunConfig, Path: []string{"remoteDialogSeen"}, Value: true},
	{File: firstRunConfig, Path: []string{"fullscreenUpsellSeenCount"}, Value: 3},
	{File: firstRunConfig, Path: []string{"passesUpsellSeenCount"}, Value: 3},
	{File: firstRunConfig, Path: []string{"hasSeenAutoModeEntryWarning"}, Value: true},
	{File: firstRunConfig, Path: []string{"hasSeenTasksHint"}, Value: true},
	{File: firstRunConfig, Path: []string{"voiceRequestsWhileLocked"}, Value: true, KeepFalse: true},
	{File: firstRunConfig, Path: []string{"projects", "/workspace", "hasTrustDialogAccepted"}, Value: true},
	{File: firstRunSettings, Path: []string{"skipDangerousModePermissionPrompt"}, Value: true},
	{File: firstRunSettings, Path: []string{"tui"}, Value: "fullscreen"},
	{File: firstRunSettings, Path: []string{"theme"}, Value: "dark"},
}

// firstRunScript merges the missing keys into both files, then checks that each is there: the runner's
// FirstRunScript in its apply mode. It reads the files from CLAUDE_CONFIG_DIR and refuses without one.
func firstRunScript() string {
	return strings.Join([]string{
		`dir="${CLAUDE_CONFIG_DIR:?CLAUDE_CONFIG_DIR is not set}"`,
		`config="$dir/.claude.json"`,
		`settings="$dir/settings.json"`,
		`present() {`,
		`  jq -e '` + firstRunCheck(firstRunConfig) + `' "$config" >/dev/null 2>&1 &&`,
		`  jq -e '` + firstRunCheck(firstRunSettings) + `' "$settings" >/dev/null 2>&1`,
		`}`,
		`merge() {`,
		`  file="$1" mode="$2" program="$3"`,
		`  if [ -s "$file" ]; then`,
		`    merged=$(jq --arg v "$version" "$program" "$file") \`,
		`      || { echo "$file is not JSON jq can read; left as it is" >&2; return 1; }`,
		`  else`,
		`    merged=$(printf '{}' | jq --arg v "$version" "$program") || return 1`,
		`  fi`,
		`  if [ ! -e "$file" ]; then`,
		`    (umask 077 && : > "$file") && chmod "$mode" "$file" || return 1`,
		`  fi`,
		`  printf '%s\n' "$merged" > "$file"`,
		`}`,
		`if ! present; then`,
		`  mkdir -p "$dir" || exit 1`,
		`  version=$(claude --version 2>/dev/null | awk 'NR == 1 { print $1 }')`,
		`  case "$version" in [0-9]*) ;; *) version=` + firstRunVersion + ` ;; esac`,
		`  merge "$config" 600 '` + firstRunMerge(firstRunConfig) + `' || exit 1`,
		`  merge "$settings" 644 '` + firstRunMerge(firstRunSettings) + `' || exit 1`,
		`  present || { echo "the first-run keys are still missing after the merge" >&2; exit 1; }`,
		`fi`,
		``,
	}, "\n")
}

// prepareScript is the preparation container's whole script: the session files, then the first-run
// keys. Its arguments are sessionEntries.
func prepareScript(sessions bool) string {
	return "set -u\n" + sessionScript(sessions) + firstRunScript()
}

// firstRunCheck is true exactly when every key of file is set; a flag is set only when it reads true.
func firstRunCheck(file string) string {
	var parts []string
	for _, k := range firstRunKeysOf(file) {
		test := "!= null"
		if isFlag(k) {
			test = "== true"
		}
		parts = append(parts, "(getpath("+keyPath(k)+") "+test+")")
	}
	return "[" + strings.Join(parts, ", ") + "] | all"
}

// firstRunMerge sets each key of file where it is absent or null, and each flag where it reads false.
func firstRunMerge(file string) string {
	var parts []string
	for _, k := range firstRunKeysOf(file) {
		parts = append(parts, "["+keyPath(k)+", "+literal(k.Value)+", "+strconv.FormatBool(isFlag(k))+"]")
	}
	return "reduce (" + strings.Join(parts, ", ") + ") as [$p, $x, $f]" +
		" (.; if getpath($p) == null or ($f and getpath($p) == false)" +
		" then setpath($p; $x) else . end)"
}

func isFlag(k firstRunKey) bool { v, ok := k.Value.(bool); return ok && v && !k.KeepFalse }

func firstRunKeysOf(file string) []firstRunKey {
	var out []firstRunKey
	for _, k := range firstRunKeys {
		if k.File == file {
			out = append(out, k)
		}
	}
	return out
}

func keyPath(k firstRunKey) string {
	quoted := make([]string, len(k.Path))
	for i, p := range k.Path {
		quoted[i] = `"` + p + `"`
	}
	return "[" + strings.Join(quoted, ",") + "]"
}

func literal(value any) string {
	switch v := value.(type) {
	case cliVersion:
		return "$v"
	case bool:
		return strconv.FormatBool(v)
	case int:
		return strconv.Itoa(v)
	case string:
		return `"` + v + `"`
	}
	panic(fmt.Sprintf("not a first-run value: %v", value))
}
