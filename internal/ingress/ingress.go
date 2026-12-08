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
		out = o.Gate.Middleware(h)
	}
	if o.CORS {
		out = cors.Middleware(o.Domain)(out)
	}
	return out
}
