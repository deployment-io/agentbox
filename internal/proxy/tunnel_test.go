package proxy

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"
)

// startRawUpstream starts a TCP server on 127.0.0.1 whose per-conn
// behaviour is handle. Accepted conns are closed at test cleanup only,
// so an upstream that never closes is the default.
func startRawUpstream(t *testing.T, handle func(net.Conn)) (host, port string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("upstream listen: %v", err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		_ = l.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			go handle(c)
		}
	}()
	h, p, _ := net.SplitHostPort(l.Addr().String())
	return h, p
}

// startTunnelProxy starts a proxy with one slot whose "example.com"
// tunnels land on the given upstream.
func startTunnelProxy(t *testing.T, upHost, upPort string, drain time.Duration) *Server {
	t.Helper()
	return startProxyForTest(t, NewAllowList([]string{"example.com"}), Config{
		MaxConcurrent:   1,
		BlockPrivateIPs: false,
		resolver: fakeResolver{
			"example.com": []net.IPAddr{{IP: net.ParseIP(upHost)}},
		},
		dialPort:    upPort,
		tunnelDrain: drain,
	})
}

// openTunnel CONNECTs through the proxy and returns the tunnel conn and
// a reader positioned after the 200 response. Fails unless the proxy
// answers 200.
func openTunnel(t *testing.T, proxyAddr string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	fmt.Fprintf(c, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read connect response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", resp.StatusCode)
	}
	return c, br
}

// connectStatus sends one CONNECT and returns the status, closing the
// conn afterwards.
func connectStatus(t *testing.T, proxyAddr string) int {
	t.Helper()
	c, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer c.Close()
	fmt.Fprintf(c, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("read connect response: %v", err)
	}
	return resp.StatusCode
}

// waitSlotFree polls until a fresh CONNECT is accepted (200) and
// returns how long that took. Fails if the slot is still held at
// deadline.
func waitSlotFree(t *testing.T, proxyAddr string, within time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	for {
		status := connectStatus(t, proxyAddr)
		if status == http.StatusOK {
			return time.Since(start)
		}
		if status != http.StatusServiceUnavailable {
			t.Fatalf("CONNECT status = %d, want 200 or 503", status)
		}
		if time.Since(start) > within {
			t.Fatalf("slot still held %v after the tunnel's client/upstream ended (503 at capacity)", within)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestTunnelSlotFreedWhenClientClosesAndUpstreamStaysOpen is the slot
// leak regression: the client finishes and closes, the upstream keeps
// its idle connection open forever (as proxy.golang.org does for
// minutes). The tunnel must end and free its slot within the
// production drain window, so with MaxConcurrent=1 the next CONNECT is
// accepted rather than refused "at capacity".
func TestTunnelSlotFreedWhenClientClosesAndUpstreamStaysOpen(t *testing.T) {
	upHost, upPort := startRawUpstream(t, func(c net.Conn) {
		// Echo one message, then stay open and silent forever.
		buf := make([]byte, 4)
		if _, err := io.ReadFull(c, buf); err != nil {
			return
		}
		_, _ = c.Write([]byte("pong"))
		// Drain until the proxy's EOF, then return WITHOUT closing:
		// the conn stays open until test cleanup.
		_, _ = io.Copy(io.Discard, c)
	})
	srv := startTunnelProxy(t, upHost, upPort, 0) // 0 = DefaultTunnelDrain

	c, br := openTunnel(t, srv.Addr())
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatalf("write through tunnel: %v", err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(br, got); err != nil || string(got) != "pong" {
		t.Fatalf("read through tunnel = %q, %v; want pong", got, err)
	}
	// Sanity: slot is held while the tunnel is live.
	if status := connectStatus(t, srv.Addr()); status != http.StatusServiceUnavailable {
		t.Fatalf("second CONNECT while tunnel live: status = %d, want 503", status)
	}

	_ = c.Close()
	took := waitSlotFree(t, srv.Addr(), DefaultTunnelDrain+time.Second)
	t.Logf("slot freed %v after client close", took)
}

// TestTunnelSlotFreedWhenUpstreamClosesFirst is the reverse: the
// upstream sends its data and closes, the client keeps its side open
// and idle. The client must see the data then EOF, and the slot must
// be freed within the drain window.
func TestTunnelSlotFreedWhenUpstreamClosesFirst(t *testing.T) {
	upHost, upPort := startRawUpstream(t, func(c net.Conn) {
		_, _ = c.Write([]byte("bye"))
		_ = c.Close()
	})
	const drain = 200 * time.Millisecond
	srv := startTunnelProxy(t, upHost, upPort, drain)

	c, br := openTunnel(t, srv.Addr())
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	data, err := io.ReadAll(br) // returns at EOF: the proxy passed the upstream's close on
	if err != nil {
		t.Fatalf("client read: %v (want EOF after upstream data)", err)
	}
	if string(data) != "bye" {
		t.Fatalf("client got %q, want bye", data)
	}
	// Client never closes c; the slot must still come back.
	waitSlotFree(t, srv.Addr(), drain+time.Second)
}

// TestTunnelHalfCloseStillDeliversResponse pins that ending the tunnel
// on the first finished direction does not cut off a response in
// flight: the client half-closes after its request, the upstream reads
// to EOF and only then replies. The reply must reach the client.
func TestTunnelHalfCloseStillDeliversResponse(t *testing.T) {
	upHost, upPort := startRawUpstream(t, func(c net.Conn) {
		req, _ := io.ReadAll(c) // until the client's half-close arrives
		time.Sleep(50 * time.Millisecond)
		_, _ = c.Write([]byte("got:" + string(req)))
		_ = c.Close()
	})
	srv := startTunnelProxy(t, upHost, upPort, 0)

	c, br := openTunnel(t, srv.Addr())
	if _, err := c.Write([]byte("req")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := c.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatalf("client CloseWrite: %v", err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	data, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("client read: %v", err)
	}
	if string(data) != "got:req" {
		t.Fatalf("client got %q, want got:req", data)
	}
	waitSlotFree(t, srv.Addr(), DefaultTunnelDrain+time.Second)
}
