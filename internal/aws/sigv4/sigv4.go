// Package sigv4 implements AWS Signature Version 4 request signing with the Go standard library.
//
// Signing a request takes four steps (https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv-create-signed-request.html):
//
//  1. Canonical request: method, path, query, headers and a hash of the body, in one exact text form.
//  2. String to sign: the algorithm name, the timestamp, the credential scope and a hash of step 1.
//  3. Signing key: the secret key HMAC-chained through date, region, service and "aws4_request".
//  4. Signature: HMAC of step 2 with the key from step 3, sent in the Authorization header.
//
// AWS repeats the same steps on its side and compares signatures. The secret key itself is never
// sent: only an HMAC that proves we hold it, valid for one date, region and service.
package sigv4

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	algorithm  = "AWS4-HMAC-SHA256"
	timeFormat = "20060102T150405Z" // x-amz-date, always UTC
	dateFormat = "20060102"         // the date part of the credential scope
)

// Credentials are an AWS access key pair, plus a session token for temporary credentials
// (STS, IRSA, SSO). Expires is zero for long-lived keys.
//
// The String, GoString and LogValue methods redact the secret and the token, so printing or
// logging a Credentials value by mistake does not leak them.
type Credentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Expires         time.Time
}

// redactedID keeps the last four characters of the access key ID, enough to tell keys apart in
// a support conversation without being usable.
func (c Credentials) redactedID() string {
	if len(c.AccessKeyID) <= 4 {
		return "****"
	}
	return "****" + c.AccessKeyID[len(c.AccessKeyID)-4:]
}

func (c Credentials) String() string {
	return fmt.Sprintf("{AccessKeyID:%s SecretAccessKey:<redacted> SessionToken:%s Expires:%s}",
		c.redactedID(), map[bool]string{true: "<redacted>", false: "<none>"}[c.SessionToken != ""], c.Expires.Format(time.RFC3339))
}

// GoString is used by %#v, which would otherwise print every field.
func (c Credentials) GoString() string { return "sigv4.Credentials" + c.String() }

// LogValue is used by log/slog.
func (c Credentials) LogValue() slog.Value {
	return slog.GroupValue(slog.String("access_key_id", c.redactedID()), slog.Time("expires", c.Expires))
}

// Sign signs req for the given AWS service and region (for Bedrock Runtime: "bedrock").
// body must be exactly the bytes that will be sent. Sign sets:
//
//	X-Amz-Date            the signing time, which AWS checks is within 5 minutes of its clock
//	X-Amz-Content-Sha256  hex SHA-256 of the body, so the body can't be swapped after signing
//	X-Amz-Security-Token  the session token, only for temporary credentials
//	Authorization         algorithm, credential scope, signed header names and the signature
//
// Every header present on req when Sign is called is signed, plus Host. Headers Go's transport
// adds later (User-Agent, Accept-Encoding, Content-Length) are not signed, which AWS allows.
func Sign(req *http.Request, body []byte, creds Credentials, region, service string, now time.Time) {
	now = now.UTC()
	payloadHash := hashHex(body)
	req.Header.Set("X-Amz-Date", now.Format(timeFormat))
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if creds.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", creds.SessionToken)
	} else {
		req.Header.Del("X-Amz-Security-Token")
	}
	req.Header.Del("Authorization") // never sign a stale signature

	headers := req.Header.Clone()
	headers.Set("Host", hostOf(req))
	canonical, signed := canonicalRequest(req.Method, req.URL.EscapedPath(), req.URL.RawQuery, headers, payloadHash)
	scope := credentialScope(now, region, service)
	sig := signature(signingKey(creds.SecretAccessKey, now.Format(dateFormat), region, service), stringToSign(now, scope, canonical))
	req.Header.Set("Authorization", authorization(creds.AccessKeyID, scope, signed, sig))
}

// hostOf is the Host header Go will send: req.Host if set, otherwise the URL's host.
func hostOf(req *http.Request) string {
	if req.Host != "" {
		return req.Host
	}
	return req.URL.Host
}

