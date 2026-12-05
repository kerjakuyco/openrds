package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type madeToken struct {
	Secret string    `json:"secret"`
	Token  tokenView `json:"token"`
}

// Make a token from a signed-in browser.
func makeToken(t *testing.T, c *client, body string) madeToken {
	t.Helper()
	code, reply := c.do("POST", "/api/account/tokens", body)
	var made madeToken
	if code != 201 || json.Unmarshal([]byte(reply), &made) != nil {
		t.Fatalf("make a token %s: %d %s", body, code, reply)
	}
	return made
}

func tokensOf(t *testing.T, c *client) []tokenView {
	t.Helper()
	code, body := c.do("GET", "/api/account/tokens", "")
	var reply struct{ Tokens []tokenView }
	if code != 200 || json.Unmarshal([]byte(body), &reply) != nil {
		t.Fatalf("tokens: %d %s", code, body)
	}
	return reply.Tokens
}

func TestPersonalTokensActAsTheirOwner(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "ada", "operator")
	ada := ws.signIn(t, "ada")

	for body, want := range map[string]int{
		`{"name":""}`:                                400,
		`{"name":"ci","days":14}`:                    400,
		`{"name":"ci","role":"admin"}`:               403,
		`{"name":"ci","role":"superuser"}`:           400,
		`{"name":"a\u0007b"}`:                        400,
		`{"name":"` + strings.Repeat("x", 65) + `"}`: 400,
	} {
		if code, reply := ada.do("POST", "/api/account/tokens", body); code != want {
			t.Fatalf("%s: %d %s, want %d", body, code, reply, want)
		}
	}
	made := makeToken(t, ada, `{"name":"  CI   deploys "}`)
	if !strings.HasPrefix(made.Secret, tokenPrefix) || len(made.Secret) != len(tokenPrefix)+48 {
		t.Fatalf("the secret: %q", made.Secret)
	}
	v := made.Token
	if v.Name != "CI deploys" || v.Role != "operator" || v.State != "active" || v.Hint != made.Secret[:9] || v.LastUsed != nil ||
		v.Expires.Sub(v.Created) != defaultTokenDays*24*time.Hour {
		t.Fatalf("the new token: %+v", v)
	}
	if code, body := ada.do("POST", "/api/account/tokens", `{"name":"ci DEPLOYS"}`); code != 409 {
		t.Fatalf("a second token with the same name: %d %s", code, body)
	}
	// Only the hash is kept.
	raw, err := os.ReadFile(filepath.Join(ws.m.dir, "tokens.json"))
	if err != nil || strings.Contains(string(raw), made.Secret) || !strings.Contains(string(raw), hashSecret(made.Secret)) {
		t.Fatalf("tokens.json keeps the secret: %v %s", err, raw)
	}

	script := &client{h: ws.h, bearer: made.Secret, remote: "198.51.100.4:4000"}
	code, body := script.do("GET", "/api/session", "")
	var me identity
	if code != 200 || json.Unmarshal([]byte(body), &me) != nil || me.Username != "ada" || me.Role != "operator" || me.TokenName != "CI deploys" || me.Token {
		t.Fatalf("who the token is: %d %s", code, body)
	}
	if code, _ := script.do("GET", "/api/instances", ""); code != 200 {
		t.Fatal("the token reads")
	}
	if code, _ := script.do("PUT", "/api/security", `{}`); code != 403 {
		t.Fatal("the token does what its owner can’t")
	}
	list := tokensOf(t, ada)
	if len(list) != 1 || list[0].LastUsed == nil || list[0].LastIP != "198.51.100.4" {
		t.Fatalf("last use: %+v", list)
	}

	// The audit log names the person and the token.
	p := auditPageOf(t, ws.signInAdmin(t), "q=deploys")
	e, ok := findAudit(p, "Change security settings", "denied")
	if !ok || e.Actor != "ada" || e.Via != "API token" || e.Token != "CI deploys" || e.IP != "198.51.100.4" {
		t.Fatalf("the audit entry: %+v %v", e, ok)
	}

	// A new console reads the hash and the last use back.
	ws.a.tokens.flush()
	again := openTokens(filepath.Join(ws.m.dir, "tokens.json"))
	if got, works := again.lookup(made.Secret, "198.51.100.4"); !works || got.Name != "CI deploys" || got.LastUsed == nil {
		t.Fatalf("after a restart: %+v %v", got, works)
	}
}

