# Ancora na Solana e verify

Uma decisao so vale como evidencia se quem nao confia em nos consegue conferi-la. A ancora prende o hash da decisao a um bloco da Solana; o `verify` refaz todas as contas.

## Ancora (T2.4)

Cada `decision` e cada `policy_change` ganha uma transacao com **uma instrucao do programa Memo**, assinada pela carteira do gateway:

```
scb1:<sha256 do registro, 64 hex>:<id do registro>
```

- Prefixo `scb1` = versao 1 do formato. O id segue `^[A-Za-z0-9][A-Za-z0-9._-]{0,199}$`.
- So depois que a rede devolve `confirmed` ou `finalized` grava-se o registro `anchor` (`anc_<id>`) com assinatura, slot, assinante, programa e cluster. Sem confirmacao nao ha afirmacao: o registro de ancora nao existe.
- Idempotente: se ja existe `anc_<id>`, nada e enviado. Registros `anchor` nao sao ancorados.
- O que vai para a cadeia (publica): hash, id da decisao (que contem o id do agente e o `request_id`) e a chave publica do gateway. **Nao** vai valor, destino, preco nem politica.

Quem ancora:

```bash
set -a; . ./.env; set +a
go run ./cmd/cbctl anchor          # ancora o que falta e para no primeiro erro
CB_ANCHOR=1 make run               # ou: o gateway ancora em segundo plano a cada 10 s
```

`CB_ANCHOR=1` exige `SOLANA_RPC_URL` (https), `GATEWAY_KEYPAIR_PATH` (permissao 600, senao recusa) e `CB_ANCHOR_PUBKEY` (o keypair carregado tem que ser essa chave, senao o gateway nem sobe). Rede fora nao derruba o gateway: a decisao ja esta gravada e a ancora e refeita na volta seguinte.

A URL do RPC pode carregar a chave do provedor: nunca e impressa, logada ou gravada, e some das mensagens de erro. O cliente nao segue redirect.

## Verify (T2.5/T2.6)

```bash
go run ./cmd/cbctl verify <id> [--offline]
```

`CB_ANCHOR_PUBKEY` e obrigatoria: a chave publica que **deve** ter assinado as ancoras e a raiz de confianca e vem da sua configuracao, nunca do proprio registro.

| Checagem | O que prova |
|---|---|
| `record_hash` | os bytes gravados sao canonicos e batem com o SHA-256 |
| `verdict_consistent` | APPROVE sem motivo, com validade e valor; BLOCK com motivo e sem validade |
| `policy_registered` | a politica da decisao foi registrada antes (hash) |
| `quote_raw` | a chamada bruta da Coingecko existe e o corpo bate com o SHA-256 guardado |
| `quote_matches_raw` | o preco e o instante da fonte registrados saem do corpo bruto |
| `value_recomputed` | quantidade x preco refeito com aritmetica exata e igual ao valor registrado |
| `audit_policy` | com auditoria: a tolerancia gravada e a da politica registrada; APPROVE sem auditoria numa politica que a exige reprova (N/A sem auditoria) |
| `audit_consistent` | status da auditoria coerente com o veredito e os motivos |
| `audit_raw` | a chamada da segunda fonte existe e o corpo bate com o SHA-256 guardado |
| `audit_matches_raw` | o segundo preco registrado sai do corpo bruto |
| `audit_recomputed` | divergencia e status refeitos dos dois precos e da tolerancia |
| `anchor_record` | existe `anc_<id>` integro |
| `anchor_binds_record` | hash, id e memo da ancora sao os deste registro |
| `anchor_signer` | a ancora diz ter sido assinada pela chave esperada |
| `chain_tx_succeeded` | a rede conhece a transacao e ela deu certo |
| `chain_signature_valid` | a assinatura ed25519 confere sobre a mensagem e e a assinatura citada |
| `chain_signer` | a chave esperada e signataria da transacao |
| `chain_memo` | um Memo do programa certo tem exatamente o texto esperado |
| `chain_slot` | o slot da rede e o gravado |

Estados: `OK`, `FAIL`, `MISSING` (nao deu para conferir: ausente ou rede fora), `SKIP` (modo offline), `N/A`.

| Veredito | Quando | Saida |
|---|---|---|
| `VERIFIED` | tudo conferiu, inclusive na rede | 0 |
| `VERIFIED_OFFLINE` | tudo local conferiu; rede nao consultada | 0 |
| `FAILED` | qualquer `FAIL` | 1 |
| `INCOMPLETE` | sem `FAIL`, mas algo ausente (nao ancorado, rede fora) | 2 |

`INCOMPLETE` nunca vira aprovacao: rede fora nao e "verificado".

### O limite do modo offline

Offline nao ve a rede. Quem tem acesso de escrita ao banco **e** a chave de assinatura pode reescrever a decisao, refazer o hash e forjar um registro de ancora coerente: offline isso passa. Online cai em `chain_memo`, porque o Memo que esta na cadeia continua com o hash antigo e a cadeia ninguem reescreve. Sem a chave do gateway, nem o offline passa (`anchor_binds_record` pega o registro refeito). Por isso o veredito offline se chama `VERIFIED_OFFLINE` e o `cbctl` avisa.

## Como foi testado

- Auditoria por segunda fonte (T6.1): as cinco checagens `audit_*` da tabela acima.
- `internal/verify`: 35 testes (45 com subcasos), a maioria de adulteracao (byte alterado sem refazer hash; refazendo hash; preco, valor, destino, veredito e instante da fonte trocados; corpo bruto alterado, trocado com hash refeito ou apagado; politica nunca registrada; ancora citando transacao inexistente, de outro registro, de outro assinante, com memo ou assinatura adulterados, com falha na rede, com slot diferente, devolvida vazia ou substituida por outra transacao valida; rede fora). A rede falsa (`anchortest`) assina e verifica ed25519 de verdade.
- Mutacao: 39 mutantes aplicados em `verify`, `anchor`, `chain` e `keypair`; 37 mortos, 2 equivalentes (guarda redundante de chave esperada, que reprova de qualquer forma, e o teto de 566 bytes do memo, inalcancavel porque o id ja limita o texto a ~270 bytes).
- Devnet real (`make test-integration`, tag `integration`): ancora finalizada e verificada pela rede; conferida por fora com `solana confirm -v --url https://api.devnet.solana.com <assinatura>`. Recusa rodar se o RPC nao for devnet.
