package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEasyToGuessPasswords(t *testing.T) {
	for _, pw := range []string{
		"password123", "P@ssw0rd2024!", "Welcome2026!", "qwertyuiop", "1234567890", "9876543210!", "abcdefghijk",
		"aaaaaaaaaaaa", "abababababab", "adminadmin", "openrds2026", "Summer2026!!", "letmein12345", "Ada1234567",
		"lovelace2026", "!!!!@@@@####", "zyxwvutsrqp",
	} {
		if !guessable(pw, "ada", "Ada Lovelace") {
			t.Errorf("%q should be easy to guess", pw)
		}
	}
	for _, pw := range []string{
		"correct horse battery staple", "ada-password", "Tr0ub4dor&3x", "3fa9c2d07b1e4a6f8c9d0e1f", "ilovemydog-and-cat",
		"mY dAtAbAsEs ArE sAfE", "kangaroo-tuesday-77", "analytical-engine",
	} {
		if guessable(pw, "ada", "Ada Lovelace") {
			t.Errorf("%q should be accepted", pw)
		}
	}
	strict := passwordPolicy{min: 14, blockGuessable: true}
	if err := strict.check("short-but-ok1", "ada", ""); errorStatus(err) != 400 || !strings.Contains(err.Error(), "14 characters") {
		t.Errorf("minimum length: %v", err)
	}
	if err := strict.check("P@ssw0rd2024!!", "ada", ""); err == nil || !strings.Contains(err.Error(), "easy to guess") {
		t.Errorf("guessable: %v", err)
	}
	if err := basicPasswords.check("P@ssw0rd2024!!", "ada", ""); err != nil {
		t.Errorf("without the check, only the length counts: %v", err)
	}
}

func TestSecuritySettingsAreChecked(t *testing.T) {
	good := defaultSecurity()
	for _, bad := range []func(*securitySettings){
		func(s *securitySettings) { s.PasswordMinLength = 8 },
		func(s *securitySettings) { s.SessionHours = 0 },
		func(s *securitySettings) { s.SessionHours = 169 },
		func(s *securitySettings) { s.IdleMinutes = 2 },
		func(s *securitySettings) { s.SessionHours, s.IdleMinutes = 1, 120 },
		func(s *securitySettings) { s.AuditRetentionDays = 7 },
		func(s *securitySettings) { s.ConsoleAllowlist = []firewallRule{{CIDR: "not-an-address"}} },
		func(s *securitySettings) { s.TrustedProxies = []string{"10.0.0.0/40"} },
	} {
		s := good.clone()
		bad(&s)
		if _, err := checkSecurity(s); errorStatus(err) != 400 {
			t.Errorf("%+v accepted", s)
		}
	}
	s := good.clone()
	s.ConsoleAllowlist = []firewallRule{{CIDR: " 203.0.113.7 ", Description: "Office"}}
	s.TrustedProxies = []string{"172.17.0.1", "172.17.0.1/32", "10.1.2.3/8"}
	clean, err := checkSecurity(s)
	if err != nil || clean.ConsoleAllowlist[0].CIDR != "203.0.113.7/32" || strings.Join(clean.TrustedProxies, ",") != "172.17.0.1/32,10.0.0.0/8" {
		t.Fatalf("normalized: %+v %v", clean, err)
	}
	// A damaged file falls back to the defaults.
	m := testManager(t, newFakeDocker().run)
	if err := writeFile(m.dir+"/security.json", []byte("{not json")); err != nil {
		t.Fatal(err)
	}
	if got := m.security(); got.SessionHours != 12 || !got.BlockGuessable {
		t.Fatalf("defaults: %+v", got)
	}
}

