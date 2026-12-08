package policy

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"math/rand"
	"strings"
	"testing"
	"time"

	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/market"
	"circuitbreaker/internal/store"
)

var (
	t0       = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	usdcMain = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	devUSDC  = "Gh9ZwEmdLJ8DscKNTkTqPbNwLNNBjuSzaG9Vp2KGtKJr"
)

// Ativo de teste com 6 casas e preco 1: amount em unidades minimas = micro-USD,
// o que deixa os limites exatos faceis de checar.
func usdc() market.Asset {
	return market.Asset{Symbol: "USDC", DevnetMint: devUSDC, MainnetMint: usdcMain, Decimals: 6}
}

func quoteAt(age time.Duration, price string) *market.Quote {
	st := t0.Add(-age)
	return &market.Quote{Source: market.SourceSimple, MainnetMint: usdcMain, PriceUSD: price,
		SourceTime: &st, ObservedAt: t0, CallID: "cg_test"}
}

func good() Inputs {
	return Inputs{
		Intent:        Intent{RequestID: "req-1", Agent: "agente-a", Symbol: "USDC", Amount: 10_000_000, Destination: destA},
		Asset:         usdc(),
		Quote:         quoteAt(5*time.Second, "1"),
		DailySpentUSD: big.NewRat(0, 1),
		Now:           t0,
	}
}

func codes(d Decision) string {
	var c []string
	for _, r := range d.Reasons {
		c = append(c, r.Code)
	}
	return strings.Join(c, ",")
}

func TestAprova(t *testing.T) {
	p := mustPolicy(t, yamlBase)
	d := p.Evaluate(good())
	if d.Verdict != Approve || len(d.Reasons) != 0 {
		t.Fatalf("%s %v", d.Verdict, d.Reasons)
	}
	if d.ValueUSD == nil || d.ValueUSD.Cmp(big.NewRat(10, 1)) != 0 {
		t.Errorf("valor: %v", d.ValueUSD)
	}
	if d.ExpiresAt == nil || !d.ExpiresAt.Equal(t0.Add(120*time.Second)) {
		t.Errorf("validade: %v", d.ExpiresAt)
	}
	if d.PolicyHash != p.Hash() || d.PolicyName != "teste" || d.PolicyVersion != 1 {
		t.Errorf("politica na decisao: %+v", d)
	}
}

func TestRegras(t *testing.T) {
	p := mustPolicy(t, yamlBase)
	casos := []struct {
		nome string
		mut  func(in *Inputs)
		want string // codigos esperados, na ordem; "" = APPROVE
	}{
		{"limite por operacao exato passa", func(in *Inputs) { in.Intent.Amount = 50_000_000 }, ""},
		{"limite por operacao + 1 micro bloqueia", func(in *Inputs) { in.Intent.Amount = 50_000_001 }, CodeLimitPerOperation},
		{"diario exato passa", func(in *Inputs) { in.Intent.Amount = 50_000_000; in.DailySpentUSD = big.NewRat(150, 1) }, ""},
		{"diario + 1 micro bloqueia", func(in *Inputs) {
			in.Intent.Amount = 50_000_000
			in.DailySpentUSD = new(big.Rat).SetFrac64(150_000_001, 1_000_000)
		}, CodeLimitDaily},
		{"diario e por operacao juntos", func(in *Inputs) { in.Intent.Amount = 60_000_000; in.DailySpentUSD = big.NewRat(150, 1) },
			CodeLimitPerOperation + "," + CodeLimitDaily},
		{"quantidade zero", func(in *Inputs) { in.Intent.Amount = 0 }, CodeAmountInvalid},
		{"quantidade acima do seguro", func(in *Inputs) { in.Intent.Amount = 1 << 53 }, CodeAmountInvalid},
		{"ativo fora da politica", func(in *Inputs) { in.Intent.Symbol = "DOGE"; in.Asset.Symbol = "DOGE" }, CodeAssetNotAllowed},
		{"ativo resolvido diferente do pedido", func(in *Inputs) { in.Asset.Symbol = "SOL" }, CodeAssetNotAllowed},
		{"destino fora da allowlist", func(in *Inputs) { in.Intent.Destination = "11111111111111111111111111111111" }, CodeDestinationNotAllow},
		{"destino nao e chave", func(in *Inputs) { in.Intent.Destination = "xxx" }, CodeDestinationInvalid},
		{"dado com idade exatamente no maximo", func(in *Inputs) { in.Quote = quoteAt(60*time.Second, "1") }, ""},
		{"dado 1 ms alem do maximo", func(in *Inputs) { in.Quote = quoteAt(60*time.Second+time.Millisecond, "1") }, market.ReasonStaleData},
		{"dado sem instante da fonte", func(in *Inputs) { q := quoteAt(0, "1"); q.SourceTime = nil; in.Quote = q }, market.ReasonMissingTimestamp},
		{"dado do futuro", func(in *Inputs) { in.Quote = quoteAt(-6*time.Second, "1") }, market.ReasonFutureTimestamp},
		{"preco de outro mint", func(in *Inputs) {
			q := quoteAt(0, "1")
			q.MainnetMint = "So11111111111111111111111111111111111111112"
			in.Quote = q
		}, CodeQuoteMismatch},
		{"sem cobertura", func(in *Inputs) { in.Quote = nil; in.QuoteErr = fmt.Errorf("x: %w", market.ErrNoCoverage) }, market.ReasonNoCoverage},
	}
	for _, c := range casos {
		in := good()
		c.mut(&in)
		d := p.Evaluate(in)
		want := c.want
		if want == "" {
			if d.Verdict != Approve {
				t.Errorf("%s: esperava APPROVE, veio %s (%s)", c.nome, d.Verdict, codes(d))
			}
			continue
		}
		if d.Verdict != Block || codes(d) != want {
			t.Errorf("%s: esperava BLOCK[%s], veio %s[%s]", c.nome, want, d.Verdict, codes(d))
		}
		if d.ExpiresAt != nil || d.Authorized(t0) {
			t.Errorf("%s: BLOCK nao pode ter validade nem autorizar", c.nome)
		}
	}
}

