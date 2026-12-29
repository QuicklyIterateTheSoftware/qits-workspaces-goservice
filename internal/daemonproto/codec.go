package daemonproto

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"
	"unicode/utf8"
)

// Encode writes m as the Java codec does: its fields in DaemonCodec's order, nulls written,
// optional fields only when present, strings escaped as Jackson escapes them.
func Encode(m Message) ([]byte, error) {
	w := &writer{}
	w.b = append(w.b, '{')
	w.str("type", S(m.Type()))
	switch m := m.(type) {
	case Hello:
		w.str("workspaceId", m.WorkspaceID)
		w.str("repoId", m.RepoID)
		w.str("branch", m.Branch)
		w.str("parent", m.Parent)
		w.num("capabilityVersion", int64(m.CapabilityVersion))
		w.str("daemonVersion", m.DaemonVersion)
		w.str("daemonBuildTime", m.DaemonBuildTime)
	case Heartbeat:
		w.str("workspaceId", m.WorkspaceID)
	case DaemonLog:
		w.str("level", m.Level)
		w.str("message", m.Message)
	case CommandChunk:
		if m.Stream != StreamStdout && m.Stream != StreamStderr {
			return nil, fmt.Errorf("daemonproto: command chunk stream %q", m.Stream)
		}
		w.str("correlationId", m.CorrelationID)
		w.str("stream", S(m.Stream))
		w.str("text", m.Text)
	case CommandExit:
		w.str("correlationId", m.CorrelationID)
		w.num("exitCode", int64(m.ExitCode))
	case WorkspaceInfo:
		w.str("workspaceId", m.WorkspaceID)
		w.str("repoId", m.RepoID)
		w.str("branch", m.Branch)
		w.str("parent", m.Parent)
		w.str("head", m.Head)
		w.boolean("dirty", m.Dirty)
	case Provisioned:
		w.str("workspaceId", m.WorkspaceID)
		w.str("head", m.Head)
	case ProvisionFailed:
		w.str("workspaceId", m.WorkspaceID)
		w.str("message", m.Message)
	case ConfigView:
		w.str("workspaceId", m.WorkspaceID)
		w.str("correlationId", m.CorrelationID)
		w.str("configJson", m.ConfigJSON)
		w.str("warning", m.Warning)
	case WorkspaceChanged:
		w.str("workspaceId", m.WorkspaceID)
		w.str("topic", m.Topic)
	case GitStatus:
		w.str("workspaceId", m.WorkspaceID)
		w.boolean("clean", m.Clean)
		w.str("head", m.Head)
	case AgentActivity:
		w.str("commandId", m.CommandID)
		w.str("sessionId", m.SessionID)
		w.str("state", m.State)
		w.str("hookEvent", m.HookEvent)
		w.str("source", m.Source)
		w.str("transcriptPath", m.TranscriptPath)
		w.num("at", m.At)
		if m.ExitCode != nil {
			w.num("exitCode", int64(*m.ExitCode))
		}
		if m.Message != nil {
			w.str("message", m.Message)
		}
		if m.AwaitingInput != nil {
			w.boolean("awaitingInput", *m.AwaitingInput)
		}
		if m.AgentID != nil {
			w.str("agentId", m.AgentID)
		}
		if m.BackgroundWork != nil {
			w.boolean("backgroundWork", *m.BackgroundWork)
		}
		if m.DialogSince != nil {
			w.num("dialogSince", *m.DialogSince)
		}
		if m.UsageLimit != nil {
			w.usageLimit(*m.UsageLimit)
		}
		if m.StoppedOnError != nil {
			w.boolean("stoppedOnError", *m.StoppedOnError)
		}
	case AgentBranchPushed:
		w.str("agentId", m.AgentID)
		w.str("repository", m.Repository)
		w.str("branch", m.Branch)
		w.str("sha", m.SHA)
		if m.ProjectSlug != nil {
			w.str("projectSlug", m.ProjectSlug)
		}
	case AgentPushRefused:
		w.str("agentId", m.AgentID)
		w.str("repository", m.Repository)
		w.str("branch", m.Branch)
		w.str("sha", m.SHA)
		w.str("kind", m.Kind)
		w.str("reason", m.Reason)
		if m.ProjectSlug != nil {
			w.str("projectSlug", m.ProjectSlug)
		}
	case AgentHarnessExit:
		w.str("agentId", m.AgentID)
		w.str("commandId", m.CommandID)
		w.str("agentType", m.AgentType)
		w.str("status", m.Status)
		w.optNum("exitCode", m.ExitCode)
		w.str("stoppedBy", m.StoppedBy)
		if m.At == nil {
			w.null("at")
		} else {
			w.num("at", m.At.UnixMilli())
		}
		if m.RemoteSession != nil {
			w.str("remoteSession", m.RemoteSession)
		}
		if m.RemoteArchive != nil {
			w.str("remoteArchive", m.RemoteArchive)
		}
	case TranscriptChunk:
		if err := transcriptAddress(m.SessionID, m.File); err != nil {
			return nil, err
		}
		if m.Offset < 0 {
			return nil, errors.New("daemonproto: transcript chunk offset is negative")
		}
		if m.AgentID != nil {
			w.str("agentId", m.AgentID)
		}
		w.str("commandId", m.CommandID)
		w.str("sessionId", m.SessionID)
		w.str("file", m.File)
		w.num("offset", m.Offset)
		w.str("data", &m.Data)
	case Ack:
	case RunCommand:
		w.str("correlationId", m.CorrelationID)
		w.key("argv")
		w.b = append(w.b, '[')
		for i, a := range m.Argv {
			if i > 0 {
				w.b = append(w.b, ',')
			}
			w.b = appendString(w.b, a)
		}
		w.b = append(w.b, ']')
		w.str("cwd", m.Cwd)
		w.key("env")
		w.b = append(w.b, '{')
		for i, e := range m.Env {
			if i > 0 {
				w.b = append(w.b, ',')
			}
			w.b = appendString(w.b, e.Name)
			w.b = append(w.b, ':')
			w.b = appendNullable(w.b, e.Value)
		}
		w.b = append(w.b, '}')
	case Describe:
		w.str("correlationId", m.CorrelationID)
	case DescribeConfig:
		w.str("correlationId", m.CorrelationID)
	case PullBranch:
		w.str("correlationId", m.CorrelationID)
		w.str("branch", m.Branch)
	case OpenStream:
		if m.Target != "" && m.Target != TargetAPI {
			return nil, fmt.Errorf("daemonproto: unknown stream target %q", m.Target)
		}
		w.str("nonce", m.Nonce)
		w.str("path", m.Path)
	case TranscriptResync:
		if err := transcriptAddress(m.SessionID, m.File); err != nil {
			return nil, err
		}
		if m.Size < 0 {
			return nil, errors.New("daemonproto: transcript resync size is negative")
		}
		w.str("sessionId", m.SessionID)
		w.str("file", m.File)
		w.num("size", m.Size)
	case AgentUsageLimit:
		w.str("commandId", m.CommandID)
		w.usageLimit(m.UsageLimit)
	default:
		return nil, fmt.Errorf("daemonproto: cannot encode %T", m)
	}
	w.b = append(w.b, '}')
	return w.b, nil
}

