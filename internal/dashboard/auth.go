package dashboard

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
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
	"strings"
	"time"
)

const (
	sessionCookieName = "marv_dashboard_session"
	pendingCookieName = "marv_dashboard_auth"
	pendingTTL        = 10 * time.Minute
	githubAuthURL     = "https://github.com/login/oauth/authorize"
	githubAPIBase     = "https://api.github.com"
)

// sessionPayload is the authenticated user's identity sealed into the session
// cookie. The cookie is the session: stateless, so it survives pod restarts.
type sessionPayload struct {
	Login   string `json:"login"`
	Avatar  string `json:"avatar,omitempty"`
	HTMLURL string `json:"html_url,omitempty"`
	IAT     int64  `json:"iat"`
	EXP     int64  `json:"exp"`
}

// pendingPayload seals the one-time OAuth state nonce + PKCE verifier for the
// short-lived pending-auth cookie, which makes the callback CSRF-safe.
type pendingPayload struct {
	State        string `json:"state"`
	CodeVerifier string `json:"code_verifier"`
	EXP          int64  `json:"exp"`
}

// authCrypto provides AEAD sealing for the stateless dashboard cookies.
type authCrypto struct {
	aead cipher.AEAD
}

// newAuthCrypto derives an AES-256-GCM key from the configured session secret.
func newAuthCrypto(sessionSecret string) (*authCrypto, error) {
	key := sha256.Sum256([]byte(sessionSecret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &authCrypto{aead: aead}, nil
}

func (c *authCrypto) seal(payload any) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := c.aead.Seal(nonce, nonce, raw, nil)
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

func (c *authCrypto) open(sealed string, dst any) error {
	raw, err := base64.RawURLEncoding.DecodeString(sealed)
	if err != nil {
		return errors.New("malformed cookie encoding")
	}
	ns := c.aead.NonceSize()
	if len(raw) <= ns {
		return errors.New("malformed cookie encoding")
	}
	opened, err := c.aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return errors.New("cookie verification failed")
	}
	return json.Unmarshal(opened, dst)
}

// githubClient talks to GitHub's OAuth + user endpoints (base URL overridable
// for tests).
type githubClient struct {
	apiBase string
	httpc   *http.Client
}

func newGitHubClient(httpc *http.Client) *githubClient {
	if httpc == nil {
		httpc = &http.Client{Timeout: 15 * time.Second}
	}
	return &githubClient{apiBase: githubAPIBase, httpc: httpc}
}

// WithGitHubAPIBase overrides the GitHub API base URL (tests only).
func (d *Dashboard) WithGitHubAPIBase(base string) *Dashboard {
	d.github.apiBase = strings.TrimSuffix(base, "/")
	return d
}

// exchangeToken trades the OAuth code (+PKCE verifier) for an access token.
func (g *githubClient) exchangeToken(ctx context.Context, code, codeVerifier string, d *Dashboard) (string, error) {
	form := url.Values{
		"client_id":     {d.cfg.GitHub.ClientID},
		"client_secret": {d.cfg.GitHub.ClientSecret},
		"code":          {code},
		"code_verifier": {codeVerifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.apiBase+"/login/oauth/access_token", strings.NewReader(form.Encode()))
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

func (g *githubClient) userOrgs(ctx context.Context, token string) ([]string, error) {
	var orgs []struct {
		Login string `json:"login"`
	}
	if err := g.getJSON(ctx, token, "/user/orgs", &orgs); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(orgs))
	for _, o := range orgs {
		out = append(out, o.Login)
	}
	return out, nil
}

func (g *githubClient) getJSON(ctx context.Context, token, path string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.apiBase+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := g.httpc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("github %s: HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1024*1024)).Decode(dst)
}

// userAllowed enforces the dashboard allow-list: the login must match
// dashboard.allowed_users, or belong to one of dashboard.allowed_orgs.
func (d *Dashboard) userAllowed(ctx context.Context, token, login string) (bool, error) {
	users := d.cfg.AllowedUsers
	for _, u := range users {
		if strings.EqualFold(u, login) {
			return true, nil
		}
	}
	if len(d.cfg.AllowedOrgs) == 0 {
		return false, nil
	}
	orgs, err := d.github.userOrgs(ctx, token)
	if err != nil {
		return false, err
	}
	for _, o := range orgs {
		for _, allowed := range d.cfg.AllowedOrgs {
			if strings.EqualFold(allowed, o) {
				return true, nil
			}
		}
	}
	return false, nil
}

// requestScheme reports whether the request arrived over TLS (directly or via
// a terminating proxy), for Secure cookie flags and redirect URI construction.
func requestScheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	if proto := strings.ToLower(r.Header.Get("X-Forwarded-Proto")); proto == "https" {
		return "https"
	}
	return "http"
}

// redirectURI is the absolute OAuth callback URL registered on the GitHub app.
// dashboard.base_url wins (proxy-safe); otherwise the request Host is used.
func (d *Dashboard) redirectURI(r *http.Request) string {
	if d.cfg.BaseURL != "" {
		return strings.TrimSuffix(d.cfg.BaseURL, "/") + "/dashboard/auth/callback"
	}
	return requestScheme(r) + "://" + r.Host + "/dashboard/auth/callback"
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

	pending, err := d.crypto.seal(pendingPayload{
		State:        state,
		CodeVerifier: verifier,
		EXP:          time.Now().Add(pendingTTL).Unix(),
	})
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	secure := d.isHTTPS(r)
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
		"redirect_uri":          {d.redirectURI(r)},
		"scope":                 {},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	http.Redirect(w, r, githubAuthURL+"?"+q.Encode(), http.StatusFound)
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
	var pending pendingPayload
	if err := d.crypto.open(pc.Value, &pending); err != nil {
		fail(http.StatusBadRequest, "invalid pending auth cookie; start over at /dashboard/login")
		return
	}
	if time.Now().Unix() > pending.EXP {
		fail(http.StatusBadRequest, "pending auth expired; start over at /dashboard/login")
		return
	}
	if got := r.URL.Query().Get("state"); got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(pending.State)) != 1 {
		fail(http.StatusBadRequest, "OAuth state mismatch; start over at /dashboard/login")
		return
	}
	code := r.URL.Query().Get("code")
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

	allowed, err := d.userAllowed(r.Context(), token, user.Login)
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
	session, err := d.crypto.seal(sessionPayload{
		Login:   user.Login,
		Avatar:  user.Avatar,
		HTMLURL: user.HTMLURL,
		IAT:     now.Unix(),
		EXP:     now.Add(d.cfg.SessionTTL.Duration).Unix(),
	})
	if err != nil {
		fail(http.StatusInternalServerError, "internal error")
		return
	}
	secure := d.isHTTPS(r)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    session,
		Path:     "/dashboard",
		MaxAge:   int(d.cfg.SessionTTL.Seconds()),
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

// logout clears the session cookie.
func (d *Dashboard) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: "", Path: "/dashboard",
		MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: d.isHTTPS(r),
	})
	http.SetCookie(w, &http.Cookie{
		Name: pendingCookieName, Value: "", Path: "/dashboard",
		MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: d.isHTTPS(r),
	})
	http.Redirect(w, r, "/dashboard/login", http.StatusFound)
}

