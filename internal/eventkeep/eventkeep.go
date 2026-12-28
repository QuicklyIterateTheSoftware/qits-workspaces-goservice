// Package eventkeep says how long qits-events keeps each event this service
// publishes, and stamps it on the way to the bus (qits-5391).
package eventkeep

import (
	"context"
	"fmt"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// keeps is how long qits-events keeps each event. The publisher decides; the
// events consumers rebuild their state from are for good; at least 8 days,
// as waits read 7 days back (qits-5391). A name missing here is not published.
//
// An event says that something happened that another part or a person acts on. Progress,
// measurements and settings are none: they are read from the service that has them (qits-5566).
var keeps = map[string]eventstream.Keep{
	waits.NameAgentWaitOpened:        eventstream.KeepDays(30),
	waits.NameAgentWaitChanged:       eventstream.KeepDays(30),
	waits.NameAgentWaitClosed:        eventstream.KeepDays(30),
	waits.NameDeskWaitClosed:         eventstream.KeepDays(30),
	waits.NameProjectAgentWaitClosed: eventstream.KeepDays(30),
	waits.NameProjectAgentWaitNotice: eventstream.KeepDays(30),

	lifecycle.EventWorkspaceStarted: eventstream.KeepDays(30),
	lifecycle.EventWorkspaceStopped: eventstream.KeepDays(30),
	lifecycle.EventWorkspaceFailed:  eventstream.KeepDays(30),
	lifecycle.EventWorkspaceRemoved: eventstream.KeepDays(30),

	agents.EventActivityChanged:  eventstream.KeepDays(30),
	agents.EventAttentionChanged: eventstream.KeepDays(30),
	agents.EventCleanupDeferred:  eventstream.KeepDays(30),
	agents.EventHarnessExited:    eventstream.KeepDays(30),
	agents.EventNudged:           eventstream.KeepDays(30),
	agents.EventObsolete:         eventstream.KeepDays(30),
	agents.EventPlaced:           eventstream.KeepDays(30),
	agents.EventRemoved:          eventstream.KeepDays(30),
	agents.EventRequeued:         eventstream.KeepDays(30),
	agents.EventStarted:          eventstream.KeepDays(30),
	agents.EventStartRefused:     eventstream.KeepDays(30),
	agents.EventStopped:          eventstream.KeepDays(30),
	agents.NameThreadUnattended:  eventstream.KeepDays(30),
}

// Bus publishes on Inner, each event with the Keep of its name; a name keeps
// lacks is an error and is not published. Every publisher of the service is
// handed one.
type Bus struct {
	Inner interface {
		Publish(ctx context.Context, e eventstream.Event) (string, error)
	}
}

// Publish sends e on.
func (b Bus) Publish(ctx context.Context, e eventstream.Event) (string, error) {
	keep, ok := keeps[e.Name]
	if !ok {
		return "", fmt.Errorf("event %s declares no keep", e.Name)
	}
	e.Keep = keep
	return b.Inner.Publish(ctx, e)
}