// Step 1: the canonical request.
//
//	METHOD\n
//	canonical URI\n          the path, URI-encoded (again: see canonicalURI)
//	canonical query\n        name=value pairs, encoded and sorted
//	canonical headers\n      "name:value\n" per header: lower-case names, sorted, values trimmed
//	signed headers\n         the header names joined with ";"
//	payload hash             hex SHA-256 of the body
//
// It returns the canonical request and the signed-headers list (needed again in step 4).
func canonicalRequest(method, escapedPath, rawQuery string, headers http.Header, payloadHash string) (canonical, signedHeaders string) {
	names := make([]string, 0, len(headers))
	values := map[string][]string{}
	for name, vs := range headers {
		lower := strings.ToLower(name)
		if _, seen := values[lower]; !seen {
			names = append(names, lower)
		}
		values[lower] = append(values[lower], vs...)
	}
	slices.Sort(names)

	var ch strings.Builder
	for _, name := range names {
		trimmed := make([]string, len(values[name]))
		for i, v := range values[name] {
			trimmed[i] = strings.Join(strings.Fields(v), " ") // trim, and collapse runs of spaces
		}
		ch.WriteString(name + ":" + strings.Join(trimmed, ",") + "\n") // repeated headers: comma-joined, in order
	}
	signedHeaders = strings.Join(names, ";")

	canonical = strings.Join([]string{
		method,
		canonicalURI(escapedPath),
		canonicalQuery(rawQuery),
		ch.String(),
		signedHeaders,
		payloadHash,
	}, "\n")
	return canonical, signedHeaders
}

// canonicalURI URI-encodes the path as it goes on the wire, keeping the slashes. Because the wire
// path is already percent-encoded, this encodes it a second time ("%3A" becomes "%253A"). That
// double encoding is what every AWS service except S3 expects. It matters for Bedrock, whose model
// IDs contain ":" (anthropic.claude-...-v1:0) and whose inference-profile ARNs contain "/".
//
// The path is not normalised (no "." / ".." / "//" removal): the gateway never builds such paths.
func canonicalURI(escapedPath string) string {
	if escapedPath == "" {
		return "/"
	}
	return uriEncode(escapedPath, false)
}

// canonicalQuery decodes each name=value pair, re-encodes it the AWS way and sorts the pairs.
// The decoding follows Go's url.Values, so "+" in a raw query means a space.
func canonicalQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	type pair struct{ k, v string }
	var pairs []pair
	for _, part := range strings.Split(rawQuery, "&") {
		if part == "" {
			continue
		}
		k, v, _ := strings.Cut(part, "=")
		if dk, err := url.QueryUnescape(k); err == nil {
			k = dk
		}
		if dv, err := url.QueryUnescape(v); err == nil {
			v = dv
		}
		pairs = append(pairs, pair{uriEncode(k, true), uriEncode(v, true)})
	}
	// Sort by encoded name, then value. (Sorting the joined "name=value" strings would be wrong:
	// "a-b=1" sorts before "a=1" because "-" < "=", but name "a" sorts before "a-b".)
	slices.SortFunc(pairs, func(a, b pair) int {
		if c := strings.Compare(a.k, b.k); c != 0 {
			return c
		}
		return strings.Compare(a.v, b.v)
	})
	out := make([]string, len(pairs))
	for i, p := range pairs {
		out[i] = p.k + "=" + p.v
	}
	return strings.Join(out, "&")
}

// uriEncode is AWS's URI encoding: unreserved characters (A-Z a-z 0-9 - _ . ~) stay, every other
// byte becomes %XX in upper-case hex. Slashes stay in paths and are encoded elsewhere. It is
// stricter than url.PathEscape, which leaves ":" and some other characters alone.
func uriEncode(s string, encodeSlash bool) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && !encodeSlash:
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&15])
		}
	}
	return b.String()
}

// EscapePathSegment encodes one URL path segment (such as a Bedrock model ID) the AWS way, for
// building request URLs. Unlike url.PathEscape it also encodes ":".
func EscapePathSegment(s string) string { return uriEncode(s, true) }

// The credential scope says what the signature is valid for: date/region/service/aws4_request.
func credentialScope(t time.Time, region, service string) string {
	return t.UTC().Format(dateFormat) + "/" + region + "/" + service + "/aws4_request"
}

