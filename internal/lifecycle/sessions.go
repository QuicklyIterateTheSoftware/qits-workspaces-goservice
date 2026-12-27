package lifecycle

import (
	"context"
	"errors"
	"regexp"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// PlatformProject is the slug of the platform's own project.
const PlatformProject = "qits"

// Which session volume a container mounts (qits-5404). Its name still carries a project's UUID, that of
// PlatformProject for all who share it, as no conversation there should move.

// SharesSessions tells whether a workspace of another project mounts the session volume of PlatformProject.
//
// Claude Code keeps its memory in a folder named after the base clone. Only in a filled workspace does that
// path name the project (/workspace/base/<slug>); in any other it is the same for all, so sharing would mix
// their memories. A project's own agents start in the base clone, where the daemon copies the memory of the
// path before the filling into the project's: on the shared volume that is the memory of PlatformProject.
// Those two keep the volume of their project.
func SharesSessions(row store.Workspace, project string, filled bool) bool {
	return filled && !row.ProjectAgents && project != "" && project != PlatformProject
}

var notInFolder = regexp.MustCompile(`[^A-Za-z0-9]`)

// ClaudeFolder is Claude Code's folder for the base clone of the project in a filled workspace.
func ClaudeFolder(project string) string {
	return notInFolder.ReplaceAllString("/workspace/base/"+project, "-")
}

// sessionsProject is the UUID in the name of the row's session volume.
func (s *Service) sessionsProject(ctx context.Context, row store.Workspace, repo RepositoryWithProject, filled bool) (string, error) {
	id := repo.ProjectID
	if SharesSessions(row, repo.ProjectSlug, filled) && s.ProjectID != nil {
		platform, found, err := s.ProjectID(ctx, PlatformProject)
		if err != nil {
			return "", err
		}
		if found { // else this platform has no such project
			id = platform
		}
	}
	p := parseUUID(id)
	if p == nil {
		return "", errors.New("the project of the session volume has no UUID")
	}
	return p.String(), nil
}
