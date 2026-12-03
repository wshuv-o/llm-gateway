// Package entra gets Microsoft Entra ID access tokens for Azure OpenAI, without the Azure SDK.
//
// Three sources are supported, checked in the same order as azidentity's DefaultAzureCredential:
//
//  1. Client secret: AZURE_TENANT_ID, AZURE_CLIENT_ID, AZURE_CLIENT_SECRET. The OAuth2
//     client-credentials grant against the tenant's v2.0 token endpoint.
//  2. Workload identity: AZURE_TENANT_ID, AZURE_CLIENT_ID, AZURE_FEDERATED_TOKEN_FILE. The same
//     grant, but the proof is a federated JWT (on AKS, Kubernetes mounts and rotates it; in
//     GitHub Actions it is the job's OIDC token) sent as a client assertion, so no secret exists.
//  3. Managed identity: IDENTITY_ENDPOINT and IDENTITY_HEADER, which Azure Container Apps and
//     App Service inject. AZURE_CLIENT_ID selects a user-assigned identity.
//
// Protocol references:
//   - client credentials (secret and assertion):
//     https://learn.microsoft.com/en-us/entra/identity-platform/v2-oauth2-client-creds-grant-flow
//   - Container Apps identity endpoint (api-version 2019-08-01, X-IDENTITY-HEADER):
//     https://learn.microsoft.com/en-us/azure/container-apps/managed-identity#rest-endpoint-reference
//
// Tokens last about an hour. Cache refreshes them a few minutes early, so a request is never
// sent with a token that expires in flight.
package entra

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultScope is the Entra scope for Azure OpenAI data-plane calls.
// https://learn.microsoft.com/en-us/azure/ai-foundry/openai/how-to/managed-identity
const DefaultScope = "https://cognitiveservices.azure.com/.default"

// DefaultAuthorityHost is the public-cloud authority. Sovereign clouds set AZURE_AUTHORITY_HOST.
const DefaultAuthorityHost = "https://login.microsoftonline.com/"

// JWTBearer is the client_assertion_type for a federated (workload identity) token.
const JWTBearer = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"

// Token is a bearer token and when it stops working.
type Token struct {
	Value   string
	Expires time.Time
}

// String never prints the token, so a %v in a log line can't leak it.
func (t Token) String() string { return "entra.Token{expires " + t.Expires.Format(time.RFC3339) + "}" }

// GoString covers %#v, which would otherwise print the struct fields.
func (t Token) GoString() string { return t.String() }

// Source returns a token to put in an Authorization header.
type Source interface {
	Token(ctx context.Context) (Token, error)
}

// FromEnvironment picks the token source the environment configures, wrapped in a Cache. It
// returns an error if none is configured, so a misconfigured deployment fails at startup.
func FromEnvironment(client *http.Client, scope string) (*Cache, error) {
	if scope == "" {
		scope = DefaultScope
	}
	tenant, clientID := os.Getenv("AZURE_TENANT_ID"), os.Getenv("AZURE_CLIENT_ID")
	secret, tokenFile := os.Getenv("AZURE_CLIENT_SECRET"), os.Getenv("AZURE_FEDERATED_TOKEN_FILE")
	authority := os.Getenv("AZURE_AUTHORITY_HOST")
	if authority == "" {
		authority = DefaultAuthorityHost
	}
	if secret != "" || tokenFile != "" {
		if tenant == "" || clientID == "" {
			return nil, errors.New("entra: AZURE_TENANT_ID and AZURE_CLIENT_ID must be set with AZURE_CLIENT_SECRET or AZURE_FEDERATED_TOKEN_FILE")
		}
		return NewCache(&ClientCredentials{
			AuthorityHost: authority, TenantID: tenant, ClientID: clientID,
			ClientSecret: secret, FederatedTokenFile: tokenFile, Scope: scope, Client: client,
		}), nil
	}
	endpoint, header := os.Getenv("IDENTITY_ENDPOINT"), os.Getenv("IDENTITY_HEADER")
	switch {
	case endpoint != "" && header != "":
		return NewCache(&ManagedIdentity{Endpoint: endpoint, Header: header, ClientID: clientID,
			Resource: strings.TrimSuffix(scope, "/.default"), Client: client}), nil
	case endpoint != "" || header != "":
		return nil, errors.New("entra: IDENTITY_ENDPOINT and IDENTITY_HEADER must be set together")
	}
	return nil, errors.New("entra: no Microsoft Entra credentials: set AZURE_TENANT_ID/AZURE_CLIENT_ID with " +
		"AZURE_CLIENT_SECRET or AZURE_FEDERATED_TOKEN_FILE (workload identity), or run with a managed identity")
}

// ClientCredentials is the OAuth2 client-credentials grant. Exactly one of ClientSecret and
// FederatedTokenFile is used; the secret wins if both are set (DefaultAzureCredential's order).
type ClientCredentials struct {
	AuthorityHost      string // https://login.microsoftonline.com/
	TenantID           string
	ClientID           string
	ClientSecret       string
	FederatedTokenFile string
	Scope              string
	Client             *http.Client
	Now                func() time.Time // for tests
}