// A browser of an administrator signed in now, for the audit log.
func (ws *workspace) signInAdmin(t *testing.T) *client {
	t.Helper()
	if !slices.ContainsFunc(ws.a.accounts.views(), func(v userView) bool { return v.Username == "root" }) {
		ws.person(t, "root", "admin")
	}
	return ws.signIn(t, "root")
}

func TestATokensRoleIsCappedByItsOwners(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "root", "admin")
	grace := ws.person(t, "grace", "admin")
	g := ws.signIn(t, "grace")
	viewer := makeToken(t, g, `{"name":"dashboards","role":"viewer","days":30}`)
	admin := makeToken(t, g, `{"name":"automation","role":"admin","days":365}`)
	if viewer.Token.Expires.Sub(viewer.Token.Created) != 30*24*time.Hour || admin.Token.Expires.Sub(admin.Token.Created) != 365*24*time.Hour {
		t.Fatal("the lifetimes")
	}
	if code, _ := (&client{h: ws.h, bearer: viewer.Secret}).do("POST", "/api/instances", `{}`); code != 403 {
		t.Fatal("a viewer token creates databases")
	}
	automation := &client{h: ws.h, bearer: admin.Secret}
	if code, _ := automation.do("GET", "/api/users", ""); code != 200 {
		t.Fatal("an admin token lists users")
	}
	// Grace becomes a viewer: her admin token now acts as one.
	root := ws.signIn(t, "root")
	if code, body := root.do("PATCH", "/api/users/"+grace.ID, `{"role":"viewer"}`); code != 200 {
		t.Fatalf("demote: %d %s", code, body)
	}
	if code, _ := automation.do("GET", "/api/users", ""); code != 403 {
		t.Fatal("the admin token outlives its owner’s role")
	}
	var acts string
	for _, v := range tokensOf(t, ws.signIn(t, "grace")) {
		if v.Name == "automation" {
			acts = v.ActsAs
		}
	}
	if acts != "viewer" {
		t.Fatalf("the list says what the token acts as: %q", acts)
	}
}

func TestTokensCantChangeTheirAccount(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "ada", "admin")
	ada := ws.signIn(t, "ada")
	one := makeToken(t, ada, `{"name":"one"}`)
	two := makeToken(t, ada, `{"name":"two"}`)
	script := &client{h: ws.h, bearer: one.Secret}
	for _, call := range [][2]string{
		{"PATCH", "/api/account"},
		{"POST", "/api/account/password"},
		{"POST", "/api/account/tokens"},
		{"POST", "/api/account/tokens/" + two.Token.ID + "/regenerate"},
		{"DELETE", "/api/account/tokens/" + two.Token.ID},
		{"GET", "/api/account/sessions"},
		{"POST", "/api/account/two-factor"},
		{"POST", "/api/session/confirm"},
	} {
		code, body := script.do(call[0], call[1], `{"name":"x","password":"x"}`)
		if code != 403 || !strings.Contains(body, `"code":"token"`) {
			t.Fatalf("%s %s: %d %s", call[0], call[1], code, body)
		}
	}
	if code, _ := script.do("GET", "/api/account/tokens", ""); code != 200 {
		t.Fatal("a token lists its account’s tokens")
	}
	// Nor sign a browser in.
	if code, body := script.do("POST", "/api/session", ""); code != 401 || !strings.Contains(body, "for scripts") || script.cookie != nil {
		t.Fatalf("a browser session from a token: %d %s", code, body)
	}
	// A token revokes itself.
	if code, _ := script.do("DELETE", "/api/account/tokens/"+one.Token.ID, ""); code != 204 {
		t.Fatal("a token revokes itself")
	}
	if code, body := script.do("GET", "/api/instances", ""); code != 401 || !strings.Contains(body, "isn’t valid") {
		t.Fatalf("a revoked token: %d %s", code, body)
	}
}

