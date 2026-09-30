package main

import (
	"context"
	"crypto/tls"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/oschwald/geoip2-golang/v2"
)

// The page and images are compiled into the binary, so there are no files to
// deploy alongside it and nothing is read from disk at request time.
//
//go:embed web/index.html web/og.png web/favicon.ico
var assets embed.FS

type location struct {
	City        string   `json:"city,omitempty"`
	Region      string   `json:"region,omitempty"`
	Country     string   `json:"country,omitempty"`
	CountryCode string   `json:"country_code,omitempty"`
	PostalCode  string   `json:"postal_code,omitempty"`
	TimeZone    string   `json:"time_zone,omitempty"`
	Latitude    *float64 `json:"latitude,omitempty"`
	Longitude   *float64 `json:"longitude,omitempty"`
}

type provider struct {
	Name    string `json:"name,omitempty"`
	ASN     uint   `json:"asn,omitempty"`
	Network string `json:"network,omitempty"`
}

type serverLocation struct {
	Location  string   `json:"location,omitempty"`
	Latitude  *float64 `json:"latitude,omitempty"`
	Longitude *float64 `json:"longitude,omitempty"`
}

type cloudflareInfo struct {
	RayID   string `json:"ray_id,omitempty"`
	Colo    string `json:"colo,omitempty"`
	Country string `json:"country,omitempty"`
}

type browserInfo struct {
	Language string `json:"language,omitempty"`
	Platform string `json:"platform,omitempty"`
	DNT      string `json:"do_not_track,omitempty"`
	GPC      string `json:"global_privacy_control,omitempty"`
}

// response is the full connection snapshot, serialized as-is for JSON and
// reformatted for the text table and HTML page. Exactly one of IPv4/IPv6 is
// set — a TCP connection is one family or the other, never both; the browser
// gets both by querying the v4/v6 probe hosts separately. HTTPVersion, Scheme,
// TLS* and Cloudflare come from headers set by the proxy in front, so they are
// empty on paths that don't supply them (e.g. TLS details via the tunnel).
type response struct {
	IPv4          *string         `json:"ipv4"`
	IPv6          *string         `json:"ipv6"`
	AddressFamily string          `json:"address_family"`
	ReverseDNS    string          `json:"reverse_dns,omitempty"`
	Location      location        `json:"geolocation"`
	ISP           provider        `json:"isp"`
	Server        *serverLocation `json:"server,omitempty"`
	HTTPVersion   string          `json:"http_version,omitempty"`
	Scheme        string          `json:"scheme,omitempty"`
	TLSVersion    string          `json:"tls_version,omitempty"`
	TLSCipher     string          `json:"tls_cipher,omitempty"`
	ServerTime    string          `json:"server_time_utc"`
	Cloudflare    cloudflareInfo  `json:"cloudflare"`
	Browser       browserInfo     `json:"browser"`
	UserAgent     string          `json:"user_agent"`
}

// app holds everything resolved once at startup. city/asn are nil when the
// corresponding database isn't configured — each lookup site checks for nil,
// so a missing DB disables that feature instead of erroring. reverseLookup is
// a field (rather than a direct call) so tests can stub it out.
type app struct {
	city          *geoip2.Reader
	asn           *geoip2.Reader
	page          *template.Template
	publicOrigin  string // the only Origin allowed to read JSON cross-origin
	ipv4URL       string // injected into the page: probe host forcing IPv4
	ipv6URL       string // injected into the page: probe host forcing IPv6
	server        *serverLocation
	reverseLookup func(context.Context, string) ([]string, error)
}

