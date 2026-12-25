package mcp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	mcpauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"

	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/workscope"
	"github.com/lycaon/lycaon/pkg/api"
)

// ErrOAuthRegistrationRequired is returned when the authorization server does
// not advertise a usable dynamic client registration endpoint.
var ErrOAuthRegistrationRequired = errors.New("authorization server does not accept dynamic client registration")

// errReauthRequired marks a refresh path that cannot proceed without a fresh
// user authorization (no grant on file, or nothing to refresh with).
var errReauthRequired = errors.New("reauthorization required")

// tokenEndpointError is a non-2xx token-endpoint response. Code carries the
// RFC 6749 §5.2 error code when the body supplies one.
type tokenEndpointError struct {
	Status int
	Code   string
}

func (e *tokenEndpointError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("token endpoint: HTTP %d: %s", e.Status, e.Code)
	}
	return fmt.Sprintf("token endpoint: HTTP %d", e.Status)
}

// authFailure reports whether the authorization server rejected the credential
// itself, as opposed to failing transiently. Anything else — a 5xx, a proxy
// error, a network fault — leaves the stored grant intact.
func (e *tokenEndpointError) authFailure() bool {
	if e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden {
		return true
	}
	switch e.Code {
	case "invalid_grant", "invalid_client", "unauthorized_client":
		return true
	}
	return false
}

// isOAuthAuthFailure reports whether err means the user must authorize again,
// as opposed to a transient failure worth retrying with the tokens on file.
func isOAuthAuthFailure(err error) bool {
	if errors.Is(err, errReauthRequired) {
		return true
	}
	var te *tokenEndpointError
	if errors.As(err, &te) {
		return te.authFailure()
	}
	return false
}

// OAuthStartResult is returned by StartOAuth for Den / wire.
type OAuthStartResult struct {
	Attempt      string
	AuthorizeURL string
	State        string
	RedirectURI  string
}

// OAuthCompleteRequest finishes the authorization-code exchange.
type OAuthCompleteRequest struct {
	Code  string
	State string
}

// pendingOAuthTTL bounds how long an unfinished authorization's PKCE verifier
// and state stay redeemable: long enough for a human to finish browser consent.
const pendingOAuthTTL = 10 * time.Minute

type pendingOAuth struct {
	// Attempt names this sign-in to the app. The state stays between the app that
	// began it and the provider.
	Attempt      string
	ProviderID   string
	ProjectID    string
	State        string
	Verifier     string
	RedirectURI  string
	Resource     string
	ClientID     string
	ClientSecret string
	AuthURL      string
	TokenURL     string
	Scopes       []string
	CreatedAt    time.Time
	// route carries the token request to an address this sign-in may reach.
	route *signInRoute
	// listener is the loopback server waiting for this authorization's redirect.
	listener *callbackListener
}

func (p pendingOAuth) expired(now time.Time) bool {
	return now.Sub(p.CreatedAt) > pendingOAuthTTL
}

// OAuthClient runs MCP Authorization (OAuth 2.1 + PKCE) for remote HTTP MCP providers.
type OAuthClient struct {
	mu      sync.Mutex
	store   *OAuthTokenStore
	network oauthNetwork
	pending map[string]pendingOAuth // providerID -> pending
	// redemptions are the sign-ins that exchange their code.
	redemptions workscope.Group
	ended       map[string]signInRecord // providerID -> its latest ended sign-in
	// redirectOverride pins the redirect URI instead of binding a loopback listener.
	// Tests set it; the app does not.
	redirectOverride string
	// now is the clock, injectable so expiry is testable without sleeping.
	now func() time.Time
}

// NewOAuthClient constructs an OAuth client.
//
// redirectURI is normally empty: each authorization binds its own ephemeral loopback
// listener and advertises that. A non-empty value pins the redirect for tests.
func NewOAuthClient(store *OAuthTokenStore, redirectURI string) *OAuthClient {
	return &OAuthClient{
		store:            store,
		network:          hostOAuthNetwork(),
		pending:          map[string]pendingOAuth{},
		ended:            map[string]signInRecord{},
		redirectOverride: strings.TrimSpace(redirectURI),
		now:              time.Now,
	}
}

// signInAddress is the endpoint as a sign-in names it: without the query or user
// information, where a person may have put a key.
func signInAddress(endpoint string) string {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return ""
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}).String()
}

