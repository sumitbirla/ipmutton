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

type response struct {
	IPv4          *string        `json:"ipv4"`
	IPv6          *string        `json:"ipv6"`
	AddressFamily string         `json:"address_family"`
	ReverseDNS    string         `json:"reverse_dns,omitempty"`
	Location      location        `json:"geolocation"`
	ISP           provider        `json:"isp"`
	Server        *serverLocation `json:"server,omitempty"`
	HTTPVersion   string         `json:"http_version,omitempty"`
	Scheme        string         `json:"scheme,omitempty"`
	TLSVersion    string         `json:"tls_version,omitempty"`
	TLSCipher     string         `json:"tls_cipher,omitempty"`
	ServerTime    string         `json:"server_time_utc"`
	Cloudflare    cloudflareInfo `json:"cloudflare"`
	Browser       browserInfo    `json:"browser"`
	UserAgent     string         `json:"user_agent"`
}

type app struct {
	city          *geoip2.Reader
	asn           *geoip2.Reader
	page          *template.Template
	publicOrigin  string
	ipv4URL       string
	ipv6URL       string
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
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("/og.png", serveOG)
	mux.HandleFunc("/favicon.ico", serveFavicon)
	mux.HandleFunc("/robots.txt", serveRobots)
	mux.HandleFunc("/sitemap.xml", serveSitemap)
	mux.HandleFunc("/", a.handle)

	server := &http.Server{
		Addr:              env("LISTEN_ADDR", "127.0.0.1:8080"),
		Handler:           securityHeaders(mux),
		ReadHeaderTimeout: 3 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	log.Printf("ipcheck listening on %s", server.Addr)
	log.Fatal(server.ListenAndServe())
}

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

func (a *app) connectionInfo(r *http.Request, withReverse bool) (response, error) {
	ip, err := clientIP(r)
	if err != nil {
		return response{}, err
	}
	out := response{
		UserAgent:   r.UserAgent(),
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
	s := ip.String()
	if ip.Is4() {
		out.IPv4 = &s
		out.AddressFamily = "IPv4"
	} else {
		out.IPv6 = &s
		out.AddressFamily = "IPv6"
	}
	if withReverse && a.reverseLookup != nil {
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
					return ip.Unmap(), nil
				}
			}
		}
	}
	return peer.Unmap(), nil
}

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

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; connect-src 'self' https://v4.ipmutton.com https://v6.ipmutton.com; style-src 'self' 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}
