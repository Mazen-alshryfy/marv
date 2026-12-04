package router

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/mwpastore/marv/internal/store"
)

// NormalizeSessionID hashes client-controlled session identifiers to a fixed-size
// token so unbounded headers or body fields can never bloat session map keys.
func NormalizeSessionID(raw string) string {
	if raw == "" {
		return ""
	}
	h := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(h[:16])
}

// Sticky-session state lives in internal/store; these aliases keep the router's
// existing names (and JSON shapes) for its callers.
type (
	SessionKey   = store.SessionKey
	SessionPin   = store.SessionPin
	SessionStore = store.SessionStore
)
