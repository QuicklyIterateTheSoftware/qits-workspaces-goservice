package eventkeep

import (
	"testing"

	"qits.wohlben.eu/qits-eventstream-golib/eventrule"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproxy"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// Every event of this service, and who acts on it (qits-5566). "The web app" reads the page that shows it
// again; every one can also be waited for with `qits wait --event`.
func TestWhatMayGoOnQitsEvents(t *testing.T) {
	const apigen = "../apigen"
	waitStates := eventrule.ValuesOf(t, apigen, "AgentWaitState")
	eventrule.Check(t, keeps, map[string]eventrule.Event{
		waits.NameAgentWaitClosed: {Kind: eventrule.Outcome, ActedOnBy: "qits-projects, which tells the desk of a BROKEN one; the web app", States: waitStates},
		waits.NameDeskWaitClosed:  {Kind: eventrule.Request, ActedOnBy: "qits-projects, which gives the desk its turn", States: waitStates},

		lifecycle.EventWorkspaceStarted: {Kind: eventrule.Outcome, ActedOnBy: "the web app: terminal, chat and sign-in of the workspace can be used",
			Although: map[string]string{"Started": "the start came out well: the workspace runs"}},
		lifecycle.EventWorkspaceFailed:  {Kind: eventrule.Outcome, ActedOnBy: "the web app, which shows why to the person who can start it again"},
		lifecycle.EventWorkspaceRemoved: {Kind: eventrule.Outcome, ActedOnBy: "the web app"},

		agents.EventActivityChanged: {Kind: eventrule.Outcome,
			ActedOnBy: "qits-projects, which gives an agent without a work item its next message when its turn ended; waits for the end of a turn; the web app",
			States:    eventrule.ValuesOf(t, apigen, "AgentActivityState"),
			Although: map[string]string{
				"IDLE":    "the agent's turn ended: it can be given the next message",
				"WAITING": "the agent's turn ended with a question: somebody has to answer",
				"BUSY":    "never sent: the state is one of the API alone (agents.announceActivity)",
			}},
		agents.EventAttentionChanged: {Kind: eventrule.Request, ActedOnBy: "a person, whom the web app shows that the agent needs one"},
		agents.EventHarnessExited:    {Kind: eventrule.Outcome, ActedOnBy: "the web app, which leaves the terminal and the chat"},
		agents.EventNudged:           {Kind: eventrule.Outcome, ActedOnBy: "the web app alone, which counts the nudges of an idle agent"},
		agents.EventObsolete:         {Kind: eventrule.Outcome, ActedOnBy: "qits-projects, which has room for another agent; the web app"},
		agents.EventPlaced:           {Kind: eventrule.Outcome, ActedOnBy: "the web app, which goes to the agent's workspace"},
		agents.EventRemoved:          {Kind: eventrule.Outcome, ActedOnBy: "qits-projects, which gives its work items back and has room for another agent; the web app"},
		agents.EventRequeued:         {Kind: eventrule.Outcome, ActedOnBy: "the web app: the agent lost its workspace"},
		agents.EventStarted: {Kind: eventrule.Outcome, ActedOnBy: "the web app, which opens the agent's terminal and chat",
			Although: map[string]string{"Started": "the start came out well: the agent can be talked to"}},
		agents.EventStartRefused: {Kind: eventrule.Outcome, ActedOnBy: "a person, whom the web app shows what the agent lacks, such as a sign-in"},
		agents.EventWorkerMemoryRequested: {Kind: eventrule.Request,
			ActedOnBy: "qits-projects, which wakes the delivery desk to grant or deny the worker's memory request",
			Although:  map[string]string{"Memory": "not a memory measurement: a worker's request for a temporary memory grant on a work item"}},
		agents.NameThreadUnattended: {Kind: eventrule.Request, ActedOnBy: "qits-release, as no agent could be told of the thread"},

		daemonproxy.EventAgentImagePitched: {Kind: eventrule.Outcome,
			ActedOnBy: "the web app and @qits/angular in-place pitch viewer, which fetch and display the new pitch version"},
	})
}
