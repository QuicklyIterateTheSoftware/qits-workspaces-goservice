package daemonproto

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
)

func fixtures(t *testing.T, dir, ext string) map[string][]byte {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("testdata", dir, "*"+ext))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no fixtures in testdata/%s: %v", dir, err)
	}
	out := map[string][]byte{}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out[strings.TrimSuffix(filepath.Base(p), ext)] = b
	}
	return out
}

// Every frame the Java codec encodes decodes here and encodes back to the same bytes.
func TestEveryJavaFrameRoundTrips(t *testing.T) {
	frames := fixtures(t, "encode", ".json")
	if len(frames) != 32 {
		t.Errorf("%d encode fixtures, want 32", len(frames))
	}
	types := map[string]bool{}
	for name, frame := range frames {
		t.Run(name, func(t *testing.T) {
			m, err := Decode(frame)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			types[m.Type()] = true
			again, err := Encode(m)
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			if !bytes.Equal(again, frame) {
				t.Errorf("re-encoded\n got %s\nwant %s", again, frame)
			}
		})
	}
	// Every type but workspaceChanged, which TestWorkspaceChanged covers, has a fixture.
	for _, typ := range []string{TypeHello, TypeHeartbeat, TypeClientLog, TypeCommandChunk,
		TypeCommandExit, TypeWorkspaceInfo, TypeProvisioned, TypeProvisionFailed, TypeConfigView,
		TypeGitStatus, TypeAgentActivity, TypeAgentBranch, TypeAgentHarnessExit,
		TypeTranscriptChunk, TypeAck, TypeRunCommand, TypeDescribe, TypeDescribeConfig,
		TypePullBranch, TypeOpenStream, TypeTranscriptResync} {
		if !types[typ] {
			t.Errorf("no fixture of type %s", typ)
		}
	}
}

// Each input decodes to what the Java codec decodes it to, or fails where it fails.
func TestDecodeAsJava(t *testing.T) {
	inputs := fixtures(t, "decode", ".json")
	wants := fixtures(t, "decode", ".want")
	if len(inputs) != len(wants) || len(inputs) < 30 {
		t.Fatalf("%d inputs, %d wants", len(inputs), len(wants))
	}
	for name, input := range inputs {
		t.Run(name, func(t *testing.T) {
			want := string(wants[name])
			m, err := Decode(input)
			if want == "error" {
				if err == nil {
					t.Fatalf("decoded %#v, want an error", m)
				}
				return
			}
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			got, err := Encode(m)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Errorf("\n got %s\nwant %s", got, want)
			}
		})
	}
}

// The values a Go caller builds encode as the fixtures say.
func TestBuiltFramesMatchJava(t *testing.T) {
	frames := fixtures(t, "encode", ".json")
	at := time.UnixMilli(1765100000999)
	code := 137
	awaiting, background := false, true
	cases := map[string]Message{
		"ack":       Ack{},
		"heartbeat": Heartbeat{WorkspaceID: S("ws-1")},
		"openStream": OpenStream{Nonce: S("n0nce_-AZaz09"),
			Path: S("/workspaces/daemon/stream/n0nce_-AZaz09")},
		"describe":         Describe{CorrelationID: S("d-1")},
		"describeConfig":   DescribeConfig{CorrelationID: S("cfg-1")},
		"pullBranch":       PullBranch{CorrelationID: S("p-1"), Branch: S("main")},
		"transcriptResync": TranscriptResync{SessionID: S("sess-1"), File: S("main"), Size: 4096},
		"runCommand-empty": RunCommand{CorrelationID: S("c-2")},
		"agentHarnessExit": AgentHarnessExit{AgentID: S("0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"),
			CommandID: S("cmd-1"), AgentType: S("CLAUDE"), Status: S("SUCCEEDED"), ExitCode: new(int),
			StoppedBy: S(StoppedBySelf), At: &at, RemoteSession: S("session_01abc"),
			RemoteArchive: S("ARCHIVED")},
		"agentActivity-full": AgentActivity{CommandID: S("cmd-1"), SessionID: S("sess-1"),
			State: S(apigen.AgentActivityStateEnded.String()), HookEvent: S(EventOomKilled), Source: S("daemon"),
			TranscriptPath: S("/claude-home/projects/x/sess-1.jsonl"), At: 1765100000123,
			ExitCode: &code, Message: S("killed by the OOM killer"), AwaitingInput: &awaiting,
			AgentID: S("0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"), BackgroundWork: &background},
	}
	for name, m := range cases {
		got, err := Encode(m)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !bytes.Equal(got, frames[name]) {
			t.Errorf("%s:\n got %s\nwant %s", name, got, frames[name])
		}
	}
}

