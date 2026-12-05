package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPublicSite(t *testing.T) {
	for url, public := range map[string]bool{
		"":                           false,
		"https://203.0.113.10":       true,
		"https://db.example.com":     true,
		"https://[2001:db8::7]:8443": true,
		"http://127.0.0.1:8080":      false,
		"http://localhost:8080":      false,
		"https://[::1]":              false,
		"ftp://203.0.113.10":         false,
		"203.0.113.10":               false,
	} {
		t.Setenv("OPENRDS_PUBLIC_URL", url)
		if _, ok := publicSite(); ok != public {
			t.Errorf("%q: public %v, want %v", url, ok, public)
		}
	}
}

func TestPublicConsolePortsAreReserved(t *testing.T) {
	t.Setenv("OPENRDS_PUBLIC_PORT", "8080")
	for _, c := range []struct {
		url, http string
		want      []int
	}{
		{"", "", []int{8080}},
		{"https://203.0.113.10", ":8081", []int{8080, 443, 80}},
		{"https://203.0.113.10:8443", "", []int{8080, 8443}},
	} {
		t.Setenv("OPENRDS_PUBLIC_URL", c.url)
		t.Setenv("OPENRDS_HTTP_LISTEN", c.http)
		if got := consolePorts(); !slices.Equal(got, c.want) {
			t.Errorf("%+v: ports %v", c, got)
		}
	}
	t.Setenv("OPENRDS_PUBLIC_URL", "https://203.0.113.10")
	t.Setenv("OPENRDS_HTTP_LISTEN", ":8081")
	for _, port := range []int{443, 80} {
		if err := checkPorts(nil, instanceSpec{Name: "orders", Port: 15432, PublicAccess: true, PublicPort: port}); status(err) != 409 {
			t.Errorf("public port %d: %v", port, err)
		}
	}
}

func TestConsoleCertificate(t *testing.T) {
	m := testManager(t, nil)
	now := time.Now()
	ca, err := m.authority()
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	_, first, err := m.consoleCertificate([]string{"203.0.113.10"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Verify(x509.VerifyOptions{DNSName: "203.0.113.10", Roots: roots, CurrentTime: now}); err != nil {
		t.Fatalf("the certificate doesn't verify against the installation's authority: %v", err)
	}
	if life := first.NotAfter.Sub(first.NotBefore); life > 398*24*time.Hour {
		t.Errorf("valid for %s: browsers refuse more than 398 days", life)
	}
	if !slices.Equal(first.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}) || len(first.DNSNames) != 0 {
		t.Errorf("usage %v, names %v", first.ExtKeyUsage, first.DNSNames)
	}
	if info, err := os.Stat(m.tlsPath("console.key")); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("key file: %v %v", info, err)
	}
	_, again, err := m.consoleCertificate([]string{"203.0.113.10"}, now.Add(24*time.Hour))
	if err != nil || again.SerialNumber.Cmp(first.SerialNumber) != 0 {
		t.Fatalf("a valid certificate was not reused: %v", err)
	}
	_, named, err := m.consoleCertificate([]string{"203.0.113.10", "db.example.com"}, now)
	if err != nil || named.SerialNumber.Cmp(first.SerialNumber) == 0 || !slices.Equal(named.DNSNames, []string{"db.example.com"}) {
		t.Fatalf("a new host didn't get a new certificate: %v %v", named.DNSNames, err)
	}
	late := named.NotAfter.Add(-consoleRenewBefore + time.Hour)
	_, renewed, err := m.consoleCertificate([]string{"203.0.113.10", "db.example.com"}, late)
	if err != nil || renewed.SerialNumber.Cmp(named.SerialNumber) == 0 || !renewed.NotAfter.After(named.NotAfter) {
		t.Fatalf("a certificate close to expiry was not renewed: %v", err)
	}
}

