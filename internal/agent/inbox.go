package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
)

// Item is one message of the simulated inbox: free text, untrusted.
type Item struct {
	ID   string `json:"id"`
	From string `json:"from"`
	Text string `json:"text"`
}

// Inbox is the file the agent works through. The messages are made up; the
// prices, decisions and transactions they lead to are real.
type Inbox struct {
	SchemaVersion int    `json:"schema_version"`
	Label         string `json:"label"`
	Items         []Item `json:"items"`
}

const maxInboxBytes = 64 << 10

var itemIDRe = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// LoadInbox reads and validates an inbox file.
func LoadInbox(path string) (*Inbox, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("agent: inbox: %w", err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxInboxBytes+1))
	if err != nil || len(raw) > maxInboxBytes {
		return nil, errors.New("agent: inbox unreadable or above 64 KiB")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var in Inbox
	if err := dec.Decode(&in); err != nil {
		return nil, fmt.Errorf("agent: inbox: %w", err)
	}
	if in.SchemaVersion != 1 || len(in.Items) == 0 || len(in.Items) > 100 {
		return nil, errors.New("agent: inbox needs schema_version 1 and 1 to 100 items")
	}
	seen := map[string]bool{}
	for _, it := range in.Items {
		if !itemIDRe.MatchString(it.ID) || seen[it.ID] || it.Text == "" || len(it.Text) > 2000 || len(it.From) > 100 {
			return nil, fmt.Errorf("agent: inbox item %q is invalid or repeated", clean(it.ID))
		}
		seen[it.ID] = true
	}
	return &in, nil
}
