package policy

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"circuitbreaker/internal/market"
)

// Estados da auditoria por segunda fonte (T6.1), como gravados na evidencia.
const (
	AuditOK          = "OK"
	AuditDivergent   = "DIVERGENT"
	AuditUnavailable = "UNAVAILABLE"
)

// Verdict e o resultado da politica. REVIEW entra na T3.6.
type Verdict string

const (
	Approve Verdict = "APPROVE"
	Block   Verdict = "BLOCK"
)

// Codigos de motivo estaveis (entram na evidencia; nao renomear).
const (
	CodePolicyUnavailable   = "POLICY_UNAVAILABLE"
	CodeInternalError       = "INTERNAL_ERROR"
	CodeAmountInvalid       = "AMOUNT_INVALID"
	CodeAssetNotAllowed     = "ASSET_NOT_ALLOWED"
	CodeDestinationInvalid  = "DESTINATION_INVALID"
	CodeDestinationNotAllow = "DESTINATION_NOT_ALLOWED"
	CodeDataUnavailable     = "DATA_UNAVAILABLE"
	CodeQuoteMismatch       = "QUOTE_MINT_MISMATCH"
	CodeLimitPerOperation   = "LIMIT_PER_OPERATION_EXCEEDED"
	CodeLimitDaily          = "LIMIT_DAILY_EXCEEDED"
	CodeSpendUnknown        = "SPEND_UNKNOWN"
	CodeAuditUnavailable    = "AUDIT_UNAVAILABLE"
	CodePriceDivergence     = "PRICE_DIVERGENCE"
	// NO_COVERAGE, STALE_DATA, MISSING_TIMESTAMP e FUTURE_TIMESTAMP vem do
	// pacote market.
)

// maxSafeAmount mantem o valor dentro do que a evidencia consegue gravar
// (inteiro seguro de 2^53-1).
const maxSafeAmount = 1<<53 - 1

// Reason e um motivo de recusa.
type Reason struct {
	Code   string
	Detail string
}

// Intent e a intencao ja normalizada (a API da T3.1 produz isto). Amount em
// unidades minimas do ativo.
type Intent struct {
	RequestID   string
	Agent       string
	Symbol      string
	Amount      uint64
	Destination string
}

// Inputs reune tudo que a decisao usa. Falhas entram como erro (QuoteErr,
// SpentErr), nunca como ausencia silenciosa: ausencia e falha.
type Inputs struct {
	Intent        Intent
	Asset         market.Asset
	Quote         *market.Quote
	QuoteErr      error
	DailySpentUSD *big.Rat // ja gasto/aprovado na janela diaria
	SpentErr      error
	// Audit e a conferencia por segunda fonte; so conta se a politica a exige.
	// Nil com a auditoria exigida e falha, nunca "sem restricao".
	Audit *market.Audit
	Now   time.Time
}

// Decision e o resultado completo, com o que e preciso para gravar evidencia.
type Decision struct {
	Verdict   Verdict
	Reasons   []Reason
	Inputs    Inputs
	ValueUSD  *big.Rat // nil quando nao foi possivel valorar
	DecidedAt time.Time
	ExpiresAt *time.Time // so em APPROVE

	PolicyName    string
	PolicyVersion int
	PolicyHash    string

	// Auditoria (T6.1): vazio quando a politica nao a exige ou o preco
	// principal nao pode ser usado.
	AuditStatus        string
	AuditToleranceBps  int64
	AuditDivergenceBps *big.Rat // recalculado aqui, nunca copiado do chamador
}

// Evaluate aplica a politica. Falha fechada: o veredito so e APPROVE se todas
// as regras passaram de forma explicita. Nil, erro, dado ausente ou panico
// viram BLOCK com motivo.
func (p *Policy) Evaluate(in Inputs) (d Decision) {
	d = Decision{Inputs: in, DecidedAt: in.Now.UTC()}
	if p == nil {
		d.Verdict = Block
		d.Reasons = []Reason{{CodePolicyUnavailable, "politica ausente"}}
		return d
	}
	d.PolicyName, d.PolicyVersion, d.PolicyHash = p.Name, p.Version, p.hash
	defer func() {
		if r := recover(); r != nil {
			d.Verdict = Block
			d.ValueUSD = nil
			d.ExpiresAt = nil
			d.Reasons = append(d.Reasons, Reason{CodeInternalError, cleanDetail(fmt.Sprintf("falha interna na avaliacao: %v", r))})
		}
	}()
	p.evaluate(&d)
	if len(d.Reasons) == 0 {
		d.Verdict = Approve
		exp := d.DecidedAt.Add(p.validity)
		d.ExpiresAt = &exp
	} else {
		d.Verdict = Block
	}
	return d
}

