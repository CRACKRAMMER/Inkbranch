package citadel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	defaultIntrospectTTL    = 15 * time.Second
	maxIntrospectCacheItems = 512
	defaultBrandingTTL      = 60 * time.Second
	fallbackBrandingTTL     = 15 * time.Second
	refreshRotationCacheTTL = 15 * time.Second
	maxRefreshCacheItems    = 256
)

// Config holds the settings required for Inkbranch to communicate with Citadel.
type Config struct {
	AppID              string
	InternalURL        string
	PublicURL          string
	InternalSecret     string
	SiteURL            string
	UpstreamURL        string
	RegistrationPolicy string
	BrandNameOverride  string
	HTTPClient         *http.Client
}

// RoleDefinition matches Citadel's /internal/v1/apps/register defined_roles element.
type RoleDefinition struct {
	Role        string   `json:"role"`
	Label       string   `json:"label"`
	Permissions []string `json:"permissions"`
}

// LocalizedText holds bilingual zh/en text for Citadel Waypost portal cards.
type LocalizedText struct {
	ZH string `json:"zh"`
	EN string `json:"en"`
}

// AppPublicMeta describes an application's Waypost portal card metadata.
type AppPublicMeta struct {
	Title       LocalizedText `json:"title"`
	Tag         LocalizedText `json:"tag"`
	Description LocalizedText `json:"description"`
	Accent      string        `json:"accent,omitempty"`
}

// RegisterPayload is the idempotent startup registration body sent to Citadel.
type RegisterPayload struct {
	AppID                  string           `json:"app_id"`
	Name                   string           `json:"name"`
	Description            string           `json:"description"`
	IconURL                string           `json:"icon_url"`
	PublicURL              string           `json:"public_url"`
	APIOrigin              string           `json:"api_origin,omitempty"`
	AdminPath              string           `json:"admin_path"`
	UpstreamURL            string           `json:"upstream_url"`
	HealthURL              string           `json:"health_url"`
	LoginPolicy            string           `json:"login_policy"`
	RegistrationPolicy     string           `json:"registration_policy,omitempty"`
	LegacyTokenPassthrough bool             `json:"legacy_token_passthrough"`
	PreservePolicy         *bool            `json:"preserve_policy,omitempty"`
	PublicVisible          *bool            `json:"public_visible,omitempty"`
	PublicSortOrder        *int             `json:"public_sort_order,omitempty"`
	PublicMeta             *AppPublicMeta   `json:"public_meta,omitempty"`
	OAuthRedirectURIs      []string         `json:"oauth_redirect_uris"`
	DefinedRoles           []RoleDefinition `json:"defined_roles"`
}

// RegisterResponse is Citadel's response to POST /internal/v1/apps/register.
type RegisterResponse struct {
	AppID              string `json:"app_id"`
	OAuthClientID      string `json:"oauth_client_id"`
	LoginPolicy        string `json:"login_policy"`
	RegistrationPolicy string `json:"registration_policy,omitempty"`
	RegisteredAt       string `json:"registered_at"`
}

// Branding describes the active identity provider white-label branding and Orbital Ring icons.
type Branding struct {
	Name               string `json:"name"`
	Mark               string `json:"mark,omitempty"`
	LogoURL            string `json:"logoUrl,omitempty"`
	IconURL            string `json:"iconUrl,omitempty"`
	IconMonoURL        string `json:"iconMonoUrl,omitempty"`
	FaviconURL         string `json:"faviconUrl,omitempty"`
	Subtitle           string `json:"subtitle,omitempty"`
	AllowRegistration  bool   `json:"allowRegistration"`
	DefaultBackground  string `json:"defaultBackground,omitempty"`
	BackgroundImageURL string `json:"backgroundImageUrl,omitempty"`
}

