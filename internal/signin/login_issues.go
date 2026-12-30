package signin

import (
	"context"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/egress"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const (
	subjectClaude         = "egress:claude"
	subjectAgy            = "egress:agy"
	issueDescriptionLimit = 280
)

// IssueDesk abstracts qits-projects issue creation, deduplication, and resolution.
type IssueDesk interface {
	OpenIssue(ctx context.Context, projectSlug, title, description string) (string, error)
	FindOpenIssue(ctx context.Context, title string) (string, error)
	ResolveIssue(ctx context.Context, qualifiedID, reason string) error
}

// LoginIssuesConfig configures egress login issue monitoring.
type LoginIssuesConfig struct {
	Enabled       bool
	ProjectSlug   string
	Confirm       time.Duration
	ExpiryWarning time.Duration
}

// LoginIssues monitors qits-egress Claude and Antigravity credentials, filing and
// resolving qits-projects ISSUEs once an outage persists past Confirm.
// Sightings and open issues are persisted in PostgreSQL, and FindOpenIssue deduplicates
// against issues already opened (including by qits-system-goservice during Phase 2 coexistence).
type LoginIssues struct {
	q      *store.Queries
	cfg    LoginIssuesConfig
	desk   IssueDesk
	egress EgressClient
	log    *slog.Logger
}

func NewLoginIssues(q *store.Queries, cfg LoginIssuesConfig, desk IssueDesk, egressClient EgressClient, log *slog.Logger) *LoginIssues {
	if log == nil {
		log = slog.Default()
	}
	return &LoginIssues{
		q:      q,
		cfg:    cfg,
		desk:   desk,
		egress: egressClient,
		log:    log,
	}
}

// Sweep checks qits-egress Claude and Antigravity status and opens/resolves issues.
func (li *LoginIssues) Sweep(ctx context.Context, now time.Time) error {
	if li == nil || !li.cfg.Enabled || li.desk == nil || li.egress == nil || li.q == nil {
		return nil
	}

	openIssues, err := li.q.ListOpenLoginIssues(ctx)
	if err != nil {
		return err
	}
	openByKey := map[string]store.LoginIssue{}
	for _, iss := range openIssues {
		openByKey[iss.Subject+"\x00"+iss.Harness] = iss
	}

	sightings, err := li.q.ListLoginIssueSightings(ctx)
	if err != nil {
		return err
	}
	sightingByKey := map[string]store.LoginIssueSighting{}
	for _, s := range sightings {
		sightingByKey[s.Subject+"\x00"+s.Harness] = s
	}

	if st, err := li.egress.ClaudeCredential(ctx); err == nil {
		if title, reason, needed := li.claudeNeedsSignIn(st, now); needed {
			detail := issueText("claude", reason)
			li.observeUnhealthy(ctx, now, subjectClaude, "claude", title, detail, openByKey, sightingByKey)
		} else {
			li.observeHealthy(ctx, now, subjectClaude, "claude", "shared egress claude credential is healthy again", openByKey)
		}
	}

	if st, err := li.egress.AgyCredential(ctx); err == nil && st.Held {
		if title, reason, needed := li.agyNeedsSignIn(st); needed {
			detail := issueText("agy", reason)
			li.observeUnhealthy(ctx, now, subjectAgy, "agy", title, detail, openByKey, sightingByKey)
		} else {
			li.observeHealthy(ctx, now, subjectAgy, "agy", "shared egress agy credential is healthy again", openByKey)
		}
	}

	return nil
}

func (li *LoginIssues) claudeNeedsSignIn(st egress.ClaudeStatus, now time.Time) (title, reason string, needed bool) {
	const failed = "qits-egress: claude login unavailable"
	if st.LastRefreshError != nil && strings.TrimSpace(*st.LastRefreshError) != "" {
		return failed, "The shared claude login's refresh failed: " + *st.LastRefreshError, true
	}
	if !st.Held || !st.Usable {
		return failed, "The shared claude login in qits-egress is missing or unusable.", true
	}
	warning := li.cfg.ExpiryWarning
	if warning <= 0 || st.RefreshExpiresAt == nil || st.RefreshExpiresAt.Sub(now) > warning {
		return "", "", false
	}
	at := st.RefreshExpiresAt.UTC()
	return "Shared claude login expires on " + at.Format(time.DateOnly),
		"The shared claude login in qits-egress expires on " + at.Format(time.DateTime) + " UTC. Agents stop then.", true
}

