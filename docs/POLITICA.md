# Politica e motor de decisao (T3.3, T3.4, T3.5, T6.1)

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
| `PRICE_DIVERGENCE` | so com `audit` ligado: o preco onchain do mesmo mint diverge do principal acima da tolerancia |
| `AUDIT_UNAVAILABLE` | so com `audit` ligado: a segunda fonte falhou, nao cobre o ativo, e do mesmo mint errado ou nao deu para medir |
| `POLICY_UNAVAILABLE` / `INTERNAL_ERROR` | politica ausente / panico na avaliacao |

Os limites sao comparados em fracao exata (`math/big`): valor igual ao limite passa; 1 micro-USD acima bloqueia. Todos os motivos aplicaveis sao listados, nao so o primeiro.

## Auditoria por segunda fonte (T6.1)

Bloco opcional `audit.max_divergence_bps` (inteiro de 1 a 10000; 100 = 1%). Sem o bloco, nada muda: o hash de uma politica sem auditoria e o mesmo de antes do T6.1 (travado por teste), entao ninguem ve um `policy_change` sem ter mexido na politica. Com o bloco, a decisao so e APPROVE se a segunda fonte (`/onchain/simple/networks/solana/token_price/{mint}`) concordar com o `/simple` dentro da tolerancia.

- A divergencia e `|principal - segundo| / principal x 10000`, em fracao exata (`math/big`). O motor **recalcula** a partir dos dois precos; o numero que o chamador traz nao entra na conta. Valor igual ao limite passa; acima bloqueia (o texto `50.00` na evidencia trunca, a comparacao nao).
- Segunda fonte fora do ar, sem cobertura, de outro mint, igual a fonte principal ou ilegivel: BLOCK `AUDIT_UNAVAILABLE`. Nunca "nao consegui conferir, entao passa".
- Sem preco principal nao ha o que conferir: o motivo e o do preco, sem ruido de auditoria, e a segunda consulta nem e feita.
- So aperta: a auditoria acrescenta motivos, nunca remove. Testado comparando a mesma entrada com e sem auditoria.
- Campos inteiros do YAML (`version`, `data.*`, `authorization.validity_seconds`, `audit.max_divergence_bps`) recusam `50.5`, `5e1` e `60.0`: o decodificador de YAML truncava em silencio e a politica passaria a valer algo diferente do escrito. Achado durante este trabalho.
- A evidencia da decisao ganha o bloco `audit` (status `OK` / `DIVERGENT` / `UNAVAILABLE`, tolerancia, segundo preco, id da chamada bruta, divergencia). O registro `policy_change` leva `audit_max_divergence_bps`, que e a ancora de confianca do `cbctl verify`.

### Tolerancia do exemplo

`config/policy.example.yaml` usa 150 bps. Medido em SOL: 20,15 a 28,18 bps em 15 amostras de 2026-12-09 (mediana 24,96), 47,50 bps no teste ponta a ponta do mesmo dia e 86 a 105 bps em 2026-12-08. A tolerancia cobre o maximo que vimos com folga e ainda pega uma cotacao adulterada ou travada. E uma escolha de politica sobre pouca janela de tempo; revisar com mais dado. Teste de calibracao: `go test -tags integration -run TestCalibraDivergenciaEntreFontes ./internal/market` (gasta 2 chamadas por amostra).

## Falha fechada

`Evaluate` so devolve APPROVE se todas as regras passaram de forma explicita. Erro, `nil`, dado ausente, relogio zerado ou panico viram BLOCK com motivo. Um BLOCK nunca tem validade e `Authorized` devolve falso. A decisao BLOCK tambem vira registro de evidencia (`Decision.Record`): recusar sem rastro seria falha silenciosa. Se a evidencia nao puder ser gravada (ex.: UTF-8 invalido na entrada), o erro sobe e a execucao nao pode seguir.

`Decision.Authorized(now)` e o que o executor chama imediatamente antes de assinar: so vale ate `ExpiresAt` (inclusive).

## O que ainda nao esta ligado

- O gasto do dia (`Inputs.DailySpentUSD`) vem do chamador; a consulta ao banco entra com o gateway (T3.1). Contar aprovado-e-nao-executado como gasto e a escolha conservadora.
- O motor confia no `Asset` que o chamador resolveu na allowlist de ativos (`market.Registry`); ele confere simbolo e mint do preco, nao refaz a resolucao.
- REVIEW por limiar e aprovacao humana: T3.6.
