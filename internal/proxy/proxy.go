// Package proxy implements a small HTTP CONNECT proxy that enforces a
// hostname allowlist on outbound HTTPS requests from the agent
// subprocess. agentbox starts this proxy on a random localhost port,
// sets HTTP_PROXY/HTTPS_PROXY env vars on the agent + npm subprocesses,
// and so any HTTP-client library that respects standard proxy env vars
// (most modern SDKs and CLIs do) routes through here.
//
// Threat model: catches well-behaved HTTP traffic. An agent that opens
// raw sockets bypassing HTTP_PROXY would not be caught — that's defense
// in depth at the Docker network layer (cloud-metadata block via
// ExtraHosts; future iptables work in Phase 5.4 v2). The proxy does
// what proxies do well: reject CONNECT requests for non-allowlisted
// hosts.
//
// Hardening layers within the proxy itself:
//   - hostname allowlist (case-insensitive, trailing-dot normalized)
//   - hard deny-list for hostnames that should never be allowlisted
//     (localhost, loopback IPs) regardless of allowlist contents
//   - reject CONNECTs whose host is an IP literal — forces DNS, which
//     we then validate
//   - resolve hostname, reject if any resolved IP is in a
//     private/special range (RFC 1918, 169.254/16, ULA, loopback,
//     multicast, …); dial the resolved IP literal, not the hostname,
//     to defeat DNS rebinding between resolution and dial
//   - concurrency cap (semaphore) bounds in-flight tunnels
//   - read deadline on the CONNECT handshake bounds slowloris exposure
//
// Scope: HTTPS via CONNECT only (port 443). Plain HTTP forward proxying
// is intentionally rejected — modern HTTPS adoption makes this a
// reasonable simplification, and HTTP-only registries / APIs are rare
// enough that opting them in via ADDITIONAL_ALLOWED_HOSTS is the wrong
// answer (they should switch to HTTPS).
package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// hardDenyHosts is a static deny-list that overrides the AllowList.
// Defends against a fat-fingered ADDITIONAL_ALLOWED_HOSTS that names
// loopback or wildcard addresses — these never represent legitimate
// outbound destinations for the agent, so blocking them unconditionally
// is safer than trusting the allowlist contents.
//
// Note: IPv6 loopback is "::1" without brackets. The bracket form
// "[::1]" never reaches Allows because net.SplitHostPort strips
// brackets during host:port parsing (CONNECT [::1]:443 produces
// host="::1"), so a bracketed entry here would be unreachable.
// TestBracketedIPv6IsStrippedBeforeAllowlistLookup pins this
// invariant — if a future Go change ever stops stripping brackets,
// that test fails and points us back here.
var hardDenyHosts = map[string]struct{}{
	"localhost": {},
	"127.0.0.1": {},
	"0.0.0.0":   {},
	"::1":       {},
}

// AllowList is a set of allowed hostnames. Hostnames are matched exact
// (case-insensitive, trailing dot stripped); no wildcard / subdomain
// matching in v1.
//
// Immutable after construction — built once by NewAllowList, then read
// concurrently by per-request goroutines. The goroutine-spawn
// happens-before edge makes the lock-free reads safe. If a runtime
// reload feature is ever added, add synchronization at that point.
type AllowList struct {
	hosts    map[string]struct{}
	allowAll bool
}

// NewAllowList builds an AllowList from a slice. Duplicates are
// silently deduplicated; empty/whitespace-only entries are dropped.
// Entries are normalized the same way Allows normalizes lookups
// (lowercased, trimmed, trailing dot stripped).
func NewAllowList(hosts []string) *AllowList {
	a := &AllowList{hosts: make(map[string]struct{}, len(hosts))}
	for _, h := range hosts {
		h = normalizeHost(h)
		if h == "" {
			continue
		}
		a.hosts[h] = struct{}{}
	}
	return a
}

// NewAllowAllList builds an AllowList that admits any hostname EXCEPT the
// hard-deny set (loopback, etc.). It does NOT relax the proxy's other
// gates: IP-literal CONNECTs are still rejected and hostnames resolving to
// private/special IPs (RFC 1918, link-local/cloud-metadata, …) are still
// denied at dial time. Used for the trusted vendor phase, where pinning a
// complete package-registry/CDN allowlist for arbitrary projects is
// impractical.
func NewAllowAllList() *AllowList {
	return &AllowList{hosts: map[string]struct{}{}, allowAll: true}
}

