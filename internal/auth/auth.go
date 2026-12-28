// Package auth turns a gateway key into the source that owns it.
//
// These are the gateway's own keys, one per source (laptop, phone, swarm).
// They are not OpenAI or Anthropic keys.
package auth

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/alanyangrice/agentgate/internal/core"
)

// Keyring maps gateway keys to sources. It stores only hashes of the keys,
// so a lookup takes the same time whether or not a key is close to a real
// one.
type Keyring struct {
	byHash map[[sha256.Size]byte]core.Source
}

// NewKeyring builds a Keyring from key to source pairs.
func NewKeyring(keys map[string]core.Source) (*Keyring, error) {
	k := &Keyring{byHash: make(map[[sha256.Size]byte]core.Source, len(keys))}
	for key, src := range keys {
		if key == "" {
			return nil, fmt.Errorf("source %q has an empty key", src.Name)
		}
		if src.Name == "" {
			return nil, errors.New("a key has no source name")
		}
		k.byHash[sha256.Sum256([]byte(key))] = src
	}
	return k, nil
}

// Source returns the source that owns the key sent with r, if any. The key
// travels the way OpenAI clients send it: "Authorization: Bearer <key>".
func (k *Keyring) Source(r *http.Request) (core.Source, bool) {
	key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || key == "" {
		return core.Source{}, false
	}
	src, ok := k.byHash[sha256.Sum256([]byte(key))]
	return src, ok
}