// Decode reads one frame as DaemonCodec.decode does.
func Decode(data []byte) (Message, error) {
	var f fields
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("daemonproto: not a JSON object: %w", err)
	}
	if f == nil {
		return nil, errors.New("daemonproto: not a JSON object")
	}
	typ := f.str("type")
	if typ == nil {
		return nil, errors.New("daemonproto: the frame has no 'type' field")
	}
	switch *typ {
	case TypeHello:
		return Hello{
			WorkspaceID: f.str("workspaceId"), RepoID: f.str("repoId"),
			Branch: f.str("branch"), Parent: f.str("parent"),
			CapabilityVersion: f.intVal("capabilityVersion"),
			DaemonVersion:     f.str("daemonVersion"), DaemonBuildTime: f.str("daemonBuildTime"),
		}, nil
	case TypeHeartbeat:
		return Heartbeat{WorkspaceID: f.str("workspaceId")}, nil
	case TypeClientLog:
		return DaemonLog{Level: f.str("level"), Message: f.str("message")}, nil
	case TypeCommandChunk:
		stream := f.str("stream")
		if stream == nil || (*stream != StreamStdout && *stream != StreamStderr) {
			return nil, fmt.Errorf("daemonproto: command chunk stream %v", stream)
		}
		return CommandChunk{CorrelationID: f.str("correlationId"), Stream: *stream, Text: f.str("text")}, nil
	case TypeCommandExit:
		return CommandExit{CorrelationID: f.str("correlationId"), ExitCode: f.intVal("exitCode")}, nil
	case TypeWorkspaceInfo:
		return WorkspaceInfo{
			WorkspaceID: f.str("workspaceId"), RepoID: f.str("repoId"),
			Branch: f.str("branch"), Parent: f.str("parent"), Head: f.str("head"),
			Dirty: f.boolVal("dirty"),
		}, nil
	case TypeProvisioned:
		return Provisioned{WorkspaceID: f.str("workspaceId"), Head: f.str("head")}, nil
	case TypeProvisionFailed:
		return ProvisionFailed{WorkspaceID: f.str("workspaceId"), Message: f.str("message")}, nil
	case TypeConfigView:
		return ConfigView{
			WorkspaceID: f.str("workspaceId"), CorrelationID: f.str("correlationId"),
			ConfigJSON: f.str("configJson"), Warning: f.str("warning"),
		}, nil
	case TypeWorkspaceChanged:
		return WorkspaceChanged{WorkspaceID: f.str("workspaceId"), Topic: f.str("topic")}, nil
	case TypeGitStatus:
		return GitStatus{WorkspaceID: f.str("workspaceId"), Clean: f.boolVal("clean"), Head: f.str("head")}, nil
	case TypeAgentActivity:
		return AgentActivity{
			CommandID: f.str("commandId"), SessionID: f.str("sessionId"), State: f.str("state"),
			HookEvent: f.str("hookEvent"), Source: f.str("source"),
			TranscriptPath: f.str("transcriptPath"), At: f.longVal("at"),
			ExitCode: f.intObj("exitCode"), Message: f.str("message"),
			AwaitingInput: f.boolObj("awaitingInput"), AgentID: f.str("agentId"),
			BackgroundWork: f.boolObj("backgroundWork"), DialogSince: f.longObj("dialogSince"),
			UsageLimit: f.usageLimit("usageLimit"), StoppedOnError: f.boolObj("stoppedOnError"),
		}, nil
	case TypeAgentBranch:
		return AgentBranchPushed{
			AgentID: f.str("agentId"), Repository: f.str("repository"),
			Branch: f.str("branch"), SHA: f.str("sha"), ProjectSlug: f.str("projectSlug"),
		}, nil
	case TypeAgentPushRefused:
		return AgentPushRefused{
			AgentID: f.str("agentId"), Repository: f.str("repository"),
			Branch: f.str("branch"), SHA: f.str("sha"),
			Kind: f.str("kind"), Reason: f.str("reason"), ProjectSlug: f.str("projectSlug"),
		}, nil
	case TypeAgentHarnessExit:
		m := AgentHarnessExit{
			AgentID: f.str("agentId"), CommandID: f.str("commandId"),
			AgentType: f.str("agentType"), Status: f.str("status"),
			ExitCode: f.intObj("exitCode"), StoppedBy: f.str("stoppedBy"),
			RemoteSession: f.str("remoteSession"), RemoteArchive: f.str("remoteArchive"),
		}
		if n, ok := f.number("at"); ok {
			t := time.UnixMilli(longOf(n))
			m.At = &t
		}
		return m, nil
	case TypeTranscriptChunk:
		offset, err := f.requiredLong("offset")
		if err != nil {
			return nil, err
		}
		m := TranscriptChunk{
			AgentID: f.str("agentId"), CommandID: f.str("commandId"),
			SessionID: f.str("sessionId"), File: f.str("file"), Offset: offset,
		}
		if err := transcriptAddress(m.SessionID, m.File); err != nil {
			return nil, err
		}
		if offset < 0 {
			return nil, errors.New("daemonproto: transcript chunk offset is negative")
		}
		data := f.str("data")
		if data == nil {
			return nil, errors.New("daemonproto: transcript chunk has no data")
		}
		m.Data = *data
		return m, nil
	case TypeAck:
		return Ack{}, nil
	case TypeRunCommand:
		env, err := f.strMap("env")
		if err != nil {
			return nil, err
		}
		return RunCommand{
			CorrelationID: f.str("correlationId"), Argv: f.strList("argv"),
			Cwd: f.str("cwd"), Env: env,
		}, nil
	case TypeDescribe:
		return Describe{CorrelationID: f.str("correlationId")}, nil
	case TypeDescribeConfig:
		return DescribeConfig{CorrelationID: f.str("correlationId")}, nil
	case TypePullBranch:
		return PullBranch{CorrelationID: f.str("correlationId"), Branch: f.str("branch")}, nil
	case TypeOpenStream:
		target := TargetAPI
		if t := f.str("target"); t != nil && !isBlank(*t) {
			if *t != TargetAPI {
				return nil, fmt.Errorf("daemonproto: unknown stream target %q", *t)
			}
		}
		return OpenStream{Nonce: f.str("nonce"), Path: f.str("path"), Target: target}, nil
	case TypeTranscriptResync:
		size, err := f.requiredLong("size")
		if err != nil {
			return nil, err
		}
		m := TranscriptResync{SessionID: f.str("sessionId"), File: f.str("file"), Size: size}
		if err := transcriptAddress(m.SessionID, m.File); err != nil {
			return nil, err
		}
		if size < 0 {
			return nil, errors.New("daemonproto: transcript resync size is negative")
		}
		return m, nil
	case TypeAgentUsageLimit:
		limit := f.usageLimit("usageLimit")
		if limit == nil {
			return nil, errors.New("daemonproto: the frame has no usage limit")
		}
		return AgentUsageLimit{CommandID: f.str("commandId"), UsageLimit: *limit}, nil
	}
	return nil, fmt.Errorf("daemonproto: unknown message type %q", *typ)
}