// ---------- FALHA INJETADA: falha de dado, de gasto e de politica ----------

func TestFalhaInjetadaNuncaAutoriza(t *testing.T) {
	p := mustPolicy(t, yamlBase)
	falhas := map[string]struct {
		pol  *Policy
		mut  func(in *Inputs)
		code string
	}{
		"FALHA INJETADA: politica ausente":   {nil, func(in *Inputs) {}, CodePolicyUnavailable},
		"FALHA INJETADA: Coingecko caiu":     {p, func(in *Inputs) { in.Quote = nil; in.QuoteErr = errors.New("connection refused") }, CodeDataUnavailable},
		"FALHA INJETADA: preco ausente":      {p, func(in *Inputs) { in.Quote = nil }, CodeDataUnavailable},
		"FALHA INJETADA: erro e preco":       {p, func(in *Inputs) { in.QuoteErr = errors.New("parcial") }, CodeDataUnavailable},
		"FALHA INJETADA: gasto do dia":       {p, func(in *Inputs) { in.SpentErr = errors.New("banco fora") }, CodeSpendUnknown},
		"FALHA INJETADA: gasto desconhecido": {p, func(in *Inputs) { in.DailySpentUSD = nil }, CodeSpendUnknown},
		"FALHA INJETADA: gasto negativo":     {p, func(in *Inputs) { in.DailySpentUSD = big.NewRat(-1, 1) }, CodeSpendUnknown},
		"FALHA INJETADA: preco invalido":     {p, func(in *Inputs) { in.Quote = quoteAt(0, "abc") }, CodeDataUnavailable},
		"FALHA INJETADA: relogio zerado":     {p, func(in *Inputs) { in.Now = time.Time{} }, ""},
	}
	for nome, f := range falhas {
		in := good()
		f.mut(&in)
		d := f.pol.Evaluate(in)
		if d.Verdict != Block {
			t.Errorf("%s: veio %s", nome, d.Verdict)
			continue
		}
		if f.code != "" && !strings.Contains(codes(d), f.code) {
			t.Errorf("%s: faltou %s em [%s]", nome, f.code, codes(d))
		}
		if d.Authorized(t0) {
			t.Errorf("%s: autorizou", nome)
		}
		// Toda recusa vira registro de evidencia valido.
		rec, err := d.Record("dec-"+strings.ReplaceAll(nome, " ", "_"), "")
		if err != nil {
			t.Errorf("%s: recusa sem registro: %v", nome, err)
		} else if err := rec.Verify(); err != nil {
			t.Errorf("%s: %v", nome, err)
		}
	}
}

