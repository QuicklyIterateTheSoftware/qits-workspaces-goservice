// Package testkit runs the service in a test: a fake idp that signs real
// RS256 bearers, a fresh schema on the package's embedded Postgres, and an
// in-memory event bus.
package testkit

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/server"
	"qits.wohlben.eu/qits-workspaces-goservice/migrations"
)

// Main runs the package's tests with its embedded Postgres (pgtest),
// stopped after the tests.
func Main(m *testing.M) { os.Exit(pgtest.Run(m)) }

// Idp is a fake qits-idp: discovery and JWKS, and Mint for bearers. For
// the gate (qits-3260) it also has the client-credentials grant, which
// accepts GrantClient (and the service's own client, for its own bearer),
// and token introspection, which answers only the service's own client
// (OwnClient) and knows only LiveToken. Every credential is judged here:
// there is no bypass.
type Idp struct {
	URL string
	key *rsa.PrivateKey
	// Grants and Introspections count the calls to those two APIs; Grants
	// leaves out the service's own client.
	Grants, Introspections atomic.Int32
	srv                    *httptest.Server
}

// Close stops the fake idp before the test ends: idp out of reach.
func (i *Idp) Close() { i.srv.Close() }

// The credentials the fake idp knows for the gate.
const (
	// GrantClientID and GrantClientSecret are a client pair: the grant
	// answers a qits:system JWT for them.
	GrantClientID, GrantClientSecret = "ci-client", "ci-secret"
	// OwnClientID and OwnClientSecret are the service's own idp client, the
	// only one allowed to introspect.
	OwnClientID, OwnClientSecret = "dev-qits-workspaces-goservice", "secret"
	// LiveToken is the one qits_tok_ value introspection knows: a workspace
	// daemon's or an agent container's QITS_TOKEN. It stands for a
	// qits:agent JWT with LiveTokenSubject.
	LiveToken        = "qits_tok_live"
	LiveTokenSubject = "live-token-subject"
)

// NewIdp starts a fake idp for the test.
func NewIdp(t testing.TB) *Idp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	idp := &Idp{key: key}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	idp.srv = srv
	idp.URL = srv.URL + "/idp"
	mux.HandleFunc("GET /idp/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": idp.URL, "jwks_uri": idp.URL + "/jwks"})
	})
	mux.HandleFunc("GET /idp/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("POST /idp/token", func(w http.ResponseWriter, r *http.Request) {
		id, secret, _ := r.BasicAuth()
		own := id == OwnClientID && secret == OwnClientSecret
		if !own {
			idp.Grants.Add(1)
		}
		if r.FormValue("grant_type") != "client_credentials" || !own && (id != GrantClientID || secret != GrantClientSecret) {
			http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
			return
		}
		tok, _ := idp.sign(nil, auth.RoleSystem)
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": 3600})
	})
	mux.HandleFunc("POST /idp/api/tokens/introspect", func(w http.ResponseWriter, r *http.Request) {
		idp.Introspections.Add(1)
		id, secret, _ := r.BasicAuth()
		if id != OwnClientID || secret != OwnClientSecret {
			http.Error(w, "not your API", http.StatusUnauthorized)
			return
		}
		var in struct{ Token string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Token != LiveToken {
			http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
			return
		}
		tok, _ := idp.sign(map[string]any{"sub": LiveTokenSubject}, auth.RoleAgent)
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": tok, "expiresIn": 3600})
	})
	return idp
}

// Validator checks bearers against this idp.
func (i *Idp) Validator() *auth.Validator { return &auth.Validator{IdpURL: i.URL} }

// Mint returns a bearer with roles.
func (i *Idp) Mint(t testing.TB, roles ...string) string {
	t.Helper()
	return i.MintWith(t, nil, roles...)
}

// MintSubject returns a bearer for subject with roles.
func (i *Idp) MintSubject(t testing.TB, subject string, roles ...string) string {
	t.Helper()
	return i.MintWith(t, map[string]any{"sub": subject}, roles...)
}

