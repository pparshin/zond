package updater_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zond-app/zond/internal/updater"
)

type handlerRoundTripper struct {
	handler http.Handler
}

func (rt handlerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rt.handler.ServeHTTP(rec, req)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

func newMockClient(fn http.HandlerFunc) *http.Client {
	return &http.Client{Transport: handlerRoundTripper{handler: fn}}
}

func TestParseAndCompareSemVer(t *testing.T) {
	tests := []struct {
		raw        string
		wantOK     bool
		wantStable bool
		wantStr    string
	}{
		{raw: "1.0.2", wantOK: true, wantStable: true, wantStr: "v1.0.2"},
		{raw: "v1.2.3", wantOK: true, wantStable: true, wantStr: "v1.2.3"},
		{raw: "V2.0.0+build.5", wantOK: true, wantStable: true, wantStr: "v2.0.0"},
		{raw: "v1.2.3-rc.1", wantOK: true, wantStable: false, wantStr: "v1.2.3-rc.1"},
		{raw: "dev", wantOK: false},
		{raw: "0.1", wantOK: false},
		{raw: "v01.2.3", wantOK: false},
		{raw: "v1.2.3-", wantOK: false},
		{raw: "", wantOK: false},
	}

	for _, tc := range tests {
		got, ok := updater.ParseSemVer(tc.raw)
		if ok != tc.wantOK {
			t.Errorf("ParseSemVer(%q) ok = %v, want %v", tc.raw, ok, tc.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if got.IsStable() != tc.wantStable {
			t.Errorf("ParseSemVer(%q).IsStable() = %v, want %v", tc.raw, got.IsStable(), tc.wantStable)
		}
		if got.String() != tc.wantStr {
			t.Errorf("ParseSemVer(%q).String() = %q, want %q", tc.raw, got.String(), tc.wantStr)
		}
	}

	orderTests := []struct {
		a, b string
		want int
	}{
		{"v1.0.0", "v1.0.1", -1},
		{"v1.0.2", "v1.0.2", 0},
		{"v1.1.0", "v1.0.9", 1},
		{"v2.0.0", "v1.9.9", 1},
		{"v1.0.2-rc.1", "v1.0.2", -1},
		{"v1.0.2", "v1.0.2-rc.1", 1},
		{"v1.0.2-alpha.1", "v1.0.2-alpha.2", -1},
		{"v1.0.2-alpha.2", "v1.0.2-alpha.10", -1},
		{"v1.0.2-1", "v1.0.2-alpha", -1},
	}
	for _, tc := range orderTests {
		va, okA := updater.ParseSemVer(tc.a)
		vb, okB := updater.ParseSemVer(tc.b)
		if !okA || !okB {
			t.Fatalf("failed to parse %q or %q", tc.a, tc.b)
		}
		if got := updater.CompareSemVer(va, vb); got != tc.want {
			t.Errorf("CompareSemVer(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestKeyFormatsAndSignatureVerification(t *testing.T) {
	pubB64, privB64, err := updater.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}

	priv, err := updater.ParsePrivateKey(privB64)
	if err != nil {
		t.Fatalf("ParsePrivateKey(base64): %v", err)
	}
	derivedPubB64, err := updater.PublicKeyBase64(priv)
	if err != nil {
		t.Fatalf("PublicKeyBase64: %v", err)
	}
	if derivedPubB64 != pubB64 {
		t.Fatalf("derived pub = %q, want %q", derivedPubB64, pubB64)
	}

	pubFromB64, err := updater.ParsePublicKey(pubB64)
	if err != nil {
		t.Fatalf("ParsePublicKey(base64): %v", err)
	}
	pubFromHex, err := updater.ParsePublicKey(hex.EncodeToString(pubFromB64))
	if err != nil {
		t.Fatalf("ParsePublicKey(hex): %v", err)
	}
	if !bytes.Equal(pubFromB64, pubFromHex) {
		t.Fatal("hex and base64 public keys differ")
	}

	derPub, err := x509.MarshalPKIXPublicKey(pubFromB64)
	if err != nil {
		t.Fatalf("MarshalPKIXPublicKey: %v", err)
	}
	pemPub := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: derPub})
	pubFromPEM, err := updater.ParsePublicKey(string(pemPub))
	if err != nil {
		t.Fatalf("ParsePublicKey(PEM): %v", err)
	}
	if !bytes.Equal(pubFromB64, pubFromPEM) {
		t.Fatal("PEM and base64 public keys differ")
	}

	derPriv, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
	}
	pemPriv := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: derPriv})
	privFromPEM, err := updater.ParsePrivateKey(string(pemPriv))
	if err != nil {
		t.Fatalf("ParsePrivateKey(PEM): %v", err)
	}
	if !bytes.Equal(priv, privFromPEM) {
		t.Fatal("PEM and base64 private keys differ")
	}

	payload := []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  Zond-1.1.0-darwin.zip\n")
	sig := updater.SignPayload(priv, payload)

	if err := updater.VerifySignature(pubFromB64, payload, sig); err != nil {
		t.Fatalf("VerifySignature valid payload: %v", err)
	}

	// Tampered payload must fail.
	tampered := append([]byte(nil), payload...)
	tampered[0] = 'f'
	if err := updater.VerifySignature(pubFromB64, tampered, sig); !errors.Is(err, updater.ErrSignatureInvalid) {
		t.Fatalf("VerifySignature tampered = %v, want ErrSignatureInvalid", err)
	}

	// Wrong public key must fail.
	otherPubB64, _, err := updater.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair(2): %v", err)
	}
	otherPub, _ := updater.ParsePublicKey(otherPubB64)
	if err := updater.VerifySignature(otherPub, payload, sig); !errors.Is(err, updater.ErrSignatureInvalid) {
		t.Fatalf("VerifySignature wrong key = %v, want ErrSignatureInvalid", err)
	}
}

