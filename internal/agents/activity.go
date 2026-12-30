package agents

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// maxTracked bounds the commands and agents held in memory, so a daemon
// cannot grow them without end.
const maxTracked = 10000

// maxTrackedPerRow is one workspace's share of maxTracked.
const maxTrackedPerRow = 1000

// activity is the agent half of Java's WorkspaceDaemonRegistry: each harness
// command's last state, for a workspace's rollup, and each agent's, for its
// own reading. ENDED expires after its TTL.
type activity struct {
	ttl time.Duration
	now func() time.Time

	mu        sync.Mutex
	byCommand map[key]activityEntry
	byAgent   map[key]agentEntry
}

// key names a command or an agent as one workspace's daemon does: what a
// daemon says of a name counts only in its own workspace.
type key struct {
	rowID int64
	name  string
}

// room tells whether row may add an entry: one daemon cannot fill the memory
// all of them share.
func room[V any](m map[key]V, rowID int64) bool {
	if len(m) >= maxTracked {
		return false
	}
	n := 0
	for k := range m {
		if k.rowID == rowID {
			n++
		}
	}
	return n < maxTrackedPerRow
}

type activityEntry struct {
	rowID int64
	state string
	at    time.Time
}

type agentEntry struct {
	activityEntry
	command        string // the harness that said it
	saidAt         int64  // when, by its daemon's clock; 0 when that is not told
	backgroundWork bool
	awaitingInput  *bool
	dialog         bool      // a dialog is open: its last frame says since when, or is the notice of one
	dialogSince    time.Time // since when, zero when none is open or the daemon does not say it
	saysDialogs    bool      // its daemon has said since when: a frame without it then tells of no dialog
	idleAt         time.Time // when its last IDLE frame came
	// freeAt is when it last stopped working: its first frame that is not BUSY after a BUSY one, or after
	// none; or when its dialog ended, if that came later.
	freeAt time.Time
	// failedAt is when, by its daemon's clock, its last turn ended with an error that may be a usage limit
	// (usage_limit.go). Zero for any other end, and once the next turn has begun.
	failedAt time.Time
}

func newActivity(ttl time.Duration) *activity {
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	return &activity{ttl: ttl, now: time.Now, byCommand: map[key]activityEntry{}, byAgent: map[key]agentEntry{}}
}

func knownState(s string) bool {
	switch s {
	case apigen.AgentActivityStateBusy.String(), apigen.AgentActivityStateWaiting.String(), apigen.AgentActivityStateIdle.String(), apigen.AgentActivityStateEnded.String():
		return true
	}
	return false
}

func (a *activity) expired(e activityEntry, now time.Time) bool {
	return e.state == apigen.AgentActivityStateEnded.String() && !now.Before(e.at.Add(a.ttl))
}

// record keeps a frame's state and tells whether the row's rollup flipped. dialogSince is
// daemonproto.AgentActivity's, zero for none; saidAt is its At, and failed its StoppedOnError.
func (a *activity) record(rowID int64, commandID, agentID, state, hook string, backgroundWork bool, awaitingInput *bool, dialogSince time.Time, saidAt int64, failed bool) bool {
	now := a.now()
	if state == apigen.AgentActivityStateEnded.String() {
		dialogSince = time.Time{} // it went with the harness
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	before := a.rollupLocked(rowID, now)
	e := activityEntry{rowID: rowID, state: state, at: now}
	command, agent := key{rowID, commandID}, key{rowID, agentID}
	if _, ok := a.byCommand[command]; ok || room(a.byCommand, rowID) {
		a.byCommand[command] = e
	}
	if agentID != "" {
		if last, ok := a.byAgent[agent]; ok || room(a.byAgent, rowID) {
			idleAt := last.idleAt
			if state == apigen.AgentActivityStateIdle.String() {
				idleAt = now
			}
			freeAt := last.freeAt
			if state == apigen.AgentActivityStateBusy.String() {
				freeAt = time.Time{}
			} else if !ok || last.state == apigen.AgentActivityStateBusy.String() || freeAt.IsZero() ||
				(!last.dialogSince.IsZero() && dialogSince.IsZero()) { // nothing was typed into the dialog
				freeAt = now
			}
			failedAt := last.failedAt
			switch {
			case failed && saidAt > 0:
				failedAt = time.UnixMilli(saidAt)
			case failed:
				failedAt = now
			case last.command != commandID || isPromptHook(hook) || hook == hookStop || state == apigen.AgentActivityStateEnded.String():
				failedAt = time.Time{}
			}
			says := last.saysDialogs || !dialogSince.IsZero()
			dialog := !dialogSince.IsZero() || (!says && isDialog(state, hook, awaitingInput))
			a.byAgent[agent] = agentEntry{activityEntry: e, command: commandID, saidAt: saidAt, backgroundWork: backgroundWork, awaitingInput: awaitingInput,
				dialog: dialog, dialogSince: dialogSince, saysDialogs: says, idleAt: idleAt, freeAt: freeAt, failedAt: failedAt}
		}
	}
	return before != a.rollupLocked(rowID, now)
}

// isOutdated: the frame is the last word of a harness before the one that the agent's state is of. A daemon keeps
// that of one that crashed, and on a new connection says it again in any order with the present one's.
func (a *activity) isOutdated(rowID int64, commandID, agentID string, saidAt int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	last, ok := a.byAgent[key{rowID, agentID}]
	return ok && last.command != commandID && saidAt > 0 && saidAt < last.saidAt
}

// worksAs: the agent's last frame is of this harness, and says that it is in a turn or has work in the background.
func (a *activity) worksAs(rowID int64, agentID, commandID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	last, ok := a.byAgent[key{rowID, agentID}]
	return ok && last.command == commandID && (last.state == apigen.AgentActivityStateBusy.String() || last.backgroundWork)
}

// drop forgets a row's entries: its daemon went.
func (a *activity) drop(rowID int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, e := range a.byCommand {
		if e.rowID == rowID {
			delete(a.byCommand, k)
		}
	}
	for k, e := range a.byAgent {
		if e.rowID == rowID {
			delete(a.byAgent, k)
		}
	}
}

// Rollup is a workspace's activity: BUSY over WAITING over IDLE over ENDED
// across its commands, "" when none is known.
func (a *activity) Rollup(rowID int64) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.rollupLocked(rowID, a.now())
}

