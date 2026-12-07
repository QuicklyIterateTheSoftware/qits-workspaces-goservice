package drain

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httputil"
	"strconv"
	"sync"
	"time"
)

// maxBody bounds a request body the drain reads to decide or to send twice, and a Java list it
// merges.
const (
	maxBody     = 1 << 20
	maxJavaList = 64 << 20
)

// problem is the service's error body.
type problem struct {
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// unreachable answers 502: the Java service owns what the request names and cannot be reached.
func (d *Drain) unreachable(w http.ResponseWriter, r *http.Request, err error) {
	d.log.Warn("the Java workspaces service cannot be reached", "route", r.Pattern, "path", r.URL.Path, "error", err)
	w.Header().Set(Header, "java-unreachable")
	writeJSON(w, http.StatusBadGateway, problem{Code: "JAVA_UNREACHABLE",
		Message: "The Java workspaces service owns this and cannot be reached. Try again later."})
}

// forward carries r to the Java service unchanged and streams the answer back: plain HTTP,
// server-sent events and WebSocket upgrades alike.
func (d *Drain) forward(w http.ResponseWriter, r *http.Request) {
	proxy := &httputil.ReverseProxy{
		Transport: d.transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(d.java)
			// Unchanged: keep what the caller's own proxies said.
			for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if v, ok := pr.In.Header[h]; ok {
					pr.Out.Header[h] = v
				}
			}
		},
		FlushInterval: -1,
		ModifyResponse: func(res *http.Response) error {
			res.Header.Set(Header, "java")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			d.unreachable(w, r, err)
		},
	}
	proxy.ServeHTTP(w, r)
}

// readBody reads r's body (up to maxBody) and puts it back, so the request can still be served
// or forwarded. ok false means it answered 413.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, true
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	_ = r.Body.Close()
	if err != nil || len(body) > maxBody {
		writeJSON(w, http.StatusRequestEntityTooLarge, problem{Message: "The request body is too large."})
		return nil, false
	}
	setBody(r, body)
	return body, true
}

func setBody(r *http.Request, body []byte) {
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
}

// javaAnswer is a whole Java answer.
type javaAnswer struct {
	status int
	body   []byte
	err    error
}

// ask sends the caller's request (method, path, query, headers, body) to Java and reads the whole
// answer.
func (d *Drain) ask(r *http.Request, body []byte) javaAnswer {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	u := *d.java
	u.Path, u.RawPath, u.RawQuery = r.URL.Path, r.URL.RawPath, r.URL.RawQuery
	req, err := http.NewRequestWithContext(ctx, r.Method, u.String(), bytes.NewReader(body))
	if err != nil {
		return javaAnswer{err: err}
	}
	req.Header = r.Header.Clone()
	// The transport decompresses only what it asked for itself.
	req.Header.Del("Accept-Encoding")
	req.Header.Del("Connection")
	res, err := (&http.Client{Transport: d.transport}).Do(req)
	if err != nil {
		return javaAnswer{err: err}
	}
	defer res.Body.Close()
	out, err := io.ReadAll(io.LimitReader(res.Body, maxJavaList))
	return javaAnswer{status: res.StatusCode, body: out, err: err}
}

// recorder holds the Go part of a merged answer.
type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (c *recorder) Header() http.Header { return c.header }

func (c *recorder) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}

func (c *recorder) Write(b []byte) (int, error) {
	c.WriteHeader(http.StatusOK)
	return c.body.Write(b)
}

func (c *recorder) writeTo(w http.ResponseWriter, body []byte) {
	for k, v := range c.header {
		w.Header()[k] = v
	}
	w.Header().Del("Content-Length")
	w.WriteHeader(c.status)
	_, _ = w.Write(body)
}

