package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/wshuv-o/llm-gateway/internal/api"
	"github.com/wshuv-o/llm-gateway/internal/aws/credentials"
	"github.com/wshuv-o/llm-gateway/internal/aws/eventstream"
	"github.com/wshuv-o/llm-gateway/internal/aws/sigv4"
)

// Bedrock translates OpenAI-format chat requests to the Amazon Bedrock Runtime Converse API
// (POST /model/{modelId}/converse and /converse-stream) and back, including tool calls and
// streams. Requests are signed with SigV4; credentials come from a credentials.Provider, so the
// gateway can run keyless on EKS (IRSA) or in GitHub Actions (OIDC).
//
// Converse is one request shape for every model family on Bedrock (Anthropic, Meta, Mistral,
// Amazon Nova...), which is why it is used rather than the per-model InvokeModel bodies.
type Bedrock struct {
	name             string
	baseURL          string // https://bedrock-runtime.{region}.amazonaws.com unless overridden
	region           string
	creds            credentials.Provider
	defaultMaxTokens int // 0: let the model decide
	client           *http.Client
}

func NewBedrock(name, baseURL, region string, creds credentials.Provider, defaultMaxTokens int, client *http.Client) *Bedrock {
	if baseURL == "" {
		baseURL = "https://bedrock-runtime." + region + ".amazonaws.com"
	}
	return &Bedrock{name, strings.TrimRight(baseURL, "/"), region, creds, defaultMaxTokens, client}
}

func (p *Bedrock) Name() string { return p.name }

// Supports refuses what Converse can't express faithfully, so the router tries another target
// instead of this adapter guessing.
func (p *Bedrock) Supports(req *api.ChatRequest) error {
	if req.N != nil && *req.N > 1 {
		return errors.New("n > 1 is not supported by this provider")
	}
	if rf, ok := req.Raw["response_format"]; ok && string(rf) != "null" {
		var f struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(rf, &f) != nil || f.Type != "text" {
			return errors.New("response_format is not translated for this provider")
		}
	}
	if string(req.Raw["tool_choice"]) == `"none"` {
		return errors.New(`tool_choice "none" has no Converse equivalent`)
	}
	for _, m := range req.Messages {
		switch m.Role {
		case "system", "user", "assistant", "tool":
		default:
			return fmt.Errorf("message role %q is not supported by this provider", m.Role)
		}
		if _, ok := api.Text(m.Content); !ok {
			return errors.New("non-text content is not translated for this provider")
		}
	}
	return nil
}

// Converse wire format. Field names follow the Bedrock Runtime API reference.

type cvRequest struct {
	Messages        []cvMessage   `json:"messages"`
	System          []cvText      `json:"system,omitempty"`
	InferenceConfig *cvInference  `json:"inferenceConfig,omitempty"`
	ToolConfig      *cvToolConfig `json:"toolConfig,omitempty"`
}

type cvMessage struct {
	Role    string      `json:"role"` // user | assistant
	Content []cvContent `json:"content"`
}

// cvContent is a content block: exactly one field is set.
type cvContent struct {
	Text       string        `json:"text,omitempty"`
	ToolUse    *cvToolUse    `json:"toolUse,omitempty"`
	ToolResult *cvToolResult `json:"toolResult,omitempty"`
}

type cvText struct {
	Text string `json:"text"`
}

type cvToolUse struct {
	ToolUseID string          `json:"toolUseId"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"` // a JSON object, not a string as in OpenAI
}

type cvToolResult struct {
	ToolUseID string   `json:"toolUseId"`
	Content   []cvText `json:"content"`
}

type cvInference struct {
	MaxTokens     int      `json:"maxTokens,omitempty"`
	Temperature   *float64 `json:"temperature,omitempty"`
	TopP          *float64 `json:"topP,omitempty"`
	StopSequences []string `json:"stopSequences,omitempty"`
}

type cvToolConfig struct {
	Tools      []cvTool       `json:"tools"`
	ToolChoice map[string]any `json:"toolChoice,omitempty"` // {"auto":{}} | {"any":{}} | {"tool":{"name":...}}
}

type cvTool struct {
	ToolSpec struct {
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
		InputSchema struct {
			JSON json.RawMessage `json:"json"`
		} `json:"inputSchema"`
	} `json:"toolSpec"`
}

type cvUsage struct {
	InputTokens  int `json:"inputTokens"`
	OutputTokens int `json:"outputTokens"`
}

