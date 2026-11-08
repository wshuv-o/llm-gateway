// Package bedrocktest provides fake AWS endpoints for tests: a Bedrock Runtime that checks the
// SigV4 signature of every request and serves canned Converse and ConverseStream replies, and an
// STS that answers AssumeRoleWithWebIdentity. Nothing here talks to real AWS.
package bedrocktest

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wshuv-o/llm-gateway/internal/aws/eventstream"
	"github.com/wshuv-o/llm-gateway/internal/aws/sigv4"
)

// Failure is an injected error, sent the way Bedrock sends errors: an HTTP status, the error
// type in the X-Amzn-ErrorType header and {"message": ...} in the body.
type Failure struct {
	Status  int
	Type    string // e.g. ThrottlingException
	Message string
}

// ToolUse is a tool call the fake model makes.
type ToolUse struct {
	ID, Name string
	Input    string // JSON object
}

// Reply is what the fake model answers.
type Reply struct {
	Text                      string
	ToolUse                   *ToolUse
	StopReason                string
	InputTokens, OutputTokens int
}

// Request is a request the fake accepted (signature valid).
type Request struct {
	ModelID   string // decoded from the path
	Operation string // converse | converse-stream
	RawURI    string // as sent on the wire, to check escaping
	Body      map[string]any
}

type Bedrock struct {
	*httptest.Server
	Region string

	Calls    atomic.Int32 // every request, including rejected ones
	Rejected atomic.Int32 // requests whose signature did not verify

	mu       sync.Mutex
	creds    map[string]sigv4.Credentials // accepted keys, by access key ID
	failures []Failure                    // consumed one per request
	always   *Failure
	reply    Reply
	stream   streamFault
	requests []Request
}

type streamFault struct {
	exception string // exception type sent as an event, e.g. throttlingException
	after     int    // number of normal events sent before it
	corrupt   bool   // flip a byte in the second frame so its CRC fails
}

// NewBedrock starts a fake Bedrock Runtime for region that accepts requests signed with creds.
func NewBedrock(t testing.TB, region string, creds ...sigv4.Credentials) *Bedrock {
	b := &Bedrock{Region: region, creds: map[string]sigv4.Credentials{},
		reply: Reply{Text: "Hello from Bedrock", StopReason: "end_turn", InputTokens: 12, OutputTokens: 5}}
	for _, c := range creds {
		b.Accept(c)
	}
	b.Server = httptest.NewServer(http.HandlerFunc(b.serve))
	t.Cleanup(b.Close)
	return b
}

// Accept adds credentials the fake will accept (STS calls this for keys it issues).
func (b *Bedrock) Accept(c sigv4.Credentials) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.creds[c.AccessKeyID] = c
}

// FailNext makes the next len(f) requests fail, in order.
func (b *Bedrock) FailNext(f ...Failure) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures = append(b.failures, f...)
}

// FailAlways makes every request fail with f (nil to stop).
func (b *Bedrock) FailAlways(f *Failure) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.always = f
}

func (b *Bedrock) SetReply(r Reply) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reply = r
}

// StreamException makes streams send an exception event of this type after `after` normal events.
func (b *Bedrock) StreamException(exceptionType string, after int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stream = streamFault{exception: exceptionType, after: after}
}

// CorruptStream makes streams send a frame whose checksum is wrong.
func (b *Bedrock) CorruptStream() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stream = streamFault{corrupt: true}
}

func (b *Bedrock) Requests() []Request {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]Request(nil), b.requests...)
}

func writeError(w http.ResponseWriter, f Failure) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", f.Type+":http://internal.amazon.com/coral/com.amazon.bedrock/")
	w.WriteHeader(f.Status)
	json.NewEncoder(w).Encode(map[string]string{"message": f.Message})
}

