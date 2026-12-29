// Package feedtest listens to the live stream for the tests of what tells it.
package feedtest

import (
	"bufio"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/feed"
)

// Listener is one open stream.
type Listener struct {
	t   testing.TB
	ids chan []string
}

// Listen opens the stream of a new feed.
func Listen(t testing.TB) (*feed.Feed, *Listener) {
	t.Helper()
	f := feed.New(t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := httptest.NewServer(http.HandlerFunc(feed.API{Feed: f}.StreamLive))
	t.Cleanup(srv.Close)
	res, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	l, ready := &Listener{t: t, ids: make(chan []string, 100)}, make(chan struct{})
	go func() {
		for lines := bufio.NewScanner(res.Body); lines.Scan(); {
			data, ok := strings.CutPrefix(lines.Text(), "data:")
			var frame struct {
				Kind string
				IDs  []string
			}
			if !ok || json.Unmarshal([]byte(data), &frame) != nil {
				continue
			}
			switch frame.Kind {
			case "ready":
				close(ready)
			case feed.KindAgents:
				l.ids <- frame.IDs
			}
		}
	}()
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("the live stream is not ready")
	}
	return f, l
}

// Hears waits until the stream names id.
func (l *Listener) Hears(id string) {
	l.t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ids := <-l.ids:
			if slices.Contains(ids, id) {
				return
			}
		case <-deadline:
			l.t.Fatalf("the live stream never named agent %s", id)
		}
	}
}

// Forget passes over what the stream said until now, so that Hears waits for what
// comes next. A stream says an id at most once a second.
func (l *Listener) Forget() {
	for {
		select {
		case <-l.ids:
		case <-time.After(1200 * time.Millisecond):
			return
		}
	}
}
