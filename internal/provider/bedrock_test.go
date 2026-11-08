package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/wshuv-o/llm-gateway/internal/api"
	"github.com/wshuv-o/llm-gateway/internal/aws/bedrocktest"
	"github.com/wshuv-o/llm-gateway/internal/aws/credentials"
	"github.com/wshuv-o/llm-gateway/internal/aws/sigv4"
)

const bedrockModel = "anthropic.claude-3-5-sonnet-20240620-v1:0"

var awsCreds = sigv4.Credentials{AccessKeyID: "ASIAEXAMPLE", SecretAccessKey: "bedrock-test-secret", SessionToken: "bedrock-test-session-token"}

func newBedrock(t *testing.T, creds sigv4.Credentials) (*Bedrock, *bedrocktest.Bedrock) {
	fake := bedrocktest.NewBedrock(t, "us-east-1", awsCreds)
	return NewBedrock("bedrock", fake.URL, "us-east-1", credentials.Static{Creds: creds}, 0, fake.Client()), fake
}

func TestBedrockTranslatesTextChat(t *testing.T) {
	p, fake := newBedrock(t, awsCreds)
	req := parse(t, `{"model":"smart","temperature":1.5,"top_p":0.9,"max_tokens":200,"stop":["END"],"messages":[
		{"role":"system","content":"Be brief."},
		{"role":"user","content":[{"type":"text","text":"Hello"}]}]}`)
	resp, err := p.Complete(context.Background(), bedrockModel, req)
	if err != nil {
		t.Fatal(err)
	}
	if fake.Rejected.Load() != 0 {
		t.Fatal("the fake rejected our signature")
	}
	got := fake.Requests()[0]
	// The ":" in the model ID must be escaped on the wire (and double-encoded when signing).
	if got.ModelID != bedrockModel || got.Operation != "converse" || !strings.Contains(got.RawURI, "v1%3A0/converse") {
		t.Fatalf("request line: %+v", got)
	}
	body, _ := json.Marshal(got.Body)
	for _, want := range []string{
		`"system":[{"text":"Be brief."}]`,
		`"messages":[{"content":[{"text":"Hello"}],"role":"user"}]`,
		`"inferenceConfig":{"maxTokens":200,"stopSequences":["END"],"temperature":1,"topP":0.9}`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("Converse body missing %s\n%s", want, body)
		}
	}
	var out struct {
		ID      string `json:"id"`
		Choices []struct {
			Message      struct{ Content string } `json:"message"`
			FinishReason string                   `json:"finish_reason"`
		} `json:"choices"`
	}
	json.Unmarshal(resp.Body, &out)
	if out.Choices[0].Message.Content != "Hello from Bedrock" || out.Choices[0].FinishReason != "stop" ||
		resp.Usage != (api.Usage{PromptTokens: 12, CompletionTokens: 5, TotalTokens: 17}) || out.ID != "chatcmpl-bedrock-req-0001" {
		t.Fatalf("translated response %s usage %+v", resp.Body, resp.Usage)
	}
}

const toolRequest = `{"model":"smart","tool_choice":"required",
	"tools":[{"type":"function","function":{"name":"get_weather","description":"Weather for a city",
		"parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}],
	"messages":[
		{"role":"user","content":"Weather in Paris and Rome?"},
		{"role":"assistant","content":null,"tool_calls":[
			{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}},
			{"id":"call_2","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Rome\"}"}}]},
		{"role":"tool","tool_call_id":"call_1","content":"18C"},
		{"role":"tool","tool_call_id":"call_2","content":"24C"},
		{"role":"user","content":"And Oslo?"}]}`

