package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zond-app/zond/internal/domain"
)

// CacheStore manages drafts, last responses, and reflection schema caches in os.UserCacheDir().
type CacheStore struct {
	baseDir          string
	maxResponseBytes int64
}

// NewCacheStore initializes a CacheStore rooted at cacheDir.
func NewCacheStore(cacheDir string, maxResponseBytes int64) *CacheStore {
	if maxResponseBytes <= 0 {
		maxResponseBytes = 4 * 1024 * 1024
	}
	return &CacheStore{
		baseDir:          cacheDir,
		maxResponseBytes: maxResponseBytes,
	}
}

func cacheKeyHash(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// SaveDraft persists an unsaved editor draft with 0600 permissions.
func (c *CacheStore) SaveDraft(draft domain.Draft) error {
	draft.SavedAt = time.Now().UTC()
	// Strip secret variable values from drafts as well.
	draft.Request.Variables = stripSecretValues(draft.Request.Variables)
	path := filepath.Join(c.baseDir, "drafts", draft.WorkspaceID, cacheKeyHash(draft.Key)+".json")
	return WriteJSONAtomic(path, draft)
}

// DeleteDraft removes a saved draft once the user saves or discards changes.
func (c *CacheStore) DeleteDraft(workspaceID, key string) error {
	path := filepath.Join(c.baseDir, "drafts", workspaceID, cacheKeyHash(key)+".json")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove draft: %w", err)
	}
	return nil
}

// LoadDrafts loads all drafts for a workspace.
func (c *CacheStore) LoadDrafts(workspaceID string) ([]domain.Draft, error) {
	dir := filepath.Join(c.baseDir, "drafts", workspaceID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read drafts dir: %w", err)
	}
	out := make([]domain.Draft, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		var d domain.Draft
		if _, err := ReadJSONFile(filepath.Join(dir, e.Name()), &d); err != nil {
			continue
		}
		out = append(out, d)
	}
	return out, nil
}

// SaveLastResponse caches the latest response for a request item (never login responses),
// enforcing size limit and 0600 permissions.
func (c *CacheStore) SaveLastResponse(workspaceID, itemKey string, resp domain.ExecutionResponse) error {
	data, err := json.Marshal(resp)
	if err != nil {
		return fmt.Errorf("marshal cached response: %w", err)
	}
	if int64(len(data)) > c.maxResponseBytes {
		trimmed := resp
		trimmed.RawBody = ""
		trimmed.FormattedJSON = ""
		trimmed.HexPreview = ""
		trimmed.GRPCDetails = nil
		trimmed.GRPCErrorDetails = nil
		trimmed.Truncated = true
		data, err = json.Marshal(trimmed)
		if err != nil {
			return fmt.Errorf("marshal trimmed cached response: %w", err)
		}
	}
	path := filepath.Join(c.baseDir, "responses", workspaceID, cacheKeyHash(itemKey)+".json")
	return WriteBytesAtomic(path, data)
}

// LoadLastResponse reads the cached last response for a request item.
func (c *CacheStore) LoadLastResponse(workspaceID, itemKey string) (*domain.ExecutionResponse, error) {
	path := filepath.Join(c.baseDir, "responses", workspaceID, cacheKeyHash(itemKey)+".json")
	var resp domain.ExecutionResponse
	if _, err := ReadJSONFile(path, &resp); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &resp, nil
}

// ReflectionCacheEntry stores a cached FileDescriptorSet fetched via gRPC Reflection,
// partitioned by server target, environment, and auth profile (§4.3).
type ReflectionCacheEntry struct {
	Target           string    `json:"target"`
	Environment      string    `json:"environment"`
	AuthProfileID    string    `json:"authProfileId"`
	ContentHash      string    `json:"contentHash"`
	DescriptorSetB64 string    `json:"descriptorSetB64"`
	FetchedAt        time.Time `json:"fetchedAt"`
}

// SaveReflectionCache persists a reflection cache entry.
func (c *CacheStore) SaveReflectionCache(workspaceID string, entry ReflectionCacheEntry) error {
	key := cacheKeyHash(entry.Target, entry.Environment, entry.AuthProfileID)
	path := filepath.Join(c.baseDir, "reflection", workspaceID, key+".json")
	return WriteJSONAtomic(path, entry)
}

// DeleteWorkspaceData removes all cached drafts, responses, and reflection schemas for workspaceID.
func (c *CacheStore) DeleteWorkspaceData(workspaceID string) error {
	if err := ValidateID(workspaceID); err != nil {
		return err
	}
	var errs []error
	for _, sub := range []string{"drafts", "responses", "reflection"} {
		dir := filepath.Join(c.baseDir, sub, workspaceID)
		if err := os.RemoveAll(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove %s cache: %w", sub, err))
		}
	}
	return errors.Join(errs...)
}

// LoadReflectionCache retrieves a cached reflection snapshot for target/env/authProfile.
func (c *CacheStore) LoadReflectionCache(workspaceID, target, envName, authProfileID string) (*ReflectionCacheEntry, error) {
	key := cacheKeyHash(target, envName, authProfileID)
	path := filepath.Join(c.baseDir, "reflection", workspaceID, key+".json")
	var entry ReflectionCacheEntry
	if _, err := ReadJSONFile(path, &entry); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &entry, nil
}
