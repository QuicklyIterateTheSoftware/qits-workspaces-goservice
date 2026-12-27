package agents

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Java ProvisionFailures: a provision failure's cause, the slots tried, and
// whether a slot's error reads as a corrupt clone.

const slotsKept = 10

var (
	uuidLike      = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	workspaceName = regexp.MustCompile(`\bws-[0-9a-zA-Z]+`)
	number        = regexp.MustCompile(`\d+`)
	space         = regexp.MustCompile(`\s+`)
)

// failureCause is the error with its ids and numbers left out, so two
// failures of one kind read the same.
func failureCause(runtimeError *string) string {
	if runtimeError == nil || strings.TrimSpace(*runtimeError) == "" {
		return "it failed to start"
	}
	c := uuidLike.ReplaceAllString(*runtimeError, "<id>")
	c = workspaceName.ReplaceAllString(c, "ws-<id>")
	c = number.ReplaceAllString(c, "#")
	c = space.ReplaceAllString(strings.TrimSpace(c), " ")
	return cut(c, 500)
}

// nextFailure counts this failure: one more of the same cause, else the first.
func nextFailure(before int32, beforeCause *string, cause string) int32 {
	if beforeCause != nil && strings.ToLower(cause) == strings.ToLower(*beforeCause) {
		return before + 1
	}
	return 1
}

// failureSlots is before with slot after it: the workspaces of the failures of one cause in a row. The
// failures in slot itself stay when the cause is another one, so that failuresIn counts them all.
func failureSlots(before *string, sameCause bool, slot int64) string {
	kept := slotsIn(before)
	if !sameCause {
		kept = kept[len(kept)-failuresIn(before, slot):]
	}
	kept = append(kept, itoa(slot))
	if len(kept) > slotsKept {
		kept = kept[len(kept)-slotsKept:]
	}
	return strings.Join(kept, ",")
}

func slotsIn(slots *string) []string {
	if slots == nil || strings.TrimSpace(*slots) == "" {
		return nil
	}
	return strings.Split(*slots, ",")
}

// failuresIn is how many of the last failures in a row were in slot.
func failuresIn(slots *string, slot int64) (n int) {
	all := slotsIn(slots)
	for n < len(all) && strings.TrimSpace(all[len(all)-1-n]) == itoa(slot) {
		n++
	}
	return n
}

// describeSlots names the workspaces of the last times failures.
func describeSlots(slots string, times int32) string {
	all := slotsIn(&slots)
	if len(all) == 0 {
		return "none recorded"
	}
	var out []string
	for _, s := range all[max(0, len(all)-int(times)):] {
		out = append(out, "workspace "+strings.TrimSpace(s))
	}
	return strings.Join(out, ", ")
}

var volumeDiscarding = []string{"not a usable checkout", "could not align the existing checkout", "not a git repository",
	"corrupt", "bad object", "missing object", "unable to read", "invalid object", "bad config"}

func discardsVolume(runtimeError *string) bool {
	if runtimeError == nil {
		return false
	}
	e := strings.ToLower(*runtimeError)
	for _, w := range volumeDiscarding {
		if strings.Contains(e, w) {
			return true
		}
	}
	return false
}

func lastSlot(slots *string) (int64, bool) {
	all := slotsIn(slots)
	if len(all) == 0 {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(all[len(all)-1]), 10, 64)
	return n, err == nil
}

// again is one more in a row after before: the first repeat waits
// requeueBackoff, each further one twice the last, up to requeueBackoffMax.
func again(before backoff, now time.Time) backoff {
	times := before.times + 1
	shift := min(max(times-2, 0), 10)
	wait := requeueBackoff * time.Duration(1<<shift)
	return backoff{times: times, notBefore: now.Add(min(wait, requeueBackoffMax))}
}

// javaDuration is a duration as Java's Duration.toString says it: PT30S,
// PT24H, PT1H5M.
func javaDuration(d time.Duration) string {
	if d == 0 {
		return "PT0S"
	}
	out := "PT"
	h := d / time.Hour
	d -= h * time.Hour
	m := d / time.Minute
	d -= m * time.Minute
	if h > 0 {
		out += itoa(int64(h)) + "H"
	}
	if m > 0 {
		out += itoa(int64(m)) + "M"
	}
	if d > 0 {
		sec := d.Seconds()
		out += strconv.FormatFloat(sec, 'f', -1, 64) + "S"
	}
	return out
}
