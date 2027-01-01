package waits

// qits-5060: a branch that conflicts at the moment it joins a release request
// wakes the agent that added it, once: whatever came after the JOINED is news
// to the wait that answers for the join, and nothing before it is.

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const (
	joinBranch = "ticket/qits-2573"
	joinRepo   = "qits-ci-service"
)

// joiner is an agent that adds joinBranch: a workspace agent or a project agent.
type joiner struct {
	*env
	t       *testing.T
	subject string
	declare func(d Declaration) store.AgentWait
	waits   func() []store.AgentWait
	// heard are the outcomes it was told of.
	heard func() []string
}

func asEachJoiner(t *testing.T, run func(t *testing.T, j *joiner)) {
	t.Run("workspace agent", func(t *testing.T) {
		e := newEnv(t)
		id := e.agent("qits-2573")
		run(t, &joiner{env: e, t: t, subject: deref(e.row(id).CommissionedTokenSubject),
			declare: func(d Declaration) store.AgentWait { t.Helper(); return must(e.s.Create(e.ctx(), id, d))(t) },
			waits:   func() []store.AgentWait { t.Helper(); return must(e.s.List(e.ctx(), id, nil, nil))(t) },
			heard: func() []string {
				var out []string
				for _, l := range strings.Split(e.pending(id), "\n") {
					if rest, ok := strings.CutPrefix(l, "<q.n>Wait closed: "+joinBranch+" in "); ok {
						out = append(out, strings.Trim(strings.Fields(rest)[2], ".:"))
					}
				}
				return out
			}})
	})
	t.Run("project agent", func(t *testing.T) {
		e, project, it := memberEnv(t)
		run(t, &joiner{env: e, t: t, subject: paSubject,
			declare: func(d Declaration) store.AgentWait { t.Helper(); return must(e.paCreate(project, it, d))(t) },
			waits:   func() []store.AgentWait { t.Helper(); return e.projectAgentWaits(t, project, it, nil) },
			heard: func() []string {
				var out []string
				closed := e.projectAgentWaits(t, project, it, ptr(apigen.AgentWaitStateMatched.String()))
				slices.SortFunc(closed, func(a, b store.AgentWait) int { return a.ClosedAt.Compare(*b.ClosedAt) })
				for _, w := range closed {
					out = append(out, deref(w.SubjectState))
				}
				return out
			}})
	})
}

// moved is one BranchDeliveryChanged; delivering it again is a redelivery.
type moved struct {
	id, repository, step, addedBy string
	at                            time.Time
}

func (j *joiner) moved(repository, step string, at time.Time) moved {
	m := moved{id: uuid.NewString(), repository: repository, step: step, at: at}
	if step == stepJoined {
		m.addedBy = j.subject
	}
	return m
}

func (m moved) payload() string {
	added := ""
	if m.addedBy != "" {
		added = fmt.Sprintf(`,"addedBy":%q`, m.addedBy)
	}
	everywhere := m.step
	if everywhere == "CONFLICTED" || everywhere == "FAILED" {
		everywhere = "JOINED" // as qits-release ranks them
	}
	return fmt.Sprintf(`{"projectSlug":"qits","repoId":%q,"repository":%q,"branch":%q,"step":%q,"everywhere":%q,"qualifiedId":"x-rr-1"%s}`,
		memberRepoID, m.repository, joinBranch, m.step, everywhere, added)
}

func (j *joiner) deliver(ms ...moved) {
	j.t.Helper()
	for _, m := range ms {
		must(j.s.OnEvent(j.ctx(), m.id, BranchDeliveryChanged, &m.at, m.payload()))(j.t)
	}
}

// ledger makes qits-release's branch lookup answer these last steps.
func (j *joiner) ledger(last ...moved) {
	b := &Branch{Everywhere: "JOINED"}
	for _, m := range last {
		b.Deliveries = append(b.Deliveries, Delivery{Repository: m.repository, ProjectSlug: "qits", Step: m.step, QualifiedID: "x-rr-1", ChangedAt: &m.at})
	}
	j.resolver.answer(joinBranch, Resolved{Branch: b})
}

// logged makes the event log hold them for the look-back.
func (j *joiner) logged(ms ...moved) {
	for _, m := range ms {
		j.recent.add(m.id, BranchDeliveryChanged, m.at, m.payload())
	}
}