func (c *OAuthClient) clock() time.Time {
	if c.now == nil {
		return time.Now()
	}
	return c.now()
}

// Start begins authorization for entry.URL: probe 401/PRM, discover AS, bind the
// loopback listener, and build the PKCE authorize URL.
//
// onComplete fires from the loopback listener once the code exchange finishes, with a
// nil error on success.
func (c *OAuthClient) Start(ctx context.Context, entry MCPProviderEntry, projectID string, onComplete func(error)) (OAuthStartResult, error) {
	if c == nil {
		return OAuthStartResult{}, fmt.Errorf("oauth client unavailable")
	}
	tr, err := entry.Transport()
	if err != nil {
		return OAuthStartResult{}, err
	}
	if tr != TransportHTTP {
		return OAuthStartResult{}, fmt.Errorf("oauth is only supported for HTTP MCP providers")
	}
	resource := signInAddress(entry.URL)
	if resource == "" {
		return OAuthStartResult{}, fmt.Errorf("mcp address cannot be parsed")
	}
	route, err := c.network.routeFor(ctx, entry)
	if err != nil {
		return OAuthStartResult{}, err
	}
	found, err := discoverPRM(ctx, route, resource)
	if err != nil {
		return OAuthStartResult{}, err
	}
	prm, scopes := found.prm, found.scopes
	if len(prm.AuthorizationServers) == 0 {
		return OAuthStartResult{}, fmt.Errorf("protected resource metadata has no authorization servers")
	}
	asm, err := mcpauth.GetAuthServerMetadata(ctx, prm.AuthorizationServers[0], route.discoveryClient())
	if err != nil || asm == nil || strings.TrimSpace(asm.RegistrationEndpoint) == "" {
		// Either of these explains missing metadata better than its absence does.
		if found.moved != nil && (err != nil || asm == nil) {
			return OAuthStartResult{}, found.moved
		}
		if refused := route.refused.Load(); refused != nil {
			return OAuthStartResult{}, refused
		}
	}
	if err != nil {
		return OAuthStartResult{}, fmt.Errorf("authorization server metadata: %w", err)
	}
	if asm == nil || strings.TrimSpace(asm.RegistrationEndpoint) == "" {
		return OAuthStartResult{}, ErrOAuthRegistrationRequired
	}
	if err := route.admit(ctx, asm.AuthorizationEndpoint, asm.TokenEndpoint, asm.RegistrationEndpoint); err != nil {
		return OAuthStartResult{}, fmt.Errorf("authorization server metadata: %w", err)
	}

	if prm.Resource != "" {
		resource = prm.Resource
	}
	if len(scopes) == 0 {
		scopes = prm.ScopesSupported
	}

	verifier, challenge, err := generatePKCE()
	if err != nil {
		return OAuthStartResult{}, err
	}
	state, err := randomURLString(24)
	if err != nil {
		return OAuthStartResult{}, err
	}

	// Bind the listener before dynamic client registration: the redirect URI is part of
	// what gets registered, so the port has to exist first.
	providerID := entry.ID
	listener, redirect, err := c.bindCallback(ctx, providerID, projectID, state, onComplete)
	if err != nil {
		return OAuthStartResult{}, err
	}

	clientID, clientSecret, err := resolveClient(ctx, route, asm, redirect)
	if err != nil {
		listener.finish(ctx)
		return OAuthStartResult{}, err
	}

	cfg := &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Endpoint: oauth2.Endpoint{
			AuthURL:  asm.AuthorizationEndpoint,
			TokenURL: asm.TokenEndpoint,
		},
		RedirectURL: redirect,
		Scopes:      scopes,
	}
	authURL := cfg.AuthCodeURL(state,
		oauth2.SetAuthURLParam("code_challenge", challenge),
		oauth2.SetAuthURLParam("code_challenge_method", "S256"),
		oauth2.SetAuthURLParam("resource", resource),
	)

	c.mu.Lock()
	// Replacing a pending authorization retires the one it replaces, listener included.
	if prev, ok := c.pending[providerID]; ok {
		prev.listener.finish(ctx)
	}
	attempt := uuid.NewString()
	c.pending[providerID] = pendingOAuth{
		Attempt:      attempt,
		ProviderID:   providerID,
		ProjectID:    projectID,
		State:        state,
		Verifier:     verifier,
		RedirectURI:  redirect,
		Resource:     resource,
		ClientID:     clientID,
		ClientSecret: clientSecret,
		AuthURL:      asm.AuthorizationEndpoint,
		TokenURL:     asm.TokenEndpoint,
		Scopes:       scopes,
		CreatedAt:    c.clock(),
		route:        route,
		listener:     listener,
	}
	c.mu.Unlock()

	return OAuthStartResult{
		Attempt:      attempt,
		AuthorizeURL: authURL,
		State:        state,
		RedirectURI:  redirect,
	}, nil
}