func transcriptAddress(session, file *string) error {
	if session == nil || !ValidSessionID(*session) {
		return fmt.Errorf("daemonproto: not a transcript session id: %q", V(session))
	}
	if file == nil || !ValidTranscriptFile(*file) {
		return fmt.Errorf("daemonproto: not a transcript file: %q", V(file))
	}
	return nil
}

// isBlank is Java's String.isBlank: empty or only whitespace.
func isBlank(s string) bool {
	for _, r := range s {
		if !isJavaWhitespace(r) {
			return false
		}
	}
	return true
}

func isJavaWhitespace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r', 0x1c, 0x1d, 0x1e, 0x1f:
		return true
	case 0x1680, 0x2028, 0x2029, 0x205f, 0x3000:
		return true
	}
	return (r >= 0x2000 && r <= 0x2006) || (r >= 0x2008 && r <= 0x200a)
}

// fields are a frame's keys, read as Jackson reads a Map: last duplicate wins.
type fields map[string]json.RawMessage

func (f fields) raw(key string) (json.RawMessage, bool) {
	r, ok := f[key]
	if !ok || bytes.Equal(r, []byte("null")) {
		return nil, false
	}
	return r, true
}

// str is DaemonCodec.str: null or absent is nil, anything else its toString.
func (f fields) str(key string) *string {
	r, ok := f.raw(key)
	if !ok {
		return nil
	}
	switch r[0] {
	case '"':
		var s string
		_ = json.Unmarshal(r, &s)
		return &s
	default:
		// A number, a boolean, or (rarely) an object or array: its JSON text.
		s := string(r)
		return &s
	}
}

