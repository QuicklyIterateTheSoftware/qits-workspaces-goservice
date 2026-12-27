package agents_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

// A worker is of no project, whether the tokens of dispatched agents name theirs or not.
func TestAWorkersTokenNamesNoProjectWhateverTheToggleSays(t *testing.T) {
	for name, on := range map[string]string{"off": "", "on": lifecycle.TokenWork} {
		t.Run(name, func(t *testing.T) {
			c := newClaims(t)
			c.turn(on)
			c.svc.Settings.Workers = true
			c.projects.set(func(f *fakeProjects) {
				f.repos = []lifecycle.Repository{{ID: repoID, Name: "qits-qits", MainBranch: "main"}}
			})
			w := c.newWorker("go")
			c.up(*c.row(w.ID).WorkspaceID)
			c.pass()
			if _, err := c.renewed(uuid.MustParse(w.ID)); err != nil {
				t.Fatal(err)
			}
			bodies := c.asked()
			if len(bodies) != 2 {
				t.Fatalf("minted and renewed with %q", bodies)
			}
			for _, body := range bodies {
				if strings.Contains(body, `"project"`) || !strings.Contains(body, `"contextKind":"workspace"`) || !strings.Contains(body, `"agent":"`+w.ID+`"`) {
					t.Errorf("asked with %s", body)
				}
			}
		})
	}
}