func (a *activity) rollupLocked(rowID int64, now time.Time) string {
	waiting, idle, ended := false, false, false
	for _, e := range a.byCommand {
		if e.rowID != rowID || a.expired(e, now) {
			continue
		}
		switch e.state {
		case apigen.AgentActivityStateBusy.String():
			return apigen.AgentActivityStateBusy.String()
		case apigen.AgentActivityStateWaiting.String():
			waiting = true
		case apigen.AgentActivityStateIdle.String():
			idle = true
		case apigen.AgentActivityStateEnded.String():
			ended = true
		}
	}
	switch {
	case waiting:
		return apigen.AgentActivityStateWaiting.String()
	case idle:
		return apigen.AgentActivityStateIdle.String()
	case ended:
		return apigen.AgentActivityStateEnded.String()
	}
	return ""
}

// keyOf is the agent in the workspace it is placed in.
func keyOf(a store.AgentWorktree) key {
	k := key{name: a.ID.String()}
	if a.WorkspaceID != nil {
		k.rowID = *a.WorkspaceID
	}
	return k
}

// stateOf is the agent's raw last state.
func (a *activity) stateOf(agent store.AgentWorktree) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.byAgent[keyOf(agent)]
	if !ok || a.expired(e.activityEntry, a.now()) {
		return "", false
	}
	return e.state, true
}

// entryOf is all that the agent's last frame said.
func (a *activity) entryOf(agent store.AgentWorktree) (agentEntry, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.byAgent[keyOf(agent)]
	return e, ok && !a.expired(e.activityEntry, a.now())
}

// forgetAgent forgets what the agent's harness said: it is gone, and the next one is new.
func (a *activity) forgetAgent(agent store.AgentWorktree) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.byAgent, keyOf(agent))
}

// idleAt is when the agent's last IDLE frame came, zero when none is known.
func (a *activity) idleAt(agent store.AgentWorktree) time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.byAgent[keyOf(agent)].idleAt
}

// freeAt is when the agent last stopped working, zero when it works or nothing is known.
func (a *activity) freeAt(agent store.AgentWorktree) time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.byAgent[keyOf(agent)].freeAt
}

// failedAt is when the agent's last turn ended with an error that may be a usage limit, zero for none.
func (a *activity) failedAt(agent store.AgentWorktree) time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.byAgent[keyOf(agent)].failedAt
}

// isDialog: the frame of a daemon that does not say since when tells of a dialog. A daemon also reports
// a turn whose background work took too long as a Stop that is WAITING and awaits input; there the
// prompt is open, and no dialog.
func isDialog(state, hook string, awaitingInput *bool) bool {
	return hook == hookNotification && state == apigen.AgentActivityStateWaiting.String() && awaitingInput != nil && *awaitingInput
}

