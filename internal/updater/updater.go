package updater

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/zond-app/zond/internal/storage"
)

const (
	StateIdle        = "idle"
	StateChecking    = "checking"
	StateAvailable   = "available"
	StateUpToDate    = "up_to_date"
	StateDownloading = "downloading"
	StateInstalling  = "installing"
	StateError       = "error"

	InstallModeAuto     = "auto"
	InstallModeHomebrew = "homebrew"
	InstallModeDeb      = "deb"
	InstallModeReadOnly = "readonly"
	InstallModeManual   = "manual"

	defaultAPIBaseURL    = "https://api.github.com"
	defaultCheckInterval = 12 * time.Hour
	checksumsAssetName   = "SHA256SUMS.txt"
	signatureAssetName   = "SHA256SUMS.txt.sig"
	maxMetadataBytes     = 1 << 20   // 1 MiB
	maxArtifactBytes     = 256 << 20 // 256 MiB
	maxReleaseNotesRunes = 4000
	cacheFilename        = "update_check.json"
)

// Status describes the current update check / download / install state returned to the UI.
type Status struct {
	State           string `json:"state"`
	CurrentVersion  string `json:"currentVersion"`
	LatestVersion   string `json:"latestVersion,omitempty"`
	Available       bool   `json:"available"`
	IsDevBuild      bool   `json:"isDevBuild,omitempty"`
	ReleaseURL      string `json:"releaseUrl,omitempty"`
	ReleaseNotes    string `json:"releaseNotes,omitempty"`
	PublishedAt     string `json:"publishedAt,omitempty"`
	CheckedAt       string `json:"checkedAt,omitempty"`
	InstallMode     string `json:"installMode,omitempty"`
	CanAutoInstall  bool   `json:"canAutoInstall"`
	SignedBuild     bool   `json:"signedBuild"`
	ManualHint      string `json:"manualHint,omitempty"`
	AssetName       string `json:"assetName,omitempty"`
	AssetSize       int64  `json:"assetSize,omitempty"`
	DownloadedBytes int64  `json:"downloadedBytes,omitempty"`
	TotalBytes      int64  `json:"totalBytes,omitempty"`
	Error           string `json:"error,omitempty"`
}

type releaseAsset struct {
	Name        string `json:"name"`
	DownloadURL string `json:"downloadUrl"`
	Size        int64  `json:"size"`
}

type cachedRelease struct {
	TagName     string         `json:"tagName"`
	HTMLURL     string         `json:"htmlUrl"`
	Body        string         `json:"body,omitempty"`
	PublishedAt string         `json:"publishedAt,omitempty"`
	Assets      []releaseAsset `json:"assets,omitempty"`
}

type checkCache struct {
	ETag      string         `json:"etag,omitempty"`
	CheckedAt time.Time      `json:"checkedAt"`
	Release   *cachedRelease `json:"release,omitempty"`
}

type ghRelease struct {
	TagName     string    `json:"tag_name"`
	HTMLURL     string    `json:"html_url"`
	Body        string    `json:"body"`
	Draft       bool      `json:"draft"`
	Prerelease  bool      `json:"prerelease"`
	PublishedAt string    `json:"published_at"`
	Assets      []ghAsset `json:"assets"`
}

type ghAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
}

// ApplyFunc replaces the running application with the verified downloaded archive.
type ApplyFunc func(ctx context.Context, archivePath, assetName, targetVersion string) error

// Option configures a Manager.
type Option func(*Manager)

// WithLogger sets the structured logger for update operations.
func WithLogger(logger *slog.Logger) Option {
	return func(m *Manager) {
		if logger != nil {
			m.logger = logger
		}
	}
}

// WithOnStatus registers a callback invoked whenever Status changes.
func WithOnStatus(fn func(Status)) Option {
	return func(m *Manager) {
		m.onStatus = fn
	}
}

// WithAPIBaseURL overrides the GitHub API base URL (for testing).
func WithAPIBaseURL(baseURL string) Option {
	return func(m *Manager) {
		if strings.TrimSpace(baseURL) != "" {
			m.apiBaseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
		}
	}
}

