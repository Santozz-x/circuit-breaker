# Politica e motor de decisao (T3.3, T3.4, T3.5)

Pacote `internal/policy`. Arquivo exemplo: `config/policy.example.yaml`.

## Arquivo de politica

YAML estrito: campo desconhecido, chave duplicada, mais de um documento e qualquer valor fora de faixa derrubam a subida (`ErrInvalid`). Limites em USD sao strings decimais com ate 6 casas (sem sinal, sem notacao cientifica). `limits.daily_usd` nao pode ser menor que `limits.per_operation_usd`.

O hash (`Policy.Hash()`) e o SHA-256 da forma canonica do conteudo: comentario, ordem de lista e formatacao (`"50"` x `"50.0"`) nao mudam o hash; qualquer valor que muda a decisao muda. Cada registro de decisao leva nome, versao e hash. `policy.Register` grava um registro `policy_change` (hash anterior e novo) quando o hash difere do ultimo registrado; chamar a cada subida.

## Regras e codigos de motivo (estaveis)

| Codigo | Quando |
|---|---|
| `AMOUNT_INVALID` | quantidade zero ou acima de 2^53-1 unidades minimas |
| `ASSET_NOT_ALLOWED` | ativo fora da politica, ou ativo resolvido diferente do pedido |
| `DESTINATION_INVALID` / `DESTINATION_NOT_ALLOWED` | destino nao e chave publica / fora da allowlist |
| `NO_COVERAGE` | Coingecko sem preco para o mint de mainnet |
| `DATA_UNAVAILABLE` | erro ou ausencia do preco, preco invalido |
| `QUOTE_MINT_MISMATCH` | preco recebido e de outro mint |
| `STALE_DATA` / `MISSING_TIMESTAMP` / `FUTURE_TIMESTAMP` | frescor (pacote `market`) |
| `LIMIT_PER_OPERATION_EXCEEDED` | valor em USD acima do limite por operacao |
| `LIMIT_DAILY_EXCEEDED` | gasto do dia + valor acima do limite diario |
| `SPEND_UNKNOWN` | gasto do dia desconhecido ou com erro |
| `POLICY_UNAVAILABLE` / `INTERNAL_ERROR` | politica ausente / panico na avaliacao |

Os limites sao comparados em fracao exata (`math/big`): valor igual ao limite passa; 1 micro-USD acima bloqueia. Todos os motivos aplicaveis sao listados, nao so o primeiro.

## Falha fechada

`Evaluate` so devolve APPROVE se todas as regras passaram de forma explicita. Erro, `nil`, dado ausente, relogio zerado ou panico viram BLOCK com motivo. Um BLOCK nunca tem validade e `Authorized` devolve falso. A decisao BLOCK tambem vira registro de evidencia (`Decision.Record`): recusar sem rastro seria falha silenciosa. Se a evidencia nao puder ser gravada (ex.: UTF-8 invalido na entrada), o erro sobe e a execucao nao pode seguir.

`Decision.Authorized(now)` e o que o executor chama imediatamente antes de assinar: so vale ate `ExpiresAt` (inclusive).

## O que ainda nao esta ligado

- O gasto do dia (`Inputs.DailySpentUSD`) vem do chamador; a consulta ao banco entra com o gateway (T3.1). Contar aprovado-e-nao-executado como gasto e a escolha conservadora.
- O motor confia no `Asset` que o chamador resolveu na allowlist de ativos (`market.Registry`); ele confere simbolo e mint do preco, nao refaz a resolucao.
- REVIEW por limiar e aprovacao humana: T3.6.
