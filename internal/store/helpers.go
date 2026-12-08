package store

import (
	"bytes"
	"encoding/json"
	"strings"
)

func paramsAsAny(p map[string]string) map[string]any {
	out := make(map[string]any, len(p))
	for k, v := range p {
		out[k] = v
	}
	return out
}

func decodeParams(data []byte) (map[string]string, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	var out map[string]string
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]string{}
	}
	return out, nil
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