func (b *Bedrock) serve(w http.ResponseWriter, r *http.Request) {
	b.Calls.Add(1)
	body, _ := io.ReadAll(r.Body)

	// 1. The signature, recomputed from the request as received, exactly as AWS would.
	err := sigv4.Verify(r, body, b.Region, "bedrock", time.Now(), func(id string) (string, string, bool) {
		b.mu.Lock()
		defer b.mu.Unlock()
		c, ok := b.creds[id]
		return c.SecretAccessKey, c.SessionToken, ok
	})
	if err != nil {
		b.Rejected.Add(1)
		msg := err.Error()
		if m, ok := err.(*sigv4.SignatureMismatchError); ok {
			// Real AWS includes the canonical request (and so the session token) in this message.
			msg += ". The Canonical String for this request should have been\n'" + m.CanonicalRequest + "'"
		}
		writeError(w, Failure{http.StatusForbidden, "InvalidSignatureException", msg})
		return
	}

	// 2. Route: POST /model/{modelId}/converse or /converse-stream.
	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), "/model/")
	seg, op, _ := strings.Cut(rest, "/")
	modelID, perr := url.PathUnescape(seg)
	if !ok || r.Method != http.MethodPost || perr != nil || (op != "converse" && op != "converse-stream") {
		writeError(w, Failure{http.StatusNotFound, "UnknownOperationException", "unknown operation"})
		return
	}
	var parsed map[string]any
	if json.Unmarshal(body, &parsed) != nil {
		writeError(w, Failure{http.StatusBadRequest, "ValidationException", "body is not JSON"})
		return
	}

	b.mu.Lock()
	b.requests = append(b.requests, Request{modelID, op, r.RequestURI, parsed})
	var fail *Failure
	if len(b.failures) > 0 {
		fail, b.failures = &b.failures[0], b.failures[1:]
	} else if b.always != nil {
		fail = b.always
	}
	reply, fault := b.reply, b.stream
	b.mu.Unlock()
	if fail != nil {
		writeError(w, *fail)
		return
	}

	w.Header().Set("X-Amzn-RequestId", "req-0001")
	if op == "converse" {
		converse(w, modelID, reply)
	} else {
		converseStream(w, reply, fault)
	}
}

func converse(w http.ResponseWriter, modelID string, r Reply) {
	var content []any
	if r.Text != "" {
		content = append(content, map[string]any{"text": r.Text})
	}
	if r.ToolUse != nil {
		content = append(content, map[string]any{"toolUse": map[string]any{
			"toolUseId": r.ToolUse.ID, "name": r.ToolUse.Name, "input": json.RawMessage(r.ToolUse.Input)}})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"output":     map[string]any{"message": map[string]any{"role": "assistant", "content": content}},
		"stopReason": r.StopReason,
		"usage":      map[string]int{"inputTokens": r.InputTokens, "outputTokens": r.OutputTokens, "totalTokens": r.InputTokens + r.OutputTokens},
		"metrics":    map[string]int{"latencyMs": 42},
	})
}

func event(eventType string, payload any) []byte {
	p, _ := json.Marshal(payload)
	return eventstream.Encode([][2]string{
		{":event-type", eventType}, {":content-type", "application/json"}, {":message-type", "event"}}, p)
}

// converseStream writes the events ConverseStream sends, in its order, as binary frames.
func converseStream(w http.ResponseWriter, r Reply, fault streamFault) {
	var frames [][]byte
	frames = append(frames, event("messageStart", map[string]string{"role": "assistant"}))
	block := 0
	if r.Text != "" {
		half := len(r.Text) / 2 // two deltas, to prove they are concatenated
		for _, part := range []string{r.Text[:half], r.Text[half:]} {
			frames = append(frames, event("contentBlockDelta", map[string]any{"contentBlockIndex": block, "delta": map[string]string{"text": part}}))
		}
		frames = append(frames, event("contentBlockStop", map[string]int{"contentBlockIndex": block}))
		block++
	}
	if t := r.ToolUse; t != nil {
		frames = append(frames, event("contentBlockStart", map[string]any{"contentBlockIndex": block,
			"start": map[string]any{"toolUse": map[string]string{"toolUseId": t.ID, "name": t.Name}}}))
		half := len(t.Input) / 2 // the input JSON arrives in pieces
		for _, part := range []string{t.Input[:half], t.Input[half:]} {
			frames = append(frames, event("contentBlockDelta", map[string]any{"contentBlockIndex": block,
				"delta": map[string]any{"toolUse": map[string]string{"input": part}}}))
		}
		frames = append(frames, event("contentBlockStop", map[string]int{"contentBlockIndex": block}))
	}
	frames = append(frames,
		event("messageStop", map[string]string{"stopReason": r.StopReason}),
		event("metadata", map[string]any{
			"usage":   map[string]int{"inputTokens": r.InputTokens, "outputTokens": r.OutputTokens, "totalTokens": r.InputTokens + r.OutputTokens},
			"metrics": map[string]int{"latencyMs": 42}}))

	if fault.exception != "" {
		p, _ := json.Marshal(map[string]string{"message": "injected " + fault.exception})
		exc := eventstream.Encode([][2]string{
			{":exception-type", fault.exception}, {":content-type", "application/json"}, {":message-type", "exception"}}, p)
		frames = append(frames[:min(fault.after, len(frames))], exc)
	}
	if fault.corrupt && len(frames) > 1 {
		frames[1][len(frames[1])-6] ^= 0xff // inside the payload: the message CRC no longer matches
	}

	w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
	w.WriteHeader(http.StatusOK)
	for _, f := range frames {
		w.Write(f)
		w.(http.Flusher).Flush()
	}
}

