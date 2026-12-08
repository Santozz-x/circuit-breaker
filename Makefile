.PHONY: test hooks secrets-check

test:
	@if [ -f go.mod ]; then go test ./...; else echo "sem go.mod ainda: nada para testar"; fi

hooks:
	git config core.hooksPath scripts/hooks

secrets-check:
	./scripts/secrets-scan.sh --all
