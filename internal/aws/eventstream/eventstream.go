// Package eventstream reads and writes the AWS event-stream binary framing
// (content type application/vnd.amazon.eventstream), which Bedrock's ConverseStream and
// InvokeModelWithResponseStream use instead of Server-Sent Events.
//
// Each message is:
//
//	+-------------------+-------------------+-------------------+
//	| total length (4)  | headers length (4)| prelude CRC (4)   |   prelude: 12 bytes
//	+-------------------+-------------------+-------------------+
//	| headers (headers length bytes)                            |
//	| payload (total - headers - 16 bytes)                      |
//	+-----------------------------------------------------------+
//	| message CRC (4)                                           |
//	+-----------------------------------------------------------+
//
// All integers are big-endian. Both CRCs are CRC-32 (IEEE): the prelude CRC covers the first
// 8 bytes, the message CRC covers everything before it. A header is a 1-byte name length, the
// name, a 1-byte value type and the value. Bedrock puts the event name in the ":event-type"
// header and the event's JSON in the payload.
package eventstream

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
)

const (
	preludeLen = 12 // total length, headers length, prelude CRC
	crcLen     = 4  // message CRC at the end
	// MaxMessageLen bounds one message so a corrupt length can't make us allocate gigabytes.
	// AWS's own limit is 16 MiB.
	MaxMessageLen = 16 << 20
)

// Header value types from the spec. Bedrock only sends strings, but a decoder must be able to
// skip any type, or one unexpected header would desynchronise the whole stream.
const (
	typeTrue      = 0
	typeFalse     = 1
	typeByte      = 2
	typeShort     = 3
	typeInt       = 4
	typeLong      = 5
	typeBytes     = 6
	typeString    = 7
	typeTimestamp = 8
	typeUUID      = 9
)

// Message is one decoded event-stream message. Headers holds string-typed headers (the only
// ones Bedrock uses); headers of other types are validated and skipped.
type Message struct {
	Headers map[string]string
	Payload []byte
}

// ErrCRC is returned when a prelude or message checksum does not match: the bytes were
// corrupted or the stream is out of sync, and nothing after this point can be trusted.
var ErrCRC = errors.New("eventstream: checksum mismatch")

// Decoder reads messages one at a time from a stream.
type Decoder struct{ r io.Reader }

func NewDecoder(r io.Reader) *Decoder { return &Decoder{r} }

// Next returns the next message. It returns io.EOF only at a clean message boundary;
// a stream cut off mid-message gives io.ErrUnexpectedEOF.
func (d *Decoder) Next() (Message, error) {
	var prelude [preludeLen]byte
	if _, err := io.ReadFull(d.r, prelude[:]); err != nil {
		return Message{}, err // io.EOF if nothing was read, io.ErrUnexpectedEOF if part was
	}
	total := binary.BigEndian.Uint32(prelude[0:4])
	headersLen := binary.BigEndian.Uint32(prelude[4:8])
	// Check the prelude CRC before trusting the lengths it describes.
	if crc32.ChecksumIEEE(prelude[:8]) != binary.BigEndian.Uint32(prelude[8:12]) {
		return Message{}, fmt.Errorf("%w (prelude)", ErrCRC)
	}
	if total < preludeLen+crcLen || total > MaxMessageLen || uint64(headersLen) > uint64(total)-preludeLen-crcLen {
		return Message{}, fmt.Errorf("eventstream: invalid lengths (total %d, headers %d)", total, headersLen)
	}

	rest := make([]byte, total-preludeLen) // headers + payload + message CRC
	if _, err := io.ReadFull(d.r, rest); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return Message{}, err
	}
	body, sum := rest[:len(rest)-crcLen], rest[len(rest)-crcLen:]
	crc := crc32.NewIEEE()
	crc.Write(prelude[:])
	crc.Write(body)
	if crc.Sum32() != binary.BigEndian.Uint32(sum) {
		return Message{}, fmt.Errorf("%w (message)", ErrCRC)
	}

	headers, err := parseHeaders(body[:headersLen])
	if err != nil {
		return Message{}, err
	}
	return Message{Headers: headers, Payload: body[headersLen:]}, nil
}

func parseHeaders(b []byte) (map[string]string, error) {
	h := map[string]string{}
	bad := errors.New("eventstream: malformed header block")
	for len(b) > 0 {
		nameLen := int(b[0])
		if len(b) < 1+nameLen+1 {
			return nil, bad
		}
		name := string(b[1 : 1+nameLen])
		typ := b[1+nameLen]
		b = b[2+nameLen:]

		var size int // bytes of value after the type byte
		switch typ {
		case typeTrue, typeFalse:
			size = 0
		case typeByte:
			size = 1
		case typeShort:
			size = 2
		case typeInt:
			size = 4
		case typeLong, typeTimestamp:
			size = 8
		case typeUUID:
			size = 16
		case typeBytes, typeString: // 2-byte length, then the bytes
			if len(b) < 2 {
				return nil, bad
			}
			size = 2 + int(binary.BigEndian.Uint16(b))
		default:
			return nil, fmt.Errorf("eventstream: unknown header type %d for %q", typ, name)
		}
		if len(b) < size {
			return nil, bad
		}
		if typ == typeString {
			h[name] = string(b[2:size])
		}
		b = b[size:]
	}
	return h, nil
}

// Encode builds one message with string headers. The gateway only decodes; Encode exists so
// the fake Bedrock in tests can produce real frames.
func Encode(headers [][2]string, payload []byte) []byte {
	var hb bytes.Buffer
	for _, kv := range headers {
		hb.WriteByte(byte(len(kv[0])))
		hb.WriteString(kv[0])
		hb.WriteByte(typeString)
		binary.Write(&hb, binary.BigEndian, uint16(len(kv[1])))
		hb.WriteString(kv[1])
	}
	total := preludeLen + hb.Len() + len(payload) + crcLen
	out := make([]byte, 0, total)
	out = binary.BigEndian.AppendUint32(out, uint32(total))
	out = binary.BigEndian.AppendUint32(out, uint32(hb.Len()))
	out = binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(out[:8]))
	out = append(out, hb.Bytes()...)
	out = append(out, payload...)
	return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(out))
}
