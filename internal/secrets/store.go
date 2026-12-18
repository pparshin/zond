package secrets

import (
	"errors"
	"fmt"
	"sync"

	"github.com/zalando/go-keyring"
)

const keyringService = "zond"

// ErrNotFound is returned when a secret has no stored value.
var ErrNotFound = errors.New("secret not found")

// Store defines secret storage operations scoped by workspace, environment, and name.
type Store interface {
	Get(workspaceID, envName, name string) (string, error)
	Set(workspaceID, envName, name, value string) error
	Delete(workspaceID, envName, name string) error
	UsingSessionFallback() bool
}

// KeyringStore stores secrets in the OS Keychain / Secret Service via go-keyring,
// falling back to in-memory session storage if the system keyring is unavailable.
type KeyringStore struct {
	mu              sync.RWMutex
	sessionFallback bool
	session         map[string]string
}

// NewKeyringStore creates a KeyringStore backed by OS Keychain / Secret Service.
func NewKeyringStore() *KeyringStore {
	return &KeyringStore{
		session: make(map[string]string),
	}
}

func secretKey(workspaceID, envName, name string) string {
	return fmt.Sprintf("%s/%s/%s", workspaceID, envName, name)
}

// UsingSessionFallback reports whether secrets are currently kept in memory for this session
// because the OS secret store could not be reached.
func (s *KeyringStore) UsingSessionFallback() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sessionFallback
}

// Get retrieves a secret value.
func (s *KeyringStore) Get(workspaceID, envName, name string) (string, error) {
	k := secretKey(workspaceID, envName, name)

	s.mu.RLock()
	if val, ok := s.session[k]; ok {
		s.mu.RUnlock()
		return val, nil
	}
	fallback := s.sessionFallback
	s.mu.RUnlock()

	if fallback {
		return "", fmt.Errorf("%w: %s", ErrNotFound, name)
	}

	val, err := keyring.Get(keyringService, k)
	if err != nil {
		if errors.Is(err, keyring.ErrNotFound) {
			return "", fmt.Errorf("%w: %s", ErrNotFound, name)
		}
		// OS Secret Service / Keychain unavailable — switch to session fallback.
		s.mu.Lock()
		s.sessionFallback = true
		s.mu.Unlock()
		return "", fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	return val, nil
}

// Set stores a secret value.
func (s *KeyringStore) Set(workspaceID, envName, name, value string) error {
	k := secretKey(workspaceID, envName, name)

	s.mu.RLock()
	fallback := s.sessionFallback
	s.mu.RUnlock()

	if fallback {
		s.mu.Lock()
		s.session[k] = value
		s.mu.Unlock()
		return nil
	}

	if err := keyring.Set(keyringService, k, value); err == nil {
		s.mu.Lock()
		delete(s.session, k)
		s.mu.Unlock()
		return nil
	}
	s.mu.Lock()
	s.sessionFallback = true
	s.session[k] = value
	s.mu.Unlock()
	return nil
}

// Delete removes a secret value.
func (s *KeyringStore) Delete(workspaceID, envName, name string) error {
	k := secretKey(workspaceID, envName, name)

	s.mu.Lock()
	delete(s.session, k)
	fallback := s.sessionFallback
	s.mu.Unlock()

	if fallback {
		return nil
	}
	err := keyring.Delete(keyringService, k)
	if err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return fmt.Errorf("delete secret %s: %w", name, err)
	}
	return nil
}

// MemoryStore is an in-memory Store for unit and integration tests.
type MemoryStore struct {
	mu      sync.RWMutex
	entries map[string]string
}

// NewMemoryStore creates an empty in-memory secret store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		entries: make(map[string]string),
	}
}

func (m *MemoryStore) Get(workspaceID, envName, name string) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.entries[secretKey(workspaceID, envName, name)]
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	return v, nil
}

func (m *MemoryStore) Set(workspaceID, envName, name, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[secretKey(workspaceID, envName, name)] = value
	return nil
}

func (m *MemoryStore) Delete(workspaceID, envName, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, secretKey(workspaceID, envName, name))
	return nil
}

func (m *MemoryStore) UsingSessionFallback() bool {
	return false
}
