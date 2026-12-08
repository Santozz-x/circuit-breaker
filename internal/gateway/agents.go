// Package gateway e a porta de entrada: autentica o agente, valida a
// solicitacao com schema estrito, aplica a politica e grava a decisao como
// evidencia. Ele nunca executa nada: quem assina e outro processo (T5).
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

// ErrAgentsInvalid: o cadastro de agentes e invalido. A subida deve falhar.
var ErrAgentsInvalid = errors.New("gateway: cadastro de agentes invalido")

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

// Agents e o cadastro. Guarda so o hash do token, nunca o token.
type Agents struct{ list []agent }

// LoadAgents le e valida o arquivo de cadastro.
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
		return nil, fmt.Errorf("%w: arquivo grande demais", ErrAgentsInvalid)
	}
	return ParseAgents(data)
}

// ParseAgents valida em modo estrito (campo desconhecido, chave duplicada,
// id repetido, hash mal formado).
func ParseAgents(data []byte) (*Agents, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var f agentsFile
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAgentsInvalid, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: so um documento YAML e permitido", ErrAgentsInvalid)
	}
	if f.SchemaVersion != 1 {
		return nil, fmt.Errorf("%w: schema_version %d nao suportada", ErrAgentsInvalid, f.SchemaVersion)
	}
	if len(f.Agents) == 0 {
		return nil, fmt.Errorf("%w: nenhum agente", ErrAgentsInvalid)
	}
	a := &Agents{}
	seenID, seenHash := map[string]bool{}, map[string]bool{}
	for i, e := range f.Agents {
		if !agentIDRe.MatchString(e.ID) {
			return nil, fmt.Errorf("%w: agente %d: id deve casar [a-z0-9][a-z0-9-]{0,31}", ErrAgentsInvalid, i)
		}
		if !hashRe.MatchString(e.TokenSHA256) {
			return nil, fmt.Errorf("%w: agente %q: token_sha256 deve ter 64 hex minusculos (guarde o hash, nunca o token)", ErrAgentsInvalid, e.ID)
		}
		if seenID[e.ID] {
			return nil, fmt.Errorf("%w: id %q repetido", ErrAgentsInvalid, e.ID)
		}
		if seenHash[e.TokenSHA256] {
			return nil, fmt.Errorf("%w: agente %q: hash de token repetido", ErrAgentsInvalid, e.ID)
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

// Authenticate devolve o agente dono do token. A comparacao percorre todos os
// agentes em tempo constante: o tempo de resposta nao diz quantos bytes do
// hash bateram nem qual agente foi quase achado.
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

// HashToken devolve o SHA-256 (hex) do token. Tokens tem 256 bits de entropia,
// entao um hash rapido basta (nao ha senha humana para adivinhar).
func HashToken(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// GenerateToken cria um token novo (256 bits aleatorios) e o hash que vai no
// cadastro. O token so existe na tela de quem o gerou.
func GenerateToken() (token, hash string, err error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", err
	}
	token = tokenPrefix + hex.EncodeToString(b[:])
	return token, HashToken(token), nil
}
