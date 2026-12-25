package updater

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// Build-time configuration injected via -ldflags -X.
var (
	// signingPublicKey is the Ed25519 public key (base64, hex, or PKIX PEM) used to
	// verify SHA256SUMS.txt.sig before installing any release artifact.
	signingPublicKey string

	// releaseRepo is the GitHub "<owner>/<repo>" checked for stable releases.
	releaseRepo = "pparshin/zond"
)

var (
	ErrNoSigningKey     = errors.New("update signing public key is not configured in this build")
	ErrSignatureMissing = errors.New("release does not contain a SHA256SUMS.txt.sig signature file")
	ErrSignatureInvalid = errors.New("release checksums signature verification failed")
	ErrChecksumMissing  = errors.New("release artifact checksum not found in SHA256SUMS.txt")
	ErrChecksumMismatch = errors.New("downloaded release artifact checksum mismatch")
)

// DefaultPublicKey returns the link-time configured signing public key string.
func DefaultPublicKey() string {
	return strings.TrimSpace(signingPublicKey)
}

// DefaultRepo returns the link-time configured GitHub repository ("owner/repo").
func DefaultRepo() string {
	r := strings.TrimSpace(releaseRepo)
	if r == "" {
		return "pparshin/zond"
	}
	return r
}

// GenerateKeyPair creates a fresh Ed25519 key pair and returns base64-encoded
// (publicKey, privateKey) strings suitable for UPDATE_SIGNING_PUBLIC_KEY and UPDATE_SIGNING_KEY.
func GenerateKeyPair() (pubBase64, privBase64 string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", fmt.Errorf("generate ed25519 key pair: %w", err)
	}
	return base64.StdEncoding.EncodeToString(pub),
		base64.StdEncoding.EncodeToString(priv.Seed()),
		nil
}

// ParsePublicKey decodes an Ed25519 public key from base64 (standard or raw),
// 64-char hex, or PKIX PEM format.
func ParsePublicKey(raw string) (ed25519.PublicKey, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, ErrNoSigningKey
	}

	if strings.Contains(s, "BEGIN ") {
		block, _ := pem.Decode([]byte(s))
		if block == nil {
			return nil, errors.New("invalid PEM public key")
		}
		parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse PKIX public key: %w", err)
		}
		pub, ok := parsed.(ed25519.PublicKey)
		if !ok {
			return nil, errors.New("PEM key is not an Ed25519 public key")
		}
		return pub, nil
	}

	if len(s) == ed25519.PublicKeySize*2 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == ed25519.PublicKeySize {
			return ed25519.PublicKey(b), nil
		}
	}

	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == ed25519.PublicKeySize {
			return ed25519.PublicKey(b), nil
		}
	}

	return nil, errors.New("invalid Ed25519 public key encoding (expected 32-byte base64, hex, or PKIX PEM)")
}

// ParsePrivateKey decodes an Ed25519 private key from a 32-byte seed or 64-byte private key
// encoded in base64, hex, or PKCS#8 PEM format.
func ParsePrivateKey(raw string) (ed25519.PrivateKey, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("empty Ed25519 private key")
	}

	if strings.Contains(s, "BEGIN ") {
		block, _ := pem.Decode([]byte(s))
		if block == nil {
			return nil, errors.New("invalid PEM private key")
		}
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse PKCS8 private key: %w", err)
		}
		priv, ok := parsed.(ed25519.PrivateKey)
		if !ok {
			return nil, errors.New("PEM key is not an Ed25519 private key")
		}
		return priv, nil
	}

	decode := func(b []byte) (ed25519.PrivateKey, bool) {
		switch len(b) {
		case ed25519.SeedSize:
			return ed25519.NewKeyFromSeed(b), true
		case ed25519.PrivateKeySize:
			return ed25519.PrivateKey(b), true
		default:
			return nil, false
		}
	}

	if len(s) == ed25519.SeedSize*2 || len(s) == ed25519.PrivateKeySize*2 {
		if b, err := hex.DecodeString(s); err == nil {
			if priv, ok := decode(b); ok {
				return priv, nil
			}
		}
	}

	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil {
			if priv, ok := decode(b); ok {
				return priv, nil
			}
		}
	}

	return nil, errors.New("invalid Ed25519 private key encoding (expected 32-byte seed or 64-byte key in base64, hex, or PKCS#8 PEM)")
}