func TestFalhaInjetadaPanicoViraBlock(t *testing.T) {
	// Politica sem validar (campos internos nulos) faz a avaliacao entrar em panico.
	d := (&Policy{assetSet: map[string]bool{"USDC": true}, destSet: map[string]bool{destA: true}}).Evaluate(good())
	if d.Verdict != Block || !strings.Contains(codes(d), CodeInternalError) {
		t.Fatalf("esperava BLOCK com INTERNAL_ERROR, veio %s [%s]", d.Verdict, codes(d))
	}
	if d.Authorized(t0) || d.ExpiresAt != nil || d.ValueUSD != nil {
		t.Error("decisao com panico nao pode autorizar")
	}
}

// Propriedade: sob milhares de entradas aleatorias, APPROVE so aparece com todas
// as entradas validas e todas as regras checadas.
func TestPropriedadeApproveSoComTudoValido(t *testing.T) {
	p := mustPolicy(t, yamlBase)
	rng := rand.New(rand.NewSource(20261208))
	dests := []string{destA, destB, "11111111111111111111111111111111", "", "lixo"}
	syms := []string{"USDC", "SOL", "DOGE", ""}
	approves := 0
	for i := 0; i < 30000; i++ {
		in := good()
		if rng.Intn(4) == 0 {
			in.Intent.Amount = []uint64{0, 1, 49_999_999, 50_000_000, 50_000_001, 1 << 53, ^uint64(0)}[rng.Intn(7)]
		}
		if rng.Intn(4) == 0 {
			in.Intent.Destination = dests[rng.Intn(len(dests))]
		}
		if rng.Intn(4) == 0 {
			in.Intent.Symbol = syms[rng.Intn(len(syms))]
		}
		if rng.Intn(4) == 0 {
			in.Asset.Symbol = syms[rng.Intn(len(syms))]
		}
		switch rng.Intn(8) {
		case 0:
			in.Quote = nil
		case 1:
			in.QuoteErr = errors.New("x")
		case 2:
			in.Quote = quoteAt(time.Duration(rng.Intn(200))*time.Second-20*time.Second, "1")
		case 3:
			q := quoteAt(0, "1")
			q.SourceTime = nil
			in.Quote = q
		case 4:
			in.Quote = quoteAt(0, []string{"0", "-1", "", "x", "1.5", "0.5"}[rng.Intn(6)])
		}
		switch rng.Intn(6) {
		case 0:
			in.DailySpentUSD = nil
		case 1:
			in.SpentErr = errors.New("x")
		case 2:
			in.DailySpentUSD = big.NewRat(int64(rng.Intn(260)), 1)
		}
		d := p.Evaluate(in)
		if d.Verdict == Block {
			if d.Authorized(t0) {
				t.Fatalf("BLOCK autorizou: %+v", in)
			}
			continue
		}
		approves++
		okAmount := in.Intent.Amount > 0 && in.Intent.Amount <= maxSafeAmount
		okQuote := in.Quote != nil && in.QuoteErr == nil && in.Quote.MainnetMint == usdcMain &&
			in.Quote.SourceTime != nil && p.fresh.Check(in.Quote, in.Now) == nil
		okSpent := in.SpentErr == nil && in.DailySpentUSD != nil && in.DailySpentUSD.Sign() >= 0
		// O motor confia no Asset que o chamador resolveu na allowlist de ativos;
		// ele confere que o simbolo bate com o pedido e esta na politica.
		okNames := in.Intent.Symbol == in.Asset.Symbol && (in.Intent.Symbol == "USDC" || in.Intent.Symbol == "SOL") &&
			(in.Intent.Destination == destA || in.Intent.Destination == destB)
		if !(okAmount && okQuote && okSpent && okNames) || len(d.Reasons) != 0 || d.ValueUSD == nil || d.ExpiresAt == nil {
			t.Fatalf("APPROVE indevido: %+v -> %+v", in, d)
		}
		if d.ValueUSD.Cmp(big.NewRat(50, 1)) > 0 ||
			new(big.Rat).Add(in.DailySpentUSD, d.ValueUSD).Cmp(big.NewRat(200, 1)) > 0 {
			t.Fatalf("APPROVE acima do limite: %v + %v", in.DailySpentUSD, d.ValueUSD)
		}
	}
	if approves < 500 {
		t.Fatalf("o gerador quase nao aprova (%d); a propriedade ficou fraca", approves)
	}
	t.Logf("%d aprovacoes verificadas em 30000 entradas", approves)
}

// ---------- validade da autorizacao ----------