type publicBrandingWire struct {
	Name               string `json:"name"`
	Mark               string `json:"mark"`
	LogoURL            string `json:"logo_url"`
	IconURL            string `json:"icon_url"`
	FaviconURL         string `json:"favicon_url"`
	Subtitle           string `json:"subtitle"`
	AllowRegistration  *bool  `json:"allow_registration,omitempty"`
	DefaultBackground  string `json:"default_background,omitempty"`
	BackgroundImageURL string `json:"background_image_url,omitempty"`
}

// UserInfo represents a Citadel identity returned by introspection or OAuth token exchange.
type UserInfo struct {
	ID         string `json:"id"`
	Email      string `json:"email"`
	Name       string `json:"name"`
	AvatarURL  string `json:"avatar_url"`
	GlobalRole string `json:"global_role"`
}

// IntrospectResult is Citadel's response to POST /internal/v1/auth/introspect.
type IntrospectResult struct {
	Active     bool     `json:"active"`
	TokenKind  string   `json:"token_kind"`
	User       UserInfo `json:"user"`
	AppID      string   `json:"app_id"`
	AllowLogin bool     `json:"allow_login"`
	AllowAdmin bool     `json:"allow_admin"`
	AppRole    string   `json:"app_role"`
	Scopes     []string `json:"scopes"`
	ExpiresAt  string   `json:"expires_at"`
}

// OAuthAppGrant describes app-level grants returned in OAuth token exchange.
type OAuthAppGrant struct {
	AllowLogin  bool     `json:"allow_login"`
	AllowAdmin  bool     `json:"allow_admin"`
	AppRole     string   `json:"app_role"`
	Permissions []string `json:"permissions"`
}

// OAuthTokenResponse is Citadel's response to POST /internal/v1/oauth/token.
type OAuthTokenResponse struct {
	AccessToken  string         `json:"access_token"`
	TokenType    string         `json:"token_type"`
	ExpiresIn    int            `json:"expires_in"`
	RefreshToken string         `json:"refresh_token"`
	Scope        string         `json:"scope"`
	User         UserInfo       `json:"user"`
	AppGrant     *OAuthAppGrant `json:"app_grant,omitempty"`
}

// APIError captures non-2xx responses from Citadel internal endpoints.
type APIError struct {
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("citadel returned HTTP %d: %s", e.StatusCode, e.Body)
}

type cachedIntrospection struct {
	result      IntrospectResult
	cachedUntil time.Time
}

type cachedRefresh struct {
	result      OAuthTokenResponse
	cachedUntil time.Time
}

type refreshCall struct {
	done chan struct{}
	res  *OAuthTokenResponse
	err  error
}

// Client handles backend-to-backend integration with Citadel.
type Client struct {
	appID              string
	internalURL        string
	publicURL          string
	internalSecret     string
	siteURL            string
	upstreamURL        string
	registrationPolicy string
	brandNameOverride  string
	httpClient         *http.Client
	logger             *slog.Logger

	policyMu               sync.RWMutex
	liveLoginPolicy        string
	liveRegistrationPolicy string

	cacheMu         sync.RWMutex
	introspectCache map[string]cachedIntrospection

	refreshMu       sync.Mutex
	refreshInFlight map[string]*refreshCall
	refreshCache    map[string]cachedRefresh

	brandMu          sync.RWMutex
	brandCache       Branding
	brandCachedUntil time.Time
}

// NewClient creates a new Citadel backend client.
func NewClient(cfg Config, logger *slog.Logger) *Client {
	appID := strings.TrimSpace(cfg.AppID)
	if appID == "" {
		appID = "inkbranch"
	}
	siteURL := strings.TrimRight(strings.TrimSpace(cfg.SiteURL), "/")
	if siteURL == "" {
		siteURL = "http://localhost:3000"
	}
	upstreamURL := strings.TrimRight(strings.TrimSpace(cfg.UpstreamURL), "/")
	if upstreamURL == "" {
		upstreamURL = "http://127.0.0.1:3000"
	}
	regPolicy := strings.ToLower(strings.TrimSpace(cfg.RegistrationPolicy))
	if regPolicy != "open" {
		regPolicy = "disabled"
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 8 * time.Second}
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{
		appID:                  appID,
		internalURL:            strings.TrimRight(strings.TrimSpace(cfg.InternalURL), "/"),
		publicURL:              strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/"),
		internalSecret:         strings.TrimSpace(cfg.InternalSecret),
		siteURL:                siteURL,
		upstreamURL:            upstreamURL,
		registrationPolicy:     regPolicy,
		liveLoginPolicy:        "open",
		liveRegistrationPolicy: regPolicy,
		brandNameOverride:      strings.TrimSpace(cfg.BrandNameOverride),
		httpClient:             httpClient,
		logger:                 logger,
		introspectCache:        make(map[string]cachedIntrospection),
		refreshInFlight:        make(map[string]*refreshCall),
		refreshCache:           make(map[string]cachedRefresh),
	}
}