func (li *LoginIssues) agyNeedsSignIn(st egress.AgyStatus) (title, reason string, needed bool) {
	const failed = "qits-egress: agy login unavailable"
	if st.LastRefreshError != nil && strings.TrimSpace(*st.LastRefreshError) != "" {
		return failed, "The shared agy login's refresh failed: " + *st.LastRefreshError, true
	}
	if !st.Usable {
		return failed, "The shared agy login in qits-egress is unusable.", true
	}
	return "", "", false
}

func issueText(harness, reason string) string {
	prefix := "Open [Agent configuration](/agent-configuration) or run `qits workspaces sign-in --harness " + harness + " --renew`. "
	return prefix + cut(strings.Join(strings.Fields(reason), " "), issueDescriptionLimit-utf8.RuneCountInString(prefix))
}

func cut(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit-1]) + "…"
}

func (li *LoginIssues) observeUnhealthy(ctx context.Context, now time.Time, subject, harness, title, detail string,
	openByKey map[string]store.LoginIssue, sightingByKey map[string]store.LoginIssueSighting) {
	key := subject + "\x00" + harness
	if _, alreadyOpen := openByKey[key]; alreadyOpen {
		return
	}

	existing, hasSighting := sightingByKey[key]
	if !hasSighting {
		if err := li.q.UpsertLoginIssueSighting(ctx, store.UpsertLoginIssueSightingParams{
			Subject:        subject,
			Harness:        harness,
			FirstReadingAt: now,
			FirstPassAt:    now,
		}); err != nil {
			li.log.Warn("failed to persist login_issue_sighting", "subject", subject, "harness", harness, "error", err)
			return
		}
		existing = store.LoginIssueSighting{
			Subject:        subject,
			Harness:        harness,
			FirstReadingAt: now,
			FirstPassAt:    now,
		}
		sightingByKey[key] = existing
	}

	if now.Sub(existing.FirstPassAt) < li.cfg.Confirm {
		return
	}

	// Deduplicate against open issues (including ones filed by qits-system-goservice during Phase 2 coexistence).
	qualifiedID, err := li.desk.FindOpenIssue(ctx, title)
	if err != nil {
		li.log.Warn("failed to check for existing open login issue", "subject", subject, "harness", harness, "error", err)
		return
	}
	if qualifiedID == "" {
		slug := li.cfg.ProjectSlug
		if strings.TrimSpace(slug) == "" {
			slug = "qits"
		}
		qualifiedID, err = li.desk.OpenIssue(ctx, slug, title, cut(detail, issueDescriptionLimit))
		if err != nil {
			li.log.Warn("failed to open login issue", "subject", subject, "harness", harness, "error", err)
			return
		}
	}

	if err := li.q.UpsertLoginIssue(ctx, store.UpsertLoginIssueParams{
		Subject:     subject,
		Harness:     harness,
		QualifiedID: qualifiedID,
		Title:       title,
		OpenedAt:    now,
	}); err != nil {
		li.log.Warn("failed to persist login_issue", "subject", subject, "harness", harness, "issue", qualifiedID, "error", err)
		return
	}
	openByKey[key] = store.LoginIssue{
		Subject:     subject,
		Harness:     harness,
		QualifiedID: qualifiedID,
		Title:       title,
		OpenedAt:    now,
	}
}

func (li *LoginIssues) observeHealthy(ctx context.Context, now time.Time, subject, harness, reason string, openByKey map[string]store.LoginIssue) {
	_ = li.q.DeleteLoginIssueSighting(ctx, store.DeleteLoginIssueSightingParams{
		Subject: subject,
		Harness: harness,
	})
	key := subject + "\x00" + harness
	iss, ok := openByKey[key]
	if !ok {
		return
	}
	if err := li.desk.ResolveIssue(ctx, iss.QualifiedID, reason); err != nil {
		li.log.Warn("failed to resolve login issue", "subject", subject, "harness", harness, "issue", iss.QualifiedID, "error", err)
		return
	}
	if err := li.q.ResolveLoginIssue(ctx, store.ResolveLoginIssueParams{
		Subject:    subject,
		Harness:    harness,
		ResolvedAt: &now,
	}); err != nil {
		li.log.Warn("failed to mark login_issue resolved", "subject", subject, "harness", harness, "issue", iss.QualifiedID, "error", err)
		return
	}
	delete(openByKey, key)
}