func TestTokensExpireAndGetNewSecrets(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "ada", "operator")
	ada := ws.signIn(t, "ada")
	made := makeToken(t, ada, `{"name":"nightly","days":7}`)
	script := &client{h: ws.h, bearer: made.Secret, remote: "198.51.100.9:1"}
	if code, _ := script.do("GET", "/api/instances", ""); code != 200 {
		t.Fatal("a new token works")
	}
	// A quarter of a 7-day life before the end, it counts as expiring.
	ws.clock = ws.clock.Add(5 * 24 * time.Hour)
	if s := tokensOf(t, ws.signIn(t, "ada"))[0].State; s != "active" {
		t.Fatalf("five days in: %s", s)
	}
	ws.clock = ws.clock.Add(12 * time.Hour)
	if code, _ := script.do("GET", "/api/instances", ""); code != 200 {
		t.Fatal("an expiring token works")
	}
	if s := tokensOf(t, ws.signIn(t, "ada"))[0].State; s != "expiring" {
		t.Fatalf("five and a half days in: %s", s)
	}
	ws.clock = ws.clock.Add(36 * time.Hour)
	code, body := script.do("GET", "/api/instances", "")
	if code != 401 || !strings.Contains(body, "“nightly” expired on") {
		t.Fatalf("an expired token: %d %s", code, body)
	}
	ada = ws.signIn(t, "ada")
	p := auditPageOf(t, ws.signInAdmin(t), "result=denied")
	if e, ok := findAudit(p, "Use the API", "denied"); !ok || e.Actor != "ada" || e.Token != "nightly" || !strings.Contains(e.Detail, "expired") {
		t.Fatalf("the refusal is recorded under its owner: %+v %v", e, ok)
	}
	if s := tokensOf(t, ada)[0].State; s != "expired" {
		t.Fatalf("listed as %s", s)
	}
	// A new secret, for another 90 days; the old one stays dead.
	code, body = ada.do("POST", "/api/account/tokens/"+made.Token.ID+"/regenerate", `{"days":90}`)
	var again madeToken
	if code != 200 || json.Unmarshal([]byte(body), &again) != nil || again.Secret == made.Secret || again.Token.State != "active" || again.Token.ID != made.Token.ID {
		t.Fatalf("regenerate: %d %s", code, body)
	}
	if code, _ := script.do("GET", "/api/instances", ""); code != 401 {
		t.Fatal("the old secret works after regenerating")
	}
	script.bearer = again.Secret
	if code, _ := script.do("GET", "/api/instances", ""); code != 200 {
		t.Fatal("the new secret works")
	}
	// Expired tokens are listed for a month, then go.
	ws.clock = ws.clock.Add(91*24*time.Hour + keepExpired)
	ws.a.tokens.flush()
	if list := tokensOf(t, ws.signIn(t, "ada")); len(list) != 0 {
		t.Fatalf("a long-expired token is still listed: %+v", list)
	}
}

