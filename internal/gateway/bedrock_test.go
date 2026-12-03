package gateway

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wshuv-o/llm-gateway/internal/aws/bedrocktest"
	"github.com/wshuv-o/llm-gateway/internal/aws/sigv4"
)

// End-to-end tests: client → gateway → fake Bedrock (which verifies every SigV4 signature) and,
// for failover, → a fake OpenAI-compatible provider.

const bedrockModel = "anthropic.claude-3-5-sonnet-20240620-v1:0"

var staticAWS = sigv4.Credentials{AccessKeyID: "AKIAGATEWAYTEST", SecretAccessKey: "gateway-test-secret-key"}

func awsEnv(t *testing.T) {
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_REGION", "AWS_DEFAULT_REGION",
		"AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN", "AWS_ROLE_SESSION_NAME", "AWS_ENDPOINT_URL_STS"} {
		t.Setenv(k, "")
	}
	t.Setenv("AWS_REGION", "us-east-1")
}

// withBedrock puts a bedrock provider first in route "a", ahead of the fakes from setup.
func withBedrock(fb *bedrocktest.Bedrock) func(*Config) {
	return func(c *Config) {
		c.Providers = append(c.Providers, ProviderConfig{Name: "bedrock", Kind: "bedrock", BaseURL: fb.URL, TimeoutSeconds: 2})
		a := c.Routes["a"]
		a.Targets = append([]Target{{"bedrock", bedrockModel}}, a.Targets...)
		c.Routes["a"] = a
	}
}

func staticSetup(t *testing.T, others ...*fake) (*env, *bedrocktest.Bedrock) {
	awsEnv(t)
	t.Setenv("AWS_ACCESS_KEY_ID", staticAWS.AccessKeyID)
	t.Setenv("AWS_SECRET_ACCESS_KEY", staticAWS.SecretAccessKey)
	fb := bedrocktest.NewBedrock(t, "us-east-1", staticAWS)
	if len(others) == 0 {
		others = []*fake{newFake(t, completion("from openai"))}
	}
	return setup(t, withBedrock(fb), others...), fb
}

func TestBedrockServesChatThroughGateway(t *testing.T) {
	e, fb := staticSetup(t)
	resp := e.post(t, alphaKey, hello)
	body := readAll(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "bedrock" || !strings.Contains(body, "Hello from Bedrock") {
		t.Fatalf("%d %s %s", resp.StatusCode, resp.Header.Get("X-Gateway-Provider"), body)
	}
	if fb.Rejected.Load() != 0 || len(fb.Requests()) != 1 {
		t.Fatal("expected one correctly signed request")
	}
	// Converse usage lands in the gateway's token metrics.
	m := e.metrics()
	for _, want := range []string{
		`gateway_tokens_total{key="alpha",provider="bedrock",kind="prompt"} 12`,
		`gateway_tokens_total{key="alpha",provider="bedrock",kind="completion"} 5`,
		`gateway_upstream_attempts_total{provider="bedrock",outcome="ok"} 1`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("metrics missing %s", want)
		}
	}
}

func TestBedrockThrottlingFailsOverToNextProvider(t *testing.T) {
	oai := newFake(t, completion("from openai"))
	e, fb := staticSetup(t, oai)
	fb.FailNext(bedrocktest.Failure{Status: 429, Type: "ThrottlingException", Message: "Too many requests, please wait before trying again."})
	resp := e.post(t, alphaKey, hello)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "p1" || oai.calls.Load() != 1 {
		t.Fatalf("status %d provider %q", resp.StatusCode, resp.Header.Get("X-Gateway-Provider"))
	}
	if !strings.Contains(e.metrics(), `gateway_upstream_attempts_total{provider="bedrock",outcome="error"} 1`) {
		t.Fatal("the throttled attempt should be recorded as an error")
	}
}

func TestBedrock5xxOpensBreaker(t *testing.T) {
	oai := newFake(t, completion("from openai"))
	e, fb := staticSetup(t, oai)
	fb.FailAlways(&bedrocktest.Failure{Status: 500, Type: "InternalServerException", Message: "boom"})
	for range 3 { // breaker.failures defaults to 3
		if r := e.post(t, alphaKey, hello); r.StatusCode != 200 {
			t.Fatalf("each request should fail over, got %d", r.StatusCode)
		}
	}
	before := fb.Calls.Load()
	e.post(t, alphaKey, hello)
	if fb.Calls.Load() != before {
		t.Fatal("with the breaker open, Bedrock must not be called")
	}
	if !strings.Contains(e.metrics(), `gateway_breaker_state{provider="bedrock"} 1`) {
		t.Fatal("breaker should report open")
	}
}

