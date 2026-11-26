package amazonquick

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
)

// Frame codecs for the Amazon Quick chat WebSocket, ported from the Node bridge
// (plugin/wire.mjs). This file covers the AIDP path used by personal ("social")
// and enterprise accounts:
//
//	Outbound: UTF-8 JSON {"eventType":"rawInputEvent","payload":{"payload":b64}}
//	Inbound:  AWS event-stream frames whose body is {"payload": b64(json)}
//
// AWS event-stream framing:
//
//	[total_len:4][headers_len:4][prelude_crc:4][headers][payload][message_crc:4]
//
// CRC fields are not verified on decode and the outbound AIDP frame is plain
// JSON, so no CRC is computed here.

const (
	hvBoolTrue  = 0
	hvBoolFalse = 1
	hvByte      = 2
	hvShort     = 3
	hvInt       = 4
	hvLong      = 5
	hvBytes     = 6
	hvString    = 7
	hvTimestamp = 8
	hvUUID      = 9
)

type eventStreamMessage struct {
	headers map[string]string
	payload []byte
}

// eventStreamDecodeAll decodes every complete AWS event-stream message in buf.
func eventStreamDecodeAll(buf []byte) ([]eventStreamMessage, error) {
	var msgs []eventStreamMessage
	pos := 0
	for pos+16 <= len(buf) {
		total := int(binary.BigEndian.Uint32(buf[pos:]))
		if total < 16 || total > 16*1024*1024 {
			return msgs, fmt.Errorf("invalid event-stream frame length %d", total)
		}
		if pos+total > len(buf) {
			break
		}
		headersLen := int(binary.BigEndian.Uint32(buf[pos+4:]))
		hStart := pos + 12
		hEnd := hStart + headersLen
		if hEnd > pos+total-4 {
			return msgs, fmt.Errorf("invalid event-stream header length %d", headersLen)
		}
		payload := make([]byte, pos+total-4-hEnd)
		copy(payload, buf[hEnd:pos+total-4])
		msgs = append(msgs, eventStreamMessage{headers: decodeEventHeaders(buf[hStart:hEnd]), payload: payload})
		pos += total
	}
	return msgs, nil
}

// decodeEventHeaders reads the event-stream headers. Only string-typed headers
// are returned (the error headers are strings); other types are skipped.
func decodeEventHeaders(b []byte) map[string]string {
	out := map[string]string{}
	i := 0
	for i < len(b) {
		nameLen := int(b[i])
		i++
		if i+nameLen > len(b) {
			return out
		}
		name := string(b[i : i+nameLen])
		i += nameLen
		if i >= len(b) {
			return out
		}
		typ := b[i]
		i++
		switch typ {
		case hvBoolTrue, hvBoolFalse:
		case hvByte:
			i++
		case hvShort:
			i += 2
		case hvInt:
			i += 4
		case hvLong, hvTimestamp:
			i += 8
		case hvBytes, hvString:
			if i+2 > len(b) {
				return out
			}
			n := int(binary.BigEndian.Uint16(b[i:]))
			i += 2
			if i+n > len(b) {
				return out
			}
			if typ == hvString {
				out[name] = string(b[i : i+n])
			}
			i += n
		case hvUUID:
			i += 16
		default:
			return out
		}
	}
	return out
}

func frameError(headers map[string]string) error {
	t := headers[":message-type"]
	if t != "error" && t != "exception" {
		return nil
	}
	code := headers[":error-code"]
	if code == "" {
		code = headers[":exception-type"]
	}
	return upstreamTurnError(code)
}

// aidpEncode wraps a JSON turn frame for the AIDP transport.
func aidpEncode(raw []byte) []byte {
	b64 := base64.StdEncoding.EncodeToString(raw)
	out, _ := json.Marshal(map[string]any{
		"eventType": "rawInputEvent",
		"payload":   map[string]any{"payload": b64},
	})
	return out
}

// aidpDecode returns the inner JSON event strings carried by one WebSocket
// frame. An event-stream error frame is returned as an error.
func aidpDecode(data []byte) ([]string, error) {
	msgs, err := eventStreamDecodeAll(data)
	if len(msgs) == 0 {
		var probe map[string]any
		if json.Unmarshal(data, &probe) == nil {
			return []string{string(data)}, nil
		}
		if err == nil {
			err = errors.New("no complete frame")
		}
		return nil, fmt.Errorf("decode AIDP event-stream: %w", err)
	}
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		if e := frameError(m.headers); e != nil {
			return nil, e
		}
		var outer struct {
			Payload string `json:"payload"`
		}
		if json.Unmarshal(m.payload, &outer) != nil || outer.Payload == "" {
			return nil, errors.New("AIDP body has no payload")
		}
		inner, derr := base64.StdEncoding.DecodeString(outer.Payload)
		if derr != nil {
			return nil, fmt.Errorf("decode AIDP payload: %w", derr)
		}
		out = append(out, string(inner))
	}
	return out, nil
}
