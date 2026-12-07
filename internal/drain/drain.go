// Package drain lets the Go service stand in front of the Java qits-workspaces-service while
// both run (qits-3350, feature qits-3335). TEMPORARY: it goes at the cutover (qits-3336), and
// removing it is this package, its call in main and its one line in server.Register.
//
// With QITS_WORKSPACES_JAVA_URL set, every route of the route table passes through a rule
// (rules.go) that decides who answers:
//   - a request for a workspace, agent, wait, technical process or tunnel the Java service owns
//     is forwarded to it unchanged: same path, the caller's own headers, streamed both ways,
//     WebSocket upgrades too;
//   - a list answers the merge of both services' lists;
//   - creating an agent asks the toggle workspaces-go: on, Go creates it; off or unreadable, Java
//     does. A work item that already has a live agent on one side stays on that side.
//
// Who owns what: a workspace id below GoIDStart is Java's (V0003 starts Go's ids there); an agent,
// wait, process or tunnel nonce the Go service does not hold is Java's.
//
// Without the setting, New returns nil and Mux changes nothing.
package drain

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// GoIDStart is the first workspace id of the Go service (migration V0003). A lower id is the
// Java service's.
const GoIDStart = 1_000_000

// Header names who answered a request that passed through the drain: "java" (forwarded),
// "merged" (both lists), "java-unreachable" or "java-refused" (the Go part alone).
const Header = "X-Qits-Drain"

// ToggleSlug is the toggle that sends new agents and workspaces to the Go service.
const ToggleSlug = "workspaces-go"

// Options build a Drain.
type Options struct {
	// JavaURL is the Java service's origin: scheme, host and port, no path.
	JavaURL string
	// TogglesURL is qits-toggles' origin.
	TogglesURL string
	// Tokens is the service's own bearer, for the toggle and for asking Java about a work item.
	Tokens httpx.TokenSource
	// DB is the Go service's database.
	DB store.DBTX
	// Processes reports whether the Go service holds a technical process.
	Processes func(id string) bool
	// Nonces reports whether the Go service issued a tunnel nonce that is still open.
	Nonces func(nonce string) bool
	Log    *slog.Logger
	// ToggleCache is how long the toggle's answer is kept; ToggleCache when zero.
	ToggleCache time.Duration
	// Forward carries forwarded requests; javaTransport(nil) when nil.
	Forward http.RoundTripper
}

// Drain decides, per request, whether the Go or the Java service answers.
type Drain struct {
	java      *url.URL
	q         *store.Queries
	processes func(string) bool
	nonces    func(string) bool
	toggle    *Toggle
	// service calls Java with the service's own bearer.
	service *http.Client
	// forward carries a caller's request to Java.
	transport http.RoundTripper
	log       *slog.Logger
}

// FromEnv reads QITS_WORKSPACES_JAVA_URL and QITS_TOGGLES_URL (default
// https://toggles.qits.$QITS_DOMAIN) into o. With no Java URL it answers a nil Drain: no drain.
func FromEnv(o Options) (*Drain, error) {
	o.JavaURL = strings.TrimSpace(os.Getenv("QITS_WORKSPACES_JAVA_URL"))
	if o.JavaURL == "" {
		return nil, nil
	}
	o.TogglesURL = strings.TrimSpace(os.Getenv("QITS_TOGGLES_URL"))
	if o.TogglesURL == "" {
		domain := strings.TrimSpace(os.Getenv("QITS_DOMAIN"))
		if domain == "" {
			return nil, errors.New("QITS_WORKSPACES_JAVA_URL is set, but neither QITS_TOGGLES_URL nor QITS_DOMAIN is: the toggle " + ToggleSlug + " cannot be read")
		}
		o.TogglesURL = "https://toggles.qits." + domain
	}
	return New(o)
}

