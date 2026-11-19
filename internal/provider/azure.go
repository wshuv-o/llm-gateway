package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/wshuv-o/llm-gateway/internal/api"
	"github.com/wshuv-o/llm-gateway/internal/azure/entra"
)

// Azure talks to Azure OpenAI (Azure OpenAI in Microsoft Foundry Models). The request and response
// bodies are OpenAI's, so requests are forwarded as sent, like the OpenAI adapter. What differs is
// the URL, the auth, and the errors.
//
// Two routes, chosen by APIVersion:
//
//   - "v1" (the default): POST {endpoint}/openai/v1/chat/completions with the deployment name in
//     the body's "model". No api-version parameter. Microsoft lists v1 as the latest GA data-plane
//     API (available since August 2025), and it is the route new features land on:
//     https://learn.microsoft.com/en-us/azure/ai-foundry/openai/api-version-lifecycle
//     https://learn.microsoft.com/en-us/azure/ai-foundry/openai/reference (API specs table)
//   - a dated version, e.g. "2024-10-21" (the last dated GA data-plane inference release):
//     POST {endpoint}/openai/deployments/{deployment}/chat/completions?api-version=2024-10-21.
//     For resources or tooling that still pin dated versions.
//
// The route target's model is the deployment name, not the underlying model name.
//
// Auth is the api-key header, or a Microsoft Entra ID bearer token (managed identity, workload
// identity or a client secret) when Tokens is set. With Entra, local (key) auth can be disabled
// on the resource, so no Azure OpenAI key exists to leak.
type Azure struct {
	name       string
	endpoint   string // https://{resource}.openai.azure.com
	apiVersion string // "v1" or YYYY-MM-DD[-preview]
	apiKey     string
	tokens     entra.Source // nil: api-key auth
	client     *http.Client
}

// AzureV1 selects the /openai/v1 route.
const AzureV1 = "v1"