func TestTokensFollowTheirAccount(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "root", "admin")
	bob := ws.person(t, "bob", "operator")
	made := makeToken(t, ws.signIn(t, "bob"), `{"name":"backups"}`)
	script := &client{h: ws.h, bearer: made.Secret}
	root := ws.signIn(t, "root")

	if code, _ := root.do("PATCH", "/api/users/"+bob.ID, `{"disabled":true}`); code != 200 {
		t.Fatal("disable")
	}
	if code, body := script.do("GET", "/api/instances", ""); code != 401 || !strings.Contains(body, "disabled") {
		t.Fatalf("a disabled account’s token: %d %s", code, body)
	}
	if code, _ := root.do("PATCH", "/api/users/"+bob.ID, `{"disabled":false}`); code != 200 {
		t.Fatal("enable")
	}
	if code, _ := script.do("GET", "/api/instances", ""); code != 200 {
		t.Fatal("the token works again with the account")
	}
	// A password reset pauses the tokens until the new password is set.
	code, body := root.do("POST", "/api/users/"+bob.ID+"/reset", "")
	var reset struct{ Secret string }
	if code != 200 || json.Unmarshal([]byte(body), &reset) != nil {
		t.Fatalf("reset: %d %s", code, body)
	}
	if code, body := script.do("GET", "/api/instances", ""); code != 401 || !strings.Contains(body, "new password") {
		t.Fatalf("during a reset: %d %s", code, body)
	}
	if _, err := ws.a.accounts.redeem(reset.Secret, "bob-password"); err != nil {
		t.Fatal(err)
	}
	if code, _ := script.do("GET", "/api/instances", ""); code != 200 {
		t.Fatal("the token works after the new password")
	}
	// An administrator sees and revokes them.
	code, body = root.do("GET", "/api/users/"+bob.ID+"/tokens", "")
	if code != 200 || !strings.Contains(body, `"name":"backups"`) || strings.Contains(body, "hash") {
		t.Fatalf("an account’s tokens: %d %s", code, body)
	}
	second := makeToken(t, ws.signIn(t, "bob"), `{"name":"reports","role":"viewer"}`)
	if code, _ := root.do("DELETE", "/api/users/"+bob.ID+"/tokens/"+second.Token.ID, ""); code != 204 {
		t.Fatal("an administrator revokes a token")
	}
	if code, _ := (&client{h: ws.h, bearer: second.Secret}).do("GET", "/api/instances", ""); code != 401 {
		t.Fatal("a revoked token works")
	}
	if code, _ := root.do("DELETE", "/api/users/"+bob.ID+"/tokens/"+second.Token.ID, ""); code != 404 {
		t.Fatal("revoking twice")
	}
	// Deleting the account deletes its tokens.
	if code, _ := root.do("DELETE", "/api/users/"+bob.ID, ""); code != 204 {
		t.Fatal("delete")
	}
	if code, _ := script.do("GET", "/api/instances", ""); code != 401 {
		t.Fatal("a deleted account’s token works")
	}
	if raw, _ := os.ReadFile(filepath.Join(ws.m.dir, "tokens.json")); strings.Contains(string(raw), bob.ID) {
		t.Fatalf("the deleted account’s tokens are kept: %s", raw)
	}
}

func TestMakingATokenTakesARecentPassword(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "ada", "viewer")
	ada := ws.signIn(t, "ada")
	ws.clock = ws.clock.Add(confirmWindow + time.Minute)
	if code, body := ada.do("POST", "/api/account/tokens", `{"name":"ci"}`); code != 403 || !strings.Contains(body, `"code":"confirm"`) {
		t.Fatalf("no recent password: %d %s", code, body)
	}
	if code, _ := ada.do("POST", "/api/session/confirm", `{"password":"ada-password"}`); code != 204 {
		t.Fatal("confirm")
	}
	if made := makeToken(t, ada, `{"name":"ci"}`); made.Token.Role != "viewer" {
		t.Fatalf("a viewer’s token: %+v", made.Token)
	}
	for i := 1; i < maxAccountTokens; i++ {
		makeToken(t, ada, fmt.Sprintf(`{"name":"t%d"}`, i))
	}
	if code, body := ada.do("POST", "/api/account/tokens", `{"name":"one more"}`); code != 409 || !strings.Contains(body, "the most") {
		t.Fatalf("past the limit: %d %s", code, body)
	}
}

func TestTokensOfAccountsThatMustSetUpTwoFactorStop(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "ada", "admin")
	ws.person(t, "carol", "operator")
	made := makeToken(t, ws.signIn(t, "carol"), `{"name":"ci"}`)
	script := &client{h: ws.h, bearer: made.Secret}
	ada := ws.signIn(t, "ada")
	ws.enroll(t, ada)
	rule := `{"passwordMinLength":10,"blockGuessablePasswords":true,"sessionHours":12,"auditRetentionDays":365,"requireTwoFactor":"everyone"}`
	if code, body := ada.do("PUT", "/api/security", rule); code != 200 {
		t.Fatalf("require two-factor: %d %s", code, body)
	}
	if code, body := script.do("GET", "/api/instances", ""); code != 403 || !strings.Contains(body, `"code":"enroll"`) || !strings.Contains(body, "API tokens work again") {
		t.Fatalf("a token of an account without two-factor: %d %s", code, body)
	}
}