func main() {
	a := &app{
		publicOrigin:  strings.TrimSuffix(env("PUBLIC_ORIGIN", ""), "/"),
		ipv4URL:       strings.TrimSuffix(env("IPV4_URL", ""), "/"),
		ipv6URL:       strings.TrimSuffix(env("IPV6_URL", ""), "/"),
		reverseLookup: net.DefaultResolver.LookupAddr,
	}
	a.city = openDB(os.Getenv("CITY_DB"))
	a.asn = openDB(os.Getenv("ASN_DB"))
	defer closeDB(a.city)
	defer closeDB(a.asn)
	a.server = a.lookupServer()
	if a.server != nil {
		log.Printf("server location: %s", a.server.Location)
	}

	page, err := template.ParseFS(assets, "web/index.html")
	if err != nil {
		log.Fatal(err)
	}
	a.page = page

	mux := http.NewServeMux()
	// /healthz is what the page pings every 5s to measure live RTT: 204, no
	// body, no lookups — keep it as close to a raw round-trip as possible.
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("/og.png", serveOG)
	mux.HandleFunc("/favicon.ico", serveFavicon)
	mux.HandleFunc("/robots.txt", serveRobots)
	mux.HandleFunc("/sitemap.xml", serveSitemap)
	mux.HandleFunc("/", a.handle)

	// Loopback by default: only the local proxies (cloudflared, the nginx
	// probe vhosts) should be able to reach the service directly.
	server := &http.Server{
		Addr:              env("LISTEN_ADDR", "127.0.0.1:8080"),
		Handler:           securityHeaders(mux),
		ReadHeaderTimeout: 3 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	log.Printf("ipcheck listening on %s", server.Addr)
	log.Fatal(server.ListenAndServe())
}

// handle picks the response format: /api or ?format=json always gets JSON
// (regardless of client), a curl User-Agent gets the plain-text table, and
// everything else gets the embedded HTML page.
func (a *app) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/api" {
		http.NotFound(w, r)
		return
	}
	if r.URL.Path == "/api" || r.URL.Query().Get("format") == "json" {
		a.writeJSON(w, r)
		return
	}
	if strings.HasPrefix(strings.ToLower(r.UserAgent()), "curl/") {
		a.writeText(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	// Server-render this request's basics into the HTML so crawlers (and the
	// first paint) get real content instead of JS placeholders. Reverse DNS is
	// skipped here to keep the page fast; the client fills it in on load.
	info, _ := a.connectionInfo(r, false)
	data := pageData{
		IPv4URL:    a.ipv4URL,
		IPv6URL:    a.ipv6URL,
		IPv4:       stringOrEmpty(info.IPv4),
		IPv6:       stringOrEmpty(info.IPv6),
		Network:    ispText(info.ISP),
		CIDR:       info.ISP.Network,
		Protocol:   protocolText(info),
		Encryption: tlsText(info),
		ServerTime: info.ServerTime,
	}
	if err := a.page.Execute(w, data); err != nil {
		log.Printf("render page: %v", err)
	}
}

// pageData is the template payload for the HTML page: the probe-host URLs the
// client JS needs, plus a server-rendered snapshot of the current request.
type pageData struct {
	IPv4URL    string
	IPv6URL    string
	IPv4       string
	IPv6       string
	Network    string
	CIDR       string
	Protocol   string
	Encryption string
	ServerTime string
}

func stringOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// ispText renders "Name · ASnnnn" to match the page's client-side formatting.
func ispText(p provider) string {
	if p.ASN != 0 {
		return strings.TrimSpace(fmt.Sprintf("%s · AS%d", p.Name, p.ASN))
	}
	return p.Name
}

func serveRobots(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write([]byte("User-agent: *\nAllow: /\nSitemap: https://ipmutton.com/sitemap.xml\n"))
}

func serveSitemap(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <url><loc>https://ipmutton.com/</loc><changefreq>weekly</changefreq><priority>1.0</priority></url>
</urlset>
`))
}

func serveOG(w http.ResponseWriter, r *http.Request) {
	data, err := assets.ReadFile("web/og.png")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(data)
}

func serveFavicon(w http.ResponseWriter, r *http.Request) {
	data, err := assets.ReadFile("web/favicon.ico")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/x-icon")
	w.Header().Set("Cache-Control", "public, max-age=604800")
	_, _ = w.Write(data)
}

func (a *app) writeJSON(w http.ResponseWriter, r *http.Request) {
	// The page on ipmutton.com fetches JSON from the v4/v6 probe hosts, which
	// are different origins — so CORS must allow exactly that one origin (and
	// no other site gets to read a visitor's details cross-origin).
	if a.publicOrigin != "" && r.Header.Get("Origin") == a.publicOrigin {
		w.Header().Set("Access-Control-Allow-Origin", a.publicOrigin)
		w.Header().Set("Vary", "Origin")
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")

	out, err := a.connectionInfo(r, true)
	if err != nil {
		http.Error(w, `{"error":"client address unavailable"}`, http.StatusBadRequest)
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}

// writeText renders the snapshot as a Unicode box-drawing table for curl users.
func (a *app) writeText(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	out, err := a.connectionInfo(r, true)
	if err != nil {
		http.Error(w, "client address unavailable", http.StatusBadRequest)
		return
	}

	locationText := strings.Join(nonEmpty(
		out.Location.City,
		out.Location.Region,
		out.Location.Country,
	), ", ")
	ispText := out.ISP.Name
	if out.ISP.ASN != 0 {
		ispText = strings.TrimSpace(fmt.Sprintf("%s (AS%d)", ispText, out.ISP.ASN))
	}
	serverText := ""
	if out.Server != nil {
		serverText = out.Server.Location
	}

	writeTable(w, [][2]string{
		{"FIELD", "VALUE"},
		{"IPv4", stringValue(out.IPv4)},
		{"IPv6", stringValue(out.IPv6)},
		{"Connected via", out.AddressFamily},
		{"Network CIDR", fallback(out.ISP.Network)},
		{"Reverse DNS", fallback(out.ReverseDNS)},
		{"Location", fallback(locationText)},
		{"Postal Code", fallback(out.Location.PostalCode)},
		{"Time Zone", fallback(out.Location.TimeZone)},
		{"Server", fallback(serverText)},
		{"ISP / Network", fallback(ispText)},
		{"HTTP", fallback(protocolText(out))},
		{"TLS", fallback(tlsText(out))},
		{"Cloudflare", fallback(cloudflareText(out.Cloudflare))},
		{"Server Time", out.ServerTime},
		{"User Agent", fallback(out.UserAgent)},
	})
}

// connectionInfo assembles the full snapshot for one request: the client IP
// (via the trust rules in clientIP), metadata forwarded by the proxies, and
// local GeoIP lookups. withReverse gates the reverse-DNS lookup — the only
// network call per request — so the HTML path can skip it for a fast first
// paint (the page's JS fetches it afterwards).
func (a *app) connectionInfo(r *http.Request, withReverse bool) (response, error) {
	ip, err := clientIP(r)
	if err != nil {
		return response{}, err
	}
	out := response{
		UserAgent: r.UserAgent(),
		// The X-Client-* / X-Forwarded-Proto headers are set by the nginx probe
		// vhosts, which terminate the client's TLS; CF-* come from Cloudflare
		// via cloudflared. Whichever proxy is in front fills in its share.
		HTTPVersion: r.Header.Get("X-Client-HTTP-Version"),
		Scheme:      r.Header.Get("X-Forwarded-Proto"),
		TLSVersion:  r.Header.Get("X-Client-TLS-Version"),
		TLSCipher:   r.Header.Get("X-Client-TLS-Cipher"),
		ServerTime:  time.Now().UTC().Format(time.RFC3339),
		Cloudflare: cloudflareInfo{
			RayID:   r.Header.Get("CF-Ray"),
			Country: r.Header.Get("CF-IPCountry"),
		},
		Browser: browserInfo{
			Language: r.Header.Get("Accept-Language"),
			Platform: strings.Trim(r.Header.Get("Sec-CH-UA-Platform"), `"`),
			DNT:      r.Header.Get("DNT"),
			GPC:      r.Header.Get("Sec-GPC"),
		},
	}
	out.Cloudflare.Colo = cloudflareColo(out.Cloudflare.RayID)
	// Fallbacks when no proxy header was supplied. r.Proto only describes the
	// client's protocol when the client connected directly — behind a proxy it
	// is just the proxy→Go hop, so it's used only for non-loopback peers.
	// r.TLS is likewise only non-nil when this process terminates TLS itself
	// (it never does in production: nginx and Cloudflare do).
	if out.HTTPVersion == "" && !isLoopbackPeer(r.RemoteAddr) {
		out.HTTPVersion = r.Proto
	}
	if out.Scheme == "" {
		if r.TLS != nil {
			out.Scheme = "https"
		} else {
			out.Scheme = "http"
		}
	}
	if r.TLS != nil {
		if out.TLSVersion == "" {
			out.TLSVersion = tlsVersionName(r.TLS.Version)
		}
		if out.TLSCipher == "" {
			out.TLSCipher = tls.CipherSuiteName(r.TLS.CipherSuite)
		}
	}
	// One connection, one family: report the address under IPv4 or IPv6 and
	// leave the other null so the page/JSON can tell which family was used.
	s := ip.String()
	if ip.Is4() {
		out.IPv4 = &s
		out.AddressFamily = "IPv4"
	} else {
		out.IPv6 = &s
		out.AddressFamily = "IPv6"
	}
	if withReverse && a.reverseLookup != nil {
		// Bounded so a slow PTR lookup can't stall the whole response.
		ctx, cancel := context.WithTimeout(r.Context(), 750*time.Millisecond)
		names, err := a.reverseLookup(ctx, ip.String())
		cancel()
		if err == nil && len(names) > 0 {
			out.ReverseDNS = strings.TrimSuffix(names[0], ".")
		}
	}
	if a.city != nil {
		record, err := a.city.City(ip)
		if err != nil {
			log.Printf("city lookup failed: %v", err)
		} else if record != nil && record.HasData() {
			out.Location = cityLocation(record)
		}
	}
	out.Server = a.server
	if a.asn != nil {
		record, err := a.asn.ASN(ip)
		if err != nil {
			log.Printf("ASN lookup failed: %v", err)
		} else if record != nil && record.HasData() {
			out.ISP.Name = record.AutonomousSystemOrganization
			out.ISP.ASN = record.AutonomousSystemNumber
			if record.Network.IsValid() {
				out.ISP.Network = record.Network.String()
			}
		}
	}
	return out, nil
}

