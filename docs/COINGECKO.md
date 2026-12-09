# Como a Coingecko e usada (T1.3)

Medido com a chave Analyst do hackathon em 2026-12-08, `https://pro-api.coingecko.com/api/v3`, header `x-cg-pro-api-key`. Dado ao vivo muda; os numeros abaixo sao fotos. O registro completo das medicoes de 2026-12-07 esta no doc de endpoints da pasta de planejamento.

## Caminho central (decidir uma transferencia)

| Funcao no sistema | Endpoint | Medido | Decisao que depende dele |
|---|---|---|---|
| Preco com instante da fonte | `/simple/token_price/solana?contract_addresses={mint}&vs_currencies=usd&include_last_updated_at=true` | sim (HTTP 200) | limite em USD, frescor (`last_updated_at`) |
| Preco onchain (segunda fonte) | `/onchain/simple/networks/solana/token_price/{mint}` | sim (HTTP 200) | auditor: divergencia entre fontes |
| Cobertura do ativo | mint ausente nas duas respostas | sim, mint inexistente real | `NO_COVERAGE` |

Pacote: `internal/market`. Recibo de cada chamada: `internal/coingecko` (corpo bruto + SHA-256).

## O que a medicao ensinou

1. **Mint inexistente nao da erro**: HTTP 200 com `token_prices: {}` (onchain) ou `{}` (simple). Cobertura = mint presente na resposta.
2. **Fontes divergem**: SOL em 2026-12-08, `/simple` 59,86 e onchain 60,49 (1,05%). O auditor (T6.1) usa essa diferenca; a tolerancia saiu de dado: 15 amostras em 2026-12-09 deram 20,15 a 28,18 bps (mediana 24,96; o preco onchain ficou constante em 62,5658 durante os ~5 minutos, enquanto o `/simple` variou entre 62,39 e 62,44). Ver `docs/POLITICA.md`.
3. **So o `/simple` informa o instante** (`last_updated_at`, 6 s de idade na medicao). O preco onchain nao informa nenhum. Por isso o frescor usa so o instante da fonte: dado sem instante e recusado (`MISSING_TIMESTAMP`), e o instante em que nos recebemos a resposta nunca vale como frescor.
4. **O `/simple` devolve numero JSON de ponto flutuante** (ex.: `59.97`); o onchain devolve string. O parse guarda o literal como string e todas as contas usam `math/big`.

## Motivos de recusa deste modulo (codigos estaveis)

`NO_COVERAGE`, `STALE_DATA`, `MISSING_TIMESTAMP`, `FUTURE_TIMESTAMP`. O auditor acrescenta `PRICE_DIVERGENCE` e `AUDIT_UNAVAILABLE` (na politica).

## O que NAO foi medido

- **Chave Demo**: nao temos uma. O criterio da T1.3 ("o caminho central funciona com chave Demo para o juiz rodar com chave propria") **segue em aberto**. Alem de medir, o cliente hoje so fala com `pro-api.coingecko.com`; suportar a chave Demo exige host e header proprios, que ainda nao verifiquei. Nao declarar compatibilidade com Demo ate medir.
- Extras Analyst (OHLCV por token, trades, WebSocket) ficam fora do caminho central ate a T1.6/T1.7.

## Ativos

`config/assets.example.json`: SOL nativo valorado pelo wrapped SOL de mainnet (`So111...112`). Token SPL de teste entra quando a T5.1 criar o mint na devnet (precisa de SOL de devnet). A allowlist e validada na subida (mint e chave publica de 32 bytes, sem duplicata, sem campo extra) e tem hash canonico que vai em cada registro.
