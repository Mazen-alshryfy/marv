package dashboard

import (
	"context"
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
	// githubWebBase hosts GitHub's OAuth web endpoints (authorize + token).
	// These routes deliberately do NOT exist on the REST API host: a POST to
	// https://api.github.com/login/oauth/access_token answers 404.
	githubWebBase = "https://github.com"
	githubAPIBase = "https://api.github.com"

	// githubOrgScope is requested only when an org allow-list is configured:
	// GET /user/memberships/orgs/{org} needs it, and GitHub answers 403 for a
	// classic OAuth token without the scope.
	githubOrgScope = "read:org"

	githubUserAgent = "marv-dashboard"
)

// githubClient talks to GitHub's OAuth (web host) and REST (API host)
// endpoints. The two bases are kept separate so a test fake cannot hide a
// wrong-host request by serving both from one origin.
type githubClient struct {
	oauthBase    string
	apiBase      string
	clientID     string
	clientSecret string
	httpc        *http.Client
}

func newGitHubClient(clientID, clientSecret string, httpc *http.Client) *githubClient {
	if httpc == nil {
		httpc = &http.Client{Timeout: 15 * time.Second}
	}
	return &githubClient{
		oauthBase:    githubWebBase,
		apiBase:      githubAPIBase,
		clientID:     clientID,
		clientSecret: clientSecret,
		httpc:        httpc,
	}
}

// exchangeToken trades the OAuth code (+PKCE verifier + redirect_uri per
// RFC 6749 §4.1.3) for an access token and returns the granted scope string.
// GitHub serves this on the web host, not the API host.
func (g *githubClient) exchangeToken(ctx context.Context, code, codeVerifier, redirectURI string) (accessToken, grantedScope string, err error) {
	form := url.Values{
		"client_id":     {g.clientID},
		"client_secret": {g.clientSecret},
		"code":          {code},
		"code_verifier": {codeVerifier},
		"redirect_uri":  {redirectURI},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.oauthBase+"/login/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", githubUserAgent)

	resp, err := g.httpc.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("token exchange: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return "", "", fmt.Errorf("read token response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("token exchange failed: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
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
			return "", "", fmt.Errorf("parse token response: %w", err)
		}
		if j.AccessToken = vals.Get("access_token"); j.AccessToken == "" {
			if e := vals.Get("error"); e != "" {
				return "", "", fmt.Errorf("github token exchange error: %s %s", e, vals.Get("error_description"))
			}
			return "", "", errors.New("token response contained no access_token")
		}
		return j.AccessToken, vals.Get("scope"), nil
	}
	if j.Error != "" {
		return "", "", fmt.Errorf("github token exchange error: %s %s", j.Error, j.ErrorDesc)
	}
	if j.AccessToken == "" {
		return "", "", errors.New("token response contained no access_token")
	}
	return j.AccessToken, j.Scope, nil
}

// grantedScopeHas reports whether GitHub's comma- or space-delimited scope
// string includes want.
func grantedScopeHas(scope, want string) bool {
	fields := strings.FieldsFunc(scope, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t'
	})
	for _, s := range fields {
		if strings.EqualFold(s, want) {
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
	code, raw, err := g.get(ctx, token, path)
	if err != nil {
		return false, err
	}
	if code == http.StatusNotFound {
		return false, nil
	}
	if code == http.StatusForbidden {
		return false, fmt.Errorf("github %s: HTTP 403 (token is missing the %q scope, or this OAuth app is not approved for the %q organisation): %s",
			path, githubOrgScope, org, strings.TrimSpace(string(raw)))
	}
	if code < 200 || code >= 300 {
		return false, fmt.Errorf("github %s: HTTP %d: %s", path, code, strings.TrimSpace(string(raw)))
	}
	var body struct {
		State string `json:"state"`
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
	req.Header.Set("User-Agent", githubUserAgent)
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
