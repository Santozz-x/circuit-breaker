// Command tamper is part of the demo (scenario S5): it makes a COPY of a demo
// database and falsifies one decision in the copy, playing the part of someone
// with write access to the file. The original is opened read-only.
//
//	tamper <src.db> <new-copy.db> <decision_id> byte|rewrite
//
// byte     changes one digit of the amount and nothing else
// rewrite  changes the amount and recomputes the record hash
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"circuitbreaker/internal/evidence"
)

var amountRe = regexp.MustCompile(`"amount_base_units":([1-9])`)

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "tamper:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) != 4 || (args[3] != "byte" && args[3] != "rewrite") {
		return errors.New("usage: tamper <src.db> <new-copy.db> <decision_id> byte|rewrite")
	}
	src, dst, id, mode := args[0], args[1], args[2], args[3]
	for _, p := range []string{src, dst} {
		if p == "" || strings.ContainsAny(p, "?#%") {
			return errors.New("paths cannot be empty or contain ? # %")
		}
	}
	if _, err := os.Stat(src); err != nil {
		return err
	}
	// Never write over anything: the copy has to be a new file.
	if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s already exists", dst)
	}
	source, err := sql.Open("sqlite", "file:"+src+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer source.Close()
	if _, err := source.ExecContext(ctx, `VACUUM INTO ?`, dst); err != nil {
		return fmt.Errorf("copying: %w", err)
	}
	if err := os.Chmod(dst, 0o600); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", "file:"+dst)
	if err != nil {
		return err
	}
	defer db.Close()
	var data []byte
	if err := db.QueryRowContext(ctx, `SELECT record FROM evidence WHERE id = ?`, id).Scan(&data); err != nil {
		return fmt.Errorf("record %s: %w", id, err)
	}
	// The triggers stop our own code from rewriting history; the owner of the file can drop them.
	if _, err := db.ExecContext(ctx, `DROP TRIGGER evidence_no_update`); err != nil {
		return err
	}
	loc := amountRe.FindSubmatchIndex(data)
	if loc == nil {
		return errors.New("the record has no amount to change")
	}
	forged := append([]byte(nil), data...)
	if forged[loc[2]] == '9' {
		forged[loc[2]] = '8'
	} else {
		forged[loc[2]] = '9'
	}
	if mode == "byte" {
		if _, err := db.ExecContext(ctx, `UPDATE evidence SET record = ? WHERE id = ?`, forged, id); err != nil {
			return err
		}
		fmt.Printf("copy %s: one byte of the amount changed in %s\n", dst, id)
		return nil
	}
	rec, err := evidence.Parse(forged)
	if err != nil {
		return err
	}
	at, err := time.Parse(time.RFC3339Nano, rec.CreatedAt)
	if err != nil {
		return err
	}
	again, err := evidence.New(rec.ID, rec.Type, at, rec.PrevHash, rec.Body)
	if err != nil {
		return err
	}
	out, err := again.MarshalCanonical()
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `UPDATE evidence SET record = ?, hash = ? WHERE id = ?`, out, again.Hash, id); err != nil {
		return err
	}
	fmt.Printf("copy %s: amount changed in %s and hash recomputed to %s\n", dst, id, again.Hash)
	return nil
}