func TestValidateReleaseURL(t *testing.T) {
	valid := []string{
		"https://api.github.com/repos/pparshin/zond/releases/latest",
		"https://github.com/pparshin/zond/releases/tag/v1.1.0",
		"https://objects.githubusercontent.com/github-production-release-asset/123",
		"https://release-assets.githubusercontent.com/some/file.zip",
	}
	for _, u := range valid {
		if err := updater.ValidateReleaseURL(u); err != nil {
			t.Errorf("ValidateReleaseURL(%q) unexpected error: %v", u, err)
		}
	}

	invalid := []string{
		"http://github.com/pparshin/zond/releases/tag/v1.1.0",
		"https://evil.example.com/Zond.zip",
		"https://github.com.evil.example/Zond.zip",
		"file:///etc/passwd",
		"",
	}
	for _, u := range invalid {
		if err := updater.ValidateReleaseURL(u); err == nil {
			t.Errorf("ValidateReleaseURL(%q) = nil, want error", u)
		}
	}
}

func TestCheckAndInstallSignedUpdate(t *testing.T) {
	pubB64, privB64, err := updater.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	priv, err := updater.ParsePrivateKey(privB64)
	if err != nil {
		t.Fatalf("ParsePrivateKey: %v", err)
	}

	archiveBytes := []byte("fake-signed-zond-release-archive")
	sumBytes := sha256.Sum256(archiveBytes)
	archiveHash := hex.EncodeToString(sumBytes[:])
	assetName := "zond-1.1.0-linux-amd64.tar.gz"
	checksumsContent := fmt.Appendf(nil, "%s  %s\n", archiveHash, assetName)
	sigContent := updater.SignPayload(priv, checksumsContent)

	var apiHits atomic.Int32
	client := newMockClient(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/pparshin/zond/releases/latest":
			apiHits.Add(1)
			if r.Header.Get("If-None-Match") == `"etag-v110"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"etag-v110"`)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name":     "v1.1.0",
				"html_url":     "https://github.com/pparshin/zond/releases/tag/v1.1.0",
				"body":         "## What's New\n- Faster sync",
				"draft":        false,
				"prerelease":   false,
				"published_at": "2026-12-24T12:00:00Z",
				"assets": []map[string]any{
					{"name": assetName, "browser_download_url": "https://github.com/download/" + assetName, "size": len(archiveBytes)},
					{"name": "SHA256SUMS.txt", "browser_download_url": "https://github.com/download/SHA256SUMS.txt", "size": len(checksumsContent)},
					{"name": "SHA256SUMS.txt.sig", "browser_download_url": "https://github.com/download/SHA256SUMS.txt.sig", "size": len(sigContent)},
				},
			})
		case "/download/" + assetName:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(archiveBytes)
		case "/download/SHA256SUMS.txt":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(checksumsContent)
		case "/download/SHA256SUMS.txt.sig":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(sigContent)
		default:
			http.NotFound(w, r)
		}
	})

	cacheDir := t.TempDir()
	writableDir := t.TempDir()
	fakeExe := filepath.Join(writableDir, "zond")

	var appliedArchive, appliedVersion string
	mgr := updater.NewManager(
		cacheDir,
		"v1.0.2",
		updater.WithHTTPClient(client),
		updater.WithPublicKey(pubB64),
		updater.WithPlatform("linux", "amd64"),
		updater.WithExecutablePath(fakeExe),
		updater.WithCheckInterval(time.Hour),
		updater.WithApplyFunc(func(_ context.Context, archivePath, _, targetVersion string) error {
			appliedArchive = archivePath
			appliedVersion = targetVersion
			return nil
		}),
	)

	// First check hits server.
	st, err := mgr.Check(context.Background(), false)
	if err != nil {
		t.Fatalf("Check(1): %v", err)
	}
	if !st.Available || st.LatestVersion != "v1.1.0" || !st.CanAutoInstall || !st.SignedBuild {
		t.Fatalf("unexpected status after check: %+v", st)
	}
	if apiHits.Load() != 1 {
		t.Fatalf("apiHits = %d, want 1", apiHits.Load())
	}

	// Non-forced check within TTL reuses cache without hitting server.
	st2, err := mgr.Check(context.Background(), false)
	if err != nil {
		t.Fatalf("Check(cached): %v", err)
	}
	if !st2.Available || apiHits.Load() != 1 {
		t.Fatalf("expected cached check with 1 hit, got hits=%d st=%+v", apiHits.Load(), st2)
	}

	// Forced check sends ETag and handles 304 Not Modified cleanly.
	st3, err := mgr.Check(context.Background(), true)
	if err != nil {
		t.Fatalf("Check(force 304): %v", err)
	}
	if !st3.Available || st3.LatestVersion != "v1.1.0" || apiHits.Load() != 2 {
		t.Fatalf("expected 304 hit with available status, got hits=%d st=%+v", apiHits.Load(), st3)
	}

	// Install verifies Ed25519 signature + SHA-256 and calls applyFunc.
	if err := mgr.Install(context.Background()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if appliedVersion != "v1.1.0" || appliedArchive == "" {
		t.Fatalf("applyFunc not called as expected: archive=%q version=%q", appliedArchive, appliedVersion)
	}
	gotBytes, err := os.ReadFile(appliedArchive)
	if err != nil {
		t.Fatalf("read applied archive: %v", err)
	}
	if !bytes.Equal(gotBytes, archiveBytes) {
		t.Fatal("downloaded archive content mismatch")
	}
}

