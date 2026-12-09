#!/usr/bin/env bash
# Procura segredos. Uso: secrets-scan.sh [--all]   (padrao: so o que esta em stage)
# Imprime so arquivo:linha:regra, nunca o conteudo achado.
set -u
mode="staged"; [ "${1:-}" = "--all" ] && mode="all"
found=0
declare -A RULES=(
  [coingecko-key]='CG-[A-Za-z0-9]{20,}'
  [keypair-json]='\[\s*([0-9]{1,3}\s*,\s*){63}[0-9]{1,3}\s*\]'
  [pem-private-key]='-----BEGIN [A-Z ]*PRIVATE KEY-----'
  [url-com-credencial]='https?://[^/[:space:]:@]+:[^/[:space:]@]+@'
  [url-com-chave]='[?&](api[-_]?key|key|token|access[-_]?token|auth)=[A-Za-z0-9_.-]{8,}'
  [segredo-em-atribuicao]='(API_KEY|SECRET|PRIVATE_KEY|SEED)[A-Za-z_]*\s*[:=]\s*["'"'"']?[A-Za-z0-9_-]{16,}'
)
# Fixtures de teste que SAO falsas de proposito (ex.: URL com senha, para provar
# que a recusa funciona) levam "secrets-scan:allow" na mesma linha. O marcador so
# vale em *_test.go e no autoteste; em qualquer outro arquivo e ignorado.
allow_ok='(_test\.go|scripts/secrets-scan-selftest\.sh)$'
bad_name='(^|/)(\.env|id\.json)$|\.pem$|\.key$|keypair[^/]*\.json$'

if [ "$mode" = "staged" ]; then
  mapfile -d '' files < <(git diff --cached --name-only --diff-filter=ACM -z)
else
  mapfile -d '' files < <(git ls-files -z --cached --others --exclude-standard)
fi

for f in "${files[@]}"; do
  [ -z "$f" ] && continue
  if [[ "$f" =~ $bad_name ]] && [[ "$f" != *".env.example" ]]; then
    echo "$f:0:nome-de-arquivo-proibido"; found=1; continue
  fi
  if [ "$mode" = "staged" ]; then content=$(git show ":$f" 2>/dev/null) || continue
  else content=$(cat -- "$f" 2>/dev/null) || continue; fi
  # pula binario
  printf '%s' "$content" | head -c 4096 | grep -qP '\x00' && continue
  if [[ "$f" =~ $allow_ok ]]; then scan_in=$(printf '%s\n' "$content" | sed 's/.*secrets-scan:allow.*//')
  else scan_in="$content"; fi
  for r in "${!RULES[@]}"; do
    while IFS= read -r ln; do
      [ -n "$ln" ] && { echo "$f:$ln:$r"; found=1; }
    done < <(printf '%s\n' "$scan_in" | grep -nP -e "${RULES[$r]}" | cut -d: -f1)
  done
done
if [ "$found" -ne 0 ]; then
  echo "BLOQUEADO: possivel segredo acima (conteudo omitido de proposito)." >&2
  exit 1
fi
exit 0
