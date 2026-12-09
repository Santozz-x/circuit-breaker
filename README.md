# Circuit Breaker

Gateway entre agentes autonomos e uma carteira Solana. O agente pede uma transferencia; o gateway valida o pedido, busca o preco na Coingecko, aplica uma politica deterministica e grava a decisao como **evidencia verificavel** (JSON canonico, SHA-256, chamada bruta da Coingecko guardada com hash). Falhou algo: **BLOCK**, nunca autorizacao implicita.

Execucao na **devnet**; valoracao em USD com dados da **mainnet** (a Coingecko nao indexa devnet). Cada registro rotula as duas redes.

> Estado: hackathon Long Tail (trilha AI Agents), em desenvolvimento. Hoje existem: evidencia, cliente Coingecko, ativos, politica, API do gateway, ancora Memo na devnet, `cbctl verify` e o auditor determinista de preco por segunda fonte. **Ainda nao existem**: executor, breaker por ativo e agente LLM.

## Rodar

Requisitos: Go 1.26+, uma chave Coingecko (Analyst do hackathon ou propria).

```bash
cp .env.example .env        # preencha COINGECKO_API_KEY (o .env nunca vai para o git)
chmod 600 .env
make init-config            # cria config/policy.yaml, assets.json e agents.yaml a partir dos modelos
go run ./cmd/cbctl token new   # gera um token para o agente e a linha token_sha256
# cole o token_sha256 em config/agents.yaml (so o hash fica no arquivo) e ajuste config/policy.yaml
make run                    # sobe em 127.0.0.1:8080
```

```bash
curl -s -X POST http://127.0.0.1:8080/v1/requests \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"request_id":"req-00000001","asset":"SOL","amount":"500000000","destination":"<chave publica permitida na politica>"}'
```

Ancorar e verificar (precisa de SOL de devnet na carteira do gateway; veja `.env.example`):

```bash
set -a; . ./.env; set +a
go run ./cmd/cbctl anchor               # ancora as decisoes que faltam (ou CB_ANCHOR=1 no gateway)
go run ./cmd/cbctl verify <id>          # confere hash, preco bruto, valor e o Memo na rede
go run ./cmd/cbctl verify <id> --offline
```

Contrato da API, schema e codigos: `docs/GATEWAY.md`. Ancora e verify: `docs/ANCORA_VERIFY.md`. Auditoria: `docs/AUDITORIA.md`. Politica e regras: `docs/POLITICA.md`. Como a Coingecko e usada e o que foi medido: `docs/COINGECKO.md`.

## Testes

```bash
make check              # gofmt, go vet, testes com -race e varredura de segredos
make test-integration   # chamadas reais a Coingecko (usa a chave do .env, sem imprimi-la)
```

## Seguranca (regras do projeto)

- Chaves e tokens so no ambiente/`.env` (permissao 600), nunca em codigo, teste, log, erro, URL ou commit. O hook de pre-commit roda `scripts/secrets-scan.sh`.
- O cadastro de agentes guarda so o hash do token. O agente vem do token, nao do corpo do pedido.
- Clientes de rede so falam com hosts conhecidos por https, sem seguir redirect. O gateway so escuta em loopback, a menos que `CB_ALLOW_REMOTE=1` (e entao deve ficar atras de um proxy com TLS).
- Decisoes e chamadas brutas ficam em SQLite somente-insercao; a leitura reverifica os hashes.
- Dados de teste sao rotulados (REPLAY, FALHA INJETADA); nada e apresentado como ao vivo se nao for.

## Fluxo de trabalho

Gitflow: `main` (entregas, com tag), `develop` (integracao), `feature/<tarefa>`, `release/*`, `hotfix/*`. Decisoes de projeto e regras permanentes: `docs/DECISOES.md`.
