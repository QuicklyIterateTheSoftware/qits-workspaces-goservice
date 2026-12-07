package lifecycle

import (
	"sync"
	"time"

	"github.com/google/uuid"
)

// The segments a TARGET start narrates, as Java names them.
const (
	segQueued    = "queued"
	segContainer = "container"
	segClone     = "clone"
)

// Frame is one step of a technical process, the Java TechnicalProcessFrame:
// kind segment-open, line, segment-settled or done.
type Frame struct {
	Segment string `json:"segment"`
	Kind    string `json:"kind"`
	Seq     int64  `json:"seq"`
	Line    string `json:"line,omitempty"`
	Status  string `json:"status,omitempty"`
}

const (
	maxLineChars = 4000
	maxFrames    = 5000
)

// Process is a technical process: the narrated start of a workspace. The
// per-process event stream (qits-3347) reads Frames and waits on Changed.
type Process struct {
	ID    string
	RowID int64

	mu       sync.Mutex
	frames   []Frame
	seq      int64
	segments map[string]*bool // nil = open, else settled ok
	order    []string
	ok       *bool // the provision's outcome
	done     bool
	doneOK   bool
	changed  chan struct{}
	onDone   func(*Process)
	lastSeen time.Time
}

// Frames are the frames so far and whether the process is done.
func (p *Process) Frames() ([]Frame, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Frame(nil), p.frames...), p.done
}

// FramesAfter are the frames whose seq is above seq, and whether the
// process is done: what a stream subscriber has not sent yet (qits-3347).
func (p *Process) FramesAfter(seq int64) ([]Frame, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := len(p.frames)
	for i > 0 && p.frames[i-1].Seq > seq {
		i--
	}
	return append([]Frame(nil), p.frames[i:]...), p.done
}

// Changed is closed at the next frame.
func (p *Process) Changed() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.changed
}

// Done tells whether the process ended, and how.
func (p *Process) Done() (done, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.done, p.doneOK
}

func (p *Process) emit(f Frame) {
	f.Seq = p.seq
	p.seq++
	if len(p.frames) >= maxFrames {
		p.frames = append(p.frames[:0:0], p.frames[len(p.frames)-maxFrames+1:]...)
	}
	p.frames = append(p.frames, f)
	p.lastSeen = time.Now()
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *Process) openLocked(name string) {
	if p.done {
		return
	}
	if _, ok := p.segments[name]; ok {
		return
	}
	p.segments[name] = nil
	p.order = append(p.order, name)
	p.emit(Frame{Segment: name, Kind: "segment-open"})
}

// OpenSegment opens a segment once.
func (p *Process) OpenSegment(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.openLocked(name)
}

func (p *Process) lineLocked(segment, line string) {
	if p.done {
		return
	}
	p.openLocked(segment)
	if p.segments[segment] != nil {
		return
	}
	if len(line) > maxLineChars {
		line = line[:maxLineChars]
	}
	p.emit(Frame{Segment: segment, Kind: "line", Line: line})
}

// AppendLine adds a line to a segment, opening it.
func (p *Process) AppendLine(segment, line string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lineLocked(segment, line)
}

func (p *Process) settleLocked(segment string, ok bool) {
	if p.done {
		return
	}
	p.openLocked(segment)
	if p.segments[segment] != nil {
		return
	}
	p.segments[segment] = &ok
	p.emit(Frame{Segment: segment, Kind: "segment-settled", Status: status(ok)})
	p.maybeFinish()
}

// SettleSegment settles a segment ok or failed.
func (p *Process) SettleSegment(segment string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.settleLocked(segment, ok)
}

func (p *Process) finishProvisionLocked(ok bool) {
	if p.done || p.ok != nil {
		return
	}
	p.ok = &ok
	if !ok {
		p.finish()
		return
	}
	p.maybeFinish()
}

// FinishProvision says the start ended, ok or not.
func (p *Process) FinishProvision(ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.finishProvisionLocked(ok)
}

