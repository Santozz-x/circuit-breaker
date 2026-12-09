# Gateway: API de solicitacoes e agentes (T3.1, T3.2)

Pacote `internal/gateway`. O gateway autentica o agente, valida o pedido, aplica a politica e grava a decisao como evidencia. **Ele nunca assina nem envia nada**: quem executa e outro processo (T5), que so age sobre uma decisao APPROVE ainda valida (`Decision.Authorized`).

## Rotas

| Rota | Resposta |
|---|---|
| `POST /v1/requests` | decisao (200), erro de formato (400), 401, 409, 413, 415, 429, 500 |
| `GET /healthz` | `{"status":"ok"}`, sem autenticacao e sem informacao interna |
| qualquer outra | 404 (metodo errado: 405 com `Allow`) |

Toda resposta leva `Cache-Control: no-store` e `X-Content-Type-Options: nosniff`. O servidor (`Handler.Server`) tem timeouts de cabecalho, leitura, escrita e ociosidade, e limite de cabecalho.

## Pedido (schema estrito)

```json
{"request_id":"req-00000001","asset":"SOL","amount":"500000000","destination":"<chave publica>"}
```

- Exatamente estes 4 campos, todos **string**. Campo extra, chave repetida, valor que nao e string, JSON invalido e dado depois do objeto sao 400. Nao existe campo de texto livre: nada que um agente escreva chega a um LLM ou a um log por este caminho.
- `request_id`: `[A-Za-z0-9][A-Za-z0-9_-]{7,63}`. `asset`: simbolo em maiusculas. `amount`: inteiro positivo em **unidades minimas** (lamports), sem zero a esquerda, ate 2^53-1. `destination`: chave publica Solana valida.
- **O agente nao vem no corpo**: vem do token. Mandar `agent` no corpo e campo extra (400), entao nao da para falar em nome de outro agente.
- O 400 diz o campo e o codigo (`unknown_field`, `must_be_string`, `invalid_format`, `out_of_range`, `missing`, `duplicate_field`, `not_json`, `not_object`, `trailing_data`), nunca repete o valor recebido. Pedido invalido nao consulta a Coingecko nem grava evidencia.
- Corpo ate 4 KB; `Content-Type: application/json` obrigatorio.

## Autenticacao

`Authorization: Bearer <token>`. O cadastro (`config/agents.yaml`, modelo em `config/agents.example.yaml`) guarda **so o SHA-256 do token**. Token e 256 bits aleatorios (`cbt_` + 64 hex), entao hash rapido basta. A comparacao percorre todos os agentes em tempo constante. Agente desconhecido, token ausente, errado, vazio ou de esquema errado recebem a mesma resposta 401. O cadastro e validado na subida (id repetido, hash repetido, hash mal formado, campo extra e token no lugar do hash derrubam a subida).

Gerar um par: `go run ./cmd/cbctl token new`. O token vai para o agente; a linha `token_sha256` vai para `config/agents.yaml` (ignorado pelo git). Remover o agente do arquivo revoga o acesso na proxima subida.

## Decisao e idempotencia

- A decisao e gravada com id deterministico `dec_<agente>_<request_id>`. **Mesmo id repetido devolve a decisao original** (`"duplicate": true`), sem reavaliar e sem consultar a Coingecko, mesmo que a validade ja tenha vencido. O id repetido com outra intencao (quantidade, destino ou ativo) e **409**: a resposta original nunca e devolvida para um pedido diferente.
- A resposta e montada so a partir do registro gravado; a nova e a repetida saem do mesmo lugar. Ao agente vao so os **codigos** de motivo; o detalhe (que pode ter texto de erro externo) fica na evidencia.
- Toda decisao, inclusive BLOCK, vira evidencia. Se gravar falhar, a resposta e 500: **sem evidencia nao ha aprovacao**.
- Ativo fora da allowlist de ativos vira BLOCK `NO_COVERAGE`, gravado.

## Auditoria por segunda fonte

Quando a politica traz `audit`, o gateway consulta o preco onchain do mesmo mint depois de obter o preco principal e passa os dois ao motor (`policy.Inputs.Audit`). `gateway.New` **recusa subir** se a politica exige auditoria e `Config.Audit` nao foi configurado. Pedido repetido devolve a decisao original e nao consulta de novo; politica sem auditoria nao faz a segunda chamada. As duas chamadas brutas ficam guardadas, e o `verify` confere a segunda (ver `docs/ANCORA_VERIFY.md`).

## Limite diario

Soma o valor das decisoes APPROVE das ultimas 24 h (janela movel, fronteira inclusiva), de **todos os agentes**: o limite e da carteira. Aprovado e ainda nao executado conta como gasto (conservador); BLOCK nao conta. Falha ao ler o gasto vira BLOCK `SPEND_UNKNOWN`. "Ler gasto, decidir e gravar" e uma secao critica unica (`decideMu`), entao 40 pedidos simultaneos de 50 USD com limite de 200 aprovam exatamente 4. Duplicatas simultaneas do mesmo id avaliam uma vez so (trava por id).

## Limites conhecidos

- Trava em memoria: vale para um processo. Mais de uma instancia do gateway sobre o mesmo banco precisa de trava no banco (a unicidade do id de evidencia ja barra a duplicata, mas nao o estouro do limite diario).
- Limite por agente: balde de fichas, 60 pedidos/min por padrao (`CB_RATE_PER_MINUTE`, 1 a 6000), aplicado depois da autenticacao; excedido = HTTP 429 com `Retry-After`, sem chamar a Coingecko nem gravar nada. Em memoria (um processo).
- Sem TLS proprio: o gateway deve ficar atras de um proxy que termine TLS, ou ser exposto so em loopback/rede privada.
- A chave Demo da Coingecko continua nao medida (ver `docs/COINGECKO.md`).