func (u cvUsage) api() api.Usage {
	return api.Usage{PromptTokens: u.InputTokens, CompletionTokens: u.OutputTokens, TotalTokens: u.InputTokens + u.OutputTokens}
}

// translate builds the Converse request body from an OpenAI chat request.
func (p *Bedrock) translate(req *api.ChatRequest) ([]byte, error) {
	var out cvRequest
	add := func(role string, block cvContent) {
		// Converse wants user and assistant turns to alternate, and the results of parallel tool
		// calls in one user turn, so consecutive blocks for the same role are merged.
		if n := len(out.Messages); n > 0 && out.Messages[n-1].Role == role {
			out.Messages[n-1].Content = append(out.Messages[n-1].Content, block)
			return
		}
		out.Messages = append(out.Messages, cvMessage{role, []cvContent{block}})
	}
	for i, m := range req.Messages {
		text, _ := api.Text(m.Content) // Supports has already refused non-text content
		switch m.Role {
		case "system":
			out.System = append(out.System, cvText{text})
		case "user":
			add("user", cvContent{Text: text})
		case "tool": // OpenAI: a separate message per result. Converse: a toolResult block in a user turn.
			if m.ToolCallID == "" {
				return nil, fmt.Errorf("messages[%d]: tool message without tool_call_id", i)
			}
			add("user", cvContent{ToolResult: &cvToolResult{m.ToolCallID, []cvText{{text}}}})
		case "assistant":
			var calls []api.ToolCall
			if len(m.ToolCalls) > 0 && string(m.ToolCalls) != "null" {
				if err := json.Unmarshal(m.ToolCalls, &calls); err != nil {
					return nil, fmt.Errorf("messages[%d]: tool_calls: %v", i, err)
				}
			}
			if text == "" && len(calls) == 0 {
				return nil, fmt.Errorf("messages[%d]: assistant message has no content", i)
			}
			if text != "" {
				add("assistant", cvContent{Text: text})
			}
			for _, c := range calls {
				// OpenAI sends arguments as a JSON string; Converse wants the object itself.
				args := strings.TrimSpace(c.Function.Arguments)
				if args == "" {
					args = "{}"
				}
				if !json.Valid([]byte(args)) || args[0] != '{' {
					return nil, fmt.Errorf("messages[%d]: tool call %s: arguments must be a JSON object", i, c.ID)
				}
				add("assistant", cvContent{ToolUse: &cvToolUse{c.ID, c.Function.Name, json.RawMessage(args)}})
			}
		}
	}

	inf := cvInference{MaxTokens: req.MaxOutput(), TopP: req.TopP}
	if inf.MaxTokens <= 0 {
		inf.MaxTokens = p.defaultMaxTokens
	}
	if t := req.Temperature; t != nil {
		v := min(*t, 1) // OpenAI allows 0-2; the models on Bedrock accept 0-1
		inf.Temperature = &v
	}
	if len(req.Stop) > 0 && string(req.Stop) != "null" {
		var one string
		if json.Unmarshal(req.Stop, &one) == nil {
			inf.StopSequences = []string{one}
		} else if err := json.Unmarshal(req.Stop, &inf.StopSequences); err != nil {
			return nil, errors.New("stop must be a string or an array of strings")
		}
	}
	if inf.MaxTokens > 0 || inf.Temperature != nil || inf.TopP != nil || len(inf.StopSequences) > 0 {
		out.InferenceConfig = &inf
	}

	tc, err := translateTools(req)
	if err != nil {
		return nil, err
	}
	out.ToolConfig = tc
	return json.Marshal(out)
}

