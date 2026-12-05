package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// A public console with a fake Let's Encrypt and fake DNS: db.example.com and
// other.example.com point at the server, elsewhere.example.com doesn't.
func publicWorkspace(t *testing.T) (*workspace, *fakeACME, *client) {
	t.Helper()
	ws := newWorkspace(t)
	f := newFakeACME(t)
	t.Setenv("OPENRDS_PUBLIC_URL", "https://203.0.113.10")
	t.Setenv("OPENRDS_HTTPS_LISTEN", ":8443")
	t.Setenv("OPENRDS_HTTP_LISTEN", ":8081")
	t.Setenv("OPENRDS_ACME_DIRECTORY", f.url("/dir"))
	ws.m.site.resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "db.example.com", "other.example.com":
			return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
		case "elsewhere.example.com":
			return []netip.Addr{netip.MustParseAddr("198.51.100.1")}, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	// Let's Encrypt reads the challenge file from port 80.
	f.fetch = func(token string) (string, error) {
		w := httptest.NewRecorder()
		ws.m.siteHTTP().ServeHTTP(w, httptest.NewRequest("GET", "http://db.example.com/.well-known/acme-challenge/"+token, nil))
		if w.Code != 200 {
			return "", errors.New(w.Result().Status)
		}
		return w.Body.String(), nil
	}
	ws.person(t, "ada", "admin")
	return ws, f, ws.signIn(t, "ada")
}

func siteOf(t *testing.T, c *client) siteView {
	t.Helper()
	code, body := c.do("GET", "/api/site", "")
	var v siteView
	if code != 200 || json.Unmarshal([]byte(body), &v) != nil {
		t.Fatalf("site: %d %s", code, body)
	}
	return v
}

func TestConsoleDomainGetsACertificate(t *testing.T) {
	ws, f, admin := publicWorkspace(t)
	v := siteOf(t, admin)
	if !v.Public || !v.HTTPS || !v.HTTP || v.URL != "https://203.0.113.10" || v.IP != "203.0.113.10" || v.BuiltIn == nil || v.Domain != "" {
		t.Fatalf("before a domain: %+v", v)
	}
	for domain, want := range map[string]string{
		"elsewhere.example.com": "points at 198.51.100.1, not at this server (203.0.113.10)",
		"nothing.example.com":   "has no address yet",
		"203.0.113.10":          "Enter a domain name",
		"localhost":             "whole domain",
	} {
		if code, body := admin.do("PUT", "/api/site", `{"domain":"`+domain+`"}`); code < 400 || !strings.Contains(body, want) {
			t.Errorf("%s: %d %s", domain, code, body)
		}
	}
	if code, body := admin.do("PUT", "/api/site", `{"domain":"https://DB.Example.com/"}`); code != 200 || !strings.Contains(body, `"domain":"db.example.com"`) {
		t.Fatalf("set the domain: %d %s", code, body)
	}
	// The built-in certificate covers the domain at once, until Let's Encrypt's arrives.
	_, builtin, _ := ws.m.builtinCertificate(time.Now())
	if !sameHosts(certHosts(builtin), []string{"203.0.113.10", "db.example.com"}) {
		t.Errorf("built-in names: %v", certHosts(builtin))
	}
	ws.m.siteTurn(t.Context())
	v = siteOf(t, admin)
	if v.Certificate == nil || v.Certificate.Issuer != "Fake Encrypt" || v.URL != "https://db.example.com" || v.Error != "" || v.Working {
		t.Fatalf("after the turn: %+v", v)
	}
	if f.issued != 1 || len(ws.m.site.challenges) != 0 {
		t.Errorf("issued %d, challenges left %v", f.issued, ws.m.site.challenges)
	}
	// Browsers asking for the domain get Let's Encrypt's certificate; the IP
	// address, which sends no name, the built-in one.
	byName, _ := ws.m.siteCertificate(&tls.ClientHelloInfo{ServerName: "DB.example.com"})
	byIP, _ := ws.m.siteCertificate(&tls.ClientHelloInfo{})
	if byName.Leaf.Issuer.Organization[0] != "Fake Encrypt" || byIP.Leaf.Issuer.Organization[0] != "OpenRDS" {
		t.Errorf("certificates: %v and %v", byName.Leaf.Issuer, byIP.Leaf.Issuer)
	}
	// Port 80 sends browsers to the domain now.
	w := httptest.NewRecorder()
	ws.m.siteHTTP().ServeHTTP(w, httptest.NewRequest("GET", "http://203.0.113.10/databases?x=1", nil))
	if w.Code != http.StatusTemporaryRedirect || w.Header().Get("Location") != "https://db.example.com/databases?x=1" {
		t.Errorf("redirect: %d %s", w.Code, w.Header().Get("Location"))
	}
	// A restart finds the certificate again without asking.
	ws.m.site = siteState{wake: make(chan struct{}, 1), resolve: ws.m.site.resolve}
	if got := siteOf(t, admin); got.Certificate == nil || got.URL != "https://db.example.com" {
		t.Fatalf("after a restart: %+v", got)
	}
	if p := ws.m.audit.query(auditQuery{page: page{limit: 1}}); len(p.Items) == 0 || p.Items[0].Action != "Change the console’s domain" || p.Items[0].Target != "db.example.com" {
		t.Errorf("audit: %+v", p.Items)
	}
}

