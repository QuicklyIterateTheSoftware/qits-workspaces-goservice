package drain

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// The toggle reader's timings, as the Java precedent (qits-projects HttpGitHostToggles).
const (
	ToggleTimeout = 2 * time.Second
	ToggleCache   = 5 * time.Second
	toggleWarn    = time.Minute
)

// Toggle reads one boolean toggle of qits-toggles: GET <URL>/toggles/api/toggle/<slug>/boolean
// with the service's own bearer. Anything but 200 with the body true is off: an error, a
// timeout, another status. An answer is kept for ToggleCache, so a flip takes effect within
// seconds. A failure logs a warning at most once a minute.
type Toggle struct {
	URL    string
	Slug   string
	Client *http.Client
	Log    *slog.Logger
	// Cache is how long an answer is kept; ToggleCache when zero.
	Cache time.Duration
	// Now is the clock; time.Now when nil.
	Now func() time.Time

	mu       sync.Mutex
	value    bool
	until    time.Time
	lastWarn time.Time
}

func (t *Toggle) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

// On reports whether the toggle is on.
func (t *Toggle) On(ctx context.Context) bool {
	t.mu.Lock()
	if t.now().Before(t.until) {
		v := t.value
		t.mu.Unlock()
		return v
	}
	t.mu.Unlock()
	v := t.ask(ctx)
	t.mu.Lock()
	keep := t.Cache
	if keep == 0 {
		keep = ToggleCache
	}
	t.value, t.until = v, t.now().Add(keep)
	t.mu.Unlock()
	return v
}

func (t *Toggle) ask(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, ToggleTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.URL+"/toggles/api/toggle/"+t.Slug+"/boolean", nil)
	if err != nil {
		t.warn(err.Error())
		return false
	}
	req.Header.Set("Accept", "application/json")
	res, err := t.Client.Do(req)
	if err != nil {
		t.warn(err.Error())
		return false
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 64))
	if res.StatusCode != http.StatusOK {
		t.warn("qits-toggles answered " + res.Status)
		return false
	}
	return strings.TrimSpace(string(body)) == "true"
}

func (t *Toggle) warn(why string) {
	t.mu.Lock()
	now := t.now()
	if !t.lastWarn.IsZero() && now.Sub(t.lastWarn) < toggleWarn {
		t.mu.Unlock()
		return
	}
	t.lastWarn = now
	t.mu.Unlock()
	if t.Log != nil {
		t.Log.Warn("could not read a toggle; new agents go to the Java service", "toggle", t.Slug, "why", why)
	}
}
