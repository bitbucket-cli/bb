package bitbucket

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/bitbucket-cli/bb/generated/bitbucket"
	"github.com/bitbucket-cli/bb/internal/config"
	"github.com/bitbucket-cli/bb/pkg/auth"
)

// baseURL is the Bitbucket Cloud API root. A var (not const) so tests can point
// the direct repository helpers at an httptest server.
var baseURL = "https://api.bitbucket.org/2.0"

// defaultHTTPClient is the shared transport for all API calls. Unlike
// http.DefaultClient it carries a timeout, so a hung or slow-loris server can't
// make bb block forever. Mirrors the 30s used by the OAuth token-exchange client.
var defaultHTTPClient = &http.Client{Timeout: 30 * time.Second}

// For testing - allows mocking
var (
	refreshAccessToken          = auth.RefreshAccessToken
	newBitbucketClient          = bitbucket.NewClient
	accessTokenExpiredOrUnknown = auth.AccessTokenExpiredOrUnknown
)

// Client wraps the generated Bitbucket client with authentication
type Client struct {
	*bitbucket.Client
	httpClient *authClient
}

// authClient is an HTTP client that attaches the resolved credential
// (Bearer or Basic) to each request.
type authClient struct {
	cred       auth.Credential
	tokenMu    sync.RWMutex
	underlying *http.Client
	origin     string // configured API origin; empty only for internal test clients
	canRefresh bool   // false when using BITBUCKET_API_TOKEN
}

func (c *authClient) Do(req *http.Request) (*http.Response, error) {
	origin := c.origin
	if origin == "" {
		origin = requestOrigin(req.URL)
	}
	if requestOrigin(req.URL) != origin || req.URL.User != nil {
		return nil, fmt.Errorf("refusing authenticated request outside configured API origin")
	}
	// Clone the transport client so redirect policy stays local to this request.
	transport := *c.underlying
	previousRedirect := transport.CheckRedirect
	transport.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if next.URL.User != nil {
			return fmt.Errorf("refusing redirect with embedded credentials")
		}
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		if via[len(via)-1].URL.Scheme == "https" && next.URL.Scheme != "https" {
			return fmt.Errorf("refusing HTTPS redirect downgrade")
		}
		if previousRedirect != nil {
			if err := previousRedirect(next, via); err != nil {
				return err
			}
		}
		if requestOrigin(next.URL) != origin {
			next.Header.Del("Authorization")
			next.Header.Del("Proxy-Authorization")
		}
		return nil
	}

	c.tokenMu.RLock()
	cred := c.cred
	c.tokenMu.RUnlock()

	cred.Apply(req)

	// Snapshot body so we can replay it on a 401 retry.
	var bodySnapshot []byte
	if req.Body != nil && req.Body != http.NoBody {
		var err error
		bodySnapshot, err = io.ReadAll(req.Body)
		if err != nil {
			_ = req.Body.Close()
			return nil, fmt.Errorf("failed to read request body: %w", err)
		}
		_ = req.Body.Close()
		req.Body = io.NopCloser(bytes.NewReader(bodySnapshot))
	}

	resp, err := transport.Do(req)
	if err != nil {
		return nil, err
	}

	// Handle token refresh on 401 (only for OAuth tokens, which are Bearer)
	if resp.StatusCode == http.StatusUnauthorized && cred.Token != "" && c.canRefresh {
		resp.Body.Close()

		newTokens, err := refreshAccessToken()
		if err != nil {
			return nil, fmt.Errorf("authentication expired, please run 'bb auth login': %w", err)
		}

		refreshed := auth.Credential{Scheme: auth.SchemeBearer, Token: newTokens.AccessToken}
		c.tokenMu.Lock()
		c.cred = refreshed
		c.tokenMu.Unlock()

		refreshed.Apply(req)
		if bodySnapshot != nil {
			req.Body = io.NopCloser(bytes.NewReader(bodySnapshot))
		}
		return transport.Do(req)
	}

	// Bitbucket returns 404 (not 401) for an expired token hitting a PRIVATE
	// resource. If the access token is expired or its expiry is unknown, treat a
	// 404 as a possibly-masked auth failure: refresh once and retry. A token with
	// a known, valid expiry skips this, so genuine 404s aren't retried. On refresh
	// failure we fall through and return the original 404.
	if resp.StatusCode == http.StatusNotFound && cred.Token != "" && c.canRefresh && accessTokenExpiredOrUnknown() {
		if newTokens, rErr := refreshAccessToken(); rErr == nil {
			resp.Body.Close()

			refreshed := auth.Credential{Scheme: auth.SchemeBearer, Token: newTokens.AccessToken}
			c.tokenMu.Lock()
			c.cred = refreshed
			c.tokenMu.Unlock()

			refreshed.Apply(req)
			if bodySnapshot != nil {
				req.Body = io.NopCloser(bytes.NewReader(bodySnapshot))
			}
			return transport.Do(req)
		}
	}

	return resp, nil
}