func TestWorkspaceChanged(t *testing.T) {
	m := WorkspaceChanged{WorkspaceID: S("ws-1"), Topic: S("COMMANDS")}
	b, err := Encode(m)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"type":"workspaceChanged","workspaceId":"ws-1","topic":"COMMANDS"}` {
		t.Errorf("%s", b)
	}
	back, err := Decode(b)
	if err != nil || V(back.(WorkspaceChanged).Topic) != "COMMANDS" {
		t.Fatalf("%v %v", back, err)
	}
}

// The same bytes as qits-workspace-godaemon's internal/workspacemode TestTheRefusalsFrame.
func TestAgentPushRefused(t *testing.T) {
	const frame = `{"type":"agentPushRefused","agentId":"a-1","repository":"qits-ci-service","branch":"ticket/qits-1","sha":"cafebabe","kind":"REFUSED","reason":"line one\nline \"two\""}`
	m, err := Decode([]byte(frame))
	if err != nil {
		t.Fatal(err)
	}
	r, ok := m.(AgentPushRefused)
	if !ok || V(r.AgentID) != "a-1" || V(r.Repository) != "qits-ci-service" || V(r.Branch) != "ticket/qits-1" ||
		V(r.SHA) != "cafebabe" || V(r.Kind) != PushRefused || V(r.Reason) != "line one\nline \"two\"" {
		t.Fatalf("%+v", m)
	}
	if b, err := Encode(m); err != nil || string(b) != frame {
		t.Fatalf("%s %v", b, err)
	}
}

// The project of a push is newer than the Java protocol (qits-5430): it is written last and only when it is
// there, so the frames of an older daemon keep their bytes.
func TestThePushFramesProject(t *testing.T) {
	for _, frame := range []string{
		`{"type":"agentBranchPushed","agentId":"a-1","repository":"nodes-nodes","branch":"ticket/nodes-34","sha":"cafebabe","projectSlug":"nodes"}`,
		`{"type":"agentPushRefused","agentId":"a-1","repository":"nodes-nodes","branch":"ticket/nodes-34","sha":"cafebabe","kind":"REFUSED","reason":"no","projectSlug":"nodes"}`,
	} {
		for project, in := range map[string]string{"nodes": frame, "": strings.Replace(frame, `"projectSlug":"nodes"`, `"projectSlug":null`, 1)} {
			m, err := Decode([]byte(in))
			if err != nil {
				t.Fatal(err)
			}
			var got *string
			switch m := m.(type) {
			case AgentBranchPushed:
				got = m.ProjectSlug
			case AgentPushRefused:
				got = m.ProjectSlug
			}
			if V(got) != project || (project == "") != (got == nil) {
				t.Errorf("%s: the project %v", in, got)
			}
			want := frame
			if project == "" {
				want = strings.Replace(frame, `,"projectSlug":"nodes"`, "", 1)
			}
			if b, err := Encode(m); err != nil || string(b) != want {
				t.Errorf("encoded %s %v", b, err)
			}
		}
	}
}

// Since when a dialog is open is newer than the Java protocol (qits-5596): it is written last and only when
// it is there, so the frames of an older daemon keep their bytes.
func TestTheActivityFramesDialog(t *testing.T) {
	const old = `{"type":"agentActivity","commandId":"c-1","sessionId":"s-1","state":"BUSY","hookEvent":"UserPromptSubmit","source":null,"transcriptPath":null,"at":1765100000123,"agentId":"a-1","backgroundWork":true}`
	since := int64(1765100000456)
	for in, want := range map[string]*int64{old: nil, strings.Replace(old, `true}`, `true,"dialogSince":1765100000456}`, 1): &since} {
		m, err := Decode([]byte(in))
		if err != nil {
			t.Fatal(err)
		}
		if got := m.(AgentActivity).DialogSince; (got == nil) != (want == nil) || (got != nil && *got != *want) {
			t.Errorf("%s: %v", in, got)
		}
		if b, err := Encode(m); err != nil || string(b) != in {
			t.Errorf("encoded %s %v", b, err)
		}
	}
}

// So is a stop at a usage limit (qits-5718).
func TestTheActivityFramesUsageLimit(t *testing.T) {
	const old = `{"type":"agentActivity","commandId":"c-1","sessionId":"s-1","state":"IDLE","hookEvent":"StopFailure","source":null,"transcriptPath":null,"at":1765100000123,"agentId":"a-1"`
	reset, window := int64(1765200000000), "WEEKLY"
	for more, want := range map[string]*UsageLimit{
		``:                                      nil,
		`,"usageLimit":{"since":1765100000123}`: {Since: 1765100000123},
		`,"usageLimit":{"since":1765100000123,"resetsAt":1765200000000,"window":"WEEKLY"},"stoppedOnError":true`: {Since: 1765100000123, ResetsAt: &reset, Window: &window},
	} {
		m, err := Decode([]byte(old + more + "}"))
		if err != nil {
			t.Fatal(err)
		}
		if got := m.(AgentActivity).UsageLimit; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v", more, got)
		}
		if b, err := Encode(m); err != nil || string(b) != old+more+"}" {
			t.Errorf("encoded %s %v", b, err)
		}
	}
	for _, odd := range []string{`"soon"`, `{}`, `{"since":"x"}`, `[1]`} {
		if m, err := Decode([]byte(old + `,"usageLimit":` + odd + "}")); err != nil || m.(AgentActivity).UsageLimit != nil {
			t.Errorf("%s: %+v %v", odd, m, err)
		}
	}
}

func jsonNumber(s string) json.Number { return json.Number(s) }

// What the Java constructors refuse cannot be encoded either.
func TestEncodeRefusesWhatJavaCannotBuild(t *testing.T) {
	for name, m := range map[string]Message{
		"bad stream":       CommandChunk{Stream: "stdout"},
		"bad target":       OpenStream{Target: "EDITOR"},
		"bad chunk file":   TranscriptChunk{SessionID: S("s"), File: S("../x")},
		"bad chunk sess":   TranscriptChunk{SessionID: S("a..b"), File: S("main")},
		"no chunk session": TranscriptChunk{File: S("main")},
		"negative offset":  TranscriptChunk{SessionID: S("s"), File: S("main"), Offset: -1},
		"negative size":    TranscriptResync{SessionID: S("s"), File: S("main"), Size: -1},
		"bad resync file":  TranscriptResync{SessionID: S("s"), File: S("subagents/x")},
	} {
		if b, err := Encode(m); err == nil {
			t.Errorf("%s: encoded %s", name, b)
		}
	}
}

func TestDecodeRefusesWhatIsNoFrame(t *testing.T) {
	for _, in := range []string{``, `null`, `[]`, `"hello"`, `{`, `{"type":7}`} {
		if m, err := Decode([]byte(in)); err == nil && in != `{"type":7}` {
			t.Errorf("%q decoded %#v", in, m)
		}
	}
	// A number type is its text, as toString makes it: not a known type.
	if _, err := Decode([]byte(`{"type":7}`)); err == nil {
		t.Error("type 7 decoded")
	}
}

func TestStringEscapesAreJacksons(t *testing.T) {
	got := string(appendString(nil, "a\"\\/\b\f\n\r\t\x00\x1f\x7f<>&\u2028é\xff"))
	want := "\"a\\\"\\\\/\\b\\f\\n\\r\\t\\u0000\\u001F\x7f<>&\u2028é\uFFFD\""
	if got != want {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
}

func TestNumbersReadAsJava(t *testing.T) {
	for in, want := range map[string]int{"5": 5, "4294967301": 5, "13.9": 13, "-2.5": -2,
		"1e3": 1000, "1e20": 2147483647, "-1e20": -2147483648} {
		if got := intOf(jsonNumber(in)); got != want {
			t.Errorf("intOf(%s) = %d, want %d", in, got, want)
		}
	}
	for in, want := range map[string]int64{"9007199254740993": 9007199254740993, "2.9": 2,
		"1e30": 9223372036854775807, "-1e30": -9223372036854775808} {
		if got := longOf(jsonNumber(in)); got != want {
			t.Errorf("longOf(%s) = %d, want %d", in, got, want)
		}
	}
}

func TestJavaBlank(t *testing.T) {
	for s, want := range map[string]bool{"": true, " \t\n": true, "\u2003": true, "\u00a0": false, "x": false} {
		if isBlank(s) != want {
			t.Errorf("isBlank(%q) != %v", s, want)
		}
	}
}

// The daemon's internal/workspacemode has the same lines.
func TestTheFrameThatTellsAUsageLimit(t *testing.T) {
	for _, line := range []string{`{"type":"agentUsageLimit","commandId":"c-1","usageLimit":{"since":1765100000123}}`,
		`{"type":"agentUsageLimit","commandId":"c-1","usageLimit":{"since":1765100000123,"resetsAt":1765200000000,"window":"WEEKLY"}}`} {
		m, err := Decode([]byte(line))
		if err != nil {
			t.Fatal(err)
		}
		if raw, err := Encode(m); err != nil || string(raw) != line {
			t.Errorf("%s %v", raw, err)
		}
	}
	if m, err := Decode([]byte(`{"type":"agentUsageLimit","commandId":"c-1"}`)); err == nil {
		t.Errorf("%+v", m)
	}
}