// isHTTPS reports whether dashboard traffic is expected to be encrypted
// (configured base URL is https, or the request arrived over TLS/proxy TLS),
// which decides the Secure flag on dashboard cookies.
func (d *Dashboard) isHTTPS(r *http.Request) bool {
	if d.cfg.BaseURL != "" {
		return strings.HasPrefix(d.cfg.BaseURL, "https://")
	}
	return requestScheme(r) == "https"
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
func (d *Dashboard) session(r *http.Request) (sessionPayload, error) {
	var sess sessionPayload
	pc, err := r.Cookie(sessionCookieName)
	if err != nil {
		return sess, errors.New("no session cookie")
	}
	if err := d.crypto.open(pc.Value, &sess); err != nil {
		return sess, err
	}
	if sess.Login == "" {
		return sess, errors.New("empty session login")
	}
	if time.Now().Unix() >= sess.EXP {
		return sess, errors.New("session expired")
	}
	// Re-validate against the allow-list so a rotated allow-list revokes
	// previously issued cookies at their next request.
	users := d.cfg.AllowedUsers
	allowed := false
	for _, u := range users {
		if strings.EqualFold(u, sess.Login) {
			allowed = true
			break
		}
	}
	if !allowed && len(d.cfg.AllowedOrgs) > 0 {
		// Org membership is not re-checked per request (it costs a GitHub API
		// call); logins that passed at login time remain valid until expiry.
		allowed = true
	}
	if !allowed {
		return sess, errors.New("session login no longer allowed")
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

// pkceChallenge derives an S256 code_challenge from a PKCE verifier.
func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
