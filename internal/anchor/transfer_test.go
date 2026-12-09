package anchor_test

import (
	"errors"
	"testing"

	solana "github.com/solana-foundation/solana-go/v2"
	"github.com/solana-foundation/solana-go/v2/programs/memo"
	"github.com/solana-foundation/solana-go/v2/programs/system"

	"circuitbreaker/internal/anchor"
)

func TestCheckTransfer(t *testing.T) {
	key := solana.NewWallet().PrivateKey
	other := solana.NewWallet().PrivateKey
	from, to, third := key.PublicKey(), solana.NewWallet().PublicKey(), solana.NewWallet().PublicKey()
	bh := solana.MustHashFromBase58("11111111111111111111111111111111")
	build := func(payer solana.PrivateKey, ins ...solana.Instruction) *solana.Transaction {
		tx, err := solana.NewTransaction(ins, bh, solana.TransactionPayer(payer.PublicKey()))
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.Sign(func(pk solana.PublicKey) *solana.PrivateKey {
			for _, k := range []solana.PrivateKey{key, other} {
				if pk.Equals(k.PublicKey()) {
					k := k
					return &k
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	transfer := func(n uint64, a, b solana.PublicKey) solana.Instruction {
		return system.NewTransferInstruction(n, a, b).Build()
	}
	if err := anchor.CheckTransfer(build(key, transfer(1000, from, to)), from, to, 1000); err != nil {
		t.Fatalf("the exact transfer must pass: %v", err)
	}
	bad := map[string]*solana.Transaction{
		"other amount":      build(key, transfer(1001, from, to)),
		"other recipient":   build(key, transfer(1000, from, third)),
		"extra instruction": build(key, transfer(1000, from, to), transfer(1, from, third)),
		"memo instead":      build(key, memo.NewMemoInstruction([]byte("x"), from).Build()),
		"another fee payer": build(other, transfer(1000, from, to)),
		"another sender":    build(other, transfer(1000, other.PublicKey(), to)),
		"not a transfer":    build(key, system.NewAssignInstruction(to, from).Build()),
	}
	tampered := build(key, transfer(1000, from, to))
	tampered.Signatures[0][0] ^= 1
	bad["broken signature"] = tampered
	bad["no transaction"] = nil
	for name, tx := range bad {
		if err := anchor.CheckTransfer(tx, from, to, 1000); !errors.Is(err, anchor.ErrTransfer) {
			t.Errorf("%s: accepted (%v)", name, err)
		}
	}
}
