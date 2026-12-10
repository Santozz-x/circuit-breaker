// Package evidence defines the evidence record, its canonical serialization
// and the hash that makes it verifiable.
package evidence

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

var (
	// ErrFloat: a non-integer number does not go into evidence. Decimal values
	// (prices, for example) go in as strings, just as Coingecko itself returns
	// them on the onchain endpoints. This avoids the ambiguity of formatting
	// floating point and keeps the serialization identical in any language.
	ErrFloat = errors.New("evidence: non-integer number not allowed (use a string)")
	// ErrIntRange: integer outside the safe range (2^53-1) of a JSON number.
	ErrIntRange = errors.New("evidence: integer outside the safe range of 2^53-1")
	// ErrInvalidUTF8: a string that is not valid UTF-8.
	ErrInvalidUTF8 = errors.New("evidence: string is not valid UTF-8")
)

const maxSafeInt = 1<<53 - 1

// Canonical returns the canonical serialization of v, following RFC 8785 (JCS):
// no whitespace, object keys sorted by UTF-16 code units and strings escaped
// by the RFC rule. The project's only additional restriction is the rejection
// of non-integer numbers (see ErrFloat).
//
// Types accepted directly: nil, bool, string, integers, integer json.Number,
// []any and map[string]any. Any other type (structs, []string etc.) goes
// through encoding/json and is re-canonicalized.
func Canonical(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeValue(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeValue(buf *bytes.Buffer, v any) error {
	switch t := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if t {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case string:
		return writeString(buf, t)
	case json.Number:
		return writeJSONNumber(buf, t)
	case int:
		return writeInt(buf, int64(t))
	case int8:
		return writeInt(buf, int64(t))
	case int16:
		return writeInt(buf, int64(t))
	case int32:
		return writeInt(buf, int64(t))
	case int64:
		return writeInt(buf, t)
	case uint:
		return writeUint(buf, uint64(t))
	case uint8:
		return writeUint(buf, uint64(t))
	case uint16:
		return writeUint(buf, uint64(t))
	case uint32:
		return writeUint(buf, uint64(t))
	case uint64:
		return writeUint(buf, t)
	case float32, float64:
		return ErrFloat
	case []any:
		buf.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeValue(buf, e); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		return writeObject(buf, t)
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("evidence: type %T is not serializable: %w", v, err)
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var generic any
		if err := dec.Decode(&generic); err != nil {
			return fmt.Errorf("evidence: re-encoding %T: %w", v, err)
		}
		return writeValue(buf, generic)
	}
	return nil
}

func writeInt(buf *bytes.Buffer, n int64) error {
	if n > maxSafeInt || n < -maxSafeInt {
		return ErrIntRange
	}
	buf.WriteString(strconv.FormatInt(n, 10))
	return nil
}

func writeUint(buf *bytes.Buffer, n uint64) error {
	if n > maxSafeInt {
		return ErrIntRange
	}
	buf.WriteString(strconv.FormatUint(n, 10))
	return nil
}

func writeJSONNumber(buf *bytes.Buffer, n json.Number) error {
	s := string(n)
	if strings.ContainsAny(s, ".eE") {
		return ErrFloat
	}
	i, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return ErrIntRange
	}
	return writeInt(buf, i)
}

func writeObject(buf *bytes.Buffer, m map[string]any) error {
	keys := make([]string, 0, len(m))
	for k := range m {
		if !utf8.ValidString(k) {
			return ErrInvalidUTF8
		}
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return lessUTF16(keys[i], keys[j]) })
	buf.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		if err := writeString(buf, k); err != nil {
			return err
		}
		buf.WriteByte(':')
		if err := writeValue(buf, m[k]); err != nil {
			return err
		}
	}
	buf.WriteByte('}')
	return nil
}

// lessUTF16 compares by UTF-16 code units, as RFC 8785 requires. The order
// differs from UTF-8 byte order for characters outside the basic plane.
func lessUTF16(a, b string) bool {
	ua, ub := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(ua) && i < len(ub); i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}

const hexDigits = "0123456789abcdef"

func writeString(buf *bytes.Buffer, s string) error {
	if !utf8.ValidString(s) {
		return ErrInvalidUTF8
	}
	buf.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			buf.WriteString(`\"`)
		case '\\':
			buf.WriteString(`\\`)
		case '\b':
			buf.WriteString(`\b`)
		case '\f':
			buf.WriteString(`\f`)
		case '\n':
			buf.WriteString(`\n`)
		case '\r':
			buf.WriteString(`\r`)
		case '\t':
			buf.WriteString(`\t`)
		default:
			if r < 0x20 {
				buf.WriteString(`\u00`)
				buf.WriteByte(hexDigits[r>>4])
				buf.WriteByte(hexDigits[r&0xf])
			} else {
				buf.WriteRune(r)
			}
		}
	}
	buf.WriteByte('"')
	return nil
}