func (j *joiner) heardOnce(outcome string, what ...any) {
	j.t.Helper()
	eq(j.t, strings.Join(j.heard(), " "), outcome, what...)
}

func (j *joiner) open() int {
	n := 0
	for _, w := range j.waits() {
		if w.State == apigen.AgentWaitStateOpen.String() {
			n++
		}
	}
	return n
}

func handWait(t *testing.T, repository, until string) Declaration {
	t.Helper()
	return must(BranchDeclaration(BranchPreset{Branch: joinBranch, Repository: repository, Until: until}))(t)
}

// joinAndConflict are the ticket's two events, 100 ms apart and just past.
func (j *joiner) joinAndConflict() (join, conflict moved) {
	at := time.Now().Add(-2 * time.Second)
	return j.moved(joinRepo, stepJoined, at), j.moved(joinRepo, "CONFLICTED", at.Add(100*time.Millisecond))
}

// The sources a wait may learn the conflict from, each alone.
var conflictSources = map[string]func(j *joiner, join, conflict moved){
	"lookup":    func(j *joiner, _, conflict moved) { j.ledger(conflict) },
	"look-back": func(j *joiner, join, conflict moved) { j.logged(join, conflict) },
	"event": func(j *joiner, _, _ moved) {
		j.resolver.fail(joinBranch, "qits-release answered 503.")
	},
}

func TestAConflictAtTheJoinWakesWhoAddedTheBranch(t *testing.T) {
	for source, knows := range conflictSources {
		t.Run(source, func(t *testing.T) {
			asEachJoiner(t, func(t *testing.T, j *joiner) {
				join, conflict := j.joinAndConflict()
				knows(j, join, conflict)
				j.deliver(join, conflict)
				j.heardOnce("CONFLICTED")
				eq(t, len(j.waits()), 1)
				// Both again, in either order: nothing new.
				j.deliver(join, conflict, conflict, join)
				j.heardOnce("CONFLICTED", "a redelivery")
				eq(t, j.open(), 0, "and no second wait is declared")
			})
		})
	}
}

func TestAConflictDeliveredBeforeItsJoinWakesOnce(t *testing.T) {
	for _, source := range []string{"lookup", "look-back"} {
		t.Run(source, func(t *testing.T) {
			asEachJoiner(t, func(t *testing.T, j *joiner) {
				join, conflict := j.joinAndConflict()
				conflictSources[source](j, join, conflict)
				j.deliver(conflict, join, conflict, join)
				j.heardOnce("CONFLICTED")
				eq(t, len(j.waits()), 1)
			})
		})
	}
}

func TestAFailedLookupOfAJoinIsMadeUpByTheNextOne(t *testing.T) {
	asEachJoiner(t, func(t *testing.T, j *joiner) {
		join, conflict := j.joinAndConflict()
		j.resolver.fail(joinBranch, "qits-release answered 503.")
		j.deliver(conflict, join)
		j.heardOnce("")
		eq(t, j.open(), 1)
		j.ledger(conflict)
		j.s.ResolveUnresolved(j.ctx())
		j.heardOnce("CONFLICTED")
	})
}

func TestAWaitDeclaredByHandRightAfterTheJoinHearsOfTheConflict(t *testing.T) {
	for _, repository := range []string{joinRepo, ""} {
		for source, knows := range conflictSources {
			t.Run(repository+"/"+source, func(t *testing.T) {
				asEachJoiner(t, func(t *testing.T, j *joiner) {
					join, conflict := j.joinAndConflict()
					knows(j, join, conflict)
					w := j.declare(handWait(t, repository, UntilLive))
					eq(t, w.State, apigen.AgentWaitStateOpen.String(), "nothing says yet that the conflict is of this agent's join")
					j.deliver(join, conflict, join, conflict)
					j.heardOnce("CONFLICTED")
					eq(t, len(j.waits()), 1, "its own wait covers the join")
					eq(t, j.wait(w.ID).State, apigen.AgentWaitStateMatched.String())
				})
			})
		}
	}
}