// requestOrigin compares scheme, hostname and effective port rather than DNS suffixes.
func requestOrigin(u *url.URL) string {
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else if u.Scheme == "http" {
			port = "80"
		}
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Hostname()) + ":" + port
}

func mustParseAPIURL(raw string) *url.URL {
	u, _ := url.Parse(raw)
	if u == nil {
		return &url.URL{}
	}
	return u
}

// Option changes how NewClientWith builds a client.
type Option func(*clientOptions)

type clientOptions struct {
	baseURL string
	cred    *auth.Credential
}

// WithBaseURL points the client at another API root, for example an
// httptest server or a proxy. Every request the client makes, including the
// direct repository helpers, goes to this root, and the credential is only
// ever sent to its origin. The URL must be absolute http or https.
func WithBaseURL(raw string) Option {
	return func(o *clientOptions) { o.baseURL = raw }
}

// WithCredential uses the given credential instead of the stored one. The
// stored tokens are not read and the credential is never refreshed, so a
// test can pass a dummy token and be sure the real one is not used.
func WithCredential(cred auth.Credential) Option {
	return func(o *clientOptions) { o.cred = &cred }
}

// NewClient creates a new authenticated Bitbucket API client
func NewClient() (*Client, error) {
	return NewClientWith()
}

// NewClientWith creates an authenticated client with options. With no
// options it is NewClient.
func NewClientWith(opts ...Option) (*Client, error) {
	o := clientOptions{baseURL: baseURL}
	for _, opt := range opts {
		opt(&o)
	}
	base := strings.TrimSuffix(o.baseURL, "/")
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return nil, fmt.Errorf("invalid API base URL %q: want an absolute http or https URL without credentials", o.baseURL)
	}

	var cred auth.Credential
	// Tokens can only be refreshed with stored OAuth, not with an API token
	// or a credential the caller supplied.
	canRefresh := false
	if o.cred != nil {
		cred = *o.cred
	} else {
		// A library caller has not run the CLI's start-up: read the config
		// here so the stored login can be found and refreshed.
		if err := config.Load(); err != nil {
			return nil, err
		}
		auth.SetTokenStoreMode(config.GetTokenStore())
		cred, err = auth.GetCredential()
		if err != nil {
			return nil, err
		}
		canRefresh = !auth.HasAPIToken()
	}

	httpClient := &authClient{
		cred:       cred,
		underlying: defaultHTTPClient,
		origin:     requestOrigin(u),
		canRefresh: canRefresh,
	}

	client, err := newBitbucketClient(base, bitbucket.WithHTTPClient(httpClient))
	if err != nil {
		return nil, fmt.Errorf("failed to create API client: %w", err)
	}

	return &Client{
		Client:     client,
		httpClient: httpClient,
	}, nil
}

// apiBase is the API root this client talks to, without a trailing slash.
func (c *Client) apiBase() string {
	if c != nil && c.Client != nil && c.Server != "" {
		return strings.TrimSuffix(c.Server, "/")
	}
	return baseURL
}

// NewClientOptional returns an authenticated client, or nil when no credentials
// are configured (no BITBUCKET_API_TOKEN and no stored OAuth tokens). Useful for
// callers that treat Bitbucket access as optional.
func NewClientOptional() *Client {
	if !auth.HasAPIToken() && !auth.HasStoredTokens() {
		return nil
	}
	client, err := NewClient()
	if err != nil {
		return nil
	}
	return client
}

