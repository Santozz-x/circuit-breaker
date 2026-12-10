package analyst

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

// ErrOutput marks an output that failed the parser or the validator.
var ErrOutput = errors.New("analyst: invalid output")

func bad(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrOutput, fmt.Sprintf(format, a...))
}

// ParseAndValidate is the T6.3 gate. The output must be exactly one JSON
// object of the closed shape (no unknown field, no repeated key, no trailing
// data), and every number the model states must be backed by a fact:
//
//   - each finding must cite an (evidence_id, field, value) that is one of the
//     facts, with the same value, character for character;
//   - a number in a note or in the summary must be the value of a finding that
//     cites it.
//
// It is pure: verify runs it again over the stored output.
func ParseAndValidate(output string, facts []Fact) (*Report, error) {
	if len(output) > MaxOutputBytes {
		return nil, bad("output above %d bytes", MaxOutputBytes)
	}
	if !utf8.ValidString(output) {
		return nil, bad("output is not valid UTF-8")
	}
	data := []byte(strings.TrimSpace(output))
	if len(data) == 0 || data[0] != '{' {
		return nil, bad("not a JSON object")
	}
	if err := noDuplicateKeys(data); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var rep Report
	if err := dec.Decode(&rep); err != nil {
		return nil, bad("%v", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, bad("data after the JSON object")
	}
	if rep.Verdict != VerdictNoObjection && rep.Verdict != VerdictBlock {
		return nil, bad("verdict %q is not NO_OBJECTION or BLOCK", clean(rep.Verdict, 40))
	}
	if len(rep.Findings) > maxFindings {
		return nil, bad("more than %d findings", maxFindings)
	}
	if rep.Findings == nil {
		rep.Findings = []Finding{}
	}
	if len(rep.Summary) > maxSummaryLen {
		return nil, bad("summary above %d bytes", maxSummaryLen)
	}

	known := map[Fact]bool{}
	for _, f := range facts {
		known[f] = true
	}
	cited := map[string]bool{}
	for i, f := range rep.Findings {
		if len(f.Note) > maxFieldLen || len(f.EvidenceID) > maxFieldLen || len(f.Field) > maxFieldLen || len(f.Value) > maxFieldLen {
			return nil, bad("finding %d has a field above %d bytes", i, maxFieldLen)
		}
		if f.EvidenceID == "" {
			return nil, bad("finding %d cites no evidence id", i)
		}
		if !known[Fact{f.EvidenceID, f.Field, f.Value}] {
			return nil, bad("finding %d cites %s.%s=%q, which is not a fact", i, clean(f.EvidenceID, 60), clean(f.Field, 60), clean(f.Value, 60))
		}
		cited[f.Value] = true
	}
	for _, text := range append([]string{rep.Summary}, notes(rep.Findings)...) {
		for _, n := range numbers(text) {
			if !cited[n] {
				return nil, bad("the text states the number %q without a finding that cites it", clean(n, 40))
			}
		}
	}
	return &rep, nil
}

func notes(fs []Finding) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = f.Note
	}
	return out
}

var (
	wordRe   = regexp.MustCompile(`[A-Za-z0-9_.:+-]+`)
	numberRe = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
)

// numbers returns the words of a free text that are plain numbers. Ids such as
// cg_call_0001 are words, not numbers.
func numbers(s string) []string {
	var out []string
	for _, w := range wordRe.FindAllString(s, -1) {
		w = strings.Trim(w, ".:+-")
		if numberRe.MatchString(w) {
			out = append(out, w)
		}
	}
	return out
}

// noDuplicateKeys rejects a repeated key at any depth: Go's decoder keeps the
// last one in silence, and a report cannot mean something other than what is
// written.
func noDuplicateKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	var walk func() error
	walk = func() error {
		tok, err := dec.Token()
		if err != nil {
			return bad("not valid JSON")
		}
		d, ok := tok.(json.Delim)
		if !ok {
			return nil
		}
		switch d {
		case '{':
			seen := map[string]bool{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return bad("not valid JSON")
				}
				k, _ := kt.(string)
				if seen[k] {
					return bad("repeated key %q", clean(k, 40))
				}
				seen[k] = true
				if err := walk(); err != nil {
					return err
				}
			}
		case '[':
			for dec.More() {
				if err := walk(); err != nil {
					return err
				}
			}
		}
		if _, err := dec.Token(); err != nil {
			return bad("not valid JSON")
		}
		return nil
	}
	return walk()
}