func TestAWaitDeclaredByHandAfterTheConflictWasToldWaitsForTheNextOutcome(t *testing.T) {
	asEachJoiner(t, func(t *testing.T, j *joiner) {
		join, conflict := j.joinAndConflict()
		j.ledger(conflict)
		j.deliver(join, conflict)
		j.heardOnce("CONFLICTED")
		w := j.declare(handWait(t, joinRepo, UntilLive))
		j.deliver(join, conflict, join)
		j.heardOnce("CONFLICTED", "told already")
		eq(t, j.wait(w.ID).State, apigen.AgentWaitStateOpen.String())
	})
}

func TestAConflictToldBeforeTheJoinArrivesIsNotToldAgain(t *testing.T) {
	asEachJoiner(t, func(t *testing.T, j *joiner) {
		j.declare(handWait(t, joinRepo, UntilLive)) // before the join
		at := time.Now()
		join, conflict := j.moved(joinRepo, stepJoined, at), j.moved(joinRepo, "CONFLICTED", at.Add(time.Millisecond))
		j.ledger(conflict)
		j.deliver(conflict)
		j.heardOnce("CONFLICTED")
		w := j.declare(handWait(t, joinRepo, UntilLive))
		j.deliver(join)
		j.heardOnce("CONFLICTED")
		eq(t, j.open(), 1)
		eq(t, j.wait(w.ID).State, apigen.AgentWaitStateOpen.String(), "it waits for the outcome after the one its holder knows")
	})
}

func TestOfTwoWaitsOnTheBranchOneHearsOfTheJoinsConflict(t *testing.T) {
	asEachJoiner(t, func(t *testing.T, j *joiner) {
		first := j.declare(handWait(t, joinRepo, UntilLive))
		at := time.Now()
		join, conflict := j.moved(joinRepo, stepJoined, at), j.moved(joinRepo, "CONFLICTED", at.Add(time.Millisecond))
		time.Sleep(5 * time.Millisecond)
		j.ledger(conflict)
		second := j.declare(handWait(t, "", UntilLive))
		j.deliver(join, conflict, join)
		j.heardOnce("CONFLICTED")
		eq(t, j.wait(first.ID).State, apigen.AgentWaitStateMatched.String())
		eq(t, j.wait(second.ID).State, apigen.AgentWaitStateOpen.String())
	})
}

func TestAnOutcomeFromBeforeTheJoinIsOldNews(t *testing.T) {
	for _, byHand := range []bool{false, true} {
		t.Run(fmt.Sprintf("by hand %v", byHand), func(t *testing.T) {
			asEachJoiner(t, func(t *testing.T, j *joiner) {
				join, conflict := j.joinAndConflict()
				conflict.at = join.at.Add(-time.Second)
				j.ledger(conflict)
				j.logged(conflict)
				if byHand {
					j.declare(handWait(t, joinRepo, UntilLive))
				}
				j.deliver(conflict, join, conflict)
				j.heardOnce("")
				eq(t, j.open(), 1)
				j.deliver(j.moved(joinRepo, "CONFLICTED", time.Now()))
				j.heardOnce("CONFLICTED", "the next one is the answer")
			})
		})
	}
}

func TestAHandDeclaredWaitOnABranchThatConflictedEarlierWaitsForItsNextOutcome(t *testing.T) {
	asEachJoiner(t, func(t *testing.T, j *joiner) {
		_, conflict := j.joinAndConflict()
		j.ledger(conflict)
		j.logged(conflict)
		w := j.declare(handWait(t, joinRepo, UntilLive))
		j.deliver(conflict) // late
		eq(t, j.s.resolveSubject(j.ctx(), w.ID, time.Now()), true)
		eq(t, j.wait(w.ID).State, apigen.AgentWaitStateOpen.String())
		j.deliver(j.moved(joinRepo, "FAILED", time.Now()))
		j.heardOnce("FAILED")
	})
}

