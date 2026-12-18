package runner

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/zond-app/zond/internal/auth"
	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/netguard"
	"github.com/zond-app/zond/internal/secrets"
	"github.com/zond-app/zond/internal/template"
)

// Limits bounds response reading and display sizes.
type Limits struct {
	DefaultTimeout   time.Duration
	MaxResponseBytes int64
	MaxDisplayBytes  int64
}

// RunContext carries the frozen snapshot needed to execute an HTTP or unary gRPC call.
type RunContext struct {
	WorkspaceID      string
	Environment      domain.Environment
	Bindings         domain.LocalBindings
	BaseVars         map[string]template.VarValue
	DescriptorSetB64 string // for gRPC calls
	Request          domain.ExecutionRequest
}

// Engine executes HTTP and unary gRPC requests with cancellation tracking.
type Engine struct {
	secretStore secrets.Store
	clientPool  *netguard.ClientPool
	authMgr     *auth.Manager
	logger      *slog.Logger
	limits      Limits

	mu       sync.Mutex
	inFlight map[string]context.CancelFunc
}

// Option configures an execution Engine.
type Option func(*Engine)

// WithLogger sets the structured logger for Engine.
func WithLogger(logger *slog.Logger) Option {
	return func(e *Engine) {
		if logger != nil {
			e.logger = logger
		}
	}
}

// WithLimits sets timeout and response size limits for Engine.
func WithLimits(limits Limits) Option {
	return func(e *Engine) {
		if limits.DefaultTimeout > 0 {
			e.limits.DefaultTimeout = limits.DefaultTimeout
		}
		if limits.MaxResponseBytes > 0 {
			e.limits.MaxResponseBytes = limits.MaxResponseBytes
		}
		if limits.MaxDisplayBytes > 0 {
			e.limits.MaxDisplayBytes = limits.MaxDisplayBytes
		}
	}
}

// NewEngine creates a request execution Engine, validating required dependencies.
func NewEngine(
	secretStore secrets.Store,
	clientPool *netguard.ClientPool,
	authMgr *auth.Manager,
	opts ...Option,
) (*Engine, error) {
	if secretStore == nil {
		return nil, errors.New("runner engine: nil secret store")
	}
	if clientPool == nil {
		return nil, errors.New("runner engine: nil client pool")
	}
	if authMgr == nil {
		return nil, errors.New("runner engine: nil auth manager")
	}
	e := &Engine{
		secretStore: secretStore,
		clientPool:  clientPool,
		authMgr:     authMgr,
		logger:      slog.Default(),
		limits: Limits{
			DefaultTimeout:   30 * time.Second,
			MaxResponseBytes: 16 * 1024 * 1024,
			MaxDisplayBytes:  2 * 1024 * 1024,
		},
		inFlight: make(map[string]context.CancelFunc),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e, nil
}

// Execute dispatches to the HTTP or unary gRPC runner with per-call timeout and cancellation tracking.
func (e *Engine) Execute(ctx context.Context, rc RunContext) domain.ExecutionResponse {
	timeout := e.limits.DefaultTimeout
	if rc.Request.TimeoutSeconds > 0 {
		timeout = time.Duration(rc.Request.TimeoutSeconds) * time.Second
	}

	callCtx, cancel := context.WithTimeout(ctx, timeout)
	if rc.Request.CallID != "" {
		e.registerCall(rc.Request.CallID, cancel)
		defer e.unregisterCall(rc.Request.CallID)
	}
	defer cancel()

	switch rc.Request.Protocol {
	case domain.ProtocolGRPC:
		return e.executeGRPC(callCtx, rc)
	default:
		return e.executeHTTP(callCtx, rc)
	}
}

// Cancel cancels an in-flight call by CallID.
func (e *Engine) Cancel(callID string) bool {
	e.mu.Lock()
	cancel, ok := e.inFlight[callID]
	e.mu.Unlock()
	if ok && cancel != nil {
		cancel()
		return true
	}
	return false
}

// CancelAll cancels all in-flight calls (called during graceful shutdown).
func (e *Engine) CancelAll() {
	e.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(e.inFlight))
	for _, fn := range e.inFlight {
		cancels = append(cancels, fn)
	}
	e.inFlight = make(map[string]context.CancelFunc)
	e.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
}

func (e *Engine) registerCall(callID string, cancel context.CancelFunc) {
	e.mu.Lock()
	if prev, ok := e.inFlight[callID]; ok {
		prev()
	}
	e.inFlight[callID] = cancel
	e.mu.Unlock()
}

func (e *Engine) unregisterCall(callID string) {
	e.mu.Lock()
	delete(e.inFlight, callID)
	e.mu.Unlock()
}

func classifyTransportError(ctx context.Context, err error) (domain.ErrorKind, *domain.TrustPrompt) {
	if err == nil {
		return domain.ErrorKindNone, nil
	}
	if trustErr, ok := errors.AsType[*netguard.TrustRequiredError](err); ok {
		return domain.ErrorKindTrustRequired, new(trustErr.Prompt)
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return domain.ErrorKindCanceled, nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return domain.ErrorKindTimeout, nil
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return domain.ErrorKindTimeout, nil
	}
	if isTLSError(err) {
		return domain.ErrorKindTLS, nil
	}
	return domain.ErrorKindNetwork, nil
}

func isTLSError(err error) bool {
	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return true
	}
	if _, ok := errors.AsType[tls.RecordHeaderError](err); ok {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "x509:") || strings.Contains(lower, "tls:")
}
