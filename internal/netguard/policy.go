package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"

	"github.com/zond-app/zond/internal/domain"
)

var (
	ErrForbiddenAddress    = errors.New("connection to forbidden address blocked")
	ErrPlaintextSecrets    = errors.New("secrets cannot be sent over unencrypted non-loopback connection")
	ErrPlaintextNonLoopbck = errors.New("plaintext mode is restricted to loopback addresses by default")

	prefixLinkLocalV4 = netip.MustParsePrefix("169.254.0.0/16")
	prefixLinkLocalV6 = netip.MustParsePrefix("fe80::/10")
	awsMetadataV6     = netip.MustParseAddr("fd00:ec2::254")
)

// TrustRequiredError is returned when user confirmation is needed before connecting.
type TrustRequiredError struct {
	Prompt domain.TrustPrompt
}

func (e *TrustRequiredError) Error() string {
	switch e.Prompt.Reason {
	case "link_local":
		return fmt.Sprintf("address %s resolves to link-local/metadata IP %s and requires explicit confirmation", e.Prompt.HostPort, e.Prompt.ResolvedIP)
	case "plaintext_loopback":
		return fmt.Sprintf("sending secrets over plaintext loopback %s for environment %q requires explicit trust", e.Prompt.HostPort, e.Prompt.Environment)
	default:
		return fmt.Sprintf("host %s is not trusted for secrets in environment %q", e.Prompt.HostPort, e.Prompt.Environment)
	}
}

// Target is a validated, normalized network destination (parse-don't-validate).
// Construct only via ParseHTTPTarget or ParseGRPCTarget.
type Target struct {
	hostPort  string
	host      string
	plaintext bool
}

// HostPort returns the canonical lowercase "host:port" string.
func (t Target) HostPort() string { return t.hostPort }

// Host returns the canonical lowercase hostname or IP without port.
func (t Target) Host() string { return t.host }

// IsPlaintext reports whether the target uses unencrypted transport (http:// or gRPC plaintext).
func (t Target) IsPlaintext() bool { return t.plaintext }

// String returns the canonical "host:port".
func (t Target) String() string { return t.hostPort }

// WithPlaintext returns a copy of Target with its plaintext transport flag set.
func (t Target) WithPlaintext(plaintext bool) Target {
	t.plaintext = plaintext
	return t
}

// PolicyInput holds parameters for CheckRequestPolicy.
type PolicyInput struct {
	Environment    string
	Target         Target
	HasSecrets     bool
	AllowLinkLocal bool
	ViaProxy       bool
	Bindings       domain.LocalBindings
}

// IsRestrictedIP reports whether addr is link-local, cloud metadata, or unspecified.
func IsRestrictedIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	if addr.IsUnspecified() {
		return true
	}
	if prefixLinkLocalV4.Contains(addr) || prefixLinkLocalV6.Contains(addr) {
		return true
	}
	if addr == awsMetadataV6 {
		return true
	}
	return false
}

// IsLoopbackHost checks whether host is a literal loopback IP or "localhost".
func IsLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	addr, err := netip.ParseAddr(h)
	if err != nil {
		return false
	}
	return addr.Unmap().IsLoopback()
}

// ParseHTTPTarget parses and validates an HTTP(S) URL into a canonical Target.
func ParseHTTPTarget(rawURL string) (Target, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return Target{}, fmt.Errorf("invalid URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return Target{}, fmt.Errorf("unsupported URL scheme %q", u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return Target{}, errors.New("URL missing host")
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if scheme == "https" {
			port = "443"
		}
	}
	return Target{
		hostPort:  net.JoinHostPort(host, port),
		host:      host,
		plaintext: scheme == "http",
	}, nil
}

// ParseGRPCTarget parses and validates a gRPC target string into a canonical Target.
func ParseGRPCTarget(target string) (Target, error) {
	t := strings.TrimSpace(target)
	t = strings.TrimPrefix(t, "dns:///")
	t = strings.TrimPrefix(t, "passthrough:///")
	if t == "" {
		return Target{}, errors.New("gRPC target is empty")
	}
	h, p, splitErr := net.SplitHostPort(t)
	if splitErr != nil {
		// Default to 443 when port is omitted.
		h = strings.Trim(t, "[]")
		p = "443"
	}
	h = strings.ToLower(h)
	if h == "" {
		return Target{}, errors.New("gRPC target missing host")
	}
	return Target{
		hostPort: net.JoinHostPort(h, p),
		host:     h,
	}, nil
}

// CheckRequestPolicy validates trusted recipients, plaintext restrictions, and link-local addresses
// BEFORE dialing. It returns a DialPolicy used for connect-time IP checks.
func CheckRequestPolicy(ctx context.Context, in PolicyInput) (DialPolicy, error) {
	policy := DialPolicy{
		AllowLinkLocal: in.AllowLinkLocal,
	}
	host := in.Target.Host()
	hostPort := in.Target.HostPort()

	// Resolve IP for user-facing trust prompt and link-local check when not going through a proxy.
	var firstIP string
	if !in.ViaProxy {
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err == nil && len(ips) > 0 {
			firstIP = ips[0].Unmap().String()
			for _, ip := range ips {
				if IsRestrictedIP(ip) && !in.AllowLinkLocal {
					return policy, &TrustRequiredError{
						Prompt: domain.TrustPrompt{
							Environment: in.Environment,
							HostPort:    hostPort,
							ResolvedIP:  ip.Unmap().String(),
							Reason:      "link_local",
						},
					}
				}
			}
		}
	}

	if !in.HasSecrets {
		return policy, nil
	}

	trusted, found := findTrustedRecipient(in.Bindings.TrustedRecipients, in.Environment, hostPort)
	if in.Target.IsPlaintext() {
		if !IsLoopbackHost(host) {
			return policy, ErrPlaintextSecrets
		}
		policy.RequireLoopback = true
		if !found || !trusted.AllowPlaintext {
			return policy, &TrustRequiredError{
				Prompt: domain.TrustPrompt{
					Environment:    in.Environment,
					HostPort:       hostPort,
					ResolvedIP:     firstIP,
					Reason:         "plaintext_loopback",
					AllowPlaintext: true,
					ViaProxy:       in.ViaProxy,
				},
			}
		}
		return policy, nil
	}

	if !found {
		return policy, &TrustRequiredError{
			Prompt: domain.TrustPrompt{
				Environment: in.Environment,
				HostPort:    hostPort,
				ResolvedIP:  firstIP,
				Reason:      "secret_host",
				ViaProxy:    in.ViaProxy,
			},
		}
	}

	return policy, nil
}

func findTrustedRecipient(list []domain.TrustedRecipient, envName, hostPort string) (domain.TrustedRecipient, bool) {
	for _, r := range list {
		if r.Environment == envName && strings.EqualFold(r.HostPort, hostPort) {
			return r, true
		}
	}
	return domain.TrustedRecipient{}, false
}
