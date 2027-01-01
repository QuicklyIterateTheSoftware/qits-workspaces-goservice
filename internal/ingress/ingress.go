// Package ingress puts what the platform edge did in front of the service,
// for when callers reach it without the edge (qits-3260): the credential
// gate (qits-integrations-golib auth.Normalizer) and CORS. TLS and 421 are
// tlsserve's, in main.
//
// It is on only when the deployer hands the service a certificate
// (`tls: wildcard`). Without one, Wrap returns the handler unchanged: the
// service behaves exactly as before.
package ingress

import (
	"net/http"
	"net/url"
	"path"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/cors"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
)

// HealthPaths are the deployer's probes under /workspaces/q. The gate lets
// them through with no credential, on an exact match.
var HealthPaths = []string{
	"/workspaces/q/health",
	"/workspaces/q/health/live",
	"/workspaces/q/health/ready",
	"/workspaces/q/health/started",
}

// OpenPaths are the other exact paths that answer without a credential
// today, and so must after the gate too: /workspaces/q/openapi, the API
// document.
var OpenPaths = []string{
	"/workspaces/q/openapi",
}

// AnonymousPrefixes are the subtrees that answer without a credential today:
// the daemon's stream tunnel, whose single-use nonce is its authentication
// (a dial-back that presents a token is still checked). A clean path only.
var AnonymousPrefixes = []string{
	daemonhost.StreamPathPrefix,
}

// OpenPrefixes are subtrees that authenticate with their own non-JWT bearer
// token (such as a sign-in container's single-use token) and therefore bypass
// the user JWT gate entirely on clean paths.
var OpenPrefixes = []string{
	"/workspaces/sign-in/",
}

// Options say what to put in front of the handler.
type Options struct {
	// Gate is the credential check; nil for none.
	Gate *auth.Normalizer
	// CORS turns on the edge's CORS rules for Domain.
	CORS bool
	// Domain is the platform domain; QITS_DOMAIN when empty.
	Domain string
}

// Wrap puts the gate and CORS in front of h:
//
//	CORS (preflight answered before the gate)
//	  -> the gate
//	  -> h
//
// CORS replaces every Access-Control-* header the handler sets, as the edge
// did: the capture path's own `*` never left the edge either.
func Wrap(h http.Handler, o Options) http.Handler {
	out := h
	if o.Gate != nil {
		o.Gate.HealthPaths = append(append([]string{}, HealthPaths...), OpenPaths...)
		o.Gate.AnonymousPaths = append([]string{}, AnonymousPrefixes...)
		if o.Gate.Domain == "" && o.Domain != "" {
			o.Gate.Domain = o.Domain
		}
		o.Gate.AllowPrivateSubdomainsWebSocketBearer = true
		gated := o.Gate.Middleware(h)
		out = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isOpenPrefix(r.URL) {
				for k := range r.Header {
					if strings.HasPrefix(strings.ToLower(k), "x-qits-") {
						r.Header.Del(k)
					}
				}
				h.ServeHTTP(w, r)
				return
			}
			gated.ServeHTTP(w, r)
		})
	}
	if o.CORS {
		out = cors.MiddlewareWithOptions(cors.Options{
			Domain:                           o.Domain,
			AllowPrivateSubdomainsBearerOnly: true,
		})(out)
	}
	return out
}

func isOpenPrefix(u *url.URL) bool {
	if u == nil {
		return false
	}
	raw := u.EscapedPath()
	lower := strings.ToLower(raw)
	if strings.Contains(lower, "%2f") || strings.Contains(lower, "%2e") || strings.Contains(raw, "//") {
		return false
	}
	p := u.Path
	if p == "" || path.Clean(p) != strings.TrimRight(p, "/") {
		return false
	}
	for _, prefix := range OpenPrefixes {
		if strings.HasPrefix(p, prefix) && len(p) > len(prefix) {
			return true
		}
	}
	return false
}
