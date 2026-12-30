package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The maintenance windows of the nodes (qits-5833; nodes-control's contract, section 14.13). While one holds, its node takes no new
// container and starts no stopped one. A window that stops the containers keeps their memory and starts them again at its end, as a new generation.
//
//	stopped by it     the row keeps its state and its token, and says until when. A person's stop ends it for good, as nodes-control then
//	                  does not start the container again
//	a desk            goes to another node of the list, if one has room now and the maintenance does not end soon. Else it waits too,
//	                  and somebody is told (deskwaits.go)
//	a start           is refused there, and says until when
//	a new container   for one that runs (a renewal, a recreate) waits, since the next one could not start (imagefirst.go)

const (
	// stoppedByMaintenance starts the runtime detail of a live row whose container a maintenance has stopped.
	stoppedByMaintenance = "stopped by the maintenance of "
	// deskMovesFor is how long the maintenance has to go on at least for a desk to go to another node: it leaves its /workspace, and the
	// sessions and the memory of its agents, which are on the node.
	deskMovesFor = 15 * time.Minute
	// maintenanceReason is the most characters of a window's reason that a row says.
	maintenanceReason = 200
	// codeImageNotPulled: the container was not recreated while its node could not take a new one.
	codeImageNotPulled = "WORKSPACE_IMAGE_NOT_PULLED"
)

// untilWhen says when the maintenance ends; nil is one that could not be read.
func untilWhen(until *time.Time, reason *string) string {
	text := "until somebody ends it"
	if until != nil {
		text = "until " + until.UTC().Add(time.Minute-1).Truncate(time.Minute).Format("2006-01-02 15:04 UTC")
	}
	if why := shortened(deref(reason), maintenanceReason); why != "" {
		text += " (" + why + ")"
	}
	return text
}

func inMaintenance(node string, m *nodescontrol.Maintenance) string {
	if m == nil {
		return "node " + node + " is in maintenance until it ends"
	}
	return "node " + node + " is in maintenance " + untilWhen(m.Until, m.Reason)
}

// closedNode is the refusal of a node in maintenance.
func closedNode(node string, m *nodescontrol.Maintenance) *nodescontrol.Problem {
	in := nodescontrol.NodeInMaintenance{Node: nodescontrol.NodeRef{Target: node}}
	if m != nil {
		in.Until, in.Reason = m.Until, m.Reason
	}
	return &nodescontrol.Problem{Status: http.StatusConflict, Code: nodescontrol.CodeNoSpace, Maintenance: []nodescontrol.NodeInMaintenance{in},
		Message: noSpacePrefix + ": " + inMaintenance(node, m)}
}

// closedBy is p in the words of this service when a maintenance is its reason, else p. Every request names its node, so there is one.
func closedBy(p *nodescontrol.Problem) *nodescontrol.Problem {
	if p == nil || len(p.Maintenance) == 0 {
		return p
	}
	in := p.Maintenance[0]
	return closedNode(in.Node.Target, &nodescontrol.Maintenance{Until: in.Until, Reason: in.Reason})
}

var refusedByWindow = regexp.MustCompile(`^` + noSpacePrefix + `: node \S+ is in maintenance until `)

// refusedForMaintenance tells whether the STOPPED row says that maintenance alone is why no node takes it.
func refusedForMaintenance(row store.Workspace) bool {
	return row.RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String() && refusedByWindow.MatchString(deref(row.RuntimeError))
}

// isStoppedByMaintenance tells whether the live row says that a maintenance has stopped its container.
func isStoppedByMaintenance(row store.Workspace) bool {
	return live(row.RuntimeStatus) && strings.HasPrefix(deref(row.RuntimeError), stoppedByMaintenance)
}

// nodeOf looks up node by its target name in nodes-control.
func (s *Service) nodeOf(ctx context.Context, node string) (nodescontrol.Node, bool, error) {
	known, err := s.Containers.ListNodes(ctx)
	if err != nil {
		return nodescontrol.Node{}, false, err
	}
	if i := slices.IndexFunc(known, func(n nodescontrol.Node) bool { return n.Target == node }); i >= 0 {
		return known[i], true, nil
	}
	return nodescontrol.Node{}, false, nil
}

// maintenanceOf is the maintenance that node is in now, nil when it is in none.
func (s *Service) maintenanceOf(ctx context.Context, node string) (*nodescontrol.Maintenance, error) {
	n, found, err := s.nodeOf(ctx, node)
	if err != nil || !found {
		return nil, err
	}
	return n.Maintenance, nil
}

// stoppedText is what the row of the container c says that a maintenance has stopped, "" when that cannot be told now.
func (s *Service) stoppedText(ctx context.Context, c nodescontrol.Container) string {
	m, err := s.maintenanceOf(ctx, c.Node.Target)
	if err != nil || m == nil {
		return ""
	}
	return stoppedByMaintenance + "node " + c.Node.Target + " " + untilWhen(m.Until, m.Reason) + "; it goes on by itself then"
}

// stoppedMeanwhile is the refusal of the node when a maintenance has stopped c, a container that works for a start; nil else.
func (s *Service) stoppedMeanwhile(ctx context.Context, c nodescontrol.Container) *nodescontrol.Problem {
	if !c.StoppedByMaintenance {
		return nil
	}
	m, _ := s.maintenanceOf(ctx, c.Node.Target) // without it the refusal says less
	return closedNode(c.Node.Target, m)
}

// heldByMaintenance tells whether a maintenance has stopped the container under h, so that its daemon cannot connect.
func (s *Service) heldByMaintenance(ctx context.Context, h home) bool {
	if h.lease || s.Containers == nil {
		return false
	}
	c, found, err := s.Containers.GetContainer(ctx, h.id.String())
	return err == nil && found && c.StoppedByMaintenance
}

// staysFor refuses a new container for the live row while its node is in maintenance, or when nobody can tell: nil when it may be ended.
func (s *Service) staysFor(ctx context.Context, row store.Workspace) error {
	if s.Containers == nil || !placedOnNodes(row) || !live(row.RuntimeStatus) {
		return nil
	}
	m, err := s.maintenanceOf(ctx, *row.Node)
	switch {
	case err != nil:
		return notRecreated(row.ID, "nodes-control could not be asked ("+err.Error()+")")
	case m != nil:
		return notRecreated(row.ID, inMaintenance(*row.Node, m))
	}
	return nil
}

// deskElsewhere has a desk that a maintenance keeps from running start on another node of the list, if one has room for it now. It
// answers whether the row moved. It does not come back by itself.
func (s *Service) deskElsewhere(ctx context.Context, rowID int64) (bool, error) {
	row, err := s.q.GetWorkspace(ctx, rowID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || !keptByMaintenance(row) {
		return false, err
	}
	m, err := s.maintenanceOf(ctx, *row.Node)
	if err != nil || m == nil || m.Until != nil && m.Until.Before(s.now().Add(deskMovesFor)) {
		return false, err
	}
	to, err := s.otherNodeFor(ctx, row)
	if err != nil || to == "" {
		return false, err
	}
	if live(row.RuntimeStatus) {
		// The maintenance may have ended just now, or another process was faster.
		if c, found, err := s.Containers.GetContainer(ctx, row.ContainerID.String()); err != nil || !found || !c.StoppedByMaintenance {
			return false, err
		}
	}
	s.log().Warn("a desk leaves a node in maintenance for another one: it begins there with a new /workspace, and without the sessions of its agents",
		"workspace", row.ID, "node", *row.Node, "to", to, "until", untilWhen(m.Until, m.Reason))
	// A person who stops it meanwhile goes first.
	wanted := func(w store.Workspace) bool { return live(w.RuntimeStatus) || keptByMaintenance(w) }
	return true, s.giveUpThen(ctx, row, inMaintenance(*row.Node, m)+", and node "+to+" has room", wanted, true)
}

// keptByMaintenance tells whether the row is a desk that does not run only since its node is in maintenance.
func keptByMaintenance(row store.Workspace) bool {
	return row.Status == apigen.WorkspaceStatusActive.String() && row.ProjectAgents && placedOnNodes(row) &&
		(isStoppedByMaintenance(row) || refusedForMaintenance(row) && row.CommissionedTokenID == nil)
}

// otherNodeFor is a node that can take the row's container now if its placement is given up, "" when there is none.
func (s *Service) otherNodeFor(ctx context.Context, row store.Workspace) (string, error) {
	room, err := s.measure(ctx, &row)
	if err != nil {
		return "", err
	}
	anew := row
	anew.Node = nil
	cands, _, err := s.candidates(ctx, anew)
	if err != nil {
		return "", err
	}
	mb, err := s.containerMemoryMb(ctx, row)
	if err != nil {
		return "", err
	}
	return s.firstWithRoom(ctx, row, room, cands, int64(mb)*mib), nil
}

// firstWithRoom is the first node that can take a container of size bytes for the row, "" when none can.
func (s *Service) firstWithRoom(ctx context.Context, row store.Workspace, room measured, cands []candidate, size int64) string {
	filled := s.FillFromMirror != nil && s.FillFromMirror(ctx, row.ID)
	for _, c := range room.roomFirst(s, cands, size) {
		if room.takes(s, c.node.Target, size) && (!filled || s.whyNotFilled(room, c.node) == nil) {
			return c.node.Target
		}
	}
	return ""
}

// takes tells whether node can take a container of size bytes now.
func (m measured) takes(s *Service, node string, size int64) bool {
	return m.room(s, node).unfit == "" && noRoomOn(m, s, node, size) == nil
}

func notRecreated(rowID int64, why string) *Refusal {
	return &Refusal{Status: http.StatusConflict, Code: codeImageNotPulled, why: why, Message: fmt.Sprintf(
		"Workspace %d is not recreated, and its old container stays: %s. Recreate it when that is over, or stop it", rowID, why)}
}
