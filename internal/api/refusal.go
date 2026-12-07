package api

import (
	"net/http"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
)

// javaRefusal answers the guard's 403 as Java does: a role check of a JAX-RS route refuses with
// an empty body (Quarkus' @RolesAllowed). The guard (auth.Validator) writes a line of text; the
// raw routes (the daemon's sockets and the proxies) keep their own answers. Only what the guard
// itself writes is changed: an admitted request reaches the route with the original writer.
func javaRefusal(guard func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			guard(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r)
			})).ServeHTTP(&refusalWriter{ResponseWriter: w}, r)
		})
	}
}

// refusalWriter drops the body of a 403.
type refusalWriter struct {
	http.ResponseWriter
	forbidden bool
}

func (w *refusalWriter) WriteHeader(status int) {
	if status == http.StatusForbidden {
		w.forbidden = true
		h := w.Header()
		h.Del("Content-Type")
		h.Del("X-Content-Type-Options")
		h.Set("Content-Length", "0")
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *refusalWriter) Write(b []byte) (int, error) {
	if w.forbidden {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

// Documented is mux without the hidden routes: what the OpenAPI document holds.
func Documented(mux app.Mux) app.Mux { return documented{mux} }

type documented struct{ app.Mux }

var hidden = func() map[string]bool {
	out := map[string]bool{}
	for _, t := range Tables {
		for _, r := range t.Routes {
			if r.Hidden {
				out[r.Pattern()] = true
			}
		}
	}
	return out
}()

func (d documented) Handle(pattern string, h http.Handler) {
	if !hidden[pattern] {
		d.Mux.Handle(pattern, h)
	}
}

func (d documented) HandleFunc(pattern string, h func(http.ResponseWriter, *http.Request)) {
	if !hidden[pattern] {
		d.Mux.HandleFunc(pattern, h)
	}
}