func TestClientAddressesBehindProxies(t *testing.T) {
	proxies := parsePrefixes([]string{"172.17.0.0/16", "10.0.0.5"})
	for _, c := range []struct {
		remote, forwarded, want string
	}{
		{"203.0.113.7:4000", "", "203.0.113.7"},
		{"203.0.113.7:4000", "198.51.100.1", "203.0.113.7"},                    // not a trusted proxy: its header is ignored
		{"172.17.0.1:4000", "198.51.100.1", "198.51.100.1"},                    // the proxy's client
		{"172.17.0.1:4000", "6.6.6.6, 198.51.100.1, 10.0.0.5", "198.51.100.1"}, // a forged first hop is skipped
		{"172.17.0.1:4000", "", "172.17.0.1"},
		{"172.17.0.1:4000", "garbage", "172.17.0.1"},
		{"[::ffff:203.0.113.7]:4000", "", "203.0.113.7"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.remote
		if c.forwarded != "" {
			r.Header.Set("X-Forwarded-For", c.forwarded)
		}
		if got, _ := clientAddr(r, proxies); got.String() != c.want {
			t.Errorf("%s with %q: %s, want %s", c.remote, c.forwarded, got, c.want)
		}
	}
}

func TestConsoleAllowlist(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "ada", "admin")
	office := &client{h: ws.h, remote: "203.0.113.7:5000"}
	if code, body := office.do("POST", "/api/session", `{"username":"ada","password":"ada-password"}`); code != 200 {
		t.Fatalf("sign in: %s", body)
	}
	code, body := office.do("GET", "/api/security", "")
	var view struct {
		You requestInfo `json:"you"`
	}
	if json.Unmarshal([]byte(body), &view); code != 200 || view.You.IP != "203.0.113.7" {
		t.Fatalf("the page shows your address: %d %s", code, body)
	}
	lockMeOut := `{"passwordMinLength":10,"blockGuessablePasswords":true,"sessionHours":12,"auditRetentionDays":365,"consoleAllowlist":[{"cidr":"198.51.100.0/24"}]}`
	if code, body := office.do("PUT", "/api/security", lockMeOut); code != 409 || !strings.Contains(body, "203.0.113.7") {
		t.Fatalf("an allowlist without your own address: %d %s", code, body)
	}
	ok := `{"passwordMinLength":10,"blockGuessablePasswords":true,"sessionHours":12,"auditRetentionDays":365,"consoleAllowlist":[{"cidr":"203.0.113.0/24","description":"Office"}]}`
	if code, body := office.do("PUT", "/api/security", ok); code != 200 {
		t.Fatalf("save: %d %s", code, body)
	}
	stranger := &client{h: ws.h, remote: "198.51.100.9:6000"}
	for _, path := range []string{"/", "/app.mjs", "/api/status"} {
		if code, _ := stranger.do("GET", path, ""); code != 403 {
			t.Errorf("%s reachable from outside the allowlist", path)
		}
	}
	if code, _ := stranger.do("GET", "/healthz", ""); code != 200 {
		t.Error("health checks always pass")
	}
	if code, _ := (&client{h: ws.h, remote: "127.0.0.1:7000", bearer: "test-token"}).do("GET", "/api/users", ""); code != 200 {
		t.Error("the server itself, as the command line, is always let in")
	}
	if code, _ := office.do("GET", "/api/instances", ""); code != 200 {
		t.Error("the office was locked out")
	}
	p := auditPageOf(t, office, "q=open+the+console")
	if e, ok := findAudit(p, "Open the console", "denied"); !ok || e.IP != "198.51.100.9" || p.Total != 1 {
		t.Fatalf("refusals are recorded once a minute per address: %+v", p.Items)
	}
}

func TestPasswordRulesApplyToNewPasswords(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "ada", "admin")
	admin := ws.signIn(t, "ada")
	if code, body := admin.do("PUT", "/api/security", `{"passwordMinLength":16,"blockGuessablePasswords":true,"sessionHours":12,"auditRetentionDays":365}`); code != 200 {
		t.Fatalf("save: %s", body)
	}
	_, secret, err := ws.a.accounts.create("bob", "Bob Smith", "viewer")
	if err != nil {
		t.Fatal(err)
	}
	for pw, want := range map[string]string{"fifteen-chars-x": "16 characters", "Welcome2026!!!!!!": "easy to guess", "bobsmith12345678": "easy to guess"} {
		if code, body := (&client{h: ws.h}).do("POST", "/api/invites/"+secret, `{"password":"`+pw+`"}`); code != 400 || !strings.Contains(body, want) {
			t.Errorf("%q: %d %s", pw, code, body)
		}
	}
	if code, _ := (&client{h: ws.h}).do("POST", "/api/invites/"+secret, `{"password":"a-long-and-unusual-phrase"}`); code != 200 {
		t.Fatal("a good password was refused")
	}
	// Existing passwords keep working: the rules apply when one is chosen.
	if c := ws.signIn(t, "ada"); c == nil {
		t.Fatal("sign in")
	}
}

func TestSecurityHeaders(t *testing.T) {
	ws := newWorkspace(t)
	_, _, plain := (&client{h: ws.h}).send("GET", "/", "")
	if plain.Get("Strict-Transport-Security") != "" || !strings.Contains(plain.Get("Permissions-Policy"), "camera=()") ||
		plain.Get("Cross-Origin-Opener-Policy") != "same-origin" || plain.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("headers over plain HTTP: %v", plain)
	}
	s := defaultSecurity()
	s.TrustedProxies = []string{"172.17.0.1"}
	ws.m.saveSecurity(s)
	proxied := &client{h: ws.h, remote: "172.17.0.1:80", headers: map[string]string{"X-Forwarded-Proto": "https", "X-Forwarded-For": "203.0.113.7"}}
	if _, _, h := proxied.send("GET", "/", ""); h.Get("Strict-Transport-Security") == "" {
		t.Fatal("HTTPS through a trusted proxy should send HSTS")
	}
	spoofed := &client{h: ws.h, remote: "203.0.113.7:80", headers: map[string]string{"X-Forwarded-Proto": "https"}}
	if _, _, h := spoofed.send("GET", "/", ""); h.Get("Strict-Transport-Security") != "" {
		t.Fatal("only a trusted proxy says the request was HTTPS")
	}
	ws.person(t, "ada", "admin")
	proxied.do("POST", "/api/session", `{"username":"ada","password":"ada-password"}`)
	if proxied.cookie == nil || !proxied.cookie.Secure {
		t.Fatal("the session cookie is Secure over HTTPS")
	}
}
