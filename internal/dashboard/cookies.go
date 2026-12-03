package dashboard

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/mwpastore/marv/internal/config"
)

const (
	sessionCookieName = "marv_dashboard_session"
	pendingCookieName = "marv_dashboard_auth"
	pendingTTL        = 10 * time.Minute

	sealInfoSession = "marv/dashboard/session-cookie/v1"
	sealInfoPending = "marv/dashboard/pending-cookie/v1"
	sealKDFSalt     = "marv-dashboard-v1"
)

// sessionPayload is the authenticated user's identity sealed into the session
// cookie. The cookie is the session, so it survives pod restarts; revocation
// is bounded by Via/Org (see session()) and by the logout denylist.
type sessionPayload struct {
	Login   string `json:"login"`
	Avatar  string `json:"avatar,omitempty"`
	HTMLURL string `json:"html_url,omitempty"`
	// JTI identifies this session so logout can denylist it server-side.
	JTI string `json:"jti"`
	// Via records which allow-list entry authorised the login ("user" | "org"),
	// so a user-authorised cookie stays revocable by editing allowed_users even
	// when allowed_orgs is also configured.
	Via string `json:"via"`
	// Org records the authorizing organization when Via == "org", so removing
	// that org from allowed_orgs revokes its sessions on the next request.
	Org string `json:"org,omitempty"`
	IAT int64  `json:"iat"`
	EXP int64  `json:"exp"`
}

// SessionView is the public identity DTO returned by GET /dashboard/api/session.
// Internal session metadata (jti, via, org, iat, exp) is intentionally omitted.
type SessionView struct {
	Login   string `json:"login"`
	Avatar  string `json:"avatar,omitempty"`
	HTMLURL string `json:"html_url,omitempty"`
}

// pendingPayload seals the one-time OAuth state nonce + PKCE verifier for the
// short-lived pending-auth cookie, which makes the callback CSRF-safe.
type pendingPayload struct {
	State        string `json:"state"`
	CodeVerifier string `json:"code_verifier"`
	EXP          int64  `json:"exp"`
}

// cookieSealer seals the two dashboard cookies. Each purpose gets its own
// HKDF-derived AES-256-GCM key and its own GCM additional-data string, so a
// pending-auth cookie can never be replayed as a session cookie (or vice
// versa) even though both are derived from one configured secret.
//
// session_secret is required to be a base64 value decoding to at least 32
// random bytes (enforced fail-closed here and in config validation) because
// GET /dashboard/login hands sealed ciphertext to unauthenticated callers.
type cookieSealer struct {
	session cipher.AEAD
	pending cipher.AEAD
}

// newCookieSealer validates and decodes the configured base64 session secret
// and derives per-purpose AES-256-GCM keys with HKDF-SHA256.
func newCookieSealer(sessionSecret string) (*cookieSealer, error) {
	secretBytes, err := config.DecodeSessionSecret(sessionSecret)
	if err != nil {
		return nil, err
	}
	session, err := sealerFor(secretBytes, sealInfoSession)
	if err != nil {
		return nil, err
	}
	pending, err := sealerFor(secretBytes, sealInfoPending)
	if err != nil {
		return nil, err
	}
	return &cookieSealer{session: session, pending: pending}, nil
}

func sealerFor(secret []byte, info string) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, secret, []byte(sealKDFSalt), info, 32)
	if err != nil {
		return nil, fmt.Errorf("derive dashboard cookie key: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func seal(aead cipher.AEAD, aad string, payload any) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(aead.Seal(nonce, nonce, raw, []byte(aad))), nil
}

func open(aead cipher.AEAD, aad, sealed string, dst any) error {
	raw, err := base64.RawURLEncoding.DecodeString(sealed)
	if err != nil {
		return errors.New("malformed cookie encoding")
	}
	ns := aead.NonceSize()
	if len(raw) <= ns {
		return errors.New("malformed cookie encoding")
	}
	opened, err := aead.Open(nil, raw[:ns], raw[ns:], []byte(aad))
	if err != nil {
		return errors.New("cookie verification failed")
	}
	return json.Unmarshal(opened, dst)
}

func (s *cookieSealer) sealSession(p sessionPayload) (string, error) {
	return seal(s.session, sealInfoSession, p)
}

func (s *cookieSealer) openSession(sealed string) (sessionPayload, error) {
	var p sessionPayload
	if err := open(s.session, sealInfoSession, sealed, &p); err != nil {
		return p, err
	}
	return p, nil
}

func (s *cookieSealer) sealPending(p pendingPayload) (string, error) {
	return seal(s.pending, sealInfoPending, p)
}

func (s *cookieSealer) openPending(sealed string) (pendingPayload, error) {
	var p pendingPayload
	if err := open(s.pending, sealInfoPending, sealed, &p); err != nil {
		return p, err
	}
	return p, nil
}

// sanitizeHTTPSURL accepts only absolute https:// URLs with a non-empty host
// and drops any other scheme (such as http://, javascript:, or data:).
func sanitizeHTTPSURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Host == "" {
		return ""
	}
	return trimmed
}
