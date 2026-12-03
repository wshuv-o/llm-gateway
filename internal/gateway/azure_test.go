package gateway

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wshuv-o/llm-gateway/internal/azure/azuretest"
)

// End-to-end tests: client → gateway → fake Azure OpenAI (and fake Entra ID), with a fake
// OpenAI-compatible provider behind it for failover.

const (
	azDeployment = "gpt-4o-prod"
	azAPIKey     = "azure-key-for-gateway-tests"
	azTenant     = "tenant-guid"
	azClient     = "client-guid"
)

func azureEnv(t *testing.T) {
	for _, k := range []string{"AZURE_TENANT_ID", "AZURE_CLIENT_ID", "AZURE_CLIENT_SECRET", "AZURE_FEDERATED_TOKEN_FILE",
		"AZURE_AUTHORITY_HOST", "IDENTITY_ENDPOINT", "IDENTITY_HEADER"} {
		t.Setenv(k, "")
	}
	t.Setenv("AZURE_OPENAI_API_KEY", azAPIKey)
}

// withAzure puts an azure provider first in route "a", ahead of the fakes from setup.
func withAzure(fa *azuretest.OpenAI, pc ProviderConfig) func(*Config) {
	return func(c *Config) {
		pc.Name, pc.Kind, pc.BaseURL, pc.TimeoutSeconds = "azure", "azure", fa.URL, 2
		c.Providers = append(c.Providers, pc)
		a := c.Routes["a"]
		a.Targets = append([]Target{{"azure", azDeployment}}, a.Targets...)
		c.Routes["a"] = a
	}
}

func azureSetup(t *testing.T, pc ProviderConfig, mutate func(*Config), others ...*fake) (*env, *azuretest.OpenAI) {
	azureEnv(t)
	fa := azuretest.NewOpenAI(t, map[string]string{azDeployment: "gpt-4o-2024-11-20"})
	fa.APIKey = azAPIKey
	if len(others) == 0 {
		others = []*fake{newFake(t, completion("from openai"))}
	}
	return setup(t, func(c *Config) {
		withAzure(fa, pc)(c)
		if mutate != nil {
			mutate(c)
		}
	}, others...), fa
}

var azKeyAuth = ProviderConfig{APIKeyEnv: "AZURE_OPENAI_API_KEY"}