// WithRepo overrides the "<owner>/<repo>" slug checked for releases.
func WithRepo(repo string) Option {
	return func(m *Manager) {
		if strings.TrimSpace(repo) != "" {
			m.repo = strings.TrimSpace(repo)
		}
	}
}

// WithPublicKey overrides the embedded Ed25519 public key used to verify SHA256SUMS.txt.sig.
func WithPublicKey(pubKey string) Option {
	return func(m *Manager) {
		m.publicKeyRaw = strings.TrimSpace(pubKey)
	}
}

// WithHTTPClient overrides the HTTP client used for release checks and artifact downloads.
func WithHTTPClient(client *http.Client) Option {
	return func(m *Manager) {
		if client != nil {
			m.httpClient = client
			m.downloadClient = client
		}
	}
}

// WithAllowInsecureHTTP allows plain HTTP URLs and arbitrary hosts (intended strictly for tests).
func WithAllowInsecureHTTP(allow bool) Option {
	return func(m *Manager) {
		m.allowInsecureHTTP = allow
	}
}

// WithCheckInterval overrides the minimum interval between automatic checks.
func WithCheckInterval(d time.Duration) Option {
	return func(m *Manager) {
		if d > 0 {
			m.checkInterval = d
		}
	}
}

// WithPlatform overrides GOOS and GOARCH detection (for testing).
func WithPlatform(goos, goarch string) Option {
	return func(m *Manager) {
		if goos != "" {
			m.goos = goos
		}
		if goarch != "" {
			m.goarch = goarch
		}
	}
}

// WithExecutablePath overrides os.Executable() lookup (for testing).
func WithExecutablePath(path string) Option {
	return func(m *Manager) {
		m.execPath = path
	}
}

// WithApplyFunc overrides the platform installation step (for testing).
func WithApplyFunc(fn ApplyFunc) Option {
	return func(m *Manager) {
		m.applyFunc = fn
	}
}

// Manager coordinates checking GitHub Releases, verifying Ed25519 signatures and SHA-256 checksums,
// and applying verified self-updates.
type Manager struct {
	cacheDir          string
	currentVersion    string
	repo              string
	apiBaseURL        string
	publicKeyRaw      string
	publicKey         ed25519.PublicKey
	checkInterval     time.Duration
	goos              string
	goarch            string
	execPath          string
	allowInsecureHTTP bool
	httpClient        *http.Client
	downloadClient    *http.Client
	logger            *slog.Logger
	onStatus          func(Status)
	applyFunc         ApplyFunc
	now               func() time.Time

	mu            sync.RWMutex
	opMu          sync.Mutex
	status        Status
	latestRelease *cachedRelease
}

// NewManager constructs an update Manager for cacheDir and currentVersion.
func NewManager(cacheDir, currentVersion string, opts ...Option) *Manager {
	m := &Manager{
		cacheDir:       cacheDir,
		currentVersion: strings.TrimSpace(currentVersion),
		repo:           DefaultRepo(),
		apiBaseURL:     defaultAPIBaseURL,
		publicKeyRaw:   DefaultPublicKey(),
		checkInterval:  defaultCheckInterval,
		goos:           runtime.GOOS,
		goarch:         runtime.GOARCH,
		logger:         slog.Default(),
		now:            time.Now,
	}
	if m.currentVersion == "" {
		m.currentVersion = "dev"
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}

	if m.publicKeyRaw != "" {
		if pub, err := ParsePublicKey(m.publicKeyRaw); err == nil {
			m.publicKey = pub
		} else {
			m.logger.Warn("invalid embedded update signing public key", "error", err)
		}
	}

	if m.httpClient == nil {
		m.httpClient = m.newHTTPClient(15 * time.Second)
	}
	if m.downloadClient == nil {
		m.downloadClient = m.newHTTPClient(5 * time.Minute)
	}

	_, isSemVer := ParseSemVer(m.currentVersion)
	m.status = Status{
		State:          StateIdle,
		CurrentVersion: m.currentVersion,
		IsDevBuild:     !isSemVer,
		SignedBuild:    len(m.publicKey) == ed25519.PublicKeySize,
	}
	return m
}

