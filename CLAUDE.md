# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

`README.md` is unusually complete (architecture diagrams, deploy runbook, JSON schema, config table). Read it for anything not covered here. This file captures the few things that bite you in practice.

## Commands

```sh
# Build the static service binary (CGO off so HTML + og.png embed into one file)
CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o ipmutton .

go test ./...                                    # all tests
go test -run TestClientIPIgnoresHeaderFromNetwork .   # single test (main pkg only)

# Regenerate the embedded share image (separate module, do NOT add to main go.mod)
cd tools/oggen && go run .       # reads map data from web/index.html, rewrites web/og.png
# then rebuild the main binary so it re-embeds the new image

# Build + ship to the live host (build, systemctl stop, install to /usr/local/bin, restart)
./deploy                         # runs sudo; needs the systemd unit installed
```

**Toolchain:** `go.mod` is pinned to `go 1.24` / `geoip2-golang/v2 v2.1.0` deliberately — newer releases of those modules (and `golang.org/x/image` in oggen) need Go 1.25. On a 1.24 toolchain set `GOTOOLCHAIN=local` so Go doesn't auto-download 1.25. Don't "upgrade" these to make a build pass.

## Architecture essentials

The whole service is **one file, `main.go`** (~550 lines): routing, IP detection, GeoIP lookups, and the JSON/text/HTML renderers. `web/index.html` and `web/og.png` are `//go:embed`-ed into the binary. No database, no template files on disk at runtime.

Three things are non-obvious and easy to break:

1. **The two-extra-hostnames trick.** A TCP connection is IPv4 *or* IPv6, never both, and a static page can't see the connecting address. So the page is published three ways and the browser JS fetches all three and merges: the main site via Cloudflare Tunnel (`ipmutton.com`), plus `v4.`/`v6.` probe hosts that go **straight to origin nginx** (DNS-only, no Cloudflare) to force each family. `IPV4_URL`/`IPV6_URL` are injected into the page so `connect-src` in the CSP can stay locked down. Changing the probe-host wiring means touching `main.go`, `nginx/ipcheck.conf`, *and* the page's CSP/JS together.

2. **Client-IP trust model (`clientIP` in main.go).** The address is the socket peer **unless** the peer is loopback (one of our own proxies), in which case a forwarded header is trusted: `CF-Connecting-IP` (from `cloudflared`) first, then `X-Client-IP` (from the nginx probe vhosts, which *clear* all `CF-*` headers). Honoring forwarded headers only from a loopback peer is what stops a direct visitor from spoofing their IP — preserve that invariant. TLS/HTTP/scheme metadata likewise comes from proxy-set headers (`X-Client-TLS-*`, `X-Forwarded-Proto`, `X-Client-HTTP-Version`), so those fields are empty when hit directly.

3. **Response format selection (`handle`).** `/api` or any `?format=json` → JSON (regardless of client); `User-Agent` starting with `curl/` → plain-text Unicode box table; otherwise the embedded HTML page. `/healthz` returns 204 with no body and no lookups — it's what the page pings every 5s for live RTT, keep it cheap.

## Config & runtime

All config is env vars (full table in README; live values in `env.txt` / `ipmutton.service`). The binary binds **loopback only** by default — only the local nginx/cloudflared proxies should reach it. GeoIP (`CITY_DB`/`ASN_DB`) and the server pin (`SERVER_IPV4`/`SERVER_IPV6`) are optional; omitting a DB cleanly disables that feature rather than erroring.

The `ipmutton.service` unit runs `DynamicUser=true` + `ProtectHome=true`, so the binary **must** install under `/usr/local/bin`, not `/home` — a binary under `/home` fails to exec with a misleading `203/EXEC` "No such file or directory".

`web/og.png` is served with `max-age=86400`; after changing it on a live server, purge Cloudflare's cache for `/og.png` or the old image serves for up to a day.
