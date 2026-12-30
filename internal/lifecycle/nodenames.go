package lifecycle

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A node can be renamed at nodes-control, and only its id stays (qits-5997). The rows go on naming a node by its name, which the
// version before reads too, and the table node_name says whose name that is. followNames compares it, by the id, with the whole list of
// nodes-control, and renames the node in every row at once. It runs before each start, with each pass of the container watch and of the
// directories, and before a container is recorded. While nodes-control is silent, the names stay as they are. The table is read each time:
// another process, or an older answer that came late, may have written it since.

// followNodes asks nodes-control for its nodes and has the rows follow their names.
func (s *Service) followNodes(ctx context.Context) ([]nodescontrol.Node, error) {
	known, err := s.Containers.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	return known, s.followNames(ctx, known)
}

// followNode is the name that the rows have for the node of a container, once they follow. It is "" when that is no name of this node
// alone: two nodes have it, and nobody can tell them apart by it.
func (s *Service) followNode(ctx context.Context, node nodescontrol.NodeRef) (string, error) {
	if node.ID == "" {
		return node.Target, nil
	}
	rows, err := s.q.ListNodeNames(ctx)
	if err != nil {
		return "", err
	}
	if slices.Contains(rows, store.NodeName{ID: node.ID, Name: node.Target}) {
		return node.Target, nil
	}
	known, err := s.followNodes(ctx)
	if err != nil {
		return "", err
	}
	if rows, err = s.q.ListNodeNames(ctx); err != nil {
		return "", err
	}
	if i := slices.IndexFunc(rows, func(r store.NodeName) bool { return r.ID == node.ID }); i >= 0 {
		return rows[i].Name, nil
	}
	if doubleNames(known)[node.Target] || slices.ContainsFunc(rows, func(r store.NodeName) bool { return r.Name == node.Target }) {
		return "", nil
	}
	return node.Target, nil
}

// doubleNames are the names that more than one node has.
func doubleNames(known []nodescontrol.Node) map[string]bool {
	seen, double := map[string]bool{}, map[string]bool{}
	for _, n := range known {
		if seen[n.Target] {
			double[n.Target] = true
		}
		seen[n.Target] = true
	}
	return double
}