var datedVersion = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}(-preview)?$`)

// ValidAzureAPIVersion reports whether v is "v1" or a dated api-version.
func ValidAzureAPIVersion(v string) bool { return v == AzureV1 || datedVersion.MatchString(v) }

func NewAzure(name, endpoint, apiVersion, apiKey string, tokens entra.Source, client *http.Client) *Azure {
	if apiVersion == "" {
		apiVersion = AzureV1
	}
	// Accept the endpoint with or without the /openai/v1 suffix the docs put in base_url examples.
	endpoint = strings.TrimRight(endpoint, "/")
	endpoint = strings.TrimSuffix(strings.TrimSuffix(endpoint, "/openai/v1"), "/openai")
	return &Azure{name, endpoint, apiVersion, apiKey, tokens, client}
}

func (p *Azure) Name() string                        { return p.name }
func (p *Azure) Supports(req *api.ChatRequest) error { return nil }

// URL is the chat completions URL for a deployment.
func (p *Azure) URL(deployment string) string {
	if p.apiVersion == AzureV1 {
		return p.endpoint + "/openai/v1/chat/completions"
	}
	return p.endpoint + "/openai/deployments/" + url.PathEscape(deployment) +
		"/chat/completions?api-version=" + url.QueryEscape(p.apiVersion)
}

func (p *Azure) header(ctx context.Context) (http.Header, string, error) {
	h := http.Header{}
	if p.tokens == nil {
		h.Set("api-key", p.apiKey)
		return h, p.apiKey, nil
	}
	tok, err := p.tokens.Token(ctx)
	if err != nil {
		// Status 0: a transport-level failure, so the router tries the next target.
		return nil, "", &Error{Provider: p.name, Err: err}
	}
	h.Set("Authorization", "Bearer "+tok.Value)
	return h, tok.Value, nil
}

func (p *Azure) send(ctx context.Context, deployment string, body []byte) (*http.Response, error) {
	h, secret, err := p.header(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.URL(deployment), bytes.NewReader(body))
	if err != nil {
		return nil, &Error{Provider: p.name, Err: err}
	}
	req.Header = h
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, &Error{Provider: p.name, Err: err}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, azureError(p.name, resp, secret)
	}
	return resp, nil
}

// ContentFilterError says Azure's content filter blocked the prompt. It is wrapped in an *Error
// with Status 400 and Code "content_filter", so the router returns it to the client instead of
// failing over: sending a request that one provider's safety system blocked to another provider
// to see if it gets through is a policy decision, not something a gateway should do silently.
type ContentFilterError struct {
	Categories []string // the categories that were filtered, e.g. ["jailbreak", "violence"]
}

func (e *ContentFilterError) Error() string {
	if len(e.Categories) == 0 {
		return "blocked by the Azure OpenAI content filter"
	}
	return "blocked by the Azure OpenAI content filter: " + strings.Join(e.Categories, ", ")
}

// azureError maps an Azure OpenAI error response onto the router's semantics (Error.Failover):
//
//   - 400 with code "content_filter" (or innererror ResponsibleAIPolicyViolation): ContentFilterError,
//     back to the client.
//   - 429: next target, and the provider's retry-after-ms / retry-after holds its breaker open.
//   - 401/403 (our key, token or role assignment), 404 (DeploymentNotFound), 5xx: next target.
//   - other 400s: back to the client.
func azureError(name string, resp *http.Response, secret string) *Error {
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var b struct {
		Error struct {
			Code       string `json:"code"`
			Message    string `json:"message"`
			InnerError struct {
				Code   string                     `json:"code"`
				Result map[string]json.RawMessage `json:"content_filter_result"`
			} `json:"innererror"`
		} `json:"error"`
	}
	json.Unmarshal(body, &b)
	msg := b.Error.Message
	if msg == "" {
		msg = string(bytes.TrimSpace(body[:min(len(body), 200)]))
	}
	if secret != "" {
		msg = strings.ReplaceAll(msg, secret, "<redacted>")
	}
	if len(msg) > 500 {
		msg = msg[:500] + "..."
	}
	e := &Error{Provider: name, Status: resp.StatusCode, Message: msg, RetryAfter: azureRetryAfter(resp.Header)}
	if b.Error.Code != "" && b.Error.Code != strconv.Itoa(resp.StatusCode) {
		e.Message = b.Error.Code + ": " + msg
	}
	if resp.StatusCode == http.StatusBadRequest &&
		(b.Error.Code == "content_filter" || b.Error.InnerError.Code == "ResponsibleAIPolicyViolation") {
		cf := &ContentFilterError{}
		for cat, raw := range b.Error.InnerError.Result {
			var r struct {
				Filtered bool `json:"filtered"`
			}
			if json.Unmarshal(raw, &r) == nil && r.Filtered {
				cf.Categories = append(cf.Categories, cat)
			}
		}
		sort.Strings(cf.Categories)
		e.Code, e.Err, e.Message = "content_filter", cf, cf.Error()
	}
	return e
}

// azureRetryAfter reads retry-after-ms (milliseconds, which Azure OpenAI sends on 429s) and
// falls back to the standard Retry-After (seconds).
func azureRetryAfter(h http.Header) time.Duration {
	if ms, err := strconv.ParseFloat(h.Get("retry-after-ms"), 64); err == nil && ms > 0 {
		return time.Duration(ms * float64(time.Millisecond))
	}
	if s, err := strconv.Atoi(h.Get("Retry-After")); err == nil && s > 0 {
		return time.Duration(s) * time.Second
	}
	return 0
}

func (p *Azure) Complete(ctx context.Context, model string, req *api.ChatRequest) (*Response, error) {
	body, err := req.Encode(model, false)
	if err != nil {
		return nil, &Error{Provider: p.name, Status: http.StatusBadRequest, Message: err.Error()}
	}
	resp, err := p.send(ctx, model, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return readCompletion(p.name, resp.Body)
}

func (p *Azure) Stream(ctx context.Context, model string, req *api.ChatRequest) (Stream, error) {
	body, err := req.Encode(model, true)
	if err != nil {
		return nil, &Error{Provider: p.name, Status: http.StatusBadRequest, Message: err.Error()}
	}
	resp, err := p.send(ctx, model, body)
	if err != nil {
		return nil, err
	}
	wantUsage := req.StreamOptions != nil && req.StreamOptions.IncludeUsage
	return &azureStream{inner: &openaiStream{p.name, resp.Body, newSSEReader(resp.Body), wantUsage}}, nil
}

// azureStream passes Azure's SSE stream through unchanged, with one reordering. Azure's first
// event carries only prompt_filter_results (no choices). Sent on its own, it would be the
// gateway's commit point: after it, a failure can no longer fail over, although the model hasn't
// produced anything yet. So it is held back and sent together with the first real chunk.
type azureStream struct {
	inner *openaiStream
	held  [][]byte // annotation events not yet sent
	queue []Chunk  // ready to return
}

func (s *azureStream) Next() (Chunk, error) {
	for len(s.queue) == 0 {
		c, err := s.inner.Next()
		if err != nil {
			return c, err // a failure before real output still fails over: nothing was sent
		}
		if annotationOnly(c.Data) {
			s.held = append(s.held, c.Data)
			continue
		}
		for _, h := range s.held {
			s.queue = append(s.queue, Chunk{Data: h})
		}
		s.held = nil
		s.queue = append(s.queue, c)
	}
	c := s.queue[0]
	s.queue = s.queue[1:]
	return c, nil
}

func (s *azureStream) Close() error { return s.inner.Close() }

// annotationOnly reports whether a chunk is Azure's prompt annotation event.
func annotationOnly(data []byte) bool {
	if data == nil {
		return false
	}
	var c struct {
		Choices []json.RawMessage `json:"choices"`
		Usage   json.RawMessage   `json:"usage"`
		Filter  json.RawMessage   `json:"prompt_filter_results"`
	}
	return json.Unmarshal(data, &c) == nil && len(c.Choices) == 0 && len(c.Filter) > 0 &&
		(len(c.Usage) == 0 || string(c.Usage) == "null")
}