func TestBedrockToolCallsBothWays(t *testing.T) {
	p, fake := newBedrock(t, awsCreds)
	fake.SetReply(bedrocktest.Reply{ToolUse: &bedrocktest.ToolUse{ID: "tooluse_9", Name: "get_weather", Input: `{"city":"Oslo"}`},
		StopReason: "tool_use", InputTokens: 50, OutputTokens: 9})
	resp, err := p.Complete(context.Background(), bedrockModel, parse(t, toolRequest))
	if err != nil {
		t.Fatal(err)
	}

	// OpenAI → Converse
	var sent struct {
		Messages []struct {
			Role    string           `json:"role"`
			Content []map[string]any `json:"content"`
		} `json:"messages"`
		ToolConfig struct {
			Tools      []map[string]any `json:"tools"`
			ToolChoice map[string]any   `json:"toolChoice"`
		} `json:"toolConfig"`
	}
	b, _ := json.Marshal(fake.Requests()[0].Body)
	json.Unmarshal(b, &sent)
	if len(sent.Messages) != 3 {
		t.Fatalf("want user / assistant(2 toolUse) / user(2 toolResult + text), got %s", b)
	}
	asst, results := sent.Messages[1], sent.Messages[2]
	if asst.Role != "assistant" || len(asst.Content) != 2 ||
		asst.Content[0]["toolUse"].(map[string]any)["input"].(map[string]any)["city"] != "Paris" {
		t.Fatalf("assistant turn: tool arguments must become a JSON object: %v", asst)
	}
	if results.Role != "user" || len(results.Content) != 3 ||
		results.Content[1]["toolResult"].(map[string]any)["toolUseId"] != "call_2" || results.Content[2]["text"] != "And Oslo?" {
		t.Fatalf("tool results must be merged into one user turn: %v", results)
	}
	spec := sent.ToolConfig.Tools[0]["toolSpec"].(map[string]any)
	if spec["name"] != "get_weather" || spec["inputSchema"].(map[string]any)["json"] == nil || sent.ToolConfig.ToolChoice["any"] == nil {
		t.Fatalf("toolConfig: %v", sent.ToolConfig)
	}

	// Converse → OpenAI
	var out struct {
		Choices []struct {
			Message struct {
				Content   *string        `json:"content"`
				ToolCalls []api.ToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	json.Unmarshal(resp.Body, &out)
	c := out.Choices[0]
	if c.FinishReason != "tool_calls" || c.Message.Content != nil || len(c.Message.ToolCalls) != 1 {
		t.Fatalf("response: %s", resp.Body)
	}
	call := c.Message.ToolCalls[0]
	if call.ID != "tooluse_9" || call.Type != "function" || call.Function.Name != "get_weather" || call.Function.Arguments != `{"city":"Oslo"}` {
		t.Fatalf("tool call: %+v", call)
	}
}

func TestBedrockToolChoiceAndBadArguments(t *testing.T) {
	p := NewBedrock("b", "https://x", "us-east-1", nil, 0, nil)
	named := parse(t, `{"model":"x","tools":[{"type":"function","function":{"name":"f"}}],
		"tool_choice":{"type":"function","function":{"name":"f"}},"messages":[{"role":"user","content":"hi"}]}`)
	body, err := p.translate(named)
	if err != nil || !strings.Contains(string(body), `"toolChoice":{"tool":{"name":"f"}}`) ||
		!strings.Contains(string(body), `"json":{"type":"object","properties":{}}`) {
		t.Fatalf("%s %v", body, err)
	}
	bad := parse(t, `{"model":"x","messages":[{"role":"user","content":"hi"},
		{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"not json"}}]}]}`)
	if _, err := p.translate(bad); err == nil {
		t.Fatal("arguments that aren't a JSON object must be rejected, not sent")
	}
}

type streamed struct {
	text, finish string
	tools        map[int]*api.ToolCall
	usage        *api.Usage
	err          error
}

func drain(s Stream) streamed {
	out := streamed{tools: map[int]*api.ToolCall{}}
	for {
		c, err := s.Next()
		if err != nil {
			if err != io.EOF {
				out.err = err
			}
			return out
		}
		if c.Usage != nil {
			out.usage = c.Usage
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Index int `json:"index"`
						api.ToolCall
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
		}
		if c.Data == nil || json.Unmarshal(c.Data, &chunk) != nil || len(chunk.Choices) == 0 {
			continue
		}
		ch := chunk.Choices[0]
		out.text += ch.Delta.Content
		for _, tc := range ch.Delta.ToolCalls {
			if out.tools[tc.Index] == nil {
				out.tools[tc.Index] = &api.ToolCall{ID: tc.ID, Type: tc.Type}
				out.tools[tc.Index].Function.Name = tc.Function.Name
			}
			out.tools[tc.Index].Function.Arguments += tc.Function.Arguments
		}
		if ch.FinishReason != nil {
			out.finish = *ch.FinishReason
		}
	}
}

func TestBedrockStreamTextAndToolCalls(t *testing.T) {
	p, fake := newBedrock(t, awsCreds)
	fake.SetReply(bedrocktest.Reply{Text: "Let me check.", ToolUse: &bedrocktest.ToolUse{ID: "tu_1", Name: "get_weather", Input: `{"city":"Oslo"}`},
		StopReason: "tool_use", InputTokens: 30, OutputTokens: 11})
	s, err := p.Stream(context.Background(), bedrockModel, parse(t, toolRequest))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := drain(s)
	if got.err != nil {
		t.Fatal(got.err)
	}
	if fake.Requests()[0].Operation != "converse-stream" {
		t.Fatal("wrong operation")
	}
	tc := got.tools[0]
	if got.text != "Let me check." || got.finish != "tool_calls" || len(got.tools) != 1 ||
		tc.ID != "tu_1" || tc.Function.Name != "get_weather" || tc.Function.Arguments != `{"city":"Oslo"}` {
		t.Fatalf("%+v tool %+v", got, tc)
	}
	if got.usage == nil || *got.usage != (api.Usage{PromptTokens: 30, CompletionTokens: 11, TotalTokens: 41}) {
		t.Fatalf("usage %+v", got.usage)
	}
}

// Bedrock's errors must land on the right side of the router's retry/failover line.
func TestBedrockErrorMapping(t *testing.T) {
	for _, c := range []struct {
		status   int
		typ      string
		want     int
		failover bool
	}{
		{429, "ThrottlingException", 429, true},
		{429, "ModelNotReadyException", 429, true},
		{400, "ServiceQuotaExceededException", 429, true},
		{400, "ValidationException", 400, false},
		{403, "AccessDeniedException", 403, true},
		{404, "ResourceNotFoundException", 404, true},
		{408, "ModelTimeoutException", 504, true},
		{500, "InternalServerException", 500, true},
		{503, "ServiceUnavailableException", 503, true},
		{502, "SomethingNew", 502, true}, // unknown type: keep the HTTP status
	} {
		p, fake := newBedrock(t, awsCreds)
		fake.FailNext(bedrocktest.Failure{Status: c.status, Type: c.typ, Message: "injected"})
		_, err := p.Complete(context.Background(), bedrockModel, parse(t, hello))
		var pe *Error
		if !errors.As(err, &pe) || pe.Status != c.want || pe.Failover() != c.failover || !strings.Contains(pe.Message, c.typ) {
			t.Errorf("%s: got %v (status %d failover %v)", c.typ, err, pe.Status, pe.Failover())
		}
	}
}

const hello = `{"model":"x","messages":[{"role":"user","content":"hi"}]}`

func TestBedrockStreamExceptions(t *testing.T) {
	for typ, want := range map[string]int{"throttlingException": 429, "validationException": 400, "modelStreamErrorException": 502} {
		p, fake := newBedrock(t, awsCreds)
		fake.StreamException(typ, 0)
		s, err := p.Stream(context.Background(), bedrockModel, parse(t, hello))
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.Next()
		var pe *Error
		if !errors.As(err, &pe) || pe.Status != want {
			t.Errorf("%s: got %v", typ, err)
		}
	}
	// A corrupted frame is caught by its checksum.
	p, fake := newBedrock(t, awsCreds)
	fake.CorruptStream()
	s, _ := p.Stream(context.Background(), bedrockModel, parse(t, hello))
	if got := drain(s); got.err == nil || !strings.Contains(got.err.Error(), "checksum") {
		t.Fatalf("corrupt frame: %+v", got)
	}
}

// The "tests can fail" check for the fake: a request signed with the wrong secret is rejected,
// and AWS's echo of the canonical request (which contains the session token) is scrubbed.
func TestBedrockWrongSecretIsRejectedAndNotLeaked(t *testing.T) {
	wrong := awsCreds
	wrong.SecretAccessKey = "not-the-secret"
	p, fake := newBedrock(t, wrong)
	_, err := p.Complete(context.Background(), bedrockModel, parse(t, hello))
	var pe *Error
	if !errors.As(err, &pe) || pe.Status != 403 || !pe.Failover() || fake.Rejected.Load() != 1 {
		t.Fatalf("got %v, rejected %d", err, fake.Rejected.Load())
	}
	if !strings.Contains(pe.Message, "InvalidSignatureException") || strings.Contains(err.Error(), awsCreds.SessionToken) ||
		strings.Contains(err.Error(), wrong.SecretAccessKey) {
		t.Fatalf("error must name the cause and contain no credentials: %v", err)
	}
	if len(fake.Requests()) != 0 {
		t.Fatal("a rejected request must not reach the model")
	}
}

func TestBedrockRefusesWhatItCannotTranslate(t *testing.T) {
	p := NewBedrock("b", "", "us-east-1", nil, 0, nil)
	if p.baseURL != "https://bedrock-runtime.us-east-1.amazonaws.com" {
		t.Fatal(p.baseURL)
	}
	for _, body := range []string{
		`{"model":"x","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"}}]}]}`,
		`{"model":"x","n":2,"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"x","response_format":{"type":"json_object"},"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"x","tool_choice":"none","tools":[],"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"x","messages":[{"role":"function","content":"hi"}]}`,
	} {
		if p.Supports(parse(t, body)) == nil {
			t.Errorf("should refuse %s", body)
		}
	}
	if err := p.Supports(parse(t, toolRequest)); err != nil {
		t.Fatalf("tool calls are supported: %v", err)
	}
}
