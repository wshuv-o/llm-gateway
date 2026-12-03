// Package credentials finds AWS credentials for signing requests, without the AWS SDK.
//
// Two sources are supported, checked in the same order as the AWS SDKs:
//
//  1. Static keys from the environment: AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and, for
//     temporary keys, AWS_SESSION_TOKEN.
//  2. Web identity: AWS_WEB_IDENTITY_TOKEN_FILE and AWS_ROLE_ARN. The token file holds an OIDC
//     JWT (on EKS with IRSA, Kubernetes mounts and rotates it; in GitHub Actions you write the
//     job's OIDC token there). It is exchanged with STS AssumeRoleWithWebIdentity for temporary
//     keys, so no long-lived AWS secret exists anywhere.
//
// Temporary credentials expire (by default after an hour). Cache refreshes them a few minutes
// early, so a request is never signed with keys that expire in flight.
package credentials

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/wshuv-o/llm-gateway/internal/aws/sigv4"
)

// Provider returns credentials to sign a request with.
type Provider interface {
	Retrieve(ctx context.Context) (sigv4.Credentials, error)
}

// Region is the AWS region from the environment: AWS_REGION, else AWS_DEFAULT_REGION.
func Region() string {
	if r := os.Getenv("AWS_REGION"); r != "" {
		return r
	}
	return os.Getenv("AWS_DEFAULT_REGION")
}

// FromEnvironment picks the credential source the environment configures, wrapped in a Cache.
// It returns an error if none is configured, so a misconfigured deployment fails at startup.
func FromEnvironment(client *http.Client) (Provider, error) {
	id, secret := os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY")
	switch {
	case id != "" && secret != "":
		return NewCache(Static{sigv4.Credentials{AccessKeyID: id, SecretAccessKey: secret,
			SessionToken: os.Getenv("AWS_SESSION_TOKEN")}}), nil
	case id != "" || secret != "":
		return nil, errors.New("AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY must be set together")
	}
	tokenFile, role := os.Getenv("AWS_WEB_IDENTITY_TOKEN_FILE"), os.Getenv("AWS_ROLE_ARN")
	switch {
	case tokenFile != "" && role != "":
		return NewCache(&WebIdentity{
			RoleARN:     role,
			TokenFile:   tokenFile,
			SessionName: os.Getenv("AWS_ROLE_SESSION_NAME"),
			Endpoint:    stsEndpoint(),
			Client:      client,
		}), nil
	case tokenFile != "" || role != "":
		return nil, errors.New("AWS_WEB_IDENTITY_TOKEN_FILE and AWS_ROLE_ARN must be set together")
	}
	return nil, errors.New("no AWS credentials: set AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY, " +
		"or AWS_WEB_IDENTITY_TOKEN_FILE/AWS_ROLE_ARN (EKS IRSA, GitHub OIDC)")
}

// stsEndpoint is the regional STS endpoint, overridable with AWS_ENDPOINT_URL_STS (the same
// variable the AWS SDKs read; the tests use it to point at a fake STS).
func stsEndpoint() string {
	if e := os.Getenv("AWS_ENDPOINT_URL_STS"); e != "" {
		return e
	}
	if r := Region(); r != "" {
		return "https://sts." + r + ".amazonaws.com"
	}
	return "https://sts.amazonaws.com"
}

// Static returns the same credentials every time.
type Static struct{ Creds sigv4.Credentials }

func (s Static) Retrieve(context.Context) (sigv4.Credentials, error) { return s.Creds, nil }

// WebIdentity exchanges an OIDC token for temporary credentials with STS
// AssumeRoleWithWebIdentity. That call is not signed (the token is the proof of identity),
// which is how a pod or CI job with no AWS keys gets its first ones.
type WebIdentity struct {
	RoleARN     string
	TokenFile   string
	SessionName string // shows up in CloudTrail; defaults to llm-gateway-<unix time>
	Endpoint    string // e.g. https://sts.us-east-1.amazonaws.com
	Client      *http.Client
	Now         func() time.Time // for tests; defaults to time.Now
}