// Allows reports whether the given host is permitted. Hard-deny hosts
// (loopback, etc.) are rejected regardless of mode; in allow-all mode any
// other host passes (the IP-literal and private-IP gates apply elsewhere in
// the request path); otherwise allowlist membership is required.
func (a *AllowList) Allows(host string) bool {
	host = normalizeHost(host)
	if _, denied := hardDenyHosts[host]; denied {
		return false
	}
	if a.allowAll {
		return true
	}
	_, ok := a.hosts[host]
	return ok
}

// normalizeHost lowercases, trims whitespace, and strips a single
// trailing dot. The trailing-dot trim handles fully-qualified domain
// names like "api.anthropic.com." (DNS root indicator) consistently.
func normalizeHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	return strings.TrimSuffix(h, ".")
}

// ipResolver is the minimal subset of net.Resolver the proxy uses.
// Defined here so tests can inject deterministic resolutions without
// hitting DNS.
type ipResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// Config configures Start. Zero values pick safe defaults.
type Config struct {
	// Logger receives allow/deny decisions. nil is allowed — silent.
	Logger io.Writer

	// BlockPrivateIPs, when true, rejects CONNECTs whose hostname
	// resolves to a private/loopback/link-local IP. Caller should set
	// this explicitly; the wrapper in cmd/agentbox/main.go reads
	// AGENTBOX_BLOCK_PRIVATE_IPS (default true).
	BlockPrivateIPs bool

	// MaxConcurrent caps in-flight tunnels. 0 picks DefaultMaxConcurrent.
	MaxConcurrent int

	// ConnectTimeout bounds how long a client has to send the CONNECT
	// request line + headers. 0 picks DefaultConnectTimeout. Slowloris
	// defense — a silent client occupies a concurrency slot for at most
	// this long.
	ConnectTimeout time.Duration

	// ResolveTimeout bounds DNS resolution per CONNECT. 0 picks
	// DefaultResolveTimeout.
	ResolveTimeout time.Duration

	// DialTimeout bounds the upstream TCP connect. 0 picks
	// DefaultDialTimeout. A bounded dial keeps a slot from being held
	// for OS-level TCP retry windows (10s+ on unreachable destinations).
	DialTimeout time.Duration

	// resolver is unexported and only set by tests. Production callers
	// get net.DefaultResolver via Start.
	resolver ipResolver

	// tunnelDrain is unexported and only set by tests. 0 picks
	// DefaultTunnelDrain.
	tunnelDrain time.Duration

	// dialPort is unexported and only set by tests: when non-empty,
	// tunnel dials this port instead of the CONNECT port (which the
	// port gate pins to 443), so a test upstream on a random port is
	// reachable. Never set in production.
	dialPort string
}

const (
	DefaultMaxConcurrent  = 100
	DefaultConnectTimeout = 10 * time.Second
	DefaultResolveTimeout = 5 * time.Second
	DefaultDialTimeout    = 10 * time.Second

	// DefaultTunnelDrain bounds how long a tunnel stays open after one
	// direction has ended. When the client finishes (e.g. a `go`
	// command exits), the upstream may keep its idle connection open
	// for minutes; without this bound the target→client copy blocks
	// and the tunnel's concurrency slot leaks until the upstream
	// closes. The other direction gets this long to finish on its own
	// (half-close: response still in flight), then both conns close.
	DefaultTunnelDrain = 2 * time.Second
)

