package anchor

import (
	"errors"
	"fmt"
	"os"

	solana "github.com/solana-foundation/solana-go/v2"
)

// ErrKeypair: keypair missing, unreadable or with open permissions.
var ErrKeypair = errors.New("anchor: keypair refused")

// LoadKeypair reads a keypair in the solana-keygen format and REFUSES a file
// readable by group or others: a private key with open permissions is a
// configuration error, not a warning. It never prints anything of the content.
func LoadKeypair(path string) (solana.PrivateKey, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrKeypair, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrKeypair, path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%w: %s has permission %v; use chmod 600", ErrKeypair, path, fi.Mode().Perm())
	}
	key, err := solana.PrivateKeyFromSolanaKeygenFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid format in %s", ErrKeypair, path)
	}
	return key, nil
}
