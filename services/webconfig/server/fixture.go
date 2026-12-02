package main

import (
	"bytes"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// fixture.json holds the development subdocs every device gets, as decoded
// JSON in TR-181 form: {"<subdoc>": {"parameters": [{"name", "value",
// "dataType"}]}}. They were taken from a real gateway's WebConfig response
// and sanitized with scripts/webconfig-load-capture --export: lab SSIDs and
// passphrase, locally administered MACs, and nothing that names an operator
// endpoint (hotspot was left out). Each is known to apply on the XB10.
//
//go:embed fixture.json
var fixtureJSON []byte

type fixtureSubdoc struct {
	name    string
	payload []byte
}

// loadFixture encodes each subdoc the way WebConfig sends it: the TR-181
// entry's value is the MessagePack encoding of the inner document, carried as
// a string (an empty string as is). Key order follows the file and integers
// are int64, as WebConfig's Go encoder writes them, so the payloads, and their
// versions, are the same on every start.
func loadFixture() ([]fixtureSubdoc, error) {
	dec := json.NewDecoder(bytes.NewReader(fixtureJSON))
	dec.UseNumber()
	root, err := decodeOrdered(dec)
	if err != nil {
		return nil, fmt.Errorf("fixture.json: %w", err)
	}
	docs, ok := root.(orderedMap)
	if !ok {
		return nil, fmt.Errorf("fixture.json: top level is not an object")
	}
	var subdocs []fixtureSubdoc
	for _, doc := range docs {
		content, ok := doc.value.(orderedMap)
		params, _ := content.get("parameters").([]any)
		if !ok || len(params) == 0 {
			return nil, fmt.Errorf("fixture.json: %s has no parameters", doc.key)
		}
		var entries []any
		for _, p := range params {
			entry, ok := p.(orderedMap)
			if !ok {
				return nil, fmt.Errorf("fixture.json: %s has a non-object parameter", doc.key)
			}
			var out orderedMap
			for _, kv := range entry {
				if kv.key == "value" {
					var inner []byte
					if s, ok := kv.value.(string); ok {
						inner = []byte(s)
					} else {
						var buf bytes.Buffer
						if err := encodeMsgpack(&buf, kv.value); err != nil {
							return nil, fmt.Errorf("fixture.json: %s: %w", doc.key, err)
						}
						inner = buf.Bytes()
					}
					out = append(out, keyValue{"value", inner})
					continue
				}
				out = append(out, kv)
			}
			entries = append(entries, out)
		}
		var buf bytes.Buffer
		if err := encodeMsgpack(&buf, orderedMap{{"parameters", entries}}); err != nil {
			return nil, fmt.Errorf("fixture.json: %s: %w", doc.key, err)
		}
		subdocs = append(subdocs, fixtureSubdoc{name: doc.key, payload: buf.Bytes()})
	}
	return subdocs, nil
}

type keyValue struct {
	key   string
	value any
}

// orderedMap is a JSON object with its key order kept.
type orderedMap []keyValue

func (m orderedMap) get(key string) any {
	for _, kv := range m {
		if kv.key == key {
			return kv.value
		}
	}
	return nil
}

func decodeOrdered(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			var m orderedMap
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyTok.(string)
				if !ok {
					return nil, fmt.Errorf("object key %v is not a string", keyTok)
				}
				value, err := decodeOrdered(dec)
				if err != nil {
					return nil, err
				}
				m = append(m, keyValue{key, value})
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return m, nil
		case '[':
			list := []any{}
			for dec.More() {
				value, err := decodeOrdered(dec)
				if err != nil {
					return nil, err
				}
				list = append(list, value)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return list, nil
		}
		return nil, fmt.Errorf("unexpected %v", t)
	case json.Number:
		if !strings.ContainsAny(t.String(), ".eE") {
			return t.Int64()
		}
		return t.Float64()
	default: // string, bool, nil
		return t, nil
	}
}

// encodeMsgpack writes the MessagePack encoding of decoded JSON. Strings and
// byte slices are both written as MessagePack strings, which is what webcfg
// requires for a TR-181 entry's value.
func encodeMsgpack(buf *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil:
		buf.WriteByte(0xc0)
	case bool:
		if x {
			buf.WriteByte(0xc3)
		} else {
			buf.WriteByte(0xc2)
		}
	case int64:
		buf.WriteByte(0xd3)
		_ = binary.Write(buf, binary.BigEndian, x)
	case float64:
		buf.WriteByte(0xcb)
		_ = binary.Write(buf, binary.BigEndian, math.Float64bits(x))
	case string:
		writeStr(buf, []byte(x))
	case []byte:
		writeStr(buf, x)
	case []any:
		writeHeader(buf, len(x), 0x90, 0xdc, 0xdd, 16)
		for _, item := range x {
			if err := encodeMsgpack(buf, item); err != nil {
				return err
			}
		}
	case orderedMap:
		writeHeader(buf, len(x), 0x80, 0xde, 0xdf, 16)
		for _, kv := range x {
			writeStr(buf, []byte(kv.key))
			if err := encodeMsgpack(buf, kv.value); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("cannot encode %T", v)
	}
	return nil
}

func writeStr(buf *bytes.Buffer, b []byte) {
	n := len(b)
	switch {
	case n < 32:
		buf.WriteByte(0xa0 | byte(n))
	case n < 1<<8:
		buf.WriteByte(0xd9)
		buf.WriteByte(byte(n))
	case n < 1<<16:
		buf.WriteByte(0xda)
		_ = binary.Write(buf, binary.BigEndian, uint16(n))
	default:
		buf.WriteByte(0xdb)
		_ = binary.Write(buf, binary.BigEndian, uint32(n))
	}
	buf.Write(b)
}

func writeHeader(buf *bytes.Buffer, n int, fix, b16, b32 byte, fixMax int) {
	switch {
	case n < fixMax:
		buf.WriteByte(fix | byte(n))
	case n < 1<<16:
		buf.WriteByte(b16)
		_ = binary.Write(buf, binary.BigEndian, uint16(n))
	default:
		buf.WriteByte(b32)
		_ = binary.Write(buf, binary.BigEndian, uint32(n))
	}
}
