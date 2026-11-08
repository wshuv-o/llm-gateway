package sigv4

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test vectors in testdata/aws-signing-test-suite/v4 are AWS's own SigV4 test suite, copied
// unmodified from awslabs/aws-c-auth at commit 3281f8692e6fd10562c4585a4dded5c16b322698
// (tests/aws-signing-test-suite/v4). testdata/SOURCE.txt lists which cases are included and why.
// Each case gives a raw HTTP request, credentials and a time, and the expected canonical request,
// string to sign and signature. We check all three, so a failure points at the step that broke.

type suiteContext struct {
	Credentials struct {
		AccessKeyID     string `json:"access_key_id"`
		SecretAccessKey string `json:"secret_access_key"`
		Token           string `json:"token"`
	} `json:"credentials"`
	Region           string    `json:"region"`
	Service          string    `json:"service"`
	Timestamp        time.Time `json:"timestamp"`
	SignBody         bool      `json:"sign_body"`
	OmitSessionToken bool      `json:"omit_session_token"`
}

// suiteRequest is a request.txt file. It is parsed by hand rather than with http.ReadRequest
// because some cases use paths Go's parser rejects on purpose (a raw space, raw UTF-8).
type suiteRequest struct {
	method, path, query string
	header              http.Header
	body                []byte
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

func parseSuiteRequest(t *testing.T, raw string) suiteRequest {
	t.Helper()
	head, body, _ := strings.Cut(raw, "\n\n")
	lines := strings.Split(head, "\n")
	method, rest, _ := strings.Cut(lines[0], " ")
	target := strings.TrimSuffix(rest, " HTTP/1.1")
	r := suiteRequest{method: method, header: http.Header{}, body: []byte(body)}
	r.path, r.query, _ = strings.Cut(target, "?")
	var last string
	for _, line := range lines[1:] {
		if line == "" {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' { // folded continuation of the previous header
			vs := r.header[last]
			vs[len(vs)-1] += " " + strings.TrimSpace(line)
			continue
		}
		name, value, _ := strings.Cut(line, ":")
		last = strings.ToLower(name)
		r.header[last] = append(r.header[last], value)
	}
	return r
}

func TestAWSSigV4TestSuite(t *testing.T) {
	dirs, err := filepath.Glob("testdata/aws-signing-test-suite/v4/*")
	if err != nil || len(dirs) < 30 {
		t.Fatalf("expected the vendored test suite, found %d cases (%v)", len(dirs), err)
	}
	for _, dir := range dirs {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			var ctx suiteContext
			if err := json.Unmarshal([]byte(readFile(t, filepath.Join(dir, "context.json"))), &ctx); err != nil {
				t.Fatal(err)
			}
			req := parseSuiteRequest(t, readFile(t, filepath.Join(dir, "request.txt")))

			// The headers Sign would add before signing.
			payloadHash := hashHex(req.body)
			req.header.Set("X-Amz-Date", ctx.Timestamp.UTC().Format(timeFormat))
			if ctx.Credentials.Token != "" && !ctx.OmitSessionToken {
				req.header.Set("X-Amz-Security-Token", ctx.Credentials.Token)
			}
			if ctx.SignBody {
				req.header.Set("X-Amz-Content-Sha256", payloadHash)
			}

			canonical, signed := canonicalRequest(req.method, req.path, req.query, req.header, payloadHash)
			if want := readFile(t, filepath.Join(dir, "header-canonical-request.txt")); canonical != want {
				t.Fatalf("canonical request\n got: %q\nwant: %q", canonical, want)
			}
			scope := credentialScope(ctx.Timestamp, ctx.Region, ctx.Service)
			sts := stringToSign(ctx.Timestamp, scope, canonical)
			if want := readFile(t, filepath.Join(dir, "header-string-to-sign.txt")); sts != want {
				t.Fatalf("string to sign\n got: %q\nwant: %q", sts, want)
			}
			key := signingKey(ctx.Credentials.SecretAccessKey, ctx.Timestamp.UTC().Format(dateFormat), ctx.Region, ctx.Service)
			if got, want := signature(key, sts), strings.TrimSpace(readFile(t, filepath.Join(dir, "header-signature.txt"))); got != want {
				t.Fatalf("signature %s, want %s", got, want)
			}
			if !strings.Contains(authorization(ctx.Credentials.AccessKeyID, scope, signed, "x"),
				"Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=") {
				t.Fatal("authorization header layout")
			}
		})
	}
}

// The two suite cases that sign the body (sign_body: true, so X-Amz-Content-Sha256 is signed) are
// what the public Sign function produces, so we also run them end to end through Sign.
func TestSignMatchesSuiteThroughPublicAPI(t *testing.T) {
	for name, contentType := range map[string]string{
		"post-x-www-form-urlencoded":            "application/x-www-form-urlencoded",
		"post-x-www-form-urlencoded-parameters": "application/x-www-form-urlencoded; charset=utf-8",
	} {
		t.Run(name, func(t *testing.T) {
			body := []byte("Param1=value1")
			req, _ := http.NewRequest("POST", "https://example.amazonaws.com/", bytes.NewReader(body))
			req.Header.Set("Content-Type", contentType)
			req.Header.Set("Content-Length", "13") // the suite signs it; Go would normally add it later
			Sign(req, body, Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"},
				"us-east-1", "service", time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC))
			want := strings.TrimSpace(readFile(t, "testdata/aws-signing-test-suite/v4/"+name+"/header-signature.txt"))
			if got := req.Header.Get("Authorization"); !strings.HasSuffix(got, "Signature="+want) {
				t.Fatalf("Authorization %q, want signature %s", got, want)
			}
		})
	}
}

