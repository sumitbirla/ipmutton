package main

import (
	"bytes"
	"encoding/json"
	"html/template"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientIPTrustsHeaderFromLoopback(t *testing.T) {
	r := httptest.NewRequest("GET", "http://example.test/", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("X-Client-IP", "2001:db8::42")
	ip, err := clientIP(r)
	if err != nil || ip.String() != "2001:db8::42" {
		t.Fatalf("got %q, %v", ip, err)
	}
}

func TestClientIPTrustsCloudflareHeaderFromLoopback(t *testing.T) {
	r := httptest.NewRequest("GET", "http://example.test/", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("CF-Connecting-IP", "203.0.113.42")
	r.Header.Set("X-Client-IP", "192.0.2.42")
	ip, err := clientIP(r)
	if err != nil || ip.String() != "203.0.113.42" {
		t.Fatalf("got %q, %v", ip, err)
	}
}

func TestClientIPIgnoresHeaderFromNetwork(t *testing.T) {
	r := httptest.NewRequest("GET", "http://example.test/", nil)
	r.RemoteAddr = "192.0.2.20:1234"
	r.Header.Set("X-Client-IP", "203.0.113.99")
	ip, err := clientIP(r)
	if err != nil || ip.String() != "192.0.2.20" {
		t.Fatalf("got %q, %v", ip, err)
	}
}

func TestJSONUsesConnectionFamily(t *testing.T) {
	a := &app{}
	r := httptest.NewRequest("GET", "http://example.test/?format=json", nil)
	r.RemoteAddr = "192.0.2.20:1234"
	r.Header.Set("User-Agent", "Test Browser")
	w := httptest.NewRecorder()
	a.writeJSON(w, r)

	var got response
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.IPv4 == nil || *got.IPv4 != "192.0.2.20" || got.IPv6 != nil || got.UserAgent != "Test Browser" {
		t.Fatalf("unexpected response: %+v", got)
	}
}

func TestCurlGetsTextTable(t *testing.T) {
	a := &app{}
	r := httptest.NewRequest("GET", "http://example.test/", nil)
	r.RemoteAddr = "192.0.2.20:1234"
	r.Header.Set("User-Agent", "curl/8.7.1")
	w := httptest.NewRecorder()
	a.handle(w, r)

	if contentType := w.Header().Get("Content-Type"); contentType != "text/plain; charset=utf-8" {
		t.Fatalf("unexpected content type: %s", contentType)
	}
	for _, want := range []string{"┌─", "│ FIELD", "├─", "│ IPv4", "192.0.2.20", "│ IPv6", "│ -", "└─", "curl/8.7.1"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Fatalf("text output does not contain %q:\n%s", want, w.Body.String())
		}
	}
}

func TestJSONFormatOverridesCurlOutput(t *testing.T) {
	a := &app{}
	r := httptest.NewRequest("GET", "http://example.test/?format=json", nil)
	r.RemoteAddr = "192.0.2.20:1234"
	r.Header.Set("User-Agent", "curl/8.7.1")
	w := httptest.NewRecorder()
	a.handle(w, r)

	if contentType := w.Header().Get("Content-Type"); contentType != "application/json; charset=utf-8" {
		t.Fatalf("unexpected content type: %s", contentType)
	}
}

func TestPageRendersEndpointURLsAsJavaScriptStrings(t *testing.T) {
	page, err := template.ParseFS(assets, "web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	var rendered bytes.Buffer
	err = page.Execute(&rendered, map[string]string{
		"IPv4URL": "https://v4.ipmutton.com",
		"IPv6URL": "https://v6.ipmutton.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `const endpoints={v4:"https://v4.ipmutton.com",v6:"https://v6.ipmutton.com"};`
	if !strings.Contains(rendered.String(), want) {
		t.Fatalf("rendered page does not contain %q", want)
	}
}

// Google requires FAQ structured data to match what visitors can see.
func TestFAQStructuredDataMatchesVisibleText(t *testing.T) {
	page := string(mustAsset("web/index.html"))
	_, rest, _ := strings.Cut(page, `<script type="application/ld+json">`)
	data, _, _ := strings.Cut(rest, "</script>")
	var ld struct {
		Graph []struct {
			MainEntity []struct {
				Name           string `json:"name"`
				AcceptedAnswer struct {
					Text string `json:"text"`
				} `json:"acceptedAnswer"`
			} `json:"mainEntity"`
		} `json:"@graph"`
	}
	if err := json.Unmarshal([]byte(data), &ld); err != nil {
		t.Fatal(err)
	}
	_, rest, _ = strings.Cut(page, `<section class="panel faq">`)
	faq, _, _ := strings.Cut(rest, "</section>")
	faq = strings.NewReplacer("<code>", "", "</code>", "", `<a href="/docs">`, "", "</a>", "").Replace(faq)
	count := 0
	for _, node := range ld.Graph {
		for _, q := range node.MainEntity {
			count++
			want := "<h3>" + q.Name + "</h3><p>" + q.AcceptedAnswer.Text + "</p>"
			if !strings.Contains(faq, want) {
				t.Errorf("visible FAQ does not match structured data for %q", q.Name)
			}
		}
	}
	if visible := strings.Count(faq, "<h3>"); count == 0 || visible != count {
		t.Errorf("%d visible questions, %d in structured data", visible, count)
	}
}

func TestTextTableShowsCloudflareEdgeOnlyWhenPresent(t *testing.T) {
	for _, ray := range []string{"8f2a41ce-DFW", ""} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "192.0.2.20:1234"
		r.Header.Set("User-Agent", "curl/8.14.1")
		if ray != "" {
			r.Header.Set("CF-Ray", ray)
		}
		w := httptest.NewRecorder()
		(&app{}).handle(w, r)
		body := w.Body.String()
		if got, want := strings.Contains(body, "│ Cloudflare edge │ DFW "), ray != ""; got != want {
			t.Errorf("CF-Ray %q: edge row shown = %v, want %v:\n%s", ray, got, want, body)
		}
		if strings.Contains(body, "8f2a41ce") {
			t.Errorf("table should not include the Ray ID:\n%s", body)
		}
	}
}