// merge answers the Go part and the Java part of the same request as one: lists are joined,
// flags or-ed (mergeJSON). javaFirst puts Java's items first. When Go does not answer 200, its
// answer stands alone; when Java does not, the Go part answers with the header Header set.
func (d *Drain) merge(w http.ResponseWriter, r *http.Request, local http.Handler, javaFirst bool) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	java := make(chan javaAnswer, 1)
	go func() { java <- d.ask(r, body) }()
	rec := &recorder{header: http.Header{}}
	local.ServeHTTP(rec, r)
	if rec.status == 0 {
		rec.status = http.StatusOK
	}
	ja := <-java
	if rec.status != http.StatusOK {
		rec.writeTo(w, rec.body.Bytes())
		return
	}
	switch {
	case ja.err != nil || ja.status >= 500:
		d.warn(r, "unreachable", errors.Join(ja.err, statusErr(ja.status)))
		w.Header().Set(Header, "java-unreachable")
		rec.writeTo(w, rec.body.Bytes())
		return
	case ja.status != http.StatusOK:
		d.warn(r, "refused", statusErr(ja.status))
		w.Header().Set(Header, "java-refused")
		rec.writeTo(w, rec.body.Bytes())
		return
	}
	merged, err := mergeJSON(rec.body.Bytes(), ja.body, javaFirst)
	if err != nil {
		d.warn(r, "not a list", err)
		w.Header().Set(Header, "java-refused")
		rec.writeTo(w, rec.body.Bytes())
		return
	}
	w.Header().Set(Header, "merged")
	rec.writeTo(w, merged)
}

func statusErr(status int) error {
	if status == 0 {
		return nil
	}
	return errors.New("answered " + strconv.Itoa(status))
}

// mergeJSON joins two answers of one route. Two arrays are joined. Of two objects, every field
// that is an array in both is joined, a field that is a boolean in both is or-ed, a field only
// Java has is taken, and any other field keeps Go's value. An item both lists hold, byte for
// byte, is kept once.
func mergeJSON(goBody, javaBody []byte, javaFirst bool) ([]byte, error) {
	var ga, ja []json.RawMessage
	if json.Unmarshal(goBody, &ga) == nil && json.Unmarshal(javaBody, &ja) == nil {
		return json.Marshal(join(ga, ja, javaFirst))
	}
	var g, j map[string]json.RawMessage
	if err := json.Unmarshal(goBody, &g); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(javaBody, &j); err != nil {
		return nil, err
	}
	for k, jv := range j {
		gv, ok := g[k]
		if !ok {
			g[k] = jv
			continue
		}
		var gl, jl []json.RawMessage
		if json.Unmarshal(gv, &gl) == nil && json.Unmarshal(jv, &jl) == nil && gl != nil && jl != nil {
			raw, err := json.Marshal(join(gl, jl, javaFirst))
			if err != nil {
				return nil, err
			}
			g[k] = raw
			continue
		}
		var gb, jb bool
		if json.Unmarshal(gv, &gb) == nil && json.Unmarshal(jv, &jb) == nil {
			g[k], _ = json.Marshal(gb || jb)
		}
	}
	return json.Marshal(g)
}

func join(goItems, javaItems []json.RawMessage, javaFirst bool) []json.RawMessage {
	first, second := goItems, javaItems
	if javaFirst {
		first, second = javaItems, goItems
	}
	out := make([]json.RawMessage, 0, len(first)+len(second))
	seen := map[string]bool{}
	for _, list := range [][]json.RawMessage{first, second} {
		for _, item := range list {
			var c bytes.Buffer
			if json.Compact(&c, item) != nil || seen[c.String()] {
				continue
			}
			seen[c.String()] = true
			out = append(out, item)
		}
	}
	return out
}

// --- the global event stream --------------------------------------------------------------

// javaStreamRetry is the pause before the Java half of a global stream is opened again.
var javaStreamRetry = 5 * time.Second

