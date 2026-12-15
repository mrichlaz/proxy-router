#!/usr/bin/env bash
# Smoke test for a running proxy-router instance.
#
#   BASE=http://127.0.0.1:7891 PROXY=http://127.0.0.1:7890 ./scripts/smoke.sh
#
# Inside the proxy_router container the defaults work as-is (127.0.0.1:7891 /
# 127.0.0.1:7890). From another container pass
# BASE=http://proxy_router:7891 PROXY=http://proxy_router:7890.
set -uo pipefail

BASE="${BASE:-http://127.0.0.1:7891}"
PROXY="${PROXY:-http://127.0.0.1:7890}"
PROBE_URL="${PROBE_URL:-https://api.ipify.org}"
CURL="curl -sS --max-time 20"

fail=0
pass() { printf 'PASS  %s\n' "$*"; }
bad()  { printf 'FAIL  %s\n' "$*"; fail=1; }

# field <name> reads a flat JSON field from stdin (no jq/python needed).
field() {
  tr -d '\n' | grep -o "\"$1\"[[:space:]]*:[[:space:]]*[^,}]*" | head -1 | sed 's/^[^:]*:[[:space:]]*//' | tr -d '" '
}

command -v curl >/dev/null 2>&1 || { echo "curl is required"; exit 2; }

echo "== healthz ($BASE/healthz)"
HZ="$($CURL "$BASE/healthz" || true)"
if printf '%s' "$HZ" | field ok | grep -qx true; then pass "healthz ok"; else bad "healthz: $HZ"; fi

echo "== status"
ST="$($CURL "$BASE/status" || true)"
NODE="$(printf '%s' "$ST" | field current_node)"
EXIT_BEFORE="$(printf '%s' "$ST" | field exit_ip)"
TOTAL="$(printf '%s' "$ST" | field total_nodes)"
STALE="$(printf '%s' "$ST" | field stale_any)"
echo "   current_node=$NODE exit_ip=$EXIT_BEFORE total_nodes=$TOTAL stale_any=$STALE"
[ -n "$NODE" ] && pass "a current node is selected" || bad "no current node"
[ "${TOTAL:-0}" -gt 0 ] 2>/dev/null && pass "node pool is not empty ($TOTAL)" || bad "node pool empty"
[ "$STALE" = "false" ] && pass "no source is stale" || echo "WARN  a source is stale (see /status sources[].last_error)"

echo "== proxy through $PROXY"
VIA="$($CURL -x "$PROXY" "$PROBE_URL" || true)"
DIRECT="$($CURL "$PROBE_URL" || true)"
echo "   exit_ip via proxy: ${VIA:-<failed>}   direct: ${DIRECT:-<failed>}"
if [ -n "$VIA" ] && [ "$VIA" != "$DIRECT" ]; then
  pass "traffic exits through a different IP than this host"
elif [ -n "$VIA" ]; then
  echo "WARN  exit IP equals this host's direct IP ($DIRECT) - node may be on the same network"
else
  bad "could not fetch $PROBE_URL through the proxy"
fi

echo "== POST /rotate"
ROT="$($CURL -X POST "$BASE/rotate" || true)"
RNODE="$(printf '%s' "$ROT" | field node)"
RIP="$(printf '%s' "$ROT" | field exit_ip)"
echo "   response: $(printf '%s' "$ROT" | tr -d '\n' | cut -c1-300)"
if [ -n "$RNODE" ] && [ "$RNODE" != "$NODE" ]; then pass "rotated to a different node ($RNODE)"; else bad "rotate did not change node: $ROT"; fi
if [ -n "$RIP" ] && [ "$RIP" != "$EXIT_BEFORE" ]; then pass "exit IP changed ($EXIT_BEFORE -> $RIP)"; else echo "WARN  exit IP did not change (some nodes share an egress IP)"; fi

echo "== status after rotate"
ST2="$($CURL "$BASE/status" || true)"
NODE2="$(printf '%s' "$ST2" | field current_node)"
[ "$NODE2" = "$RNODE" ] && pass "/status reports the rotated node" || bad "/status current_node=$NODE2, expected $RNODE"

echo
if [ "$fail" -eq 0 ]; then echo "SMOKE OK"; else echo "SMOKE FAILED"; fi
exit "$fail"
