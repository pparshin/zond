package app_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/zond-app/zond/internal/app"
	"github.com/zond-app/zond/internal/config"
	"github.com/zond-app/zond/internal/secrets"
	"github.com/zond-app/zond/internal/updater"
)

type mockRoundTripper func(*http.Request) (*http.Response, error)

func (fn mockRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestServiceUpdateCheckAndSettings(t *testing.T) {
	pubB64, privB64, err := updater.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	priv, err := updater.ParsePrivateKey(privB64)
	if err != nil {
		t.Fatalf("ParsePrivateKey: %v", err)
	}

	assetName := "zond-1.3.0-linux-amd64.tar.gz"
	payload := []byte("signed-release-bytes")
	sum := sha256.Sum256(payload)
	sumsTxt := fmt.Appendf(nil, "%s  %s\n", hex.EncodeToString(sum[:]), assetName)
	sigTxt := updater.SignPayload(priv, sumsTxt)

	client := &http.Client{
		Transport: mockRoundTripper(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			switch r.URL.Path {
			case "/repos/pparshin/zond/releases/latest":
				_ = json.NewEncoder(rec).Encode(map[string]any{
					"tag_name":   "v1.3.0",
					"html_url":   "https://github.com/pparshin/zond/releases/tag/v1.3.0",
					"body":       "Bug fixes",
					"draft":      false,
					"prerelease": false,
					"assets": []map[string]any{
						{"name": assetName, "browser_download_url": "https://github.com/asset", "size": len(payload)},
						{"name": "SHA256SUMS.txt", "browser_download_url": "https://github.com/sums", "size": len(sumsTxt)},
						{"name": "SHA256SUMS.txt.sig", "browser_download_url": "https://github.com/sig", "size": len(sigTxt)},
					},
				})
			case "/asset":
				_, _ = rec.Write(payload)
			case "/sums":
				_, _ = rec.Write(sumsTxt)
			case "/sig":
				_, _ = rec.Write(sigTxt)
			default:
				rec.WriteHeader(http.StatusNotFound)
			}
			resp := rec.Result()
			resp.Request = r
			return resp, nil
		}),
	}

	paths := config.Paths{
		ConfigDir:     t.TempDir(),
		CacheDir:      t.TempDir(),
		LogDir:        t.TempDir(),
		WorkspacesDir: t.TempDir(),
	}
	settings := config.DefaultSettings()
	if !settings.AutoCheckUpdates {
		t.Fatal("expected AutoCheckUpdates to be true by default")
	}

	var applied bool
	upd := updater.NewManager(
		paths.CacheDir,
		"v1.0.2",
		updater.WithHTTPClient(client),
		updater.WithPublicKey(pubB64),
		updater.WithPlatform("linux", "amd64"),
		updater.WithExecutablePath(filepath.Join(t.TempDir(), "zond")),
		updater.WithApplyFunc(func(_ context.Context, _, _, _ string) error {
			applied = true
			return nil
		}),
	)

	var mu sync.Mutex
	var events []updater.Status
	svc, err := app.NewService(
		paths,
		settings,
		app.WithSecretStore(secrets.NewMemoryStore()),
		app.WithUpdater(upd),
		app.WithEventHandler(func(name string, payload any) {
			if name == "update:status" {
				if st, ok := payload.(updater.Status); ok {
					mu.Lock()
					events = append(events, st)
					mu.Unlock()
				}
			}
		}),
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Shutdown()

	// Disable and re-enable AutoCheckUpdates via Service.
	if err := svc.SetAutoCheckUpdates(false); err != nil {
		t.Fatalf("SetAutoCheckUpdates(false): %v", err)
	}
	if svc.Settings().AutoCheckUpdates {
		t.Fatal("Settings().AutoCheckUpdates = true, want false")
	}
	reloaded, err := config.LoadSettings(paths.ConfigDir)
	if err != nil {
		t.Fatalf("LoadSettings: %v", err)
	}
	if reloaded.AutoCheckUpdates {
		t.Fatal("persisted AutoCheckUpdates = true, want false")
	}

	// Check for updates and verify event emission.
	st, err := svc.CheckForUpdates(context.Background(), true)
	if err != nil {
		t.Fatalf("CheckForUpdates: %v", err)
	}
	if !st.Available || st.LatestVersion != "v1.3.0" || !st.CanAutoInstall {
		t.Fatalf("unexpected update status: %+v", st)
	}

	// Install update.
	if err := svc.InstallUpdate(context.Background()); err != nil {
		t.Fatalf("InstallUpdate: %v", err)
	}
	if !applied {
		t.Fatal("expected updater applyFunc to be invoked")
	}

	mu.Lock()
	eventCount := len(events)
	mu.Unlock()
	if eventCount == 0 {
		t.Fatal("expected update:status events to be emitted")
	}
}