func TestInstallRejectsInvalidSignatureAndTamperedArtifact(t *testing.T) {
	pubB64, _, err := updater.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	_, otherPrivB64, err := updater.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair(2): %v", err)
	}
	otherPriv, _ := updater.ParsePrivateKey(otherPrivB64)

	assetName := "zond-1.1.0-linux-amd64.tar.gz"
	archiveBytes := []byte("real-binary")
	sumBytes := sha256.Sum256(archiveBytes)
	checksumsContent := fmt.Appendf(nil, "%s  %s\n", hex.EncodeToString(sumBytes[:]), assetName)
	wrongSig := updater.SignPayload(otherPriv, checksumsContent)

	client1 := newMockClient(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/pparshin/zond/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name":   "v1.1.0",
				"html_url":   "https://github.com/pparshin/zond/releases/tag/v1.1.0",
				"draft":      false,
				"prerelease": false,
				"assets": []map[string]any{
					{"name": assetName, "browser_download_url": "https://github.com/a", "size": len(archiveBytes)},
					{"name": "SHA256SUMS.txt", "browser_download_url": "https://github.com/sums", "size": len(checksumsContent)},
					{"name": "SHA256SUMS.txt.sig", "browser_download_url": "https://github.com/sig", "size": len(wrongSig)},
				},
			})
		case "/a":
			_, _ = w.Write(archiveBytes)
		case "/sums":
			_, _ = w.Write(checksumsContent)
		case "/sig":
			_, _ = w.Write(wrongSig)
		}
	})

	mgr := updater.NewManager(
		t.TempDir(),
		"v1.0.2",
		updater.WithHTTPClient(client1),
		updater.WithPublicKey(pubB64),
		updater.WithPlatform("linux", "amd64"),
		updater.WithExecutablePath(filepath.Join(t.TempDir(), "zond")),
	)

	if _, err := mgr.Check(context.Background(), true); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if err := mgr.Install(context.Background()); !errors.Is(err, updater.ErrSignatureInvalid) {
		t.Fatalf("Install with wrong signature = %v, want ErrSignatureInvalid", err)
	}

	// Now test valid signature over checksums, but tampered artifact bytes.
	pub2, priv2B64, _ := updater.GenerateKeyPair()
	priv2, _ := updater.ParsePrivateKey(priv2B64)
	validSig := updater.SignPayload(priv2, checksumsContent)

	client2 := newMockClient(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/pparshin/zond/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name":   "v1.1.0",
				"html_url":   "https://github.com/pparshin/zond/releases/tag/v1.1.0",
				"draft":      false,
				"prerelease": false,
				"assets": []map[string]any{
					{"name": assetName, "browser_download_url": "https://github.com/a", "size": len(archiveBytes)},
					{"name": "SHA256SUMS.txt", "browser_download_url": "https://github.com/sums", "size": len(checksumsContent)},
					{"name": "SHA256SUMS.txt.sig", "browser_download_url": "https://github.com/sig", "size": len(validSig)},
				},
			})
		case "/a":
			_, _ = w.Write([]byte("tampered-binary-payload"))
		case "/sums":
			_, _ = w.Write(checksumsContent)
		case "/sig":
			_, _ = w.Write(validSig)
		}
	})

	mgr2 := updater.NewManager(
		t.TempDir(),
		"v1.0.2",
		updater.WithHTTPClient(client2),
		updater.WithPublicKey(pub2),
		updater.WithPlatform("linux", "amd64"),
		updater.WithExecutablePath(filepath.Join(t.TempDir(), "zond")),
	)
	if _, err := mgr2.Check(context.Background(), true); err != nil {
		t.Fatalf("Check(2): %v", err)
	}
	if err := mgr2.Install(context.Background()); !errors.Is(err, updater.ErrChecksumMismatch) {
		t.Fatalf("Install with tampered artifact = %v, want ErrChecksumMismatch", err)
	}
}

