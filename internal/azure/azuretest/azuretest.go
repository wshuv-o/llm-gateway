// Package azuretest provides fakes of Microsoft Entra ID and Azure OpenAI for tests.
//
// They follow the documented wire formats (token endpoint, Container Apps identity endpoint,
// Azure OpenAI chat completions on both the /openai/v1 and the dated deployments route), but
// they are written from the docs, not recorded from the real services.
package azuretest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const JWTBearer = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"

// Entra is a fake Microsoft Entra token endpoint (/{tenant}/oauth2/v2.0/token) and a fake
// managed identity endpoint (/msi/token).
type Entra struct {
	*httptest.Server
	Tenant, ClientID, Secret string
	Assertion                func() string // the federated JWT it accepts; nil: none
	IdentityHeader           string
	ExpiresIn                atomic.Int64 // seconds; default 3600
	Now                      func() time.Time
	Calls                    atomic.Int32

	mu       sync.Mutex
	issued   map[string]bool
	n        int
	failNext int
	forms    []url.Values
	queries  []string
}

func NewEntra(t *testing.T, tenant, clientID, secret string) *Entra {
	e := &Entra{Tenant: tenant, ClientID: clientID, Secret: secret, IdentityHeader: "identity-header-guid",
		Now: time.Now, issued: map[string]bool{}}
	e.ExpiresIn.Store(3600)
	e.Server = httptest.NewServer(http.HandlerFunc(e.serve))
	t.Cleanup(e.Close)
	return e
}

// FailNext makes the next n token requests fail with HTTP 503.
func (e *Entra) FailNext(n int) { e.mu.Lock(); e.failNext = n; e.mu.Unlock() }

// Valid reports whether the fake issued this token.
func (e *Entra) Valid(token string) bool { e.mu.Lock(); defer e.mu.Unlock(); return e.issued[token] }

// Forms returns the token request bodies received, and RawQueries the URL queries.
func (e *Entra) Forms() []url.Values {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]url.Values(nil), e.forms...)
}
func (e *Entra) RawQueries() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.queries...)
}

func (e *Entra) issue() string {
	e.n++
	tok := fmt.Sprintf("eyJ0eXAi.fake-access-token-%d", e.n)
	e.issued[tok] = true
	return tok
}

func oauthError(w http.ResponseWriter, status int, code, desc string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"error": code,
		"error_description": desc + "\r\nTrace ID: 0000\r\nCorrelation ID: 1111\r\nTimestamp: 2026-11-19 10:00:00Z",
		"error_codes":       []int{7000215}})
}

func (e *Entra) serve(w http.ResponseWriter, r *http.Request) {
	e.Calls.Add(1)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.queries = append(e.queries, r.URL.RawQuery)
	if e.failNext > 0 {
		e.failNext--
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "AADSTS90033: A transient error has occurred.")
		return
	}
	if r.URL.Path == "/msi/token" {
		e.serveMSI(w, r)
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != "/"+e.Tenant+"/oauth2/v2.0/token" {
		oauthError(w, http.StatusNotFound, "invalid_request", "AADSTS90002: Tenant not found.")
		return
	}
	if r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
		oauthError(w, http.StatusBadRequest, "invalid_request", "AADSTS900144: wrong content type")
		return
	}
	body, _ := io.ReadAll(r.Body)
	form, _ := url.ParseQuery(string(body))
	e.forms = append(e.forms, form)
	switch {
	case form.Get("grant_type") != "client_credentials":
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "AADSTS70003")
		return
	case form.Get("client_id") != e.ClientID:
		oauthError(w, http.StatusBadRequest, "unauthorized_client", "AADSTS700016: Application not found.")
		return
	case form.Get("scope") != "https://cognitiveservices.azure.com/.default":
		oauthError(w, http.StatusBadRequest, "invalid_scope", "AADSTS70011: invalid scope")
		return
	}
	switch {
	case form.Has("client_secret"):
		if form.Get("client_secret") != e.Secret {
			oauthError(w, http.StatusUnauthorized, "invalid_client", "AADSTS7000215: Invalid client secret provided.")
			return
		}
	case form.Get("client_assertion_type") == JWTBearer:
		if e.Assertion == nil || form.Get("client_assertion") != e.Assertion() {
			oauthError(w, http.StatusUnauthorized, "invalid_client", "AADSTS700213: No matching federated identity record found.")
			return
		}
	default:
		oauthError(w, http.StatusBadRequest, "invalid_client", "AADSTS7000218: client_assertion or client_secret required")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"token_type": "Bearer", "expires_in": e.ExpiresIn.Load(),
		"ext_expires_in": e.ExpiresIn.Load(), "access_token": e.issue()})
}