func (f fields) number(key string) (json.Number, bool) {
	r, ok := f.raw(key)
	if !ok || (r[0] != '-' && (r[0] < '0' || r[0] > '9')) {
		return "", false
	}
	return json.Number(r), true
}

// intVal is Number.intValue, 0 when absent or not a number.
func (f fields) intVal(key string) int {
	n, ok := f.number(key)
	if !ok {
		return 0
	}
	return intOf(n)
}

func (f fields) intObj(key string) *int {
	n, ok := f.number(key)
	if !ok {
		return nil
	}
	v := intOf(n)
	return &v
}

func (f fields) longVal(key string) int64 {
	n, ok := f.number(key)
	if !ok {
		return 0
	}
	return longOf(n)
}

func (f fields) longObj(key string) *int64 {
	n, ok := f.number(key)
	if !ok {
		return nil
	}
	v := longOf(n)
	return &v
}

func (w *writer) usageLimit(l UsageLimit) {
	in := &writer{b: []byte{'{'}}
	in.num("since", l.Since)
	if l.ResetsAt != nil {
		in.num("resetsAt", *l.ResetsAt)
	}
	if l.Window != nil {
		in.str("window", l.Window)
	}
	w.key("usageLimit")
	w.b = append(append(w.b, in.b...), '}')
}

// usageLimit is nil for anything but an object that says since when.
func (f fields) usageLimit(key string) *UsageLimit {
	raw, ok := f.raw(key)
	if !ok {
		return nil
	}
	var in fields
	if json.Unmarshal(raw, &in) != nil || in.longVal("since") <= 0 {
		return nil
	}
	return &UsageLimit{Since: in.longVal("since"), ResetsAt: in.longObj("resetsAt"), Window: in.str("window")}
}

func (f fields) requiredLong(key string) (int64, error) {
	n, ok := f.number(key)
	if !ok {
		return 0, fmt.Errorf("daemonproto: the frame has no numeric '%s'", key)
	}
	return longOf(n), nil
}

func (f fields) boolVal(key string) bool {
	b := f.boolObj(key)
	return b != nil && *b
}

