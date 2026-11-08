package eventstream

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// frame builds a message byte by byte, independently of Encode, so the decoder is not only
// tested against its own encoder. Each header is name, type byte and raw value bytes.
func frame(headers []rawHeader, payload []byte) []byte {
	var hb []byte
	for _, h := range headers {
		hb = append(hb, byte(len(h.name)))
		hb = append(hb, h.name...)
		hb = append(hb, h.typ)
		hb = append(hb, h.value...)
	}
	total := 12 + len(hb) + len(payload) + 4
	b := make([]byte, 8, total)
	binary.BigEndian.PutUint32(b[0:], uint32(total))
	binary.BigEndian.PutUint32(b[4:], uint32(len(hb)))
	b = binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(b[:8]))
	b = append(b, hb...)
	b = append(b, payload...)
	return binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(b))
}

type rawHeader struct {
	name  string
	typ   byte
	value []byte
}

func str(name, v string) rawHeader {
	return rawHeader{name, typeString, append(binary.BigEndian.AppendUint16(nil, uint16(len(v))), v...)}
}

func TestDecodesBedrockStyleFrames(t *testing.T) {
	var stream bytes.Buffer
	stream.Write(frame([]rawHeader{
		str(":event-type", "contentBlockDelta"),
		str(":content-type", "application/json"),
		str(":message-type", "event"),
		{"some-int", typeInt, []byte{0, 0, 0, 7}}, // non-string headers must be skipped cleanly
		{"flag", typeTrue, nil},                   // zero-length value
		{"when", typeTimestamp, make([]byte, 8)},  // 8-byte value
		{"id", typeUUID, make([]byte, 16)},        // 16-byte value
		{"raw", typeBytes, []byte{0, 3, 'a', 'b', 'c'}},
	}, []byte(`{"contentBlockIndex":0,"delta":{"text":"Hel"}}`)))
	stream.Write(frame([]rawHeader{str(":event-type", "messageStop")}, []byte(`{"stopReason":"end_turn"}`)))

	d := NewDecoder(&stream)
	m, err := d.Next()
	if err != nil {
		t.Fatal(err)
	}
	if m.Headers[":event-type"] != "contentBlockDelta" || m.Headers[":message-type"] != "event" || len(m.Headers) != 3 {
		t.Fatalf("headers %v", m.Headers)
	}
	if !strings.Contains(string(m.Payload), `"text":"Hel"`) {
		t.Fatalf("payload %s", m.Payload)
	}
	if m, err = d.Next(); err != nil || m.Headers[":event-type"] != "messageStop" {
		t.Fatalf("second message: %v %v", m.Headers, err)
	}
	if _, err := d.Next(); err != io.EOF {
		t.Fatalf("a stream ending on a message boundary gives io.EOF, got %v", err)
	}
}

func TestRejectsCorruptionAndTruncation(t *testing.T) {
	good := frame([]rawHeader{str(":event-type", "messageStart")}, []byte(`{"role":"assistant"}`))
	flip := func(i int) []byte {
		b := bytes.Clone(good)
		b[i] ^= 0x01
		return b
	}
	cases := map[string]struct {
		in   []byte
		want error
	}{
		"prelude length bit flipped": {flip(3), ErrCRC},
		"prelude CRC bit flipped":    {flip(9), ErrCRC},
		"header bit flipped":         {flip(14), ErrCRC},
		"payload bit flipped":        {flip(len(good) - 6), ErrCRC},
		"message CRC bit flipped":    {flip(len(good) - 1), ErrCRC},
		"cut inside the prelude":     {good[:7], io.ErrUnexpectedEOF},
		"cut inside the payload":     {good[:len(good)-5], io.ErrUnexpectedEOF},
	}
	for name, c := range cases {
		_, err := NewDecoder(bytes.NewReader(c.in)).Next()
		if !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", name, err, c.want)
		}
	}
	// A huge length with a valid prelude CRC must be refused before allocating.
	huge := make([]byte, 8)
	binary.BigEndian.PutUint32(huge, 1<<31)
	huge = binary.BigEndian.AppendUint32(huge, crc32.ChecksumIEEE(huge))
	if _, err := NewDecoder(bytes.NewReader(huge)).Next(); err == nil || errors.Is(err, ErrCRC) {
		t.Fatalf("oversized message: %v", err)
	}
}

func TestEncodeRoundTrips(t *testing.T) {
	enc := Encode([][2]string{{":event-type", "metadata"}, {":message-type", "event"}}, []byte(`{"usage":{}}`))
	want := frame([]rawHeader{str(":event-type", "metadata"), str(":message-type", "event")}, []byte(`{"usage":{}}`))
	if !bytes.Equal(enc, want) {
		t.Fatal("Encode differs from the hand-built frame")
	}
	m, err := NewDecoder(bytes.NewReader(enc)).Next()
	if err != nil || m.Headers[":event-type"] != "metadata" || string(m.Payload) != `{"usage":{}}` {
		t.Fatalf("%v %v", m, err)
	}
}

// AWS's own event-stream test vectors, from aws/aws-sdk-go-v2 at commit
// 4034d37dc13cbebdd8229f4c9ba704eeff69e168 (aws/protocol/eventstream/testdata); see
// testdata/SOURCE.txt. Positive cases must decode to the expected headers and payload,
// negative cases (corrupted lengths, headers, payload) must fail their checksum.
func TestAWSEventStreamTestVectors(t *testing.T) {
	positives, _ := filepath.Glob("testdata/encoded/positive/*")
	negatives, _ := filepath.Glob("testdata/encoded/negative/*")
	if len(positives) != 5 || len(negatives) != 4 {
		t.Fatalf("expected 5 positive and 4 negative vectors, found %d and %d", len(positives), len(negatives))
	}
	for _, path := range positives {
		t.Run(filepath.Base(path), func(t *testing.T) {
			raw, _ := os.ReadFile(path)
			expected, _ := os.ReadFile(filepath.Join("testdata/decoded/positive", filepath.Base(path)))
			var want struct {
				Headers []struct {
					Name  string          `json:"name"`
					Type  int             `json:"type"`
					Value json.RawMessage `json:"value"`
				} `json:"headers"`
				Payload []byte `json:"payload"` // base64 in the JSON
			}
			if err := json.Unmarshal(expected, &want); err != nil {
				t.Fatal(err)
			}
			m, err := NewDecoder(bytes.NewReader(raw)).Next()
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(m.Payload, want.Payload) {
				t.Fatalf("payload %q, want %q", m.Payload, want.Payload)
			}
			nString := 0
			for _, h := range want.Headers {
				if h.Type != typeString {
					continue
				}
				nString++
				var b64 string
				json.Unmarshal(h.Value, &b64)
				v, _ := base64.StdEncoding.DecodeString(b64)
				if m.Headers[h.Name] != string(v) {
					t.Fatalf("header %s = %q, want %q", h.Name, m.Headers[h.Name], v)
				}
			}
			if len(m.Headers) != nString {
				t.Fatalf("got %d string headers, want %d", len(m.Headers), nString)
			}
		})
	}
	for _, path := range negatives {
		raw, _ := os.ReadFile(path)
		if _, err := NewDecoder(bytes.NewReader(raw)).Next(); !errors.Is(err, ErrCRC) {
			t.Errorf("%s: got %v, want a checksum error", filepath.Base(path), err)
		}
	}
}