// translateTools maps OpenAI tools and tool_choice to a Converse toolConfig.
func translateTools(req *api.ChatRequest) (*cvToolConfig, error) {
	if len(req.Tools) == 0 || string(req.Tools) == "null" {
		return nil, nil
	}
	var tools []struct {
		Type     string `json:"type"`
		Function struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"function"`
	}
	if err := json.Unmarshal(req.Tools, &tools); err != nil {
		return nil, fmt.Errorf("tools: %v", err)
	}
	cfg := &cvToolConfig{}
	for _, t := range tools {
		if t.Type != "function" || t.Function.Name == "" {
			return nil, errors.New(`tools: only {"type":"function"} tools with a name are supported`)
		}
		var ct cvTool
		ct.ToolSpec.Name, ct.ToolSpec.Description = t.Function.Name, t.Function.Description
		ct.ToolSpec.InputSchema.JSON = t.Function.Parameters
		if len(t.Function.Parameters) == 0 || string(t.Function.Parameters) == "null" {
			ct.ToolSpec.InputSchema.JSON = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		cfg.Tools = append(cfg.Tools, ct)
	}

	choice := req.Raw["tool_choice"]
	var s string
	var named struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	switch {
	case len(choice) == 0 || string(choice) == "null":
	case json.Unmarshal(choice, &s) == nil && s == "auto":
		cfg.ToolChoice = map[string]any{"auto": map[string]any{}}
	case json.Unmarshal(choice, &s) == nil && s == "required":
		cfg.ToolChoice = map[string]any{"any": map[string]any{}}
	case json.Unmarshal(choice, &named) == nil && named.Function.Name != "":
		cfg.ToolChoice = map[string]any{"tool": map[string]string{"name": named.Function.Name}}
	default:
		return nil, fmt.Errorf("tool_choice %s is not supported", choice)
	}
	return cfg, nil
}

var bedrockFinishReasons = map[string]string{
	"end_turn": "stop", "stop_sequence": "stop", "max_tokens": "length", "tool_use": "tool_calls",
	"guardrail_intervened": "content_filter", "content_filtered": "content_filter",
}

func bedrockFinishReason(stop string) string {
	if r, ok := bedrockFinishReasons[stop]; ok {
		return r
	}
	return "stop"
}

// send signs and posts a Converse call. op is "converse" or "converse-stream".
func (p *Bedrock) send(ctx context.Context, modelID, op string, body []byte) (*http.Response, sigv4.Credentials, error) {
	creds, err := p.creds.Retrieve(ctx)
	if err != nil {
		// Status 0: our credentials problem, not the request's, so another target may succeed.
		return nil, creds, &Error{Provider: p.name, Err: fmt.Errorf("aws credentials: %w", err)}
	}
	// The model ID is one path segment; ":" and "/" (in inference-profile ARNs) must be escaped.
	url := p.baseURL + "/model/" + sigv4.EscapePathSegment(modelID) + "/" + op
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, creds, &Error{Provider: p.name, Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	if op == "converse-stream" {
		req.Header.Set("Accept", "application/vnd.amazon.eventstream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	sigv4.Sign(req, body, creds, p.region, "bedrock", time.Now())
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, creds, &Error{Provider: p.name, Err: err}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, creds, bedrockError(p.name, resp, creds)
	}
	return resp, creds, nil
}

// bedrockStatus maps Bedrock error types onto the HTTP statuses the router understands
// (Error.Failover): 400 goes back to the client, anything else tries the next target and counts
// against this provider's circuit breaker.
var bedrockStatus = map[string]int{
	"ValidationException": http.StatusBadRequest, // malformed request: would fail everywhere

	"ThrottlingException":    http.StatusTooManyRequests,
	"ModelNotReadyException": http.StatusTooManyRequests, // model still loading; AWS itself says retry
	// Bedrock sends this as 400, but it is about our account's quota, not the request.
	"ServiceQuotaExceededException": http.StatusTooManyRequests,

	"AccessDeniedException":       http.StatusForbidden, // IAM policy or model access not granted
	"UnrecognizedClientException": http.StatusForbidden,
	"InvalidSignatureException":   http.StatusForbidden,
	"ExpiredTokenException":       http.StatusForbidden,
	"ResourceNotFoundException":   http.StatusNotFound, // model not available in this region

	"ModelTimeoutException":       http.StatusGatewayTimeout,
	"ModelErrorException":         http.StatusBadGateway,
	"ModelStreamErrorException":   http.StatusBadGateway,
	"InternalServerException":     http.StatusInternalServerError,
	"ServiceUnavailableException": http.StatusServiceUnavailable,
}

// bedrockErr builds an *Error from a Bedrock error type and message, from either an HTTP
// response or a stream exception event. Unknown types keep the HTTP status they came with.
func bedrockErr(name, errType, message string, status int, creds sigv4.Credentials) *Error {
	// Stream exceptions name the type in lowerCamelCase (throttlingException); responses in
	// UpperCamelCase (ThrottlingException).
	if errType != "" {
		errType = strings.ToUpper(errType[:1]) + errType[1:]
	}
	if s, ok := bedrockStatus[errType]; ok {
		status = s
	}
	msg := scrub(message, creds)
	if errType != "" {
		msg = errType + ": " + msg
	}
	return &Error{Provider: name, Status: status, Message: msg}
}

func bedrockError(name string, resp *http.Response, creds sigv4.Credentials) *Error {
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	// The type is in X-Amzn-ErrorType ("ThrottlingException:http://internal.amazon.com/..."),
	// or as "__type" in the body ("com.amazon.coral.service#ThrottlingException").
	errType, _, _ := strings.Cut(resp.Header.Get("X-Amzn-ErrorType"), ":")
	var b struct {
		Message string `json:"message"` // encoding/json also matches "Message"
		Type    string `json:"__type"`
	}
	json.Unmarshal(body, &b)
	if errType == "" && b.Type != "" {
		errType = b.Type[strings.LastIndex(b.Type, "#")+1:]
	}
	msg := b.Message
	if msg == "" {
		msg = string(bytes.TrimSpace(body[:min(len(body), 200)]))
	}
	e := bedrockErr(name, errType, msg, resp.StatusCode, creds)
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
		e.RetryAfter = time.Duration(s) * time.Second
	}
	return e
}

// scrub removes our credentials from an upstream message. This is not hypothetical: AWS's
// InvalidSignatureException message quotes the canonical request, which contains the session
// token, and error messages end up in the gateway's logs and in responses to clients.
func scrub(msg string, creds sigv4.Credentials) string {
	for _, s := range []string{creds.SecretAccessKey, creds.SessionToken} {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "<redacted>")
		}
	}
	if len(msg) > 500 {
		msg = msg[:500] + "..."
	}
	return msg
}

func (p *Bedrock) Complete(ctx context.Context, model string, req *api.ChatRequest) (*Response, error) {
	body, err := p.translate(req)
	if err != nil {
		return nil, &Error{Provider: p.name, Status: http.StatusBadRequest, Message: err.Error()}
	}
	resp, _, err := p.send(ctx, model, "converse", body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var r struct {
		Output struct {
			Message struct {
				Content []cvContent `json:"content"`
			} `json:"message"`
		} `json:"output"`
		StopReason string  `json:"stopReason"`
		Usage      cvUsage `json:"usage"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&r); err != nil {
		return nil, &Error{Provider: p.name, Status: http.StatusBadGateway, Message: "upstream returned invalid JSON"}
	}

	var text strings.Builder
	var calls []map[string]any
	for _, c := range r.Output.Message.Content {
		switch {
		case c.ToolUse != nil:
			calls = append(calls, map[string]any{"id": c.ToolUse.ToolUseID, "type": "function",
				"function": map[string]string{"name": c.ToolUse.Name, "arguments": string(c.ToolUse.Input)}})
		case c.Text != "":
			text.WriteString(c.Text)
		}
		// Other block types (reasoningContent, guardContent...) are not passed on.
	}
	msg := map[string]any{"role": "assistant", "content": text.String()}
	if len(calls) > 0 {
		msg["tool_calls"] = calls
		if text.Len() == 0 {
			msg["content"] = nil // what OpenAI sends for a tool-only answer
		}
	}
	usage := r.Usage.api()
	out, _ := json.Marshal(map[string]any{
		"id": "chatcmpl-bedrock-" + resp.Header.Get("X-Amzn-RequestId"), "object": "chat.completion",
		"created": time.Now().Unix(), "model": model,
		"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": bedrockFinishReason(r.StopReason)}},
		"usage":   usage,
	})
	return &Response{Body: out, Usage: usage}, nil
}

