package credentials

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wshuv-o/llm-gateway/internal/aws/bedrocktest"
	"github.com/wshuv-o/llm-gateway/internal/aws/sigv4"
)

// clearEnv unsets every variable FromEnvironment reads, so the developer's shell can't leak in.
func clearEnv(t *testing.T) {
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_REGION",
		"AWS_DEFAULT_REGION", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN", "AWS_ROLE_SESSION_NAME", "AWS_ENDPOINT_URL_STS"} {
		t.Setenv(k, "")
	}
}

func TestStaticKeysFromEnvironment(t *testing.T) {
	clearEnv(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "env-secret")
	t.Setenv("AWS_SESSION_TOKEN", "env-token")
	p, err := FromEnvironment(nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err := p.Retrieve(context.Background())
	if err != nil || c.AccessKeyID != "AKIDEXAMPLE" || c.SecretAccessKey != "env-secret" || c.SessionToken != "env-token" {
		t.Fatalf("%v %v", c, err)
	}
}

func TestIncompleteEnvironmentFailsLoudly(t *testing.T) {
	for name, env := range map[string][2]string{
		"no credentials at all":   {"", ""},
		"key id without secret":   {"AWS_ACCESS_KEY_ID", "AKID"},
		"role without token file": {"AWS_ROLE_ARN", "arn:aws:iam::123456789012:role/x"},
	} {
		t.Run(name, func(t *testing.T) {
			clearEnv(t)
			if env[0] != "" {
				t.Setenv(env[0], env[1])
			}
			if _, err := FromEnvironment(nil); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

const role = "arn:aws:iam::123456789012:role/llm-gateway"

// webIdentityEnv points the environment at a fake STS and a token file, as EKS IRSA does.
func webIdentityEnv(t *testing.T, token string) (*bedrocktest.STS, string) {
	clearEnv(t)
	file := filepath.Join(t.TempDir(), "token")
	os.WriteFile(file, []byte(token+"\n"), 0o600)
	sts := bedrocktest.NewSTS(t, role, func() string { b, _ := os.ReadFile(file); return strings.TrimSpace(string(b)) })
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", file)
	t.Setenv("AWS_ROLE_ARN", role)
	t.Setenv("AWS_ENDPOINT_URL_STS", sts.URL)
	return sts, file
}

func TestWebIdentityExchangesTokenWithSTS(t *testing.T) {
	sts, file := webIdentityEnv(t, "eyJhbGciOi.first-token")
	p, err := FromEnvironment(sts.Client())
	if err != nil {
		t.Fatal(err)
	}
	c, err := p.Retrieve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(c.AccessKeyID, "ASIA") || c.SessionToken == "" || time.Until(c.Expires) < 50*time.Minute {
		t.Fatalf("temporary credentials not parsed from the STS XML: %v", c)
	}

	// Kubernetes rotates the token file; each STS call must read the current token.
	os.WriteFile(file, []byte("eyJhbGciOi.rotated-token"), 0o600)
	w := p.(*Cache).src.(*WebIdentity)
	if _, err := w.Retrieve(context.Background()); err != nil {
		t.Fatalf("rotated token not re-read: %v", err)
	}
}

func TestSTSErrorsAreReportedWithoutTheToken(t *testing.T) {
	const token = "eyJhbGciOi.secret-jwt-value"
	sts, _ := webIdentityEnv(t, "a-different-token") // STS will reject ours
	w := &WebIdentity{RoleARN: role, TokenFile: writeToken(t, token), Endpoint: sts.URL, Client: sts.Client()}
	_, err := w.Retrieve(context.Background())
	if err == nil || !strings.Contains(err.Error(), "InvalidIdentityToken") {
		t.Fatalf("want STS's error code, got %v", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("the web identity token leaked into an error: %v", err)
	}
	w.RoleARN = "arn:aws:iam::123456789012:role/other"
	if _, err := w.Retrieve(context.Background()); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("wrong role: %v", err)
	}
}

func writeToken(t *testing.T, token string) string {
	f := filepath.Join(t.TempDir(), "token")
	os.WriteFile(f, []byte(token), 0o600)
	return f
}

// countingSource issues credentials valid for ttl, numbered so tests can tell them apart.
type countingSource struct {
	calls atomic.Int32
	now   func() time.Time
	ttl   time.Duration
	fail  atomic.Bool
}

func (s *countingSource) Retrieve(context.Context) (sigv4.Credentials, error) {
	n := s.calls.Add(1)
	if s.fail.Load() {
		return sigv4.Credentials{}, errors.New("sts unavailable")
	}
	time.Sleep(10 * time.Millisecond) // long enough for concurrent callers to pile up
	return sigv4.Credentials{AccessKeyID: fmt.Sprintf("ASIA%d", n), SecretAccessKey: "s", Expires: s.now().Add(s.ttl)}, nil
}

func TestCacheRefreshesBeforeExpiry(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	clock := func() time.Time { return now }
	src := &countingSource{now: clock, ttl: time.Hour}
	c := NewCache(src)
	c.Now = clock

	// 20 concurrent first requests share one fetch.
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() { defer wg.Done(); c.Retrieve(context.Background()) }()
	}
	wg.Wait()
	if n := src.calls.Load(); n != 1 {
		t.Fatalf("%d fetches for 20 concurrent callers, want 1", n)
	}

	now = now.Add(54 * time.Minute) // 6 minutes left: still outside the 5-minute window
	if got, _ := c.Retrieve(context.Background()); got.AccessKeyID != "ASIA1" {
		t.Fatalf("refreshed too early: %s", got.AccessKeyID)
	}
	now = now.Add(2 * time.Minute) // 4 minutes left: refresh now, before anything is signed with them
	if got, _ := c.Retrieve(context.Background()); got.AccessKeyID != "ASIA2" {
		t.Fatalf("not refreshed inside the window: %s", got.AccessKeyID)
	}

	// STS fails while the current keys are still valid: keep using them.
	now = now.Add(57 * time.Minute) // 3 minutes left on ASIA2
	src.fail.Store(true)
	if got, err := c.Retrieve(context.Background()); err != nil || got.AccessKeyID != "ASIA2" {
		t.Fatalf("should fall back to still-valid keys: %v %v", got.AccessKeyID, err)
	}
	// ...but never past their expiry.
	now = now.Add(5 * time.Minute)
	if _, err := c.Retrieve(context.Background()); err == nil {
		t.Fatal("expired credentials must not be returned")
	}
}

func TestStaticCredentialsAreFetchedOnce(t *testing.T) {
	src := &countingSource{now: func() time.Time { return time.Time{} }} // zero Expires: never expire
	c := NewCache(src)
	for range 5 {
		c.Retrieve(context.Background())
	}
	if src.calls.Load() != 1 {
		t.Fatal("long-lived keys should be read once")
	}
}

// Credentials obtained from STS, logged through every path the gateway uses, never show the
// secret key or session token.
func TestRetrievedCredentialsAreNotLogged(t *testing.T) {
	sts, _ := webIdentityEnv(t, "tok")
	p, _ := FromEnvironment(sts.Client())
	c, err := p.Retrieve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	log.Info("credentials refreshed", "creds", c, "provider", p)
	fmt.Fprintf(&buf, "%v %+v %#v", c, c, c)
	for _, s := range []string{c.SecretAccessKey, c.SessionToken} {
		if strings.Contains(buf.String(), s) {
			t.Fatalf("%q appears in: %s", s, buf.String())
		}
	}
}
