// Package anchor ancora o hash de cada registro de evidencia na Solana, num
// Memo assinado pela carteira do gateway. Quem tem so o registro e a rede
// consegue provar que ele existia, com aquele conteudo, quando foi ancorado.
package anchor

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Prefix identifica a versao do formato do memo.
const Prefix = "scb1"

// MaxMemoBytes e o teto do memo do projeto (o programa Memo aceita ate o que
// couber na transacao; 566 bytes e o limite medido para uma assinatura so).
const MaxMemoBytes = 566

// ErrMemo: memo fora do formato.
var ErrMemo = errors.New("anchor: memo fora do formato scb1:<hash>:<id>")

var (
	hashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// IDs nunca contem ':' (o separador do memo).
	idRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,199}$`)
)

// MemoText monta `scb1:<hash>:<id>`.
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

// ParseMemo faz o caminho inverso e exige a forma exata.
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