func (m *Manager) newHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if !m.allowInsecureHTTP {
				if err := ValidateReleaseURL(req.URL.String()); err != nil {
					return fmt.Errorf("blocked redirect: %w", err)
				}
			}
			return nil
		},
	}
}

// Status returns a snapshot of the current update status.
func (m *Manager) Status() Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.status
}

// SetOnStatus replaces the status notification callback.
func (m *Manager) SetOnStatus(fn func(Status)) {
	m.mu.Lock()
	m.onStatus = fn
	m.mu.Unlock()
}

// CleanupOldFiles removes leftover backup binaries created by a previous update (e.g. zond.exe.old on Windows).
func (m *Manager) CleanupOldFiles() {
	exe, err := m.resolveExecutablePath()
	if err != nil || exe == "" {
		return
	}
	cleanupOldPlatformFiles(exe, m.logger)
}

// Check checks GitHub Releases for a newer stable version.
// When force is false, a recent cached check within checkInterval is reused without making a network request.
func (m *Manager) Check(ctx context.Context, force bool) (Status, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	cache := m.loadCache()
	now := m.now().UTC()
	if !force && cache != nil && cache.Release != nil && !cache.CheckedAt.IsZero() && now.Sub(cache.CheckedAt) < m.checkInterval {
		st := m.evaluateRelease(cache.Release, cache.CheckedAt)
		m.setStatus(st, cache.Release)
		return st, nil
	}

	checking := m.Status()
	checking.State = StateChecking
	checking.Error = ""
	m.setStatus(checking, m.getLatestRelease())

	etag := ""
	if cache != nil {
		etag = cache.ETag
	}

	rel, nextETag, notModified, err := m.fetchLatestStableRelease(ctx, etag)
	if err != nil {
		errStatus := m.Status()
		errStatus.State = StateError
		errStatus.Error = err.Error()
		m.setStatus(errStatus, m.getLatestRelease())
		return errStatus, err
	}

	if notModified {
		if cache != nil && cache.Release != nil {
			rel = cache.Release
			nextETag = cache.ETag
		} else {
			// Cache disappeared between check and 304; fetch without ETag once.
			rel, nextETag, _, err = m.fetchLatestStableRelease(ctx, "")
			if err != nil {
				errStatus := m.Status()
				errStatus.State = StateError
				errStatus.Error = err.Error()
				m.setStatus(errStatus, m.getLatestRelease())
				return errStatus, err
			}
		}
	}

	checkedAt := m.now().UTC()
	m.saveCache(&checkCache{
		ETag:      nextETag,
		CheckedAt: checkedAt,
		Release:   rel,
	})

	st := m.evaluateRelease(rel, checkedAt)
	m.setStatus(st, rel)
	return st, nil
}

