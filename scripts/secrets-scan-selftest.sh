#!/usr/bin/env bash
# Prova que o scanner pega o que deve e deixa passar o que e inofensivo.
# Roda num repositorio descartavel; nunca toca no repositorio real.
set -u
here="$(cd "$(dirname "$0")" && pwd)"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
cd "$tmp" && git init -q . && git config user.email t@t && git config user.name t
fail=0
# $1 = nome, $2 = conteudo, $3 = "pega" | "passa"
caso() {
  printf '%s\n' "$2" > arquivo.txt; git add -f arquivo.txt
  if "$here/secrets-scan.sh" >/dev/null 2>&1; then got=passa; else got=pega; fi
  [ "$got" = "$3" ] || { echo "FALHOU: $1 (esperado $3, deu $got)"; fail=1; }
  git rm -q --cached -f arquivo.txt
}
caso "chave Coingecko"          'x = CG-abcdefghijklmnopqrstuvwx' pega  # secrets-scan:allow
caso "URL com usuario e senha"  'rpc = https://usuario:senha123@rpc.exemplo.invalid/v1' pega  # secrets-scan:allow
caso "URL com api-key"          'rpc = https://rpc.exemplo.invalid/?api-key=abcdef123456' pega  # secrets-scan:allow
caso "URL com key"              'u = https://rpc.exemplo.invalid/x?foo=1&key=abcdef123456' pega  # secrets-scan:allow
caso "URL com token"            'u = https://h.invalid/x?token=abcdef1234567890' pega  # secrets-scan:allow
caso "keypair em JSON" "[$(seq -s, 1 64)]" pega  # secrets-scan:allow
caso "atribuicao de segredo"    'COINGECKO_API_KEY=abcdefghijklmnopqrstuvwxyz' pega  # secrets-scan:allow
caso "chave privada PEM"        '-----BEGIN PRIVATE KEY-----' pega  # secrets-scan:allow
caso "marcador nao vale fora de teste" 'x = CG-abcdefghijklmnopqrstuvwx  secrets-scan:allow' pega  # secrets-scan:allow
caso "URL publica comum"        'veja https://api.devnet.solana.com e https://github.com/org/repo' passa  # secrets-scan:allow
caso "URL com query inofensiva" 'https://exemplo.invalid/p?page=2&sort=asc' passa  # secrets-scan:allow
caso "env.example vazio"        'COINGECKO_API_KEY=' passa  # secrets-scan:allow
exit $fail