// Server is the running CONNECT proxy. Close it when the agent
// subprocess exits so the listener releases.
type Server struct {
	listener        net.Listener
	allow           *AllowList
	logger          io.Writer
	blockPrivateIPs bool
	connectTimeout  time.Duration
	resolveTimeout  time.Duration
	dialTimeout     time.Duration
	resolver        ipResolver
	tunnelDrain     time.Duration
	dialPort        string
	sem             chan struct{} // semaphore for in-flight tunnels

	// deniedHosts is the dedup set of hostnames the proxy refused
	// because they weren't on the allowlist. Tracked so the agent run
	// can write an actionable list into /result.json — the user then
	// knows which hosts to add to ADDITIONAL_ALLOWED_HOSTS without
	// digging through stderr. Other deny categories (IP literal,
	// non-443 port, non-CONNECT method, private IP) are deliberately
	// NOT tracked here: those represent agent bugs / security-gate
	// violations rather than allowlist gaps, so surfacing them as
	// "add to allowlist" suggestions would be misleading. They still
	// appear in the proxy log for debugging.
	deniedMu    sync.Mutex
	deniedHosts map[string]struct{}
}

// Start binds a listener on 127.0.0.1:<random-port> and serves the
// proxy in a background goroutine.
func Start(allow *AllowList, cfg Config) (*Server, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("proxy listen failed: %w", err)
	}
	maxConc := cfg.MaxConcurrent
	if maxConc <= 0 {
		maxConc = DefaultMaxConcurrent
	}
	connectTimeout := cfg.ConnectTimeout
	if connectTimeout <= 0 {
		connectTimeout = DefaultConnectTimeout
	}
	resolveTimeout := cfg.ResolveTimeout
	if resolveTimeout <= 0 {
		resolveTimeout = DefaultResolveTimeout
	}
	dialTimeout := cfg.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = DefaultDialTimeout
	}
	resolver := cfg.resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	tunnelDrain := cfg.tunnelDrain
	if tunnelDrain <= 0 {
		tunnelDrain = DefaultTunnelDrain
	}
	s := &Server{
		listener:        l,
		allow:           allow,
		logger:          cfg.Logger,
		blockPrivateIPs: cfg.BlockPrivateIPs,
		connectTimeout:  connectTimeout,
		resolveTimeout:  resolveTimeout,
		dialTimeout:     dialTimeout,
		resolver:        resolver,
		tunnelDrain:     tunnelDrain,
		dialPort:        cfg.dialPort,
		sem:             make(chan struct{}, maxConc),
		deniedHosts:     make(map[string]struct{}),
	}
	go s.serve()
	return s, nil
}

// Addr returns the host:port the proxy is bound to. Use this to
// construct the HTTP_PROXY env var: "http://" + s.Addr().
func (s *Server) Addr() string {
	return s.listener.Addr().String()
}

// Close stops accepting new connections. In-flight tunnels close
// when either side ends (plus at most the tunnel drain window).
func (s *Server) Close() error {
	return s.listener.Close()
}

func (s *Server) serve() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return // listener closed; normal shutdown path
		}
		go s.handle(conn)
	}
}

func (s *Server) handle(client net.Conn) {
	defer client.Close()

	// Concurrency cap: try to acquire a slot non-blocking. If full,
	// reject with 503 — better to fail fast than queue clients up.
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	default:
		s.deny(client, http.StatusServiceUnavailable, "agentbox proxy: at capacity", "at-capacity")
		return
	}

	// Slowloris defense: bound how long the client gets to send the
	// CONNECT request line + headers. The deadline is cleared once the
	// request is parsed — a tunneled HTTPS conn can legitimately stall
	// mid-stream and we don't want to break it.
	_ = client.SetReadDeadline(time.Now().Add(s.connectTimeout))

	req, err := http.ReadRequest(bufio.NewReader(client))
	if err != nil {
		return
	}
	_ = client.SetReadDeadline(time.Time{})

	switch req.Method {
	case http.MethodConnect:
		s.handleConnect(client, req)
	case http.MethodGet, http.MethodHead, http.MethodPost,
		http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
		s.handleForwardHTTP(client, req)
	default:
		s.deny(client, http.StatusMethodNotAllowed,
			fmt.Sprintf("agentbox proxy: method %s to %q not supported", req.Method, req.URL.String()),
			fmt.Sprintf("method-not-allowed:%s", req.Method))
	}
}

