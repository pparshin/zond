package netguard

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"sync"

	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/secrets"
)

// ClientPool caches and reuses *http.Client instances per environment, TLS profile,
// dial policy, and proxy configuration.
type ClientPool struct {
	mu      sync.Mutex
	clients map[string]*cachedClient
}

type cachedClient struct {
	client   *http.Client
	insecure bool
}

// NewClientPool creates an empty ClientPool.
func NewClientPool() *ClientPool {
	return &ClientPool{
		clients: make(map[string]*cachedClient),
	}
}

// ClientOptions specifies parameters for retrieving a pooled *http.Client.
type ClientOptions struct {
	WorkspaceID string
	Environment string
	ServerName  string
	TLSProfile  domain.TLSProfileRef
	Bindings    domain.LocalBindings
	SecretStore secrets.Store
	Policy      DialPolicy
	ProxyURL    *url.URL
}

// Get returns a reusable *http.Client matching the environment, TLS profile, dial policy, and proxy.
func (p *ClientPool) Get(opts ClientOptions) (*http.Client, bool, error) {
	key := buildPoolKey(opts)

	p.mu.Lock()
	if existing, ok := p.clients[key]; ok {
		p.mu.Unlock()
		return existing.client, existing.insecure, nil
	}
	p.mu.Unlock()

	tlsRes, err := BuildTLSConfig(TLSConfigInput{
		Profile:     opts.TLSProfile,
		Bindings:    opts.Bindings,
		SecretStore: opts.SecretStore,
		WorkspaceID: opts.WorkspaceID,
		Environment: opts.Environment,
		ServerName:  opts.ServerName,
	})
	if err != nil {
		return nil, false, err
	}
	client := NewHTTPClient(tlsRes.Config, opts.Policy, opts.ProxyURL)

	p.mu.Lock()
	defer p.mu.Unlock()
	if existing, ok := p.clients[key]; ok {
		if tr, ok := client.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
		return existing.client, existing.insecure, nil
	}
	p.clients[key] = &cachedClient{client: client, insecure: tlsRes.Insecure}
	return client, tlsRes.Insecure, nil
}

// InvalidateAll closes idle connections and clears cached clients (e.g., on settings/TLS change or shutdown).
func (p *ClientPool) InvalidateAll() {
	p.mu.Lock()
	old := p.clients
	p.clients = make(map[string]*cachedClient)
	p.mu.Unlock()

	for _, c := range old {
		if tr, ok := c.client.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	}
}

func buildPoolKey(opts ClientOptions) string {
	h := sha256.New()
	proxyStr := ""
	if opts.ProxyURL != nil {
		proxyStr = opts.ProxyURL.String()
	}
	_, _ = fmt.Fprintf(h, "%s|%s|%s|%s|%s|%s|%s|%t|%t|%s",
		opts.WorkspaceID,
		opts.Environment,
		opts.ServerName,
		opts.TLSProfile.Mode,
		opts.Bindings.FilePaths[opts.TLSProfile.CABindingID],
		opts.Bindings.FilePaths[opts.TLSProfile.ClientCertBindID],
		opts.Bindings.FilePaths[opts.TLSProfile.ClientKeyBindID],
		opts.Policy.AllowLinkLocal,
		opts.Policy.RequireLoopback,
		proxyStr,
	)
	return hex.EncodeToString(h.Sum(nil))
}
