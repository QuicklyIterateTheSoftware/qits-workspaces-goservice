package api

import (
	"net/http"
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
