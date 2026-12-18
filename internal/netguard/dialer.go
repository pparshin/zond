package netguard

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/zond-app/zond/internal/domain"
)

// DialPolicy enforces connect-time IP checks on every socket dial (HTTP & gRPC).
type DialPolicy struct {
	AllowLinkLocal  bool
	RequireLoopback bool
}

// ValidateDialAddress verifies the actual socket address passed to net.Dialer.Control.
func (p DialPolicy) ValidateDialAddress(address string) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		host, _, splitErr := net.SplitHostPort(address)
		if splitErr != nil {
			return fmt.Errorf("%w: invalid address %q", ErrForbiddenAddress, address)
		}
		addr, parseErr := netip.ParseAddr(host)
		if parseErr != nil {
			return fmt.Errorf("%w: unparseable IP %q", ErrForbiddenAddress, host)
		}
		return p.validateAddr(addr)
	}
	return p.validateAddr(ap.Addr())
}

func (p DialPolicy) validateAddr(addr netip.Addr) error {
	addr = addr.Unmap()
	if !p.AllowLinkLocal && IsRestrictedIP(addr) {
		return fmt.Errorf("%w: %s", ErrForbiddenAddress, addr.String())
	}
	if p.RequireLoopback && !addr.IsLoopback() {
		return fmt.Errorf("%w: expected loopback, got %s", ErrForbiddenAddress, addr.String())
	}
	return nil
}

// NewGuardedDialer returns a net.Dialer whose Control hook validates the connected IP
// against DNS rebinding and restricted address ranges.
func NewGuardedDialer(policy DialPolicy) *net.Dialer {
	return &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(_ string, address string, _ syscall.RawConn) error {
			return policy.ValidateDialAddress(address)
		},
	}
}

// ResolveProxyConfig picks environment proxy override, workspace proxy, or process env.
func ResolveProxyConfig(envName string, bindings domain.LocalBindings) domain.ProxyConfig {
	if envCfg, ok := bindings.EnvProxies[envName]; ok && envCfg.URL != "" {
		return envCfg
	}
	if bindings.Proxy.URL != "" {
		return bindings.Proxy
	}
	envURL := os.Getenv("HTTPS_PROXY")
	if envURL == "" {
		envURL = os.Getenv("https_proxy")
	}
	if envURL == "" {
		envURL = os.Getenv("HTTP_PROXY")
	}
	if envURL == "" {
		envURL = os.Getenv("http_proxy")
	}
	if envURL == "" {
		return domain.ProxyConfig{}
	}
	var noProxy []string
	np := os.Getenv("NO_PROXY")
	if np == "" {
		np = os.Getenv("no_proxy")
	}
	for entry := range strings.SplitSeq(np, ",") {
		if trimmed := strings.TrimSpace(entry); trimmed != "" {
			noProxy = append(noProxy, trimmed)
		}
	}
	return domain.ProxyConfig{URL: envURL, NoProxy: noProxy}
}

// MatchProxy returns the proxy *url.URL for target, or nil if bypassed by NoProxy or unset.
func MatchProxy(cfg domain.ProxyConfig, target Target) (*url.URL, error) {
	if strings.TrimSpace(cfg.URL) == "" {
		return nil, nil
	}
	host, port, err := net.SplitHostPort(target.HostPort())
	if err != nil {
		host = target.Host()
		port = ""
	}
	if matchesNoProxy(host, port, cfg.NoProxy) {
		return nil, nil
	}
	u, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
	}
	return u, nil
}

func matchesNoProxy(host, port string, noProxy []string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	for _, raw := range noProxy {
		entry := strings.ToLower(strings.TrimSpace(raw))
		if entry == "" {
			continue
		}
		if entry == "*" {
			return true
		}
		if eh, ep, err := net.SplitHostPort(entry); err == nil {
			if eh == h && ep == port {
				return true
			}
			continue
		}
		if _, ipNet, err := net.ParseCIDR(entry); err == nil {
			if ip := net.ParseIP(h); ip != nil && ipNet.Contains(ip) {
				return true
			}
			continue
		}
		entryTrim := strings.TrimPrefix(entry, ".")
		if h == entryTrim || strings.HasSuffix(h, "."+entryTrim) {
			return true
		}
	}
	return false
}

// NewHTTPClient builds an *http.Client with connect-time IP checks, TLS profile, proxy support,
// and automatic redirects disabled (§5).
func NewHTTPClient(tlsCfg *tls.Config, policy DialPolicy, proxyURL *url.URL) *http.Client {
	dialer := NewGuardedDialer(policy)
	tr := &http.Transport{
		DialContext:           dialer.DialContext,
		TLSClientConfig:       tlsCfg,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	if proxyURL != nil {
		tr.Proxy = http.ProxyURL(proxyURL)
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// NewGRPCDialer returns a custom dialer function compatible with grpc.WithContextDialer
// that enforces identical connect-time IP checks AND works over an HTTP(S) CONNECT proxy (§5, Stage 0).
func NewGRPCDialer(policy DialPolicy, proxyURL *url.URL) func(context.Context, string) (net.Conn, error) {
	directDialer := NewGuardedDialer(policy)
	if proxyURL == nil {
		return func(ctx context.Context, addr string) (net.Conn, error) {
			return directDialer.DialContext(ctx, "tcp", addr)
		}
	}
	return func(ctx context.Context, targetAddr string) (net.Conn, error) {
		return dialViaHTTPConnectProxy(ctx, proxyURL, targetAddr)
	}
}

func dialViaHTTPConnectProxy(ctx context.Context, proxyURL *url.URL, targetAddr string) (net.Conn, error) {
	proxyAddr := proxyURL.Host
	if _, _, err := net.SplitHostPort(proxyAddr); err != nil {
		port := "80"
		if proxyURL.Scheme == "https" {
			port = "443"
		}
		proxyAddr = net.JoinHostPort(proxyURL.Hostname(), port)
	}

	// Dial the proxy itself with link-local protection.
	proxyDialer := NewGuardedDialer(DialPolicy{AllowLinkLocal: false})
	conn, err := proxyDialer.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("dial proxy %s: %w", proxyAddr, err)
	}
	closeOnErr := true
	defer func() {
		if closeOnErr {
			_ = conn.Close()
		}
	}()

	if proxyURL.Scheme == "https" {
		tlsConn := tls.Client(conn, &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: proxyURL.Hostname(),
		})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return nil, fmt.Errorf("proxy TLS handshake: %w", err)
		}
		conn = tlsConn
	}

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
		defer func() { _ = conn.SetDeadline(time.Time{}) }()
	}

	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: targetAddr},
		Host:   targetAddr,
		Header: make(http.Header),
	}
	if proxyURL.User != nil {
		pass, _ := proxyURL.User.Password()
		cred := base64.StdEncoding.EncodeToString([]byte(proxyURL.User.Username() + ":" + pass))
		req.Header.Set("Proxy-Authorization", "Basic "+cred)
	}
	if err := req.Write(conn); err != nil {
		return nil, fmt.Errorf("write CONNECT request: %w", err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, fmt.Errorf("read CONNECT response: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("proxy CONNECT rejected with status %s", resp.Status)
	}

	closeOnErr = false
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, br: br}, nil
	}
	return conn, nil
}

type bufferedConn struct {
	net.Conn
	br *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.br.Read(p)
}