// Install downloads, cryptographically verifies (Ed25519 signature + SHA-256), and applies the latest stable release.
// On success, the replacement is staged (or swapped) and a detached relaunch helper is waiting for this process to exit.
func (m *Manager) Install(ctx context.Context) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	st := m.Status()
	rel := m.getLatestRelease()
	if !st.Available || rel == nil {
		return errors.New("no newer stable release is available to install")
	}
	if len(m.publicKey) != ed25519.PublicKeySize {
		return ErrNoSigningKey
	}
	if !st.CanAutoInstall {
		if st.ManualHint != "" {
			return fmt.Errorf("automatic update is unavailable for this installation (%s); run: %s", st.InstallMode, st.ManualHint)
		}
		return fmt.Errorf("automatic update is unavailable for this installation (%s)", st.InstallMode)
	}

	checksumsAsset, ok := findAsset(rel.Assets, checksumsAssetName)
	if !ok {
		return fmt.Errorf("release %s does not include %s", rel.TagName, checksumsAssetName)
	}
	sigAsset, ok := findAsset(rel.Assets, signatureAssetName)
	if !ok {
		return ErrSignatureMissing
	}
	targetAsset, ok := findAsset(rel.Assets, st.AssetName)
	if !ok {
		return fmt.Errorf("release %s does not include %s", rel.TagName, st.AssetName)
	}

	setErr := func(err error) error {
		cur := m.Status()
		cur.State = StateError
		cur.Error = err.Error()
		m.setStatus(cur, rel)
		return err
	}

	dlStatus := st
	dlStatus.State = StateDownloading
	dlStatus.Error = ""
	dlStatus.DownloadedBytes = 0
	dlStatus.TotalBytes = targetAsset.Size
	m.setStatus(dlStatus, rel)

	// 1. Download SHA256SUMS.txt and SHA256SUMS.txt.sig and verify Ed25519 signature FIRST.
	checksumsBytes, err := m.downloadBytes(ctx, checksumsAsset.DownloadURL, maxMetadataBytes)
	if err != nil {
		return setErr(fmt.Errorf("download %s: %w", checksumsAssetName, err))
	}
	sigBytes, err := m.downloadBytes(ctx, sigAsset.DownloadURL, maxMetadataBytes)
	if err != nil {
		return setErr(fmt.Errorf("download %s: %w", signatureAssetName, err))
	}
	if err := VerifySignature(m.publicKey, checksumsBytes, sigBytes); err != nil {
		return setErr(err)
	}

	sums, err := ParseSHA256Sums(checksumsBytes)
	if err != nil {
		return setErr(fmt.Errorf("parse %s: %w", checksumsAssetName, err))
	}
	expectedHash, ok := sums[targetAsset.Name]
	if !ok {
		return setErr(fmt.Errorf("%w: %s", ErrChecksumMissing, targetAsset.Name))
	}

	// 2. Download the release archive into cacheDir/updates/<version>/ with progress updates.
	updatesDir := filepath.Join(m.cacheDir, "updates", sanitizeDirSegment(rel.TagName))
	if err := os.MkdirAll(updatesDir, 0o700); err != nil {
		return setErr(fmt.Errorf("create updates staging dir: %w", err))
	}
	archivePath := filepath.Join(updatesDir, targetAsset.Name)
	if err := m.downloadToFile(ctx, targetAsset.DownloadURL, archivePath, targetAsset.Size, func(done, total int64) {
		cur := m.Status()
		cur.State = StateDownloading
		cur.DownloadedBytes = done
		if total > 0 {
			cur.TotalBytes = total
		}
		m.setStatus(cur, rel)
	}); err != nil {
		_ = os.Remove(archivePath)
		return setErr(fmt.Errorf("download %s: %w", targetAsset.Name, err))
	}

	// 3. Verify SHA-256 of the downloaded archive against the signed manifest.
	if err := VerifyFileSHA256(archivePath, expectedHash); err != nil {
		_ = os.Remove(archivePath)
		return setErr(err)
	}

	// 4. Stage & apply platform update.
	instStatus := m.Status()
	instStatus.State = StateInstalling
	instStatus.Error = ""
	m.setStatus(instStatus, rel)

	if m.applyFunc != nil {
		if err := m.applyFunc(ctx, archivePath, targetAsset.Name, rel.TagName); err != nil {
			return setErr(err)
		}
		return nil
	}

	exePath, err := m.resolveExecutablePath()
	if err != nil {
		return setErr(fmt.Errorf("locate running executable: %w", err))
	}
	if err := applyPlatformUpdate(ctx, exePath, archivePath, targetAsset.Name, updatesDir, m.logger); err != nil {
		return setErr(err)
	}
	return nil
}

// ValidateReleaseURL ensures rawURL uses HTTPS and points to an official GitHub / GitHub Assets host.
func ValidateReleaseURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("unsupported URL scheme %q (https required)", u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return errors.New("missing URL host")
	}
	switch {
	case host == "github.com",
		host == "api.github.com",
		host == "codeload.github.com",
		strings.HasSuffix(host, ".githubusercontent.com"):
		return nil
	default:
		return fmt.Errorf("disallowed update host %q", host)
	}
}