// New builds a Drain; nil when o names no Java URL.
func New(o Options) (*Drain, error) {
	if o.JavaURL == "" {
		return nil, nil
	}
	java, err := origin("QITS_WORKSPACES_JAVA_URL", o.JavaURL)
	if err != nil {
		return nil, err
	}
	toggles, err := origin("QITS_TOGGLES_URL", o.TogglesURL)
	if err != nil {
		return nil, err
	}
	if o.DB == nil || o.Processes == nil || o.Nonces == nil {
		return nil, errors.New("drain: the database, the processes and the nonces are required")
	}
	log := o.Log
	if log == nil {
		log = slog.Default()
	}
	forward := o.Forward
	if forward == nil {
		forward = javaTransport(nil)
	}
	javaOrigin := java.Scheme + "://" + java.Host
	return &Drain{
		java:      java,
		q:         store.New(o.DB),
		processes: o.Processes,
		nonces:    o.Nonces,
		toggle: &Toggle{URL: toggles.String(), Slug: ToggleSlug, Log: log, Cache: o.ToggleCache,
			Client: &http.Client{Transport: &httpx.Transport{Tokens: o.Tokens, AllowedHosts: []string{toggles.Scheme + "://" + toggles.Host}}, Timeout: ToggleTimeout}},
		service: &http.Client{Transport: &httpx.Transport{Tokens: o.Tokens, AllowedHosts: []string{javaOrigin}},
			Timeout: 15 * time.Second},
		transport: forward,
		log:       log,
	}, nil
}

// javaTransport carries requests to the Java service through the edge, with the platform's trust
// (the system roots, or roots when not nil, for tests). A plain request offers h2 and http/1.1 in
// its TLS handshake, as httpx's clients do. A WebSocket upgrade needs HTTP/1.1, so it goes on a
// transport that offers http/1.1 by name: a handshake that offers no protocol at all makes the edge
// answer in h2, which an HTTP/1.1 client cannot read. net/http offers none for an upgrade (it
// clears NextProtos), so that transport makes its own TLS handshake.
func javaTransport(roots *x509.CertPool) http.RoundTripper {
	plain := http.DefaultTransport.(*http.Transport).Clone()
	plain.ResponseHeaderTimeout = 5 * time.Minute
	plain.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	plain.ForceAttemptHTTP2 = true

	upgrade := http.DefaultTransport.(*http.Transport).Clone()
	upgrade.ResponseHeaderTimeout = 5 * time.Minute
	upgrade.ForceAttemptHTTP2 = false
	upgrade.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	upgrade.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		raw, err := dialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		conn := tls.Client(raw, &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12, ServerName: host,
			NextProtos: []string{"http/1.1"}})
		if err := conn.HandshakeContext(ctx); err != nil {
			_ = raw.Close()
			return nil, err
		}
		return conn, nil
	}
	return byUpgrade{plain: plain, upgrade: upgrade}
}

// byUpgrade sends a request that asks for a protocol upgrade on upgrade, any other on plain.
type byUpgrade struct{ plain, upgrade http.RoundTripper }

func (b byUpgrade) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Upgrade") != "" {
		return b.upgrade.RoundTrip(r)
	}
	return b.plain.RoundTrip(r)
}

// origin checks that raw is an http(s) origin with no path, and answers it without a trailing
// slash.
func origin(name, raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" || u.RawQuery != "" {
		return nil, fmt.Errorf("%s: %q is not an origin such as https://workspaces-java.qits.example.org", name, raw)
	}
	return u, nil
}

// Mux is what routes register on: app.Mux, without importing it.
type Mux interface {
	Handle(pattern string, handler http.Handler)
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
}

// Mux wraps m so that every route registered on it passes through its rule. A nil Drain answers
// m itself.
func (d *Drain) Mux(m Mux) Mux {
	if d == nil {
		return m
	}
	return &mux{Mux: m, d: d}
}

type mux struct {
	Mux
	d *Drain
}

func (m *mux) Handle(pattern string, h http.Handler) { m.Mux.Handle(pattern, m.d.Wrap(pattern, h)) }

func (m *mux) HandleFunc(pattern string, f func(http.ResponseWriter, *http.Request)) {
	m.Handle(pattern, http.HandlerFunc(f))
}

// Wrap puts the route's rule in front of local, the Go service's own handler. A pattern with no
// rule is served locally (TestEveryRouteHasARule keeps the table whole).
func (d *Drain) Wrap(pattern string, local http.Handler) http.Handler {
	r, ok := rules[pattern]
	if !ok {
		return local
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { r(d, w, req, local) })
}

// warn logs a Java failure the Go part answers over.
func (d *Drain) warn(r *http.Request, why string, err error) {
	d.log.Warn("the Java workspaces service did not answer; the Go part alone answers",
		"route", r.Pattern, "why", why, "error", err)
}

// toggleOn reads workspaces-go.
func (d *Drain) toggleOn(ctx context.Context) bool { return d.toggle.On(ctx) }
