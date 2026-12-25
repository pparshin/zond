package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/netguard"
	"github.com/zond-app/zond/internal/secrets"
	"github.com/zond-app/zond/internal/template"
)

const (
	defaultLoginTimeout  = 20 * time.Second
	maxLoginResponseSize = 2 * 1024 * 1024
	expirySkewMargin     = 5 * time.Second
)

// ResolveInput provides everything needed to resolve auth for a request.
type ResolveInput struct {
	WorkspaceID    string
	Environment    domain.Environment
	CollectionID   string // optional: falls back to Environment.CollectionAuth[CollectionID] when ProfileID is empty
	ProfileID      string // empty = collection auth override or Environment.DefaultAuthProfileID
	Protocol       domain.Protocol
	Bindings       domain.LocalBindings
	BaseVars       map[string]template.VarValue
	AllowLinkLocal bool
	ForceRefresh   bool
}

// ResolvedAuth holds the authentication header/metadata and runtime extracted variables.
type ResolvedAuth struct {
	CacheKey      string
	ProfileID     string
	HeaderName    string
	HeaderValue   string
	Token         string
	ExtractedVars map[string]template.VarValue
	UsedAuth      bool
}

type cachedSession struct {
	token     string
	vars      map[string]template.VarValue
	expiresAt time.Time
	hasExpiry bool
}

// Manager coordinates manual Bearer lookup and auto-login token caching with singleflight.
type Manager struct {
	mu           sync.RWMutex
	sessions     map[string]cachedSession
	group        singleflight.Group
	secretStore  secrets.Store
	clientPool   *netguard.ClientPool
	logger       *slog.Logger
	now          func() time.Time
	loginTimeout time.Duration
}

// Option configures an auth Manager.
type Option func(*Manager)

// WithLogger sets the structured logger for Manager.
func WithLogger(logger *slog.Logger) Option {
	return func(m *Manager) {
		if logger != nil {
			m.logger = logger
		}
	}
}

// WithClock overrides the clock used for token expiration checks (useful in tests).
func WithClock(now func() time.Time) Option {
	return func(m *Manager) {
		if now != nil {
			m.now = now
		}
	}
}

// WithLoginTimeout sets the timeout for detached auto-login HTTP calls.
func WithLoginTimeout(d time.Duration) Option {
	return func(m *Manager) {
		if d > 0 {
			m.loginTimeout = d
		}
	}
}

// NewManager creates an auth Manager, validating required dependencies.
func NewManager(secretStore secrets.Store, clientPool *netguard.ClientPool, opts ...Option) (*Manager, error) {
	if secretStore == nil {
		return nil, errors.New("auth manager: nil secret store")
	}
	if clientPool == nil {
		return nil, errors.New("auth manager: nil client pool")
	}
	m := &Manager{
		sessions:     make(map[string]cachedSession),
		secretStore:  secretStore,
		clientPool:   clientPool,
		logger:       slog.Default(),
		now:          time.Now,
		loginTimeout: defaultLoginTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m, nil
}

// Resolve finds the effective auth profile and returns the ready header + extracted variables.
func (m *Manager) Resolve(ctx context.Context, in ResolveInput) (ResolvedAuth, error) {
	profile, ok := findProfile(in.Environment, in.CollectionID, in.ProfileID)
	if !ok || profile.Mode == "" || profile.Mode == domain.AuthModeNone {
		return ResolvedAuth{}, nil
	}

	headerName, prefix := effectiveHeaderAndPrefix(profile, in.Protocol)

	switch profile.Mode {
	case domain.AuthModeBearer:
		if profile.BearerSecret == "" {
			return ResolvedAuth{}, errors.New("bearer auth profile missing secret variable name")
		}
		tok, err := m.secretStore.Get(in.WorkspaceID, in.Environment.Name, profile.BearerSecret)
		if err != nil {
			return ResolvedAuth{}, fmt.Errorf("load bearer token secret %q: %w", profile.BearerSecret, err)
		}
		if strings.TrimSpace(tok) == "" {
			return ResolvedAuth{}, fmt.Errorf("bearer token secret %q is empty", profile.BearerSecret)
		}
		return ResolvedAuth{
			ProfileID:   profile.ID,
			HeaderName:  headerName,
			HeaderValue: prefix + tok,
			Token:       tok,
			UsedAuth:    true,
		}, nil

	case domain.AuthModeAutoLogin:
		if profile.Login == nil {
			return ResolvedAuth{}, errors.New("auto-login profile missing login configuration")
		}
		cacheKey := buildSessionKey(in.WorkspaceID, in.Environment.Name, profile)

		if in.ForceRefresh {
			m.mu.Lock()
			delete(m.sessions, cacheKey)
			m.mu.Unlock()
		} else if sess, ok := m.getValidSession(cacheKey); ok {
			return ResolvedAuth{
				CacheKey:      cacheKey,
				ProfileID:     profile.ID,
				HeaderName:    headerName,
				HeaderValue:   prefix + sess.token,
				Token:         sess.token,
				ExtractedVars: cloneVarMap(sess.vars),
				UsedAuth:      true,
			}, nil
		}

		// Execute login inside singleflight with a detached context so cancelling the
		// first caller does not abort login for concurrent callers (§5).
		ch := m.group.DoChan(cacheKey, func() (any, error) {
			if !in.ForceRefresh {
				if sess, ok := m.getValidSession(cacheKey); ok {
					return sess, nil
				}
			}
			loginCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.loginTimeout)
			defer cancel()

			sess, err := m.performLogin(loginCtx, in, profile)
			if err != nil {
				return nil, err
			}
			m.mu.Lock()
			m.sessions[cacheKey] = sess
			m.mu.Unlock()
			return sess, nil
		})

		select {
		case <-ctx.Done():
			return ResolvedAuth{}, ctx.Err()
		case res := <-ch:
			if res.Err != nil {
				return ResolvedAuth{}, res.Err
			}
			sess, ok := res.Val.(cachedSession)
			if !ok {
				return ResolvedAuth{}, errors.New("unexpected login session result type")
			}
			return ResolvedAuth{
				CacheKey:      cacheKey,
				ProfileID:     profile.ID,
				HeaderName:    headerName,
				HeaderValue:   prefix + sess.token,
				Token:         sess.token,
				ExtractedVars: cloneVarMap(sess.vars),
				UsedAuth:      true,
			}, nil
		}

	default:
		return ResolvedAuth{}, fmt.Errorf("unsupported auth mode %q", profile.Mode)
	}
}

