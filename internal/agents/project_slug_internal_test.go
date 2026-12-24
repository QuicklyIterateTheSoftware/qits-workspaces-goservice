package agents

import "testing"

// An agent's event names its project by the slug, in projectId as before and in projectSlug; a slug
// that is not known is left out (qits-4935).
func TestAnAgentsEventNamesItsProjectsSlug(t *testing.T) {
	const project, away = "8273c743-e0bb-4d93-90d4-391aa10d9151", "33333333-3333-7333-8333-333333333333"
	twin := twinValues{slug: func(id string) string {
		if id == project {
			return "qits"
		}
		return id
	}}
	for id, want := range map[string][2]string{project: {"qits", "qits"}, away: {away, ""}} {
		activity, attention := ActivityChanged{ProjectID: &id}, AttentionChanged{ProjectID: &id}
		activity.twin(twin)
		attention.twin(twin)
		if got := [2]string{*activity.ProjectID, activity.ProjectSlug}; got != want {
			t.Errorf("activity %v", got)
		}
		if got := [2]string{*attention.ProjectID, attention.ProjectSlug}; got != want {
			t.Errorf("attention %v", got)
		}
	}
}
