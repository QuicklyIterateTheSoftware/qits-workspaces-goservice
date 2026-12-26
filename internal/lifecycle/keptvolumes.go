package lifecycle

import (
	"context"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The work volumes a recreate leaves behind (qits-5400). A recreate used to purge the volume of the
// workspace's lease at once. When the workspace goes on through nodes-control, the volume is kept for as
// long as an ended directory, or a volume of nodes-control's own containers: until then somebody can save
// work from it. A start that goes to a lease again mounts it again, and then it is the workspace's own.

// onLease tells whether the row's work volume is the one it uses.
func onLease(row store.Workspace) bool { return row.LeaseID != nil || deref(row.Home) == homeLease }

// leavesVolume tells whether a recreate of the row leaves its work volume behind.
func (s *Service) leavesVolume(ctx context.Context, row store.Workspace) bool {
	return !row.Adhoc && onLease(row) && s.PlacesOnNodes(ctx)
}

// purgeWorkVolume purges the row's work volume, unless it is one that is kept.
func (s *Service) purgeWorkVolume(ctx context.Context, row store.Workspace) error {
	if !onLease(row) {
		if kept, err := s.q.IsWorkVolumeKept(ctx, row.ID); err != nil || kept {
			return err
		}
	}
	_, _, err := s.Leases.PurgeWorkVolume(ctx, workKey(row.ID))
	return err
}

// sweepKeptVolumes purges the work volumes that were left behind a week ago.
func (s *Service) sweepKeptVolumes(ctx context.Context) {
	err := s.q.ForgetWorkVolumesInUse(ctx)
	var due []int64
	if err == nil {
		due, err = s.q.ListWorkVolumesToPurge(ctx, s.now().UTC().Add(-endedDirectoriesFor))
	}
	if err != nil {
		s.log().Warn("could not read the work volumes that were left behind", "error", err)
		return
	}
	for _, id := range due {
		_, _, err := s.Leases.PurgeWorkVolume(ctx, workKey(id))
		if err == nil {
			err = s.q.ForgetWorkVolume(ctx, id)
		}
		if err != nil {
			s.log().Warn("could not purge a work volume that was left behind; the next pass tries again", "volume", workKey(id), "error", err)
			continue
		}
		s.log().Info("purged a work volume that a recreate left behind a week ago", "volume", workKey(id))
	}
}
