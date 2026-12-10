#!/usr/bin/env bash
# Proves the scanner catches what it should and lets harmless content through.
# Runs in a throwaway repository; never touches the real one.
set -u
here="$(cd "$(dirname "$0")" && pwd)"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
cd "$tmp" && git init -q . && git config user.email t@t && git config user.name t
fail=0
# $1 = name, $2 = content, $3 = "catch" | "pass"
case_() {
  printf '%s\n' "$2" > file.txt; git add -f file.txt
  if "$here/secrets-scan.sh" >/dev/null 2>&1; then got=pass; else got=catch; fi
  [ "$got" = "$3" ] || { echo "FAILED: $1 (expected $3, got $got)"; fail=1; }
  git rm -q --cached -f file.txt
}
case_ "Coingecko key"           'x = CG-abcdefghijklmnopqrstuvwx' catch  # secrets-scan:allow
case_ "Google key (AIza)"         'k = AIzaSyA-abcdefghijklmnopqrstuvwxyz0123456' catch  # secrets-scan:allow
case_ "Google key (AQ.)"           'k = AQ.Ab8abcdefghijklmnopqrstuvwxyz0123456789' catch  # secrets-scan:allow
case_ "AQ. in ordinary text"       'the AQ.2 gauge reads fine' pass  # secrets-scan:allow
case_ "URL with user and password" 'rpc = https://user:pass123@rpc.example.invalid/v1' catch  # secrets-scan:allow
case_ "URL with api-key"        'rpc = https://rpc.example.invalid/?api-key=abcdef123456' catch  # secrets-scan:allow
case_ "URL with key"            'u = https://rpc.example.invalid/x?foo=1&key=abcdef123456' catch  # secrets-scan:allow
case_ "URL with token"          'u = https://h.invalid/x?token=abcdef1234567890' catch  # secrets-scan:allow
case_ "keypair as JSON" "[$(seq -s, 1 64)]" catch  # secrets-scan:allow
case_ "secret assignment"       'COINGECKO_API_KEY=abcdefghijklmnopqrstuvwxyz' catch  # secrets-scan:allow
# A binary file (here: NUL and invalid UTF-8 around the key) is scanned too.
printf 'db\000\377\376 CG-abcdefghijklmnopqrstuvwx \000\377\n' > blob.bin; git add -f blob.bin  # secrets-scan:allow
if "$here/secrets-scan.sh" >/dev/null 2>&1; then echo "FAILED: key inside a binary file (expected catch, got pass)"; fail=1; fi
git rm -q --cached -f blob.bin; rm -f blob.bin
case_ "PEM private key"         '-----BEGIN PRIVATE KEY-----' catch  # secrets-scan:allow
case_ "marker does not count outside tests" 'x = CG-abcdefghijklmnopqrstuvwx  secrets-scan:allow' catch  # secrets-scan:allow
case_ "ordinary public URL"     'see https://api.devnet.solana.com and https://github.com/org/repo' pass  # secrets-scan:allow
case_ "URL with harmless query" 'https://example.invalid/p?page=2&sort=asc' pass  # secrets-scan:allow
case_ "empty env.example"       'COINGECKO_API_KEY=' pass  # secrets-scan:allow
exit $fail
