// Package secret keeps the iCloud session in the desktop keyring (the
// Secret Service: gnome-keyring, KWallet, KeePassXC). There is no fallback to a
// plain file: without a keyring, nothing is saved.
package secret

import (
	"errors"

	"github.com/zalando/go-keyring"
)

const service = "licloud"

// Store implements apple.SessionStore for one Apple ID.
type Store struct{ AppleID string }

// Load returns the saved session, or nil.
func (s Store) Load() ([]byte, error) {
	v, err := keyring.Get(service, s.AppleID)
	if errors.Is(err, keyring.ErrNotFound) {
		return nil, nil
	}
	return []byte(v), err
}

// Save replaces the saved session.
func (s Store) Save(b []byte) error { return keyring.Set(service, s.AppleID, string(b)) }

// Clear removes it.
func (s Store) Clear() error {
	if err := keyring.Delete(service, s.AppleID); err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return err
	}
	return nil
}