func (p *Policy) evaluate(d *Decision) {
	in := d.Inputs
	add := func(code, format string, a ...any) {
		d.Reasons = append(d.Reasons, Reason{code, cleanDetail(fmt.Sprintf(format, a...))})
	}

	// 1. Intencao.
	if in.Intent.Amount == 0 {
		add(CodeAmountInvalid, "quantidade zero")
	} else if in.Intent.Amount > maxSafeAmount {
		add(CodeAmountInvalid, "quantidade acima de %d unidades minimas", int64(maxSafeAmount))
	}
	if !market.ValidPubkey(in.Intent.Destination) {
		add(CodeDestinationInvalid, "destino nao e uma chave publica Solana")
	} else if !p.destSet[in.Intent.Destination] {
		add(CodeDestinationNotAllow, "destino fora da allowlist da politica")
	}
	if !p.assetSet[in.Intent.Symbol] {
		add(CodeAssetNotAllowed, "ativo %q fora da allowlist da politica", in.Intent.Symbol)
	}
	if p.assetSet[in.Intent.Symbol] && in.Asset.Symbol != in.Intent.Symbol {
		add(CodeAssetNotAllowed, "ativo resolvido (%q) diferente do pedido (%q)", in.Asset.Symbol, in.Intent.Symbol)
	}

	// 2. Dado de preco: ausencia ou erro e falha, nunca "sem restricao".
	usable := false
	switch {
	case in.QuoteErr != nil && errors.Is(in.QuoteErr, market.ErrNoCoverage):
		add(market.ReasonNoCoverage, "sem preco para o ativo na Coingecko")
	case in.QuoteErr != nil:
		add(CodeDataUnavailable, "falha ao obter preco: %v", in.QuoteErr)
	case in.Quote == nil:
		add(CodeDataUnavailable, "preco ausente")
	case in.Quote.MainnetMint != in.Asset.MainnetMint:
		add(CodeQuoteMismatch, "preco e de outro mint (%s)", in.Quote.MainnetMint)
	default:
		usable = true
		if v := p.fresh.Check(in.Quote, in.Now); v != nil {
			add(v.Code, "%s", v.Detail)
		}
	}

	// 2b. Segunda fonte: so apertar. Divergencia ou indisponibilidade bloqueiam.
	if usable && p.auditTol != nil {
		p.evaluateAudit(d, add)
	}

	// 3. Valor e limites, sobre o preco que temos.
	if usable && in.Intent.Amount > 0 && in.Intent.Amount <= maxSafeAmount {
		value, err := market.USDValue(in.Intent.Amount, in.Asset.Decimals, in.Quote.PriceUSD)
		if err != nil {
			add(CodeDataUnavailable, "nao foi possivel valorar: %v", err)
		} else {
			d.ValueUSD = value
			if value.Cmp(p.perOp) > 0 {
				add(CodeLimitPerOperation, "valor %s USD acima do limite por operacao %s USD",
					market.FormatUSD(value, 6), market.FormatUSD(p.perOp, 6))
			}
			switch {
			case in.SpentErr != nil:
				add(CodeSpendUnknown, "falha ao obter o gasto do dia: %v", in.SpentErr)
			case in.DailySpentUSD == nil || in.DailySpentUSD.Sign() < 0:
				add(CodeSpendUnknown, "gasto do dia desconhecido")
			default:
				total := new(big.Rat).Add(in.DailySpentUSD, value)
				if total.Cmp(p.daily) > 0 {
					add(CodeLimitDaily, "gasto do dia seria %s USD, limite %s USD",
						market.FormatUSD(total, 6), market.FormatUSD(p.daily, 6))
				}
			}
		}
	} else if in.SpentErr != nil || in.DailySpentUSD == nil {
		add(CodeSpendUnknown, "gasto do dia desconhecido")
	}
}

// evaluateAudit confere o preco principal contra a segunda fonte. A divergencia
// e recalculada dos dois precos: o numero que o chamador trouxe nao entra na conta.
func (p *Policy) evaluateAudit(d *Decision, add func(code, format string, a ...any)) {
	in := d.Inputs
	d.AuditToleranceBps = int64(p.Audit.MaxDivergenceBps)
	unavailable := func(format string, a ...any) {
		d.AuditStatus = AuditUnavailable
		add(CodeAuditUnavailable, format, a...)
	}
	au := in.Audit
	switch {
	case au == nil:
		unavailable("auditoria por segunda fonte nao executada")
		return
	case au.Err != nil:
		unavailable("segunda fonte indisponivel: %v", au.Err)
		return
	case au.Second == nil:
		unavailable("segunda fonte sem preco")
		return
	case au.Second.MainnetMint != in.Asset.MainnetMint:
		unavailable("segunda fonte e de outro mint (%s)", au.Second.MainnetMint)
		return
	case au.Second.Source == in.Quote.Source:
		unavailable("segunda fonte nao e independente da principal (%s)", au.Second.Source)
		return
	}
	div, err := market.DivergenceBps(in.Quote.PriceUSD, au.Second.PriceUSD)
	if err != nil {
		unavailable("nao foi possivel medir a divergencia: %v", err)
		return
	}
	d.AuditDivergenceBps = div
	if div.Cmp(p.auditTol) > 0 {
		d.AuditStatus = AuditDivergent
		add(CodePriceDivergence, "divergencia %s bps entre %s (%s) e %s (%s), tolerancia %d bps",
			market.FormatBps(div), in.Quote.Source, in.Quote.PriceUSD, au.Second.Source, au.Second.PriceUSD, p.Audit.MaxDivergenceBps)
		return
	}
	d.AuditStatus = AuditOK
}

// Authorized diz se a decisao ainda vale para executar em `now`. O executor
// chama isto imediatamente antes de assinar. Decisao que nao e APPROVE,
// sem validade ou vencida nunca autoriza.
func (d *Decision) Authorized(now time.Time) bool {
	if d == nil || d.Verdict != Approve || d.ExpiresAt == nil {
		return false
	}
	return !now.After(*d.ExpiresAt) && !now.Before(d.DecidedAt)
}

// cleanDetail garante texto UTF-8 valido e curto: o detalhe pode carregar
// texto de erro externo, e UTF-8 invalido impediria gravar a evidencia.
func cleanDetail(s string) string {
	s = strings.ToValidUTF8(s, "?")
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "..."
	}
	return s
}