// fanIn serves the global event stream: the Go service's own, with every event of the Java
// service's global stream written into it while the subscriber stays. When Java cannot be reached
// at the start, the header says so; the Java half is tried again every few seconds.
func (d *Drain) fanIn(w http.ResponseWriter, r *http.Request, local http.Handler) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	lw := &lockedWriter{ResponseWriter: w, ready: make(chan struct{})}
	first, err := d.openStream(ctx, r)
	if err != nil {
		d.warn(r, "unreachable", err)
		w.Header().Set(Header, "java-unreachable")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.pump(ctx, r, lw, first)
	}()
	local.ServeHTTP(lw, r)
	lw.close()
	cancel()
	<-done
}

// openStream opens the Java global stream with the caller's headers.
func (d *Drain) openStream(ctx context.Context, r *http.Request) (*http.Response, error) {
	u := *d.java
	u.Path, u.RawQuery = r.URL.Path, r.URL.RawQuery
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header = r.Header.Clone()
	req.Header.Del("Accept-Encoding")
	req.Header.Del("Connection")
	res, err := (&http.Client{Transport: d.transport}).Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, statusErr(res.StatusCode)
	}
	return res, nil
}

// pump copies the Java stream's events into lw, one whole event at a time, opening the stream
// again after it ends, until ctx ends.
func (d *Drain) pump(ctx context.Context, r *http.Request, lw *lockedWriter, res *http.Response) {
	select {
	case <-lw.ready:
	case <-ctx.Done():
		if res != nil {
			res.Body.Close()
		}
		return
	}
	for {
		if res != nil {
			copyEvents(res.Body, lw)
			res.Body.Close()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(javaStreamRetry):
		}
		var err error
		if res, err = d.openStream(ctx, r); err != nil && ctx.Err() == nil {
			d.log.Debug("the Java global event stream is not there yet", "error", err)
		}
	}
}

// copyEvents writes each event of an SSE body (lines up to a blank one) into lw.
func copyEvents(body io.Reader, lw *lockedWriter) {
	in := bufio.NewReader(body)
	var event bytes.Buffer
	for {
		line, err := in.ReadBytes('\n')
		if len(line) > 0 {
			event.Write(line)
			// A blank line ends an event; a blank line alone is no event.
			if len(bytes.TrimRight(line, "\r\n")) == 0 {
				if event.Len() > len(line) && lw.event(event.Bytes()) != nil {
					return
				}
				event.Reset()
			}
		}
		if err != nil {
			return
		}
	}
}

// lockedWriter lets the Go stream and the Java pump write one response: each write and flush
// holds the lock, and the Java events are written only once the Go stream answered 200, and never
// after it ended.
type lockedWriter struct {
	http.ResponseWriter
	mu     sync.Mutex
	status int
	ready  chan struct{}
	once   sync.Once
	closed bool
}

func (l *lockedWriter) WriteHeader(status int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.status == 0 {
		l.status = status
	}
	l.ResponseWriter.WriteHeader(status)
	if status == http.StatusOK {
		l.once.Do(func() { close(l.ready) })
	}
}

func (l *lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	if l.status == 0 {
		l.status = http.StatusOK
		l.once.Do(func() { close(l.ready) })
	}
	defer l.mu.Unlock()
	return l.ResponseWriter.Write(b)
}

// FlushError is what http.ResponseController.Flush calls.
func (l *lockedWriter) FlushError() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return http.NewResponseController(l.ResponseWriter).Flush()
}

func (l *lockedWriter) Flush() { _ = l.FlushError() }

// Unwrap lets http.ResponseController set the write deadlines.
func (l *lockedWriter) Unwrap() http.ResponseWriter { return l.ResponseWriter }

// event writes one whole Java event and flushes it.
func (l *lockedWriter) event(b []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || l.status != http.StatusOK {
		return errors.New("the stream ended")
	}
	if _, err := l.ResponseWriter.Write(b); err != nil {
		return err
	}
	return http.NewResponseController(l.ResponseWriter).Flush()
}

func (l *lockedWriter) close() {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
}
