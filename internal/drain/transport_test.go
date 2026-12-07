package drain_test

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/drain"
)

// TestJavaTransportNamesItsProtocol: the edge answers a TLS handshake that offers no protocol in
// h2, so a plain call offers h2 (and gets it) and a WebSocket upgrade offers http/1.1 by name.
func TestJavaTransportNamesItsProtocol(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Proto", r.Proto)
		w.Header().Set("X-Alpn", r.TLS.NegotiatedProtocol)
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	client := &http.Client{Transport: drain.JavaTransport(srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs)}

	for _, c := range []struct {
		name, upgrade, proto, alpn string
	}{
		{"plain", "", "HTTP/2.0", "h2"},
		{"upgrade", "websocket", "HTTP/1.1", "http/1.1"},
	} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/workspaces/api/x", nil)
		if c.upgrade != "" {
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", c.upgrade)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		res.Body.Close()
		if got := res.Header.Get("X-Proto"); got != c.proto {
			t.Errorf("%s: the server read %s, want %s", c.name, got, c.proto)
		}
		if got := res.Header.Get("X-Alpn"); got != c.alpn {
			t.Errorf("%s: the handshake agreed on %q, want %q", c.name, got, c.alpn)
		}
	}
}