// STS is a fake AssumeRoleWithWebIdentity endpoint. It checks the role and the token and issues
// new temporary credentials on every call, registering them with OnIssue.
type STS struct {
	*httptest.Server
	RoleARN string
	Token   func() string // the web identity token it expects (re-read each call)
	TTL     time.Duration
	OnIssue func(sigv4.Credentials)
	Calls   atomic.Int32
	Down    atomic.Bool // answer 503
}

func NewSTS(t testing.TB, roleARN string, token func() string) *STS {
	s := &STS{RoleARN: roleARN, Token: token, TTL: time.Hour}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func stsFail(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<ErrorResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><Error><Type>Sender</Type>`+
		`<Code>%s</Code><Message>%s</Message></Error><RequestId>r-1</RequestId></ErrorResponse>`, code, msg)
}

func (s *STS) serve(w http.ResponseWriter, r *http.Request) {
	n := s.Calls.Add(1)
	if s.Down.Load() {
		stsFail(w, http.StatusServiceUnavailable, "ServiceUnavailable", "try again")
		return
	}
	r.ParseForm()
	switch {
	case r.Method != http.MethodPost || r.PostForm.Get("Action") != "AssumeRoleWithWebIdentity" || r.PostForm.Get("Version") != "2011-06-15":
		stsFail(w, http.StatusBadRequest, "InvalidAction", "unsupported action")
		return
	case r.URL.Query().Has("WebIdentityToken"):
		stsFail(w, http.StatusBadRequest, "InvalidParameter", "the token must not be in the URL")
		return
	case r.PostForm.Get("RoleArn") != s.RoleARN:
		stsFail(w, http.StatusForbidden, "AccessDenied", "Not authorized to perform sts:AssumeRoleWithWebIdentity")
		return
	case r.PostForm.Get("WebIdentityToken") != s.Token():
		stsFail(w, http.StatusBadRequest, "InvalidIdentityToken", "Couldn't retrieve verification key from your identity provider")
		return
	case r.PostForm.Get("RoleSessionName") == "":
		stsFail(w, http.StatusBadRequest, "ValidationError", "RoleSessionName is required")
		return
	}
	c := sigv4.Credentials{
		AccessKeyID:     fmt.Sprintf("ASIAFAKE%08d", n),
		SecretAccessKey: fmt.Sprintf("fake-sts-secret-%d", n),
		SessionToken:    fmt.Sprintf("fake-sts-session-token-%d", n),
		Expires:         time.Now().Add(s.TTL).UTC().Truncate(time.Second),
	}
	if s.OnIssue != nil {
		s.OnIssue(c)
	}
	w.Header().Set("Content-Type", "text/xml")
	type creds struct {
		AccessKeyID     string `xml:"AccessKeyId"`
		SecretAccessKey string
		SessionToken    string
		Expiration      string
	}
	type result struct {
		Credentials     creds
		SubjectFromWIdT string `xml:"SubjectFromWebIdentityToken"`
	}
	xml.NewEncoder(w).Encode(struct {
		XMLName xml.Name `xml:"https://sts.amazonaws.com/doc/2011-06-15/ AssumeRoleWithWebIdentityResponse"`
		Result  result   `xml:"AssumeRoleWithWebIdentityResult"`
	}{Result: result{Credentials: creds{c.AccessKeyID, c.SecretAccessKey, c.SessionToken, c.Expires.Format(time.RFC3339)},
		SubjectFromWIdT: "system:serviceaccount:default:llm-gateway"}})
}
