package market

import (
	"errors"
	"math/big"
)

const b58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

var errBase58 = errors.New("market: invalid base58")

// decodeBase58 decodes a base58 string (Bitcoin/Solana alphabet).
func decodeBase58(s string) ([]byte, error) {
	if s == "" {
		return nil, errBase58
	}
	n := new(big.Int)
	base := big.NewInt(58)
	for _, c := range s {
		i := -1
		for j := 0; j < len(b58Alphabet); j++ {
			if rune(b58Alphabet[j]) == c {
				i = j
				break
			}
		}
		if i < 0 {
			return nil, errBase58
		}
		n.Mul(n, base)
		n.Add(n, big.NewInt(int64(i)))
	}
	raw := n.Bytes()
	zeros := 0
	for zeros < len(s) && s[zeros] == '1' {
		zeros++
	}
	return append(make([]byte, zeros), raw...), nil
}

// validPubkey says whether s is a Solana public key (32-byte base58).
func validPubkey(s string) bool {
	b, err := decodeBase58(s)
	return err == nil && len(b) == 32
}

// ValidPubkey says whether s is a Solana public key (32-byte base58).
func ValidPubkey(s string) bool { return validPubkey(s) }
