# Auditoria (2026-12-08)

Pedida pelo Jeiel ao fim do bloco de ancora e verify. Escopo: repositorio inteiro (`cmd/`, `internal/`, `scripts/`, `config/`, `docs/`), codigo e ferramental. Metodo: leitura do codigo critico, medicao (nao suposicao) de permissoes e de historico, varredura por padroes de risco, `go mod verify`, mutacao e a suite com `-race`.

## Corrigido neste bloco

| # | Gravidade | Achado | Correcao |
|---|---|---|---|
| A1 | media | Com a pasta do banco ja existente e aberta (0755), o SQLite criava `-wal` e `-shm` com 0644 (medido): as ultimas decisoes e respostas brutas ficavam legiveis por qualquer usuario | `store.Open` cria o arquivo com 0600 antes de abrir e ajusta os auxiliares; teste com pasta 0755 |
| A2 | media | `big.Rat.SetString` aceitava no preco fracao (`1/3`), prefixo de base (`0x10`) e expoente gigante | gramatica fechada (decimal JSON, expoente de ate 2 digitos); testada contra o preco onchain real (43 casas) |
| A3 | media (disponibilidade) | Sem limite por agente: um agente com defeito esgota a cota da Coingecko (compartilhada) e segura o lock de decisao | balde de fichas por agente, depois da autenticacao; padrao 60/min, `CB_RATE_PER_MINUTE`; 429 + `Retry-After` |
| A4 | baixa | Caminho do banco com `? # %` virava parametro da URI `file:` | recusado |
| A5 | baixa | Arquivo de ativos lido sem limite | limite de 1 MiB |
| A6 | baixa | `verify` podia entrar em panico se a rede devolvesse transacao vazia | vira `FAIL`; teste |
| A7 | baixa (ferramental) | O scanner de segredos nao tinha regra para URL com usuario/senha nem com `api-key=`/`token=` (justamente o formato de RPC pago) | duas regras novas; autoteste (`make secrets-check`); o marcador `secrets-scan:allow` so vale em `*_test.go` e no autoteste |

## Conferido e limpo

- Segredos: chave Coingecko, trecho secreto da URL do RPC e bytes das duas carteiras tem 0 ocorrencias na arvore e em todo o historico do git. `.env` e keypairs em 0600; `.env`, `config/{policy,agents}.yaml`, `config/assets.json` e `data/` fora do git.
- Nenhum `InsecureSkipVerify`, `exec.Command`, `math/rand`, `unsafe`, `http.DefaultClient`. Toda leitura tem limite. `Getenv` so em `main` e `app`. O unico log de configuracao usa tipo que imprime `[redacted]`.
- Redirect recusado nos dois clientes de rede (Go repassaria os headers); hosts da Coingecko em allowlist.
- Autenticacao antes de ler o corpo, comparacao em tempo constante contra todos os agentes, id do agente so do token.
- `go mod verify`: todos os modulos conferem; sem `replace`.

## Aceito / aberto

| # | Item | Por que fica |
|---|---|---|
| O1 | O gasto do dia soma os valores gravados com 6 casas, arredondados para cima na meia; o limite e comparado com valor exato. Erro maximo de 0,0000005 USD por decisao | irrelevante frente ao limite; verify recalcula igual |
| O2 | Cada pedido rele as decisoes das ultimas 24 h dentro do lock global (custo proporcional ao volume) | limitado pelo A3; trocar por soma em cache se o volume crescer |
| O3 | Trava em memoria: um processo so. `cbctl anchor` junto com o gateway pode enviar 2 memos do mesmo registro (1 taxa extra, 5000 lamports); a segunda gravacao cai em duplicata e devolve a primeira | inofensivo |
| O4 | Sem TLS proprio | loopback por padrao; remoto so com `CB_ALLOW_REMOTE=1` atras de proxy |
| O5 | Triggers do SQLite sao removiveis por quem tem o arquivo; a protecao real e a ancora | ver `docs/ANCORA_VERIFY.md` |
| O6 | O verify offline nao pega ancora forjada junto com registro (precisa da chave do gateway) | documentado; online pega |
| O7 | O memo publico inclui id do agente e `request_id` | sem valores, destinos ou precos |
| O8 | `solana-go` traz 114 modulos indiretos para o binario. `go.sum` confere, mas `govulncheck` **nao rodou** (nao esta instalado; instalar baixa codigo de terceiros fora do plano e precisa de OK) | rodar antes de 15 dez |
| O9 | Executor ainda nao existe: a regra "so assina APPROVE valido e ja ancorado" e da T5 | pendente |
| O10 | Chave Demo da Coingecko nunca medida (T1.3) | pendente |
