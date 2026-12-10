#!/usr/bin/env bash
# Looks for secrets. Usage: secrets-scan.sh [--all]   (default: only what is staged)
# Prints only file:line:rule, never the content found.
set -u
mode="staged"; [ "${1:-}" = "--all" ] && mode="all"
found=0
declare -A RULES=(
  [coingecko-key]='CG-[A-Za-z0-9]{20,}'
  [google-api-key]='(AIza[0-9A-Za-z_-]{30,}|\bAQ\.[A-Za-z0-9_-]{30,})'
  [keypair-json]='\[\s*([0-9]{1,3}\s*,\s*){63}[0-9]{1,3}\s*\]'
  [pem-private-key]='-----BEGIN [A-Z ]*PRIVATE KEY-----'
  [url-with-credential]='https?://[^/[:space:]:@]+:[^/[:space:]@]+@'
  [url-with-key]='[?&](api[-_]?key|key|token|access[-_]?token|auth)=[A-Za-z0-9_.-]{8,}'
  [secret-in-assignment]='(API_KEY|SECRET|PRIVATE_KEY|SEED)[A-Za-z_]*\s*[:=]\s*["'"'"']?[A-Za-z0-9_-]{16,}'
)
# Test fixtures that are fake on purpose (e.g. a URL with a password, to prove
# the refusal works) carry "secrets-scan:allow" on the same line. The marker only
# counts in *_test.go and in the self-test; in any other file it is ignored.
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
    echo "$f:0:forbidden-file-name"; found=1; continue
  fi
  # Binary files are scanned like any other (a database can carry a key). NUL
  # bytes become spaces, and grep runs with -a in the C locale: otherwise it
  # reports "binary file matches" without a line number and the match is lost.
  if [ "$mode" = "staged" ]; then content=$(git show ":$f" 2>/dev/null | tr '\000' ' ') || continue
  else content=$(tr '\000' ' ' < "$f" 2>/dev/null) || continue; fi
  if [[ "$f" =~ $allow_ok ]]; then scan_in=$(printf '%s\n' "$content" | LC_ALL=C sed 's/.*secrets-scan:allow.*//')
  else scan_in="$content"; fi
  for r in "${!RULES[@]}"; do
    while IFS= read -r ln; do
      [ -n "$ln" ] && { echo "$f:$ln:$r"; found=1; }
    done < <(printf '%s\n' "$scan_in" | LC_ALL=C grep -anP -e "${RULES[$r]}" | cut -d: -f1)
  done
done
if [ "$found" -ne 0 ]; then
  echo "BLOCKED: possible secret above (content deliberately omitted)." >&2
  exit 1
fi
exit 0