// Worked example from the AWS docs ("Examples of how to derive a signing key for Signature
// Version 4", IAM User Guide): this secret, 20120215, us-east-1 and iam give this signing key.
func TestSigningKeyMatchesAWSDocsExample(t *testing.T) {
	got := fmt.Sprintf("%x", signingKey("wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", "20120215", "us-east-1", "iam"))
	if want := "f4780e2d9f65fa895f9c67b32ce1baf0b0d8a43505a000a1a9e090d414db404d"; got != want {
		t.Fatalf("signing key %s, want %s", got, want)
	}
}

func TestBedrockModelIDIsDoubleEncodedInCanonicalPath(t *testing.T) {
	path := "/model/" + EscapePathSegment("anthropic.claude-3-5-sonnet-20240620-v1:0") + "/converse"
	if path != "/model/anthropic.claude-3-5-sonnet-20240620-v1%3A0/converse" {
		t.Fatalf("wire path %s", path)
	}
	if got := canonicalURI(path); got != "/model/anthropic.claude-3-5-sonnet-20240620-v1%253A0/converse" {
		t.Fatalf("canonical path %s", got)
	}
	arn := EscapePathSegment("arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.anthropic.claude-v1:0")
	if strings.ContainsAny(arn, "/:") {
		t.Fatalf("ARN segment not fully escaped: %s", arn)
	}
}

func TestCanonicalQuerySortsByNameThenValue(t *testing.T) {
	if got := canonicalQuery("a=1&a-b=2&b=2&b=1"); got != "a=1&a-b=2&b=1&b=2" {
		t.Fatal(got)
	}
}

var testCreds = Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY",
	SessionToken: "FwoGZXIvYXdzEXAMPLESESSIONTOKEN"}

func lookup(id string) (string, string, bool) {
	if id != testCreds.AccessKeyID {
		return "", "", false
	}
	return testCreds.SecretAccessKey, testCreds.SessionToken, true
}

// Sign and Verify round-trip over a real HTTP server, and Verify catches each kind of tampering.
// This is what proves the fake Bedrock's signature check can fail.
func TestVerifyRejectsTampering(t *testing.T) {
	type result struct{ err error }
	got := make(chan result, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		buf.ReadFrom(r.Body)
		got <- result{Verify(r, buf.Bytes(), "us-east-1", "bedrock", time.Now(), lookup)}
	}))
	defer srv.Close()

	send := func(tamper func(*http.Request, *[]byte)) error {
		body := []byte(`{"messages":[]}`)
		req, _ := http.NewRequest("POST", srv.URL+"/model/"+EscapePathSegment("m:0")+"/converse", nil)
		req.Header.Set("Content-Type", "application/json")
		Sign(req, body, testCreds, "us-east-1", "bedrock", time.Now())
		if tamper != nil {
			tamper(req, &body)
		}
		req.Body = http.NoBody
		if len(body) > 0 {
			req.Body = readCloser{bytes.NewReader(body)}
			req.ContentLength = int64(len(body))
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return (<-got).err
	}

	if err := send(nil); err != nil {
		t.Fatalf("an untouched request must verify: %v", err)
	}
	for name, tamper := range map[string]func(*http.Request, *[]byte){
		"signature changed": func(r *http.Request, _ *[]byte) {
			a := r.Header.Get("Authorization")
			r.Header.Set("Authorization", a[:len(a)-1]+map[bool]string{true: "1", false: "0"}[a[len(a)-1] == '0'])
		},
		"body changed after signing": func(_ *http.Request, b *[]byte) { *b = []byte(`{"messages":[1]}`) },
		"body and its hash changed":  func(r *http.Request, b *[]byte) { *b = []byte(`{}`); r.Header.Set("X-Amz-Content-Sha256", hashHex(*b)) },
		"signed header changed":      func(r *http.Request, _ *[]byte) { r.Header.Set("Content-Type", "text/plain") },
		"path changed":               func(r *http.Request, _ *[]byte) { r.URL.Path, r.URL.RawPath = "/model/other/converse", "" },
		"session token dropped":      func(r *http.Request, _ *[]byte) { r.Header.Del("X-Amz-Security-Token") },
		"stale timestamp": func(r *http.Request, _ *[]byte) {
			r.Header.Set("X-Amz-Date", time.Now().Add(-10*time.Minute).UTC().Format(timeFormat))
		},
	} {
		if err := send(tamper); err == nil {
			t.Errorf("%s: Verify accepted a tampered request", name)
		}
	}
}

type readCloser struct{ *bytes.Reader }

func (readCloser) Close() error { return nil }

// Printing or logging credentials by mistake must not leak the secret key or session token.
func TestCredentialsNeverPrintSecrets(t *testing.T) {
	var logs bytes.Buffer
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("creds", "c", testCreds)
	slog.New(slog.NewTextHandler(&logs, nil)).Info("creds", "c", testCreds)
	out := fmt.Sprintf("%v %+v %#v %s %v", testCreds, testCreds, testCreds, testCreds, []Credentials{testCreds}) + logs.String()
	for _, secret := range []string{testCreds.SecretAccessKey, testCreds.SessionToken, testCreds.AccessKeyID} {
		if strings.Contains(out, secret) {
			t.Fatalf("secret %q printed in: %s", secret, out)
		}
	}
	if !strings.Contains(out, "****MPLE") {
		t.Fatal("the last four characters of the key ID should remain, to tell keys apart")
	}
}