// handleConnect tunnels HTTPS on port 443. Validates the target then
// hands off to tunnel() which resolves + dials + pipes bytes.
func (s *Server) handleConnect(client net.Conn, req *http.Request) {
	host, port, err := net.SplitHostPort(req.URL.Host)
	if err != nil {
		s.deny(client, http.StatusBadRequest, fmt.Sprintf("agentbox proxy: invalid host:port %q in CONNECT", req.URL.Host), "invalid-host")
		return
	}
	if port != "443" {
		s.deny(client, http.StatusForbidden, fmt.Sprintf("agentbox proxy: only port 443 allowed for CONNECT, got %s:%s", host, port), fmt.Sprintf("non-443-port:%s", host))
		return
	}
	// IP-literal CONNECTs are an SSRF/metadata-IP attack pattern. No
	// legitimate HTTP client uses literal IPs in a CONNECT — they use
	// hostnames, which we then resolve and validate. Closes the
	// "CONNECT 169.254.169.254:443" path even when DNS resolution
	// can't help us.
	if net.ParseIP(host) != nil {
		s.deny(client, http.StatusForbidden, fmt.Sprintf("agentbox proxy: IP-literal CONNECT not allowed, got %s", host), fmt.Sprintf("ip-literal:%s", host))
		return
	}
	if !s.allow.Allows(host) {
		s.recordAllowlistDeny(host)
		s.deny(client, http.StatusForbidden, fmt.Sprintf("agentbox proxy: host %q not in allowlist", host), fmt.Sprintf("denied:%s", host))
		return
	}
	s.tunnel(client, host, port)
}

// handleForwardHTTP forwards plain HTTP requests on port 80. Some Node
// tooling (vite-plugin-mkcert downloading the mkcert binary, install-time
// helpers fetching platform-specific blobs) does plain GET/HEAD against
// HTTP_PROXY rather than CONNECT-tunneled HTTPS. The defenses are the
// same as CONNECT — strict allowlist, IP-literal reject, private-IP
// block at dial time, dial-the-resolved-IP (DNS rebinding) — only the
// transport differs (we proxy the request/response instead of tunneling).
func (s *Server) handleForwardHTTP(client net.Conn, req *http.Request) {
	// Forward-proxy requests carry an absolute URL in the request line.
	// A relative URL (URL.Host == "") would be a request to us as an
	// origin — we don't serve content, just bounce it.
	if req.URL.Host == "" || req.URL.Scheme == "" {
		s.deny(client, http.StatusBadRequest,
			fmt.Sprintf("agentbox proxy: HTTP forward requires absolute URL in the request line; got %s with Host=%q path=%q", req.Method, req.Host, req.URL.RequestURI()),
			"invalid-request")
		return
	}
	if strings.ToLower(req.URL.Scheme) != "http" {
		// Common cause: axios (etc.) misconfigured to send the target URL
		// as a forward-GET instead of CONNECT for https targets — set
		// HTTPS_PROXY env, or proxy.protocol='https' in the client config.
		s.deny(client, http.StatusBadRequest,
			fmt.Sprintf("agentbox proxy: HTTPS via plain HTTP forward not supported (proxy is CONNECT-only for HTTPS); got %s %q — clients should send CONNECT for https targets", req.Method, req.URL.String()),
			fmt.Sprintf("non-http-scheme:%s", req.URL.Host))
		return
	}
	host, port, err := net.SplitHostPort(req.URL.Host)
	if err != nil {
		// No port → default to 80 (the HTTP default the URL would imply).
		host, port = req.URL.Host, "80"
	}
	if port != "80" {
		s.deny(client, http.StatusForbidden, fmt.Sprintf("agentbox proxy: only port 80 allowed for HTTP forward, got %s:%s", host, port), fmt.Sprintf("non-80-port:%s", host))
		return
	}
	if net.ParseIP(host) != nil {
		s.deny(client, http.StatusForbidden, fmt.Sprintf("agentbox proxy: IP-literal HTTP forward not allowed, got %s", host), fmt.Sprintf("ip-literal:%s", host))
		return
	}
	if !s.allow.Allows(host) {
		s.recordAllowlistDeny(host)
		s.deny(client, http.StatusForbidden, fmt.Sprintf("agentbox proxy: host %q not in allowlist", host), fmt.Sprintf("denied:%s", host))
		return
	}
	s.forwardHTTP(client, req, host, port)
}

