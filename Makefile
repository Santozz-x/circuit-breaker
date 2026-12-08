.PHONY: test vet test-integration hooks secrets-check check

test:
	go test -race ./...

vet:
	gofmt -l . | (! grep .)
	go vet ./...

# Chamada real a Coingecko (1 requisicao). A chave e lida do .env sem imprimir.
test-integration:
	@test -f .env || { echo "falta .env (veja .env.example)"; exit 1; }
	@set -a; . ./.env; set +a; go test -tags integration -run TestPingReal -v -count=1 ./internal/coingecko/

hooks:
	git config core.hooksPath scripts/hooks

secrets-check:
	./scripts/secrets-scan.sh --all

check: vet test secrets-check
