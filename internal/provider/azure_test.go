package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wshuv-o/llm-gateway/internal/azure/azuretest"
	"github.com/wshuv-o/llm-gateway/internal/azure/entra"
)

const azureKey = "azure-api-key-0123456789abcdef"

func azureFake(t *testing.T) *azuretest.OpenAI {
	fa := azuretest.NewOpenAI(t, map[string]string{"gpt-4o-prod": "gpt-4o-2024-11-20", "team/a b": "gpt-4o-mini"})
	fa.APIKey = azureKey
	return fa
}

var chatHi = `{"model":"smart","messages":[{"role":"user","content":"hi"}]}`

func TestAzureURLBuilding(t *testing.T) {
	for _, c := range []struct{ endpoint, version, deployment, want string }{
		{"https://res.openai.azure.com", "", "gpt-4o-prod", "https://res.openai.azure.com/openai/v1/chat/completions"},
		{"https://res.openai.azure.com/openai/v1/", "v1", "x", "https://res.openai.azure.com/openai/v1/chat/completions"},
		{"https://res.openai.azure.com/", "2024-10-21", "gpt-4o-prod",
			"https://res.openai.azure.com/openai/deployments/gpt-4o-prod/chat/completions?api-version=2024-10-21"},
		{"https://res.openai.azure.com", "2025-04-01-preview", "team/a b",
			"https://res.openai.azure.com/openai/deployments/team%2Fa%20b/chat/completions?api-version=2025-04-01-preview"},
	} {
		if got := NewAzure("az", c.endpoint, c.version, "", nil, nil).URL(c.deployment); got != c.want {
			t.Errorf("%s %s %s:\n got %s\nwant %s", c.endpoint, c.version, c.deployment, got, c.want)
		}
	}
	for v, ok := range map[string]bool{"v1": true, "2024-10-21": true, "2025-04-01-preview": true, "latest": false, "2024-10": false, "": false} {
		if ValidAzureAPIVersion(v) != ok {
			t.Errorf("ValidAzureAPIVersion(%q) != %v", v, ok)
		}
	}
}

func TestAzureRoutesBothAPIShapesWithAPIKey(t *testing.T) {
	fa := azureFake(t)
	for _, version := range []string{"v1", "2024-10-21"} {
		p := NewAzure("az", fa.URL, version, azureKey, nil, fa.Client())
		resp, err := p.Complete(context.Background(), "gpt-4o-prod", parse(t, chatHi))
		if err != nil {
			t.Fatalf("%s: %v", version, err)
		}
		if !strings.Contains(string(resp.Body), "Hello from Azure") || resp.Usage.TotalTokens != 15 {
			t.Fatalf("%s: %s", version, resp.Body)
		}
		// Azure's own fields (content filter annotations) are passed through untouched.
		if !strings.Contains(string(resp.Body), "prompt_filter_results") {
			t.Fatal("annotations should pass through")
		}
	}
	reqs := fa.Requests()
	if reqs[0].Path != "/openai/v1/chat/completions" || reqs[0].APIVersion != "" || reqs[0].Deployment != "gpt-4o-prod" {
		t.Fatalf("v1 route: %+v", reqs[0])
	}
	if reqs[1].Path != "/openai/deployments/gpt-4o-prod/chat/completions" || reqs[1].APIVersion != "2024-10-21" {
		t.Fatalf("dated route: %+v", reqs[1])
	}
	for _, r := range reqs {
		if r.Auth != "api-key" || r.Body["model"] != "gpt-4o-prod" {
			t.Fatalf("auth %q model %v", r.Auth, r.Body["model"])
		}
	}
}

func TestAzureEntraBearerToken(t *testing.T) {
	fe := azuretest.NewEntra(t, "tenant-1", "client-1", "s3cret")
	fa := azureFake(t)
	fa.APIKey, fa.Entra = "", fe // local (key) auth disabled, as in deploy/azure
	tokens := entra.NewCache(&entra.ClientCredentials{AuthorityHost: fe.URL, TenantID: "tenant-1", ClientID: "client-1",
		ClientSecret: "s3cret", Scope: entra.DefaultScope, Client: fe.Client()})
	p := NewAzure("az", fa.URL, "", "", tokens, fa.Client())
	for range 3 {
		if _, err := p.Complete(context.Background(), "gpt-4o-prod", parse(t, chatHi)); err != nil {
			t.Fatal(err)
		}
	}
	if fe.Calls.Load() != 1 || fa.Requests()[2].Auth != "bearer" {
		t.Fatalf("3 requests should share 1 cached token: %d token calls", fe.Calls.Load())
	}
	// An api-key provider must not send a bearer header, and an entra one no api-key.
	if fa.Rejected.Load() != 0 {
		t.Fatal("no request should have been rejected")
	}
}

func TestAzureTokenFailureFailsOver(t *testing.T) {
	fe := azuretest.NewEntra(t, "tenant-1", "client-1", "s3cret")
	fe.FailNext(5)
	fa := azureFake(t)
	fa.Entra = fe
	tokens := entra.NewCache(&entra.ClientCredentials{AuthorityHost: fe.URL, TenantID: "tenant-1", ClientID: "client-1",
		ClientSecret: "s3cret", Scope: entra.DefaultScope, Client: fe.Client()})
	_, err := NewAzure("az", fa.URL, "", "", tokens, fa.Client()).Complete(context.Background(), "gpt-4o-prod", parse(t, chatHi))
	var pe *Error
	if !errors.As(err, &pe) || !pe.Failover() || fa.Calls.Load() != 0 {
		t.Fatalf("no token: try the next target, and never call Azure unauthenticated (%v)", err)
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Fatal("secret in error")
	}
}

