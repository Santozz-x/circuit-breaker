.PHONY: test vet test-integration hooks secrets-check check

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
	./scripts/secrets-scan.sh --all

check: vet test secrets-check