func (f fields) boolObj(key string) *bool {
	r, ok := f.raw(key)
	if !ok {
		return nil
	}
	switch string(r) {
	case "true":
		t := true
		return &t
	case "false":
		v := false
		return &v
	}
	return nil
}

// strList is DaemonCodec.strList: anything but an array is empty. A null element reads as "".
func (f fields) strList(key string) []string {
	r, ok := f.raw(key)
	if !ok || r[0] != '[' {
		return []string{}
	}
	var elems []json.RawMessage
	if json.Unmarshal(r, &elems) != nil {
		return []string{}
	}
	out := make([]string, 0, len(elems))
	for _, e := range elems {
		out = append(out, V(fields{"v": e}.str("v")))
	}
	return out
}

// strMap is DaemonCodec.strMap, in the frame's key order: anything but an object is empty.
func (f fields) strMap(key string) ([]EnvVar, error) {
	r, ok := f.raw(key)
	if !ok || r[0] != '{' {
		return []EnvVar{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(r))
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	out := []EnvVar{}
	index := map[string]int{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		name, _ := t.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		e := EnvVar{Name: name, Value: fields{"v": v}.str("v")}
		if i, seen := index[name]; seen {
			out[i] = e // a LinkedHashMap keeps the first position, the last value
			continue
		}
		index[name] = len(out)
		out = append(out, e)
	}
	return out, nil
}

// intOf is Java's intValue of what Jackson read: an integer wraps to 32 bits, a fraction
// truncates and saturates.
func intOf(n json.Number) int {
	if i, err := strconv.ParseInt(string(n), 10, 64); err == nil {
		return int(int32(i))
	}
	f, err := n.Float64()
	if err != nil || math.IsNaN(f) {
		return 0
	}
	switch {
	case f >= math.MaxInt32:
		return math.MaxInt32
	case f <= math.MinInt32:
		return math.MinInt32
	}
	return int(int32(f))
}

// longOf is Java's longValue of what Jackson read.
func longOf(n json.Number) int64 {
	if i, err := strconv.ParseInt(string(n), 10, 64); err == nil {
		return i
	}
	f, err := n.Float64()
	if err != nil || math.IsNaN(f) {
		return 0
	}
	switch {
	case f >= math.MaxInt64:
		return math.MaxInt64
	case f <= math.MinInt64:
		return math.MinInt64
	}
	return int64(f)
}

// writer builds one frame.
type writer struct {
	b    []byte
	more bool
}

func (w *writer) key(k string) {
	if w.more {
		w.b = append(w.b, ',')
	}
	w.more = true
	w.b = appendString(w.b, k)
	w.b = append(w.b, ':')
}

func (w *writer) str(k string, v *string) {
	w.key(k)
	w.b = appendNullable(w.b, v)
}

func (w *writer) null(k string) {
	w.key(k)
	w.b = append(w.b, "null"...)
}

func (w *writer) num(k string, v int64) {
	w.key(k)
	w.b = strconv.AppendInt(w.b, v, 10)
}

func (w *writer) optNum(k string, v *int) {
	if v == nil {
		w.null(k)
		return
	}
	w.num(k, int64(*v))
}

func (w *writer) boolean(k string, v bool) {
	w.key(k)
	w.b = strconv.AppendBool(w.b, v)
}

func appendNullable(b []byte, v *string) []byte {
	if v == nil {
		return append(b, "null"...)
	}
	return appendString(b, *v)
}

const hexDigits = "0123456789ABCDEF"

// appendString writes s as Jackson does: '"' and '\\' escaped, control characters as \b \t \n
// \f \r or \u00XX (upper-case hex), everything else as its UTF-8. Invalid UTF-8 becomes U+FFFD.
func appendString(b []byte, s string) []byte {
	b = append(b, '"')
	for i := 0; i < len(s); {
		c := s[i]
		if c >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && size == 1 {
				b = append(b, "�"...)
			} else {
				b = append(b, s[i:i+size]...)
			}
			i += size
			continue
		}
		switch c {
		case '"':
			b = append(b, '\\', '"')
		case '\\':
			b = append(b, '\\', '\\')
		case '\b':
			b = append(b, '\\', 'b')
		case '\t':
			b = append(b, '\\', 't')
		case '\n':
			b = append(b, '\\', 'n')
		case '\f':
			b = append(b, '\\', 'f')
		case '\r':
			b = append(b, '\\', 'r')
		default:
			if c < 0x20 {
				b = append(b, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
			} else {
				b = append(b, c)
			}
		}
		i++
	}
	return append(b, '"')
}