func TestAzureServesChatThroughGateway(t *testing.T) {
	e, fa := azureSetup(t, azKeyAuth, nil)
	resp := e.post(t, alphaKey, hello)
	body := readAll(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "azure" || !strings.Contains(body, "Hello from Azure") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if r := fa.Requests()[0]; r.Path != "/openai/v1/chat/completions" || r.Deployment != azDeployment || r.Auth != "api-key" {
		t.Fatalf("%+v", r)
	}
	if !strings.Contains(e.metrics(), `gateway_tokens_total{key="alpha",provider="azure",kind="prompt"} 11`) {
		t.Fatal("Azure usage must reach the token metrics")
	}
}

// A 429 fails over to the next provider, and the provider's retry-after-ms keeps the breaker
// open for longer than the configured cooldown.
func TestAzure429RetryAfterMsFailsOverAndHoldsBreaker(t *testing.T) {
	oai := newFake(t, completion("from openai"))
	e, fa := azureSetup(t, azKeyAuth, func(c *Config) { c.Breaker = BreakerConfig{Failures: 1, CooldownSeconds: 5} }, oai)
	fa.FailAlways(&azuretest.Failure{Status: 429, Header: map[string]string{"retry-after-ms": "90000"},
		Body: `{"error":{"code":"429","message":"Requests to the ChatCompletions_Create Operation under Azure OpenAI API have exceeded token rate limit of your current tier."}}`})

	resp := e.post(t, alphaKey, hello)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "p1" {
		t.Fatalf("a throttled Azure should fail over: %d %q", resp.StatusCode, resp.Header.Get("X-Gateway-Provider"))
	}
	if !strings.Contains(e.metrics(), `gateway_breaker_state{provider="azure"} 1`) {
		t.Fatal("breaker should be open")
	}
	e.now = e.now.Add(30 * time.Second) // past our 5 s cooldown, inside Azure's 90 s
	e.post(t, alphaKey, hello)
	if fa.Calls.Load() != 1 {
		t.Fatalf("Azure called %d times; its retry-after-ms must hold the breaker open", fa.Calls.Load())
	}
	e.now = e.now.Add(61 * time.Second) // past 90 s: one probe
	fa.FailAlways(nil)
	resp = e.post(t, alphaKey, hello)
	if fa.Calls.Load() != 2 || resp.Header.Get("X-Gateway-Provider") != "azure" {
		t.Fatal("after retry-after-ms the probe should go to Azure and close the breaker")
	}
}

func TestAzure5xxFailsOver(t *testing.T) {
	oai := newFake(t, completion("from openai"))
	e, fa := azureSetup(t, azKeyAuth, nil, oai)
	fa.FailNext(azuretest.Failure{Status: 503, Body: `{"error":{"code":"ServiceUnavailable","message":"The service is temporarily unable to process your request."}}`})
	if r := e.post(t, alphaKey, hello); r.StatusCode != 200 || r.Header.Get("X-Gateway-Provider") != "p1" {
		t.Fatalf("%d", r.StatusCode)
	}
}

func TestAzureContentFilterGoesBackToClient(t *testing.T) {
	oai := newFake(t, completion("from openai"))
	e, fa := azureSetup(t, azKeyAuth, nil, oai)
	fa.FailNext(azuretest.Failure{Status: 400, Body: azuretest.ContentFilterBody})
	resp := e.post(t, alphaKey, hello)
	if resp.StatusCode != 400 || oai.calls.Load() != 0 {
		t.Fatalf("a filtered prompt must not be retried on another provider: %d, %d calls", resp.StatusCode, oai.calls.Load())
	}
	if code := errorCode(t, resp); code != "content_filter" {
		t.Fatalf("error code %q, want content_filter", code)
	}
	if !strings.Contains(e.metrics(), `gateway_breaker_state{provider="azure"} 0`) {
		t.Fatal("a filtered prompt is not a provider failure")
	}
}

func TestAzureStreamThroughGateway(t *testing.T) {
	e, _ := azureSetup(t, ProviderConfig{APIKeyEnv: "AZURE_OPENAI_API_KEY", APIVersion: "2024-10-21"}, nil)
	resp := e.post(t, alphaKey, streamReq)
	got := readSSE(t, resp)
	if got.text != "Hello from Azure" || got.events[len(got.events)-1] != "[DONE]" || !strings.Contains(got.events[0], "prompt_filter_results") {
		t.Fatalf("%+v", got)
	}
	if !strings.Contains(e.metrics(), `gateway_tokens_total{key="alpha",provider="azure",kind="completion"} 3`) {
		t.Fatal("stream tokens must be accounted")
	}
}

// Keyless: workload identity → Entra token (cached, refreshed before expiry) → bearer to an
// Azure OpenAI resource with key auth disabled. Nothing secret reaches the logs.
func TestAzureEntraWorkloadIdentityEndToEnd(t *testing.T) {
	azureEnv(t)
	t.Setenv("AZURE_OPENAI_API_KEY", "")
	file := filepath.Join(t.TempDir(), "azure-identity-token")
	os.WriteFile(file, []byte("eyJhbGciOi.federated-jwt"), 0o600)
	fe := azuretest.NewEntra(t, azTenant, azClient, "")
	fe.Assertion = func() string { return "eyJhbGciOi.federated-jwt" }
	fa := azuretest.NewOpenAI(t, map[string]string{azDeployment: "gpt-4o"})
	fa.Entra = fe // and no APIKey: local auth disabled
	t.Setenv("AZURE_TENANT_ID", azTenant)
	t.Setenv("AZURE_CLIENT_ID", azClient)
	t.Setenv("AZURE_FEDERATED_TOKEN_FILE", file)
	t.Setenv("AZURE_AUTHORITY_HOST", fe.URL)

	e := setup(t, withAzure(fa, ProviderConfig{Auth: "entra"}), newFake(t, completion("from openai")))
	var logs bytes.Buffer
	e.g.log = slog.New(slog.NewJSONHandler(&logs, nil))

	for range 2 {
		if r := e.post(t, alphaKey, hello); r.StatusCode != 200 || r.Header.Get("X-Gateway-Provider") != "azure" {
			t.Fatalf("%d %q", r.StatusCode, r.Header.Get("X-Gateway-Provider"))
		}
	}
	if fe.Calls.Load() != 1 {
		t.Fatalf("2 requests made %d token calls; the token must be cached", fe.Calls.Load())
	}
	e.now = e.now.Add(56 * time.Minute) // 4 minutes before the 1 h token expires
	if got := readSSE(t, e.post(t, alphaKey, streamReq)); got.text != "Hello from Azure" {
		t.Fatalf("%+v", got)
	}
	if fe.Calls.Load() != 2 {
		t.Fatal("a token within 5 minutes of expiry must be refreshed before use")
	}
	if fa.Rejected.Load() != 0 {
		t.Fatal("every request should carry a valid bearer token")
	}

	// Entra down and the token expired: Azure is skipped, the request fails over, and the log
	// line explains why without printing anything secret.
	e.now = e.now.Add(2 * time.Hour)
	fe.FailNext(10)
	if r := e.post(t, alphaKey, hello); r.StatusCode != 200 || r.Header.Get("X-Gateway-Provider") != "p1" {
		t.Fatalf("no token: fail over, got %d %q", r.StatusCode, r.Header.Get("X-Gateway-Provider"))
	}
	if !strings.Contains(logs.String(), "temporarily_unavailable") {
		t.Fatalf("the failover log should say why: %s", logs.String())
	}
	for _, secret := range []string{"federated-jwt", "fake-access-token"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("log contains %q", secret)
		}
	}
}

