package entra

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wshuv-o/llm-gateway/internal/azure/azuretest"
)

const (
	tenant   = "11111111-2222-3333-4444-555555555555"
	clientID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	secret   = "client-secret-value~do-not-log"
)

// clearEnv unsets every variable FromEnvironment reads, so the developer's shell can't leak in.
func clearEnv(t *testing.T) {
	for _, k := range []string{"AZURE_TENANT_ID", "AZURE_CLIENT_ID", "AZURE_CLIENT_SECRET", "AZURE_FEDERATED_TOKEN_FILE",
		"AZURE_AUTHORITY_HOST", "IDENTITY_ENDPOINT", "IDENTITY_HEADER"} {
		t.Setenv(k, "")
	}
}

func TestClientSecretGrant(t *testing.T) {
	clearEnv(t)
	fe := azuretest.NewEntra(t, tenant, clientID, secret)
	t.Setenv("AZURE_TENANT_ID", tenant)
	t.Setenv("AZURE_CLIENT_ID", clientID)
	t.Setenv("AZURE_CLIENT_SECRET", secret)
	t.Setenv("AZURE_AUTHORITY_HOST", fe.URL+"/")
	c, err := FromEnvironment(fe.Client(), "")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := c.Token(context.Background())
	if err != nil || !fe.Valid(tok.Value) {
		t.Fatalf("%v %v", tok, err)
	}
	if d := time.Until(tok.Expires); d < 59*time.Minute || d > 61*time.Minute {
		t.Fatalf("expires_in 3600 should give about an hour, got %v", d)
	}
	f := fe.Forms()[0]
	if f.Get("grant_type") != "client_credentials" || f.Get("scope") != DefaultScope || f.Get("client_secret") != secret || f.Has("client_assertion") {
		t.Fatalf("form: %v", f)
	}
	if q := fe.RawQueries()[0]; q != "" {
		t.Fatalf("nothing may go in the URL, got %q", q)
	}
	// Formatting the token, as a careless log line would, must not print it.
	for _, s := range []string{fmt.Sprint(tok), fmt.Sprintf("%v %+v %#v", tok, tok, tok)} {
		if strings.Contains(s, tok.Value) {
			t.Fatalf("token printed: %s", s)
		}
	}
}

func TestWrongSecretErrorKeepsSecretOut(t *testing.T) {
	fe := azuretest.NewEntra(t, tenant, clientID, "the-real-secret")
	src := &ClientCredentials{AuthorityHost: fe.URL, TenantID: tenant, ClientID: clientID, ClientSecret: secret,
		Scope: DefaultScope, Client: fe.Client()}
	_, err := src.Token(context.Background())
	if err == nil || !strings.Contains(err.Error(), "invalid_client") || !strings.Contains(err.Error(), "AADSTS7000215") {
		t.Fatalf("want the OAuth error and AADSTS code, got %v", err)
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "Trace ID") {
		t.Fatalf("error must hold no secret and no trace lines: %v", err)
	}
}

