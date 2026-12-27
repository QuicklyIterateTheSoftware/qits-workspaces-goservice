package agents

import (
	"context"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/redact"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// Refused pushes (qits-5113). The workspace's daemon pushes what an agent commits, and says once per
// head when the git host refuses it for good. The agent hears it as a turn, as it hears of its
// branch's delivery; branch_delivery_notice keeps that it did, so nothing that starts or connects
// again repeats it.

const (
	// maxRefusalText is the most characters of a daemon's reason that are said.
	maxRefusalText = 1200
	// shortCommit is as the git host lists the commits it refuses.
	shortCommit = 10
)

// PushRefusedText is what an agent is told of a refused push. reason is quoted, line by line.
func PushRefusedText(kind, repository, branch, sha, reason string) string {
	what := "fyi: your " + oneLine(branch) + " in " + oneLine(repository) + " at " + cut(oneLine(sha), shortCommit)
	if kind == daemonproto.PushDiverged {
		return what + " was not pushed: the branch at the git host has commits that yours lacks. Quoted from git:\n" +
			quoted(reason) + "\nFetch and merge origin/" + oneLine(branch) +
			", without rewriting a commit that is on the git host; the merge is then pushed by itself."
	}
	return what + " was not pushed: the git host refuses it. Quoted from the git host:\n" + quoted(reason) +
		"\nPut right what it names (for a commit message, reword only commits that are not on the git host yet);" +
		" it is then pushed again by itself."
}

// quoted is text as a quotation: a "> " before each line, and no control characters or tokens.
func quoted(text string) string {
	var b strings.Builder
	for _, line := range strings.Split(bounded(redact.Tokens(text), maxRefusalText), "\n") {
		line = strings.TrimRight(printable(line), " ")
		if line == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("> " + line)
	}
	if b.Len() == 0 {
		return "> (no reason given)"
	}
	return b.String()
}

func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

func oneLine(s string) string { return cut(trimSpace(printable(s)), 255) }

// onPushRefused tells the agent, once per commit, that its push was refused.
func (s *Service) onPushRefused(ctx context.Context, rowID int64, m daemonproto.AgentPushRefused) {
	repository, branch, sha := oneLine(daemonproto.V(m.Repository)), oneLine(daemonproto.V(m.Branch)), oneLine(daemonproto.V(m.SHA))
	id, err := uuid.Parse(daemonproto.V(m.AgentID))
	if err != nil || repository == "" || branch == "" || sha == "" {
		s.log().Debug("a daemon's refused push names no agent, repository, branch or commit; ignored", "workspace", rowID)
		return
	}
	a, found, err := s.getAgent(ctx, id)
	if err == nil {
		if !found {
			return
		}
		if !worksIn(a, rowID) {
			s.notItsAgent(rowID, a, "a refused push")
			return
		}
		key := "PUSH:" + id.String() + ":" + repository + ":" + branch + ":" + sha
		where := repository
		if project := cut(workids.Slug(printable(daemonproto.V(m.ProjectSlug))), 100); project != "" {
			// Only of another project, so that a daemon that begins to say the project repeats nothing.
			if own, err := s.ownProject(ctx, a); err != nil || own != project {
				key = "PUSH:" + id.String() + ":" + project + "/" + repository + ":" + branch + ":" + sha
				where += " of the project " + project
			}
		}
		text := PushRefusedText(daemonproto.V(m.Kind), where, branch, sha, daemonproto.V(m.Reason))
		err = s.deliverBranchNotice(ctx, id, key, m.Type(), text, func(a store.AgentWorktree) bool { return a.State != apigen.AgentStateRemoved.String() })
	}
	if err != nil {
		s.log().Warn("could not tell an agent that its push was refused", "agent", id, "repository", repository, "branch", branch,
			"commit", sha, "error", err)
	}
}
