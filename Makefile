.PHONY: test vet test-integration hooks secrets-check check init-config run

test:
	go test -race ./...

vet:
	gofmt -l . | (! grep .)
	go vet ./...

# Chamadas reais a Coingecko (5 requisicoes: /ping, 2 precos de SOL, 2 de mint inexistente). A chave e lida do .env sem imprimir.
test-integration:
	@test -f .env || { echo "falta .env (veja .env.example)"; exit 1; }
	@set -a; . ./.env; set +a; go test -tags integration -v -count=1 ./...

hooks:
	git config core.hooksPath scripts/hooks

secrets-check:
	./scripts/secrets-scan-selftest.sh
	./scripts/secrets-scan.sh --all

check: vet test secrets-check

# Cria a configuracao local a partir dos modelos, sem sobrescrever nada.
# agents.yaml nasce com um hash descartavel: gere um token com
# `go run ./cmd/cbctl token new` e troque a linha token_sha256.
init-config:
	@for f in policy.yaml:policy.example.yaml assets.json:assets.example.json agents.yaml:agents.example.yaml; do \
		dst=config/$${f%%:*}; src=config/$${f##*:}; \
		if [ -e $$dst ]; then echo "mantido $$dst"; else cp $$src $$dst && echo "criado $$dst"; fi; \
	done

# Sobe o gateway lendo o .env (a chave nao e impressa).
run:
	@test -f .env || { echo "falta .env (veja .env.example)"; exit 1; }
	@set -a; . ./.env; set +a; go run ./cmd/gateway
