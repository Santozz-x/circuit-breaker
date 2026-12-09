# Decisoes tecnicas (medidas em 2026-12-07)

Plano completo: `superteam/docs/02-plano-de-desenvolvimento.md`. Aqui ficam so as escolhas ja testadas.

## Stack

| Item | Escolha | Como foi medido |
|---|---|---|
| Linguagem | Go 1.26.10 | `go version` nesta maquina |
| Biblioteca Solana | `github.com/solana-foundation/solana-go/v2` v2.4.0 (lancada em 2026-12-03) | Spike: montou, assinou e serializou transferencia (215 bytes) e memo (180 bytes); a devnet publica aceitou e simulou ambos. Falta o envio real, que depende de SOL na carteira |
| Pacote Memo | `.../v2/programs/memo` (`NewMemoInstruction`) | Compilou e a simulacao aceitou o formato |
| Banco | SQLite com driver Go puro **[a confirmar na T2.3]** | Nao medido |
| CLI Solana | 4.1.2, `spl-token` 5.6.1 instalados | Servem de plano B do executor e para criar o token de teste |

Ressalva: a v1 da mesma biblioteca se descreve como alpha e sem auditoria (lido por busca; o README da v2 nao foi lido). Por isso so roda com chaves de devnet.

## Carteiras da devnet (chaves publicas)

| Papel | Endereco |
|---|---|
| Gateway (assina a ancora Memo) | `ad1sdX3pk2Nke8frtqNnjVofpJhqrW2iZcMMZyph6dw` |
| Executor (assina a transferencia) | `EtL26XkcPoTDtACgA7BYABFXqumUY2eLtxFQSScZDMTM` |

Os keypairs ficam fora do repo, em `~/.config/circuit-breaker/keys/` (diretorio 700, arquivos 600). **Nunca** commitar.

## Cuidados medidos nesta maquina

- **O Solana CLI aponta para a MAINNET por padrao** (`~/.config/solana/cli/config.yml`, com o `id.json` padrao). Todo comando do projeto usa `--url` e `--keypair` explicitos. Nunca rodar `solana` sem eles.
- **Faucet da devnet:** o airdrop por RPC e pelo CLI esta **fechado** (erro 410, "request test SOL at faucet.solana.com"). O faucet web (limite de 2 pedidos a cada 8 h, mais com login no GitHub) diz que agentes de IA nao devem usa-lo. O SOL de devnet precisa ser pego por uma pessoa.
- **Validador local (`solana-test-validator`):** nao ha flag para limitar o RPC a loopback. Mesmo com `--bind-address 127.0.0.1`, RPC (8899), WebSocket (8900) e faucet (9900) escutam em `0.0.0.0`, abertos na rede local. Nao usar sem isolar a rede.

## Modulos previstos

gateway, adaptador (Coingecko), evidencia, politica, breaker, executor (processo separado), agentes, cli.

## Dia 8 (2026-12-08): decisoes de implementacao

- SQLite em Go puro (`modernc.org/sqlite` v1.64.0, sem CGO). Duas tabelas somente-insercao (`evidence`, `api_calls`) com gatilhos que recusam UPDATE e DELETE. Os gatilhos protegem contra erro do proprio codigo; quem tem o arquivo pode apagar o banco inteiro, e e para isso que existe a ancora na Solana (T2.4).
- `evidence.Parse` e estrito: so aceita a forma canonica exata, entao qualquer byte alterado falha no parse ou no hash (teste percorre todos os bytes do registro de referencia).
- Leitura do banco reverifica: `GetEvidence` refaz o hash do registro e `GetCall` refaz o SHA-256 do corpo bruto.
- Cliente Coingecko: retry so em 429, 5xx e erro de rede; respeita `Retry-After`; cada tentativa conta no contador de chamadas (a cota da chave conta assim); resposta de falha tambem e gravada.
- `make test-integration` faz 1 chamada real a `/ping` lendo a chave do `.env` sem imprimi-la.

## Regras permanentes (Jeiel, 2026-12-08)

### Seguranca de segredos, URLs e chaves (vale para todo codigo novo)
- Chave de API, keypair e token so entram por ambiente (`.env`, permissao 600) e nunca em codigo, teste, doc, log, erro, commit ou URL.
- Chave vai em header, nunca em query string. URL com chave embutida (ex.: RPC de provedor) nunca e logada nem gravada na evidencia.
- Todo cliente de rede valida o destino antes de enviar segredo: so https para host conhecido (loopback so em teste), sem usuario/senha/query na URL base, e sem seguir redirect (Go repassa header customizado em redirect).
- Erro e log passam por redacao da chave; cada cliente novo ganha um teste que procura a chave em log, erro e registro.
- Nova dependencia ou download de terceiros: so se estiver no plano ou com OK do Jeiel.
- `make check` (inclui `secrets-scan --all`) tem que passar antes de qualquer commit; o hook de pre-commit barra o resto.

### Versionamento: gitflow
- `main`: so o que esta pronto para entrega, sempre com tag. `develop`: integracao.
- Trabalho em `feature/<tarefa>` (ex.: `feature/t1-3-endpoints`) saindo de `develop` e voltando por merge; correcao urgente em `hotfix/<nome>` saindo de `main`; fechamento em `release/<versao>`.
- Commits pequenos, um assunto por commit. **Mensagens de commit (e de PR) em ingles** (regra do Jeiel, 2026-12-08): assunto no imperativo, corpo curto dizendo o que e por que. Os commits anteriores a essa data estao em PT-BR e ficam como estao (historico publicado nao se reescreve). Os docs continuam em PT-BR ASCII.
- Commit so quando o Jeiel pedir; repo publico/GitHub so com OK dele (previsto para 13 dez).