func TestBedrockValidationErrorGoesBackToClient(t *testing.T) {
	oai := newFake(t, completion("from openai"))
	e, fb := staticSetup(t, oai)
	fb.FailNext(bedrocktest.Failure{Status: 400, Type: "ValidationException", Message: "messages: roles must alternate"})
	resp := e.post(t, alphaKey, hello)
	if resp.StatusCode != 400 || oai.calls.Load() != 0 || !strings.Contains(readAll(t, resp), "ValidationException") {
		t.Fatalf("a malformed request fails everywhere: got %d, %d calls to the next provider", resp.StatusCode, oai.calls.Load())
	}
}

func TestBedrockStreamThrottledBeforeFirstChunkFailsOver(t *testing.T) {
	oai := newFake(t, sseStream("from ", "openai"))
	e, fb := staticSetup(t, oai)
	fb.StreamException("throttlingException", 0) // HTTP 200, then an exception as the first event
	resp := e.post(t, alphaKey, streamReq)
	got := readSSE(t, resp)
	if resp.Header.Get("X-Gateway-Provider") != "p1" || got.text != "from openai" {
		t.Fatalf("provider %q text %q", resp.Header.Get("X-Gateway-Provider"), got.text)
	}
}

func TestBedrockMidStreamFailureEndsStream(t *testing.T) {
	oai := newFake(t, sseStream("x"))
	e, fb := staticSetup(t, oai)
	fb.StreamException("modelStreamErrorException", 2) // after messageStart and one delta
	got := readSSE(t, e.post(t, alphaKey, streamReq))
	last := got.events[len(got.events)-1]
	if !strings.Contains(last, "upstream_stream_error") || oai.calls.Load() != 0 {
		t.Fatalf("after the first chunk there is no failover: %v", got.events)
	}
}

// Keyless: the gateway has only a web identity token file and a role ARN, as on EKS with IRSA.
// It exchanges the token at (fake) STS for temporary keys and signs Bedrock calls with them,
// session token included; the fake Bedrock only accepts keys that STS issued.
func TestBedrockKeylessWithWebIdentityStreams(t *testing.T) {
	awsEnv(t)
	const jwt = "eyJhbGciOiJSUzI1NiJ9.keyless-test-token.sig"
	tokenFile := filepath.Join(t.TempDir(), "token")
	os.WriteFile(tokenFile, []byte(jwt), 0o600)
	fb := bedrocktest.NewBedrock(t, "us-east-1")
	sts := bedrocktest.NewSTS(t, "arn:aws:iam::123456789012:role/gw", func() string { return jwt })
	var mu sync.Mutex
	var issued []sigv4.Credentials
	sts.OnIssue = func(c sigv4.Credentials) {
		mu.Lock()
		issued = append(issued, c)
		mu.Unlock()
		fb.Accept(c)
	}
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", tokenFile)
	t.Setenv("AWS_ROLE_ARN", "arn:aws:iam::123456789012:role/gw")
	t.Setenv("AWS_ENDPOINT_URL_STS", sts.URL)

	e := setup(t, withBedrock(fb), newFake(t, completion("unused")))
	var logs lockedBuffer
	e.g.log = slog.New(slog.NewJSONHandler(&logs, nil))

	for range 2 {
		resp := e.post(t, alphaKey, `{"model":"a","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`)
		got := readSSE(t, resp)
		if resp.Header.Get("X-Gateway-Provider") != "bedrock" || got.text != "Hello from Bedrock" || got.events[len(got.events)-1] != "[DONE]" {
			t.Fatalf("provider %q events %v", resp.Header.Get("X-Gateway-Provider"), got.events)
		}
		if !strings.Contains(got.events[len(got.events)-2], `"total_tokens":17`) {
			t.Fatalf("usage chunk: %v", got.events)
		}
	}
	if sts.Calls.Load() != 1 || fb.Rejected.Load() != 0 {
		t.Fatalf("STS calls %d (credentials should be cached), rejected %d", sts.Calls.Load(), fb.Rejected.Load())
	}
	if !strings.Contains(e.metrics(), `gateway_tokens_total{key="alpha",provider="bedrock",kind="prompt"} 24`) {
		t.Fatal("streamed usage should be counted for both requests")
	}
	// The audit line is written just after the response finishes; give the handler a moment.
	for i := 0; i < 100 && strings.Count(logs.String(), `"msg":"request"`) < 2; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	first := issued[0]
	mu.Unlock()
	assertNoSecrets(t, logs.String(), jwt, first.SecretAccessKey, first.SessionToken)
}