// FailProvision fails the last open segment with message, settles every open
// one failed and ends the process.
func (p *Process) FailProvision(message string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done {
		return
	}
	last := ""
	for _, name := range p.order {
		if p.segments[name] == nil {
			last = name
		}
	}
	if last == "" {
		p.openLocked("error")
		last = "error"
	}
	if message != "" {
		p.lineLocked(last, message)
	}
	for _, name := range p.order {
		if p.segments[name] == nil {
			f := false
			p.segments[name] = &f
			p.emit(Frame{Segment: name, Kind: "segment-settled", Status: status(false)})
		}
	}
	p.finishProvisionLocked(false)
}

// CompleteNoOp ends the process at once with one settled note.
func (p *Process) CompleteNoOp(segment, note string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done {
		return
	}
	p.openLocked(segment)
	p.lineLocked(segment, note)
	p.settleLocked(segment, true)
	p.finishProvisionLocked(true)
}

func (p *Process) maybeFinish() {
	if !p.done && p.ok != nil && *p.ok {
		p.finish()
	}
}

func (p *Process) finish() {
	ok := p.ok != nil && *p.ok
	for _, s := range p.segments {
		if s == nil || !*s {
			ok = false
		}
	}
	p.done, p.doneOK = true, ok
	p.emit(Frame{Kind: "done", Status: status(ok)})
	if p.onDone != nil {
		go p.onDone(p)
	}
}

func status(ok bool) string {
	if ok {
		return "ok"
	}
	return "failed"
}

// Processes holds the live technical processes, one active per workspace
// row. A finished one is kept for DoneTTL so a late subscriber can replay
// it; one idle for MaxIdle is ended.
type Processes struct {
	DoneTTL, MaxIdle time.Duration
	// OnChange, when set, hears that row rowID's process began or ended: the
	// workspace stream's process hint (qits-3347). Set it before the first
	// Begin.
	OnChange func(rowID int64)

	mu     sync.Mutex
	byID   map[string]*Process
	active map[int64]string
}

// NewProcesses is Java's registry defaults: done kept 60s, idle ended at 15m.
func NewProcesses() *Processes {
	return &Processes{DoneTTL: time.Minute, MaxIdle: 15 * time.Minute,
		byID: map[string]*Process{}, active: map[int64]string{}}
}

// Begin opens a process for row rowID; it is the row's active one.
func (r *Processes) Begin(rowID int64) *Process {
	p := &Process{ID: uuid.NewString(), RowID: rowID, segments: map[string]*bool{},
		changed: make(chan struct{}), lastSeen: time.Now()}
	p.onDone = r.ended
	r.mu.Lock()
	r.byID[p.ID] = p
	r.active[rowID] = p.ID
	r.mu.Unlock()
	time.AfterFunc(r.MaxIdle, func() { r.reap(p) })
	if r.OnChange != nil {
		r.OnChange(rowID)
	}
	return p
}

func (r *Processes) reap(p *Process) {
	p.mu.Lock()
	idle := time.Since(p.lastSeen)
	done := p.done
	p.mu.Unlock()
	if done {
		return
	}
	if idle < r.MaxIdle {
		time.AfterFunc(r.MaxIdle-idle, func() { r.reap(p) })
		return
	}
	p.FinishProvision(false)
}

func (r *Processes) ended(p *Process) {
	r.mu.Lock()
	if r.active[p.RowID] == p.ID {
		delete(r.active, p.RowID)
	}
	r.mu.Unlock()
	if r.OnChange != nil {
		r.OnChange(p.RowID)
	}
	time.AfterFunc(r.DoneTTL, func() {
		r.mu.Lock()
		delete(r.byID, p.ID)
		r.mu.Unlock()
	})
}

// Find is a process by id, live or recently done.
func (r *Processes) Find(id string) (*Process, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.byID[id]
	return p, ok
}

// ActiveFor is row rowID's running process, "" when none runs.
func (r *Processes) ActiveFor(rowID int64) string {
	r.mu.Lock()
	id, ok := r.active[rowID]
	p := r.byID[id]
	r.mu.Unlock()
	if !ok || p == nil {
		return ""
	}
	if done, _ := p.Done(); done {
		return ""
	}
	return id
}
