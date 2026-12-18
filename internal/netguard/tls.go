package netguard

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"

	"github.com/zond-app/zond/internal/domain"
	"github.com/zond-app/zond/internal/secrets"
)

// TLSResult contains the built tls.Config plus metadata about the effective mode.
type TLSResult struct {
	Config    *tls.Config
	Plaintext bool
	Insecure  bool
}

// EffectiveTLSProfile resolves host-specific TLS override or falls back to env default.
func EffectiveTLSProfile(env domain.Environment, target Target) domain.TLSProfileRef {
	if env.HostTLSOverrides != nil {
		if ov, ok := env.HostTLSOverrides[target.HostPort()]; ok && ov.Mode != "" {
			return ov
		}
		if ov, ok := env.HostTLSOverrides[target.Host()]; ok && ov.Mode != "" {
			return ov
		}
	}
	if env.TLSProfile.Mode == "" {
		return domain.TLSProfileRef{Mode: domain.TLSModeSystem}
	}
	return env.TLSProfile
}

// TLSConfigInput holds parameters for BuildTLSConfig.
type TLSConfigInput struct {
	Profile     domain.TLSProfileRef
	Bindings    domain.LocalBindings
	SecretStore secrets.Store
	WorkspaceID string
	Environment string
	ServerName  string
}

// BuildTLSConfig constructs a *tls.Config for the given TLSProfileRef using machine-local file bindings.
func BuildTLSConfig(in TLSConfigInput) (TLSResult, error) {
	mode := in.Profile.Mode
	if mode == "" {
		mode = domain.TLSModeSystem
	}

	if mode == domain.TLSModePlaintext {
		return TLSResult{Plaintext: true}, nil
	}

	cfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: in.ServerName,
	}

	if mode == domain.TLSModeInsecure {
		cfg.InsecureSkipVerify = true // #nosec G402 -- explicit user-selected insecure TLS profile with UI warning
		return TLSResult{Config: cfg, Insecure: true}, nil
	}

	// Load custom CA on top of system cert pool if configured.
	if in.Profile.CABindingID != "" && (mode == domain.TLSModeCustomCA || mode == domain.TLSModeMTLS) {
		caPath, ok := in.Bindings.FilePaths[in.Profile.CABindingID]
		if !ok || caPath == "" {
			return TLSResult{}, fmt.Errorf("custom CA file binding %q not found", in.Profile.CABindingID)
		}
		pemBytes, err := os.ReadFile(caPath)
		if err != nil {
			return TLSResult{}, fmt.Errorf("read custom CA file: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pemBytes) {
			return TLSResult{}, errors.New("custom CA file contains no valid PEM certificates")
		}
		cfg.RootCAs = pool
	}

	if mode == domain.TLSModeMTLS {
		certPath, ok := in.Bindings.FilePaths[in.Profile.ClientCertBindID]
		if !ok || certPath == "" {
			return TLSResult{}, fmt.Errorf("client certificate binding %q not found", in.Profile.ClientCertBindID)
		}
		keyPath, ok := in.Bindings.FilePaths[in.Profile.ClientKeyBindID]
		if !ok || keyPath == "" {
			return TLSResult{}, fmt.Errorf("client key binding %q not found", in.Profile.ClientKeyBindID)
		}
		certPEM, err := os.ReadFile(certPath)
		if err != nil {
			return TLSResult{}, fmt.Errorf("read client certificate: %w", err)
		}
		keyPEM, err := os.ReadFile(keyPath)
		if err != nil {
			return TLSResult{}, fmt.Errorf("read client key: %w", err)
		}

		// Handle legacy encrypted PEM block if a password secret is configured.
		if block, _ := pem.Decode(keyPEM); block != nil && block.Headers["Proc-Type"] != "" {
			if in.Profile.KeyPassSecretName == "" || in.SecretStore == nil {
				return TLSResult{}, errors.New("encrypted client key requires a password secret")
			}
			pass, err := in.SecretStore.Get(in.WorkspaceID, in.Environment, in.Profile.KeyPassSecretName)
			if err != nil {
				return TLSResult{}, fmt.Errorf("load client key password: %w", err)
			}
			//nolint:staticcheck // SA1019: legacy PEM encrypted keys still appear in corporate mTLS setups
			decrypted, err := x509.DecryptPEMBlock(block, []byte(pass))
			if err != nil {
				return TLSResult{}, fmt.Errorf("decrypt client key: %w", err)
			}
			keyPEM = pem.EncodeToMemory(&pem.Block{Type: block.Type, Bytes: decrypted})
		}

		pair, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			return TLSResult{}, fmt.Errorf("load client key pair: %w", err)
		}
		cfg.Certificates = []tls.Certificate{pair}
	}

	return TLSResult{Config: cfg}, nil
}
