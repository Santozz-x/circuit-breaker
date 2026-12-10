// Package gateway is the entry point: it authenticates the agent, validates
// the request with a strict schema, applies the policy and records the
// decision as evidence. It never executes anything: signing belongs to another
// process (T5).
package gateway

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"

	"gopkg.in/yaml.v3"
)

// ErrAgentsInvalid: the agent registry is invalid. The start must fail.
var ErrAgentsInvalid = errors.New("gateway: invalid agent registry")

const tokenPrefix = "cbt_"

var (
	agentIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	hashRe    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type agentsFile struct {
	SchemaVersion int `yaml:"schema_version"`
	Agents        []struct {
		ID          string `yaml:"id"`
		TokenSHA256 string `yaml:"token_sha256"`
	} `yaml:"agents"`
}

type agent struct {
	id   string
	hash [32]byte
}

// Agents is the registry. It stores only the token hash, never the token.
type Agents struct{ list []agent }

// LoadAgents reads and validates the registry file.
func LoadAgents(path string) (*Agents, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAgentsInvalid, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 64<<10+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAgentsInvalid, err)
	}
	if len(data) > 64<<10 {
		return nil, fmt.Errorf("%w: file too large", ErrAgentsInvalid)
	}
	return ParseAgents(data)
}

// ParseAgents validates in strict mode (unknown field, duplicate key,
// repeated id, malformed hash).
func ParseAgents(data []byte) (*Agents, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var f agentsFile
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAgentsInvalid, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: only one YAML document is allowed", ErrAgentsInvalid)
	}
	if f.SchemaVersion != 1 {
		return nil, fmt.Errorf("%w: schema_version %d not supported", ErrAgentsInvalid, f.SchemaVersion)
	}
	if len(f.Agents) == 0 {
		return nil, fmt.Errorf("%w: no agents", ErrAgentsInvalid)
	}
	a := &Agents{}
	seenID, seenHash := map[string]bool{}, map[string]bool{}
	for i, e := range f.Agents {
		if !agentIDRe.MatchString(e.ID) {
			return nil, fmt.Errorf("%w: agent %d: id must match [a-z0-9][a-z0-9-]{0,31}", ErrAgentsInvalid, i)
		}
		if !hashRe.MatchString(e.TokenSHA256) {
			return nil, fmt.Errorf("%w: agent %q: token_sha256 must be 64 lowercase hex characters (store the hash, never the token)", ErrAgentsInvalid, e.ID)
		}
		if seenID[e.ID] {
			return nil, fmt.Errorf("%w: id %q repeated", ErrAgentsInvalid, e.ID)
		}
		if seenHash[e.TokenSHA256] {
			return nil, fmt.Errorf("%w: agent %q: token hash repeated", ErrAgentsInvalid, e.ID)
		}
		seenID[e.ID], seenHash[e.TokenSHA256] = true, true
		raw, _ := hex.DecodeString(e.TokenSHA256)
		var ag agent
		ag.id = e.ID
		copy(ag.hash[:], raw)
		a.list = append(a.list, ag)
	}
	return a, nil
}

// Authenticate returns the agent that owns the token. The comparison walks all
// agents in constant time: the response time does not reveal how many bytes of
// the hash matched or which agent was nearly found.
func (a *Agents) Authenticate(token string) (string, bool) {
	if a == nil || token == "" || len(token) > 256 {
		return "", false
	}
	h := sha256.Sum256([]byte(token))
	found := ""
	match := 0
	for _, ag := range a.list {
		eq := subtle.ConstantTimeCompare(h[:], ag.hash[:])
		match |= eq
		if eq == 1 {
			found = ag.id
		}
	}
	return found, match == 1
}

// HashToken returns the SHA-256 (hex) of the token. Tokens have 256 bits of
// entropy, so a fast hash is enough (there is no human password to guess).
func HashToken(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// GenerateToken creates a new token (256 random bits) and the hash that goes
// into the registry. The token only exists on the screen of whoever generated it.
func GenerateToken() (token, hash string, err error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", err
	}
	token = tokenPrefix + hex.EncodeToString(b[:])
	return token, HashToken(token), nil
}