// LiveLoginPolicy returns the latest login_policy synchronized from Citadel
// ("open", "grant_required", or "disabled"; defaults to "open" before registration completes).
func (c *Client) LiveLoginPolicy() string {
	if c == nil {
		return "open"
	}
	c.policyMu.RLock()
	p := c.liveLoginPolicy
	c.policyMu.RUnlock()
	if p == "" {
		return "open"
	}
	return p
}

func (c *Client) setLiveLoginPolicy(policy string) {
	p := strings.ToLower(strings.TrimSpace(policy))
	switch p {
	case "open", "grant_required", "disabled":
	default:
		return
	}
	c.policyMu.Lock()
	c.liveLoginPolicy = p
	c.policyMu.Unlock()
}

// LiveRegistrationPolicy returns the latest registration policy synchronized from Citadel
// (falling back to the configured startup default before registration completes).
func (c *Client) LiveRegistrationPolicy() string {
	if c == nil {
		return "disabled"
	}
	c.policyMu.RLock()
	p := c.liveRegistrationPolicy
	c.policyMu.RUnlock()
	if p == "" {
		return c.registrationPolicy
	}
	return p
}

func (c *Client) setLiveRegistrationPolicy(policy string) {
	p := strings.ToLower(strings.TrimSpace(policy))
	if p != "open" && p != "disabled" {
		return
	}
	c.policyMu.Lock()
	c.liveRegistrationPolicy = p
	c.policyMu.Unlock()
}

// AppID returns the configured Citadel application ID.
func (c *Client) AppID() string {
	return c.appID
}

// PublicURL returns Citadel's configured public base URL.
func (c *Client) PublicURL() string {
	return c.publicURL
}

// OAuthClientID returns the Citadel OAuth2 client identifier for this application.
func (c *Client) OAuthClientID() string {
	return "cit_app_" + c.appID
}

// DefaultDefinedRoles returns Inkbranch's declared role matrix matching inkbranch.manifest.json.
func DefaultDefinedRoles() []RoleDefinition {
	return []RoleDefinition{
		{
			Role:        "viewer",
			Label:       "内容只读成员",
			Permissions: []string{"content:read"},
		},
		{
			Role:        "editor",
			Label:       "编辑与评论审核员",
			Permissions: []string{"content:read", "content:write", "media:write", "comments:moderate"},
		},
		{
			Role:  "admin",
			Label: "Inkbranch 超级管理员",
			Permissions: []string{
				"admin:*",
				"content:read",
				"content:write",
				"media:write",
				"comments:moderate",
				"webhooks:manage",
			},
		},
	}
}