// Token calls the token endpoint. The federated token file is re-read on every call because
// Kubernetes rotates it.
func (c *ClientCredentials) Token(ctx context.Context) (Token, error) {
	form := url.Values{
		"grant_type": {"client_credentials"},
		"client_id":  {c.ClientID},
		"scope":      {c.Scope},
	}
	if c.ClientSecret != "" {
		form.Set("client_secret", c.ClientSecret)
	} else {
		jwt, err := os.ReadFile(c.FederatedTokenFile)
		if err != nil {
			return Token{}, fmt.Errorf("entra: reading federated token file: %w", err)
		}
		form.Set("client_assertion_type", JWTBearer)
		form.Set("client_assertion", strings.TrimSpace(string(jwt)))
	}
	endpoint := strings.TrimRight(c.AuthorityHost, "/") + "/" + url.PathEscape(c.TenantID) + "/oauth2/v2.0/token"
	// The secret or assertion goes in the POST body, never in a URL a proxy or access log records.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return Token{}, fmt.Errorf("entra: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	start := now()
	body, err := do(c.Client, req)
	if err != nil {
		return Token{}, err
	}
	var r struct {
		AccessToken string          `json:"access_token"`
		ExpiresIn   json.RawMessage `json:"expires_in"` // seconds; a number, though some proxies send a string
	}
	if json.Unmarshal(body, &r) != nil || r.AccessToken == "" {
		return Token{}, errors.New("entra: token endpoint returned a response without a token")
	}
	secs, err := number(r.ExpiresIn)
	if err != nil || secs <= 0 {
		return Token{}, errors.New("entra: token endpoint returned no usable expires_in")
	}
	// Measured from when the request was sent, so time spent on the wire shortens, not extends, it.
	return Token{Value: r.AccessToken, Expires: start.Add(time.Duration(secs) * time.Second)}, nil
}

// ManagedIdentity gets a token from the identity endpoint Azure Container Apps and App Service
// expose inside the container.
type ManagedIdentity struct {
	Endpoint string // IDENTITY_ENDPOINT
	Header   string // IDENTITY_HEADER: rotated by the platform, an SSRF guard
	ClientID string // user-assigned identity; empty selects the system-assigned one
	Resource string // https://cognitiveservices.azure.com
	Client   *http.Client
}

func (m *ManagedIdentity) Token(ctx context.Context) (Token, error) {
	q := url.Values{"resource": {m.Resource}, "api-version": {"2019-08-01"}}
	if m.ClientID != "" {
		q.Set("client_id", m.ClientID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.Endpoint+"?"+q.Encode(), nil)
	if err != nil {
		return Token{}, fmt.Errorf("entra: %w", err)
	}
	req.Header.Set("X-IDENTITY-HEADER", m.Header)
	body, err := do(m.Client, req)
	if err != nil {
		return Token{}, err
	}
	var r struct {
		AccessToken string          `json:"access_token"`
		ExpiresOn   json.RawMessage `json:"expires_on"` // Unix seconds, as a string
	}
	if json.Unmarshal(body, &r) != nil || r.AccessToken == "" {
		return Token{}, errors.New("entra: identity endpoint returned a response without a token")
	}
	on, err := number(r.ExpiresOn)
	if err != nil || on <= 0 {
		return Token{}, errors.New("entra: identity endpoint returned no usable expires_on")
	}
	return Token{Value: r.AccessToken, Expires: time.Unix(on, 0)}, nil
}

func do(client *http.Client, req *http.Request) ([]byte, error) {
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		// url.Error includes the URL; ours never holds a secret (the form body does), so it is safe.
		return nil, fmt.Errorf("entra: calling %s: %w", req.URL.Host, errors.Unwrap(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("entra: reading token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, tokenError(resp.StatusCode, body)
	}
	return body, nil
}

// tokenError keeps only the OAuth error code and the AADSTS description. The raw body is never
// included: an error string ends up in logs, and we don't control what a proxy puts in a body.
func tokenError(status int, body []byte) error {
	var e struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		desc, _, _ := strings.Cut(e.Description, "\r\n") // drop the "Trace ID:/Correlation ID:" lines
		if len(desc) > 300 {
			desc = desc[:300] + "..."
		}
		return fmt.Errorf("entra: token endpoint HTTP %d: %s: %s", status, e.Error, desc)
	}
	return fmt.Errorf("entra: token endpoint HTTP %d", status)
}

// number accepts 3599 or "3599".
func number(raw json.RawMessage) (int64, error) {
	s := strings.Trim(string(raw), `"`)
	return strconv.ParseInt(s, 10, 64)
}

// Cache holds a token until shortly before it expires. Concurrent callers share one refresh: the
// mutex is held while fetching, so a burst of requests makes one token call.
type Cache struct {
	src Source
	// RefreshBefore is how long before expiry to fetch a new token. A request sent now may queue
	// or stream for minutes, so the margin must be larger than that. azidentity uses 5 minutes.
	RefreshBefore time.Duration
	Now           func() time.Time

	mu  sync.Mutex
	cur *Token
}

func NewCache(src Source) *Cache {
	return &Cache{src: src, RefreshBefore: 5 * time.Minute, Now: time.Now}
}

// SetClock replaces the clock used for expiry, in the cache and in a client-credentials source
// (which turns expires_in into a time). Tests use it to move time forward.
func (c *Cache) SetClock(now func() time.Time) {
	c.Now = now
	if cc, ok := c.src.(*ClientCredentials); ok {
		cc.Now = now
	}
}

func (c *Cache) Token(ctx context.Context) (Token, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.Now()
	if c.cur != nil && now.Before(c.cur.Expires.Add(-c.RefreshBefore)) {
		return *c.cur, nil
	}
	// Detach from the caller's cancellation (other callers wait on this fetch) but bound it.
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	fresh, err := c.src.Token(fetchCtx)
	if err != nil {
		// Entra is having a bad minute but the old token is still valid: keep using it, and try
		// again on the next request.
		if c.cur != nil && now.Before(c.cur.Expires) {
			return *c.cur, nil
		}
		return Token{}, err
	}
	c.cur = &fresh
	return fresh, nil
}
