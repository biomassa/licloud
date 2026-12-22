package apple

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// obj is a JSON object that keeps its key order.
type obj []kv
type kv struct {
	k string
	v any
}

// pythonJSON writes JSON the way Python's json.dumps does by default (", " and
// ": " separators, non-ASCII escaped). The client Apple is known to accept
// sends exactly this, so matching it removes one variable when a sign-in is
// rejected.
func pythonJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	err := writePy(&b, v)
	return b.Bytes(), err
}

func writePy(b *bytes.Buffer, v any) error {
	switch t := v.(type) {
	case nil, jsonNull:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(t))
	case int:
		b.WriteString(strconv.Itoa(t))
	case int64:
		b.WriteString(strconv.FormatInt(t, 10))
	case json.Number:
		b.WriteString(t.String())
	case string:
		writePyString(b, t)
	case []any:
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteString(", ")
			}
			if err := writePy(b, e); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		o := make(obj, 0, len(t))
		for _, k := range keys {
			o = append(o, kv{k, t[k]})
		}
		return writePy(b, o)
	case obj:
		b.WriteByte('{')
		for i, e := range t {
			if i > 0 {
				b.WriteString(", ")
			}
			writePyString(b, e.k)
			b.WriteString(": ")
			if err := writePy(b, e.v); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	default:
		return fmt.Errorf("cannot serialize %T to JSON", v)
	}
	return nil
}

func writePyString(b *bytes.Buffer, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r < 0x20 || r >= 0x7f && r <= 0xffff:
			fmt.Fprintf(b, `\u%04x`, r)
		case r > 0xffff:
			r -= 0x10000
			fmt.Fprintf(b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
}

// jsonNull is an explicit "null" body, where a nil body means none.
type jsonNull struct{}

type dict = map[string]any

func decodeJSON(data []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	return d.Decode(v)
}

// str reads a string or number field as text; "" when absent.
func str(m dict, key string) string {
	switch v := m[key].(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	case bool:
		return strconv.FormatBool(v)
	}
	return ""
}

func sub(m dict, key string) dict { d, _ := m[key].(dict); return d }

func flag(m dict, key string) bool { b, _ := m[key].(bool); return b }

func num(m dict, key string) (int64, bool) {
	n, ok := m[key].(json.Number)
	if !ok {
		return 0, false
	}
	if i, err := n.Int64(); err == nil {
		return i, true
	}
	f, err := n.Float64()
	return int64(f), err == nil
}

func list(m dict, key string) []dict {
	raw, _ := m[key].([]any)
	out := make([]dict, 0, len(raw))
	for _, e := range raw {
		if d, ok := e.(dict); ok {
			out = append(out, d)
		}
	}
	return out
}

func collapse(s string) string { return strings.Join(strings.Fields(s), "") }