// Step 2: the string to sign.
func stringToSign(t time.Time, scope, canonical string) string {
	return algorithm + "\n" + t.UTC().Format(timeFormat) + "\n" + scope + "\n" + hashHex([]byte(canonical))
}

// Step 3: the signing key. Each HMAC narrows the key: a leaked signing key works for one day,
// one region and one service only.
func signingKey(secret, date, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secret), date)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	return hmacSHA256(kService, "aws4_request")
}

// Step 4: the signature, and the Authorization header that carries it.
func signature(key []byte, stringToSign string) string {
	return hex.EncodeToString(hmacSHA256(key, stringToSign))
}

func authorization(accessKeyID, scope, signedHeaders, sig string) string {
	return algorithm + " Credential=" + accessKeyID + "/" + scope + ", SignedHeaders=" + signedHeaders + ", Signature=" + sig
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func hashHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Verify checks a signed request the way AWS does. It exists for the fake AWS servers in tests:
// it recomputes the signature from the request as received and compares it with the one sent.
// secretFor returns the secret key (and expected session token) for an access key ID.
func Verify(r *http.Request, body []byte, region, service string, now time.Time,
	secretFor func(accessKeyID string) (secret, sessionToken string, ok bool)) error {
	auth := r.Header.Get("Authorization")
	rest, ok := strings.CutPrefix(auth, algorithm+" ")
	if !ok {
		return errors.New("missing or non-SigV4 Authorization header")
	}
	fields := map[string]string{}
	for _, f := range strings.Split(rest, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(f), "=")
		fields[k] = v
	}
	accessKeyID, scope, _ := strings.Cut(fields["Credential"], "/")
	secret, token, ok := secretFor(accessKeyID)
	if !ok {
		return errors.New("unknown access key ID")
	}
	t, err := time.Parse(timeFormat, r.Header.Get("X-Amz-Date"))
	if err != nil {
		return errors.New("missing or malformed X-Amz-Date")
	}
	if d := now.Sub(t); d > 5*time.Minute || d < -5*time.Minute {
		return errors.New("signature expired: X-Amz-Date is more than 5 minutes from the server clock")
	}
	if want := credentialScope(t, region, service); scope != want {
		return fmt.Errorf("credential scope %q, want %q", scope, want)
	}
	if r.Header.Get("X-Amz-Security-Token") != token {
		return errors.New("security token is missing or invalid")
	}
	payloadHash := hashHex(body)
	if sent := r.Header.Get("X-Amz-Content-Sha256"); sent != "" && sent != payloadHash {
		return errors.New("body does not match X-Amz-Content-Sha256")
	}
	// Rebuild the canonical request from only the headers the client says it signed.
	headers := http.Header{}
	for _, name := range strings.Split(fields["SignedHeaders"], ";") {
		if name == "host" {
			headers.Set("Host", r.Host)
			continue
		}
		vs := r.Header.Values(name)
		if len(vs) == 0 {
			return fmt.Errorf("signed header %q is not in the request", name)
		}
		headers[http.CanonicalHeaderKey(name)] = vs
	}
	canonical, signed := canonicalRequest(r.Method, r.URL.EscapedPath(), r.URL.RawQuery, headers, payloadHash)
	if signed != fields["SignedHeaders"] {
		return errors.New("SignedHeaders is not sorted lower-case header names")
	}
	want := signature(signingKey(secret, t.Format(dateFormat), region, service), stringToSign(t, scope, canonical))
	if !hmac.Equal([]byte(want), []byte(fields["Signature"])) {
		return &SignatureMismatchError{CanonicalRequest: canonical}
	}
	return nil
}

// SignatureMismatchError carries the canonical request the server computed. Real AWS puts it in
// its InvalidSignatureException message, and it includes the session token, which is why the
// Bedrock adapter scrubs credentials out of upstream error messages.
type SignatureMismatchError struct{ CanonicalRequest string }

func (e *SignatureMismatchError) Error() string {
	return "the request signature we calculated does not match the signature you provided"
}