// forwardHTTP resolves host, dials a non-private IP, and bridges the
// HTTP exchange between client and origin. Mirrors tunnel()'s defenses
// (resolve, private-IP filter, dial-the-IP) so DNS rebinding can't swap
// us mid-request and the agent can't reach a metadata IP via a CNAME.
// We don't parse the response — io.Copy is enough because the client
// already speaks HTTP/1.1 with whatever the origin sends back.
func (s *Server) forwardHTTP(client net.Conn, req *http.Request, host, port string) {
	ctx, cancel := context.WithTimeout(context.Background(), s.resolveTimeout)
	defer cancel()
	addrs, err := s.resolver.LookupIPAddr(ctx, host)
	if err != nil {
		s.deny(client, http.StatusBadGateway, fmt.Sprintf("agentbox proxy: resolve %s failed: %v", host, err), fmt.Sprintf("resolve-failed:%s", host))
		return
	}
	dialIP := s.pickDialIP(addrs)
	if dialIP == nil {
		s.deny(client, http.StatusForbidden, fmt.Sprintf("agentbox proxy: %s resolves only to private/special IPs", host), fmt.Sprintf("private-ip:%s", host))
		return
	}
	dialer := &net.Dialer{Timeout: s.dialTimeout}
	target, err := dialer.Dial("tcp", net.JoinHostPort(dialIP.String(), port))
	if err != nil {
		s.deny(client, http.StatusBadGateway, fmt.Sprintf("agentbox proxy: dial %s failed: %v", host, err), fmt.Sprintf("dial-failed:%s", host))
		return
	}
	defer target.Close()
	// Normalize the request for the origin server:
	//   - Clearing URL.Scheme/Host makes req.Write emit a path-only
	//     request line (the origin doesn't expect the absolute form).
	//   - RequestURI must be empty for client-side Write or it panics.
	//   - Hop-by-hop headers are forward-proxy etiquette per RFC 7230;
	//     leaking them past us would confuse the origin's keep-alive.
	//   - Forcing Connection: close means the origin closes after the
	//     response, which lets the io.Copy below unblock cleanly without
	//     parsing the response body / chunked framing ourselves.
	req.URL.Scheme = ""
	req.URL.Host = ""
	req.RequestURI = ""
	for _, h := range []string{"Proxy-Connection", "Proxy-Authorization", "Proxy-Authenticate"} {
		req.Header.Del(h)
	}
	req.Header.Set("Connection", "close")
	if err := req.Write(target); err != nil {
		return
	}
	_, _ = io.Copy(client, target)
}

// tunnel resolves the CONNECT target, validates the resolved IP against
// the private-IP deny-list (if enabled), and dials the IP literal — not
// the hostname. Dialing the IP defeats DNS rebinding: an attacker who
// returns a public IP at validation time and a private IP at dial time
// can't switch us, because we never re-resolve.
func (s *Server) tunnel(client net.Conn, host, port string) {
	ctx, cancel := context.WithTimeout(context.Background(), s.resolveTimeout)
	defer cancel()
	addrs, err := s.resolver.LookupIPAddr(ctx, host)
	if err != nil {
		s.deny(client, http.StatusBadGateway, fmt.Sprintf("agentbox proxy: resolve %s failed: %v", host, err), fmt.Sprintf("resolve-failed:%s", host))
		return
	}
	dialIP := s.pickDialIP(addrs)
	if dialIP == nil {
		s.deny(client, http.StatusForbidden, fmt.Sprintf("agentbox proxy: %s resolves only to private/special IPs", host), fmt.Sprintf("private-ip:%s", host))
		return
	}
	dialPort := port
	if s.dialPort != "" {
		dialPort = s.dialPort
	}
	dialer := &net.Dialer{Timeout: s.dialTimeout}
	target, err := dialer.Dial("tcp", net.JoinHostPort(dialIP.String(), dialPort))
	if err != nil {
		s.deny(client, http.StatusBadGateway, fmt.Sprintf("agentbox proxy: dial %s failed: %v", host, err), fmt.Sprintf("dial-failed:%s", host))
		return
	}
	defer target.Close()
	if _, err := client.Write([]byte("HTTP/1.1 200 OK\r\n\r\n")); err != nil {
		return
	}
	s.pipe(client, target)
}

