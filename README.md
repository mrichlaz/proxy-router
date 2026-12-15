# proxy-router

One internal rotating HTTP/SOCKS5 proxy built from public free-node subscriptions, for
containers on the same EasyPanel network (9router proxy pools, Hermes, anything that takes
an `http://host:port` proxy).

It runs two processes in one container:

- **mihomo** (Clash Meta, pinned release + sha256) — the proxy engine. Mixed port `7890`
  (HTTP + SOCKS5), `allow-lan: true`, one `selector` group called `ROUTER` holding every
  node, `mode: rule` + `MATCH,ROUTER`. Its external controller listens on `127.0.0.1:9090`
  with a random per-start secret and is never exposed.
- **proxy-router** (Go, stdlib + `gopkg.in/yaml.v3`) — fetches the subscriptions, filters
  and dedupes nodes, renders the mihomo config, hot-reloads mihomo, probes the current
  node, fails over and serves the control API on `7891`.

No public domain, no volume, no secrets in the repo.

## EasyPanel: add the service

1. **Create → App**, name `proxy_router`, source **GitHub repo** `mrichlaz/proxy-router`
   branch `main`, build method **Dockerfile** (multi-arch; amd64 and arm64).
2. **Ports / Domains**: no domain. Add internal ports `7890` (proxy) and `7891` (control
   API). Do not publish them to the internet — only other containers on the same
   EasyPanel network need them.
3. **Environment**: leave the defaults (they work out of the box) or edit `SOURCES` to
   change where nodes come from. See the env table below.
4. **Deploy**. First start takes ~10 s: fetch both subscriptions, write the config, start
   mihomo, probe and select the first healthy node.
5. Verify from another container on the same network:
   `curl -x http://proxy_router:7890 https://api.ipify.org` → an exit IP that is not the
   VPS IP, and `curl http://proxy_router:7891/status`.

No volume is needed. `/data` inside the container only holds the generated `config.yaml`,
mihomo's `cache.db` and the validation scratch dir; it is rebuilt on every start.

## Using it

```bash
# HTTP proxy (also accepts SOCKS5 on the same port)
curl -x http://proxy_router:7890 https://api.ipify.org

# rotate to the next healthy node, then check again
curl -X POST http://proxy_router:7891/rotate
curl -x http://proxy_router:7890 https://api.ipify.org
```

