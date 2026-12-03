package dashboard

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookieName = "marv_dashboard_session"
	pendingCookieName = "marv_dashboard_auth"
	pendingTTL        = 10 * time.Minute

	// githubWebBase hosts GitHub's OAuth web endpoints (authorize + token).
	// These routes deliberately do NOT exist on the REST API host: a POST to
	// https://api.github.com/login/oauth/access_token answers 404.
	githubWebBase = "https://github.com"
	githubAPIBase = "https://api.github.com"

	// githubOrgScope is requested only when an org allow-list is configured:
	// GET /user/memberships/orgs/{org} (and /user/orgs) need it, and GitHub
	// answers 403 for a token without the scope.
	githubOrgScope = "read:org"

	// orgSessionMaxTTL bounds how long a session authorised through
	// allowed_orgs stays valid without a fresh GitHub membership check
	// (membership is verified once, at login). User-authorised sessions are
	// re-checked against allowed_users on every request instead.
	orgSessionMaxTTL = time.Hour

	// sessionClockSkew tolerates small clock differences between pods when
	// judging a session cookie's issue time.
	sessionClockSkew = 60 * time.Second

	// revokedSessionsMax bounds the logout denylist so it cannot grow without
	// limit; entries only need to outlive the sessions they revoke.
	revokedSessionsMax = 4096
)

// sessionPayload is the authenticated user's identity sealed into the session
// cookie. The cookie is the session, so it survives pod restarts; revocation
// is bounded by Via (see session()) and by the logout denylist.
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
	IAT int64  `json:"iat"`
	EXP int64  `json:"exp"`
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
// session_secret is required to be a high-entropy base64 value (see
// config.validateDashboard) precisely because a key-derivation step cannot
// rescue a low-entropy secret from offline guessing: GET /dashboard/login is
// unauthenticated and hands out a ciphertext sealed under these keys.
type cookieSealer struct {
	session cipher.AEAD
	pending cipher.AEAD
}

const (
	sealInfoSession = "marv/dashboard/session-cookie/v1"
	sealInfoPending = "marv/dashboard/pending-cookie/v1"
	sealKDFSalt     = "marv-dashboard-v1"
)

// newCookieSealer derives per-purpose AES-256-GCM keys from the configured
// session secret with HKDF-SHA256.
func newCookieSealer(sessionSecret string) (*cookieSealer, error) {
	session, err := sealerFor(sessionSecret, sealInfoSession)
	if err != nil {
		return nil, err
	}
	pending, err := sealerFor(sessionSecret, sealInfoPending)
	if err != nil {
		return nil, err
	}
	return &cookieSealer{session: session, pending: pending}, nil
}

func sealerFor(secret, info string) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, []byte(secret), []byte(sealKDFSalt), info, 32)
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

// revokedSessions is an in-memory denylist of logged-out session JTIs. It is
// deliberately not shared between replicas: with the dashboard running on the
// admin listener of a single marv process, logout invalidates the session where
// it was issued; a session cookie copied to a second replica stays valid until
// its own expiry. Rotating dashboard.session_secret revokes everywhere.
type revokedSessions struct {
	mu    sync.Mutex
	byJTI map[string]time.Time
}

func newRevokedSessions() *revokedSessions {
	return &revokedSessions{byJTI: make(map[string]time.Time)}
}

func (r *revokedSessions) add(jti string, expiresAt time.Time) {
	if jti == "" {
		return
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byJTI[jti] = expiresAt
	if len(r.byJTI) <= revokedSessionsMax {
		return
	}
	// Over budget: drop everything already expired, then the soonest to expire.
	for id, exp := range r.byJTI {
		if !exp.After(now) {
			delete(r.byJTI, id)
		}
	}
	if len(r.byJTI) <= revokedSessionsMax {
		return
	}
	type ent struct {
		id  string
		exp time.Time
	}
	all := make([]ent, 0, len(r.byJTI))
	for id, exp := range r.byJTI {
		all = append(all, ent{id: id, exp: exp})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].exp.Before(all[j].exp) })
	for _, e := range all[:len(all)-revokedSessionsMax] {
		delete(r.byJTI, e.id)
	}
}

