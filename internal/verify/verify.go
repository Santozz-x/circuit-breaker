// Package verify confere uma decisao de ponta a ponta, sem confiar em quem a
// gravou: o hash do registro, o corpo bruto da Coingecko, os numeros refeitos
// a partir dele, a politica registrada e a ancora na Solana (assinatura
// criptografica incluida).
package verify

import (
	"context"
	"errors"
	"fmt"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"
	"github.com/solana-foundation/solana-go/v2/programs/memo"

	"circuitbreaker/internal/anchor"
	"circuitbreaker/internal/coingecko"
	"circuitbreaker/internal/evidence"
	"circuitbreaker/internal/market"
	"circuitbreaker/internal/store"
)

// Status de uma checagem.
type Status string

const (
	OK      Status = "OK"
	Fail    Status = "FAIL"
	Missing Status = "MISSING" // falta um artefato ou a rede nao respondeu
	Skip    Status = "SKIP"    // pulada de proposito (modo offline)
	NA      Status = "N/A"     // nao se aplica a este tipo de registro
)

// Check e uma checagem com o motivo em texto.
type Check struct {
	Name   string
	Status Status
	Detail string
}

// Verdict e o resultado geral.
type Verdict string

const (
	Verified        Verdict = "VERIFIED"
	VerifiedOffline Verdict = "VERIFIED_OFFLINE"
	Incomplete      Verdict = "INCOMPLETE"
	Failed          Verdict = "FAILED"
)

// Report e o resultado de verificar um registro.
type Report struct {
	ID     string
	Checks []Check
}

// Verdict resume: qualquer FAIL reprova; faltando artefato fica incompleto; so
// pulado por escolha (offline) e VERIFIED_OFFLINE; senao VERIFIED.
func (r Report) Verdict() Verdict {
	v := Verified
	for _, c := range r.Checks {
		switch c.Status {
		case Fail:
			return Failed
		case Missing:
			v = Incomplete
		case Skip:
			if v == Verified {
				v = VerifiedOffline
			}
		}
	}
	return v
}

// Store e o que a verificacao le do armazenamento.
type Store interface {
	GetEvidenceBytes(ctx context.Context, id string) ([]byte, error)
	GetCall(ctx context.Context, id string) (*coingecko.CallRecord, error)
	ListEvidenceByTypeSince(ctx context.Context, typ string, since time.Time) ([]*evidence.Record, error)
}

// Options: Chain nil significa offline. Signer e a chave publica que DEVE ter
// assinado a ancora (vem da configuracao, nunca do proprio registro).
type Options struct {
	Chain  anchor.Chain
	Signer solana.PublicKey
}

type run struct {
	rep *Report
}

func (r *run) add(name string, st Status, format string, a ...any) {
	r.rep.Checks = append(r.rep.Checks, Check{name, st, fmt.Sprintf(format, a...)})
}

// Verify confere o registro `id`.
func Verify(ctx context.Context, st Store, id string, opt Options) Report {
	rep := Report{ID: id}
	r := &run{rep: &rep}

	data, err := st.GetEvidenceBytes(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			r.add("record_exists", Fail, "nao ha registro com o id %q", id)
		} else {
			r.add("record_exists", Missing, "falha ao ler o registro: %v", err)
		}
		return rep
	}
	rec, err := evidence.Parse(data)
	if err != nil {
		r.add("record_hash", Fail, "registro invalido ou fora da forma canonica: %v", err)
		return rep
	}
	if err := rec.Verify(); err != nil {
		r.add("record_hash", Fail, "o hash gravado nao e o hash do conteudo (registro adulterado)")
		return rep
	}
	r.add("record_hash", OK, "sha256 %s", rec.Hash)

	if rec.Type == "decision" {
		r.checkDecision(ctx, st, rec)
		r.checkAudit(ctx, st, rec)
	}
	if rec.Type == "decision" || rec.Type == "policy_change" {
		r.checkAnchor(ctx, st, rec, opt)
	}
	return rep
}

func m(v any) map[string]any { x, _ := v.(map[string]any); return x }
func str(v any) string       { s, _ := v.(string); return s }

