package store

// UpdateParams is the update that writes w back as it is: every column UpdateWorkspace writes,
// copied from the row. Write a row through it, never through a literal that lists the fields, so a
// column added later cannot be nulled by a write that forgot it (qits-5341).
func (w Workspace) UpdateParams() UpdateWorkspaceParams {
	return UpdateWorkspaceParams{
		ID: w.ID, Status: w.Status, RuntimeStatus: w.RuntimeStatus, RuntimeError: w.RuntimeError,
		Preamble: w.Preamble, Result: w.Result, ResolvedAt: w.ResolvedAt,
		CommissionedTokenID: w.CommissionedTokenID, CommissionedTokenSubject: w.CommissionedTokenSubject,
		CommissionedToken: w.CommissionedToken, LeaseID: w.LeaseID, TargetID: w.TargetID,
		OomKills: w.OomKills, OomScope: w.OomScope, QueuedAt: w.QueuedAt,
		RecreateRequestedAt: w.RecreateRequestedAt, RecreateRequestedBy: w.RecreateRequestedBy,
		Home: w.Home, ContainerID: w.ContainerID, Node: w.Node, ContainerGeneration: w.ContainerGeneration,
		ContainerGoneAt: w.ContainerGoneAt, ContainerOomGeneration: w.ContainerOomGeneration,
		ContainerMemoryMb: w.ContainerMemoryMb, ContainerMemoryTargetMb: w.ContainerMemoryTargetMb,
		ContainerMemoryWaits: w.ContainerMemoryWaits, LastOomAt: w.LastOomAt, LastOomMemoryMb: w.LastOomMemoryMb,
		RemovedByLeaderAt: w.RemovedByLeaderAt,
	}
}