func (r *revokedSessions) has(jti string) bool {
	if jti == "" {
		return false
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	exp, ok := r.byJTI[jti]
	if !ok {
		return false
	}
	if !exp.After(now) {
		delete(r.byJTI, jti)
		return false
	}
	return true
}

// githubClient talks to GitHub's OAuth (web host) and REST (API host)
// endpoints. The two bases are kept separate so a test fake cannot hide a
// wrong-host request by serving both from one origin.
type githubClient struct {
	oauthBase string
	apiBase   string
	httpc     *http.Client
}

func newGitHubClient(httpc *http.Client) *githubClient {
	if httpc == nil {
		httpc = &http.Client{Timeout: 15 * time.Second}
	}
	return &githubClient{oauthBase: githubWebBase, apiBase: githubAPIBase, httpc: httpc}
}

// WithGitHubEndpoints overrides both GitHub bases (tests only): the OAuth web
// base used for the token exchange and the REST API base used for /user*.
func (d *Dashboard) WithGitHubEndpoints(oauthBase, apiBase string) *Dashboard {
	d.github.oauthBase = strings.TrimSuffix(oauthBase, "/")
	d.github.apiBase = strings.TrimSuffix(apiBase, "/")
	return d
}

// exchangeToken trades the OAuth code (+PKCE verifier) for an access token.
// GitHub serves this on the web host, not the API host.
func (g *githubClient) exchangeToken(ctx context.Context, code, codeVerifier string, d *Dashboard) (string, error) {
	form := url.Values{
		"client_id":     {d.cfg.GitHub.ClientID},
		"client_secret": {d.cfg.GitHub.ClientSecret},
		"code":          {code},
		"code_verifier": {codeVerifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.oauthBase+"/login/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := g.httpc.Do(req)
	if err != nil {
		return "", fmt.Errorf("token exchange: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return "", fmt.Errorf("read token response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("token exchange failed: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var j struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		Scope       string `json:"scope"`
		Error       string `json:"error"`
		ErrorDesc   string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &j); err != nil {
		// Older GitHub responses are form-encoded.
		vals, perr := url.ParseQuery(string(body))
		if perr != nil {
			return "", fmt.Errorf("parse token response: %w", err)
		}
		if j.AccessToken = vals.Get("access_token"); j.AccessToken == "" {
			if e := vals.Get("error"); e != "" {
				return "", fmt.Errorf("github token exchange error: %s %s", e, vals.Get("error_description"))
			}
			return "", errors.New("token response contained no access_token")
		}
		j.Scope = vals.Get("scope")
		return j.AccessToken, nil
	}
	if j.Error != "" {
		return "", fmt.Errorf("github token exchange error: %s %s", j.Error, j.ErrorDesc)
	}
	if j.AccessToken == "" {
		return "", errors.New("token response contained no access_token")
	}
	return j.AccessToken, nil
}

// grantedScope reports the scope GitHub attached to the token, for a
// diagnostic log when an org allow-list is configured but the scope (or the
// app's org approval) is missing.
func grantedScopeHas(scope, want string) bool {
	for _, s := range strings.Split(scope, ",") {
		if strings.EqualFold(strings.TrimSpace(s), want) {
			return true
		}
	}
	return false
}

type githubUser struct {
	Login   string `json:"login"`
	Avatar  string `json:"avatar_url"`
	HTMLURL string `json:"html_url"`
}

func (g *githubClient) fetchUser(ctx context.Context, token string) (githubUser, error) {
	var u githubUser
	if err := g.getJSON(ctx, token, "/user", &u); err != nil {
		return u, err
	}
	if u.Login == "" {
		return u, errors.New("github /user response missing login")
	}
	return u, nil
}

// orgMembershipActive reports whether the token's user is an active member of
// the given organisation. Checked per configured org instead of listing
// /user/orgs, which is paginated at 30 per page and would deny members of more
// than one page of orgs depending on ordering.
//
// GitHub answers 200 {"state": "active"|"inactive"|"pending"} for members,
// 404 for non-members, and 403 when the token lacks read:org or the OAuth app
// is not approved for that organisation.
func (g *githubClient) orgMembershipActive(ctx context.Context, token, org string) (bool, error) {
	path := "/user/memberships/orgs/" + url.PathEscape(org)
	var body struct {
		State string `json:"state"`
	}
	code, raw, err := g.get(ctx, token, path)
	if code == http.StatusNotFound {
		return false, nil
	}
	if code == http.StatusForbidden {
		return false, fmt.Errorf("github %s: HTTP 403 (token is missing the %q scope, or this OAuth app is not approved for the %q organisation): %s",
			path, githubOrgScope, org, strings.TrimSpace(string(raw)))
	}
	if err != nil {
		return false, err
	}
	if code < 200 || code >= 300 {
		return false, fmt.Errorf("github %s: HTTP %d: %s", path, code, strings.TrimSpace(string(raw)))
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return false, fmt.Errorf("decode github %s: %w", path, err)
	}
	return strings.EqualFold(body.State, "active"), nil
}

func (g *githubClient) getJSON(ctx context.Context, token, path string, dst any) error {
	code, raw, err := g.get(ctx, token, path)
	if err != nil {
		return err
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("github %s: HTTP %d: %s", path, code, strings.TrimSpace(string(raw)))
	}
	return json.Unmarshal(raw, dst)
}

func (g *githubClient) get(ctx context.Context, token, path string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.apiBase+path, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := g.httpc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, raw, nil
}

// userAllowed enforces the dashboard allow-list: the login must match an entry
// in dashboard.allowed_users, or hold active membership of an organisation in
// dashboard.allowed_orgs. It reports which of the two authorised the login so
// the issued session stays revocable by the matching mechanism.
func (d *Dashboard) userAllowed(ctx context.Context, token, login string) (allowed bool, via string, err error) {
	for _, u := range d.cfg.AllowedUsers {
		if strings.EqualFold(u, login) {
			return true, "user", nil
		}
	}
	if len(d.cfg.AllowedOrgs) == 0 {
		return false, "", nil
	}
	for _, org := range d.cfg.AllowedOrgs {
		member, err := d.github.orgMembershipActive(ctx, token, org)
		if err != nil {
			return false, "", err
		}
		if member {
			return true, "org", nil
		}
	}
	return false, "", nil
}

// oauthScope returns the OAuth scope to request: GitHub requires read:org for
// the membership endpoint used by an org allow-list, and asks for no scope at
// all otherwise (least privilege for user allow-lists).
func (d *Dashboard) oauthScope() string {
	if len(d.cfg.AllowedOrgs) > 0 {
		return githubOrgScope
	}
	return ""
}

// redirectURI is the absolute OAuth callback URL registered on the GitHub app.
// dashboard.base_url is required by validation, so the callback origin never
// depends on client-controlled Host / X-Forwarded-Proto headers.
func (d *Dashboard) redirectURI() string {
	return strings.TrimSuffix(d.cfg.BaseURL, "/") + "/dashboard/auth/callback"
}

// startLogin begins the GitHub OAuth flow: seal a one-time state nonce + PKCE
// verifier into the pending cookie and redirect to github.com.
func (d *Dashboard) startLogin(w http.ResponseWriter, r *http.Request) {
	state, err := randomToken(16)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	verifier, err := randomToken(32)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	challenge := pkceChallenge(verifier)

	pending, err := d.cookies.sealPending(pendingPayload{
		State:        state,
		CodeVerifier: verifier,
		EXP:          time.Now().Add(pendingTTL).Unix(),
	})
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	secure := d.isHTTPS()
	http.SetCookie(w, &http.Cookie{
		Name:     pendingCookieName,
		Value:    pending,
		Path:     "/dashboard",
		MaxAge:   int(pendingTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
	})

	q := url.Values{
		"client_id":             {d.cfg.GitHub.ClientID},
		"redirect_uri":          {d.redirectURI()},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	if scope := d.oauthScope(); scope != "" {
		q.Set("scope", scope)
	}
	http.Redirect(w, r, d.github.oauthBase+"/login/oauth/authorize?"+q.Encode(), http.StatusFound)
}

// completeLogin validates the callback (state + PKCE), exchanges the code,
// fetches the user, enforces the allow-list, and sets the session cookie.
func (d *Dashboard) completeLogin(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, msg string) {
		d.deny(w, r, status, msg)
	}

	pc, err := r.Cookie(pendingCookieName)
	if err != nil {
		fail(http.StatusBadRequest, "missing pending auth cookie; start over at /dashboard/login")
		return
	}
	pending, err := d.cookies.openPending(pc.Value)
	if err != nil {
		fail(http.StatusBadRequest, "invalid pending auth cookie; start over at /dashboard/login")
		return
	}
	if time.Now().Unix() > pending.EXP {
		fail(http.StatusBadRequest, "pending auth expired; start over at /dashboard/login")
		return
	}
	q := r.URL.Query()
	if got := q.Get("state"); got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(pending.State)) != 1 {
		fail(http.StatusBadRequest, "OAuth state mismatch; start over at /dashboard/login")
		return
	}
	// GitHub returns error=access_denied (plus state) when the user cancels or
	// the app is not approved; surface it instead of "missing code".
	if e := q.Get("error"); e != "" {
		fail(http.StatusBadRequest, "GitHub authorization was not granted: "+firstLine(truncate(e, 80)))
		return
	}
	code := q.Get("code")
	if code == "" {
		fail(http.StatusBadRequest, "missing authorization code")
		return
	}

	token, err := d.github.exchangeToken(r.Context(), code, pending.CodeVerifier, d)
	if err != nil {
		d.logger.Error("dashboard oauth token exchange failed", "error", err)
		fail(http.StatusBadGateway, "GitHub token exchange failed")
		return
	}

	user, err := d.github.fetchUser(r.Context(), token)
	if err != nil {
		d.logger.Error("dashboard github user fetch failed", "error", err)
		fail(http.StatusBadGateway, "GitHub user lookup failed")
		return
	}

	allowed, via, err := d.userAllowed(r.Context(), token, user.Login)
	if err != nil {
		d.logger.Error("dashboard org membership check failed", "error", err, "login", user.Login)
		fail(http.StatusBadGateway, "could not verify GitHub org membership")
		return
	}
	if !allowed {
		d.logger.Info("dashboard login denied by allow-list", "login", user.Login)
		fail(http.StatusForbidden, "GitHub user is not on the dashboard allow-list")
		return
	}

	now := time.Now()
	ttl := d.cfg.SessionTTL.Duration
	// Org membership is verified at login only, so cap how long an
	// org-authorised session may live: removal from the org then takes effect
	// within orgSessionMaxTTL rather than the full configured session TTL.
	if via == "org" && ttl > orgSessionMaxTTL {
		ttl = orgSessionMaxTTL
	}
	session, err := d.cookies.sealSession(sessionPayload{
		Login:   user.Login,
		Avatar:  user.Avatar,
		HTMLURL: user.HTMLURL,
		JTI:     newJTI(),
		Via:     via,
		IAT:     now.Unix(),
		EXP:     now.Add(ttl).Unix(),
	})
	if err != nil {
		fail(http.StatusInternalServerError, "internal error")
		return
	}
	secure := d.isHTTPS()
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    session,
		Path:     "/dashboard",
		MaxAge:   int(ttl.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
	})
	// Clear the pending cookie now that the flow succeeded.
	http.SetCookie(w, &http.Cookie{
		Name: pendingCookieName, Value: "", Path: "/dashboard",
		MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: secure,
	})
	http.Redirect(w, r, "/dashboard/", http.StatusFound)
}

// logout clears the browser cookies and denylists the session server-side, so
// a copied session cookie stops working here instead of living out its TTL.
func (d *Dashboard) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil {
		if sess, err := d.cookies.openSession(c.Value); err == nil && sess.JTI != "" {
			d.revoked.add(sess.JTI, time.Unix(sess.EXP, 0))
			d.logger.Info("dashboard session logged out", "login", sess.Login, "via", sess.Via)
		}
	}
	secure := d.isHTTPS()
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: "", Path: "/dashboard",
		MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: secure,
	})
	http.SetCookie(w, &http.Cookie{
		Name: pendingCookieName, Value: "", Path: "/dashboard",
		MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: secure,
	})
	http.Redirect(w, r, "/dashboard/login", http.StatusFound)
}

// isHTTPS reports whether dashboard traffic is expected to be encrypted
// (dashboard.base_url is https), which decides the Secure flag on cookies. The
// configured origin is authoritative: it is what the OAuth callback is bound
// to, and it is not influenced by client-controlled request headers.
func (d *Dashboard) isHTTPS() bool {
	return strings.HasPrefix(strings.ToLower(d.cfg.BaseURL), "https://")
}

// requireAuth gates a handler on a valid session cookie.
func (d *Dashboard) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, err := d.session(r)
		if err != nil {
			acceptsJSON := strings.Contains(r.Header.Get("Accept"), "application/json") ||
				strings.HasPrefix(r.URL.Path, "/dashboard/api/")
			if acceptsJSON {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"unauthenticated"}`))
				return
			}
			http.Redirect(w, r, "/dashboard/login", http.StatusFound)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), sessionCtxKey, sess))
		next(w, r)
	}
}

// session decodes and validates the session cookie (returns the payload).
//
// Fail-closed checks, in order: sealed-integrity, identity fields present,
// not expired, issued no longer ago than dashboard.session_ttl (so shortening
// the TTL takes effect and a forged far-future exp stays bounded), not on the
// logout denylist, and still authorised by the mechanism that admitted it:
// user-authorised sessions are re-checked against allowed_users on every
// request; org-authorised sessions require allowed_orgs to be configured and
// are bounded by orgSessionMaxTTL (membership itself is checked at login).
func (d *Dashboard) session(r *http.Request) (sessionPayload, error) {
	pc, err := r.Cookie(sessionCookieName)
	if err != nil {
		return sessionPayload{}, errors.New("no session cookie")
	}
	sess, err := d.cookies.openSession(pc.Value)
	if err != nil {
		return sess, err
	}
	if sess.Login == "" || sess.JTI == "" || (sess.Via != "user" && sess.Via != "org") {
		return sess, errors.New("session cookie is missing identity or authorization source")
	}
	now := time.Now().Unix()
	if now >= sess.EXP {
		return sess, errors.New("session expired")
	}
	issued := time.Unix(sess.IAT, 0)
	if issued.After(time.Now().Add(sessionClockSkew)) {
		return sess, errors.New("session issued in the future")
	}
	if time.Since(issued) > d.cfg.SessionTTL.Duration {
		return sess, errors.New("session older than dashboard.session_ttl")
	}
	if d.revoked.has(sess.JTI) {
		return sess, errors.New("session revoked")
	}
	switch sess.Via {
	case "user":
		allowed := false
		for _, u := range d.cfg.AllowedUsers {
			if strings.EqualFold(u, sess.Login) {
				allowed = true
				break
			}
		}
		if !allowed {
			return sess, errors.New("session login no longer in dashboard.allowed_users")
		}
	case "org":
		if len(d.cfg.AllowedOrgs) == 0 {
			return sess, errors.New("session was authorized by organization but no allowed_orgs are configured")
		}
	}
	return sess, nil
}

// deny renders a minimal error page (and deletes the pending cookie).
func (d *Dashboard) deny(w http.ResponseWriter, r *http.Request, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	fmt.Fprintf(w, "marv dashboard: %s\n", msg)
}

type ctxKey struct{}

var sessionCtxKey = ctxKey{}

// randomToken returns n random bytes hex-encoded.
func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", b), nil
}

// newJTI returns a unique identifier for one issued session.
func newJTI() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return fmt.Sprintf("%x", b)
}

// pkceChallenge derives an S256 code_challenge from a PKCE verifier.
func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