**9router proxy pool**: add one pool entry pointing at `http://proxy_router:7890` (the
container's internal hostname and mixed port). 9router's HTTP proxy entries take
`host:port`, so use host `proxy_router`, port `7890`, no auth. Every request through that
entry uses the currently selected node; the node is sticky until it fails two probes in a
row or you call `POST /rotate`, so a pool entry stays stable across a request/retry burst
instead of hopping IPs per request.

## Control API (`:7891`, internal, no auth)

| method | path | meaning |
|---|---|---|
| GET | `/healthz` | `200 {"ok":true,"current_node":...,"mihomo_pid":...}`; `503` if mihomo is down or nothing is selected |
| GET | `/status` | current node, exit IP, latency, healthy/dead counts, total nodes, last refresh, mihomo PID/uptime, and per source: `last_ok`, `age_s`, `node_count`, `stale`, `url_used`, `last_error` |
| POST | `/rotate` | probe the next candidates, switch to the lowest-latency healthy node different from the current one, verify the exit IP changed. Returns `{node, type, server, country, exit_ip, latency_ms, previous_node, previous_exit_ip, exit_ip_changed, candidate_delay_ms}` |
| POST | `/rotate?country=JP` | same, restricted to nodes tagged JP (see *Country filter*) |
| GET | `/nodes` | node list: `name, type, server, port, country, source, status, latency_ms, last_check, current`. Query: `status=healthy\|dead`, `country=XX`, `sort=latency`, `limit` (default 200, max 5000), `offset` |
| POST | `/refresh` | fetch all sources now and apply changes (same code path as the 3 h timer) |

Errors: `404` when a country filter matches nothing healthy, `503` when no healthy
candidate exists, `502` when candidates exist but none could be verified.

## Sources

`SOURCES` is a `;`-separated list of `name=url1,url2,...`. URLs after the first are a
**fallback chain**, tried in order when the previous one fails (404, 5xx after a retry,
empty body, undecodable body). Conditional GET is used for the URL that produced the
current list (`ETag` / `If-Modified-Since` → `304` means "unchanged, still fresh").

Default:

```
freeharbor=https://raw.githubusercontent.com/Leechuihui/FreeHarbor/main/clients/clash.yaml,https://github.com/Leechuihui/FreeHarbor/raw/main/clients/clash.yaml,https://api.github.com/repos/Leechuihui/FreeHarbor/contents/clients/clash.yaml;au1rxx=https://raw.githubusercontent.com/Au1rxx/free-vpn-subscriptions/main/output/clash.yaml,https://github.com/Au1rxx/free-vpn-subscriptions/raw/main/output/clash.yaml,https://api.github.com/repos/Au1rxx/free-vpn-subscriptions/contents/output/clash.yaml
```

- The `api.github.com/repos/<o>/<r>/contents/<path>` URL returns JSON with a base64
  `content` field; the fetcher unwraps it. (`github.com/<o>/<r>/raw/...` has returned 404
  for some repos while `raw.githubusercontent.com` works — hence the ordered chain.)
- Both defaults are Clash YAML with a top-level `proxies:` list. Parsed entries are
  filtered to proxy types mihomo can run (`ss, ssr, vmess, vless, trojan, hysteria,
  hysteria2, tuic, anytls, snell, http, socks5, wireguard`), with required fields checked
  per type (`vless/vmess` need `uuid`, `trojan` a `password`, `ss` a `cipher`+`password`,
  `hysteria2` a `password`/`auth`, …). Malformed entries are dropped.
- Duplicates are collapsed by `(type, server, port, hash(credentials + transport))`, so a
  node offered by both sources appears once. With the two default sources: 370 + 1714
  parsed → **1120 unique nodes**.
- Node names are rewritten to unique ASCII-safe ids: `<source>/<sanitised name>`
  (e.g. `freeharbor/VMESS-32ms-001`, `au1rxx/trojan-2155404670`). The original name is
  kept for country guessing.

### Stale-while-error

A source that fails (all fallback URLs down, parse error, zero usable nodes) or whose node
count collapses to **< 20 %** of its previous count keeps its previous node list. The
source is flagged `stale: true` with `last_error` in `/status`, the merged pool is not
emptied, and the next refresh that succeeds clears the flag. A source that has never
succeeded simply contributes nothing.

### Changing sources

Edit `SOURCES` in EasyPanel and redeploy the container — no rebuild. Or restart with the
new value locally. `POST /refresh` applies changes without a restart when the *content*
changes upstream.

### Country filter

`POST /rotate?country=JP` matches nodes whose original name carries a flag emoji, a
country word (`Japan`, `Singapore`, …) or an ISO code token (`US-01`, `node_DE`), plus
every node of a source whose name hints a country: `jp-1`, `us_2`, `au1rxx-jp`, `jp`.

The Au1rxx repo publishes per-country collections, so adding JP nodes is:

```
SOURCES=freeharbor=<urls>;au1rxx=<urls>;jp-1=https://raw.githubusercontent.com/Au1rxx/free-vpn-subscriptions/main/output/country/JP/clash-0001.yaml;jp-2=https://raw.githubusercontent.com/Au1rxx/free-vpn-subscriptions/main/output/country/JP/clash-0002.yaml;jp-3=https://raw.githubusercontent.com/Au1rxx/free-vpn-subscriptions/main/output/country/JP/clash-0003.yaml
```

(Each chunk is its own source because the comma list is a fallback chain, not a merge.)
The default two sources carry no country tags, so `?country=` returns 404 until such a
source is added.

## Environment

| variable | default | meaning |
|---|---|---|
| `SOURCES` | freeharbor + au1rxx (see above) | `;`-separated `name=url[,fallback...]` |
| `REFRESH_INTERVAL` | `3h` | source refresh period (Go duration or bare seconds) |
| `PROBE_INTERVAL` | `60s` | how often the current node is probed through the proxy |
| `PROBE_TIMEOUT` | `8s` | timeout of that probe |
| `FAIL_THRESHOLD` | `2` | consecutive probe failures before automatic failover |
| `FETCH_TIMEOUT` | `30s` | per-request timeout for source downloads (2 attempts per URL) |
| `PROBE_URL` | `https://api.ipify.org` | probe through the local proxy; its body is the exit IP |
| `DELAY_URL` | `http://www.gstatic.com/generate_204` | candidate latency probe via mihomo's delay API |
| `NODE_TIMEOUT` | `5s` | per-candidate delay probe timeout |
| `ROTATE_BATCH` | `24` | candidates probed per batch |
| `ROTATE_CONCURRENCY` | `16` | parallel delay probes per batch |
| `ROTATE_BATCHES` | `3` | batches scanned before giving up (72 candidates) |
| `MAX_NODES` | `2000` | cap on the merged pool written to mihomo (round-robin per source); `0` = no cap |
| `MIXED_PORT` | `7890` | HTTP + SOCKS5 listen port |
| `CONTROL_PORT` | `7891` | control API port (`CONTROL_ADDR` overrides the whole address) |
| `CONTROLLER_PORT` | `9090` | mihomo external controller, always bound to `127.0.0.1` |
| `DATA_DIR` | `/data` | config + mihomo cache |
| `MIHOMO_BIN` | `mihomo` | mihomo binary path |
| `MIHOMO_SECRET` | random per start | controller secret, set only to pin it |
| `GROUP_NAME` | `ROUTER` | selector group name |

## Behaviour

- **Selection**: `ROUTER` is a mihomo `selector`; the wrapper writes the choice with
  `PUT /proxies/ROUTER`. On start it probes the first batch of candidates and selects the
  lowest-latency healthy one, then verifies the exit IP through the proxy.
- **Failover**: every `PROBE_INTERVAL` the current node is probed end-to-end through
  `127.0.0.1:7890`. On `FAIL_THRESHOLD` consecutive failures the wrapper probes the next
  batches via mihomo's delay API, switches to the lowest-latency healthy candidate,
  verifies it, and logs `failover: switched <old> -> <new>`. If verification fails it tries
  the next candidate (up to 3).
- **Rotate**: `POST /rotate` probes the next `ROTATE_BATCH` candidates after the current
  one, picks the lowest-latency healthy node, switches, and verifies the exit IP differs
  from the previous one (up to 5 candidates; `exit_ip_changed:false` is returned if they
  all share an egress IP).
- **Hot reload**: when a refresh changes any source list, the merged config is written to
  `config.candidate.yaml`, validated with `mihomo -t` (in a separate scratch dir so the
  live `cache.db` is untouched), then installed and applied with
  `PUT /configs?force=true`. The mihomo process is **not restarted** (PID unchanged) and
  the current selection is restored if that node still exists. If validation fails the
  offending node is isolated by bisection and dropped (up to 8); if that cannot isolate a
  single node the previous config stays live.
- **Supervision**: if mihomo exits, the wrapper restarts it with backoff (1 s → 30 s).

## Resource use (measured on linux/arm64, mihomo v1.19.35)

| pool | nodes | mihomo RSS | wrapper RSS | total |
|---|---|---|---|---|
| default sources (freeharbor 370 + au1rxx 1714 raw) | 1120 unique | 56 MB | 48 MB | ~104 MB |
| Au1rxx `all-verified` 7 chunks (10 858 parsed) | 3554 unique | 71 MB | 130 MB | ~201 MB |

A 512 MB container is comfortable with the defaults. `MAX_NODES` caps what mihomo holds
(the config is a `select` group, so mihomo does **not** url-test all nodes — nothing is
probed until the wrapper asks). The wrapper's memory is dominated by the parsed node maps
of every source, which is why the 10.8k-node measurement is higher.

Note: `DELAY_URL` matters. With `https://api.ipify.org` as the candidate probe, 0/24 JP
nodes passed a 5 s delay test; with `http://www.gstatic.com/generate_204`, 2/24 passed at
~75 ms. The HTTPS exit-IP check still happens, but only for the node actually selected.

## Run locally without Docker

```bash
go build -o bin/proxy-router .
MIHOMO_BIN=/usr/local/bin/mihomo DATA_DIR=./data ./bin/proxy-router
# other ports: MIXED_PORT=17890 CONTROL_PORT=17891 CONTROLLER_PORT=19090
```

mihomo v1.19.35 for linux/amd64 or linux/arm64:
`https://github.com/MetaCubeX/mihomo/releases/download/v1.19.35/mihomo-linux-<arch>-v1.19.35.gz`

## Tests

```bash
go test ./...      # parser/filter/dedupe/ids/country, source fallback + 304 + retries,
                   # rotate/failover/country-filter/stale/collapse/config rendering
./scripts/smoke.sh # against a running instance (BASE, PROXY env override the targets)
```

`scripts/smoke.sh` checks `/healthz`, `/status`, an exit IP different from the host's,
`POST /rotate` changing the node and exit IP, and `/status` agreeing afterwards.

## Layout

```
main.go                        entrypoint (env config, signals)
internal/nodes/                Clash YAML parsing, filtering, dedupe, ids, country guess, cap
internal/sources/              SOURCES parsing, fallback fetch, conditional GET, retries
internal/mihomo/               controller client (select/delay/reload) + process supervisor
internal/router/               config, refresh loop, probe/failover/rotate, control API
scripts/smoke.sh               smoke test against a running instance
Dockerfile                     multi-arch build, pinned mihomo + sha256
```