// GetCachedVars returns any currently valid runtime variables extracted by auto-login
// for the given environment and profile without triggering a network login.
func (m *Manager) GetCachedVars(workspaceID string, env domain.Environment, profileID string) map[string]template.VarValue {
	profile, ok := findProfile(env, "", profileID)
	if !ok || profile.Mode != domain.AuthModeAutoLogin {
		return nil
	}
	cacheKey := buildSessionKey(workspaceID, env.Name, profile)
	sess, ok := m.getValidSession(cacheKey)
	if !ok {
		return nil
	}
	return cloneVarMap(sess.vars)
}

// InvalidateToken marks the cached token invalid if it matches usedToken (called on 401/Unauthenticated).
func (m *Manager) InvalidateToken(cacheKey, usedToken string) {
	if cacheKey == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if sess, ok := m.sessions[cacheKey]; ok {
		if usedToken == "" || sess.token == usedToken {
			delete(m.sessions, cacheKey)
		}
	}
}

// InvalidateEnvironment clears all cached tokens for an environment (called on settings/secret change).
func (m *Manager) InvalidateEnvironment(workspaceID, envName string) {
	prefix := workspaceID + "|" + envName + "|"
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.sessions {
		if strings.HasPrefix(k, prefix) {
			delete(m.sessions, k)
		}
	}
	if len(m.sessions) == 0 {
		m.sessions = make(map[string]cachedSession)
	}
}

// Clear removes all cached tokens from memory.
func (m *Manager) Clear() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions = make(map[string]cachedSession)
}

func (m *Manager) getValidSession(cacheKey string) (cachedSession, bool) {
	m.mu.RLock()
	sess, ok := m.sessions[cacheKey]
	m.mu.RUnlock()
	if !ok {
		return cachedSession{}, false
	}
	if sess.hasExpiry && !m.now().Before(sess.expiresAt) {
		m.mu.Lock()
		if cur, exists := m.sessions[cacheKey]; exists && cur.hasExpiry && !m.now().Before(cur.expiresAt) {
			delete(m.sessions, cacheKey)
		}
		m.mu.Unlock()
		return cachedSession{}, false
	}
	return sess, true
}

