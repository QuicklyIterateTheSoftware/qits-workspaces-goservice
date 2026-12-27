package transcripthost

import (
	"encoding/json"
	"strings"
	"testing"
)

const (
	agyChild      = "8837349f-21d0-4e3f-86ba-a5f3c16afba2"
	agyGrandchild = "99999999-21d0-4e3f-86ba-a5f3c16afba2"
)

// spawns are the two steps of a session that starts a subagent, as agy 1.6.4 writes them.
func spawns(child, role string) []string {
	return []string{
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T15:49:21Z","tool_calls":[{"name":"invoke_subagent","args":{"Prompt":"\"go\"","Role":"\"` + role + `\"","TypeName":"\"self\""}}]}`,
		`{"step_index":2,"type":"GENERIC","created_at":"2026-12-25T15:49:25Z","content":"Created the following subagent:\n{\n  \"conversationId\":  \"` + child + `\",\n  \"logAbsoluteUri\":  \"file:///x\"\n}"}`,
	}
}

func agyTaskLine(text string) string {
	return `{"step_index":0,"type":"SYSTEM_MESSAGE","created_at":"2026-12-25T15:49:25Z","content":"The following is a <SYSTEM_MESSAGE> not actually sent by the user.\n\n<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-25T15:49:25Z sender=p priority=MESSAGE_PRIORITY_HIGH content=` + text + `\n</SYSTEM_MESSAGE>"}`
}

// No meta file ships with an Antigravity subagent: its labels and its anchor come from the call
// that started it, also when that call is another subagent's.
func TestAnAntigravitySubagentIsListedAndAnchoredByItsCall(t *testing.T) {
	_, dir := archiveDir(t)
	writeSession(t, dir, agySession, append([]string{agyTranscript[0]}, spawns(agyChild, "Command Runner")...)...)
	writeSidechain(t, dir, agySession, agyChild, "", append([]string{agyTaskLine("run echo")}, spawns(agyGrandchild, "Helper")...)...)
	writeSidechain(t, dir, agySession, agyGrandchild, "", agyTaskLine("help"))

	subagents := sessionsOf(ArchiveOf(dir))[0].Subagents
	if len(subagents) != 2 || *subagents[0].AgentType != "self" || *subagents[0].Description != "Command Runner" ||
		subagents[0].MessageCount != 1 || *subagents[1].Description != "Helper" {
		t.Fatalf("%+v", subagents)
	}

	lines, err := transcriptOf(ArchiveOf(dir), agySession)
	if err != nil {
		t.Fatal(err)
	}
	anchors, seen := map[string]string{}, map[string]bool{}
	for _, l := range lines {
		var m marker
		if json.Unmarshal([]byte(l), &m) == nil && m.Type == AgentMetaType {
			if m.ToolUseID == nil || !seen[*m.ToolUseID] {
				t.Fatalf("%s names no call before it", l)
			}
			anchors[m.AgentID] = *m.ToolUseID
		}
		for _, e := range envelopes(t, []string{l}) {
			for _, b := range e.Message.Content {
				if id, ok := b["id"].(string); ok {
					if seen[id] {
						t.Errorf("the call id %s came twice", id)
					}
					seen[id] = true
				}
			}
		}
	}
	if anchors[agyChild] != "agy-step-1-0" || anchors[agyGrandchild] != "agy-"+agyChild+"-step-1-0" {
		t.Fatalf("%v", anchors)
	}
	if at := indexOfMarker(lines, agyChild); !strings.Contains(lines[at+1], `"text":"run echo"`) ||
		!strings.Contains(lines[at+1], `"isSidechain":true,"agentId":"`+agyChild+`"`) {
		t.Fatal(lines[at+1])
	}
}
