package gitmirror

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestTheTapSeesEveryLineAndTheReturnedBlobIsTheSame(t *testing.T) {
	var tapped []string
	streamed := must(Cli{}.Run(context.Background(), "", nil, func(l string) { tapped = append(tapped, l) }, 0, "sh", "-c", `printf 'a\nb\nc\n'`))
	if !reflect.DeepEqual(tapped, []string{"a", "b", "c"}) {
		t.Fatalf("tapped %q", tapped)
	}
	blocking := must(Cli{}.Run(context.Background(), "", nil, nil, 0, "sh", "-c", `printf 'a\nb\nc\n'`))
	if blocking.Output != streamed.Output || streamed.Output != "a\nb\nc" {
		t.Fatalf("streamed %q, blocking %q", streamed.Output, blocking.Output)
	}
}

func TestTheFinalUnterminatedLineIsStillTapped(t *testing.T) {
	var tapped []string
	must(Cli{}.Run(context.Background(), "", nil, func(l string) { tapped = append(tapped, l) }, 0, "sh", "-c", `printf 'x\ny\nz'`))
	if !reflect.DeepEqual(tapped, []string{"x", "y", "z"}) {
		t.Fatalf("tapped %q", tapped)
	}
}

func TestEverySpawnDisablesGitTerminalPrompting(t *testing.T) {
	res := must(Cli{}.Run(context.Background(), "", nil, nil, 0, "sh", "-c", `printf '%s' "$GIT_TERMINAL_PROMPT"`))
	if res.Output != "0" {
		t.Fatalf("GIT_TERMINAL_PROMPT=%q", res.Output)
	}
}

func TestANonZeroExitIsReportedWithTheCapturedOutput(t *testing.T) {
	res := must(Cli{}.Run(context.Background(), "", nil, func(string) {}, 0, "sh", "-c", "echo boom; exit 3"))
	if res.ExitCode != 3 || res.Output != "boom" {
		t.Fatalf("got %+v", res)
	}
}

// Not in Java's suite: the Go parts Java gets from readLine and its drain
// thread.

func TestCarriageReturnsSplitLinesAndAPanickingTapIsIgnored(t *testing.T) {
	var tapped []string
	res := must(Cli{}.Run(context.Background(), "", nil, func(l string) {
		tapped = append(tapped, l)
		panic("a broken tap")
	}, 0, "sh", "-c", `printf '10%%\r20%%\r\ndone\n'`))
	if !reflect.DeepEqual(tapped, []string{"10%", "20%", "done"}) || res.Output != "10%\n20%\ndone" {
		t.Fatalf("tapped %q, output %q", tapped, res.Output)
	}
}

func TestTheTimeoutKillsTheWholeCommandEvenWhenAChildHoldsTheOutput(t *testing.T) {
	start := time.Now()
	_, err := Cli{}.Run(context.Background(), "", nil, nil, 300*time.Millisecond, "sh", "-c", "sleep 30 & sleep 30")
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("got %v", err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Fatalf("the timeout took %s", took)
	}
}

func TestInheritedGitVariablesAreDroppedAndTheLocaleIsC(t *testing.T) {
	t.Setenv("GIT_TRACE_CURL", "1")
	t.Setenv("GIT_DIR", "/elsewhere")
	res := must(Cli{}.Run(context.Background(), "", []string{"GIT_AUTHOR_NAME=given"}, nil, 0,
		"sh", "-c", `printf '%s|%s|%s|%s' "$GIT_TRACE_CURL" "$GIT_DIR" "$LC_ALL" "$GIT_AUTHOR_NAME"`))
	if res.Output != "||C|given" {
		t.Fatalf("got %q", res.Output)
	}
}