## T0.2 e T0.3 concluidos (2026-12-08): envio real na devnet

Saldo inicial: 5 SOL em cada carteira (recebido pelo Jeiel via faucet). Medido com `solana balance --url https://api.devnet.solana.com`.

Com `solana-foundation/solana-go/v2` v2.4.0 (spike fora do repo, mesmo codigo que o executor vai usar):

| Passo | Resultado |
|---|---|
| Transferencia de 0,01 SOL, executor -> gateway | confirmada e finalizada no slot 530846697 em ~2 s. Assinatura `5jzbBZ45d5keD5c9eTYMfVZhCqBtw7w2J4pEkqmDAziuEVuowhnvfTcFLgV9Lx3qjsQNrs6HYoeRRU1o3nDux6tp` |
| Memo `scb1:spike-t0.3` assinado pelo gateway | finalizado no slot 530846702. Assinatura `4z4JkjWfz7b42pDbkfYvW1aCRr4LKXJUtvsVfRV1Vy7w6fgFwGhgA5FZM8uXCc2XSwCGRpuWUhTbDtE3mJSCbsmf` |
| Taxa por transacao | 5.000 lamports (0,000005 SOL), cada uma com uma assinatura |
| Saldos finais | executor 4.989.995.000, gateway 5.009.995.000 lamports: bate com valor + taxas |

Conferido de forma independente com `solana confirm -v <assinatura> --url https://api.devnet.solana.com`: as duas com `Status: Ok`; o log do programa Memo mostra `Memo (len 15): "scb1:spike-t0.3"` e o assinante. Links: `https://explorer.solana.com/tx/<assinatura>?cluster=devnet`.

Consequencias para a implementacao:
- O fluxo simular -> enviar -> consultar status ate `confirmed` funcionou; o executor deve esperar `confirmed` com prazo (45 s no spike) e tratar ausencia como falha, nunca como sucesso.
- Uma transacao de Memo custa so a taxa: ancorar cada decisao e viavel dentro do saldo (5 SOL = ~1 milhao de ancoras).
- Memo de 15 bytes passou; o formato final `scb1:<hash>:<id>` tem de caber em 566 bytes (a conferir na T2.4).
- Falta ainda: criar o token SPL de teste e as contas associadas (T5.1) e o executor de verdade (T5.2 a T5.4).

## T2.4 a T2.6 concluidos e auditoria (2026-12-08): ancora, verify e varredura do repo

- Ancora Memo `scb1:<hash>:<id>` e `cbctl anchor` / `cbctl verify <id> [--offline]`; o gateway ancora sozinho com `CB_ANCHOR=1`. Detalhes e limite do modo offline: `docs/ANCORA_VERIFY.md`.
- Medido de ponta a ponta com a Coingecko e a devnet reais: duas decisoes (uma APPROVE, uma BLOCK) e a politica ancoradas e `VERIFIED` pela rede; a mesma decisao com o valor adulterado no banco da `FAILED` (`record_hash`); o Memo conferido por fora com `solana confirm -v` (`Finalized`).
- Auditoria: `docs/AUDITORIA.md` (7 achados corrigidos, 10 itens aceitos ou abertos). `govulncheck` nao rodou e precisa de OK para instalar.
- Regra nova: a chave publica do gateway (`CB_ANCHOR_PUBKEY`, nao e segredo) e a raiz de confianca do verify; o `verify` recusa rodar sem ela.
- Regra nova: o marcador `secrets-scan:allow` so vale em `*_test.go` e no autoteste do scanner.

## T6.1 auditor determinista de preco (2026-12-09)

- Segunda fonte = preco onchain do mesmo mint; divergencia em pontos-base, exata; tolerancia na politica (`audit.max_divergence_bps`, opcional); falha fechada (`AUDIT_UNAVAILABLE`). Detalhes: `docs/POLITICA.md`.
- Tolerancia do exemplo: 150 bps, vinda de medicao (15 amostras de 2026-12-09, 20 a 28 bps; 86 a 105 bps em 2026-12-08). Pouca janela: revisar.
- `cbctl verify` ganhou cinco checagens (`audit_policy`, `audit_consistent`, `audit_raw`, `audit_matches_raw`, `audit_recomputed`). A tolerancia que vale e a da politica registrada, nao a que o registro da decisao diz.
- Achado: o parser de YAML truncava numero nao inteiro em campo inteiro (`max_age_seconds: 60.5` virava 60). Corrigido para toda a politica.
- Nao depende da decisao D6 (LLM): T6.2 a T6.5 seguem esperando provedor, modelo e chave.
- Mutacao no codigo novo: 32 mutantes; 7 sobreviveram na primeira rodada e 4 geraram teste novo (erro com segundo preco valido, motivo errado em DIVERGENT, divergencia exatamente na tolerancia, politica certa entre varias registradas), todos mortos depois. Restam 3 equivalentes (guardas redundantes que reprovam do mesmo jeito) e 2 mutantes que nao compilam e ficaram sem teste.
- Medido de ponta a ponta com a Coingecko real: tolerancia de 500 bps aprova e tolerancia de 1 bp bloqueia por `PRICE_DIVERGENCE` (47,50 bps medidos); em ambos as 5 checagens `audit_*` deram OK.