func (p *Bedrock) Stream(ctx context.Context, model string, req *api.ChatRequest) (Stream, error) {
	body, err := p.translate(req)
	if err != nil {
		return nil, &Error{Provider: p.name, Status: http.StatusBadRequest, Message: err.Error()}
	}
	resp, creds, err := p.send(ctx, model, "converse-stream", body)
	if err != nil {
		return nil, err
	}
	return &bedrockStream{
		name: p.name, body: resp.Body, dec: eventstream.NewDecoder(resp.Body), creds: creds,
		wantUsage: req.StreamOptions != nil && req.StreamOptions.IncludeUsage,
		id:        "chatcmpl-bedrock-" + resp.Header.Get("X-Amzn-RequestId"), model: model,
		created: time.Now().Unix(), toolIndex: map[int]int{},
	}, nil
}

// bedrockStream turns ConverseStream events into OpenAI chat.completion.chunk objects. The
// events arrive in this order:
//
//	messageStart → (contentBlockStart? contentBlockDelta* contentBlockStop)* → messageStop → metadata
//
// metadata carries the token usage, so it is the last chunk.
type bedrockStream struct {
	name      string
	body      io.ReadCloser
	dec       *eventstream.Decoder
	creds     sigv4.Credentials
	wantUsage bool
	id, model string
	created   int64
	toolIndex map[int]int // Converse content block index → OpenAI tool_calls index (0, 1, ...)
	stopped   bool        // messageStop seen
	done      bool
}

