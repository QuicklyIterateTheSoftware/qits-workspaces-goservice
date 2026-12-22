package daemonproxy_test

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost/daemontest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/server"
)

// serving connects a daemon with this API and returns the path of its container proxy and the
// service's whole handler, middleware included.
func (f *fixture) serving(h http.HandlerFunc) (string, http.Handler) {
	f.t.Helper()
	id := f.slot("")
	d := &daemontest.Daemon{Base: f.env.URL, WorkspaceID: fmt.Sprint(id),
		Bearer: f.env.Idp.Mint(f.t, "qits:system"), API: h}
	d.Connect(f.t)
	d.Next(f.t)
	return fmt.Sprintf("/workspaces/container/%d/x", id), server.New(f.env.Deps, &health.Registry{}, api.Tables...)
}

// noWarning fails when a middleware's writer kept the proxy from switching to full duplex.
func (f *fixture) noWarning() {
	f.t.Helper()
	for _, line := range f.env.Logs.Take() {
		if strings.Contains(line, "full duplex") {
			f.t.Error(line)
		}
	}
}

// lateEnd is a request body whose end is read late: every read after the first waits for
// release. The transport asks for the end once it has sent the declared length, so the daemon
// can answer before that read.
type lateEnd struct {
	io.ReadCloser
	first   bool
	release chan struct{} // closed once the caller has the answer's head
	ended   chan struct{} // closed once the end was read
	once    sync.Once
}

func (b *lateEnd) Read(p []byte) (int, error) {
	if !b.first {
		b.first = true
		return b.ReadCloser.Read(p)
	}
	select {
	case <-b.release:
	case <-time.After(5 * time.Second):
	}
	n, err := b.ReadCloser.Read(p)
	b.once.Do(func() { close(b.ended) })
	return n, err
}

// The server must not close the request body when the answer starts: the transport may still be
// reading its end, and a failed read closes the tunnel under the answer (qits-4371).
func TestAnAnswerOutlivesTheRequestBody(t *testing.T) {
	f := start(t)
	half := strings.Repeat("x", 100_000)
	release, ended := make(chan struct{}), make(chan struct{})
	path, handler := f.serving(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, half)
		_ = http.NewResponseController(w).Flush()
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
		}
		time.Sleep(50 * time.Millisecond) // time for a failed read to close the tunnel
		_, _ = io.WriteString(w, half)
	})
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = &lateEnd{ReadCloser: r.Body, release: release, ended: ended}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	req, _ := http.NewRequest("POST", front.URL+path, strings.NewReader("body"))
	req.Header.Set("Authorization", "Bearer "+f.system())
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	close(release)
	raw, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != 200 || len(raw) != 2*len(half) {
		t.Fatal(res.StatusCode, len(raw), err)
	}
	f.noWarning()
}

// A large answer arrives whole every time, over HTTP/1 and HTTP/2, also when the daemon hangs up
// right after its last byte and the caller reads slowly.
func TestALargeAnswerManyTimes(t *testing.T) {
	f := start(t)
	big := strings.Repeat("0123456789", 30_000)
	path, handler := f.serving(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Query().Has("close") {
			w.Header().Set("Connection", "close")
		}
		if r.URL.Query().Has("length") {
			w.Header().Set("Content-Length", fmt.Sprint(len(big)))
		}
		_, _ = io.WriteString(w, big)
	})
	bearer := f.system()
	for major, runs := range map[int]int{1: 200, 2: 40} {
		front := httptest.NewUnstartedServer(handler)
		front.EnableHTTP2 = major == 2
		front.StartTLS()
		t.Cleanup(front.Close)
		for i := range runs {
			query := []string{"", "?close", "?length", "?close&length"}[i%4]
			req, _ := http.NewRequest("POST", front.URL+path+query, strings.NewReader("body"))
			req.Header.Set("Authorization", "Bearer "+bearer)
			res, err := front.Client().Do(req)
			if err != nil {
				t.Fatal(major, i, query, err)
			}
			if i%20 < 4 {
				time.Sleep(20 * time.Millisecond) // the daemon is done, or stands on a full buffer
			}
			raw, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil || res.StatusCode != 200 || res.ProtoMajor != major || string(raw) != big {
				t.Fatal(res.Proto, i, query, res.StatusCode, len(raw), err)
			}
		}
	}
	f.noWarning()
}

// A daemon that dies inside its answer gives the caller an error, never a clean end.
func TestACutAnswerIsAnError(t *testing.T) {
	f := start(t)
	part := strings.Repeat("x", 100_000)
	path, _ := f.serving(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("length") {
			w.Header().Set("Content-Length", fmt.Sprint(2*len(part)))
		}
		_, _ = io.WriteString(w, part)
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	})
	for _, query := range []string{"", "?length"} {
		req, _ := http.NewRequest("GET", f.env.URL+path+query, nil)
		req.Header.Set("Authorization", "Bearer "+f.system())
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(query, err)
		}
		raw, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err == nil || len(raw) > len(part) {
			t.Error(query, res.StatusCode, len(raw), err)
		}
	}
}

// A caller that sends its whole body before it reads gets the whole answer, though the daemon
// answers without reading that body, and its connection serves the next request.
func TestACallerThatSendsItsWholeBodyFirst(t *testing.T) {
	f := start(t)
	const size = 16 << 20
	path, handler := f.serving(func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).EnableFullDuplex() // leaves the body unread
		_, _ = w.Write(make([]byte, size))
	})
	front := httptest.NewServer(handler)
	t.Cleanup(front.Close)
	c, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	in, body := bufio.NewReader(c), strings.Repeat("b", 200_000)
	for i := range 3 {
		fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n",
			path, f.system(), len(body))
		for sent := 0; sent < len(body); sent += 20_000 { // slowly: the answer starts before the end
			if _, err := io.WriteString(c, body[sent:sent+20_000]); err != nil {
				t.Fatal(i, sent, err)
			}
			time.Sleep(5 * time.Millisecond)
		}
		res, err := http.ReadResponse(in, nil)
		if err != nil {
			t.Fatal(i, err)
		}
		n, err := io.Copy(io.Discard, res.Body)
		if err != nil || res.StatusCode != 200 || n != size {
			t.Fatal(i, res.StatusCode, n, err)
		}
	}
}
