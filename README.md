# IP Mutton

A small, self-contained Go service (behind nginx + Cloudflare Tunnel) that shows a
visitor the connection the rest of the internet sees: their **IPv4 and IPv6
address**, approximate **location**, **ISP / ASN**, **reverse DNS**, **TLS/HTTP**
details, the **Cloudflare edge** they hit, and a **live round-trip** time to the
origin — rendered as a polished web page, as JSON, or as a plain-text table for
`curl`.

![IP Mutton](web/og.png)

- **No runtime network dependencies** other than a single reverse-DNS lookup — GeoIP is a memory-mapped local database, and the web page makes **zero third-party requests** (a strict CSP enforces it).
- **One static binary** (`CGO_ENABLED=0`) with the HTML page and share image embedded.
- Runs as an unprivileged, sandboxed `systemd` service in **~12 MB** of RAM.

---

## Contents

- [What it shows](#what-it-shows)
- [How it works](#how-it-works)
  - [Architecture](#architecture)
  - [Why two extra hostnames (`v4` / `v6`)](#why-two-extra-hostnames-v4--v6)
  - [Request flow & response formats](#request-flow--response-formats)
  - [Client-IP trust model](#client-ip-trust-model)
  - [The web page (live behaviour)](#the-web-page-live-behaviour)
  - [Server location & what round-trip means](#server-location--what-round-trip-means)
- [Endpoints](#endpoints)
- [Configuration](#configuration)
- [Build](#build)
- [Deploying on a new server](#deploying-on-a-new-server)
- [Regenerating the share image](#regenerating-the-share-image)
- [Repository layout](#repository-layout)
- [Notes & caveats](#notes--caveats)

---

## What it shows

| Section | Fields |
|---|---|
| **Hero** | IPv4 address (amber) and IPv6 address (aqua), each with a copy button and a live `round-trip · NN ms to <city>` line |
| **Map** | Dotted world map with a pin for *you* and a pin for the *server*, a connecting arc, the great-circle distance, and the fibre speed-of-light floor for that distance |
| **Connection details** | Network · ISP (name + ASN), Reverse DNS (per-family, colour-coded), Protocol (scheme + HTTP version), Encryption (TLS version + cipher), Cloudflare edge (colo · country · ray), Server time (UTC), User agent |
| **Common questions** | Short FAQ, kept identical to the FAQPage structured data by a test. The `curl` and JSON reference lives at `/docs` |

---

## How it works

### Architecture

A single connection only ever uses **one** address family, and a static page
can't learn the connecting address at all. So the page is published two ways at
once: the main site through **Cloudflare Tunnel**, plus two **direct,
DNS-only** probe hostnames that force IPv4 and IPv6 respectively. The browser
queries all three and combines the answers.

```mermaid
flowchart TD
    subgraph Browser
      P[ipmutton.com page JS]
    end

    P -- "GET ipmutton.com (main view)" --> CF[Cloudflare edge]
    P -- "GET v4.ipmutton.com (forces IPv4)" --> N4
    P -- "GET v6.ipmutton.com (forces IPv6)" --> N6

    CF -- "Cloudflare Tunnel (cloudflared)" --> GO

    subgraph Origin server
      N4["nginx :443  (v4.ipmutton.com, A only)"] --> GO
      N6["nginx :443  (v6.ipmutton.com, AAAA only)"] --> GO
      GO["ipmutton (Go)<br/>127.0.0.1:8080"]
      DB[("GeoLite2 City + ASN<br/>/var/lib/GeoIP (mmap)")]
      GO -. lookups .-> DB
    end
```

- **`ipmutton.com`** → Cloudflare (proxied) → `cloudflared` tunnel → `127.0.0.1:8080`. Cloudflare supplies `CF-Connecting-IP`, `CF-Ray`, `CF-IPCountry`.
- **`v4.ipmutton.com`** (A record only) and **`v6.ipmutton.com`** (AAAA record only) → straight to the origin's nginx, which terminates TLS and proxies to `127.0.0.1:8080`. These bypass Cloudflare entirely.
- The Go service binds **loopback only**; nothing reaches it except the two local reverse proxies.

### Why two extra hostnames (`v4` / `v6`)

Because a TCP connection is either IPv4 or IPv6, never both. By giving
`v4.ipmutton.com` only an `A` record and `v6.ipmutton.com` only an `AAAA`
record, a fetch to each is *guaranteed* to travel over that family — so the
backend reports the address used for that specific request, and the unused
family comes back `null`. The page fetches both and shows you each.

### Request flow & response formats

`/` decides what to return based on the request:

```mermaid
flowchart TD
    R[Request to /] --> A{path == /api OR ?format=json}
    A -- yes --> J[JSON]
    A -- no --> C{User-Agent starts with curl/}
    C -- yes --> T[Plain-text box table]
    C -- no --> H[HTML page]
```

- **HTML** — the embedded `web/index.html`, with the probe URLs injected.
- **JSON** — `application/json`; the full snapshot (see schema below). Served for `/api` or any `?format=json`, regardless of user agent.
- **Plain text** — a Unicode box-drawing table, auto-selected when the `User-Agent` begins with `curl/`.

<details>
<summary>JSON schema</summary>

```json
{
  "ipv4": "203.0.113.10",
  "ipv6": null,
  "address_family": "IPv4",
  "reverse_dns": "cpe-203-0-113-10.example.net",
  "geolocation": {
    "city": "Austin", "region": "Texas", "country": "United States",
    "country_code": "US", "postal_code": "78701",
    "time_zone": "America/Chicago", "latitude": 30.27, "longitude": -97.74
  },
  "isp": { "name": "Example Broadband", "asn": 64500, "network": "203.0.113.0/24" },
  "server": { "location": "Tampa, Florida, United States", "latitude": 28.01, "longitude": -82.49 },
  "http_version": "HTTP/2.0",
  "scheme": "https",
  "tls_version": "TLS 1.3",
  "tls_cipher": "TLS_AES_128_GCM_SHA256",
  "server_time_utc": "2026-06-19T20:19:30Z",
  "cloudflare": { "ray_id": "...", "colo": "DFW", "country": "US" },
  "browser": { "language": "en-US", "platform": "macOS", "global_privacy_control": "...", "do_not_track": "..." },
  "user_agent": "Mozilla/5.0 ..."
}
```

`tls_*`, `http_version`, `scheme`, and `cloudflare.*` are populated from headers
set by the proxy in front (see below); fields are omitted/empty when not
available for a given path.
</details>

### Client-IP trust model

The address is taken from the socket peer **unless** that peer is loopback
(i.e. one of our own local proxies), in which case a forwarded header is
trusted:

- `cloudflared` sets **`CF-Connecting-IP`** (checked first).
- The direct nginx probe hosts **clear** all `CF-*` headers and set
  **`X-Client-IP`** to the real socket peer (`$remote_addr`).

Because forwarded headers are honoured **only from a loopback peer**, a visitor
hitting the origin directly cannot spoof their address — their headers are
ignored and the socket peer is used. (`clientIP` in `main.go`.)

### The web page (live behaviour)

`web/index.html` is a single self-contained file (inline CSS/JS, no external
assets). On load it injects `endpoints = {v4: IPV4_URL, v6: IPV6_URL}` and:

- **Fetches the full snapshot** from the v4 host, the v6 host, and the main
  origin, and paints the two IP cards, the map, and the connection details.
- **Map** is drawn on a `<canvas>` from a **bit-packed world-land mask** (~1.3 KB)
  embedded directly in the page — no tile server, no third-party request. Your
  location and the server are pinned and joined by an arc; the caption shows the
  distance and the fibre light-speed floor (`distance ÷ 100 ms`, ≈ 200,000 km/s
  round-trip).
- **Live round-trip** pings the lightweight `/healthz` endpoint (HTTP 204, no
  body, no lookups) on each family's host every 5 s, so the figure settles to
  the true RTT after the one-time connection setup.
- **Refreshes the whole snapshot** when the network may have changed — on the
  `online` event, on `visibilitychange` (returning to the tab),
  on `navigator.connection`'s `change` event, and on a 30 s heartbeat — so the
  IP/location/ISP update when, say, a phone hands off Wi-Fi → cellular. (Pings
  and the heartbeat pause while the tab is hidden.)
- A strict **Content-Security-Policy** (`default-src 'self'`, `connect-src` only
  the two probe hosts) makes the "no third-party requests" promise enforceable.

### Server location & what round-trip means

The `v4`/`v6` probes hit the **origin directly** (no Cloudflare in the path), so
the measured round-trip is genuinely *you ↔ the origin box* — not a Cloudflare
edge. To give that number a destination, the service geolocates **its own**
public IP(s) (`SERVER_IPV4` / `SERVER_IPV6`) in the same City database once at
startup and exposes it as `server` in the JSON; the page pins it on the map and
labels the RTT `… to <city>`. (The Cloudflare edge colo shown under Connection
details is a separate thing — that's only the path for the main HTML page.)

---

## Endpoints

| Path | Response |
|---|---|
| `GET /` | HTML page (browsers) · plain-text table (`curl`) |
| `GET /?format=json` | JSON snapshot (any client) |
| `GET /api` | JSON snapshot (alias of the above) |
| `GET /docs` | API and curl documentation page (static HTML, embedded) |
| `GET /healthz` | `204 No Content` — used by the page's live-RTT ping |
| `GET /og.png` | OpenGraph/share image (1200×630 PNG, embedded) |
| `GET /favicon.ico` | Site icon (16/32/48 px, embedded) |

Append `?format=json` to **any** host, e.g. `curl 'https://v4.ipmutton.com/?format=json'` for IPv4-only JSON.

---

## Configuration

All configuration is via environment variables (see `ipmutton.service` / `env.txt`).

| Variable | Default | Purpose |
|---|---|---|
| `LISTEN_ADDR` | `127.0.0.1:8080` | Bind address. Keep it on loopback — only the local proxies should reach it. |
| `PUBLIC_ORIGIN` | *(none)* | The **only** `Origin` allowed to read the `v4`/`v6` JSON cross-origin (CORS). Set to `https://ipmutton.com`. |
| `IPV4_URL` | *(none)* | URL of the IPv4-only probe host, injected into the page (`https://v4.ipmutton.com`). |
| `IPV6_URL` | *(none)* | URL of the IPv6-only probe host (`https://v6.ipmutton.com`). |
| `CITY_DB` | *(none)* | Path to `GeoLite2-City.mmdb`. Omit to disable geolocation. |
| `ASN_DB` | *(none)* | Path to `GeoLite2-ASN.mmdb`. Omit to disable ISP/ASN. |
| `SERVER_IPV4` | *(none)* | This origin's public IPv4 — geolocated for the "server" pin and the distance. |
| `SERVER_IPV6` | *(none)* | This origin's public IPv6 (used if the v4 lookup yields nothing). |

---

## Build

Requires **Go 1.24+** and the free **GeoLite2-City** and **GeoLite2-ASN** `.mmdb`
databases from MaxMind (for runtime, not build).

```sh
go mod download
CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o ipmutton .
go test ./...
```

> **Toolchain note:** `go.mod` is pinned to `go 1.24` and `geoip2-golang/v2 v2.1.0`
> on purpose — the newest releases of that module (and of `golang.org/x/image`
> used by the image generator) require Go 1.25. If you build with a 1.24
> toolchain, set `GOTOOLCHAIN=local` so Go doesn't try to auto-download 1.25.

---

## Deploying on a new server

Target: Debian/Ubuntu with `nginx`, `cloudflared`, and `certbot`. Adjust paths/names as needed.

### 1. DNS

| Name | Record | Cloudflare proxy | Points at |
|---|---|---|---|
| `ipmutton.com` | (via Tunnel) | **Proxied** (orange) | the Cloudflare Tunnel |
| `v4.ipmutton.com` | `A` only | **DNS only** (grey) | server's public IPv4 |
| `v6.ipmutton.com` | `AAAA` only | **DNS only** (grey) | server's public IPv6 |

The probe hosts **must be DNS-only** — they have to reach the origin directly for the family-forcing trick (and for the TLS cert challenge) to work.

Cloudflare terminates TLS for the main site and doesn't pass the details on by
default, so `curl https://ipmutton.com` would show a blank TLS row. Add a
**Request Header Transform Rule** matching `(http.host eq "ipmutton.com" and ssl)`
that sets these headers dynamically:

| Header | Value |
|---|---|
| `X-Client-TLS-Version` | `cf.tls_version` |
| `X-Client-TLS-Cipher` | `cf.tls_cipher` |
| `X-Client-HTTP-Version` | `http.request.version` |

### 2. GeoIP databases

Create a free [MaxMind](https://www.maxmind.com/en/geolite2/signup) account and
license key, then install `geoipupdate`. On Debian it's in the `contrib` section
and includes a timer that runs every Wednesday and Saturday.

```sh
sudo apt install geoipupdate
sudo chmod 600 /etc/GeoIP.conf
sudoedit /etc/GeoIP.conf
```

```
AccountID  <your account id>
LicenseKey <your license key>
EditionIDs GeoLite2-City GeoLite2-ASN
```

The service opens the databases **only at startup**, so it has to be restarted
to pick up new ones. Have systemd do that after each successful update:

```sh
sudo tee /etc/systemd/system/ipmutton-geoip.service >/dev/null <<'UNIT'
[Unit]
Description=Restart ipmutton to load updated GeoIP databases

[Service]
Type=oneshot
ExecStart=/usr/bin/systemctl try-restart ipmutton.service
UNIT
sudo mkdir -p /etc/systemd/system/geoipupdate.service.d
sudo tee /etc/systemd/system/geoipupdate.service.d/ipmutton.conf >/dev/null <<'UNIT'
[Unit]
OnSuccess=ipmutton-geoip.service
UNIT
sudo systemctl daemon-reload
sudo systemctl start geoipupdate   # first download
ls -l /var/lib/GeoIP/              # expect both .mmdb files, world-readable
```

### 3. Build & install the binary

```sh
CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o ipmutton .
sudo install -m 0755 ipmutton /usr/local/bin/ipmutton
```

> Install to `/usr/local/bin`, **not** under `/home`. The service runs with
> `ProtectHome=true`, which makes `/home` invisible to it — a binary there fails
> to exec with a misleading "No such file or directory" (`status=203/EXEC`).

### 4. systemd service

```sh
sudo cp ipmutton.service /etc/systemd/system/ipmutton.service
sudoedit /etc/systemd/system/ipmutton.service   # set SERVER_IPV4/IPV6 + your domains
sudo systemctl daemon-reload
sudo systemctl enable --now ipmutton
ps -o user= -p "$(systemctl show -p MainPID --value ipmutton)"   # expect a non-root user
```

The unit uses `DynamicUser=true` (a throwaway unprivileged account per run) plus
`ProtectSystem=strict`, `ProtectHome=true`, `PrivateTmp=true`,
`NoNewPrivileges=true`, and `ReadOnlyPaths=/var/lib/GeoIP`. No account to create.

### 5. nginx + TLS for the probe hosts

Obtain one certificate covering both probe names, then install the full config.

```sh
sudo mkdir -p /var/www/certbot
# (a) bootstrap: HTTP-only vhost that serves the ACME challenge
sudo cp nginx/ipcheck-bootstrap.conf /etc/nginx/conf.d/ipcheck.conf
sudo nginx -t && sudo systemctl reload nginx

# (b) issue the cert (named "ipmutton-probes" to match ipcheck.conf)
sudo certbot certonly --webroot -w /var/www/certbot \
  --cert-name ipmutton-probes \
  -d v4.ipmutton.com -d v6.ipmutton.com

# (c) swap in the real TLS config
sudo cp nginx/ipcheck.conf /etc/nginx/conf.d/ipcheck.conf
sudo nginx -t && sudo systemctl reload nginx
```

`nginx/ipcheck.conf` redirects `:80 → :443`, terminates TLS for each probe host,
clears any visitor-supplied `CF-*` headers, and forwards the real peer plus
TLS/HTTP metadata (`X-Client-IP`, `X-Forwarded-Proto`, `X-Client-TLS-*`,
`X-Client-HTTP-Version`) to `127.0.0.1:8080`.

### 6. Cloudflare Tunnel for the main site

Route `ipmutton.com` to the backend in your `cloudflared` config:

```yaml
# ~/.cloudflared/config.yml
tunnel: <tunnel-id>
credentials-file: /root/.cloudflared/<tunnel-id>.json
ingress:
  - hostname: ipmutton.com
    service: http://127.0.0.1:8080
  - service: http_status:404
```

```sh
cloudflared tunnel route dns <tunnel-id> ipmutton.com
sudo systemctl restart cloudflared
```

### 7. Verify

```sh
curl -s http://127.0.0.1:8080/healthz -o /dev/null -w '%{http_code}\n'   # 204
curl  https://v4.ipmutton.com                                            # IPv4 table
curl  https://v6.ipmutton.com                                            # IPv6 table
curl 'https://ipmutton.com/?format=json'                                 # JSON via Cloudflare
```

---

## Regenerating the share image

`web/og.png` is a build-time artifact, embedded into the binary and served at
`/og.png`. It's produced by a **separate Go module** in `tools/oggen/` so the
image library (`golang.org/x/image`) never becomes a dependency of the service.

```sh
cd tools/oggen && go run .     # reads the map data from web/index.html, rewrites web/og.png
# then rebuild the main binary so it re-embeds the new image
```

Requires the DejaVu fonts (`fonts-dejavu-core` on Debian). After changing the
image on a live server, **purge Cloudflare's cache** for `https://ipmutton.com/og.png`
(it's served with `max-age=86400`), or it will serve the old one for up to a day.

The **favicon** (`web/favicon.ico`, served at `/favicon.ico`) is generated the
same way by a dependency-free module in `tools/favgen/` — it reproduces the
header mark (dark cloud on the aqua→amber tile) at 16/32/48 px:

```sh
cd tools/favgen && go run .    # rewrites web/favicon.ico; rebuild to re-embed
```

---

## Repository layout

```
main.go                      HTTP service: routing, IP detection, GeoIP, JSON/text/HTML
main_test.go                 unit tests (IP trust, format selection, template render)
web/index.html               the embedded single-file web page (CSS + JS inline)
web/og.png                   embedded OpenGraph share image
web/favicon.ico              embedded site icon (16/32/48 px)
nginx/ipcheck.conf           production nginx for the v4/v6 probe hosts (TLS)
nginx/ipcheck-bootstrap.conf HTTP-only nginx for the first cert issuance
ipmutton.service             systemd unit (DynamicUser, hardened)
env.txt                      the same env vars in one line, for reference
tools/oggen/                 standalone module that renders web/og.png
tools/favgen/                standalone module that renders web/favicon.ico
go.mod / go.sum              pinned to Go 1.24 / geoip2 v2.1.0
```

---

## Notes & caveats

- **The one runtime network dependency** is the reverse-DNS lookup
  (`net.DefaultResolver.LookupAddr`, bounded to 750 ms). Everything else is local
  (mmap'd GeoIP) or header-derived. Drop it if you want the service to do zero
  network I/O per request.
- **The `curl` table uses Unicode box-drawing** and `charset=utf-8`; it renders
  in any modern terminal but is no longer Markdown-pasteable.
- **The share image is cached** by Cloudflare for 24 h — purge on change.
- **GeoIP is approximate**: location reflects network registration (your
  provider's POP), not your doorstep; the ASN org is a good lightweight stand-in
  for the ISP name (exact ISP names need MaxMind's commercial DB).
- **`SERVER_IPV4` / `SERVER_IPV6` in `env.txt` and `ipmutton.service` are
  placeholders** (`203.0.113.10` / `2001:db8::1`, from the RFC documentation
  ranges). Set them to your origin's real public IPs when you deploy, or omit them
  to disable the server pin.

---

## License

[MIT](LICENSE) — do whatever you like; no warranty. The bundled GeoIP databases
are **not** covered: they're MaxMind's GeoLite2 data, downloaded separately under
their own license (and git-ignored, never redistributed here).
