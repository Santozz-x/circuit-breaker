#!/usr/bin/env bash
# The two-minute test: no API key and no wallet. It uses samples/evidence.db
# (real records, see samples/README.md) and the public devnet RPC.
#
#   scripts/try.sh             checks the records against devnet
#   scripts/try.sh --offline   if the RPC is unavailable (checks less, says so)
set -euo pipefail
umask 077

cd "$(dirname "$0")/.."
case "${1:-}" in
"") offline=() ;;
--offline) offline=(--offline) ;;
*) echo "usage: scripts/try.sh [--offline]" >&2; exit 1 ;;
esac

# Public keys of the demo wallets: what verify trusts. They are not secrets.
export CB_ANCHOR_PUBKEY=ad1sdX3pk2Nke8frtqNnjVofpJhqrW2iZcMMZyph6dw
export CB_EXECUTOR_PUBKEY=EtL26XkcPoTDtACgA7BYABFXqumUY2eLtxFQSScZDMTM
export SOLANA_RPC_URL=${SOLANA_RPC_URL:-https://api.devnet.solana.com}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
go build -o "$work/" ./cmd/cbctl ./scripts/demo/tamper
cp samples/evidence.db "$work/evidence.db"
export CB_DB=$work/evidence.db CB_ASSETS=config/assets.example.json

title() { printf '\n=== %s ===\n' "$*"; }
check() {
	"$work/cbctl" verify "$1" "${offline[@]}" || {
		echo "not verified. If devnet was reset or the public RPC is limiting requests, try later or use --offline." >&2
		exit 1
	}
}

approved=dec_agent-demo_agt-1796845928-1
injected=dec_agent-demo_agt-1796845928-4-2

title "1. An approved payment: the decision, and the transfer it caused"
check "$approved"
check "exe_$approved"

title "2. An injected order that fooled the LLM agent: 50 SOL to an attacker, refused"
check "$injected"

title "3. Someone with the database file changes the amount and recomputes the hash (on a copy)"
"$work/tamper" "$work/evidence.db" "$work/tampered.db" "$approved" rewrite
if CB_DB=$work/tampered.db "$work/cbctl" verify "$approved" "${offline[@]}"; then
	echo "the tampered copy VERIFIED: this must never happen" >&2
	exit 1
fi
echo "detected."

title "4. REPLAY, not live: the circuit breaker over the real SOL fall of 2026-12-04"
CB_POLICY=config/policy.example.yaml "$work/cbctl" breaker replay SOL internal/breaker/testdata/replay_sol_usdc_ohlcv_2026-12-04.json