// NewUnauthenticatedClient creates a client without authentication (for public endpoints)
func NewUnauthenticatedClient() (*Client, error) {
	client, err := newBitbucketClient(baseURL)
	if err != nil {
		return nil, fmt.Errorf("failed to create API client: %w", err)
	}

	return &Client{
		Client: client,
	}, nil
}

// Helper types for common operations
// (Repository lives in repositories.go alongside its API methods.)

// PullRequest represents a simplified PR structure
type PullRequest struct {
	ID          int
	Title       string
	Description string
	State       string
	Author      string
	Source      string
	Destination string
	CreatedOn   string
	UpdatedOn   string
}

// Branch represents a simplified branch structure
type Branch struct {
	Name   string
	Target string
}

// Pipeline represents a simplified pipeline structure
type Pipeline struct {
	UUID        string
	BuildNum    int
	State       string
	Result      string
	CreatedOn   string
	CompletedOn string
	Duration    int
	Target      string
}

// Workspace/repo context helper
type RepoContext struct {
	Workspace string
	RepoSlug  string
}

// ParseRepoContext parses "workspace/repo" format
func ParseRepoContext(fullName string) (*RepoContext, error) {
	parts := strings.SplitN(fullName, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, fmt.Errorf("invalid repository format: expected 'workspace/repo', got '%s'", fullName)
	}
	return &RepoContext{Workspace: parts[0], RepoSlug: parts[1]}, nil
}

// authHintFor404 returns a re-login hint for a 404 that an expired OAuth token
// can cause: Bitbucket masks unauthorized access to PRIVATE resources as 404, so
// a "not found" often really means the session expired. Empty for API-token auth
// (where `bb auth login` doesn't apply) and for non-404 statuses.
func authHintFor404(statusCode int) string {
	if statusCode != http.StatusNotFound || auth.HasAPIToken() {
		return ""
	}
	return " — if it should exist, your session may have expired; run `bb auth login`"
}

// Helper to check response status
func CheckResponse(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return fmt.Errorf("API error: %s%s", resp.Status, authHintFor404(resp.StatusCode))
}

// GetURL makes an authenticated GET request to an arbitrary URL.
// Used to follow Bitbucket pagination "next" links.
func (c *Client) GetURL(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	if c.httpClient != nil {
		return c.httpClient.Do(req)
	}
	// Unauthenticated client (e.g. created directly in tests).
	return defaultHTTPClient.Do(req)
}

// Request makes an authenticated request with an optional JSON body and returns
// the raw response. It routes through the same credential/refresh layer as the
// generated client, and is used for Bitbucket endpoints the generated client
// doesn't cover (e.g. pipeline/repository variables). A path beginning with
// "http" is used verbatim; otherwise it is resolved against the API base URL.
func (c *Client) Request(ctx context.Context, method, path string, body interface{}) (*http.Response, error) {
	url := path
	if !strings.HasPrefix(path, "http") {
		url = c.apiBase() + path
	}

	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("failed to encode request body: %w", err)
		}
		reader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	// Prefer the auth client (credentials + 401 refresh). Fall back to the
	// embedded client's HTTP doer, which tests set to reach the httptest server.
	if c.httpClient != nil {
		return c.httpClient.Do(req)
	}
	if c.Client != nil && c.Client.Client != nil {
		return c.Client.Client.Do(req)
	}
	return defaultHTTPClient.Do(req)
}

// RequestRaw is like Request but sends a pre-encoded body with an explicit
// content type (e.g. multipart/form-data), for endpoints the generated client
// doesn't cover that aren't simple JSON.
func (c *Client) RequestRaw(ctx context.Context, method, path, contentType string, body io.Reader) (*http.Response, error) {
	url := path
	if !strings.HasPrefix(path, "http") {
		url = c.apiBase() + path
	}

	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	if c.httpClient != nil {
		return c.httpClient.Do(req)
	}
	if c.Client != nil && c.Client.Client != nil {
		return c.Client.Client.Do(req)
	}
	return defaultHTTPClient.Do(req)
}

// Context helper
func DefaultContext() context.Context {
	return context.Background()
}
