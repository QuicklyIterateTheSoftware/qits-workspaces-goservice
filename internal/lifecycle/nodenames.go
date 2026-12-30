package lifecycle

import (
	"context"
	"maps"
	"slices"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A node can be renamed at nodes-control, and only its id stays (qits-5997). The rows go on naming a node by its name, which the
// version before reads too, and the table node_name says whose name that is. followNames compares it, by the id, with what
// nodes-control says, and renames the node in every row at once. It runs before each start, with each pass of the container watch and of the
// directories, and before a container is recorded. While nodes-control is silent, the names stay as they are.

// followNodes asks nodes-control for its nodes and has the rows follow their names.
func (s *Service) followNodes(ctx context.Context) ([]nodescontrol.Node, error) {
	known, err := s.Containers.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	refs := make([]nodescontrol.NodeRef, 0, len(known))
	for _, n := range known {
		refs = append(refs, nodescontrol.NodeRef{ID: n.ID, Target: n.Target})
	}
	return known, s.followNames(ctx, refs...)
}

// followNames has the rows follow the names of nodes, as nodes-control just said them.
func (s *Service) followNames(ctx context.Context, nodes ...nodescontrol.NodeRef) error {
	nodes = slices.DeleteFunc(nodes, func(n nodescontrol.NodeRef) bool { return n.ID == "" || n.Target == "" })
	s.mu.Lock()
	same := !slices.ContainsFunc(nodes, func(n nodescontrol.NodeRef) bool { return s.nodeNames[n.ID] != n.Target })
	s.mu.Unlock()
	if same {
		return nil
	}
	var names map[string]string
	err := s.tx(ctx, func(q *store.Queries) error {
		var err error
		names, err = s.renameNodes(ctx, q, nodes)
		return err
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.nodeNames = names
	s.mu.Unlock()
	return nil
}

// renameNodes is followNames in its transaction. It answers the name of each node.
func (s *Service) renameNodes(ctx context.Context, q *store.Queries, nodes []nodescontrol.NodeRef) (map[string]string, error) {
	if err := q.LockNodeNames(ctx); err != nil {
		return nil, err
	}
	rows, err := q.ListNodeNames(ctx)
	if err != nil {
		return nil, err
	}
	names, holder := map[string]string{}, map[string]string{}
	for _, r := range rows {
		names[r.ID], holder[r.Name] = r.Name, r.ID
	}
	to := map[string]string{} // the new name of each node that is new or renamed
	for _, n := range nodes {
		if names[n.ID] != n.Target {
			to[n.ID] = n.Target
		}
	}
	// Another node had the name before, and nobody says what it is called now: it was deleted, or its own turn comes later. What it has
	// is not the new one's, so it gets a name that no node can have.
	for _, id := range slices.Sorted(maps.Keys(to)) {
		if had := holder[to[id]]; had != "" && to[had] == "" {
			to[had] = to[id] + " (before: " + had + ")"
			s.log().Warn("a node has the name of another one, whose workspaces wait until it is known again", "name", to[id], "node", id, "before", had)
		}
	}
	// Two nodes can swap their names, so every old name goes before a new one comes.
	between := func(id string) string { return "(renamed: " + id + ")" }
	ids := slices.Sorted(maps.Keys(to))
	for _, id := range ids {
		if old := names[id]; old != "" {
			if err := renameNode(ctx, q, id, old, between(id)); err != nil {
				return nil, err
			}
		}
	}
	for _, id := range ids {
		if old := names[id]; old != "" {
			if err := renameNode(ctx, q, id, between(id), to[id]); err != nil {
				return nil, err
			}
			s.log().Info("a node was renamed, and its workspaces, their directories and the placement list follow", "node", id, "before", old, "name", to[id])
		} else if err := q.PutNodeName(ctx, store.PutNodeNameParams{ID: id, Name: to[id]}); err != nil {
			return nil, err
		}
		names[id] = to[id]
	}
	return names, s.moveLost(ctx, q)
}

// moveLost has a directory follow the container of its workspace, when their node was renamed before anything told its id.
func (s *Service) moveLost(ctx context.Context, q *store.Queries) error {
	moved, err := q.MoveLostWorkspaceDirectories(ctx)
	for _, m := range moved {
		s.log().Warn("a workspace's directory follows its container to the new name of their node", "workspace", m.WorkspaceID, "node", m.Node)
	}
	return err
}

func renameNode(ctx context.Context, q *store.Queries, id, old, name string) error {
	if err := q.RenameNodeOfWorkspaces(ctx, store.RenameNodeOfWorkspacesParams{OldName: old, NewName: name}); err != nil {
		return err
	}
	if err := q.DropDoubleWorkspaceDirectories(ctx, store.DropDoubleWorkspaceDirectoriesParams{OldName: old, NewName: name}); err != nil {
		return err
	}
	if err := q.RenameNodeOfWorkspaceDirectories(ctx, store.RenameNodeOfWorkspaceDirectoriesParams{OldName: old, NewName: name}); err != nil {
		return err
	}
	if err := q.DropDoublePlacementNode(ctx, store.DropDoublePlacementNodeParams{OldName: old, NewName: name}); err != nil {
		return err
	}
	if err := q.RenamePlacementNode(ctx, store.RenamePlacementNodeParams{OldName: old, NewName: name}); err != nil {
		return err
	}
	return q.PutNodeName(ctx, store.PutNodeNameParams{ID: id, Name: name})
}