// serveMSI follows the Container Apps identity endpoint: GET, X-IDENTITY-HEADER, expires_on as a
// string of Unix seconds.
func (e *Entra) serveMSI(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	switch {
	case r.Method != http.MethodGet || r.Header.Get("X-IDENTITY-HEADER") != e.IdentityHeader:
		w.WriteHeader(http.StatusUnauthorized)
		return
	case q.Get("api-version") != "2019-08-01" || q.Get("resource") != "https://cognitiveservices.azure.com":
		oauthError(w, http.StatusBadRequest, "invalid_request", "bad resource or api-version")
		return
	case q.Get("client_id") != e.ClientID:
		oauthError(w, http.StatusBadRequest, "invalid_request", "identity not found")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"token_type": "Bearer", "resource": q.Get("resource"),
		"expires_on":   strconv.FormatInt(e.Now().Add(time.Duration(e.ExpiresIn.Load())*time.Second).Unix(), 10),
		"access_token": e.issue(), "client_id": e.ClientID})
}

// OpenAI is a fake Azure OpenAI resource with one or more deployments.
type OpenAI struct {
	*httptest.Server
	APIKey      string            // accepted in the api-key header; empty: key auth disabled
	Entra       *Entra            // bearer tokens it issued are accepted; nil: Entra auth disabled
	Deployments map[string]string // deployment name → model it serves
	Calls       atomic.Int32
	Rejected    atomic.Int32 // 401s

	mu       sync.Mutex
	reqs     []Request
	failures []Failure
	always   *Failure
}

// Request is what the fake saw.
type Request struct {
	Path, APIVersion, Deployment, Auth string // Auth: "api-key" | "bearer"
	Body                               map[string]any
}

// Failure is an injected error response.
type Failure struct {
	Status int
	Header map[string]string
	Body   string
}

func NewOpenAI(t *testing.T, deployments map[string]string) *OpenAI {
	o := &OpenAI{Deployments: deployments}
	o.Server = httptest.NewServer(http.HandlerFunc(o.serve))
	t.Cleanup(o.Close)
	return o
}

func (o *OpenAI) FailNext(f Failure)    { o.mu.Lock(); o.failures = append(o.failures, f); o.mu.Unlock() }
func (o *OpenAI) FailAlways(f *Failure) { o.mu.Lock(); o.always = f; o.mu.Unlock() }
func (o *OpenAI) Requests() []Request {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]Request(nil), o.reqs...)
}