// MintWith returns a bearer with roles and more claims (a subject, a
// project, a preferred_username).
func (i *Idp) MintWith(t testing.TB, more map[string]any, roles ...string) string {
	t.Helper()
	s, err := i.sign(more, roles...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (i *Idp) sign(more map[string]any, roles ...string) (string, error) {
	claims := jwt.MapClaims{
		"iss": i.URL, "aud": auth.Audience, "sub": "test-subject",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
		"groups": roles,
	}
	for k, v := range more {
		claims[k] = v
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = "k1"
	return tok.SignedString(i.key)
}

// Database returns a pool on a fresh schema of the package's embedded
// Postgres with the service's migrations applied. A test without its
// database fails; it never skips.
//
// Its workspace ids start at 1, as the Java service's do: the golden masters
// are Java's and name row 1. The shipped schema starts them at 1000000
// (V0003); ShippedDatabase keeps that.
func Database(t testing.TB) *db.Pool {
	t.Helper()
	pool := ShippedDatabase(t)
	if _, err := pool.Exec(context.Background(), "alter table workspace alter column id restart with 1"); err != nil {
		t.Fatal(err)
	}
	return pool
}

// ShippedDatabase is Database with the schema exactly as the migrations leave it.
func ShippedDatabase(t testing.TB) *db.Pool {
	t.Helper()
	pool := EmptyDatabase(t)
	if _, err := db.Migrate(context.Background(), pool, migrations.FS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	return pool
}

// EmptyDatabase is a fresh schema no migration ran on.
func EmptyDatabase(t testing.TB) *db.Pool {
	t.Helper()
	url := pgtest.DSN(t)
	ctx := context.Background()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "t_" + hex.EncodeToString(b)
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "create schema "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "drop schema "+schema+" cascade")
		admin.Close()
	})
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Bus records the events the service publishes.
type Bus struct {
	mu     sync.Mutex
	Events []eventstream.Event
	refuse error
}

// Refuse has Publish fail with err; nil has it work again.
func (b *Bus) Refuse(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refuse = err
}

// Publish records e.
func (b *Bus) Publish(_ context.Context, e eventstream.Event) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.refuse != nil {
		return "", b.refuse
	}
	b.Events = append(b.Events, e)
	return e.ID, nil
}

// Snapshot is a copy of the events so far.
func (b *Bus) Snapshot() []eventstream.Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]eventstream.Event(nil), b.Events...)
}

// Take returns the events since the last Take and forgets them.
func (b *Bus) Take() []eventstream.Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	taken := b.Events
	b.Events = nil
	return taken
}

// Env is a running service.
type Env struct {
	URL  string
	Deps *app.Deps
	Idp  *Idp
	Bus  *Bus
	// Logs holds every line the service logged.
	Logs *Logs
	// Register registers the service's routes, as the running server has
	// them, on another mux: the OpenAPI check's recorder.
	Register func(mux app.Mux)
}

// Start runs the whole service for the test.
func Start(t testing.TB) *Env {
	t.Helper()
	idp := NewIdp(t)
	bus := &Bus{}
	logs := &Logs{}
	var out io.Writer = logs
	if testing.Verbose() {
		out = io.MultiWriter(logs, os.Stderr)
	}
	log := slog.New(slog.NewTextHandler(out, nil))
	d := &app.Deps{
		Config: config.Config{Addr: "127.0.0.1:0", DBRetryDeadline: 15 * time.Second,
			DaemonAPIToken: config.DefaultDaemonAPIToken},
		DB:   Database(t),
		Auth: idp.Validator(),
		Bus:  bus,
		Log:  log,
	}
	d.Daemons = daemonhost.New(d.DB, d.Config.DaemonAPIToken, log)
	var probes health.Registry
	probes.AddReadiness("database", d.DB.Ping)
	srv := httptest.NewServer(server.New(d, &probes))
	t.Cleanup(srv.Close)
	return &Env{
		URL: srv.URL, Deps: d, Idp: idp, Bus: bus, Logs: logs,
		Register: func(mux app.Mux) { server.Register(mux, d, &probes) },
	}
}

// Logs keeps what a service logs, as text lines.
type Logs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *Logs) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(b)
}

// Take returns the lines logged since the last Take and forgets them.
func (l *Logs) Take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	text := strings.TrimSpace(l.buf.String())
	l.buf.Reset()
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}
