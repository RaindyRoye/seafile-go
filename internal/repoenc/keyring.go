package repoenc

import (
	"sync"
	"time"
)

// Keyring remembers unlocked libraries for a while, per user, exactly like the
// official passwd-mgr keeps decrypted keys in memory and reaps them after an
// hour (server/passwd-mgr.c). Nothing is written to disk: a restart asks
// everyone for their library password again.
type Keyring struct {
	mu  sync.Mutex
	m   map[string]entry
	ttl time.Duration
	now func() time.Time
}

type entry struct {
	c     *Cipher
	until time.Time
}

// NewKeyring builds an empty keyring with the official one-hour lifetime.
func NewKeyring() *Keyring {
	return &Keyring{m: map[string]entry{}, ttl: time.Hour, now: time.Now}
}

func key(repoID, user string) string { return repoID + "." + user }

// Put stores the cipher of one user on one library.
func (k *Keyring) Put(repoID, user string, c *Cipher) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.m[key(repoID, user)] = entry{c: c, until: k.now().Add(k.ttl)}
}

// Get returns the cipher if this user unlocked this library recently.
func (k *Keyring) Get(repoID, user string) *Cipher {
	k.mu.Lock()
	defer k.mu.Unlock()
	kk := key(repoID, user)
	e, ok := k.m[kk]
	if !ok || k.now().After(e.until) {
		delete(k.m, kk)
		return nil
	}
	return e.c
}

// Has reports whether a cipher is cached, which is what "library password has
// been set" means to the client.
func (k *Keyring) Has(repoID, user string) bool { return k.Get(repoID, user) != nil }

// Drop forgets one library, e.g. after the password changed.
func (k *Keyring) Drop(repoID, user string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.m, key(repoID, user))
}