func TestConsoleCertificateRenewsAndExplainsFailures(t *testing.T) {
	ws, f, admin := publicWorkspace(t)
	if code, body := admin.do("PUT", "/api/site", `{"domain":"db.example.com"}`); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	ws.m.siteTurn(t.Context())
	first := ws.m.site.leaf
	// Within a month of expiry, the next turn renews it.
	clock := first.NotAfter.Add(-consoleRenewBefore + time.Hour)
	ws.m.site.now = func() time.Time { return clock }
	ws.m.siteTurn(t.Context())
	if ws.m.site.leaf.SerialNumber.Cmp(first.SerialNumber) == 0 || f.issued != 2 {
		t.Fatal("not renewed")
	}
	// A failed renewal keeps the certificate, explains, and waits an hour.
	clock = ws.m.site.leaf.NotAfter.Add(-consoleRenewBefore + time.Hour)
	f.fail = "Timeout during connect (likely firewall problem)"
	if wait := ws.m.siteTurn(t.Context()); wait != 0 {
		t.Fatalf("wait %s", wait)
	}
	v := siteOf(t, admin)
	if v.Certificate == nil || !strings.Contains(v.Error, "firewall") || v.NextTry == nil || v.NextTry.Sub(clock) != time.Hour {
		t.Fatalf("after a failed renewal: %+v", v)
	}
	if wait := ws.m.siteTurn(t.Context()); wait != time.Hour || f.issued != 2 {
		t.Fatalf("retried at once: wait %s", wait)
	}
	// Try again clears the wait.
	f.fail = ""
	if code, _ := admin.do("POST", "/api/site/retry", ""); code != 202 {
		t.Fatal("retry refused")
	}
	ws.m.siteTurn(t.Context())
	if v := siteOf(t, admin); v.Error != "" || v.NextTry != nil || f.issued != 3 {
		t.Fatalf("after trying again: %+v", v)
	}
}

func TestConsoleDomainChangesAndRemoval(t *testing.T) {
	ws, f, admin := publicWorkspace(t)
	admin.do("PUT", "/api/site", `{"domain":"db.example.com"}`)
	ws.m.siteTurn(t.Context())
	// A new domain starts over; until its certificate comes, the IP address is the way in.
	f.fail = "DNS problem: NXDOMAIN looking up A for other.example.com"
	if code, body := admin.do("PUT", "/api/site", `{"domain":"other.example.com"}`); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	ws.m.siteTurn(t.Context())
	v := siteOf(t, admin)
	if v.Domain != "other.example.com" || v.Certificate != nil || v.URL != "https://203.0.113.10" || !strings.Contains(v.Error, "NXDOMAIN") {
		t.Fatalf("after a failed new domain: %+v", v)
	}
	if code, body := admin.do("PUT", "/api/site", `{"domain":""}`); code != 200 || strings.Contains(body, `"domain"`) {
		t.Fatalf("remove: %d %s", code, body)
	}
	if _, err := os.Stat(ws.m.tlsPath("site.crt")); !errors.Is(err, os.ErrNotExist) {
		t.Error("the old certificate stayed")
	}
	if code, _ := admin.do("POST", "/api/site/retry", ""); code != 409 {
		t.Error("retried without a domain")
	}
	// Only admins.
	ws.person(t, "bob", "operator")
	if code, _ := ws.signIn(t, "bob").do("PUT", "/api/site", `{"domain":"db.example.com"}`); code != 403 {
		t.Error("an operator changed the domain")
	}
}

func TestPrivateConsoleHasNoDomain(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "ada", "admin")
	admin := ws.signIn(t, "ada")
	if v := siteOf(t, admin); v.Public || v.HTTPS || !strings.HasPrefix(v.URL, "http://127.0.0.1:") {
		t.Fatalf("private: %+v", v)
	}
	if code, body := admin.do("PUT", "/api/site", `{"domain":"db.example.com"}`); code != 409 || !strings.Contains(body, "OPENRDS_PUBLIC=1") {
		t.Fatalf("%d %s", code, body)
	}
	// Without port 80, Let's Encrypt can't check a domain.
	t.Setenv("OPENRDS_PUBLIC_URL", "https://203.0.113.10:8443")
	t.Setenv("OPENRDS_HTTPS_LISTEN", ":8443")
	if code, body := admin.do("PUT", "/api/site", `{"domain":"db.example.com"}`); code != 409 || !strings.Contains(body, "port 80") {
		t.Fatalf("without port 80: %d %s", code, body)
	}
}