func stringValue(value *string) string {
	if value == nil {
		return "-"
	}
	return *value
}

func fallback(value string) string {
	if value == "" {
		return "-"
	}
	return value
}

func nonEmpty(values ...string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" {
			out = append(out, value)
		}
	}
	return out
}

func protocolText(out response) string {
	return strings.TrimSpace(strings.Join(nonEmpty(out.Scheme, out.HTTPVersion), " · "))
}

func tlsText(out response) string {
	return strings.TrimSpace(strings.Join(nonEmpty(out.TLSVersion, out.TLSCipher), " · "))
}

func cloudflareText(info cloudflareInfo) string {
	parts := nonEmpty(info.Colo, info.Country, info.RayID)
	return strings.Join(parts, " · ")
}

// cloudflareColo extracts the edge data-center code from a CF-Ray header,
// whose format is "<hex id>-<colo>", e.g. "8f2a…41ce-DFW" → "DFW".
func cloudflareColo(rayID string) string {
	if index := strings.LastIndexByte(rayID, '-'); index >= 0 && index+1 < len(rayID) {
		return rayID[index+1:]
	}
	return ""
}

func isLoopbackPeer(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

func tlsVersionName(version uint16) string {
	switch version {
	case tls.VersionTLS10:
		return "TLS 1.0"
	case tls.VersionTLS11:
		return "TLS 1.1"
	case tls.VersionTLS12:
		return "TLS 1.2"
	case tls.VersionTLS13:
		return "TLS 1.3"
	default:
		return ""
	}
}

// writeTable prints rows as a two-column box-drawing table, sized to the
// widest cell. Rows[0] is the header. Widths are counted in runes, not bytes,
// so non-ASCII values don't misalign the frame.
func writeTable(w http.ResponseWriter, rows [][2]string) {
	fieldWidth, valueWidth := 0, 0
	for i := range rows {
		rows[i][0] = tableValue(rows[i][0])
		rows[i][1] = tableValue(rows[i][1])
		fieldWidth = max(fieldWidth, len([]rune(rows[i][0])))
		valueWidth = max(valueWidth, len([]rune(rows[i][1])))
	}
	rule := func(left, mid, right string) string {
		return left + strings.Repeat("─", fieldWidth+2) + mid + strings.Repeat("─", valueWidth+2) + right + "\n"
	}
	_, _ = fmt.Fprint(w, rule("┌", "┬", "┐"))
	for i, row := range rows {
		_, _ = fmt.Fprintf(w, "│ %-*s │ %-*s │\n", fieldWidth, row[0], valueWidth, row[1])
		if i == 0 {
			_, _ = fmt.Fprint(w, rule("├", "┼", "┤"))
		}
	}
	_, _ = fmt.Fprint(w, rule("└", "┴", "┘"))
}

func tableValue(value string) string {
	// Collapse line breaks so each cell stays on one row. Pipes no longer need
	// escaping now that the frame uses box-drawing characters, not "|".
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(value)
}

// clientIP determines the visitor's real address. This is the security-
// sensitive core of the service: forwarded headers are honored only when the
// socket peer is loopback (one of our own proxies), so a visitor hitting the
// service directly can't spoof an address — their headers are ignored and the
// socket peer wins.
func clientIP(r *http.Request) (netip.Addr, error) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, err
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, err
	}
	// Only local reverse proxies are trusted to supply the original address.
	// cloudflared sets CF-Connecting-IP. The direct nginx probe hosts clear that
	// header and overwrite X-Client-IP with the socket peer address.
	if peer.IsLoopback() {
		for _, header := range []string{"CF-Connecting-IP", "X-Client-IP"} {
			if forwarded := strings.TrimSpace(r.Header.Get(header)); forwarded != "" {
				ip, err := netip.ParseAddr(forwarded)
				if err == nil {
					// Unmap turns ::ffff:a.b.c.d into plain a.b.c.d so
					// IPv4-over-IPv6 sockets still classify as IPv4.
					return ip.Unmap(), nil
				}
			}
		}
	}
	return peer.Unmap(), nil
}

