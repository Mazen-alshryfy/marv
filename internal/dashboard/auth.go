package dashboard

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// orgSessionMaxTTL bounds how long a session authorised through
	// allowed_orgs stays valid without a fresh GitHub membership check
	// (membership is verified once, at login). User-authorised sessions are
	// re-checked against allowed_users on every request instead.
	orgSessionMaxTTL = time.Hour

	// sessionClockSkew tolerates small clock differences between pods when
	// judging a session cookie's issue time.
	sessionClockSkew = 60 * time.Second
)

// userAllowed enforces the dashboard allow-list: the login must match an entry
// in dashboard.allowed_users, or hold active membership of an organisation in
// dashboard.allowed_orgs. It reports which mechanism (and which org, if via
// "org") authorised the login so the issued session stays revocable by editing
// the matching allow-list entry.
//
// When multiple organisations are configured, an error on one org (e.g. HTTP
// 403 because the OAuth app is not approved on orgA) does not block active
// membership in a later org (orgB); the first error is returned only if no
// configured org authorises the user.
func (d *Dashboard) userAllowed(ctx context.Context, token, login string) (allowed bool, via, org string, err error) {
	cfg := d.config()
	for _, u := range cfg.AllowedUsers {
		if strings.EqualFold(u, login) {
			return true, "user", "", nil
		}
	}
	if len(cfg.AllowedOrgs) == 0 {
		return false, "", "", nil
	}
	var firstErr error
	for _, o := range cfg.AllowedOrgs {
		member, oerr := d.github.orgMembershipActive(ctx, token, o)
		if oerr != nil {
			d.logger.Warn("dashboard org membership check errored", "org", o, "login", login, "error", oerr)
			if firstErr == nil {
				firstErr = oerr
			}
			continue
		}
		if member {
			return true, "org", o, nil
		}
	}
	if firstErr != nil {
		return false, "", "", firstErr
	}
	return false, "", "", nil
}

// oauthScope returns the OAuth scope to request: GitHub requires read:org for
// the membership endpoint used by an org allow-list, and asks for no scope at
// all otherwise (least privilege for user allow-lists).
func (d *Dashboard) oauthScope() string {
	if len(d.config().AllowedOrgs) > 0 {
		return githubOrgScope
	}
	return ""
}

// redirectURI is the absolute OAuth callback URL registered on the GitHub app.
// dashboard.base_url is required by validation, so the callback origin never
// depends on client-controlled Host / X-Forwarded-Proto headers.
func (d *Dashboard) redirectURI() string {
	return strings.TrimSuffix(d.config().BaseURL, "/") + "/dashboard/auth/callback"
}

// isHTTPS reports whether dashboard traffic is expected to be encrypted
// (dashboard.base_url is https), which decides the Secure flag on cookies. The
// configured origin is authoritative: it is what the OAuth callback is bound
// to, and it is not influenced by client-controlled request headers.
func (d *Dashboard) isHTTPS() bool {
	return strings.HasPrefix(strings.ToLower(d.config().BaseURL), "https://")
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
		EXP:          d.now().Add(pendingTTL).Unix(),
	})
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     pendingCookieName,
		Value:    pending,
		Path:     "/dashboard",
		MaxAge:   int(pendingTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   d.isHTTPS(),
	})

	q := url.Values{
		"client_id":             {d.config().GitHub.ClientID},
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
	if d.now().Unix() > pending.EXP {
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

	token, scope, err := d.github.exchangeToken(r.Context(), code, pending.CodeVerifier, d.redirectURI())
	if err != nil {
		d.logger.Error("dashboard oauth token exchange failed", "error", err)
		fail(http.StatusBadGateway, "GitHub token exchange failed")
		return
	}
	if d.oauthScope() == githubOrgScope && scope != "" && !grantedScopeHas(scope, githubOrgScope) {
		d.logger.Warn("dashboard oauth token missing requested org scope", "requested", githubOrgScope, "granted", scope)
	}

	user, err := d.github.fetchUser(r.Context(), token)
	if err != nil {
		d.logger.Error("dashboard github user fetch failed", "error", err)
		fail(http.StatusBadGateway, "GitHub user lookup failed")
		return
	}

	allowed, via, org, err := d.userAllowed(r.Context(), token, user.Login)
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

	jti, err := randomToken(16)
	if err != nil {
		d.logger.Error("dashboard session id generation failed", "error", err)
		fail(http.StatusInternalServerError, "internal error")
		return
	}

	now := d.now()
	ttl := d.effectiveSessionTTL(via)
	session, err := d.cookies.sealSession(sessionPayload{
		Login:   user.Login,
		Avatar:  sanitizeHTTPSURL(user.Avatar),
		HTMLURL: sanitizeHTTPSURL(user.HTMLURL),
		JTI:     jti,
		Via:     via,
		Org:     org,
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
	d.clearCookie(w, pendingCookieName, secure)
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
	d.clearCookie(w, sessionCookieName, secure)
	d.clearCookie(w, pendingCookieName, secure)
	http.Redirect(w, r, "/dashboard/login", http.StatusFound)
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

// effectiveSessionTTL returns the maximum permitted lifetime for a session
// authorised via the given mechanism ("user" or "org").
func (d *Dashboard) effectiveSessionTTL(via string) time.Duration {
	ttl := d.config().SessionTTL.Duration
	if via == "org" && ttl > orgSessionMaxTTL {
		return orgSessionMaxTTL
	}
	return ttl
}

// session decodes and validates the session cookie.
//
// Fail-closed checks, in order: sealed-integrity, identity fields present,
// not expired, issued no longer ago than min(session_ttl, orgSessionMaxTTL)
// for org sessions or session_ttl for user sessions, not on the logout
// denylist, and still authorised by the exact allow-list entry that admitted
// it (allowed_users for "user"; allowed_orgs containing sess.Org for "org").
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
	now := d.now()
	if now.Unix() >= sess.EXP {
		return sess, errors.New("session expired")
	}
	issued := time.Unix(sess.IAT, 0)
	if issued.After(now.Add(sessionClockSkew)) {
		return sess, errors.New("session issued in the future")
	}
	maxTTL := d.effectiveSessionTTL(sess.Via)
	if now.Sub(issued) > maxTTL {
		return sess, errors.New("session older than permitted TTL")
	}
	if d.revoked.has(sess.JTI) {
		return sess, errors.New("session revoked")
	}
	cfg := d.config()
	switch sess.Via {
	case "user":
		if !containsFold(cfg.AllowedUsers, sess.Login) {
			return sess, errors.New("session login no longer in dashboard.allowed_users")
		}
	case "org":
		if sess.Org == "" || !containsFold(cfg.AllowedOrgs, sess.Org) {
			return sess, errors.New("session authorizing organization no longer in dashboard.allowed_orgs")
		}
	}
	return sess, nil
}

// deny clears the pending auth cookie and renders a minimal error page.
func (d *Dashboard) deny(w http.ResponseWriter, r *http.Request, status int, msg string) {
	d.clearCookie(w, pendingCookieName, d.isHTTPS())
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	fmt.Fprintf(w, "marv dashboard: %s\n", msg)
}

func (d *Dashboard) clearCookie(w http.ResponseWriter, name string, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     "/dashboard",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
	})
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

// pkceChallenge derives an S256 code_challenge from a PKCE verifier.
func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func containsFold(list []string, target string) bool {
	for _, item := range list {
		if strings.EqualFold(item, target) {
			return true
		}
	}
	return false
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