func TestAzureErrorMapping(t *testing.T) {
	cases := []struct {
		name       string
		f          azuretest.Failure
		status     int
		failover   bool
		retryAfter time.Duration
		code       string
	}{
		{"429 retry-after-ms wins", azuretest.Failure{Status: 429, Header: map[string]string{"retry-after-ms": "1500", "Retry-After": "2"},
			Body: `{"error":{"code":"429","message":"Requests to the ChatCompletions_Create Operation have exceeded token rate limit."}}`},
			429, true, 1500 * time.Millisecond, ""},
		{"429 retry-after seconds", azuretest.Failure{Status: 429, Header: map[string]string{"Retry-After": "7"}, Body: `{"error":{"code":"429","message":"slow down"}}`},
			429, true, 7 * time.Second, ""},
		{"content filter", azuretest.Failure{Status: 400, Body: azuretest.ContentFilterBody}, 400, false, 0, "content_filter"},
		{"other 400", azuretest.Failure{Status: 400, Body: `{"error":{"code":"invalid_request_error","message":"messages is required"}}`}, 400, false, 0, ""},
		{"500", azuretest.Failure{Status: 500, Body: `{"error":{"code":"InternalServerError","message":"boom"}}`}, 500, true, 0, ""},
		{"503", azuretest.Failure{Status: 503, Body: `not json`}, 503, true, 0, ""},
		{"403 role missing", azuretest.Failure{Status: 403, Body: `{"error":{"code":"PermissionDenied","message":"The principal lacks the required data action"}}`}, 403, true, 0, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fa := azureFake(t)
			fa.FailNext(c.f)
			_, err := NewAzure("az", fa.URL, "", azureKey, nil, fa.Client()).Complete(context.Background(), "gpt-4o-prod", parse(t, chatHi))
			var pe *Error
			if !errors.As(err, &pe) {
				t.Fatalf("got %v", err)
			}
			if pe.Status != c.status || pe.Failover() != c.failover || pe.RetryAfter != c.retryAfter || pe.Code != c.code {
				t.Fatalf("status %d failover %v retryAfter %v code %q", pe.Status, pe.Failover(), pe.RetryAfter, pe.Code)
			}
		})
	}
}

func TestAzureContentFilterIsAClearErrorType(t *testing.T) {
	fa := azureFake(t)
	fa.FailNext(azuretest.Failure{Status: 400, Body: azuretest.ContentFilterBody})
	_, err := NewAzure("az", fa.URL, "", azureKey, nil, fa.Client()).Complete(context.Background(), "gpt-4o-prod", parse(t, chatHi))
	var cf *ContentFilterError
	if !errors.As(err, &cf) {
		t.Fatalf("want a ContentFilterError, got %T %v", err, err)
	}
	if strings.Join(cf.Categories, ",") != "jailbreak,violence" {
		t.Fatalf("filtered categories: %v", cf.Categories)
	}
	if !strings.Contains(err.Error(), "content filter: jailbreak, violence") {
		t.Fatal(err)
	}
}

func TestAzureErrorNeverEchoesTheKey(t *testing.T) {
	fa := azureFake(t)
	fa.FailNext(azuretest.Failure{Status: 401, Body: `{"error":{"code":"401","message":"key ` + azureKey + ` is invalid"}}`})
	_, err := NewAzure("az", fa.URL, "", azureKey, nil, fa.Client()).Complete(context.Background(), "gpt-4o-prod", parse(t, chatHi))
	if err == nil || strings.Contains(err.Error(), azureKey) {
		t.Fatalf("%v", err)
	}
}

func TestAzureStreamPassthrough(t *testing.T) {
	fa := azureFake(t)
	p := NewAzure("az", fa.URL, "2024-10-21", azureKey, nil, fa.Client())
	s, err := p.Stream(context.Background(), "gpt-4o-prod", parse(t, `{"model":"x","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var chunks []string
	var text string
	var usage int
	for {
		c, err := s.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if c.Usage != nil {
			usage = c.Usage.TotalTokens
		}
		if c.Data == nil {
			continue
		}
		chunks = append(chunks, string(c.Data))
		var d struct {
			Choices []struct {
				Delta struct{ Content string } `json:"delta"`
			} `json:"choices"`
		}
		json.Unmarshal(c.Data, &d)
		if len(d.Choices) > 0 {
			text += d.Choices[0].Delta.Content
		}
	}
	if text != "Hello from Azure" || usage != 12 {
		t.Fatalf("text %q usage %d", text, usage)
	}
	if !strings.Contains(chunks[0], "prompt_filter_results") || !strings.Contains(chunks[1], "Hello ") {
		t.Fatalf("the annotation event passes through first, directly followed by the first content: %v", chunks[:2])
	}
	for _, c := range chunks {
		if strings.Contains(c, `"usage":{`) {
			t.Fatal("the client didn't ask for usage; the gateway's usage chunk must not leak")
		}
	}
	if r := fa.Requests()[0]; r.Body["stream_options"] == nil {
		t.Fatal("usage must be requested for accounting")
	}
}

// If the stream dies after Azure's annotation event but before any model output, the client has
// seen nothing the model wrote, so the gateway may still fail over. That only works if the
// annotation event is not handed out on its own.
func TestAzureStreamAnnotationIsNotTheCommitPoint(t *testing.T) {
	srv := newRawSSE(t, `data: {"choices":[],"prompt_filter_results":[{"prompt_index":0}]}`+"\n\n")
	p := NewAzure("az", srv.URL, "", azureKey, nil, srv.Client())
	s, err := p.Stream(context.Background(), "d", parse(t, `{"model":"x","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("first Next must report the failure, not the annotation: %v", err)
	}
}

// newRawSSE serves body as an event stream and then drops the connection (no [DONE]).
func newRawSSE(t *testing.T, body string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}
