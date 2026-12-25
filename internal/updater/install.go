package updater

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// expectedAssetName returns the GitHub Release archive name matching CI's artifact naming.
func expectedAssetName(goos, goarch, coreVersion string) string {
	if coreVersion == "" {
		return ""
	}
	switch goos {
	case "darwin":
		// Universal macOS binary (arm64 + amd64).
		return fmt.Sprintf("Zond-%s-darwin.zip", coreVersion)
	case "linux":
		return fmt.Sprintf("zond-%s-linux-%s.tar.gz", coreVersion, goarch)
	case "windows":
		return fmt.Sprintf("zond-%s-windows-%s.zip", coreVersion, goarch)
	default:
		return ""
	}
}

// detectInstallMode inspects the running executable path to determine whether in-place
// self-update is safe or whether the user should update via Homebrew, apt/dpkg, or manually.
func detectInstallMode(goos, goarch, exePath, coreVersion string) (mode, manualHint string) {
	if exePath == "" {
		return InstallModeManual, ""
	}
	clean := filepath.Clean(exePath)

	switch goos {
	case "darwin":
		appBundle, ok := macOSAppBundlePath(clean)
		if !ok {
			return InstallModeManual, ""
		}
		if isHomebrewCaskInstall(appBundle) {
			return InstallModeHomebrew, "brew upgrade --cask zond"
		}
		if !isDirWritable(filepath.Dir(appBundle)) || !isDirWritable(appBundle) {
			return InstallModeReadOnly, ""
		}
		return InstallModeAuto, ""

	case "linux":
		if isLinuxDebInstall(clean) {
			hint := fmt.Sprintf("sudo apt install ./zond_%s_%s.deb", coreVersion, goarch)
			return InstallModeDeb, hint
		}
		if !isDirWritable(filepath.Dir(clean)) {
			return InstallModeReadOnly, ""
		}
		return InstallModeAuto, ""

	case "windows":
		if !isDirWritable(filepath.Dir(clean)) {
			return InstallModeReadOnly, ""
		}
		return InstallModeAuto, ""

	default:
		return InstallModeManual, ""
	}
}

// macOSAppBundlePath returns the enclosing "*.app" path if exePath resides at
// "<something>.app/Contents/MacOS/<binary>".
func macOSAppBundlePath(exePath string) (string, bool) {
	dir := filepath.Dir(exePath) // .../Contents/MacOS
	if filepath.Base(dir) != "MacOS" {
		return "", false
	}
	contents := filepath.Dir(dir) // .../Contents
	if filepath.Base(contents) != "Contents" {
		return "", false
	}
	bundle := filepath.Dir(contents) // .../Zond.app
	if !strings.HasSuffix(strings.ToLower(bundle), ".app") {
		return "", false
	}
	return bundle, true
}

func isHomebrewCaskInstall(appBundle string) bool {
	slash := filepath.ToSlash(appBundle)
	if strings.Contains(slash, "/Caskroom/zond/") {
		return true
	}
	// If installed into /Applications/Zond.app via Homebrew Cask, Caskroom/zond exists.
	if slash == "/Applications/Zond.app" {
		for _, caskDir := range []string{
			"/opt/homebrew/Caskroom/zond",
			"/usr/local/Caskroom/zond",
		} {
			if info, err := os.Stat(caskDir); err == nil && info.IsDir() {
				return true
			}
		}
	}
	return false
}

func isLinuxDebInstall(exePath string) bool {
	slash := filepath.ToSlash(exePath)
	if slash == "/usr/bin/zond" {
		return true
	}
	return strings.HasPrefix(slash, "/usr/bin/") || strings.HasPrefix(slash, "/usr/local/bin/")
}

func isDirWritable(dir string) bool {
	f, err := os.CreateTemp(dir, ".zond-write-check-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

// ValidateZipArchive checks that no entry in zipPath escapes the extraction root (zip-slip)
// or contains absolute paths.
func ValidateZipArchive(zipPath string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("open zip archive: %w", err)
	}
	defer func() { _ = r.Close() }()

	if len(r.File) == 0 {
		return errors.New("zip archive is empty")
	}
	for _, f := range r.File {
		if err := validateArchiveEntryPath(f.Name); err != nil {
			return err
		}
	}
	return nil
}

// ExtractSingleFileFromZip finds the first file in zipPath whose base name equals targetBaseName
// (e.g. "zond.exe") and writes it atomically to destPath.
func ExtractSingleFileFromZip(zipPath, targetBaseName, destPath string, mode os.FileMode) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("open zip archive: %w", err)
	}
	defer func() { _ = r.Close() }()

	for _, f := range r.File {
		if err := validateArchiveEntryPath(f.Name); err != nil {
			return err
		}
		if f.FileInfo().IsDir() || f.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if !strings.EqualFold(filepath.Base(f.Name), targetBaseName) {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return fmt.Errorf("open zip entry %q: %w", f.Name, err)
		}
		err = writeLimitedFile(destPath, rc, mode, maxArtifactBytes)
		_ = rc.Close()
		return err
	}
	return fmt.Errorf("binary %q not found in zip archive", targetBaseName)
}

// ExtractSingleFileFromTarGz finds the first regular file in tarGzPath whose base name equals
// targetBaseName (e.g. "zond") and writes it to destPath with mode.
func ExtractSingleFileFromTarGz(tarGzPath, targetBaseName, destPath string, mode os.FileMode) error {
	f, err := os.Open(tarGzPath)
	if err != nil {
		return fmt.Errorf("open tar.gz archive: %w", err)
	}
	defer func() { _ = f.Close() }()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("open gzip stream: %w", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar header: %w", err)
		}
		if err := validateArchiveEntryPath(hdr.Name); err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if filepath.Base(hdr.Name) != targetBaseName {
			continue
		}
		return writeLimitedFile(destPath, tr, mode, maxArtifactBytes)
	}
	return fmt.Errorf("binary %q not found in tar.gz archive", targetBaseName)
}

func validateArchiveEntryPath(name string) error {
	if name == "" {
		return errors.New("archive contains empty entry name")
	}
	normalized := strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(normalized, "/") || strings.Contains(normalized, ":") {
		return fmt.Errorf("archive contains disallowed absolute path %q", name)
	}
	cleaned := filepath.Clean(filepath.FromSlash(normalized))
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("archive contains path traversal entry %q", name)
	}
	return nil
}

func writeLimitedFile(destPath string, src io.Reader, mode os.FileMode, limit int64) error {
	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return fmt.Errorf("create extracted file: %w", err)
	}
	n, err := io.Copy(f, io.LimitReader(src, limit+1))
	if err != nil {
		_ = f.Close()
		_ = os.Remove(destPath)
		return fmt.Errorf("extract file: %w", err)
	}
	if n > limit {
		_ = f.Close()
		_ = os.Remove(destPath)
		return fmt.Errorf("extracted file exceeds %d byte limit", limit)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(destPath)
		return fmt.Errorf("sync extracted file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(destPath)
		return fmt.Errorf("close extracted file: %w", err)
	}
	return nil
}
