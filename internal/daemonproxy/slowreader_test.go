package daemonproxy_test

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// A caller that reads slowly over TLS holds a bounded amount in the service (qits-3605). The
// Java pipes this service replaced bounded only Netty's write queue, which missed the writes
// still waiting for another event loop, and filled the heap behind a busy one. Here nothing
// waits uncounted: httputil.ReverseProxy splices an upgrade with io.Copy, and each write to the
// caller's tls.Conn blocks until the kernel takes it, so a slow caller stalls the copy rather
// than queueing on the heap. What one stream holds in the process is the copy's 32 KiB buffer
// per direction, one TLS record and one WebSocket frame (at most maxTunnelWrite).
//
// The daemon floods; the caller reads about 4 MB/s over TLS for three seconds. The bound is on
// the live heap, which is where an uncounted queue would grow: it stays within a few MiB of what
// it was before the stream, while the daemon writes far more than that ahead of the caller. What
// the daemon wrote and the caller has not read is reported as well; it is mostly the kernel's
// socket buffers on the two loopback hops, which tune themselves to several MiB.
func TestContainerASlowTLSReaderHoldsABound(t *testing.T) {
	const bound = 4 << 20
	f := start(t)
	id := f.slot("")
	f.connect(id)
	mux := http.NewServeMux()
	f.env.Register(mux)
	secure := httptest.NewTLSServer(mux)
	t.Cleanup(secure.Close)

	dialer := net.Dialer{Timeout: 5 * time.Second, Control: func(_, _ string, c syscall.RawConn) error {
		var set error
		if err := c.Control(func(fd uintptr) {
			set = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 64<<10)
		}); err != nil {
			return err
		}
		return set
	}}
	conn, err := tls.DialWithDialer(&dialer, "tcp", secure.Listener.Addr().String(), &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	path := fmt.Sprintf("/workspaces/container/%d/terminal/commands/flood", id)
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n"+
		"Authorization: Bearer %s\r\n\r\n", path, f.system())
	in := bufio.NewReader(conn)
	res, err := http.ReadResponse(in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("%d %s", res.StatusCode, b)
	}

	buf := make([]byte, 16<<10)
	var received, maxHeld int64
	var maxGrowth uint64
	base := liveHeap()
	sample := time.Now()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if time.Since(sample) > 250*time.Millisecond {
			sample = time.Now()
			if live := liveHeap(); live > base {
				maxGrowth = max(maxGrowth, live-base)
			}
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, err := in.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		// Frame headers count as received, which only makes the held figure a little smaller.
		received += int64(n)
		maxHeld = max(maxHeld, f.pumped.Load()-received)
		time.Sleep(4 * time.Millisecond)
	}
	if received < 1<<20 {
		t.Errorf("the caller got only %d bytes", received)
	}
	if maxHeld < bound {
		t.Errorf("the daemon was only %d bytes ahead: the test did not press the pipe", maxHeld)
	}
	if maxGrowth > bound {
		t.Errorf("the live heap grew by %d bytes for a slow TLS reader, over %d", maxGrowth, bound)
	}
	t.Logf("received %d, daemon ahead by at most %d, live heap grew by at most %d", received, maxHeld, maxGrowth)
}

// liveHeap is the heap still referenced after a collection.
func liveHeap() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}