func TestWorkloadIdentityFederatedToken(t *testing.T) {
	clearEnv(t)
	file := filepath.Join(t.TempDir(), "azure-identity-token")
	os.WriteFile(file, []byte("eyJhbGciOi.first-federated-jwt\n"), 0o600)
	fe := azuretest.NewEntra(t, tenant, clientID, "")
	fe.Assertion = func() string { b, _ := os.ReadFile(file); return strings.TrimSpace(string(b)) }
	t.Setenv("AZURE_TENANT_ID", tenant)
	t.Setenv("AZURE_CLIENT_ID", clientID)
	t.Setenv("AZURE_FEDERATED_TOKEN_FILE", file)
	t.Setenv("AZURE_AUTHORITY_HOST", fe.URL)
	c, err := FromEnvironment(fe.Client(), "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	c.SetClock(func() time.Time { return now })
	if _, err := c.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	f := fe.Forms()[0]
	if f.Get("client_assertion_type") != JWTBearer || f.Get("client_assertion") != "eyJhbGciOi.first-federated-jwt" || f.Has("client_secret") {
		t.Fatalf("form: %v", f)
	}
	// Kubernetes rotates the projected token; the next refresh must send the new one.
	os.WriteFile(file, []byte("eyJhbGciOi.rotated-federated-jwt"), 0o600)
	now = now.Add(56 * time.Minute)
	if _, err := c.Token(context.Background()); err != nil {
		t.Fatalf("refresh with the rotated token: %v", err)
	}
	forms := fe.Forms()
	if len(forms) != 2 {
		t.Fatalf("a token with 4 minutes left must be refreshed: %d token requests, want 2", len(forms))
	}
	if got := forms[1].Get("client_assertion"); got != "eyJhbGciOi.rotated-federated-jwt" {
		t.Fatalf("sent %q", got)
	}
}

func TestManagedIdentityEndpoint(t *testing.T) {
	clearEnv(t)
	fe := azuretest.NewEntra(t, tenant, clientID, "")
	t.Setenv("IDENTITY_ENDPOINT", fe.URL+"/msi/token")
	t.Setenv("IDENTITY_HEADER", fe.IdentityHeader)
	t.Setenv("AZURE_CLIENT_ID", clientID) // user-assigned identity
	c, err := FromEnvironment(fe.Client(), "")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := c.Token(context.Background())
	if err != nil || !fe.Valid(tok.Value) {
		t.Fatalf("%v %v", tok, err)
	}
	if d := time.Until(tok.Expires); d < 59*time.Minute || d > 61*time.Minute {
		t.Fatalf("expires_on should be parsed as Unix seconds, got %v", d)
	}
	wrong := &ManagedIdentity{Endpoint: fe.URL + "/msi/token", Header: "stale", ClientID: clientID,
		Resource: "https://cognitiveservices.azure.com", Client: fe.Client()}
	if _, err := wrong.Token(context.Background()); err == nil {
		t.Fatal("a wrong X-IDENTITY-HEADER must fail")
	}
}

func TestIncompleteEnvironmentFailsLoudly(t *testing.T) {
	for name, env := range map[string][][2]string{
		"nothing":                   nil,
		"secret without tenant":     {{"AZURE_CLIENT_SECRET", "s"}, {"AZURE_CLIENT_ID", clientID}},
		"token file without client": {{"AZURE_FEDERATED_TOKEN_FILE", "/x"}, {"AZURE_TENANT_ID", tenant}},
		"identity endpoint alone":   {{"IDENTITY_ENDPOINT", "http://localhost:42356/msi/token"}},
	} {
		t.Run(name, func(t *testing.T) {
			clearEnv(t)
			for _, kv := range env {
				t.Setenv(kv[0], kv[1])
			}
			if _, err := FromEnvironment(nil, ""); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

// fakeSource counts fetches and issues tokens that expire after ttl on the test's clock.
type fakeSource struct {
	now   *time.Time
	ttl   time.Duration
	calls atomic.Int32
	fail  atomic.Bool
	delay time.Duration
}

func (f *fakeSource) Token(context.Context) (Token, error) {
	n := f.calls.Add(1)
	time.Sleep(f.delay)
	if f.fail.Load() {
		return Token{}, errors.New("entra: token endpoint HTTP 503")
	}
	return Token{Value: fmt.Sprintf("tok-%d", n), Expires: f.now.Add(f.ttl)}, nil
}

// This is the test that fails if the cache ignores expiry, or refreshes only at expiry.
func TestCacheRefreshesBeforeExpiry(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	src := &fakeSource{now: &now, ttl: time.Hour}
	c := NewCache(src)
	c.Now = func() time.Time { return now }
	ctx := context.Background()

	t1, _ := c.Token(ctx)
	now = now.Add(54 * time.Minute) // 6 minutes left: still outside the 5-minute margin
	if t2, _ := c.Token(ctx); t2.Value != t1.Value || src.calls.Load() != 1 {
		t.Fatalf("a token with 6 minutes left should be reused (%d fetches)", src.calls.Load())
	}
	now = now.Add(2 * time.Minute) // 4 minutes left: inside the margin, still valid
	t3, _ := c.Token(ctx)
	if t3.Value == t1.Value || src.calls.Load() != 2 {
		t.Fatalf("a token about to expire must be refreshed before it does (%d fetches)", src.calls.Load())
	}
	if !t3.Expires.After(now.Add(time.Hour - time.Second)) {
		t.Fatal("the refreshed token should be new")
	}
}

func TestCacheSharesOneFetchAcrossConcurrentCallers(t *testing.T) {
	now := time.Now()
	src := &fakeSource{now: &now, ttl: time.Hour, delay: 20 * time.Millisecond}
	c := NewCache(src)
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.Token(context.Background()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := src.calls.Load(); n != 1 {
		t.Fatalf("20 concurrent callers made %d token requests, want 1", n)
	}
}

func TestCacheKeepsValidTokenWhenRefreshFails(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	src := &fakeSource{now: &now, ttl: time.Hour}
	c := NewCache(src)
	c.Now = func() time.Time { return now }
	first, _ := c.Token(context.Background())
	src.fail.Store(true)
	now = now.Add(57 * time.Minute) // refresh due, old token still valid for 3 minutes
	if got, err := c.Token(context.Background()); err != nil || got.Value != first.Value {
		t.Fatalf("Entra down but the token is still valid: keep using it (%v)", err)
	}
	now = now.Add(4 * time.Minute) // now expired
	if _, err := c.Token(context.Background()); err == nil {
		t.Fatal("an expired token must never be used")
	}
}