func (s *bedrockStream) chunk(delta map[string]any, finish any) []byte {
	b, _ := json.Marshal(map[string]any{
		"id": s.id, "object": "chat.completion.chunk", "created": s.created, "model": s.model,
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
	})
	return b
}

func (s *bedrockStream) Next() (Chunk, error) {
	for {
		if s.done {
			return Chunk{}, io.EOF
		}
		m, err := s.dec.Next()
		if err == io.EOF {
			if s.stopped { // the answer is complete; only the usage report is missing
				s.done = true
				return Chunk{}, io.EOF
			}
			return Chunk{}, io.ErrUnexpectedEOF
		}
		if err != nil {
			// A failed checksum or a cut-off frame: nothing after it can be trusted.
			return Chunk{}, &Error{Provider: s.name, Status: http.StatusBadGateway, Message: "event stream: " + err.Error()}
		}

		switch m.Headers[":message-type"] {
		case "exception": // a modelled error, e.g. throttlingException; the payload is {"message": ...}
			var e struct {
				Message string `json:"message"`
			}
			json.Unmarshal(m.Payload, &e)
			return Chunk{}, bedrockErr(s.name, m.Headers[":exception-type"], e.Message, http.StatusBadGateway, s.creds)
		case "error": // an unmodelled error, described in headers only
			return Chunk{}, bedrockErr(s.name, m.Headers[":error-code"], m.Headers[":error-message"], http.StatusBadGateway, s.creds)
		case "event":
		default:
			continue
		}

		var e struct {
			ContentBlockIndex int `json:"contentBlockIndex"`
			Start             struct {
				ToolUse *struct {
					ToolUseID string `json:"toolUseId"`
					Name      string `json:"name"`
				} `json:"toolUse"`
			} `json:"start"`
			Delta struct {
				Text    *string `json:"text"`
				ToolUse *struct {
					Input string `json:"input"` // a fragment of the arguments JSON
				} `json:"toolUse"`
			} `json:"delta"`
			StopReason string  `json:"stopReason"`
			Usage      cvUsage `json:"usage"`
		}
		if err := json.Unmarshal(m.Payload, &e); err != nil {
			return Chunk{}, &Error{Provider: s.name, Status: http.StatusBadGateway, Message: "invalid event from upstream"}
		}

		switch m.Headers[":event-type"] {
		case "messageStart":
			return Chunk{Data: s.chunk(map[string]any{"role": "assistant", "content": ""}, nil)}, nil
		case "contentBlockStart":
			if t := e.Start.ToolUse; t != nil {
				i := len(s.toolIndex)
				s.toolIndex[e.ContentBlockIndex] = i
				return Chunk{Data: s.chunk(map[string]any{"tool_calls": []any{map[string]any{
					"index": i, "id": t.ToolUseID, "type": "function",
					"function": map[string]string{"name": t.Name, "arguments": ""}}}}, nil)}, nil
			}
		case "contentBlockDelta":
			if e.Delta.Text != nil {
				return Chunk{Data: s.chunk(map[string]any{"content": *e.Delta.Text}, nil)}, nil
			}
			if t := e.Delta.ToolUse; t != nil {
				i, ok := s.toolIndex[e.ContentBlockIndex]
				if !ok {
					return Chunk{}, &Error{Provider: s.name, Status: http.StatusBadGateway, Message: "tool input for a block that never started"}
				}
				return Chunk{Data: s.chunk(map[string]any{"tool_calls": []any{map[string]any{
					"index": i, "function": map[string]string{"arguments": t.Input}}}}, nil)}, nil
			}
		case "messageStop":
			s.stopped = true
			return Chunk{Data: s.chunk(map[string]any{}, bedrockFinishReason(e.StopReason))}, nil
		case "metadata":
			s.done = true
			u := e.Usage.api()
			c := Chunk{Usage: &u}
			if s.wantUsage {
				c.Data, _ = json.Marshal(map[string]any{"id": s.id, "object": "chat.completion.chunk",
					"created": s.created, "model": s.model, "choices": []any{}, "usage": u})
			}
			return c, nil
		}
		// contentBlockStop, reasoning deltas and unknown events: nothing for the client
	}
}

func (s *bedrockStream) Close() error { return s.body.Close() }