// cityLocation flattens a GeoIP City record into the response's location
// shape, using the first (most specific) subdivision as the region.
func cityLocation(record *geoip2.City) location {
	loc := location{
		City:        record.City.Names.English,
		Country:     record.Country.Names.English,
		CountryCode: record.Country.ISOCode,
		PostalCode:  record.Postal.Code,
		TimeZone:    record.Location.TimeZone,
		Latitude:    record.Location.Latitude,
		Longitude:   record.Location.Longitude,
	}
	if len(record.Subdivisions) > 0 {
		loc.Region = record.Subdivisions[0].Names.English
	}
	return loc
}

// lookupServer resolves this host's own approximate location once at startup by
// looking up its configured public IP(s) in the same City database used for
// visitors. The probe hosts (v4/v6) reach this origin directly, so this is the
// endpoint the round-trip latency is actually measured against.
func (a *app) lookupServer() *serverLocation {
	if a.city == nil {
		return nil
	}
	for _, raw := range []string{os.Getenv("SERVER_IPV4"), os.Getenv("SERVER_IPV6")} {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		ip, err := netip.ParseAddr(raw)
		if err != nil {
			log.Printf("invalid server IP %q: %v", raw, err)
			continue
		}
		record, err := a.city.City(ip)
		if err != nil || record == nil || !record.HasData() {
			continue
		}
		loc := cityLocation(record)
		return &serverLocation{
			Location:  strings.Join(nonEmpty(loc.City, loc.Region, loc.Country), ", "),
			Latitude:  loc.Latitude,
			Longitude: loc.Longitude,
		}
	}
	return nil
}

// openDB memory-maps a MaxMind database. An unset path returns nil — the
// feature is simply disabled — but a path that's set and unopenable is fatal,
// since that's a deployment error worth failing loudly on.
func openDB(path string) *geoip2.Reader {
	if path == "" {
		return nil
	}
	db, err := geoip2.Open(path)
	if err != nil {
		log.Fatalf("open database %s: %v", path, err)
	}
	return db
}

func closeDB(db *geoip2.Reader) {
	if db != nil {
		_ = db.Close()
	}
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// securityHeaders wraps every response. The CSP is the enforcement behind the
// "no third-party requests" promise: connect-src permits only the two probe
// hosts, and nothing else may be loaded from anywhere.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; connect-src 'self' https://v4.ipmutton.com https://v6.ipmutton.com; style-src 'self' 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}