// The conflict was refolded away before its JOINED was handled: the branch is
// in the request again, so its next outcome is the news.
func TestAConflictARefoldEndedIsNotTold(t *testing.T) {
	for _, repository := range []string{joinRepo, ""} {
		t.Run(repository, func(t *testing.T) {
			asEachJoiner(t, func(t *testing.T, j *joiner) {
				join, conflict := j.joinAndConflict()
				refold := j.moved(joinRepo, stepJoined, conflict.at.Add(100*time.Millisecond))
				refold.addedBy = ""
				j.ledger(refold)
				j.logged(join, conflict, refold)
				if repository == "" {
					j.declare(handWait(t, repository, UntilLive))
				}
				j.deliver(join, conflict, refold)
				j.heardOnce("")
				eq(t, j.open(), 1)
				again := j.moved(joinRepo, "CONFLICTED", time.Now())
				j.deliver(again, again)
				j.heardOnce("CONFLICTED")
			})
		})
	}
}

func TestARefoldAfterTheConflictTellsNothingMore(t *testing.T) {
	asEachJoiner(t, func(t *testing.T, j *joiner) {
		join, conflict := j.joinAndConflict()
		j.ledger(conflict)
		j.deliver(join, conflict)
		refold := j.moved(joinRepo, stepJoined, time.Now())
		refold.addedBy = ""
		j.deliver(refold, j.moved(joinRepo, "CONFLICTED", time.Now()), join)
		j.heardOnce("CONFLICTED")
		eq(t, j.open(), 0)

		// Adding it again is a new join, with an outcome of its own.
		join = j.moved(joinRepo, stepJoined, time.Now())
		conflict = j.moved(joinRepo, "CONFLICTED", join.at.Add(time.Millisecond))
		j.ledger(conflict)
		j.deliver(join, conflict)
		j.heardOnce("CONFLICTED CONFLICTED")
	})
}

func TestAWaitEverywhereAnswersEachRepositorysJoin(t *testing.T) {
	asEachJoiner(t, func(t *testing.T, j *joiner) {
		join, conflict := j.joinAndConflict()
		other := j.moved("qits-ci-frontend", stepJoined, conflict.at.Add(time.Second))
		// Another repository's older conflict is none of these joins'.
		old := j.moved("qits-ci-daemon", "CONFLICTED", conflict.at.Add(500*time.Millisecond))
		j.ledger(old, other)
		w := j.declare(handWait(t, "", UntilLive))
		j.deliver(other)
		eq(t, j.wait(w.ID).State, apigen.AgentWaitStateOpen.String())
		j.ledger(conflict, old, other)
		j.deliver(join, conflict)
		j.heardOnce("CONFLICTED")
		eq(t, len(j.waits()), 1)
	})
}

func TestAWaitUntilJoinedDoesNotStandForTheOutcome(t *testing.T) {
	asEachJoiner(t, func(t *testing.T, j *joiner) {
		j.declare(handWait(t, joinRepo, UntilJoined))
		at := time.Now()
		join, conflict := j.moved(joinRepo, stepJoined, at), j.moved(joinRepo, "CONFLICTED", at.Add(time.Millisecond))
		j.ledger(conflict)
		j.deliver(join, conflict)
		j.heardOnce("JOINED CONFLICTED")
	})
}

// The agent's own wait and the membership wait, both open when the branch
// conflicts, close on the one event: one wake.
func TestTwoOpenWaitsThatCloseOnOneConflictAreOneWake(t *testing.T) {
	e := newEnv(t)
	id := e.agent("qits-2573")
	j := &joiner{env: e, t: t, subject: deref(e.row(id).CommissionedTokenSubject)}
	join := j.moved(joinRepo, stepJoined, time.Now())
	j.deliver(join)
	must(e.s.Create(e.ctx(), id, handWait(t, joinRepo, UntilLive)))(t)
	before := e.agents.kicked()
	conflict := j.moved(joinRepo, "CONFLICTED", time.Now())
	j.deliver(conflict, conflict, join)
	eq(t, len(must(e.s.List(e.ctx(), id, nil, ptr(apigen.AgentWaitStateOpen.String())))(t)), 0)
	eq(t, e.agents.kicked()-before, 1)
}

func TestAnOldJoinLooksBackAsFarAsItself(t *testing.T) {
	asEachJoiner(t, func(t *testing.T, j *joiner) {
		at := time.Now().Add(-membershipFresh / 2) // beyond the look-back
		join, conflict := j.moved(joinRepo, stepJoined, at), j.moved(joinRepo, "CONFLICTED", at.Add(time.Second))
		j.logged(join, conflict)
		j.deliver(join)
		j.heardOnce("CONFLICTED")
	})
}