func TestExpiringTokensInUseAreAnnouncedOnce(t *testing.T) {
	rc, srv := newReceiver(t)
	ws := newWorkspace(t)
	if _, err := ws.m.addChannel(t.Context(), notifyChannel{Kind: "webhook", Name: "security", URL: srv.URL + "/s", Categories: []string{categorySecurity}}); err != nil {
		t.Fatal(err)
	}
	ws.person(t, "ada", "operator")
	ada := ws.signIn(t, "ada")
	used := makeToken(t, ada, `{"name":"deploys","days":30}`)
	makeToken(t, ada, `{"name":"unused","days":30}`)
	(&client{h: ws.h, bearer: used.Secret, remote: "198.51.100.4:1"}).do("GET", "/api/instances", "")
	if due := ws.a.tokens.dueWarnings(); len(due) != 0 {
		t.Fatalf("warned at once: %+v", due)
	}
	ws.clock = ws.clock.Add(23*24*time.Hour + time.Minute)
	due := ws.a.tokens.dueWarnings()
	if len(due) != 1 || due[0].Name != "deploys" {
		t.Fatalf("a week before: %+v", due)
	}
	if again := ws.a.tokens.dueWarnings(); len(again) != 0 {
		t.Fatalf("warned twice: %+v", again)
	}
	before := rc.count()
	ws.m.tokenExpiring(ws.a.accounts, due[0])
	ws.m.alerts.pending.Wait()
	if rc.count() != before+1 || !strings.Contains(fmt.Sprint(rc.last()["title"]), "“deploys” of ada expires") ||
		!strings.Contains(fmt.Sprint(rc.last()["detail"]), "198.51.100.4") {
		t.Fatalf("the alert: %v", rc.last())
	}
	if !strings.Contains(eventsText(t, ws.m), "API token expiring") {
		t.Fatal("no event for the owner")
	}
	// A new secret starts the clock again.
	if code, _ := ws.signIn(t, "ada").do("POST", "/api/account/tokens/"+used.Token.ID+"/regenerate", `{"days":30}`); code != 200 {
		t.Fatal("regenerate")
	}
	ws.a.tokens.mu.Lock()
	warned := ws.a.tokens.byID[used.Token.ID].Warned
	ws.a.tokens.mu.Unlock()
	if warned != nil {
		t.Fatal("a new secret keeps the old warning")
	}
}

func eventsText(t *testing.T, m *manager) string {
	t.Helper()
	m.activityMu.Lock()
	defer m.activityMu.Unlock()
	b, _ := json.Marshal(m.events)
	return string(b)
}