// RegisterApp idempotently registers or updates Inkbranch's metadata and roles in Citadel.
func (c *Client) RegisterApp(ctx context.Context) (*RegisterResponse, error) {
	preservePolicy := true
	publicVisible := true
	publicSortOrder := 10
	payload := RegisterPayload{
		AppID:                  c.appID,
		Name:                   "Inkbranch",
		Description:            "Personal Knowledge System & Publishing Platform",
		IconURL:                c.siteURL + "/favicon.svg",
		PublicURL:              c.siteURL,
		APIOrigin:              c.siteURL,
		AdminPath:              "/blog/",
		UpstreamURL:            c.upstreamURL,
		HealthURL:              c.upstreamURL + "/api/health",
		LoginPolicy:            "open",
		RegistrationPolicy:     c.registrationPolicy,
		LegacyTokenPassthrough: true,
		PreservePolicy:         &preservePolicy,
		PublicVisible:          &publicVisible,
		PublicSortOrder:        &publicSortOrder,
		PublicMeta: &AppPublicMeta{
			Title:       LocalizedText{ZH: "Inkbranch", EN: "Inkbranch"},
			Tag:         LocalizedText{ZH: "技术博客", EN: "Tech Blog"},
			Description: LocalizedText{ZH: "随笔、工程笔记与深度技术写作", EN: "Essays, engineering notes, and deep technical writing"},
			Accent:      "blue",
		},
		OAuthRedirectURIs: []string{c.siteURL + "/api/v1/public/auth/callback"},
		DefinedRoles:      DefaultDefinedRoles(),
	}
	var out RegisterResponse
	if err := c.doInternalJSON(ctx, http.MethodPost, "/internal/v1/apps/register", payload, true, &out); err != nil {
		return nil, err
	}
	if out.LoginPolicy != "" {
		c.setLiveLoginPolicy(out.LoginPolicy)
	}
	if out.RegistrationPolicy != "" {
		c.setLiveRegistrationPolicy(out.RegistrationPolicy)
	}
	return &out, nil
}

