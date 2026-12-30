package signin_test

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/egress"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/signin"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

type fakeDesk struct {
	existing map[string]string
	opened   []struct{ project, title, desc string }
	resolved []struct{ id, reason string }
}

func (d *fakeDesk) OpenIssue(_ context.Context, project, title, desc string) (string, error) {
	d.opened = append(d.opened, struct{ project, title, desc string }{project, title, desc})
	id := "qits-900" + string(rune('0'+len(d.opened)))
	if d.existing == nil {
		d.existing = map[string]string{}
	}
	d.existing[title] = id
	return id, nil
}
func (d *fakeDesk) FindOpenIssue(_ context.Context, title string) (string, error) {
	return d.existing[title], nil
}
func (d *fakeDesk) ResolveIssue(_ context.Context, id, reason string) error {
	d.resolved = append(d.resolved, struct{ id, reason string }{id, reason})
	return nil
}

func TestLoginIssuesLifecycleAndDeduplication(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)

	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	eg := &fakeEgress{
		claudeStatus: egress.ClaudeStatus{Held: true, Usable: false},
		agyStatus:    egress.AgyStatus{Held: true, Usable: false},
	}
	desk := &fakeDesk{
		// Pre-existing open issue for agy (e.g. filed by qits-system-goservice during Phase 2 coexistence).
		existing: map[string]string{
			"qits-egress: agy login unavailable": "qits-7777",
		},
	}
	cfg := signin.LoginIssuesConfig{
		Enabled:       true,
		ProjectSlug:   "qits",
		Confirm:       10 * time.Minute,
		ExpiryWarning: 72 * time.Hour,
	}

	li1 := signin.NewLoginIssues(q, cfg, desk, eg, nil)
	if err := li1.Sweep(ctx, now); err != nil {
		t.Fatal(err)
	}
	if len(desk.opened) != 0 {
		t.Fatalf("opened before confirm window: %+v", desk.opened)
	}

	// Simulate service restart: new LoginIssues reads sightings from PostgreSQL.
	li2 := signin.NewLoginIssues(q, cfg, desk, eg, nil)
	if err := li2.Sweep(ctx, now.Add(11*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Claude should open a new issue; agy should deduplicate to qits-7777 without opening a second issue.
	if len(desk.opened) != 1 {
		t.Fatalf("expected 1 opened issue, got %+v", desk.opened)
	}
	if !strings.Contains(desk.opened[0].desc, "[Agent configuration](/agent-configuration)") ||
		!strings.Contains(desk.opened[0].desc, "`qits workspaces sign-in --harness claude --renew`") ||
		utf8.RuneCountInString(desk.opened[0].desc) > 280 {
		t.Fatalf("unexpected issue description (%d runes): %s", utf8.RuneCountInString(desk.opened[0].desc), desk.opened[0].desc)
	}
	openRows, err := q.ListOpenLoginIssues(ctx)
	if err != nil || len(openRows) != 2 {
		t.Fatalf("expected 2 persisted open login_issues, got %d %v", len(openRows), err)
	}

	// Both become healthy -> both resolved.
	expFar := now.Add(10 * 24 * time.Hour)
	eg.claudeStatus = egress.ClaudeStatus{Held: true, Usable: true, RefreshExpiresAt: &expFar}
	eg.agyStatus = egress.AgyStatus{Held: true, Usable: true}
	if err := li2.Sweep(ctx, now.Add(12*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(desk.resolved) != 2 {
		t.Fatalf("expected 2 resolved issues, got %+v", desk.resolved)
	}

	// Claude refreshExpiresAt within 72h -> warning issue opened after confirm.
	expSoon := now.Add(48 * time.Hour)
	eg.claudeStatus.RefreshExpiresAt = &expSoon
	if err := li2.Sweep(ctx, now.Add(20*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := li2.Sweep(ctx, now.Add(31*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(desk.opened) != 2 || !strings.HasPrefix(desk.opened[1].title, "Shared claude login expires on ") {
		t.Fatalf("expected expiry warning issue, got %+v", desk.opened)
	}
	if !strings.Contains(desk.opened[1].desc, "[Agent configuration](/agent-configuration)") ||
		!strings.Contains(desk.opened[1].desc, "`qits workspaces sign-in --harness claude --renew`") ||
		utf8.RuneCountInString(desk.opened[1].desc) > 280 {
		t.Fatalf("unexpected expiry issue description (%d runes): %s", utf8.RuneCountInString(desk.opened[1].desc), desk.opened[1].desc)
	}

	// Very long refresh error reason must still keep the Markdown link and CLI command within 280 runes.
	longErr := strings.Repeat("upstream token refresh rejected with detailed diagnostics ", 10)
	eg.agyStatus = egress.AgyStatus{Held: true, Usable: false, LastRefreshError: &longErr}
	delete(desk.existing, "qits-egress: agy login unavailable")
	if err := li2.Sweep(ctx, now.Add(40*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := li2.Sweep(ctx, now.Add(51*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(desk.opened) != 3 {
		t.Fatalf("expected agy refresh error issue, got %+v", desk.opened)
	}
	if !strings.Contains(desk.opened[2].desc, "[Agent configuration](/agent-configuration)") ||
		!strings.Contains(desk.opened[2].desc, "`qits workspaces sign-in --harness agy --renew`") ||
		utf8.RuneCountInString(desk.opened[2].desc) > 280 {
		t.Fatalf("unexpected long-reason issue description (%d runes): %s", utf8.RuneCountInString(desk.opened[2].desc), desk.opened[2].desc)
	}
}