// followNames has the rows follow the names of known, which are all nodes of nodes-control. A name that two of them have is left out: the
// rows of both keep the name of before.
func (s *Service) followNames(ctx context.Context, known []nodescontrol.Node) error {
	double := doubleNames(known)
	s.sayDoubleNames(double)
	rows, err := s.q.ListNodeNames(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(known, func(n nodescontrol.Node) bool {
		return n.ID != "" && n.Target != "" && !double[n.Target] && !slices.Contains(rows, store.NodeName{ID: n.ID, Name: n.Target})
	}) {
		return nil
	}
	return s.tx(ctx, func(q *store.Queries) error { return s.renameNodes(ctx, q, known, double) })
}

// sayDoubleNames logs which names two nodes have, once until that changes.
func (s *Service) sayDoubleNames(double map[string]bool) {
	names := strings.Join(slices.Sorted(maps.Keys(double)), ", ")
	s.mu.Lock()
	said := s.doubleNames == names
	s.doubleNames = names
	s.mu.Unlock()
	if !said && names != "" {
		s.log().Warn("two nodes of nodes-control have the same name; no workspace starts on either before one is renamed", "names", names)
	}
}

// renameNodes is followNames in its transaction.
func (s *Service) renameNodes(ctx context.Context, q *store.Queries, known []nodescontrol.Node, double map[string]bool) error {
	if err := q.LockNodeNames(ctx); err != nil {
		return err
	}
	rows, err := q.ListNodeNames(ctx)
	if err != nil {
		return err
	}
	names, holder := map[string]string{}, map[string]string{}
	for _, r := range rows {
		names[r.ID], holder[r.Name] = r.Name, r.ID
	}
	to := map[string]string{} // the new name of each node that is new or renamed
	there := map[string]bool{}
	for _, n := range known {
		there[n.ID] = true
		if n.ID != "" && n.Target != "" && !double[n.Target] && names[n.ID] != n.Target {
			to[n.ID] = n.Target
		}
	}
	// Another node had the name before, and has none of its own now: it was deleted, or shares one. What it has is not the new one's, so it
	// gets a name that no node can have. A deleted one may be the same machine that joined again; a person says so (SameMachine). The
	// placement list goes on with the name then: it says where new workspaces go, and nothing is lost by that.
	for _, id := range slices.Sorted(maps.Keys(to)) {
		if had := holder[to[id]]; had != "" && to[had] == "" {
			to[had] = beforeName(to[id], had)
			s.log().Warn("a node has the name of another one, whose workspaces wait until it is known again or a person says that it is the same machine", "name", to[id], "node", id, "before", had)
		}
	}
	// Two nodes can swap their names, so every old name goes before a new one comes.
	between := func(id string) string { return "(renamed: " + id + ")" }
	ids := slices.Sorted(maps.Keys(to))
	for _, id := range ids {
		if old := names[id]; old != "" {
			if err := renameNode(ctx, q, id, old, between(id), there[id]); err != nil {
				return err
			}
		}
	}
	for _, id := range ids {
		if old := names[id]; old != "" {
			if err := renameNode(ctx, q, id, between(id), to[id], there[id]); err != nil {
				return err
			}
			s.log().Info("a node has another name, and its workspaces and their directories follow", "node", id, "before", old, "name", to[id])
		} else if err := q.PutNodeName(ctx, store.PutNodeNameParams{ID: id, Name: to[id]}); err != nil {
			return err
		}
	}
	return s.moveLost(ctx, q)
}

// moveLost has a directory follow the container of its workspace, when their node was renamed before anything told its id.
func (s *Service) moveLost(ctx context.Context, q *store.Queries) error {
	moved, err := q.MoveLostWorkspaceDirectories(ctx)
	for _, m := range moved {
		s.log().Warn("a workspace's directory follows its container to the new name of their node", "workspace", m.WorkspaceID, "node", m.Node)
	}
	return err
}

// renameNode gives the node id another name in all rows, in the placement list only with listed.
func renameNode(ctx context.Context, q *store.Queries, id, old, name string, listed bool) error {
	if _, err := renameRows(ctx, q, old, name, listed); err != nil {
		return err
	}
	return q.PutNodeName(ctx, store.PutNodeNameParams{ID: id, Name: name})
}

// renameRows answers how many rows had the old name.
func renameRows(ctx context.Context, q *store.Queries, old, name string, listed bool) (int64, error) {
	n, err := q.RenameNodeOfWorkspaces(ctx, store.RenameNodeOfWorkspacesParams{OldName: old, NewName: name})
	if err != nil {
		return 0, err
	}
	if err := q.DropDoubleWorkspaceDirectories(ctx, store.DropDoubleWorkspaceDirectoriesParams{OldName: old, NewName: name}); err != nil {
		return 0, err
	}
	d, err := q.RenameNodeOfWorkspaceDirectories(ctx, store.RenameNodeOfWorkspaceDirectoriesParams{OldName: old, NewName: name})
	if err != nil || !listed {
		return n + d, err
	}
	doubles, err := q.DropDoublePlacementNode(ctx, store.DropDoublePlacementNodeParams{OldName: old, NewName: name})
	if err != nil {
		return 0, err
	}
	p, err := q.RenamePlacementNode(ctx, store.RenamePlacementNodeParams{OldName: old, NewName: name})
	return n + d + doubles + p, err
}

// --- the same machine under a new id ---------------------------------------------------------------

// beforeName is what the rows call a node whose name another one has now, and nameBefore reads it.
func beforeName(name, id string) string { return name + " (before: " + id + ")" }

var nameBefore = regexp.MustCompile(`^(.+) \(before: (.+)\)$`)

// CodeSameMachine: the statement that a node is the machine of an earlier one was refused.
const CodeSameMachine = "INVALID_SAME_MACHINE"

// SameMachine takes a person's word that node is the machine that the rows call before: it was deleted at nodes-control and joined again,
// which gave it a new id. Its workspaces, their directories and the place in the list are node's then. Nothing finds that out by itself,
// since another machine of the same name has none of the directories. It answers how many rows changed.
func (s *Service) SameMachine(ctx context.Context, node, before, by string) (int64, error) {
	node, before = strings.TrimSpace(node), strings.TrimSpace(before)
	refuse := func(format string, args ...any) error {
		return &Refusal{Status: http.StatusBadRequest, Code: CodeSameMachine, Message: fmt.Sprintf(format, args...)}
	}
	if node == "" || before == "" || node == before {
		return 0, refuse("Name the node, and the other name that its workspaces wait with")
	}
	if s.Containers == nil {
		return 0, &Refusal{Status: http.StatusConflict, Code: codeNodesUnavailable, Message: "This service has no nodes-control to ask for its nodes"}
	}
	known, err := s.followNodes(ctx)
	if err != nil {
		return 0, &Refusal{Status: http.StatusConflict, Code: codeNodesUnavailable, Message: "nodes-control could not be asked for its nodes: " + err.Error()}
	}
	there := map[string]bool{}
	id := ""
	for _, n := range known {
		there[n.ID] = true
		if n.Target == before {
			return 0, refuse("nodes-control has a node %s, so %s is another machine", before, node)
		}
		if n.Target == node {
			id = n.ID
		}
	}
	switch {
	case id == "":
		return 0, refuse("nodes-control has no node %s", node)
	case doubleNames(known)[node]:
		return 0, refuse("Two nodes have the name %s: rename one first", node)
	}
	var changed int64
	err = s.tx(ctx, func(q *store.Queries) error {
		if err := q.LockNodeNames(ctx); err != nil {
			return err
		}
		names, err := q.ListNodeNames(ctx)
		if err != nil {
			return err
		}
		if !slices.Contains(names, store.NodeName{ID: id, Name: node}) {
			return refuse("The name %s is changing just now: say it again", node)
		}
		for _, n := range names {
			if n.Name == before && there[n.ID] {
				return refuse("nodes-control still has the node that is %s here, so %s is another machine", before, node)
			}
		}
		if changed, err = renameRows(ctx, q, before, node, true); err != nil {
			return err
		}
		if changed == 0 {
			return refuse("Nothing here waits for a node %s", before)
		}
		return q.DeleteNodeName(ctx, before)
	})
	if err != nil {
		return 0, err
	}
	s.log().Warn("a person says that a node is the machine of an earlier one, and it has its workspaces now", "node", node, "id", id, "before", before, "by", by)
	return changed, nil
}

// sayWhoIsMissing is what helps when the nodes of a start are not known: which machine has the directory, and how a person gives it back.
func sayWhoIsMissing(unknown []string) string {
	for _, n := range unknown {
		if m := nameBefore.FindStringSubmatch(n); m != nil {
			return fmt.Sprintf(". Its /workspace is on the machine that was node %s with the id %s, which was deleted; the node %s of now has another id. "+
				"If it is the same machine, an administrator says so: `qits workspaces placement-nodes same-machine %s '%s'`", m[1], m[2], m[1], m[1], n)
		}
	}
	return ""
}