func TestStableReleasesOnlyAndDevBuild(t *testing.T) {
	clientPre := newMockClient(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name":   "v2.0.0-rc.1",
			"html_url":   "https://github.com/pparshin/zond/releases/tag/v2.0.0-rc.1",
			"draft":      false,
			"prerelease": false,
		})
	})

	mgr := updater.NewManager(
		t.TempDir(),
		"v1.0.2",
		updater.WithHTTPClient(clientPre),
	)
	st, err := mgr.Check(context.Background(), true)
	if err != nil {
		t.Fatalf("Check prerelease tag: %v", err)
	}
	if st.Available {
		t.Fatalf("prerelease tag must not be reported as available: %+v", st)
	}

	// Dev build should not trigger Available even when stable release exists.
	clientStable := newMockClient(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name":   "v1.2.0",
			"html_url":   "https://github.com/pparshin/zond/releases/tag/v1.2.0",
			"draft":      false,
			"prerelease": false,
		})
	})

	devMgr := updater.NewManager(
		t.TempDir(),
		"dev",
		updater.WithHTTPClient(clientStable),
	)
	devSt, err := devMgr.Check(context.Background(), true)
	if err != nil {
		t.Fatalf("Check dev build: %v", err)
	}
	if !devSt.IsDevBuild || devSt.Available || devSt.LatestVersion != "v1.2.0" {
		t.Fatalf("unexpected dev build status: %+v", devSt)
	}
}

func TestArchiveExtractionAndZipSlipProtection(t *testing.T) {
	dir := t.TempDir()

	// Valid zip with zond.exe inside subfolder.
	goodZip := filepath.Join(dir, "good.zip")
	writeZip(t, goodZip, map[string]string{
		"zond-1.1.0-windows-amd64/zond.exe": "MZ-test-binary",
		"zond-1.1.0-windows-amd64/LICENSE":  "MIT",
	})
	if err := updater.ValidateZipArchive(goodZip); err != nil {
		t.Fatalf("ValidateZipArchive(good): %v", err)
	}
	outExe := filepath.Join(dir, "extracted.exe")
	if err := updater.ExtractSingleFileFromZip(goodZip, "zond.exe", outExe, 0o755); err != nil {
		t.Fatalf("ExtractSingleFileFromZip: %v", err)
	}
	got, err := os.ReadFile(outExe)
	if err != nil || string(got) != "MZ-test-binary" {
		t.Fatalf("extracted exe = %q, err=%v", string(got), err)
	}

	// Malicious zip-slip archive must be rejected.
	badZip := filepath.Join(dir, "evil.zip")
	writeZip(t, badZip, map[string]string{
		"../../evil.exe": "pwn",
	})
	if err := updater.ValidateZipArchive(badZip); err == nil {
		t.Fatal("ValidateZipArchive(zip-slip) = nil, want error")
	}

	// Valid tar.gz with zond binary.
	goodTar := filepath.Join(dir, "good.tar.gz")
	writeTarGz(t, goodTar, map[string]string{
		"zond-1.1.0-linux-amd64/zond": "ELF-test-binary",
	})
	outBin := filepath.Join(dir, "extracted-zond")
	if err := updater.ExtractSingleFileFromTarGz(goodTar, "zond", outBin, 0o755); err != nil {
		t.Fatalf("ExtractSingleFileFromTarGz: %v", err)
	}
	gotBin, err := os.ReadFile(outBin)
	if err != nil || string(gotBin) != "ELF-test-binary" {
		t.Fatalf("extracted bin = %q, err=%v", string(gotBin), err)
	}

	// Malicious tar.gz path traversal must be rejected.
	badTar := filepath.Join(dir, "evil.tar.gz")
	writeTarGz(t, badTar, map[string]string{
		"../zond": "pwn",
	})
	if err := updater.ExtractSingleFileFromTarGz(badTar, "zond", filepath.Join(dir, "out2"), 0o755); err == nil {
		t.Fatal("ExtractSingleFileFromTarGz(traversal) = nil, want error")
	}
}