func TestCleanDomain(t *testing.T) {
	for typed, want := range map[string]string{
		" DB.Example.COM. ":             "db.example.com",
		"https://db.example.com/#/x":    "db.example.com",
		"http://xn--bcher-kva.example/": "xn--bcher-kva.example",
		"":                              "",
	} {
		if got, err := cleanDomain(typed); err != nil || got != want {
			t.Errorf("%q: %q %v", typed, got, err)
		}
	}
	for _, bad := range []string{"db", "db.example.com:443", "-db.example.com", "db..example.com", "db_1.example.com", "bücher.example", "1.2.3.4", "[2001:db8::1]", "db.example.123", strings.Repeat("a", 64) + ".example.com"} {
		if _, err := cleanDomain(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Databases on the console's server: their public address and certificates
// follow the console's address unless one is set by hand.
func TestDatabasesUseTheConsoleAddress(t *testing.T) {
	ws, _, admin := publicWorkspace(t)
	local, _ := ws.m.server(localServer)
	if local.PublicAddress != "203.0.113.10" || !local.PublicAuto {
		t.Fatalf("before a domain: %+v", local)
	}
	admin.do("PUT", "/api/site", `{"domain":"db.example.com"}`)
	if local, _ = ws.m.server(localServer); local.PublicAddress != "db.example.com" || !local.PublicAuto {
		t.Fatalf("with a domain: %+v", local)
	}
	if list := ws.m.serverList(); list[0].PublicAddress != "db.example.com" {
		t.Fatalf("list: %+v", list[0])
	}
	if hosts := ws.m.consoleHosts(); !slices.Equal(hosts, []string{"203.0.113.10", "db.example.com"}) {
		t.Errorf("names for database certificates: %v", hosts)
	}
	// Saving the server keeps the address automatic: it isn't written down.
	code, body := admin.do("PUT", "/api/servers/local", `{"name":"Main","privateAddress":"","publicAddress":""}`)
	if code != 200 {
		t.Fatalf("save: %d %s", code, body)
	}
	if local, _ = ws.m.server(localServer); local.PublicAddress != "db.example.com" || !local.PublicAuto {
		t.Fatalf("after saving: %+v", local)
	}
	data, _ := os.ReadFile(ws.m.serversDir() + "/local.json")
	if strings.Contains(string(data), "db.example.com") || strings.Contains(string(data), "Auto") {
		t.Errorf("the automatic address was saved: %s", data)
	}
	// One set by hand wins.
	admin.do("PUT", "/api/servers/local", `{"name":"Main","privateAddress":"","publicAddress":"pg.example.com"}`)
	if local, _ = ws.m.server(localServer); local.PublicAddress != "pg.example.com" || local.PublicAuto {
		t.Fatalf("by hand: %+v", local)
	}
}

func TestNotificationsLinkToTheConsoleAddress(t *testing.T) {
	text := alert{Severity: "critical", Title: "orders stopped", Database: "orders", At: time.Now()}.text("vps-1", "https://db.example.com")
	if !strings.Contains(text, "\nhttps://db.example.com/#/databases/orders") {
		t.Fatalf("text: %s", text)
	}
}

func TestInternetAddress(t *testing.T) {
	for ip, want := range map[string]string{"198.51.100.23": "198.51.100.23", "2001:db8::5": "2001:db8::5", "::ffff:198.51.100.23": "198.51.100.23",
		"172.18.0.1": "", "10.1.2.3": "", "192.168.1.9": "", "100.64.0.7": "", "127.0.0.1": "", "::1": "", "fe80::1": "", "": ""} {
		if got := internetAddress(ip); got != want {
			t.Errorf("%q: %q, want %q", ip, got, want)
		}
	}
}

func TestPublicConsoleOverRealSockets(t *testing.T) {
	ws, _, _ := publicWorkspace(t)
	t.Setenv("OPENRDS_HTTP_LISTEN", "127.0.0.1:0")
	servers, err := ws.m.publicServers(ws.h)
	if err != nil || len(servers) != 2 {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go servers[1].Serve(ln)
	defer servers[1].Close()
	stop := ws.m.publishChallenge("tok3n", "tok3n.thumb")
	defer stop()
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noFollow.Get("http://" + ln.Addr().String() + "/.well-known/acme-challenge/tok3n")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "tok3n.thumb" {
		t.Fatalf("challenge: %d %s", resp.StatusCode, body)
	}
	resp, err = noFollow.Get("http://" + ln.Addr().String() + "/.well-known/acme-challenge/other")
	if err == nil {
		resp.Body.Close()
	}
	if err != nil || resp.StatusCode != 404 {
		t.Fatalf("unknown token: %v %v", resp, err)
	}
}