func (m *Manager) performLogin(ctx context.Context, in ResolveInput, profile domain.AuthProfile) (cachedSession, error) {
	cfg := profile.Login
	method := strings.ToUpper(strings.TrimSpace(cfg.Method))
	if method == "" {
		method = http.MethodPost
	}

	scope := template.NewScope(in.BaseVars)

	urlRes, err := scope.Expand(cfg.URL)
	if err != nil {
		return cachedSession{}, fmt.Errorf("expand login URL: %w", err)
	}
	usedSecrets := urlRes.UsedSecrets

	target, err := netguard.ParseHTTPTarget(urlRes.Value)
	if err != nil {
		return cachedSession{}, fmt.Errorf("invalid login URL: %w", err)
	}

	var bodyReader io.Reader
	var contentType string
	switch cfg.BodyMode {
	case domain.BodyModeForm:
		form := url.Values{}
		for _, f := range cfg.FormFields {
			if !f.Enabled {
				continue
			}
			kRes, err := scope.Expand(f.Key)
			if err != nil {
				return cachedSession{}, fmt.Errorf("expand login form key: %w", err)
			}
			vRes, err := scope.Expand(f.Value)
			if err != nil {
				return cachedSession{}, fmt.Errorf("expand login form value: %w", err)
			}
			usedSecrets = usedSecrets || kRes.UsedSecrets || vRes.UsedSecrets
			form.Add(kRes.Value, vRes.Value)
		}
		bodyReader = strings.NewReader(form.Encode())
		contentType = "application/x-www-form-urlencoded"
	case domain.BodyModeJSON, "":
		if strings.TrimSpace(cfg.Body) != "" {
			bRes, err := scope.ExpandJSON(cfg.Body)
			if err != nil {
				return cachedSession{}, fmt.Errorf("expand login JSON body: %w", err)
			}
			usedSecrets = usedSecrets || bRes.UsedSecrets
			bodyReader = strings.NewReader(bRes.Value)
			contentType = "application/json"
		}
	default:
		bRes, err := scope.Expand(cfg.Body)
		if err != nil {
			return cachedSession{}, fmt.Errorf("expand login body: %w", err)
		}
		usedSecrets = usedSecrets || bRes.UsedSecrets
		bodyReader = strings.NewReader(bRes.Value)
	}

	expandedHeaders := make([]domain.KeyValue, 0, len(cfg.Headers))
	for _, h := range cfg.Headers {
		if !h.Enabled || strings.TrimSpace(h.Key) == "" {
			continue
		}
		kRes, err := scope.ExpandHeader(h.Key)
		if err != nil {
			return cachedSession{}, fmt.Errorf("expand login header name: %w", err)
		}
		vRes, err := scope.ExpandHeader(h.Value)
		if err != nil {
			return cachedSession{}, fmt.Errorf("expand login header value: %w", err)
		}
		usedSecrets = usedSecrets || kRes.UsedSecrets || vRes.UsedSecrets
		expandedHeaders = append(expandedHeaders, domain.KeyValue{Key: kRes.Value, Value: vRes.Value, Enabled: true})
	}

	// Check proxy & trusted recipient policy BEFORE sending credentials.
	proxyCfg := netguard.ResolveProxyConfig(in.Environment.Name, in.Bindings)
	proxyURL, err := netguard.MatchProxy(proxyCfg, target)
	if err != nil {
		return cachedSession{}, fmt.Errorf("resolve login proxy: %w", err)
	}
	policy, err := netguard.CheckRequestPolicy(ctx, netguard.PolicyInput{
		Environment:    in.Environment.Name,
		Target:         target,
		HasSecrets:     usedSecrets,
		AllowLinkLocal: in.AllowLinkLocal,
		ViaProxy:       proxyURL != nil,
		Bindings:       in.Bindings,
	})
	if err != nil {
		return cachedSession{}, err
	}

	tlsProfile := netguard.EffectiveTLSProfile(in.Environment, target)
	if target.IsPlaintext() {
		tlsProfile = domain.TLSProfileRef{Mode: domain.TLSModePlaintext}
	}
	client, _, err := m.clientPool.Get(netguard.ClientOptions{
		WorkspaceID: in.WorkspaceID,
		Environment: in.Environment.Name,
		ServerName:  target.Host(),
		TLSProfile:  tlsProfile,
		Bindings:    in.Bindings,
		SecretStore: m.secretStore,
		Policy:      policy,
		ProxyURL:    proxyURL,
	})
	if err != nil {
		return cachedSession{}, fmt.Errorf("build login HTTP client: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, method, urlRes.Value, bodyReader)
	if err != nil {
		return cachedSession{}, fmt.Errorf("create login request: %w", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for _, h := range expandedHeaders {
		req.Header.Add(h.Key, h.Value)
	}

	m.logger.Info("executing auto-login", "env", in.Environment.Name, "profile", profile.ID, "host", target.HostPort())

	resp, err := client.Do(req)
	if err != nil {
		return cachedSession{}, fmt.Errorf("login request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxLoginResponseSize+1))
	if err != nil {
		return cachedSession{}, fmt.Errorf("read login response: %w", err)
	}
	if int64(len(rawResp)) > maxLoginResponseSize {
		return cachedSession{}, errors.New("login response exceeds maximum allowed size")
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return cachedSession{}, fmt.Errorf("login failed with HTTP status %d", resp.StatusCode)
	}

	doc, err := ParseJSONDocument(rawResp)
	if err != nil {
		return cachedSession{}, fmt.Errorf("login response is not valid JSON: %w", err)
	}

	extracted := make(map[string]template.VarValue, len(cfg.Extractions))
	for _, ex := range cfg.Extractions {
		if strings.TrimSpace(ex.Variable) == "" || strings.TrimSpace(ex.JSONPointer) == "" {
			continue
		}
		val, err := ExtractJSONPointer(doc, ex.JSONPointer)
		if err != nil {
			return cachedSession{}, fmt.Errorf("extract login variable %q (%s): %w", ex.Variable, ex.JSONPointer, err)
		}
		strVal, err := ValueToString(val)
		if err != nil {
			return cachedSession{}, fmt.Errorf("stringify login variable %q: %w", ex.Variable, err)
		}
		// Extracted values are secret by default (§5).
		extracted[ex.Variable] = template.VarValue{
			Value:  strVal,
			Secret: true,
		}
	}

	tokenVar := cfg.TokenVar
	if tokenVar == "" && len(cfg.Extractions) > 0 {
		tokenVar = cfg.Extractions[0].Variable
	}
	tokEntry, ok := extracted[tokenVar]
	if !ok || strings.TrimSpace(tokEntry.Value) == "" {
		return cachedSession{}, fmt.Errorf("login did not yield a non-empty token for variable %q", tokenVar)
	}

	var expiresAt time.Time
	hasExpiry := false
	if cfg.ExpiresInPtr != "" {
		if rawTTL, err := ExtractJSONPointer(doc, cfg.ExpiresInPtr); err == nil {
			if ttlStr, err := ValueToString(rawTTL); err == nil {
				if secs, err := strconv.ParseFloat(strings.TrimSpace(ttlStr), 64); err == nil && secs > 0 {
					dur := time.Duration(secs * float64(time.Second))
					if dur > expirySkewMargin {
						dur -= expirySkewMargin
					}
					expiresAt = m.now().Add(dur)
					hasExpiry = true
				}
			}
		}
	}
	if !hasExpiry && cfg.FallbackTTLSecs > 0 {
		dur := time.Duration(cfg.FallbackTTLSecs) * time.Second
		if dur > expirySkewMargin {
			dur -= expirySkewMargin
		}
		expiresAt = m.now().Add(dur)
		hasExpiry = true
	}

	return cachedSession{
		token:     tokEntry.Value,
		vars:      extracted,
		expiresAt: expiresAt,
		hasExpiry: hasExpiry,
	}, nil
}

func findProfile(env domain.Environment, collectionID, overrideID string) (domain.AuthProfile, bool) {
	targetID := strings.TrimSpace(overrideID)
	if targetID == "" && collectionID != "" {
		targetID = strings.TrimSpace(env.CollectionAuth[collectionID])
	}
	if targetID == "" {
		targetID = env.DefaultAuthProfileID
	}
	if targetID == "" || targetID == "none" {
		return domain.AuthProfile{}, false
	}
	for _, p := range env.AuthProfiles {
		if p.ID == targetID {
			return p, true
		}
	}
	return domain.AuthProfile{}, false
}

func effectiveHeaderAndPrefix(profile domain.AuthProfile, proto domain.Protocol) (headerName, prefix string) {
	rawHeader := strings.TrimSpace(profile.HeaderName)
	headerName = rawHeader
	if headerName == "" {
		headerName = "Authorization"
	}
	if proto == domain.ProtocolGRPC {
		headerName = strings.ToLower(headerName)
	}

	// Default prefix is "Bearer " when HeaderName is default and HeaderPrefix is unset.
	// If user configured a custom header name with empty prefix, keep empty prefix (e.g. X-Auth-Token).
	if p := normalizeHeaderPrefix(profile.HeaderPrefix); p != "" {
		prefix = p
	} else if rawHeader == "" {
		prefix = "Bearer "
	}
	return headerName, prefix
}

// normalizeHeaderPrefix ensures scheme-style prefixes (e.g. "Bearer", "Token")
// are separated from the token by a single space, while preserving delimiter
// prefixes that concatenate directly (e.g. "token=", "key:", "sk_", "pat-", "v1/")
// and avoiding duplicate spaces when the user already included a trailing space.
func normalizeHeaderPrefix(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if raw[len(raw)-1] == ' ' || raw[len(raw)-1] == '\t' {
		return trimmed + " "
	}
	switch trimmed[len(trimmed)-1] {
	case '=', ':', '/', '_', '-':
		return trimmed
	default:
		return trimmed + " "
	}
}

func buildSessionKey(workspaceID, envName string, profile domain.AuthProfile) string {
	b, _ := json.Marshal(profile)
	sum := sha256.Sum256(b)
	return fmt.Sprintf("%s|%s|%s|%s", workspaceID, envName, profile.ID, hex.EncodeToString(sum[:8]))
}

func cloneVarMap(src map[string]template.VarValue) map[string]template.VarValue {
	if len(src) == 0 {
		return nil
	}
	return maps.Clone(src)
}