func TestAzureConfigValidation(t *testing.T) {
	azureEnv(t)
	base := `{"providers":[{"name":"az","kind":"azure","base_url":"https://res.openai.azure.com",%s}],
	        "routes":{"r":{"targets":[{"provider":"az","model":"gpt-4o-prod"}]}},
	        "keys":[{"id":"k","sha256":"` + sha("k") + `","routes":["r"]}]}`
	cfg := func(fields string) []byte { return []byte(strings.Replace(base, "%s", fields, 1)) }
	if _, err := ParseConfig(cfg(`"api_key_env":"AZURE_OPENAI_API_KEY","api_version":"2024-10-21"`)); err != nil {
		t.Fatal(err)
	}
	bad := map[string]string{
		"no key and no entra":      `"api_version":"v1"`,
		"bad api_version":          `"api_key_env":"AZURE_OPENAI_API_KEY","api_version":"latest"`,
		"bad auth":                 `"api_key_env":"AZURE_OPENAI_API_KEY","auth":"managed"`,
		"entra with a key":         `"auth":"entra","api_key_env":"AZURE_OPENAI_API_KEY"`,
		"entra without identity":   `"auth":"entra"`,
		"api_version on non-azure": `"api_key_env":"AZURE_OPENAI_API_KEY"}, {"name":"o","kind":"openai","base_url":"https://x/v1","api_version":"v1"`,
	}
	for name, fields := range bad {
		if _, err := ParseConfig(cfg(fields)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	// Managed identity (what deploy/azure sets up) satisfies auth: entra.
	t.Setenv("IDENTITY_ENDPOINT", "http://localhost:42356/msi/token")
	t.Setenv("IDENTITY_HEADER", "x")
	if _, err := ParseConfig(cfg(`"auth":"entra"`)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENAI_API_KEY", "x")
	raw, err := os.ReadFile("../../gateway.azure.example.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseConfig(bytes.ReplaceAll(raw, []byte("replace-with-output-of-llm-gateway-new-key-111111111111111111111"),
		[]byte(sha("example")))); err != nil {
		t.Fatalf("gateway.azure.example.json: %v", err)
	}
}