// Secrets never reach the gateway's logs, including when AWS rejects the signature and echoes
// the canonical request (which contains the session token) in its error message.
func TestGatewayNeverLogsAWSSecrets(t *testing.T) {
	awsEnv(t)
	creds := sigv4.Credentials{AccessKeyID: "ASIALOGTEST", SecretAccessKey: "log-test-secret-key", SessionToken: "log-test-session-token"}
	t.Setenv("AWS_ACCESS_KEY_ID", creds.AccessKeyID)
	t.Setenv("AWS_SECRET_ACCESS_KEY", creds.SecretAccessKey)
	t.Setenv("AWS_SESSION_TOKEN", creds.SessionToken)
	accepted := creds
	accepted.SecretAccessKey = "what-aws-actually-has" // so every signature we send is rejected
	fb := bedrocktest.NewBedrock(t, "us-east-1", accepted)
	e := setup(t, withBedrock(fb), newFake(t, completion("from openai")))
	var logs lockedBuffer
	e.g.log = slog.New(slog.NewJSONHandler(&logs, nil))

	resp := e.post(t, alphaKey, hello)
	if resp.StatusCode != 200 || fb.Rejected.Load() != 1 {
		t.Fatalf("expected a rejected signature and failover, got %d (rejected %d)", resp.StatusCode, fb.Rejected.Load())
	}
	if !strings.Contains(logs.String(), "InvalidSignatureException") {
		t.Fatalf("the failure should be logged (without secrets): %s", logs.String())
	}
	assertNoSecrets(t, logs.String(), creds.SecretAccessKey, creds.SessionToken)
}

func assertNoSecrets(t *testing.T, logs string, secrets ...string) {
	t.Helper()
	if logs == "" {
		t.Fatal("no logs captured")
	}
	for _, s := range secrets {
		if s != "" && strings.Contains(logs, s) {
			t.Fatalf("secret %q found in logs:\n%s", s, logs)
		}
	}
}

func TestBedrockConfigValidation(t *testing.T) {
	cfg := func(provider string) []byte {
		return []byte(`{"providers":[` + provider + `],"routes":{"r":{"targets":[{"provider":"b","model":"m"}]}},
			"keys":[{"id":"k","sha256":"` + sha("k") + `","routes":["r"]}]}`)
	}
	awsEnv(t)
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKID")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "s")
	if _, err := ParseConfig(cfg(`{"name":"b","kind":"bedrock","region":"eu-west-1"}`)); err != nil {
		t.Fatalf("base_url is optional for bedrock: %v", err)
	}
	if _, err := ParseConfig(cfg(`{"name":"b","kind":"bedrock"}`)); err == nil || !strings.Contains(err.Error(), "region") {
		t.Fatalf("no region anywhere: %v", err)
	}
	t.Setenv("AWS_REGION", "us-east-1")
	if _, err := ParseConfig(cfg(`{"name":"b","kind":"bedrock"}`)); err != nil {
		t.Fatalf("region from AWS_REGION: %v", err)
	}
	// The shipped example must stay valid (apart from the placeholder key hash).
	raw, err := os.ReadFile("../../gateway.bedrock.example.json")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTHROPIC_API_KEY", "x")
	raw = []byte(strings.Replace(string(raw), "replace-with-output-of-llm-gateway-new-key-111111111111111111111", sha("k"), 1))
	if _, err := ParseConfig(raw); err != nil {
		t.Fatalf("gateway.bedrock.example.json: %v", err)
	}

	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	if _, err := ParseConfig(cfg(`{"name":"b","kind":"bedrock"}`)); err == nil {
		t.Fatal("missing AWS credentials must fail at startup")
	}
}

// lockedBuffer collects log output written by the gateway's handler goroutines while the test
// goroutine reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
