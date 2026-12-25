package auth

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/netguard"
	"github.com/zond-app/zond/internal/secrets"
	"github.com/zond-app/zond/internal/template"
)

func TestExtractJSONPointer(t *testing.T) {
	raw := []byte(`{
		"access_token": "flat-tok",
		"data": {
			"access_token": "nested-tok",
			"user": { "id": 9007199254740993123 },
			"a/b": { "c~d": "escaped-ok" },
			"items": ["first", "second"]
		}
	}`)
	doc, err := ParseJSONDocument(raw)
	if err != nil {
		t.Fatalf("parse json: %v", err)
	}

	tests := []struct {
		ptr     string
		want    string
		wantErr bool
	}{
		{ptr: "/access_token", want: "flat-tok"},
		{ptr: "/data/access_token", want: "nested-tok"},
		{ptr: "/data/user/id", want: "9007199254740993123"},
		{ptr: "/data/a~1b/c~0d", want: "escaped-ok"},
		{ptr: "/data/items/1", want: "second"},
		{ptr: "/data/missing", wantErr: true},
		{ptr: "no-leading-slash", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.ptr, func(t *testing.T) {
			val, err := ExtractJSONPointer(doc, tc.ptr)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for pointer %q", tc.ptr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			got, err := ValueToString(val)
			if err != nil {
				t.Fatalf("ValueToString: %v", err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAutoLoginSingleflightExpiryAndNoSecretLeak(t *testing.T) {
	var loginCalls atomic.Int32
	var failNext atomic.Bool
	secretPassword := "UNIQUE_TEST_SECRET_PASSWORD_9911"
	issuedToken := "UNIQUE_TEST_ISSUED_TOKEN_8822"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loginCalls.Add(1)
		time.Sleep(40 * time.Millisecond)
		if failNext.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"bad credentials"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"access_token":"` + issuedToken + `","user":{"id":424242},"expires_in":10}}`))
	}))
	defer srv.Close()

	target, err := netguard.ParseHTTPTarget(srv.URL)
	if err != nil {
		t.Fatalf("parse target: %v", err)
	}
	hostPort := target.HostPort()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	secStore := secrets.NewMemoryStore()
	_ = secStore.Set("ws1", "dev", "password", secretPassword)

	pool := netguard.NewClientPool()
	defer pool.InvalidateAll()

	now := time.Now()
	var nowMu sync.Mutex
	mgr, err := NewManager(secStore, pool, WithLogger(logger), WithClock(func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	env := domain.Environment{
		Name:                 "dev",
		DefaultAuthProfileID: "p1",
		TLSProfile:           domain.TLSProfileRef{Mode: domain.TLSModePlaintext},
		AuthProfiles: []domain.AuthProfile{
			{
				ID:           "p1",
				Name:         "Auto",
				Mode:         domain.AuthModeAutoLogin,
				HeaderName:   "X-Auth-Token",
				HeaderPrefix: "",
				Login: &domain.AutoLoginConfig{
					Method:   "POST",
					URL:      srv.URL,
					BodyMode: domain.BodyModeJSON,
					Body:     `{"password":"{{password}}"}`,
					Extractions: []domain.JSONExtract{
						{Variable: "access_token", JSONPointer: "/data/access_token", Secret: true},
						{Variable: "userID", JSONPointer: "/data/user/id", Secret: true},
					},
					TokenVar:     "access_token",
					ExpiresInPtr: "/data/expires_in",
				},
			},
		},
	}

	baseVars := map[string]template.VarValue{
		"password": {Value: secretPassword, Secret: true},
	}

	// 1. Untrusted loopback host must return TrustRequiredError BEFORE dialing.
	_, err = mgr.Resolve(t.Context(), ResolveInput{
		WorkspaceID: "ws1",
		Environment: env,
		Protocol:    domain.ProtocolHTTP,
		Bindings:    domain.LocalBindings{},
		BaseVars:    baseVars,
	})
	if _, ok := errors.AsType[*netguard.TrustRequiredError](err); !ok {
		t.Fatalf("expected TrustRequiredError for untrusted login host, got %v", err)
	}
	if loginCalls.Load() != 0 {
		t.Fatalf("expected 0 login calls before trust approval, got %d", loginCalls.Load())
	}

	trustedBindings := domain.LocalBindings{
		TrustedRecipients: []domain.TrustedRecipient{
			{Environment: "dev", HostPort: hostPort, AllowPlaintext: true},
		},
	}

	// 2. Parallel callers share ONE login call via singleflight; cancelling first caller
	// must NOT cancel login for remaining callers (§5).
	const workers = 6
	var wg sync.WaitGroup
	results := make([]ResolvedAuth, workers)
	errs := make([]error, workers)

	firstCtx, cancelFirst := context.WithCancel(t.Context())
	defer cancelFirst()
	for i := range workers {
		wg.Go(func() {
			ctx := t.Context()
			if i == 0 {
				ctx = firstCtx
				go func() {
					time.Sleep(5 * time.Millisecond)
					cancelFirst()
				}()
			}
			results[i], errs[i] = mgr.Resolve(ctx, ResolveInput{
				WorkspaceID: "ws1",
				Environment: env,
				Protocol:    domain.ProtocolHTTP,
				Bindings:    trustedBindings,
				BaseVars:    baseVars,
			})
		})
	}
	wg.Wait()

	if loginCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 singleflight login call, got %d", loginCalls.Load())
	}
	for i := 1; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if results[i].HeaderName != "X-Auth-Token" || results[i].HeaderValue != issuedToken {
			t.Errorf("worker %d got header %s: %s", i, results[i].HeaderName, results[i].HeaderValue)
		}
		if results[i].ExtractedVars["userID"].Value != "424242" {
			t.Errorf("worker %d missing extracted userID, got %+v", i, results[i].ExtractedVars)
		}
	}

	// 3. Advance clock past TTL -> triggers fresh login.
	nowMu.Lock()
	now = now.Add(15 * time.Second)
	nowMu.Unlock()
	if _, err := mgr.Resolve(t.Context(), ResolveInput{
		WorkspaceID: "ws1",
		Environment: env,
		Protocol:    domain.ProtocolHTTP,
		Bindings:    trustedBindings,
		BaseVars:    baseVars,
	}); err != nil {
		t.Fatalf("resolve after expiry: %v", err)
	}
	if loginCalls.Load() != 2 {
		t.Fatalf("expected 2 login calls after TTL expiry, got %d", loginCalls.Load())
	}

	// 4. Error login must fail cleanly and NEVER leak secrets into logs (§7).
	failNext.Store(true)
	mgr.InvalidateEnvironment("ws1", "dev")
	if _, err := mgr.Resolve(t.Context(), ResolveInput{
		WorkspaceID: "ws1",
		Environment: env,
		Protocol:    domain.ProtocolHTTP,
		Bindings:    trustedBindings,
		BaseVars:    baseVars,
	}); err == nil {
		t.Fatal("expected error on 401 login")
	}

	logs := logBuf.String()
	if strings.Contains(logs, secretPassword) || strings.Contains(logs, issuedToken) {
		t.Fatalf("secret leaked into logs: %s", logs)
	}
}

func TestResolveCollectionAuthPrecedence(t *testing.T) {
	secStore := secrets.NewMemoryStore()
	_ = secStore.Set("ws1", "dev", "default_tok", "DEFAULT_TOKEN")
	_ = secStore.Set("ws1", "dev", "admin_tok", "ADMIN_TOKEN")
	_ = secStore.Set("ws1", "dev", "req_tok", "REQ_TOKEN")

	pool := netguard.NewClientPool()
	defer pool.InvalidateAll()

	mgr, err := NewManager(secStore, pool)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	env := domain.Environment{
		Name:                 "dev",
		DefaultAuthProfileID: "p_default",
		CollectionAuth: map[string]string{
			"col_admin":  "p_admin",
			"col_public": "none",
		},
		AuthProfiles: []domain.AuthProfile{
			{ID: "p_default", Name: "Default", Mode: domain.AuthModeBearer, BearerSecret: "default_tok"},
			{ID: "p_admin", Name: "Admin", Mode: domain.AuthModeBearer, BearerSecret: "admin_tok"},
			{ID: "p_req", Name: "Req", Mode: domain.AuthModeBearer, BearerSecret: "req_tok"},
		},
	}

	tests := []struct {
		name      string
		colID     string
		profileID string
		wantUsed  bool
		wantTok   string
	}{
		{name: "inherit env default", colID: "col_other", wantUsed: true, wantTok: "DEFAULT_TOKEN"},
		{name: "collection override beats env default", colID: "col_admin", wantUsed: true, wantTok: "ADMIN_TOKEN"},
		{name: "collection none disables env default", colID: "col_public", wantUsed: false},
		{name: "explicit request profile beats collection override", colID: "col_admin", profileID: "p_req", wantUsed: true, wantTok: "REQ_TOKEN"},
		{name: "explicit request none beats collection override", colID: "col_admin", profileID: "none", wantUsed: false},
		{name: "explicit request profile beats collection none", colID: "col_public", profileID: "p_admin", wantUsed: true, wantTok: "ADMIN_TOKEN"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := mgr.Resolve(t.Context(), ResolveInput{
				WorkspaceID:  "ws1",
				Environment:  env,
				CollectionID: tc.colID,
				ProfileID:    tc.profileID,
				Protocol:     domain.ProtocolHTTP,
			})
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if res.UsedAuth != tc.wantUsed || res.Token != tc.wantTok {
				t.Fatalf("got UsedAuth=%v Token=%q; want UsedAuth=%v Token=%q", res.UsedAuth, res.Token, tc.wantUsed, tc.wantTok)
			}
		})
	}
}

func TestResolveHeaderPrefixNormalization(t *testing.T) {
	const token = "eyJhbGciOiJIUzI1NiJ9.payload.sig"

	secStore := secrets.NewMemoryStore()
	_ = secStore.Set("ws1", "dev", "tok", token)

	pool := netguard.NewClientPool()
	defer pool.InvalidateAll()

	mgr, err := NewManager(secStore, pool)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	tests := []struct {
		name         string
		proto        domain.Protocol
		headerName   string
		headerPrefix string
		wantHeader   string
		wantValue    string
	}{
		{
			name:       "default header and empty prefix uses Bearer with space",
			proto:      domain.ProtocolHTTP,
			wantHeader: "Authorization",
			wantValue:  "Bearer " + token,
		},
		{
			name:         "Bearer without trailing space inserts space",
			proto:        domain.ProtocolHTTP,
			headerPrefix: "Bearer",
			wantHeader:   "Authorization",
			wantValue:    "Bearer " + token,
		},
		{
			name:         "Bearer without trailing space on gRPC lowercases header and inserts space",
			proto:        domain.ProtocolGRPC,
			headerName:   "Authorization",
			headerPrefix: "Bearer",
			wantHeader:   "authorization",
			wantValue:    "Bearer " + token,
		},
		{
			name:         "Bearer with trailing space does not duplicate space",
			proto:        domain.ProtocolHTTP,
			headerPrefix: "Bearer ",
			wantHeader:   "Authorization",
			wantValue:    "Bearer " + token,
		},
		{
			name:         "Bearer with surrounding whitespace normalizes to single trailing space",
			proto:        domain.ProtocolHTTP,
			headerPrefix: "  Bearer   ",
			wantHeader:   "Authorization",
			wantValue:    "Bearer " + token,
		},
		{
			name:         "custom scheme prefix without trailing space inserts space",
			proto:        domain.ProtocolHTTP,
			headerPrefix: "Token",
			wantHeader:   "Authorization",
			wantValue:    "Token " + token,
		},
		{
			name:         "custom header with empty prefix sends raw token",
			proto:        domain.ProtocolHTTP,
			headerName:   "X-Auth-Token",
			headerPrefix: "",
			wantHeader:   "X-Auth-Token",
			wantValue:    token,
		},
		{
			name:         "explicit Authorization header with empty prefix sends raw token",
			proto:        domain.ProtocolHTTP,
			headerName:   "Authorization",
			headerPrefix: "",
			wantHeader:   "Authorization",
			wantValue:    token,
		},
		{
			name:         "custom header with Bearer prefix without space inserts space",
			proto:        domain.ProtocolHTTP,
			headerName:   "X-Auth-Token",
			headerPrefix: "Bearer",
			wantHeader:   "X-Auth-Token",
			wantValue:    "Bearer " + token,
		},
		{
			name:         "equals delimiter prefix does not insert space",
			proto:        domain.ProtocolHTTP,
			headerPrefix: "Token token=",
			wantHeader:   "Authorization",
			wantValue:    "Token token=" + token,
		},
		{
			name:         "equals delimiter with explicit trailing space keeps space",
			proto:        domain.ProtocolHTTP,
			headerPrefix: "Token token= ",
			wantHeader:   "Authorization",
			wantValue:    "Token token= " + token,
		},
		{
			name:         "colon delimiter prefix does not insert space",
			proto:        domain.ProtocolHTTP,
			headerName:   "X-Api-Key",
			headerPrefix: "key:",
			wantHeader:   "X-Api-Key",
			wantValue:    "key:" + token,
		},
		{
			name:         "underscore delimiter prefix does not insert space",
			proto:        domain.ProtocolHTTP,
			headerName:   "X-Api-Key",
			headerPrefix: "sk_",
			wantHeader:   "X-Api-Key",
			wantValue:    "sk_" + token,
		},
		{
			name:         "hyphen delimiter prefix does not insert space",
			proto:        domain.ProtocolHTTP,
			headerName:   "X-Api-Key",
			headerPrefix: "pat-",
			wantHeader:   "X-Api-Key",
			wantValue:    "pat-" + token,
		},
		{
			name:         "slash delimiter prefix does not insert space",
			proto:        domain.ProtocolHTTP,
			headerName:   "X-Api-Key",
			headerPrefix: "v1/",
			wantHeader:   "X-Api-Key",
			wantValue:    "v1/" + token,
		},
		{
			name:         "whitespace-only prefix with default header falls back to Bearer",
			proto:        domain.ProtocolHTTP,
			headerPrefix: "   ",
			wantHeader:   "Authorization",
			wantValue:    "Bearer " + token,
		},
		{
			name:         "whitespace-only prefix with custom header stays empty",
			proto:        domain.ProtocolHTTP,
			headerName:   "X-Api-Key",
			headerPrefix: "   ",
			wantHeader:   "X-Api-Key",
			wantValue:    token,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := domain.Environment{
				Name:                 "dev",
				DefaultAuthProfileID: "p1",
				AuthProfiles: []domain.AuthProfile{
					{
						ID:           "p1",
						Name:         "Auth",
						Mode:         domain.AuthModeBearer,
						HeaderName:   tc.headerName,
						HeaderPrefix: tc.headerPrefix,
						BearerSecret: "tok",
					},
				},
			}
			res, err := mgr.Resolve(t.Context(), ResolveInput{
				WorkspaceID: "ws1",
				Environment: env,
				Protocol:    tc.proto,
			})
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if res.HeaderName != tc.wantHeader || res.HeaderValue != tc.wantValue {
				t.Fatalf("got %s: %q; want %s: %q", res.HeaderName, res.HeaderValue, tc.wantHeader, tc.wantValue)
			}
		})
	}
}