// PublicKeyBase64 returns the standard base64-encoded Ed25519 public key corresponding to priv.
func PublicKeyBase64(priv ed25519.PrivateKey) (string, error) {
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok || len(pub) != ed25519.PublicKeySize {
		return "", errors.New("derive Ed25519 public key failed")
	}
	return base64.StdEncoding.EncodeToString(pub), nil
}

// SignPayload signs payload with priv and returns a base64-encoded signature with a trailing newline.
func SignPayload(priv ed25519.PrivateKey, payload []byte) []byte {
	sig := ed25519.Sign(priv, payload)
	out := make([]byte, base64.StdEncoding.EncodedLen(len(sig))+1)
	base64.StdEncoding.Encode(out, sig)
	out[len(out)-1] = '\n'
	return out
}

// VerifySignature verifies an Ed25519 signature over payload. sigRaw may be raw 64 bytes
// or whitespace-trimmed base64 / hex text.
func VerifySignature(pub ed25519.PublicKey, payload, sigRaw []byte) error {
	if len(pub) != ed25519.PublicKeySize {
		return ErrNoSigningKey
	}
	sig, err := decodeSignature(sigRaw)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSignatureInvalid, err)
	}
	if !ed25519.Verify(pub, payload, sig) {
		return ErrSignatureInvalid
	}
	return nil
}

func decodeSignature(sigRaw []byte) ([]byte, error) {
	if len(sigRaw) == ed25519.SignatureSize {
		return sigRaw, nil
	}
	s := strings.TrimSpace(string(sigRaw))
	if s == "" {
		return nil, errors.New("empty signature")
	}
	if len(s) == ed25519.SignatureSize*2 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == ed25519.SignatureSize {
			return b, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == ed25519.SignatureSize {
			return b, nil
		}
	}
	return nil, errors.New("invalid signature encoding")
}

// ParseSHA256Sums parses a standard sha256sum / shasum manifest into filename -> lowercase hex digest.
func ParseSHA256Sums(data []byte) (map[string]string, error) {
	out := make(map[string]string)
	scanner := bufio.NewScanner(bytes.NewReader(data))
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return nil, fmt.Errorf("malformed SHA256SUMS line %d", lineNum)
		}
		digest := strings.ToLower(fields[0])
		if len(digest) != 64 {
			return nil, fmt.Errorf("invalid SHA-256 digest length on line %d", lineNum)
		}
		if _, err := hex.DecodeString(digest); err != nil {
			return nil, fmt.Errorf("invalid SHA-256 hex digest on line %d: %w", lineNum, err)
		}
		name := strings.TrimPrefix(fields[1], "*")
		name = strings.TrimPrefix(name, "./")
		if name == "" || strings.Contains(name, "/") || strings.Contains(name, "\\") {
			return nil, fmt.Errorf("invalid filename %q on line %d", fields[1], lineNum)
		}
		out[name] = digest
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan SHA256SUMS: %w", err)
	}
	if len(out) == 0 {
		return nil, errors.New("SHA256SUMS.txt is empty")
	}
	return out, nil
}

// VerifyFileSHA256 computes the SHA-256 hash of path and compares it against expectedHex.
func VerifyFileSHA256(path, expectedHex string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open artifact for checksum: %w", err)
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("hash artifact: %w", err)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, strings.TrimSpace(expectedHex)) {
		return fmt.Errorf("%w: got %s, want %s", ErrChecksumMismatch, got, expectedHex)
	}
	return nil
}