// pipe shuttles bytes both ways between client and target and returns
// once the tunnel is over. The connection is opaque TLS to us (we never
// see plaintext); we just shuttle.
//
// The tunnel ends when EITHER direction ends, not when both do. Waiting
// for both leaked the caller's concurrency slot: after the client went
// away, the target→client copy stayed blocked on a read until the
// upstream closed its idle connection — minutes, for proxy.golang.org —
// so a burst of short-lived `go` commands filled every slot and later
// CONNECTs got 503 "at capacity".
//
// When one direction ends, its EOF is passed on with a half-close
// (CloseWrite) so the other peer sees end-of-stream, and the other
// direction gets s.tunnelDrain to finish on its own (an in-flight
// response after a client half-close still arrives). After that both
// conns are closed, which unblocks the remaining copy.
func (s *Server) pipe(client, target net.Conn) {
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		closeWrite(dst)
		done <- struct{}{}
	}
	go cp(target, client)
	go cp(client, target)

	<-done
	timer := time.AfterFunc(s.tunnelDrain, func() {
		_ = client.Close()
		_ = target.Close()
	})
	defer timer.Stop()
	<-done
}

// closeWrite half-closes c's write side when it supports that (TCP),
// signalling EOF to its peer while still allowing reads. Conns that
// can't half-close are closed outright.
func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

// pickDialIP returns the first resolved IP that is not on the
// private-IP deny-list, or nil if blockPrivateIPs is set and every
// resolved IP is denied. When blockPrivateIPs is false, returns the
// first IP unconditionally.
func (s *Server) pickDialIP(addrs []net.IPAddr) net.IP {
	for _, a := range addrs {
		if a.IP == nil {
			continue
		}
		if s.blockPrivateIPs && isPrivateOrSpecialIP(a.IP) {
			continue
		}
		return a.IP
	}
	return nil
}

// isPrivateOrSpecialIP reports whether ip is in any range that
// shouldn't be reachable from the agent: loopback, link-local
// (including AWS/Azure cloud metadata 169.254.169.254), RFC 1918
// private, ULA, multicast, unspecified, CGN (RFC 6598), and class-E
// reserved. Public DNS resolving an allowlisted hostname to one of
// these is the SSRF pattern this guard exists to close.
func isPrivateOrSpecialIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() ||
		ip.IsPrivate() {
		// IsPrivate covers RFC 1918 (v4) and ULA (v6).
		// IsLinkLocalUnicast covers 169.254/16 (v4) and fe80::/10 (v6).
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		// CGN 100.64.0.0/10 (RFC 6598). Not a stdlib helper.
		if v4[0] == 100 && (v4[1]&0xc0) == 64 {
			return true
		}
		// 240.0.0.0/4 reserved (former class E).
		if v4[0] >= 240 {
			return true
		}
	}
	return false
}

// recordAllowlistDeny adds host to the dedup set of allowlist-denied
// hostnames. Hostnames are normalized (lowercased, trimmed, trailing
// dot stripped) so the same host requested via different casing /
// fully-qualified-form variants collapses to one entry.
func (s *Server) recordAllowlistDeny(host string) {
	host = normalizeHost(host)
	if host == "" {
		return
	}
	s.deniedMu.Lock()
	defer s.deniedMu.Unlock()
	s.deniedHosts[host] = struct{}{}
}

// DeniedHosts returns a sorted snapshot of hostnames the proxy has
// refused due to allowlist mismatches over the lifetime of the
// Server. Sorted output is for deterministic logging / JSON
// serialization across runs.
func (s *Server) DeniedHosts() []string {
	s.deniedMu.Lock()
	defer s.deniedMu.Unlock()
	out := make([]string, 0, len(s.deniedHosts))
	for h := range s.deniedHosts {
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

func (s *Server) deny(client net.Conn, status int, msg, logTag string) {
	body := msg + "\n"
	resp := fmt.Sprintf(
		"HTTP/1.1 %d %s\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		status, http.StatusText(status), len(body), body,
	)
	_, _ = client.Write([]byte(resp))
	if s.logger != nil {
		fmt.Fprintf(s.logger, "[agentbox proxy] %s: %s\n", logTag, msg)
	}
}
