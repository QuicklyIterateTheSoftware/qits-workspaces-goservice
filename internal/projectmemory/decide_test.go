package projectmemory

import (
	"strings"
	"testing"
	"time"
)

// Every row of the table of qits-5408, and the volume whose list says nothing of a path.
func TestDecide(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	at := func(minute int) time.Time { return now.Add(time.Duration(minute-60) * time.Minute) }
	on := func(sha string, minute int) here { return here{is: present, sha: sha, modified: at(minute)} }
	holds := func(sha string, minute int) held { return held{sha: sha, modified: at(minute)} }
	gone := func(sha string, minute int) held {
		d := at(minute)
		return held{sha: sha, modified: at(0), deleted: &d}
	}
	missing, unknown := here{is: absent}, here{is: unlisted}
	for _, c := range []struct {
		name string
		here here
		held held
		seen string
		want action
	}{
		{"the same, seen", on("a", 1), holds("a", 2), "a", nothing},
		{"the same, never seen", on("a", 1), holds("a", 2), "", see},
		{"the same, another was seen", on("a", 1), holds("a", 2), "b", see},
		{"absent, never seen, held", missing, holds("a", 1), "", writeHere},
		{"absent, seen, held as seen", missing, holds("a", 1), "a", markDeleted},
		{"absent, seen, held changed", missing, holds("b", 1), "a", writeHere},
		{"present, not held", on("a", 1), held{}, "", take},
		{"as seen, held changed", on("a", 9), holds("b", 1), "a", writeHere},
		{"changed, held as seen", on("b", 1), holds("a", 9), "a", take},
		{"both changed, here later", on("b", 3), holds("c", 2), "a", hereWins},
		{"both changed, held later", on("b", 2), holds("c", 3), "a", heldWins},
		{"both changed, a tie", on("b", 2), holds("c", 2), "a", heldWins},
		{"never seen, here later", on("b", 3), holds("c", 2), "", hereWins},
		{"never seen, held later", on("b", 2), holds("c", 3), "", heldWins},
		{"as seen, held deleted", on("a", 9), gone("a", 1), "a", deleteHere},
		{"as seen, another content held deleted", on("a", 9), gone("b", 1), "a", deleteHere},
		{"changed, held deleted", on("b", 1), gone("a", 9), "a", take},
		{"never seen, here later than the deletion", on("b", 3), gone("a", 2), "", take},
		{"never seen, the deletion later", on("b", 2), gone("a", 3), "", deletionWins},
		{"never seen, a tie with the deletion", on("b", 2), gone("a", 2), "", deletionWins},
		{"absent, seen, held deleted", missing, gone("a", 1), "a", forget},
		{"absent, never seen, held deleted", missing, gone("a", 1), "", nothing},
		{"absent, not held", missing, held{}, "", nothing},

		{"unlisted, seen, held as seen", unknown, holds("a", 1), "a", nothing},
		{"unlisted, seen, held changed", unknown, holds("b", 1), "a", writeHere},
		{"unlisted, never seen, held", unknown, holds("a", 1), "", writeHere},
		{"unlisted, seen, held deleted", unknown, gone("a", 1), "a", nothing},

		{"two times in the future are both now", on("b", 200), holds("c", 100), "", heldWins},
		{"a time in the future beats only what is before now", on("b", 200), holds("c", 59), "", hereWins},
		{"less than a millisecond later is a tie", here{is: present, sha: "b", modified: at(2).Add(999 * time.Microsecond)},
			holds("c", 2), "", heldWins},
		{"a millisecond later is later", here{is: present, sha: "b", modified: at(2).Add(time.Millisecond)}, holds("c", 2), "", hereWins},
	} {
		if got := decide(c.here, c.held, c.seen, now); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestMergeIndex(t *testing.T) {
	stillHeld := func(file string) bool { return file != "gone.md" }
	for _, c := range []struct{ name, newer, older, want string }{
		{"the same", "- [A](a.md)\n", "- [A](a.md)\n", "- [A](a.md)\n"},
		{"a line only the older has", "- [A](a.md)\n", "- [B](b.md): two\n- [A](a.md)\n", "- [A](a.md)\n- [B](b.md): two\n"},
		{"no line end", "- [A](a.md)", "- [B](b.md)", "- [A](a.md)\n- [B](b.md)\n"},
		{"an empty newer one", "", "- [B](b.md)\n", "- [B](b.md)\n"},
		{"a link to a deleted file", "- [A](a.md)\n", "- [G](gone.md)\n", "- [A](a.md)\n"},
		{"the newer one's words for a file", "- [A](a.md): new words\n", "- [A](a.md): old words\n", "- [A](a.md): new words\n"},
		{"a line without a link", "x\n", "y\n", "x\n"},
		{"links elsewhere", "x\n", "[w](https://e.test/a.md) [o](../o/a.md) [t](a.txt)\n", "x\n"},
		{"other spellings of a link", "[a](./a.md#top) [b](<b.md>) [c](c%2Emd \"C\")\n",
			"- [A](a.md)\n- [B](b.md)\n- [C](c.md)\n", "[a](./a.md#top) [b](<b.md>) [c](c%2Emd \"C\")\n"},
		{"a windows line end", "x\n", "- [B](b.md)\r\n", "x\n- [B](b.md)\n"},
	} {
		got := mergeIndex(c.newer, c.older, stillHeld)
		if got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
		for _, other := range []string{c.older, c.newer} {
			if again := mergeIndex(got, other, stillHeld); again != got {
				t.Errorf("%s: merged again it is %q", c.name, again)
			}
		}
	}
}

func TestThePathGrammar(t *testing.T) {
	long := strings.Repeat("a", 256)
	for p, want := range map[string]bool{
		"-workspace/MEMORY.md": true, "a.b/c_d-e.md": true,
		"": false, "MEMORY.md": false, "a/b/c.md": false, "../a.md": false, "./a.md": false, "a/.md": false,
		"a/.hidden.md": false, "a/b.txt": false, "a/b.md\n": false, "a b/c.md": false, "a/ü.md": false,
		long + "/a.md": false, "a/" + long + ".md": false, "/a.md": false, "a/": false,
	} {
		if validPath(p) != want {
			t.Errorf("%q: %v", p, !want)
		}
	}
}
