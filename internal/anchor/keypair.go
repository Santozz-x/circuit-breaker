package anchor

import (
	"errors"
	"fmt"
	"os"

	solana "github.com/solana-foundation/solana-go/v2"
)

// ErrKeypair: keypair ausente, ilegivel ou com permissao aberta.
var ErrKeypair = errors.New("anchor: keypair recusado")

// LoadKeypair le um keypair no formato do solana-keygen e RECUSA arquivo
// legivel por grupo ou outros: chave privada com permissao aberta e erro de
// configuracao, nao aviso. Nunca imprime nada do conteudo.
func LoadKeypair(path string) (solana.PrivateKey, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrKeypair, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s nao e um arquivo regular", ErrKeypair, path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%w: %s tem permissao %v; use chmod 600", ErrKeypair, path, fi.Mode().Perm())
	}
	key, err := solana.PrivateKeyFromSolanaKeygenFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: formato invalido em %s", ErrKeypair, path)
	}
	return key, nil
}
