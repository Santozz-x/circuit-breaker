// Package anchor anchors the hash of each evidence record on Solana, in a Memo
// signed by the gateway wallet. Whoever has only the record and the network can
// prove that it existed, with that content, when it was anchored.
package anchor

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Prefix identifies the version of the memo format.
const Prefix = "scb1"

// MaxMemoBytes is the project memo ceiling (the Memo program accepts up to
// what fits in the transaction; 566 bytes is the measured limit for a single
// signature).
const MaxMemoBytes = 566

// ErrMemo: memo outside the format.
var ErrMemo = errors.New("anchor: memo outside the scb1:<hash>:<id> format")

var (
	hashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// IDs never contain ':' (the memo separator).
	idRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,199}$`)
)

// MemoText builds `scb1:<hash>:<id>`.
func MemoText(hash, id string) (string, error) {
	if !hashRe.MatchString(hash) || !idRe.MatchString(id) {
		return "", ErrMemo
	}
	m := Prefix + ":" + hash + ":" + id
	if len(m) > MaxMemoBytes {
		return "", fmt.Errorf("%w: %d bytes", ErrMemo, len(m))
	}
	return m, nil
}

// ParseMemo does the reverse and requires the exact form.
func ParseMemo(s string) (hash, id string, err error) {
	parts := strings.SplitN(s, ":", 3)
	if len(parts) != 3 || parts[0] != Prefix {
		return "", "", ErrMemo
	}
	if m, e := MemoText(parts[1], parts[2]); e != nil || m != s {
		return "", "", ErrMemo
	}
	return parts[1], parts[2], nil
}
