package waits

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// When a wait can no longer be satisfied (Java WaitBreaks, qits-1961): the
// rules that close an OPEN wait BROKEN, read off its subject as a lookup just
// found it. Pure.

// The grace periods.
const (
	StuckAfter      = 30 * time.Minute
	UnfollowedAfter = 30 * time.Minute
	maxDetail       = 160
)

// Why a wait broke.
type Why int

// The reasons.
const (
	WhyFinal Why = iota + 1
	WhyStuck
	WhyNotFound
	WhyUnfollowed
	// WhyNotSent: no event tells what the wait names any more (qits-5566).
	WhyNotSent
)

// Broken is a broken wait: why, and the one line that says so.
type Broken struct {
	Why    Why
	Reason string
}

// Seen is the subject as a lookup saw it.
type Seen struct {
	Name   string
	State  string
	Since  *time.Time
	In     string
	Detail string
}

// IsStuck tells whether state may move again, but not by itself soon.
func IsStuck(kind, state string) bool {
	switch kind {
	case apigen.WaitSubjectKindReleaseRequest.String():
		return state == "REJECTED" || state == "CONFLICTED"
	case apigen.WaitSubjectKindBranch.String():
		return state == "FAILED" || state == "CONFLICTED"
	}
	return false
}

// BreaksOnSeen is the final and stuck rules on one subject state.
func BreaksOnSeen(kind string, targets []string, seen *Seen, now time.Time) *Broken {
	if kind == "" || seen == nil || seen.State == "" || slices.Contains(targets, seen.State) {
		return nil
	}
	if IsFinal(kind, seen.State) {
		return &Broken{WhyFinal, breakReason(*seen)}
	}
	if stuckLongEnough(kind, *seen, now) {
		return &Broken{WhyStuck, breakReason(*seen)}
	}
	return nil
}

// BreaksOnNotFound: the provider knows no such subject (a 404). Every kind
// with a lookup breaks; OTHER and a timer never do.
func BreaksOnNotFound(kind, name, message string) *Broken {
	if kind == "" || kind == apigen.WaitSubjectKindOther.String() || kind == apigen.WaitSubjectKindTimer.String() {
		return nil
	}
	said := strings.TrimFunc(message, javaStripSpace)
	said = strings.TrimSuffix(said, ".")
	if said != "" {
		said = ": " + said
	}
	return &Broken{WhyNotFound, name + " does not exist" + said}
}

// BreaksOnBranch is the rules on a branch's lookup.
func BreaksOnBranch(subject *Subject, name string, targets []string, b *Branch, createdAt, now time.Time) *Broken {
	rows := BranchRows(subject, b)
	repo := ""
	if subject != nil {
		repo = subject.Repository
	}
	if len(rows) == 0 {
		if createdAt.IsZero() || now.Before(createdAt.Add(UnfollowedAfter)) {
			return nil
		}
		in := ""
		if repo != "" {
			in = " in " + repo
		}
		if subject != nil && subject.Project != "" {
			in += " of project " + subject.Project
		}
		return &Broken{WhyUnfollowed, name + " has no delivery" + in + " " + attentionDuration(now.Sub(createdAt)) +
			" after the wait was declared: the delivery ledger does not follow it, so no BranchDeliveryChanged is coming"}
	}
	everywhere := subject != nil && subject.StatePath == pathEvery
	if everywhere && b.Everywhere != "" {
		at := b.Everywhere
		var since *time.Time
		for _, r := range rows {
			if r.Step == at && r.ChangedAt != nil {
				since = r.ChangedAt
			}
		}
		if ended := BreaksOnSeen(apigen.WaitSubjectKindBranch.String(), targets, &Seen{Name: name, State: at, Since: since}, now); ended != nil && ended.Why == WhyFinal {
			return ended
		}
		for _, r := range rows {
			seen := seenOf(name, r)
			if !slices.Contains(targets, r.Step) && stuckLongEnough(apigen.WaitSubjectKindBranch.String(), seen, now) {
				return &Broken{WhyStuck, breakReason(seen)}
			}
		}
		return nil
	}
	if !everywhere && (repo != "" || len(rows) == 1) {
		seen := seenOf(name, rows[len(rows)-1])
		return BreaksOnSeen(apigen.WaitSubjectKindBranch.String(), targets, &seen, now)
	}
	var newest *Broken
	for _, r := range rows {
		seen := seenOf(name, r)
		one := BreaksOnSeen(apigen.WaitSubjectKindBranch.String(), targets, &seen, now)
		if one == nil {
			return nil
		}
		newest = one
	}
	if len(rows) > 1 {
		newest.Reason += fmt.Sprintf(" (and the delivery in each of its other %d repositories has ended or is stuck too)", len(rows)-1)
	}
	return newest
}