func (m *Manager) fetchLatestStableRelease(ctx context.Context, etag string) (*cachedRelease, string, bool, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/releases/latest", m.apiBaseURL, m.repo)
	if !m.allowInsecureHTTP {
		if err := ValidateReleaseURL(endpoint); err != nil {
			return nil, "", false, err
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return nil, "", false, fmt.Errorf("build release check request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Zond/"+m.currentVersion)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, "", false, fmt.Errorf("check latest release: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified {
		return nil, etag, true, nil
	}
	if resp.StatusCode == http.StatusNotFound {
		// Repository has no published stable release yet.
		return nil, "", false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", false, fmt.Errorf("GitHub API returned HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataBytes+1))
	if err != nil {
		return nil, "", false, fmt.Errorf("read release metadata: %w", err)
	}
	if len(body) > maxMetadataBytes {
		return nil, "", false, errors.New("release metadata response exceeds size limit")
	}

	var gh ghRelease
	if err := json.Unmarshal(body, &gh); err != nil {
		return nil, "", false, fmt.Errorf("parse release metadata: %w", err)
	}

	// Enforce stable releases only.
	if gh.Draft || gh.Prerelease {
		return nil, resp.Header.Get("ETag"), false, nil
	}
	ver, ok := ParseSemVer(gh.TagName)
	if !ok || !ver.IsStable() {
		return nil, resp.Header.Get("ETag"), false, nil
	}

	if gh.HTMLURL != "" && !m.allowInsecureHTTP {
		if err := ValidateReleaseURL(gh.HTMLURL); err != nil {
			return nil, "", false, fmt.Errorf("invalid release HTML URL: %w", err)
		}
	}

	assets := make([]releaseAsset, 0, len(gh.Assets))
	for _, a := range gh.Assets {
		if a.Name == "" || a.BrowserDownloadURL == "" {
			continue
		}
		if !m.allowInsecureHTTP {
			if err := ValidateReleaseURL(a.BrowserDownloadURL); err != nil {
				continue
			}
		}
		assets = append(assets, releaseAsset{
			Name:        a.Name,
			DownloadURL: a.BrowserDownloadURL,
			Size:        a.Size,
		})
	}

	return &cachedRelease{
		TagName:     ver.String(),
		HTMLURL:     gh.HTMLURL,
		Body:        truncateRunes(strings.TrimSpace(gh.Body), maxReleaseNotesRunes),
		PublishedAt: strings.TrimSpace(gh.PublishedAt),
		Assets:      assets,
	}, resp.Header.Get("ETag"), false, nil
}

func (m *Manager) evaluateRelease(rel *cachedRelease, checkedAt time.Time) Status {
	curVer, curIsSemVer := ParseSemVer(m.currentVersion)
	signedBuild := len(m.publicKey) == ed25519.PublicKeySize

	st := Status{
		State:          StateUpToDate,
		CurrentVersion: m.currentVersion,
		IsDevBuild:     !curIsSemVer,
		SignedBuild:    signedBuild,
	}
	if !checkedAt.IsZero() {
		st.CheckedAt = checkedAt.UTC().Format(time.RFC3339)
	}

	if rel == nil {
		return st
	}

	latestVer, ok := ParseSemVer(rel.TagName)
	if !ok || !latestVer.IsStable() {
		return st
	}

	st.LatestVersion = latestVer.String()
	st.ReleaseURL = rel.HTMLURL
	st.ReleaseNotes = rel.Body
	st.PublishedAt = rel.PublishedAt

	// Do not nag development builds with update alerts; still expose LatestVersion in About.
	if !curIsSemVer {
		st.Available = false
		st.State = StateUpToDate
		st.InstallMode = InstallModeManual
		return st
	}

	if CompareSemVer(latestVer, curVer) <= 0 {
		st.Available = false
		st.State = StateUpToDate
		return st
	}

	st.Available = true
	st.State = StateAvailable

	expectedAsset := expectedAssetName(m.goos, m.goarch, latestVer.CoreString())
	if asset, found := findAsset(rel.Assets, expectedAsset); found {
		st.AssetName = asset.Name
		st.AssetSize = asset.Size
	}

	_, hasChecksums := findAsset(rel.Assets, checksumsAssetName)
	_, hasSig := findAsset(rel.Assets, signatureAssetName)

	exePath, _ := m.resolveExecutablePath()
	mode, manualHint := detectInstallMode(m.goos, m.goarch, exePath, latestVer.CoreString())
	st.InstallMode = mode
	st.ManualHint = manualHint

	st.CanAutoInstall = mode == InstallModeAuto &&
		signedBuild &&
		st.AssetName != "" &&
		hasChecksums &&
		hasSig

	return st
}

func (m *Manager) downloadBytes(ctx context.Context, rawURL string, limit int64) ([]byte, error) {
	if !m.allowInsecureHTTP {
		if err := ValidateReleaseURL(rawURL); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Zond/"+m.currentVersion)

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds %d byte limit", limit)
	}
	return data, nil
}

func (m *Manager) downloadToFile(
	ctx context.Context,
	rawURL, destPath string,
	expectedSize int64,
	onProgress func(done, total int64),
) error {
	if !m.allowInsecureHTTP {
		if err := ValidateReleaseURL(rawURL); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Zond/"+m.currentVersion)

	resp, err := m.downloadClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	total := resp.ContentLength
	if total <= 0 {
		total = expectedSize
	}
	if total > maxArtifactBytes {
		return fmt.Errorf("artifact size %d exceeds maximum allowed %d bytes", total, maxArtifactBytes)
	}

	tmpPath := destPath + ".part"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create temp download file: %w", err)
	}

	cleanupTmp := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}

	buf := make([]byte, 32*1024)
	var written int64
	lastEmit := time.Time{}

	for {
		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			written += int64(n)
			if written > maxArtifactBytes {
				cleanupTmp()
				return fmt.Errorf("downloaded artifact exceeds %d byte limit", maxArtifactBytes)
			}
			if _, wErr := f.Write(buf[:n]); wErr != nil {
				cleanupTmp()
				return fmt.Errorf("write download file: %w", wErr)
			}
			if onProgress != nil && (lastEmit.IsZero() || time.Since(lastEmit) >= 150*time.Millisecond) {
				lastEmit = time.Now()
				onProgress(written, total)
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				break
			}
			cleanupTmp()
			return fmt.Errorf("read download stream: %w", rErr)
		}
	}

	if err := f.Sync(); err != nil {
		cleanupTmp()
		return fmt.Errorf("sync download file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close download file: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("finalize download file: %w", err)
	}
	if onProgress != nil {
		onProgress(written, total)
	}
	return nil
}

