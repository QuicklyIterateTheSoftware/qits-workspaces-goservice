package projectmemory

import "time"

// presence is what the daemon's list says of a path.
type presence int

const (
	// absent: a complete list does not name it.
	absent presence = iota
	// present: it is there.
	present
	// unlisted: it is not known to be there, and not known to be gone, so no deletion follows: the list
	// was not complete, or the file went while the sync ran.
	unlisted
)

// here is a file on the volume.
type here struct {
	is       presence
	sha      string
	modified time.Time
}

// held is a file in project_memory_file. The zero value is one it does not hold.
type held struct {
	sha      string
	modified time.Time
	// deleted is when it was found deleted, nil for one that is not.
	deleted *time.Time
}

// action is what a sync does with one path.
type action int

const (
	// nothing: both sides are as they are to be.
	nothing action = iota
	// see: only project_memory_seen is written.
	see
	// forget: the volume's row in project_memory_seen goes; the file is deleted on both sides.
	forget
	// writeHere: the held file goes to the volume.
	writeHere
	// deleteHere: the volume's file is deleted, as the held one is.
	deleteHere
	// markDeleted: the held file was deleted on the volume.
	markDeleted
	// take: the volume's file is held from now on.
	take
	// hereWins, heldWins: a conflict. The loser goes to the versions.
	hereWins
	heldWins
	// deletionWins: a conflict of a file this volume never synced with a later deletion.
	deletionWins
)

var actionNames = [...]string{"nothing", "see", "forget", "writeHere", "deleteHere", "markDeleted", "take",
	"hereWins", "heldWins", "deletionWins"}

func (a action) String() string { return actionNames[a] }

// needsHere tells whether the action needs the content of the volume's file.
func (a action) needsHere() bool {
	return a == take || a == hereWins || a == heldWins || a == deletionWins
}

// decide is the sync's table (qits-5408) for one path: h on the volume, k as held, seen what the volume had
// after its last sync ("" for never). It is pure. A time in the future counts as now, times compare by
// the millisecond, and on a tie the held side wins.
func decide(h here, k held, seen string, now time.Time) action {
	known, deleted := k.sha != "", k.deleted != nil
	if h.is != present {
		switch {
		case !known:
			return nothing
		case deleted:
			if h.is == absent && seen != "" {
				return forget
			}
			return nothing
		case seen != k.sha:
			return writeHere // never here, or an edit elsewhere, which beats the deletion here
		case h.is == absent:
			return markDeleted
		}
		return nothing
	}
	switch {
	case !known:
		return take
	case deleted:
		switch {
		case seen == h.sha:
			return deleteHere
		case seen != "":
			return take
		case instant(h.modified, now).After(instant(*k.deleted, now)):
			return take
		}
		return deletionWins
	case h.sha == k.sha:
		if seen == h.sha {
			return nothing
		}
		return see
	case seen == h.sha:
		return writeHere
	case seen == k.sha:
		return take
	case instant(h.modified, now).After(instant(k.modified, now)):
		return hereWins
	}
	return heldWins
}

// instant is a file's time as the sync compares and stores it.
func instant(t, now time.Time) time.Time {
	if t.After(now) {
		t = now
	}
	return t.UTC().Truncate(time.Millisecond)
}
