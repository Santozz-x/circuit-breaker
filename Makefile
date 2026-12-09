.PHONY: test vet test-integration hooks secrets-check check init-config run

test:
	go test -race ./...

vet:
	gofmt -l . | (! grep .)
	go vet ./...

# Real Coingecko calls (5 requests: /ping, 2 SOL prices, 2 for a nonexistent mint). The key is read from .env and never printed.
test-integration:
	@test -f .env || { echo "missing .env (see .env.example)"; exit 1; }
	@set -a; . ./.env; set +a; go test -tags integration -v -count=1 ./...

hooks:
	git config core.hooksPath scripts/hooks

secrets-check:
	./scripts/secrets-scan-selftest.sh
	./scripts/secrets-scan.sh --all

check: vet test secrets-check

# Creates the local config from the templates, overwriting nothing.
# agents.yaml starts with a throwaway hash: generate a token with
# `go run ./cmd/cbctl token new` and replace the token_sha256 line.
init-config:
	@for f in policy.yaml:policy.example.yaml assets.json:assets.example.json agents.yaml:agents.example.yaml; do \
		dst=config/$${f%%:*}; src=config/$${f##*:}; \
		if [ -e $$dst ]; then echo "kept $$dst"; else cp $$src $$dst && echo "created $$dst"; fi; \
	done

# Starts the gateway reading .env (the key is never printed).
run:
	@test -f .env || { echo "missing .env (see .env.example)"; exit 1; }
	@set -a; . ./.env; set +a; go run ./cmd/gateway