func (m *Manager) setStatus(st Status, rel *cachedRelease) {
	m.mu.Lock()
	m.status = st
	m.latestRelease = rel
	cb := m.onStatus
	m.mu.Unlock()
	if cb != nil {
		cb(st)
	}
}

func (m *Manager) getLatestRelease() *cachedRelease {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.latestRelease
}

func (m *Manager) cachePath() string {
	if m.cacheDir == "" {
		return ""
	}
	return filepath.Join(m.cacheDir, cacheFilename)
}

func (m *Manager) loadCache() *checkCache {
	path := m.cachePath()
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var c checkCache
	if err := json.Unmarshal(data, &c); err != nil {
		return nil
	}
	return &c
}

func (m *Manager) saveCache(c *checkCache) {
	path := m.cachePath()
	if path == "" || c == nil {
		return
	}
	if err := storage.WriteJSONAtomic(path, c); err != nil {
		m.logger.Warn("failed to persist update check cache", "error", err)
	}
}

func (m *Manager) resolveExecutablePath() (string, error) {
	if m.execPath != "" {
		return m.execPath, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil {
		return resolved, nil
	}
	return exe, nil
}

func findAsset(assets []releaseAsset, name string) (releaseAsset, bool) {
	if name == "" {
		return releaseAsset{}, false
	}
	for _, a := range assets {
		if a.Name == name {
			return a, true
		}
	}
	return releaseAsset{}, false
}

func truncateRunes(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen]) + "…"
}

func sanitizeDirSegment(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "latest"
	}
	return b.String()
}