func (r *run) checkDecision(ctx context.Context, st Store, rec *evidence.Record) {
	b := rec.Body
	verdict := str(b["verdict"])
	reasons, _ := b["reasons"].([]any)
	val := m(b["valuation"])

	// Estrutura: APPROVE nao tem motivo de recusa e tem validade e valor; BLOCK tem motivo e nao tem validade.
	switch verdict {
	case "APPROVE":
		if len(reasons) != 0 || b["expires_at"] == nil || val == nil || str(val["value_usd"]) == "" {
			r.add("verdict_consistent", Fail, "APPROVE com motivos de recusa, sem validade ou sem valoracao")
		} else {
			r.add("verdict_consistent", OK, "APPROVE sem motivos, com validade e valor")
		}
	case "BLOCK":
		if len(reasons) == 0 || b["expires_at"] != nil {
			r.add("verdict_consistent", Fail, "BLOCK sem motivo ou com validade")
		} else {
			r.add("verdict_consistent", OK, "BLOCK com %d motivo(s) e sem validade", len(reasons))
		}
	default:
		r.add("verdict_consistent", Fail, "veredito desconhecido")
	}

	// Politica: a decisao so vale sob uma politica que foi registrada.
	pol := m(b["policy"])
	found := false
	if recs, err := st.ListEvidenceByTypeSince(ctx, "policy_change", time.Time{}); err != nil {
		r.add("policy_registered", Missing, "falha ao listar politicas: %v", err)
	} else {
		for _, pc := range recs {
			if str(m(pc.Body["policy"])["hash"]) == str(pol["hash"]) && str(pol["hash"]) != "" {
				found = true
			}
		}
		if found {
			r.add("policy_registered", OK, "politica %s v%v hash %.12s registrada", str(pol["name"]), pol["version"], str(pol["hash"]))
		} else {
			r.add("policy_registered", Fail, "decisao sob uma politica que nunca foi registrada")
		}
	}

	callID := str(val["quote_call_id"])
	if val == nil || callID == "" {
		r.add("quote_raw", NA, "decisao sem preco (falha de dado ou ativo sem cobertura)")
		return
	}
	call, err := st.GetCall(ctx, callID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		r.add("quote_raw", Fail, "a decisao aponta para a chamada %s, que nao esta guardada", callID)
		return
	case err != nil:
		r.add("quote_raw", Fail, "corpo bruto da chamada %s nao confere com o hash guardado: %v", callID, err)
		return
	}
	r.add("quote_raw", OK, "chamada %s: HTTP %d, %d bytes, sha256 %.12s", call.ID, call.Status, len(call.Body), call.BodySHA256)

	asset := m(b["asset"])
	q, err := market.ParseSimple(call, str(asset["mainnet_mint"]))
	if err != nil {
		r.add("quote_matches_raw", Fail, "o corpo bruto nao produz o preco registrado: %v", err)
		return
	}
	switch {
	case q.PriceUSD != str(val["price_usd"]):
		r.add("quote_matches_raw", Fail, "preco registrado %q, mas o corpo bruto diz %q", str(val["price_usd"]), q.PriceUSD)
	case q.SourceTime != nil && q.SourceTime.UTC().Format(timeLayout) != str(val["source_time"]):
		r.add("quote_matches_raw", Fail, "instante da fonte registrado %q, corpo bruto diz %s", str(val["source_time"]), q.SourceTime.UTC().Format(timeLayout))
	default:
		r.add("quote_matches_raw", OK, "preco %s USD e instante da fonte conferem com o corpo bruto", q.PriceUSD)
	}

	if verdict == "APPROVE" || str(val["value_usd"]) != "" {
		in := m(b["intent"])
		amt, _ := in["amount_base_units"].(interface{ Int64() (int64, error) })
		dec, _ := asset["decimals"].(interface{ Int64() (int64, error) })
		if amt == nil || dec == nil {
			r.add("value_recomputed", Fail, "quantidade ou decimais ausentes")
			return
		}
		a, e1 := amt.Int64()
		d, e2 := dec.Int64()
		if e1 != nil || e2 != nil || a < 0 {
			r.add("value_recomputed", Fail, "quantidade ou decimais invalidos")
			return
		}
		v, err := market.USDValue(uint64(a), int(d), q.PriceUSD)
		if err != nil {
			r.add("value_recomputed", Fail, "nao foi possivel recalcular: %v", err)
			return
		}
		if got := market.FormatUSD(v, 6); got != str(val["value_usd"]) {
			r.add("value_recomputed", Fail, "valor registrado %s USD, recalculado %s USD", str(val["value_usd"]), got)
		} else {
			r.add("value_recomputed", OK, "%d unidades x %s = %s USD", a, q.PriceUSD, got)
		}
	}
}

const timeLayout = "2006-01-02T15:04:05.000Z"