func TestRotatingTheAPIKey(t *testing.T) {
	rc, srv := newReceiver(t)
	ws := newWorkspace(t)
	if _, err := ws.m.addChannel(t.Context(), notifyChannel{Kind: "webhook", Name: "security", URL: srv.URL + "/s", Categories: []string{categorySecurity}}); err != nil {
		t.Fatal(err)
	}
	ws.person(t, "ada", "admin")
	ws.person(t, "bob", "operator")
	ada := ws.signIn(t, "ada")
	makeToken(t, ada, `{"name":"automation","role":"admin"}`)
	makeToken(t, ws.signIn(t, "bob"), `{"name":"ci"}`)
	script := &client{h: ws.h, bearer: "test-token", headers: map[string]string{"X-OpenRDS-Client": "command-line"}, remote: "127.0.0.1:9"}
	if code, _ := script.do("GET", "/api/instances", ""); code != 200 {
		t.Fatal("the key works")
	}
	// Two browsers signed in with the key; one of them rotates it.
	keyBrowser, other := &client{h: ws.h, bearer: "test-token"}, &client{h: ws.h, bearer: "test-token"}
	for _, b := range []*client{keyBrowser, other} {
		if code, _ := b.do("POST", "/api/session", ""); code != 204 || b.cookie == nil {
			t.Fatal("key sign-in")
		}
		b.bearer = ""
	}
	if code, _ := (&client{h: ws.h}).do("GET", "/api/api-key", ""); code != 401 {
		t.Fatal("anyone reads the key’s details")
	}
	if code, _ := ws.signIn(t, "bob").do("POST", "/api/api-key/rotate", ""); code != 403 {
		t.Fatal("an operator rotates the key")
	}
	code, body := ada.do("GET", "/api/api-key", "")
	var info struct {
		Ending string
		Usage  keyUsage
		Tokens map[string]int
	}
	if code != 200 || json.Unmarshal([]byte(body), &info) != nil || info.Ending != "oken" || info.Usage.LastFrom != "browser" ||
		info.Tokens["active"] != 2 || info.Tokens["admin"] != 1 || info.Tokens["owners"] != 2 || info.Usage.Rotated != nil {
		t.Fatalf("the key’s details: %d %s", code, body)
	}

	code, body = keyBrowser.do("POST", "/api/api-key/rotate", "")
	var rotated struct{ Key, Ending string }
	if code != 200 || json.Unmarshal([]byte(body), &rotated) != nil || len(rotated.Key) != 64 || rotated.Ending != rotated.Key[60:] {
		t.Fatalf("rotate: %d %s", code, body)
	}
	if code, _ := script.do("GET", "/api/instances", ""); code != 401 {
		t.Fatal("the old key works")
	}
	script.bearer = rotated.Key
	if code, _ := script.do("GET", "/api/instances", ""); code != 200 {
		t.Fatal("the new key works")
	}
	if raw, err := os.ReadFile(filepath.Join(ws.m.dir, "admin-token")); err != nil || strings.TrimSpace(string(raw)) != rotated.Key {
		t.Fatalf("admin-token: %v %q", err, raw)
	}
	if token, err := adminToken(ws.m.dir); err != nil || token != rotated.Key {
		t.Fatalf("the console reads the new key on its next start: %v", err)
	}
	if code, _ := keyBrowser.do("GET", "/api/instances", ""); code != 200 {
		t.Fatal("the browser that rotated the key was signed out")
	}
	if code, _ := other.do("GET", "/api/instances", ""); code != 401 {
		t.Fatal("another browser signed in with the old key stays signed in")
	}
	code, body = ada.do("GET", "/api/api-key", "")
	if json.Unmarshal([]byte(body), &info) != nil || code != 200 || info.Usage.Rotated == nil || info.Ending != rotated.Ending {
		t.Fatalf("after rotating: %d %s", code, body)
	}
	ws.m.alerts.pending.Wait()
	if !strings.Contains(fmt.Sprint(rc.last()["title"]), "API key rotated") {
		t.Fatalf("no alert: %v", rc.last())
	}
	p := auditPageOf(t, ada, "q=rotate")
	if e, ok := findAudit(p, "Rotate API key", "success"); !ok || e.Actor != "API key" || !strings.Contains(e.Detail, "1 browser sessions") {
		t.Fatalf("the audit entry: %+v %v", e, ok)
	}
}

func TestAnEmptyKeyMatchesNothing(t *testing.T) {
	var k apiKey
	if k.matches("") || (&apiKey{value: "abc"}).matches("") || !(&apiKey{value: "abc"}).matches("abc") {
		t.Fatal("key matching")
	}
}

func TestRotateAPIKeyCommand(t *testing.T) {
	ws := newWorkspace(t)
	server := httptest.NewServer(ws.h)
	defer server.Close()
	if _, err := rotateAPIKey(server.URL, "wrong"); err == nil {
		t.Fatal("rotated with a wrong key")
	}
	key, err := rotateAPIKey(server.URL, "test-token")
	if err != nil || len(key) != 64 {
		t.Fatalf("rotate: %q %v", key, err)
	}
	if _, err := rotateAPIKey(server.URL, "test-token"); err == nil {
		t.Fatal("the old key rotates again")
	}
	if again, err := rotateAPIKey(server.URL, key); err != nil || again == key {
		t.Fatalf("the new key rotates: %v", err)
	}
	p := auditPageOf(t, ws.signInAdmin(t), "q=rotate")
	if e, ok := findAudit(p, "Rotate API key", "success"); !ok || e.Via != "command line" {
		t.Fatalf("recorded as the command line: %+v %v", e, ok)
	}
	var out, errOut strings.Builder
	if code := command([]string{"help"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "rotate-api-key") {
		t.Fatal("help text")
	}
}