// Retrieve calls STS. The token file is re-read on every call because Kubernetes rotates it.
func (w *WebIdentity) Retrieve(ctx context.Context) (sigv4.Credentials, error) {
	now := time.Now
	if w.Now != nil {
		now = w.Now
	}
	token, err := os.ReadFile(w.TokenFile)
	if err != nil {
		return sigv4.Credentials{}, fmt.Errorf("web identity: reading token file: %w", err)
	}
	session := w.SessionName
	if session == "" {
		session = fmt.Sprintf("llm-gateway-%d", now().Unix())
	}
	// POST with a form body, as the SDKs do, so the token is never part of a URL that a proxy
	// or access log might record.
	form := url.Values{
		"Action":           {"AssumeRoleWithWebIdentity"},
		"Version":          {"2011-06-15"},
		"RoleArn":          {w.RoleARN},
		"RoleSessionName":  {session},
		"WebIdentityToken": {strings.TrimSpace(string(token))},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(w.Endpoint, "/")+"/", strings.NewReader(form.Encode()))
	if err != nil {
		return sigv4.Credentials{}, fmt.Errorf("web identity: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/xml")
	client := w.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return sigv4.Credentials{}, fmt.Errorf("web identity: calling STS: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return sigv4.Credentials{}, fmt.Errorf("web identity: reading STS response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return sigv4.Credentials{}, stsError(resp.StatusCode, body)
	}

	// <AssumeRoleWithWebIdentityResponse><AssumeRoleWithWebIdentityResult><Credentials>
	//   <AccessKeyId/><SecretAccessKey/><SessionToken/><Expiration>2026-11-08T13:00:00Z</Expiration>
	var r struct {
		Creds struct {
			AccessKeyID     string    `xml:"AccessKeyId"`
			SecretAccessKey string    `xml:"SecretAccessKey"`
			SessionToken    string    `xml:"SessionToken"`
			Expiration      time.Time `xml:"Expiration"`
		} `xml:"AssumeRoleWithWebIdentityResult>Credentials"`
	}
	if err := xml.Unmarshal(body, &r); err != nil || r.Creds.AccessKeyID == "" || r.Creds.SecretAccessKey == "" {
		return sigv4.Credentials{}, errors.New("web identity: STS returned a response without credentials")
	}
	return sigv4.Credentials{AccessKeyID: r.Creds.AccessKeyID, SecretAccessKey: r.Creds.SecretAccessKey,
		SessionToken: r.Creds.SessionToken, Expires: r.Creds.Expiration}, nil
}

// stsError keeps only STS's error code and message. The raw body is never included: an error
// string ends up in logs, and we don't control what an upstream (or a proxy) puts in a body.
func stsError(status int, body []byte) error {
	var e struct {
		Code    string `xml:"Error>Code"`
		Message string `xml:"Error>Message"`
	}
	if xml.Unmarshal(body, &e) == nil && e.Code != "" {
		return fmt.Errorf("web identity: STS HTTP %d: %s: %s", status, e.Code, e.Message)
	}
	return fmt.Errorf("web identity: STS HTTP %d", status)
}

// Cache holds credentials until shortly before they expire. Concurrent callers share one
// refresh: the mutex is held while fetching, so a burst of requests makes one STS call.
type Cache struct {
	src Provider
	// RefreshBefore is how long before expiry to fetch new credentials. A request signed now
	// may wait in a queue or stream for minutes, so the margin must be larger than that.
	RefreshBefore time.Duration
	Now           func() time.Time

	mu  sync.Mutex
	cur *sigv4.Credentials
}

func NewCache(src Provider) *Cache {
	return &Cache{src: src, RefreshBefore: 5 * time.Minute, Now: time.Now}
}

func (c *Cache) Retrieve(ctx context.Context) (sigv4.Credentials, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.Now()
	if c.cur != nil && (c.cur.Expires.IsZero() || now.Before(c.cur.Expires.Add(-c.RefreshBefore))) {
		return *c.cur, nil
	}
	// Detach from the caller's cancellation (other callers wait on this fetch) but bound it.
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	fresh, err := c.src.Retrieve(fetchCtx)
	if err != nil {
		// STS is having a bad minute but the old keys are still valid: keep using them, and try
		// again on the next request.
		if c.cur != nil && now.Before(c.cur.Expires) {
			return *c.cur, nil
		}
		return sigv4.Credentials{}, err
	}
	c.cur = &fresh
	return fresh, nil
}
