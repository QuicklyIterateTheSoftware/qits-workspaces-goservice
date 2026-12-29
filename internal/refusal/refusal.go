// Package refusal makes every refusal of the daemon sockets and the proxies visible: one WARN line
// with the reason, whether the role check refused the caller or the route itself did (qits-3342).
//
// Watch wraps a route outside its role check, Admitted marks that the role check let the caller
// through, and a route that refuses says why with Refuse. Watch then logs:
//   - a refusal the route reported, with its reason;
//   - a 401, 403 or 503 answered before the role check admitted the caller, with the check's
//     reason.
//
// What a route forwards from a daemon is never a refusal.
package refusal

import (
	"bufio"
	"context"
	"log/slog"
	"net"
	"net/http"
	"strings"
)

type key struct{}

// note is what one request's handlers tell Watch.
type note struct {
	admitted bool
	reason   string
	attrs    []any
	level    slog.Level
}

// Watch logs one line (WARN by default, or INFO via RefuseInfo) for each refusal next answers on route.
func Watch(log *slog.Logger, route string, next http.Handler) http.Handler {
	if log == nil {
		log = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := &note{level: slog.LevelWarn}
		rec := &recorder{ResponseWriter: w}
		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), key{}, n)))
		reason, attrs := n.reason, n.attrs
		if reason == "" {
			if n.admitted || !guardRefusal(rec.status) {
				return
			}
			reason = firstLine(rec.body.String())
		}
		args := append([]any{"route", route, "path", r.URL.Path, "status", rec.status,
			"bearer", r.Header.Get("Authorization") != ""}, attrs...)
		log.Log(r.Context(), n.level, "refused: "+reason, args...)
	})
}

// Admitted marks that the role check in front of next let the caller through.
func Admitted(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n, ok := r.Context().Value(key{}).(*note); ok {
			n.admitted = true
		}
		next.ServeHTTP(w, r)
	})
}

// Refuse records why the route refuses r. Without Watch in front it logs the WARN itself on log.
func Refuse(r *http.Request, log *slog.Logger, reason string, attrs ...any) {
	refuseAt(r, log, slog.LevelWarn, reason, attrs...)
}

// RefuseInfo records a routine refusal of r logged at INFO rather than WARN (qits-5517).
// Without Watch in front it logs the INFO itself on log.
func RefuseInfo(r *http.Request, log *slog.Logger, reason string, attrs ...any) {
	refuseAt(r, log, slog.LevelInfo, reason, attrs...)
}

func refuseAt(r *http.Request, log *slog.Logger, level slog.Level, reason string, attrs ...any) {
	if n, ok := r.Context().Value(key{}).(*note); ok {
		n.reason, n.attrs, n.level = reason, attrs, level
		return
	}
	if log == nil {
		log = slog.Default()
	}
	log.Log(r.Context(), level, "refused: "+reason, append([]any{"path", r.URL.Path}, attrs...)...)
}

func guardRefusal(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden ||
		status == http.StatusServiceUnavailable
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if s == "" {
		return "no reason given"
	}
	return s
}

// Mux wraps every route registered on it whose pattern is in routes with Watch.
type Mux struct {
	Next interface {
		Handle(pattern string, handler http.Handler)
	}
	Log    *slog.Logger
	Routes []string
}

// Handle registers h, watched when pattern is one of m.Routes.
func (m *Mux) Handle(pattern string, h http.Handler) {
	for _, route := range m.Routes {
		if route == pattern {
			h = Watch(m.Log, pattern, h)
			break
		}
	}
	m.Next.Handle(pattern, h)
}

// HandleFunc registers f as Handle does.
func (m *Mux) HandleFunc(pattern string, f func(http.ResponseWriter, *http.Request)) {
	m.Handle(pattern, http.HandlerFunc(f))
}

// recorder keeps the status and the start of the body of what the route answers itself. It
// passes Flush and Hijack through, so streams and WebSocket upgrades work behind it.
type recorder struct {
	http.ResponseWriter
	status int
	body   strings.Builder
}

const bodyKept = 256

func (r *recorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if room := bodyKept - r.body.Len(); room > 0 {
		r.body.Write(b[:min(room, len(b))])
	}
	return r.ResponseWriter.Write(b)
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *recorder) Flush() { _ = http.NewResponseController(r.ResponseWriter).Flush() }

func (r *recorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if r.status == 0 {
		r.status = http.StatusSwitchingProtocols
	}
	return http.NewResponseController(r.ResponseWriter).Hijack()
}