func TestUnsignedBuildDisablesAutoInstall(t *testing.T) {
	client := newMockClient(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name":   "v1.1.0",
			"html_url":   "https://github.com/pparshin/zond/releases/tag/v1.1.0",
			"draft":      false,
			"prerelease": false,
			"assets": []map[string]any{
				{"name": "zond-1.1.0-linux-amd64.tar.gz", "browser_download_url": "https://github.com/a", "size": 100},
				{"name": "SHA256SUMS.txt", "browser_download_url": "https://github.com/b", "size": 100},
				{"name": "SHA256SUMS.txt.sig", "browser_download_url": "https://github.com/c", "size": 100},
			},
		})
	})

	mgr := updater.NewManager(
		t.TempDir(),
		"v1.0.2",
		updater.WithHTTPClient(client),
		updater.WithPublicKey(""),
		updater.WithPlatform("linux", "amd64"),
		updater.WithExecutablePath(filepath.Join(t.TempDir(), "zond")),
	)
	st, err := mgr.Check(context.Background(), true)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !st.Available || st.SignedBuild || st.CanAutoInstall {
		t.Fatalf("expected available=true, signedBuild=false, canAutoInstall=false, got: %+v", st)
	}
	if err := mgr.Install(context.Background()); !errors.Is(err, updater.ErrNoSigningKey) {
		t.Fatalf("Install on unsigned build = %v, want ErrNoSigningKey", err)
	}
}

func TestDebInstallProvidesManualHint(t *testing.T) {
	pubB64, _, _ := updater.GenerateKeyPair()
	client := newMockClient(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name":   "v1.2.0",
			"html_url":   "https://github.com/pparshin/zond/releases/tag/v1.2.0",
			"draft":      false,
			"prerelease": false,
			"assets": []map[string]any{
				{"name": "zond-1.2.0-linux-amd64.tar.gz", "browser_download_url": "https://github.com/a", "size": 100},
				{"name": "SHA256SUMS.txt", "browser_download_url": "https://github.com/b", "size": 100},
				{"name": "SHA256SUMS.txt.sig", "browser_download_url": "https://github.com/c", "size": 100},
			},
		})
	})

	mgr := updater.NewManager(
		t.TempDir(),
		"v1.0.2",
		updater.WithHTTPClient(client),
		updater.WithPublicKey(pubB64),
		updater.WithPlatform("linux", "amd64"),
		updater.WithExecutablePath("/usr/bin/zond"),
	)
	st, err := mgr.Check(context.Background(), true)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if st.InstallMode != updater.InstallModeDeb || st.CanAutoInstall || !strings.Contains(st.ManualHint, "zond_1.2.0_amd64.deb") {
		t.Fatalf("expected deb mode with hint, got: %+v", st)
	}
}

func writeZip(t *testing.T, path string, entries map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create zip: %v", err)
	}
	zw := zip.NewWriter(f)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		_, _ = w.Write([]byte(content))
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip writer: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close zip file: %v", err)
	}
}

func writeTarGz(t *testing.T, path string, entries map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create tar.gz: %v", err)
	}
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	for name, content := range entries {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o755,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header %s: %v", name, err)
		}
		_, _ = tw.Write([]byte(content))
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close tar.gz file: %v", err)
	}
}

// Compile-time check that ed25519 sizes match expectations.
var _ = ed25519.PublicKeySize