func (r *run) checkAnchor(ctx context.Context, st Store, rec *evidence.Record, opt Options) {
	data, err := st.GetEvidenceBytes(ctx, anchor.AnchorID(rec.ID))
	if errors.Is(err, store.ErrNotFound) {
		r.add("anchor_record", Missing, "registro ainda nao ancorado na Solana")
		return
	}
	if err != nil {
		r.add("anchor_record", Missing, "falha ao ler a ancora: %v", err)
		return
	}
	anc, err := evidence.ParseAndVerify(data)
	if err != nil {
		r.add("anchor_record", Fail, "registro de ancora invalido ou adulterado: %v", err)
		return
	}
	r.add("anchor_record", OK, "ancora %s", anc.ID)

	want, err := anchor.MemoText(rec.Hash, rec.ID)
	switch {
	case err != nil:
		r.add("anchor_binds_record", Fail, "nao ha memo valido para este registro: %v", err)
		return
	case str(anc.Body["anchored_hash"]) != rec.Hash || str(anc.Body["anchored_id"]) != rec.ID || str(anc.Body["memo"]) != want:
		r.add("anchor_binds_record", Fail, "o registro mudou depois de ancorado: a ancora aponta para outro hash")
		return
	default:
		r.add("anchor_binds_record", OK, "memo %s", want)
	}

	if opt.Signer.IsZero() {
		r.add("anchor_signer", Skip, "chave esperada do gateway nao informada")
	} else if str(anc.Body["signer"]) != opt.Signer.String() {
		r.add("anchor_signer", Fail, "a ancora diz ter sido assinada por outra chave que a esperada")
	} else {
		r.add("anchor_signer", OK, "assinante esperado %s", opt.Signer)
	}

	if opt.Chain == nil {
		for _, n := range []string{"chain_tx_succeeded", "chain_signature_valid", "chain_signer", "chain_memo", "chain_slot"} {
			r.add(n, Skip, "modo offline")
		}
		return
	}
	if opt.Signer.IsZero() {
		r.add("chain_signer", Fail, "para conferir a rede e preciso informar a chave publica esperada do gateway")
		return
	}
	sig, err := solana.SignatureFromBase58(str(anc.Body["signature"]))
	if err != nil {
		r.add("chain_tx_succeeded", Fail, "assinatura da ancora invalida")
		return
	}
	info, err := opt.Chain.Transaction(ctx, sig)
	if errors.Is(err, anchor.ErrTxNotFound) {
		r.add("chain_tx_succeeded", Fail, "a ancora cita uma transacao que a rede nao conhece")
		return
	}
	if err != nil {
		r.add("chain_tx_succeeded", Missing, "nao foi possivel consultar a rede: %v", err)
		return
	}
	if info == nil || info.Tx == nil {
		r.add("chain_tx_succeeded", Fail, "a rede devolveu a transacao sem conteudo")
		return
	}
	if info.Err != nil {
		r.add("chain_tx_succeeded", Fail, "a transacao falhou na rede: %v", info.Err)
	} else {
		when := ""
		if info.BlockTime != nil {
			when = " em " + info.BlockTime.Format(time.RFC3339)
		}
		r.add("chain_tx_succeeded", OK, "slot %d%s", info.Slot, when)
	}

	if len(info.Tx.Signatures) == 0 || info.Tx.Signatures[0] != sig {
		r.add("chain_signature_valid", Fail, "a primeira assinatura da transacao nao e a citada")
	} else if err := info.Tx.VerifySignatures(); err != nil {
		r.add("chain_signature_valid", Fail, "assinatura criptografica invalida: %v", err)
	} else {
		r.add("chain_signature_valid", OK, "ed25519 confere sobre a mensagem da transacao")
	}

	if !info.Tx.IsSigner(opt.Signer) {
		r.add("chain_signer", Fail, "a transacao nao foi assinada pela chave esperada do gateway")
	} else {
		r.add("chain_signer", OK, "assinada por %s", opt.Signer)
	}

	memoOK := false
	keys := info.Tx.Message.AccountKeys
	for _, ix := range info.Tx.Message.Instructions {
		if int(ix.ProgramIDIndex) < len(keys) && keys[ix.ProgramIDIndex].Equals(memo.ProgramID) && string(ix.Data) == want {
			memoOK = true
		}
	}
	if memoOK {
		r.add("chain_memo", OK, "o Memo on-chain e exatamente %s", want)
	} else {
		r.add("chain_memo", Fail, "nenhum Memo da transacao tem o texto esperado para este hash")
	}

	if s, _ := anc.Body["slot"].(interface{ Int64() (int64, error) }); s != nil {
		if n, err := s.Int64(); err == nil && uint64(n) == info.Slot {
			r.add("chain_slot", OK, "slot %d", info.Slot)
		} else {
			r.add("chain_slot", Fail, "slot da ancora difere do slot da rede (%d)", info.Slot)
		}
	} else {
		r.add("chain_slot", Fail, "slot ausente na ancora")
	}
}