// bindCallback starts the loopback listener for one authorization, or returns the
// pinned test redirect when one is configured.
func (c *OAuthClient) bindCallback(ctx context.Context, providerID, projectID, state string, onComplete func(error)) (*callbackListener, string, error) {
	if c.redirectOverride != "" {
		return nil, c.redirectOverride, nil
	}
	listener, err := startCallbackListener(context.WithoutCancel(ctx), state, func(res callbackResult) error {
		ctx, finish, err := c.redemptions.Begin(context.WithoutCancel(ctx))
		if err != nil {
			return err
		}
		defer finish()
		err = c.answered(ctx, providerID, projectID, res)
		if onComplete != nil {
			onComplete(err)
		}
		return err
	})
	if err != nil {
		return nil, "", err
	}
	redirect := listener.RedirectURI()
	return listener, redirect, nil
}

// Complete exchanges the authorization code for tokens.
func (c *OAuthClient) Complete(ctx context.Context, providerID, projectID string, req OAuthCompleteRequest) error {
	if c == nil {
		return fmt.Errorf("oauth client unavailable")
	}
	c.mu.Lock()
	pending, ok := c.pending[providerID]
	if ok && pending.expired(c.clock()) {
		c.endLocked(providerID, pending, api.McpSignInOutcomeExpired, errSignInExpired)
		c.mu.Unlock()
		pending.listener.finish(ctx)
		return errSignInExpired
	}
	c.mu.Unlock()
	if !ok {
		return fmt.Errorf("no pending oauth for %q", providerID)
	}
	if pending.ProjectID != projectID {
		return fmt.Errorf("oauth scope mismatch")
	}
	if req.State == "" || req.State != pending.State {
		return fmt.Errorf("oauth state mismatch")
	}
	if strings.TrimSpace(req.Code) == "" {
		return fmt.Errorf("oauth code is required")
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", strings.TrimSpace(req.Code))
	form.Set("redirect_uri", pending.RedirectURI)
	form.Set("client_id", pending.ClientID)
	form.Set("code_verifier", pending.Verifier)
	form.Set("resource", pending.Resource)
	if pending.ClientSecret != "" {
		form.Set("client_secret", pending.ClientSecret)
	}

	tok, err := postToken(ctx, pending.route, pending.TokenURL, form)
	if err != nil {
		return err
	}
	rec := OAuthTokenRecord{
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		TokenType:    tok.TokenType,
		Expiry:       tok.Expiry,
		Resource:     pending.Resource,
		ClientID:     pending.ClientID,
		ClientSecret: pending.ClientSecret,
		TokenURL:     pending.TokenURL,
		AuthURL:      pending.AuthURL,
	}
	return c.commitAuthorization(ctx, providerID, pending, rec)
}

func (c *OAuthClient) commitAuthorization(ctx context.Context, providerID string, pending pendingOAuth, rec OAuthTokenRecord) error {
	c.mu.Lock()
	current, ok := c.pending[providerID]
	if !ok || current.State != pending.State || current.expired(c.clock()) {
		c.mu.Unlock()
		return fmt.Errorf("oauth authorization is no longer pending")
	}
	// Cancellation, replacement, and token publication share one commit boundary.
	err := c.store.Put(providerID, rec)
	if err == nil {
		c.endLocked(providerID, pending, api.McpSignInOutcomeSignedIn, nil)
	}
	c.mu.Unlock()
	if err == nil {
		pending.listener.finish(ctx)
	}
	return err
}

// Cancel retires only the named attempt, preserving tokens and newer sign-ins.
func (c *OAuthClient) Cancel(ctx context.Context, providerID, projectID, state string) {
	if c == nil || state == "" {
		return
	}
	c.mu.Lock()
	pending, ok := c.pending[providerID]
	if ok && pending.State == state && pending.ProjectID == projectID {
		c.endLocked(providerID, pending, api.McpSignInOutcomeCanceled, nil)
	} else {
		ok = false
	}
	c.mu.Unlock()
	if ok {
		pending.listener.finish(ctx)
	}
}

// Revoke clears stored tokens and pending authorization for providerID.
func (c *OAuthClient) Revoke(ctx context.Context, providerID string) error {
	if c == nil || c.store == nil {
		return nil
	}
	c.mu.Lock()
	pending, waiting := c.pending[providerID]
	if waiting {
		c.endLocked(providerID, pending, api.McpSignInOutcomeCanceled, nil)
	} else {
		delete(c.ended, providerID)
	}
	err := c.store.Delete(providerID)
	c.mu.Unlock()
	pending.listener.finish(ctx)
	return err
}

// Close stops every listener still waiting for a browser, so an abandoned sign-in
// holds no loopback port, and joins the sign-ins that redeem their code. It returns
// ctx's error while one still runs.
func (c *OAuthClient) Close(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.redemptions.Stop()
	c.mu.Lock()
	pendings := make([]pendingOAuth, 0, len(c.pending))
	for id, p := range c.pending {
		pendings = append(pendings, p)
		delete(c.pending, id)
	}
	c.mu.Unlock()
	for _, p := range pendings {
		p.listener.finish(ctx)
	}
	return c.redemptions.Wait(ctx)
}

// RefreshAccessToken silently refreshes when possible; a failure means the provider needs re-authorization.
func (c *OAuthClient) RefreshAccessToken(ctx context.Context, entry MCPProviderEntry) (string, error) {
	if c == nil || c.store == nil {
		return "", fmt.Errorf("oauth client unavailable")
	}
	providerID := entry.ID
	rec, ok := c.store.Get(providerID)
	if !ok {
		return "", fmt.Errorf("not signed in: %w", errReauthRequired)
	}
	if tok := c.store.AccessToken(providerID); tok != "" {
		return tok, nil
	}
	if rec.RefreshToken == "" || rec.TokenURL == "" {
		return "", fmt.Errorf("refresh unavailable: %w", errReauthRequired)
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", rec.RefreshToken)
	form.Set("client_id", rec.ClientID)
	// Records saved before sign-in left the query out still hold it.
	form.Set("resource", signInAddress(rec.Resource))
	if rec.ClientSecret != "" {
		form.Set("client_secret", rec.ClientSecret)
	}
	route, err := c.network.routeFor(ctx, entry)
	if err != nil {
		return "", err
	}
	tok, err := postToken(ctx, route, rec.TokenURL, form)
	if err != nil {
		// Drop the grant only when the authorization server rejected the refresh
		// token itself; a network fault or a 5xx is transient.
		if isOAuthAuthFailure(err) {
			_ = c.store.Delete(providerID)
		}
		return "", err
	}
	if tok.RefreshToken == "" {
		tok.RefreshToken = rec.RefreshToken
	}
	rec.AccessToken = tok.AccessToken
	rec.RefreshToken = tok.RefreshToken
	rec.TokenType = tok.TokenType
	rec.Expiry = tok.Expiry
	if err := c.store.Put(providerID, rec); err != nil {
		return "", err
	}
	return rec.AccessToken, nil
}

func resolveClient(ctx context.Context, route *signInRoute, asm *oauthex.AuthServerMeta, redirect string) (clientID, clientSecret string, err error) {
	if asm.RegistrationEndpoint == "" {
		return "", "", ErrOAuthRegistrationRequired
	}
	meta := &oauthex.ClientRegistrationMetadata{
		RedirectURIs:            []string{redirect},
		TokenEndpointAuthMethod: "none",
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		ClientName:              "Painted Wolf Code",
		ApplicationType:         "native",
	}
	reg, regErr := oauthex.RegisterClient(ctx, asm.RegistrationEndpoint, meta, route.client())
	if refused, ok := errors.AsType[*SignInAddressError](regErr); ok {
		return "", "", refused
	}
	if regErr != nil {
		return "", "", fmt.Errorf("%w: %w", ErrOAuthRegistrationRequired, regErr)
	}
	if reg == nil || strings.TrimSpace(reg.ClientID) == "" {
		return "", "", ErrOAuthRegistrationRequired
	}
	return reg.ClientID, reg.ClientSecret, nil
}

// resourceDiscovery is what an endpoint says about signing in to it.
type resourceDiscovery struct {
	prm    *oauthex.ProtectedResourceMetadata
	scopes []string
	// moved is set when the endpoint itself redirects elsewhere.
	moved *httpclient.RedirectRefusedError
}

// discoverPRM finds the metadata of the protected resource at mcpServerURL.
func discoverPRM(ctx context.Context, route *signInRoute, mcpServerURL string) (resourceDiscovery, error) {
	// Probe the MCP endpoint for a 401 challenge with resource_metadata.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, mcpServerURL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	if err != nil {
		return resourceDiscovery{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := route.client().Do(req)
	moved, _ := httpclient.AsRedirectRefused(err)
	var challenges []oauthex.Challenge
	if err == nil && resp != nil {
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(io.Discard, resp.Body)
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			challenges, _ = oauthex.ParseWWWAuthenticate(resp.Header.Values("WWW-Authenticate"))
		}
	}

	metaURL := resourceMetadataURLFromChallenges(challenges)
	for _, candidate := range protectedResourceMetadataURLs(metaURL, mcpServerURL) {
		prm, err := oauthex.GetProtectedResourceMetadata(ctx, candidate.url, candidate.resource, route.discoveryClient())
		if err != nil || prm == nil {
			continue
		}
		if len(prm.AuthorizationServers) == 0 {
			return resourceDiscovery{}, fmt.Errorf("protected resource metadata has no authorization servers")
		}
		return resourceDiscovery{prm: prm, scopes: scopesFromChallenges(challenges), moved: moved}, nil
	}

	u, err := url.Parse(mcpServerURL)
	if err != nil {
		return resourceDiscovery{}, fmt.Errorf("parse mcp url: %w", err)
	}
	root := *u
	root.Path = ""
	return resourceDiscovery{
		prm: &oauthex.ProtectedResourceMetadata{
			AuthorizationServers: []string{root.String()},
			Resource:             mcpServerURL,
		},
		scopes: scopesFromChallenges(challenges),
		moved:  moved,
	}, nil
}

type prmCandidate struct {
	url      string
	resource string
}

func protectedResourceMetadataURLs(metadataURL, resourceURL string) []prmCandidate {
	var out []prmCandidate
	if metadataURL != "" {
		out = append(out, prmCandidate{url: metadataURL, resource: resourceURL})
	}
	ru, err := url.Parse(resourceURL)
	if err != nil {
		return out
	}
	mu := *ru
	mu.Path = "/.well-known/oauth-protected-resource/" + strings.TrimLeft(ru.Path, "/")
	out = append(out, prmCandidate{url: mu.String(), resource: resourceURL})
	mu.Path = "/.well-known/oauth-protected-resource"
	ruRoot := *ru
	ruRoot.Path = ""
	out = append(out, prmCandidate{url: mu.String(), resource: ruRoot.String()})
	return out
}

func resourceMetadataURLFromChallenges(cs []oauthex.Challenge) string {
	for _, c := range cs {
		if u := c.Params["resource_metadata"]; u != "" {
			return u
		}
	}
	return ""
}

func scopesFromChallenges(cs []oauthex.Challenge) []string {
	for _, c := range cs {
		if strings.EqualFold(c.Scheme, "bearer") && c.Params["scope"] != "" {
			return strings.Fields(c.Params["scope"])
		}
	}
	return nil
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
}

func postToken(ctx context.Context, route *signInRoute, tokenURL string, form url.Values) (*oauth2.Token, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := route.client().Do(req)
	if refused, ok := httpclient.AsRedirectRefused(err); ok {
		// The server named this address, so no setting corrects it.
		return nil, &tokenEndpointError{Status: refused.Status}
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &tokenEndpointError{Status: resp.StatusCode, Code: tokenErrorCode(body)}
	}
	var tr tokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return nil, fmt.Errorf("parse token response: %w", err)
	}
	if tr.AccessToken == "" {
		return nil, fmt.Errorf("token response missing access_token")
	}
	tok := &oauth2.Token{
		AccessToken:  tr.AccessToken,
		RefreshToken: tr.RefreshToken,
		TokenType:    tr.TokenType,
	}
	if tr.ExpiresIn > 0 {
		tok.Expiry = time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second)
	}
	return tok, nil
}

// tokenErrorCode extracts the RFC 6749 error code from a token error body, or
// "" when the response is not a JSON error object.
func tokenErrorCode(body []byte) string {
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	return strings.TrimSpace(payload.Error)
}

func generatePKCE() (verifier, challenge string, err error) {
	verifier, err = randomURLString(32)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

func randomURLString(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