func TestAutorizacaoVenceNaFronteira(t *testing.T) {
	p := mustPolicy(t, yamlBase)
	d := p.Evaluate(good())
	casos := []struct {
		at   time.Time
		want bool
	}{
		{t0, true},
		{t0.Add(120 * time.Second), true}, // exatamente na validade
		{t0.Add(120*time.Second + time.Millisecond), false},
		{t0.Add(-time.Millisecond), false}, // antes de ser decidida
	}
	for _, c := range casos {
		if got := d.Authorized(c.at); got != c.want {
			t.Errorf("em %v: got %v, want %v", c.at.Sub(t0), got, c.want)
		}
	}
	var nilD *Decision
	if nilD.Authorized(t0) || (&Decision{Verdict: Approve}).Authorized(t0) {
		t.Error("decisao nula ou sem validade nao pode autorizar")
	}
}

// ---------- evidencia ----------

func TestRegistroDaDecisao(t *testing.T) {
	p := mustPolicy(t, yamlBase)
	d := p.Evaluate(good())
	rec, err := d.Record("dec-1", "")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := rec.MarshalCanonical()
	if _, err := evidence.ParseAndVerify(data); err != nil {
		t.Fatal(err)
	}
	b := rec.Body
	asset := b["asset"].(map[string]any)
	if asset["execution_network"] != "devnet" || asset["valuation_network"] != "mainnet" || asset["mainnet_mint"] != usdcMain {
		t.Errorf("rotulos de rede: %+v", asset)
	}
	pol := b["policy"].(map[string]any)
	if pol["hash"] != p.Hash() || pol["version"] != int64(1) {
		t.Errorf("politica no registro: %+v", pol)
	}
	val := b["valuation"].(map[string]any)
	if val["value_usd"] != "10.000000" || val["price_usd"] != "1" || val["quote_call_id"] != "cg_test" {
		t.Errorf("valoracao: %+v", val)
	}
	if b["verdict"] != "APPROVE" || b["expires_at"] != "2026-12-08T12:02:00.000Z" {
		t.Errorf("veredito/validade: %v %v", b["verdict"], b["expires_at"])
	}
}

// Se a evidencia nao puder ser gravada, a decisao nao pode seguir: o erro sobe.
func TestTextoInvalidoNaoVirouEvidenciaSilenciosa(t *testing.T) {
	in := good()
	in.Intent.Agent = "agente\xff"
	d := mustPolicy(t, yamlBase).Evaluate(in)
	if _, err := d.Record("dec-x", ""); !errors.Is(err, evidence.ErrInvalidUTF8) {
		t.Fatalf("esperava ErrInvalidUTF8, veio %v", err)
	}
}

func TestDetalheDeErroExternoEhSaneado(t *testing.T) {
	in := good()
	in.Quote, in.QuoteErr = nil, errors.New("corpo cortado "+string([]byte{0xe2, 0x82})+strings.Repeat("x", 500))
	d := mustPolicy(t, yamlBase).Evaluate(in)
	if _, err := d.Record("dec-y", ""); err != nil {
		t.Fatalf("detalhe com UTF-8 invalido derrubou a evidencia: %v", err)
	}
	if len([]rune(d.Reasons[0].Detail)) > 304 {
		t.Errorf("detalhe longo demais: %d", len([]rune(d.Reasons[0].Detail)))
	}
}

func TestRegistrarPoliticaGravaMudanca(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	p1 := mustPolicy(t, yamlBase)

	if ch, err := Register(ctx, st, p1, "pol-1", t0); err != nil || !ch {
		t.Fatalf("primeira: %v %v", ch, err)
	}
	if ch, err := Register(ctx, st, p1, "pol-2", t0); err != nil || ch {
		t.Fatalf("mesma politica nao deve gravar de novo: %v %v", ch, err)
	}
	p2 := mustPolicy(t, strings.Replace(yamlBase, `"50"`, `"60"`, 1))
	if ch, err := Register(ctx, st, p2, "pol-3", t0.Add(time.Hour)); err != nil || !ch {
		t.Fatalf("mudanca: %v %v", ch, err)
	}
	last, err := st.LastEvidenceOfType(ctx, TypePolicyChange)
	if err != nil {
		t.Fatal(err)
	}
	pol := last.Body["policy"].(map[string]any)
	if last.ID != "pol-3" || pol["hash"] != p2.Hash() || last.Body["previous_policy_hash"] != p1.Hash() {
		t.Errorf("registro da mudanca: %+v", last)
	}
	all, _ := st.ListEvidence(ctx)
	if len(all) != 2 {
		t.Errorf("esperava 2 registros, vieram %d", len(all))
	}
}
