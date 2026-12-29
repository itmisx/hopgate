// Package hostkeys remembers SSH host keys, like known_hosts.
package hostkeys

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"

	"github.com/itmisx/hopgate/internal/store"
)

type Store struct {
	db   *store.Store
	name string
	mu   sync.Mutex
	keys map[string]string // service -> authorized_keys format
}

// Load reads the keys that the database has under a name.
func Load(db *store.Store, name string) (*Store, error) {
	h := &Store{db: db, name: name, keys: map[string]string{}}
	b, err := db.Get(name)
	if b == nil || err != nil {
		return h, err
	}
	if err := json.Unmarshal(b, &h.keys); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return h, nil
}

func Marshal(k ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k)))
}

func (h *Store) Get(id string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.keys[id]
}

func (h *Store) Set(id string, k ssh.PublicKey) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.keys[id] = Marshal(k)
	return h.save()
}

func (h *Store) Delete(id string) error {
	return h.DeleteFunc(func(other string) bool { return other == id })
}

// DeleteService forgets a service whose keys are stored as id or, with its
// addresses, as "<id> <address>".
func (h *Store) DeleteService(id string) error {
	return h.DeleteFunc(func(other string) bool { return other == id || strings.HasPrefix(other, id+" ") })
}

// Reset forgets a service of this cluster and tells if there was a key.
func Reset(db *store.Store, service string) (found bool, err error) {
	h, err := Load(db, store.ManagedHostKeys)
	if err != nil {
		return false, err
	}
	before := len(h.keys)
	err = h.DeleteService(service)
	return len(h.keys) < before, err
}

func (h *Store) DeleteFunc(del func(id string) bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	before := len(h.keys)
	maps.DeleteFunc(h.keys, func(id, _ string) bool { return del(id) })
	if len(h.keys) == before {
		return nil
	}
	return h.save()
}

func (h *Store) save() error {
	b, err := json.MarshalIndent(h.keys, "", "  ")
	if err != nil {
		return err
	}
	return h.db.Put(h.name, b)
}

// Algorithms returns what to offer in the handshake so that the server presents
// the kind of key we remember.
func (h *Store) Algorithms(id string) []string {
	typ, _, _ := strings.Cut(h.Get(id), " ")
	switch typ {
	case "":
		return nil
	case ssh.KeyAlgoRSA:
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	}
	return []string{typ}
}