// breakReason is "<subject> is <state> since HH:mm UTC[ in <request>][: <detail>]".
func breakReason(s Seen) string {
	out := s.Name + " is " + bounded(s.State, maxValueShown)
	if s.Since != nil {
		out += " since " + hhmm(*s.Since) + " UTC"
	}
	if s.In != "" {
		out += " in " + s.In
	}
	if strings.TrimFunc(s.Detail, javaStripSpace) != "" {
		out += ": " + s.Detail
	}
	return out
}

// quotedDetail is a provider's own text in a reason: one line, quoted, cut
// short.
func quotedDetail(detail string) string {
	d := strings.TrimFunc(detail, javaStripSpace)
	if d == "" {
		return ""
	}
	return quoted(bounded(d, maxDetail))
}

func seenOf(name string, d Delivery) Seen {
	s := Seen{Name: name, State: d.Step, Since: d.ChangedAt, In: d.QualifiedID}
	if d.Repository != "" {
		s.Name += " in " + d.Repository
	}
	if d.RunID != "" {
		s.Detail = "run " + d.RunID
	}
	return s
}

func stuckLongEnough(kind string, s Seen, now time.Time) bool {
	return IsStuck(kind, s.State) && s.Since != nil && !now.Before(s.Since.Add(StuckAfter))
}

// hhmm is Java AgentAttention.HH_MM in UTC.
func hhmm(t time.Time) string { return t.UTC().Format("15:04") }

// attentionDuration is Java AgentAttention.duration: N min below an hour,
// N h M min from an hour on.
func attentionDuration(d time.Duration) string {
	m := max(int64(d/time.Minute), 0)
	if m < 60 {
		return fmt.Sprintf("%d min", m)
	}
	return fmt.Sprintf("%d h %d min", m/60, m%60)
}

// stepRunName starts the name of a CI_RUN.
const stepRunName = "step run "

// nameOf is Java AgentAttention.nameOf: a CI_RUN as "step run <id>", whole,
// since a qits-release step run id is a number and its start names another
// run (qits-4063); else the qualified id, else the ref, else the label.
func nameOf(w store.AgentWait, kind string) string {
	if kind == apigen.WaitSubjectKindCiRun.String() {
		id := w.SubjectID
		if id == nil {
			id = w.SubjectRef
		}
		if id != nil {
			return stepRunName + *id
		}
	} else if w.SubjectQualifiedID != nil {
		return *w.SubjectQualifiedID
	} else if w.SubjectRef != nil {
		return *w.SubjectRef
	}
	return w.Label
}

// subjectName is what a broken wait's reason calls its subject: a branch as
// one.
func subjectName(w store.AgentWait, kind string) string {
	n := nameOf(w, kind)
	if kind == apigen.WaitSubjectKindBranch.String() && w.SubjectRef != nil {
		return "branch " + n
	}
	return n
}

// javaStripSpace is what Java's String.strip removes.
func javaStripSpace(r rune) bool { return javaWhitespace(r) }

// waitHolder is how a log line names a wait's holder (Java WaitHolder.of):
// its kind first, so each kind can be filtered by prefix.
func waitHolder(w store.AgentWait) string {
	switch {
	case w.IsDesk():
		return "desk " + deref(w.ProjectSlug)
	case w.ProjectAgentSubject != nil:
		if w.WorkQualifiedID == nil {
			return "project-agent " + *w.ProjectAgentSubject
		}
		return "project-agent " + *w.ProjectAgentSubject + " for " + *w.WorkQualifiedID
	case w.AgentID != nil:
		return "agent " + w.AgentID.String()
	}
	// Java prints "agent null" for a row with no holder.
	return "agent null"
}
