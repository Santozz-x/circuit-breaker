package policy

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	destA = "EtL26XkcPoTDtACgA7BYABFXqumUY2eLtxFQSScZDMTM"
	destB = "ad1sdX3pk2Nke8frtqNnjVofpJhqrW2iZcMMZyph6dw"
)

const yamlBase = `
schema_version: 1
name: teste
version: 1
limits:
  per_operation_usd: "50"
  daily_usd: "200"
assets: [SOL, USDC]
destinations: [` + destA + `, ` + destB + `]
data:
  max_age_seconds: 60
  max_future_skew_seconds: 5
authorization:
  validity_seconds: 120
`

func mustPolicy(t *testing.T, y string) *Policy {
	t.Helper()
	p, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("politica de teste invalida: %v", err)
	}
	return p
}

func TestExemploDoRepoCarrega(t *testing.T) {
	p, err := LoadFile("../../config/policy.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "demo" || len(p.Hash()) != 64 {
		t.Fatalf("%+v", p)
	}
}

func TestPoliticaInvalidaFalhaNaSubida(t *testing.T) {
	r := strings.NewReplacer
	casos := map[string]string{
		"campo desconhecido": yamlBase + "extra: 1\n",
		"chave duplicada":    yamlBase + "name: outro\n",
		"dois documentos":    yamlBase + "---\nname: x\n",
		"versao de schema":   r("schema_version: 1", "schema_version: 2").Replace(yamlBase),
		"nome ruim":          r("name: teste", "name: Teste Ruim").Replace(yamlBase),
		"version zero":       r("version: 1\nlimits", "version: 0\nlimits").Replace(yamlBase),
		"limite zero":        r(`per_operation_usd: "50"`, `per_operation_usd: "0"`).Replace(yamlBase),
		"limite texto":       r(`per_operation_usd: "50"`, `per_operation_usd: "abc"`).Replace(yamlBase),
		"limite cientifico":  r(`per_operation_usd: "50"`, `per_operation_usd: "1e3"`).Replace(yamlBase),
		"limite negativo":    r(`per_operation_usd: "50"`, `per_operation_usd: "-5"`).Replace(yamlBase),
		"limite 7 casas":     r(`per_operation_usd: "50"`, `per_operation_usd: "1.1234567"`).Replace(yamlBase),
		"limite vazio":       r(`per_operation_usd: "50"`, `per_operation_usd: ""`).Replace(yamlBase),
		"diario menor":       r(`daily_usd: "200"`, `daily_usd: "49.99"`).Replace(yamlBase),
		"assets vazio":       r("assets: [SOL, USDC]", "assets: []").Replace(yamlBase),
		"asset minusculo":    r("assets: [SOL, USDC]", "assets: [sol]").Replace(yamlBase),
		"asset repetido":     r("assets: [SOL, USDC]", "assets: [SOL, SOL]").Replace(yamlBase),
		"destino invalido":   r(destA, "naoebase58!").Replace(yamlBase),
		"destino repetido":   r(destB, destA).Replace(yamlBase),
		"destinos vazio":     r("destinations: ["+destA+", "+destB+"]", "destinations: []").Replace(yamlBase),
		"idade zero":         r("max_age_seconds: 60", "max_age_seconds: 0").Replace(yamlBase),
		"idade enorme":       r("max_age_seconds: 60", "max_age_seconds: 3601").Replace(yamlBase),
		"skew negativo":      r("max_future_skew_seconds: 5", "max_future_skew_seconds: -1").Replace(yamlBase),
		"validade zero":      r("validity_seconds: 120", "validity_seconds: 0").Replace(yamlBase),
		"yaml quebrado":      "a: [",
		"vazio":              "",
	}
	for nome, y := range casos {
		if _, err := Parse([]byte(y)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: esperava ErrInvalid, veio %v", nome, err)
		}
	}
}

func TestArquivoInexistenteEGrande(t *testing.T) {
	if _, err := LoadFile(filepath.Join(t.TempDir(), "nao-existe.yaml")); !errors.Is(err, ErrInvalid) {
		t.Errorf("inexistente: %v", err)
	}
	big := filepath.Join(t.TempDir(), "grande.yaml")
	if err := os.WriteFile(big, []byte("#"+strings.Repeat("x", 70<<10)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFile(big); !errors.Is(err, ErrInvalid) {
		t.Errorf("grande: %v", err)
	}
}

func TestHashEstavelEmFormatacaoEOrdem(t *testing.T) {
	base := mustPolicy(t, yamlBase).Hash()
	mesmas := map[string]string{
		"comentario":      "# comentario\n" + yamlBase,
		"ordem de lista":  strings.NewReplacer("[SOL, USDC]", "[USDC, SOL]", destA+", "+destB, destB+", "+destA).Replace(yamlBase),
		"limite 50.0":     strings.Replace(yamlBase, `"50"`, `"50.000000"`, 1),
		"estilo de lista": strings.Replace(yamlBase, "assets: [SOL, USDC]", "assets:\n  - SOL\n  - USDC", 1),
	}
	for nome, y := range mesmas {
		if got := mustPolicy(t, y).Hash(); got != base {
			t.Errorf("%s: hash mudou sem mudar o significado", nome)
		}
	}
}

func TestHashMudaComQualquerValorQueDecide(t *testing.T) {
	base := mustPolicy(t, yamlBase).Hash()
	muda := map[string]string{
		"nome":     strings.Replace(yamlBase, "name: teste", "name: outro", 1),
		"versao":   strings.Replace(yamlBase, "version: 1\nlimits", "version: 2\nlimits", 1),
		"por op":   strings.Replace(yamlBase, `"50"`, `"51"`, 1),
		"diario":   strings.Replace(yamlBase, `"200"`, `"201"`, 1),
		"asset":    strings.Replace(yamlBase, "[SOL, USDC]", "[SOL]", 1),
		"destino":  strings.Replace(yamlBase, destB, "11111111111111111111111111111111", 1),
		"idade":    strings.Replace(yamlBase, "max_age_seconds: 60", "max_age_seconds: 61", 1),
		"skew":     strings.Replace(yamlBase, "max_future_skew_seconds: 5", "max_future_skew_seconds: 6", 1),
		"validade": strings.Replace(yamlBase, "validity_seconds: 120", "validity_seconds: 121", 1),
	}
	seen := map[string]string{base: "base"}
	for nome, y := range muda {
		h := mustPolicy(t, y).Hash()
		if prev, dup := seen[h]; dup {
			t.Errorf("%s: mesmo hash de %s", nome, prev)
		}
		seen[h] = nome
	}
}

func TestLimiteSemAspasDecidePeloValor(t *testing.T) {
	// 50 sem aspas e numero YAML; deve ou ser aceito como "50" ou recusado, nunca virar outro valor.
	y := strings.Replace(yamlBase, `"50"`, `50`, 1)
	p, err := Parse([]byte(y))
	if err != nil {
		return
	}
	if p.Limits.PerOperationUSD != "50" {
		t.Fatalf("limite virou %q", p.Limits.PerOperationUSD)
	}
}