// dialogSince is since when the agent's dialog is open, zero for none. known = false when the agent
// has sent no frame on this connection of its daemon.
func (a *activity) dialogSince(agent store.AgentWorktree) (since time.Time, known bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.byAgent[keyOf(agent)]
	return e.dialogSince, ok
}

// dialog: the agent waits for an answer that only a person can give, also while its main
// conversation goes on beside a subagent's dialog.
func (a *activity) dialog(agent store.AgentWorktree) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.byAgent[keyOf(agent)]
	return ok && e.dialog
}

// reportedOf is the state as people read it (qits-1601): an idle agent whose
// own background work still runs, and that waits for no input, is BUSY.
func (a *activity) reportedOf(agent store.AgentWorktree) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.byAgent[keyOf(agent)]
	if !ok || a.expired(e.activityEntry, a.now()) {
		return "", false
	}
	idle := e.state == apigen.AgentActivityStateIdle.String() || e.state == apigen.AgentActivityStateWaiting.String()
	if idle && e.backgroundWork && !(e.awaitingInput != nil && *e.awaitingInput) {
		return apigen.AgentActivityStateBusy.String(), true
	}
	return e.state, true
}

// reportedOf is the activity's, but an agent that waits for quota never works.
func (s *Service) reportedOf(a store.AgentWorktree) (string, bool) {
	state, ok := s.activity.reportedOf(a)
	if ok && waitsForQuota(a) && state == apigen.AgentActivityStateBusy.String() {
		state = apigen.AgentActivityStateIdle.String()
	}
	return state, ok
}

// workOf is what the agent last said keeps it busy: a turn, or the background
// work it left behind.
func (a *activity) workOf(agent store.AgentWorktree) lifecycle.Work {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.byAgent[keyOf(agent)]
	switch {
	case !ok || e.state == apigen.AgentActivityStateEnded.String():
		return lifecycle.WorkUnknown
	case e.state == apigen.AgentActivityStateBusy.String():
		return lifecycle.WorkTurn
	case e.backgroundWork:
		return lifecycle.WorkBackground
	}
	return lifecycle.WorkUnknown
}

// expire drops the expired ENDED entries and answers the rows whose rollup
// flipped.
func (a *activity) expire() []int64 {
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	before := map[int64]string{}
	for _, e := range a.byCommand {
		if a.expired(e, now) {
			if _, ok := before[e.rowID]; !ok {
				before[e.rowID] = a.rollupLocked(e.rowID, now)
			}
		}
	}
	for k, e := range a.byCommand {
		if a.expired(e, now) {
			delete(a.byCommand, k)
		}
	}
	for k, e := range a.byAgent {
		if a.expired(e.activityEntry, now) {
			delete(a.byAgent, k)
		}
	}
	var flipped []int64
	for row, was := range before {
		if was != a.rollupLocked(row, now) {
			flipped = append(flipped, row)
		}
	}
	return flipped
}

// AgentActivity is the rollup of a workspace's agents' activity, nil when
// none is known: the lifecycle's DaemonInfo.Activity.
func (s *Service) AgentActivity(rowID int64) *string {
	if r := s.activity.Rollup(rowID); r != "" {
		return &r
	}
	return nil
}

// sink runs the work the daemon frames call for in their order, off the
// socket's read goroutine (Java's sinkDispatch).
type sink struct {
	mu    sync.Mutex
	queue []func(context.Context)
	wake  chan struct{}
	// pending counts the work submitted and not yet done.
	pending atomic.Int64
}

func newSink() *sink { return &sink{wake: make(chan struct{}, 1)} }

// maxQueued bounds the frames' work waiting; past it a frame's work is
// dropped (the sweep repairs what it would have done).
const maxQueued = 10000

func (k *sink) submit(fn func(context.Context)) bool {
	k.mu.Lock()
	if len(k.queue) >= maxQueued {
		k.mu.Unlock()
		return false
	}
	k.pending.Add(1)
	k.queue = append(k.queue, fn)
	k.mu.Unlock()
	select {
	case k.wake <- struct{}{}:
	default:
	}
	return true
}

func (k *sink) run(ctx context.Context) {
	for {
		k.mu.Lock()
		if len(k.queue) == 0 {
			k.mu.Unlock()
			select {
			case <-ctx.Done():
				k.drain()
				return
			case <-k.wake:
				continue
			}
		}
		fn := k.queue[0]
		k.queue = k.queue[1:]
		k.mu.Unlock()
		func() {
			defer k.pending.Add(-1)
			fn(ctx)
		}()
	}
}

func (k *sink) drain() {
	k.mu.Lock()
	n := len(k.queue)
	k.queue = nil
	k.mu.Unlock()
	for range n {
		k.pending.Add(-1)
	}
}