func azError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"error":{"code":%q,"message":%q}}`, code, msg)
}

func (o *OpenAI) serve(w http.ResponseWriter, r *http.Request) {
	o.Calls.Add(1)
	var req Request
	req.Path = r.URL.Path
	req.APIVersion = r.URL.Query().Get("api-version")
	json.NewDecoder(r.Body).Decode(&req.Body)

	// Routing: /openai/v1/chat/completions (deployment in the body's "model", no api-version) or
	// /openai/deployments/{deployment}/chat/completions?api-version=YYYY-MM-DD.
	switch {
	case r.URL.Path == "/openai/v1/chat/completions":
		req.Deployment, _ = req.Body["model"].(string)
	case strings.HasPrefix(r.URL.Path, "/openai/deployments/") && strings.HasSuffix(r.URL.Path, "/chat/completions"):
		if req.APIVersion == "" {
			azError(w, 404, "404", "Resource not found") // what Azure answers without api-version
			return
		}
		req.Deployment = strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/openai/deployments/"), "/chat/completions")
	default:
		azError(w, 404, "404", "Resource not found")
		return
	}

	switch key, bearer := r.Header.Get("api-key"), r.Header.Get("Authorization"); {
	case key != "" && o.APIKey != "" && key == o.APIKey:
		req.Auth = "api-key"
	case strings.HasPrefix(bearer, "Bearer ") && o.Entra != nil && o.Entra.Valid(strings.TrimPrefix(bearer, "Bearer ")):
		req.Auth = "bearer"
	default:
		o.Rejected.Add(1)
		azError(w, 401, "401", "Access denied due to invalid subscription key or wrong API endpoint.")
		return
	}

	o.mu.Lock()
	o.reqs = append(o.reqs, req)
	var fail *Failure
	if len(o.failures) > 0 {
		fail, o.failures = &o.failures[0], o.failures[1:]
	} else if o.always != nil {
		fail = o.always
	}
	o.mu.Unlock()
	if fail != nil {
		for k, v := range fail.Header {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(fail.Status)
		io.WriteString(w, fail.Body)
		return
	}
	model, ok := o.Deployments[req.Deployment]
	if !ok {
		azError(w, 404, "DeploymentNotFound", "The API deployment for this resource does not exist.")
		return
	}
	if stream, _ := req.Body["stream"].(bool); stream {
		o.stream(w, model, req.Body)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"id":"chatcmpl-az1","object":"chat.completion","created":1763546400,"model":%q,
		"prompt_filter_results":[{"prompt_index":0,"content_filter_results":{"hate":{"filtered":false,"severity":"safe"}}}],
		"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"Hello from Azure"},
		"content_filter_results":{"hate":{"filtered":false,"severity":"safe"}}}],
		"usage":{"prompt_tokens":11,"completion_tokens":4,"total_tokens":15}}`, model)
}

// stream sends what Azure sends: first a chunk with no choices and the prompt filter results,
// then content chunks, then (when asked) a usage chunk, then [DONE].
func (o *OpenAI) stream(w http.ResponseWriter, model string, body map[string]any) {
	w.Header().Set("Content-Type", "text/event-stream")
	f := w.(http.Flusher)
	send := func(s string) { io.WriteString(w, "data: "+s+"\n\n"); f.Flush() }
	send(`{"choices":[],"created":0,"id":"","model":"","object":"","prompt_filter_results":[{"prompt_index":0,"content_filter_results":{"hate":{"filtered":false,"severity":"safe"}}}]}`)
	for _, part := range []string{"Hello ", "from ", "Azure"} {
		send(fmt.Sprintf(`{"id":"chatcmpl-az2","object":"chat.completion.chunk","created":1763546400,"model":%q,"choices":[{"index":0,"delta":{"content":%q},"finish_reason":null,"content_filter_results":{}}],"usage":null}`, model, part))
	}
	send(fmt.Sprintf(`{"id":"chatcmpl-az2","object":"chat.completion.chunk","created":1763546400,"model":%q,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":null}`, model))
	if opts, _ := body["stream_options"].(map[string]any); opts["include_usage"] == true {
		send(fmt.Sprintf(`{"id":"chatcmpl-az2","object":"chat.completion.chunk","created":1763546400,"model":%q,"choices":[],"usage":{"prompt_tokens":9,"completion_tokens":3,"total_tokens":12}}`, model))
	}
	send("[DONE]")
}

// ContentFilterBody is the documented 400 for a prompt the content filter blocks.
// https://learn.microsoft.com/en-us/azure/ai-foundry/openai/concepts/content-filter
const ContentFilterBody = `{"error":{"message":"The response was filtered due to the prompt triggering Azure OpenAI's content management policy.",
"type":null,"param":"prompt","code":"content_filter","status":400,
"innererror":{"code":"ResponsibleAIPolicyViolation","content_filter_result":{
"hate":{"filtered":false,"severity":"safe"},"jailbreak":{"filtered":true,"detected":true},
"self_harm":{"filtered":false,"severity":"safe"},"sexual":{"filtered":false,"severity":"safe"},
"violence":{"filtered":true,"severity":"medium"}}}}}`