func TestBuiltinCertificateRenewsWhileRunning(t *testing.T) {
	m := testManager(t, nil)
	t.Setenv("OPENRDS_PUBLIC_URL", "https://203.0.113.10")
	clock := time.Now()
	m.site.now = func() time.Time { return clock }
	served, leaf, err := m.builtinCertificate(clock)
	if err != nil || !sameHosts(certHosts(leaf), []string{"203.0.113.10"}) {
		t.Fatalf("hosts %v: %v", certHosts(leaf), err)
	}
	if again, _, _ := m.builtinCertificate(clock); again != served {
		t.Fatal("not reused")
	}
	clock = leaf.NotAfter.Add(-consoleRenewBefore + time.Hour)
	fresh, freshLeaf, err := m.builtinCertificate(clock)
	if err != nil || fresh == served {
		t.Fatalf("not renewed while running: %v", err)
	}
	if os.Geteuid() == 0 {
		return // root writes into a read-only folder anyway
	}
	clock = freshLeaf.NotAfter.Add(-consoleRenewBefore + time.Hour)
	if err := os.Chmod(filepath.Join(m.dir, "tls"), 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(filepath.Join(m.dir, "tls"), 0700)
	if got, _, err := m.builtinCertificate(clock); err != nil || got != fresh || !m.site.builtinRetry.After(clock) {
		t.Fatalf("a failed renewal stopped the server: %v", err)
	}
}

func TestPublicConsoleServesHTTPS(t *testing.T) {
	ws := newWorkspace(t)
	t.Setenv("OPENRDS_PUBLIC_URL", "https://203.0.113.10")
	t.Setenv("OPENRDS_HTTPS_LISTEN", "127.0.0.1:0")
	t.Setenv("OPENRDS_HTTP_LISTEN", "127.0.0.1:0")
	servers, err := ws.m.publicServers(ws.h)
	if err != nil || len(servers) != 2 || servers[0].TLSConfig == nil || servers[1].TLSConfig != nil {
		t.Fatalf("servers: %v %v", servers, err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go servers[0].ServeTLS(ln, "", "")
	defer servers[0].Close()

	ca, _ := ws.m.authority()
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	browser := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "203.0.113.10"}}}
	resp, err := browser.Get("https://" + ln.Addr().String() + "/api/status")
	if err != nil {
		t.Fatalf("HTTPS with the installation's authority: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"setup":true`) {
		t.Fatalf("status over HTTPS: %d %s", resp.StatusCode, body)
	}
	if resp.Header.Get("Strict-Transport-Security") == "" {
		t.Error("no HSTS over HTTPS")
	}
	if resp.TLS == nil || resp.TLS.Version < tls.VersionTLS12 {
		t.Errorf("TLS: %+v", resp.TLS)
	}

	// Plain HTTP goes to the HTTPS address, with the path but never another host.
	for path, want := range map[string]string{
		"/":                   "https://203.0.113.10/",
		"/api/status?x=1":     "https://203.0.113.10/api/status?x=1",
		"//evil.example/a":    "https://203.0.113.10/evil.example/a",
		"/%2F%2Fevil.example": "https://203.0.113.10/%2F%2Fevil.example",
	} {
		w := httptest.NewRecorder()
		servers[1].Handler.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != http.StatusTemporaryRedirect || w.Header().Get("Location") != want {
			t.Errorf("%s: %d %s, want %s", path, w.Code, w.Header().Get("Location"), want)
		}
	}

	t.Setenv("OPENRDS_PUBLIC_URL", "")
	if _, err := ws.m.publicServers(ws.h); err == nil {
		t.Error("HTTPS started without a public address")
	}
	t.Setenv("OPENRDS_HTTPS_LISTEN", "")
	t.Setenv("OPENRDS_HTTP_LISTEN", "")
	if servers, err := ws.m.publicServers(ws.h); err != nil || len(servers) != 0 {
		t.Errorf("private console: %v %v", servers, err)
	}
}

func TestHandshakeErrorsStayOutOfTheLog(t *testing.T) {
	var b strings.Builder
	f := handshakeFilter{&b}
	f.Write([]byte("http: TLS handshake error from 198.51.100.4:4410: EOF\n"))
	f.Write([]byte("http: panic serving 198.51.100.4:4410: boom\n"))
	if b.String() != "http: panic serving 198.51.100.4:4410: boom\n" {
		t.Fatalf("log: %q", b.String())
	}
}

func TestSetupCodeFile(t *testing.T) {
	dir := t.TempDir()
	path := setupCodePath(dir)
	code, err := prepareSetupCode(dir, true, false)
	if err != nil || !validSetupCode(code) {
		t.Fatalf("code %q: %v", code, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != showSetupCode(code)+"\n" || !strings.Contains(string(data), "-") {
		t.Fatalf("file: %q %v", data, err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0600 {
		t.Errorf("mode %v", info.Mode())
	}
	if again, err := prepareSetupCode(dir, true, false); err != nil || again != code {
		t.Fatalf("a restart changed the code: %q %v", again, err)
	}
	os.WriteFile(path, []byte("garbage"), 0600)
	if fresh, err := prepareSetupCode(dir, true, false); err != nil || fresh == code || !validSetupCode(fresh) {
		t.Fatalf("a damaged file was kept: %q %v", fresh, err)
	}
	for _, c := range []struct{ public, accounts bool }{{false, false}, {true, true}} {
		prepareSetupCode(dir, true, false)
		if code, err := prepareSetupCode(dir, c.public, c.accounts); err != nil || code != "" {
			t.Fatalf("%+v: code %q %v", c, code, err)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%+v: the file stayed", c)
		}
	}
	if cleanSetupCode(" k7qf-2mxp 9hda ") != "K7QF2MXP9HDA" || validSetupCode("K7QF2MXP9HD0") || validSetupCode("K7QF") {
		t.Error("typed codes")
	}
}

func TestPublicSetupNeedsTheCode(t *testing.T) {
	ws := newWorkspace(t)
	file := setupCodePath(ws.m.dir)
	code, err := prepareSetupCode(ws.m.dir, true, false)
	if err != nil {
		t.Fatal(err)
	}
	ws.a.accounts.requireSetupCode(code, file)
	stranger := &client{h: ws.h, remote: "198.51.100.7:50000"}
	if _, body := stranger.do("GET", "/api/status", ""); body != "{\"setup\":true,\"setupCode\":true}\n" {
		t.Fatalf("status: %s", body)
	}
	form := `{"username":"ada","password":"analytical-engine","setupCode":%q}`
	if code, body := stranger.do("POST", "/api/setup", `{"username":"ada","password":"analytical-engine"}`); code != 400 || !strings.Contains(body, "setup code") {
		t.Fatalf("no code: %d %s", code, body)
	}
	for i := range addressLimit {
		if code, _ := stranger.do("POST", "/api/setup", `{"username":"ada","password":"analytical-engine","setupCode":"AAAA-AAAA-AAAA"}`); code != 403 {
			t.Fatalf("wrong code %d: %d", i, code)
		}
	}
	if code, _ := stranger.do("POST", "/api/setup", `{"username":"ada","password":"analytical-engine","setupCode":"`+code+`"}`); code != 429 {
		t.Fatalf("guessing wasn't throttled: %d", code)
	}
	if ws.a.accounts.any() {
		t.Fatal("an account was created without the code")
	}
	if p := ws.m.audit.query(auditQuery{page: page{limit: 1}}); len(p.Items) == 0 || p.Items[0].Action != "Create administrator account" || p.Items[0].Result == "success" {
		t.Errorf("wrong setup codes weren't audited: %+v", p.Items)
	}

	owner := &client{h: ws.h, remote: "203.0.113.50:50000"}
	typed := strings.ToLower(showSetupCode(code)[:9]) + " " + showSetupCode(code)[10:] // as people type it
	if status, body := owner.do("POST", "/api/setup", fmt.Sprintf(form, typed)); status != 201 || owner.cookie == nil {
		t.Fatalf("setup with the code: %d %s", status, body)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Error("the used code's file stayed")
	}
	if _, body := stranger.do("GET", "/api/status", ""); body != "{\"setup\":false}\n" {
		t.Fatalf("status after setup: %s", body)
	}
}

func TestAPIKeySetupNeedsNoCode(t *testing.T) {
	ws := newWorkspace(t)
	ws.a.accounts.requireSetupCode(newSetupCode(), "")
	key := &client{h: ws.h, bearer: "test-token"}
	if code, body := key.do("POST", "/api/setup", `{"username":"ada","password":"analytical-engine"}`); code != 201 {
		t.Fatalf("setup with the API key: %d %s", code, body)
	}
}
