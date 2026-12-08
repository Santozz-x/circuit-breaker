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
