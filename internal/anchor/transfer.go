package anchor

import (
	"encoding/binary"
	"errors"
	"fmt"

	solana "github.com/solana-foundation/solana-go/v2"
)

// ErrTransfer: the transaction is not exactly the expected SOL transfer.
var ErrTransfer = errors.New("anchor: transaction is not the expected transfer")

// CheckTransfer says whether tx is exactly one System Program transfer of
// `lamports` from `from` to `to`, paid and signed only by `from`. The executor
// runs it on what it is about to send; verify runs it on what the network
// returns.
func CheckTransfer(tx *solana.Transaction, from, to solana.PublicKey, lamports uint64) error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrTransfer}, a...)...)
	}
	if tx == nil {
		return bad("no transaction")
	}
	msg := tx.Message
	if msg.IsVersioned() {
		return bad("versioned message")
	}
	if len(tx.Signatures) != 1 || msg.Header.NumRequiredSignatures != 1 {
		return bad("expected exactly one signature")
	}
	if len(msg.AccountKeys) == 0 || !msg.AccountKeys[0].Equals(from) {
		return bad("fee payer is not the sender")
	}
	if len(msg.Instructions) != 1 {
		return bad("%d instructions", len(msg.Instructions))
	}
	in := msg.Instructions[0]
	key := func(i uint16) (solana.PublicKey, bool) {
		if int(i) >= len(msg.AccountKeys) {
			return solana.PublicKey{}, false
		}
		return msg.AccountKeys[i], true
	}
	prog, ok := key(in.ProgramIDIndex)
	if !ok || !prog.Equals(solana.SystemProgramID) {
		return bad("not the System Program")
	}
	if len(in.Accounts) != 2 {
		return bad("%d accounts", len(in.Accounts))
	}
	src, ok1 := key(in.Accounts[0])
	dst, ok2 := key(in.Accounts[1])
	if !ok1 || !ok2 || !src.Equals(from) || !dst.Equals(to) {
		return bad("wrong accounts")
	}
	// System transfer: u32 instruction index 2, then u64 lamports, little endian.
	data := []byte(in.Data)
	if len(data) != 12 || binary.LittleEndian.Uint32(data[:4]) != 2 {
		return bad("not a transfer instruction")
	}
	if got := binary.LittleEndian.Uint64(data[4:]); got != lamports {
		return bad("amount %d, expected %d", got, lamports)
	}
	if err := tx.VerifySignatures(); err != nil {
		return bad("signature: %v", err)
	}
	return nil
}
