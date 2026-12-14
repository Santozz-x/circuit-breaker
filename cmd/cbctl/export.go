package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"circuitbreaker/internal/export"
)

// defaultBundle is where `cbctl export` writes when --out is not given.
const defaultBundle = "evidence-bundle.json"

// cmdExport writes the evidence bundle of the approved decisions that became
// transfers (docs/EXPORT.md). It reads the database and nothing else: no
// network, no key. The file never overwrites another one without --force.
func cmdExport(ctx context.Context, args []string, getenv func(string) string, out, errw io.Writer) int {
	flags := flag.NewFlagSet("export", flag.ContinueOnError)
	flags.SetOutput(errw)
	since := flags.String("since", "", "only decisions from this date or time on (YYYY-MM-DD or RFC 3339)")
	decision := flags.String("decision", "", "only this decision id")
	path := flags.String("out", defaultBundle, "file to write")
	force := flags.Bool("force", false, "overwrite --out if it exists")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return usage(errw)
	}

	var from time.Time
	if *since != "" {
		var err error
		if from, err = parseSince(*since); err != nil {
			fmt.Fprintln(errw, "error:", err)
			return exitIncomplete
		}
	}
	// The key that must have signed the anchors, as for verify: it comes from
	// the configuration and is written into the bundle as a claim.
	gateway, err := pubkeyFromEnv(getenv)
	if err != nil {
		fmt.Fprintln(errw, "error:", err)
		return exitIncomplete
	}
	st, err := openDB(getenv)
	if err != nil {
		fmt.Fprintln(errw, "error:", err)
		return exitIncomplete
	}
	defer st.Close()

	bundle, err := export.Build(ctx, st, export.Options{Since: from, DecisionID: strings.TrimSpace(*decision), Gateway: gateway.String()})
	if err != nil {
		fmt.Fprintln(errw, "error:", err)
		return exitFailed
	}
	data, err := export.Marshal(bundle)
	if err != nil {
		fmt.Fprintln(errw, "error:", err)
		return exitFailed
	}
	if err := writeBundle(*path, data, *force); err != nil {
		fmt.Fprintln(errw, "error:", err)
		return exitFailed
	}

	fmt.Fprintf(out, "operations exported: %d\n", len(bundle.Operations))
	fmt.Fprintf(out, "decisions left out: %d\n", len(bundle.Skipped))
	for _, s := range bundle.Skipped {
		fmt.Fprintf(out, "  %s: %s\n", s.DecisionID, s.Reason)
	}
	fmt.Fprintf(out, "written to %s\n", *path)
	fmt.Fprintln(out, "the gateway key in the bundle is a claim: whoever reads it must bring the key it trusts")
	fmt.Fprintln(out, "Powered by CoinGecko API")
	return exitOK
}

// parseSince reads a date (the start of that day, UTC) or an RFC 3339 time.
func parseSince(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("--since %q is neither YYYY-MM-DD nor an RFC 3339 time", s)
}

// writeBundle creates the file. Without force it fails if the file exists; it
// is created exclusively, so it never replaces one by a race either.
func writeBundle(path string, data []byte, force bool) error {
	flag := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	if !force {
		flag = os.O_WRONLY | os.O_CREATE | os.O_EXCL
	}
	file, err := os.OpenFile(path, flag, 0o644)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s already exists (use --force to replace it)", path)
	}
	if err != nil {
		return fmt.Errorf("creating %s: %w", path, err)
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return file.Close()
}