// StartAutoRegister registers Inkbranch with Citadel in the background with exponential backoff
// so startup is never blocked when Citadel is temporarily unavailable.
func (c *Client) StartAutoRegister(ctx context.Context) {
	if c == nil || c.internalURL == "" {
		return
	}
	go func() {
		backoff := 2 * time.Second
		const maxBackoff = 60 * time.Second
		for {
			attemptCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			res, err := c.RegisterApp(attemptCtx)
			cancel()
			if err == nil {
				c.logger.Info("registered app with Citadel",
					"app_id", res.AppID,
					"oauth_client_id", res.OAuthClientID,
					"login_policy", res.LoginPolicy,
					"registration_policy", res.RegistrationPolicy,
				)
				warmCtx, warmCancel := context.WithTimeout(ctx, 3*time.Second)
				brand := c.GetBranding(warmCtx)
				warmCancel()
				c.logger.Info("loaded Citadel public branding",
					"brand_name", brand.Name,
					"allow_registration", brand.AllowRegistration,
				)
				return
			}
			c.logger.Warn("citadel app registration attempt failed; retrying",
				"error", err,
				"retry_in", backoff.String(),
			)
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}()
}

// IntrospectToken verifies a Citadel PAT (cit_pat_*) or OAuth2 access token (cit_at_*)
// against Citadel's internal introspection endpoint with a bounded 15s cache.
func (c *Client) IntrospectToken(ctx context.Context, rawToken string) (*IntrospectResult, error) {
	rawToken = strings.TrimSpace(rawToken)
	if rawToken == "" {
		return &IntrospectResult{Active: false}, nil
	}
	cacheKey := tokenCacheKey(rawToken)
	now := time.Now().UTC()

	c.cacheMu.RLock()
	cached, ok := c.introspectCache[cacheKey]
	c.cacheMu.RUnlock()
	if ok && now.Before(cached.cachedUntil) {
		cloned := cloneIntrospectResult(cached.result)
		return &cloned, nil
	}

	reqBody := struct {
		Token string `json:"token"`
		AppID string `json:"app_id"`
	}{
		Token: rawToken,
		AppID: c.appID,
	}
	var res IntrospectResult
	if err := c.doInternalJSON(ctx, http.MethodPost, "/internal/v1/auth/introspect", reqBody, true, &res); err != nil {
		return nil, err
	}

	if res.Active {
		until := now.Add(defaultIntrospectTTL)
		if res.ExpiresAt != "" {
			if exp, err := time.Parse(time.RFC3339, res.ExpiresAt); err == nil {
				if !exp.After(now) {
					res.Active = false
					cloned := cloneIntrospectResult(res)
					return &cloned, nil
				}
				if exp.Before(until) {
					until = exp
				}
			}
		}
		stored := cloneIntrospectResult(res)
		c.cacheMu.Lock()
		if len(c.introspectCache) >= maxIntrospectCacheItems {
			for k, v := range c.introspectCache {
				if !now.Before(v.cachedUntil) {
					delete(c.introspectCache, k)
				}
			}
			if len(c.introspectCache) >= maxIntrospectCacheItems {
				clear(c.introspectCache)
			}
		}
		c.introspectCache[cacheKey] = cachedIntrospection{
			result:      stored,
			cachedUntil: until,
		}
		c.cacheMu.Unlock()
	}

	cloned := cloneIntrospectResult(res)
	return &cloned, nil
}

// InvalidateTokenCache removes cached introspection and refresh rotation entries for rawToken.
func (c *Client) InvalidateTokenCache(rawToken string) {
	if c == nil || strings.TrimSpace(rawToken) == "" {
		return
	}
	key := tokenCacheKey(strings.TrimSpace(rawToken))
	c.cacheMu.Lock()
	delete(c.introspectCache, key)
	c.cacheMu.Unlock()

	c.refreshMu.Lock()
	delete(c.refreshCache, key)
	c.refreshMu.Unlock()
}

// ExchangeOAuthCode exchanges an OAuth2 authorization code and PKCE verifier via Citadel's internal endpoint.
func (c *Client) ExchangeOAuthCode(ctx context.Context, code, redirectURI, codeVerifier string) (*OAuthTokenResponse, error) {
	payload := map[string]string{
		"grant_type":    "authorization_code",
		"client_id":     c.OAuthClientID(),
		"code":          code,
		"redirect_uri":  redirectURI,
		"code_verifier": codeVerifier,
	}
	var out OAuthTokenResponse
	if err := c.doInternalJSON(ctx, http.MethodPost, "/internal/v1/oauth/token", payload, c.internalSecret != "", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RefreshOAuthToken refreshes a Citadel OAuth2 access token using a stored refresh_token.
// Concurrent requests carrying the same refresh_token share a single upstream Citadel RPC
// and a brief post-rotation cache so atomic refresh-token rotation never triggers Citadel's
// reuse-detection family revocation.
func (c *Client) RefreshOAuthToken(ctx context.Context, refreshToken string) (*OAuthTokenResponse, error) {
	tok := strings.TrimSpace(refreshToken)
	if tok == "" {
		return nil, fmt.Errorf("refresh token is required")
	}
	key := tokenCacheKey(tok)
	now := time.Now().UTC()

	c.refreshMu.Lock()
	if cached, ok := c.refreshCache[key]; ok && now.Before(cached.cachedUntil) {
		c.refreshMu.Unlock()
		cloned := cloneOAuthTokenResponse(cached.result)
		return &cloned, nil
	}
	if call, ok := c.refreshInFlight[key]; ok {
		c.refreshMu.Unlock()
		select {
		case <-call.done:
			if call.err != nil {
				return nil, call.err
			}
			cloned := cloneOAuthTokenResponse(*call.res)
			return &cloned, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &refreshCall{done: make(chan struct{})}
	c.refreshInFlight[key] = call
	c.refreshMu.Unlock()

	rpcCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	payload := map[string]string{
		"grant_type":    "refresh_token",
		"client_id":     c.OAuthClientID(),
		"refresh_token": tok,
	}
	var out OAuthTokenResponse
	err := c.doInternalJSON(rpcCtx, http.MethodPost, "/internal/v1/oauth/token", payload, c.internalSecret != "", &out)
	cancel()

	c.refreshMu.Lock()
	delete(c.refreshInFlight, key)
	if err == nil {
		stored := cloneOAuthTokenResponse(out)
		call.res = &stored
		until := time.Now().UTC().Add(refreshRotationCacheTTL)
		if len(c.refreshCache) >= maxRefreshCacheItems {
			pruneNow := time.Now().UTC()
			for k, v := range c.refreshCache {
				if !pruneNow.Before(v.cachedUntil) {
					delete(c.refreshCache, k)
				}
			}
			if len(c.refreshCache) >= maxRefreshCacheItems {
				clear(c.refreshCache)
			}
		}
		c.refreshCache[key] = cachedRefresh{
			result:      stored,
			cachedUntil: until,
		}
	} else {
		call.err = err
	}
	close(call.done)
	c.refreshMu.Unlock()

	if err != nil {
		return nil, err
	}
	cloned := cloneOAuthTokenResponse(out)
	return &cloned, nil
}

// RevokeOAuthToken revokes a Citadel OAuth2 access or refresh token via RFC 7009 POST /oauth/revoke.
func (c *Client) RevokeOAuthToken(ctx context.Context, rawToken, tokenTypeHint string) error {
	if c == nil {
		return nil
	}
	tok := strings.TrimSpace(rawToken)
	if tok == "" {
		return nil
	}
	c.InvalidateTokenCache(tok)

	payload := map[string]string{
		"token":     tok,
		"client_id": c.OAuthClientID(),
	}
	if hint := strings.TrimSpace(tokenTypeHint); hint != "" {
		payload["token_type_hint"] = hint
	}
	return c.doInternalJSON(ctx, http.MethodPost, "/oauth/revoke", payload, false, nil)
}

// DefaultBranding builds safe default Citadel branding (zero hardcoded production brand names).
func DefaultBranding(publicURL, brandNameOverride string) Branding {
	base := strings.TrimRight(strings.TrimSpace(publicURL), "/")
	name := strings.TrimSpace(brandNameOverride)
	if name == "" {
		name = "Citadel"
	}
	b := Branding{
		Name:     name,
		Subtitle: "Single Sign-On Gate",
	}
	if base != "" {
		b.IconURL = base + "/brand/icon.svg"
		b.IconMonoURL = base + "/brand/icon-mono.svg"
		b.FaviconURL = base + "/favicon.svg"
	}
	return b
}

// GetBranding fetches Citadel's live white-label branding from GET /api/v1/public/branding
// with a 60s in-memory cache and safe fallback to DefaultBranding.
func (c *Client) GetBranding(ctx context.Context) Branding {
	if c == nil {
		return DefaultBranding("", "")
	}
	now := time.Now().UTC()

	c.brandMu.RLock()
	cached := c.brandCache
	validUntil := c.brandCachedUntil
	c.brandMu.RUnlock()
	if now.Before(validUntil) && cached.Name != "" {
		return cached
	}

	fallback := DefaultBranding(c.publicURL, c.brandNameOverride)
	if c.internalURL == "" {
		c.storeBrandingCache(fallback, now.Add(fallbackBrandingTTL))
		return fallback
	}

	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	var wire publicBrandingWire
	if err := c.doInternalGetJSON(reqCtx, "/api/v1/public/branding", &wire); err != nil {
		c.logger.Debug("citadel branding fetch fell back to default", "error", err)
		c.storeBrandingCache(fallback, now.Add(fallbackBrandingTTL))
		return fallback
	}

	resolved := fallback
	if name := strings.TrimSpace(wire.Name); name != "" && c.brandNameOverride == "" {
		resolved.Name = name
	}
	if mark := strings.TrimSpace(wire.Mark); mark != "" {
		resolved.Mark = mark
	}
	if sub := strings.TrimSpace(wire.Subtitle); sub != "" {
		resolved.Subtitle = sub
	}
	if u := sanitizeBrandAssetURL(wire.LogoURL, c.publicURL); u != "" {
		resolved.LogoURL = u
	}
	if u := sanitizeBrandAssetURL(wire.IconURL, c.publicURL); u != "" {
		resolved.IconURL = u
	}
	if u := sanitizeBrandAssetURL(wire.FaviconURL, c.publicURL); u != "" {
		resolved.FaviconURL = u
	}
	if wire.AllowRegistration != nil {
		resolved.AllowRegistration = *wire.AllowRegistration
	}
	if bg := strings.TrimSpace(wire.DefaultBackground); bg != "" {
		resolved.DefaultBackground = bg
	}
	if u := sanitizeBrandAssetURL(wire.BackgroundImageURL, c.publicURL); u != "" {
		resolved.BackgroundImageURL = u
	}
	c.storeBrandingCache(resolved, now.Add(defaultBrandingTTL))
	return resolved
}

// ClearBrandingCache invalidates the cached public branding snapshot.
func (c *Client) ClearBrandingCache() {
	if c == nil {
		return
	}
	c.brandMu.Lock()
	c.brandCachedUntil = time.Time{}
	c.brandMu.Unlock()
}

func (c *Client) storeBrandingCache(b Branding, until time.Time) {
	c.brandMu.Lock()
	c.brandCache = b
	c.brandCachedUntil = until
	c.brandMu.Unlock()
}

func (c *Client) doInternalGetJSON(ctx context.Context, path string, out any) error {
	if c.internalURL == "" {
		return fmt.Errorf("citadel internal URL is not configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.internalURL+path, nil)
	if err != nil {
		return fmt.Errorf("create citadel GET request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("citadel GET %s: %w", path, err)
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return fmt.Errorf("read citadel GET %s: %w", path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(bodyBytes))
		if len(msg) > 256 {
			msg = msg[:256]
		}
		return &APIError{StatusCode: resp.StatusCode, Body: msg}
	}
	if out != nil && len(bytes.TrimSpace(bodyBytes)) > 0 {
		if err := json.Unmarshal(bodyBytes, out); err != nil {
			return fmt.Errorf("decode citadel GET %s: %w", path, err)
		}
	}
	return nil
}

func sanitizeBrandAssetURL(raw, publicBase string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 512 {
		return ""
	}
	if strings.HasPrefix(trimmed, "/") {
		if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, `/\`) {
			return ""
		}
		if base := strings.TrimRight(strings.TrimSpace(publicBase), "/"); base != "" {
			return base + trimmed
		}
		return trimmed
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" {
		return ""
	}
	if parsed.Scheme != "https" && parsed.Scheme != "http" {
		return ""
	}
	return parsed.String()
}

func (c *Client) doInternalJSON(ctx context.Context, method, path string, reqPayload any, sendSecret bool, out any) error {
	if c.internalURL == "" {
		return fmt.Errorf("citadel internal URL is not configured")
	}
	rawBody, err := json.Marshal(reqPayload)
	if err != nil {
		return fmt.Errorf("marshal citadel request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.internalURL+path, bytes.NewReader(rawBody))
	if err != nil {
		return fmt.Errorf("create citadel request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if sendSecret && c.internalSecret != "" {
		req.Header.Set("Authorization", "Bearer "+c.internalSecret)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("citadel request %s: %w", path, err)
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read citadel response %s: %w", path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(bodyBytes))
		if len(msg) > 512 {
			msg = msg[:512]
		}
		return &APIError{
			StatusCode: resp.StatusCode,
			Body:       msg,
		}
	}
	if out != nil && len(bytes.TrimSpace(bodyBytes)) > 0 {
		if err := json.Unmarshal(bodyBytes, out); err != nil {
			return fmt.Errorf("decode citadel response %s: %w", path, err)
		}
	}
	return nil
}

func tokenCacheKey(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}

func cloneIntrospectResult(in IntrospectResult) IntrospectResult {
	out := in
	if len(in.Scopes) > 0 {
		out.Scopes = append([]string(nil), in.Scopes...)
	}
	return out
}

func cloneOAuthTokenResponse(in OAuthTokenResponse) OAuthTokenResponse {
	out := in
	if in.AppGrant != nil {
		grant := *in.AppGrant
		if len(in.AppGrant.Permissions) > 0 {
			grant.Permissions = append([]string(nil), in.AppGrant.Permissions...)
		}
		out.AppGrant = &grant
	}
	return out
}
