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
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/server"
	"qits.wohlben.eu/qits-workspaces-goservice/migrations"
)

// Main runs the package's tests with its embedded Postgres (pgtest),
// stopped after the tests.
func Main(m *testing.M) { os.Exit(pgtest.Run(m)) }

// Idp is a fake qits-idp: discovery and JWKS, and Mint for bearers.
type Idp struct {
	URL string
	key *rsa.PrivateKey
}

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
	s, err := tok.SignedString(i.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Database returns a pool on a fresh schema of the package's embedded
// Postgres with the service's migrations applied. A test without its
// database fails; it never skips.
//
// Its workspace ids start at 1, as the Java service's do: the golden masters
// are Java's and name row 1. The shipped schema starts them at 1000000
// (V0003, the drain of qits-3350); ShippedDatabase keeps that.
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
	if _, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	return pool
}

// Bus records the events the service publishes.
type Bus struct {
	mu     sync.Mutex
	Events []eventstream.Event
}

// Publish records e.
func (b *Bus) Publish(_ context.Context, e eventstream.Event) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.Events = append(b.Events, e)
	return e.ID, nil
}

// Snapshot is a copy of the events so far.
func (b *Bus) Snapshot() []eventstream.Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]eventstream.Event(nil), b.Events...)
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
	srv := httptest.NewServer(server.New(d, &probes, api.Tables...))
	t.Cleanup(srv.Close)
	return &Env{
		URL: srv.URL, Deps: d, Idp: idp, Bus: bus, Logs: logs,
		Register: func(mux app.Mux) { server.Register(mux, d, &probes, api.Tables...) },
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
