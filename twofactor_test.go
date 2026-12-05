package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// Set up two-factor sign-in for a signed-in browser; it returns the key and
// the recovery codes.
func (ws *workspace) enroll(t *testing.T, c *client) (string, []string) {
	t.Helper()
	code, body := c.do("POST", "/api/account/two-factor", "")
	var setup struct {
		Secret, URI string
		QR          qrImage
	}
	if code != 200 || json.Unmarshal([]byte(body), &setup) != nil {
		t.Fatalf("start: %d %s", code, body)
	}
	secret := strings.ReplaceAll(setup.Secret, " ", "")
	if !strings.Contains(setup.URI, "secret="+secret) || setup.QR.Size < 21 || setup.QR.Path == "" {
		t.Fatalf("the app gets the key as a QR code and as text: %s", body)
	}
	code, body = c.do("POST", "/api/account/two-factor/confirm", fmt.Sprintf(`{"code":%q}`, totpCode(secret, totpStep(ws.clock))))
	var done struct {
		RecoveryCodes []string
		Identity      identity
	}
	if code != 200 || json.Unmarshal([]byte(body), &done) != nil || len(done.RecoveryCodes) != recoveryCodeCount || !done.Identity.TwoFactor {
		t.Fatalf("confirm: %d %s", code, body)
	}
	return secret, done.RecoveryCodes
}

// The first step of a sign-in with two-factor sign-in on: the right password
// starts no session, it asks for the code.
func (ws *workspace) password(t *testing.T, c *client, username string) string {
	t.Helper()
	code, body := c.do("POST", "/api/session", fmt.Sprintf(`{"username":%q,"password":%q}`, username, username+"-password"))
	var reply struct {
		TwoFactor bool
		Challenge string
	}
	if code != 200 || json.Unmarshal([]byte(body), &reply) != nil || !reply.TwoFactor || len(reply.Challenge) != 64 {
		t.Fatalf("password step: %d %s", code, body)
	}
	return reply.Challenge
}

func secondStep(c *client, challenge, field, value string) (int, string) {
	return c.do("POST", "/api/session/two-factor", fmt.Sprintf(`{"challenge":%q,%q:%q}`, challenge, field, value))
}

func TestTwoFactorSignIn(t *testing.T) {
	rc, srv := newReceiver(t)
	ws := newWorkspace(t)
	if _, err := ws.m.addChannel(t.Context(), notifyChannel{Kind: "webhook", Name: "security", URL: srv.URL + "/s", Categories: []string{categorySecurity}}); err != nil {
		t.Fatal(err)
	}
	ws.person(t, "ada", "operator")
	laptop := ws.signIn(t, "ada")
	phone := ws.signIn(t, "ada")
	if code, body := laptop.do("GET", "/api/account/two-factor", ""); code != 200 || !strings.Contains(body, `"enabled":false`) {
		t.Fatalf("off at first: %d %s", code, body)
	}
	if code, _ := laptop.do("POST", "/api/account/two-factor/confirm", `{"code":"123456"}`); code != 409 {
		t.Fatal("confirmed without a key")
	}
	if code, _ := laptop.do("POST", "/api/account/two-factor", ""); code != 200 {
		t.Fatal("start")
	}
	if code, body := laptop.do("POST", "/api/account/two-factor/confirm", `{"code":"000000"}`); code != 400 || !strings.Contains(body, "doesn’t match") {
		t.Fatalf("a wrong first code: %d %s", code, body)
	}
	secret, recovery := ws.enroll(t, laptop)
	if code, _ := laptop.do("POST", "/api/account/two-factor", ""); code != 409 {
		t.Fatal("a second key while one is on")
	}
	// The other browser had signed in with the password alone.
	if code, _ := phone.do("GET", "/api/session", ""); code != 401 {
		t.Fatal("other sessions end when two-factor sign-in turns on")
	}
	if code, body := laptop.do("GET", "/api/session", ""); code != 200 || !strings.Contains(body, `"twoFactor":true`) {
		t.Fatalf("this browser stays: %d %s", code, body)
	}
	if code, body := laptop.do("GET", "/api/account/two-factor", ""); code != 200 || !strings.Contains(body, `"recoveryCodes":10`) {
		t.Fatalf("status: %d %s", code, body)
	}

	// Signing in: the password, then a code.
	browser := &client{h: ws.h, remote: "203.0.113.7:5000"}
	challenge := ws.password(t, browser, "ada")
	if browser.cookie != nil {
		t.Fatal("the password alone starts no session")
	}
	if code, body := secondStep(browser, challenge, "code", "000000"); code != 401 || !strings.Contains(body, "isn’t right") {
		t.Fatalf("a wrong code: %d %s", code, body)
	}
	if code, _ := secondStep(browser, challenge, "code", totpCode(secret, totpStep(ws.clock))); code != 401 {
		t.Fatal("the code used to set it up works again")
	}
	next := totpCode(secret, totpStep(ws.clock)+1)
	if code, body := secondStep(browser, challenge, "code", next[:3]+" "+next[3:]); code != 200 || browser.cookie == nil || !strings.Contains(body, `"username":"ada"`) {
		t.Fatalf("the right code: %d %s", code, body)
	}
	if code, _ := secondStep(&client{h: ws.h}, challenge, "code", next); code != 401 {
		t.Fatal("a challenge works once")
	}
	if code, _ := browser.do("GET", "/api/instances", ""); code != 200 {
		t.Fatal("signed in")
	}
	key := &client{h: ws.h, bearer: "test-token"}
	p := auditPageOf(t, key, "q=sign")
	if e, ok := findAudit(p, "Sign in", "failure"); !ok || e.Detail != "Wrong authenticator code" || e.Target != "ada" {
		t.Fatalf("wrong codes are recorded: %+v", p.Items)
	}
	if e, ok := findAudit(p, "Sign in", "success"); !ok || e.Detail != "With a code from the authenticator app" || e.IP != "203.0.113.7" {
		t.Fatalf("the sign-in is recorded: %+v", e)
	}

	// A recovery code works once, and the security channel hears of it.
	ws.clock = ws.clock.Add(time.Minute)
	before := rc.count()
	challenge = ws.password(t, browser, "ada")
	if code, body := secondStep(browser, challenge, "recoveryCode", strings.ToUpper(recovery[0])); code != 200 {
		t.Fatalf("a recovery code: %d %s", code, body)
	}
	ws.m.alerts.pending.Wait()
	if rc.count() != before+1 || rc.last()["title"] != "ada signed in with a recovery code" || !strings.Contains(fmt.Sprint(rc.last()["detail"]), "9 recovery codes left") {
		t.Fatalf("alert: %v", rc.last())
	}
	challenge = ws.password(t, browser, "ada")
	if code, body := secondStep(browser, challenge, "recoveryCode", recovery[0]); code != 401 || !strings.Contains(body, "used already") {
		t.Fatalf("a used recovery code: %d %s", code, body)
	}
	if code, _ := secondStep(browser, challenge, "code", totpCode(secret, totpStep(ws.clock))); code != 200 {
		t.Fatal("a right code after a wrong one") // which also clears the failures in a row
	}
	if code, body := laptop.do("GET", "/api/account/two-factor", ""); !strings.Contains(body, `"recoveryCodes":9`) {
		t.Fatalf("9 left: %d %s", code, body)
	}

	// Five wrong codes: the password again, and the username locks like
	// after wrong passwords.
	ws.clock = ws.clock.Add(time.Minute)
	challenge = ws.password(t, browser, "ada")
	var code int
	var body string
	for range challengeAttempts {
		code, body = secondStep(browser, challenge, "code", "999999")
	}
	if code != 401 || !strings.Contains(body, `"code":"signin"`) {
		t.Fatalf("too many wrong codes: %d %s", code, body)
	}
	if code, _ := browser.do("POST", "/api/session", `{"username":"ada","password":"ada-password"}`); code != 429 {
		t.Fatalf("the username is locked: %d", code)
	}
	ws.m.alerts.pending.Wait()
	if !strings.Contains(fmt.Sprint(rc.last()["detail"]), "the right password but a wrong two-factor code") {
		t.Fatalf("the lockout alert says the password is known: %v", rc.last())
	}

	// A challenge lasts five minutes.
	ws.clock = ws.clock.Add(time.Hour)
	challenge = ws.password(t, browser, "ada")
	ws.clock = ws.clock.Add(challengeLifetime)
	if code, body := secondStep(browser, challenge, "code", totpCode(secret, totpStep(ws.clock))); code != 401 || !strings.Contains(body, `"code":"signin"`) {
		t.Fatalf("an old challenge: %d %s", code, body)
	}
}

func TestResetLinksStillAskForTheCode(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "ada", "admin")
	bob := ws.person(t, "bob", "operator")
	secret, _ := ws.enroll(t, ws.signIn(t, "bob"))
	_, body := ws.signIn(t, "ada").do("POST", "/api/users/"+bob.ID+"/reset", "")
	var reset struct{ Secret string }
	json.Unmarshal([]byte(body), &reset)
	browser := &client{h: ws.h}
	code, body := browser.do("POST", "/api/invites/"+reset.Secret, `{"password":"bob-new-password"}`)
	var reply struct{ Challenge string }
	if code != 200 || json.Unmarshal([]byte(body), &reply) != nil || reply.Challenge == "" || browser.cookie != nil {
		t.Fatalf("the new password, then the code: %d %s", code, body)
	}
	if code, _ := secondStep(browser, reply.Challenge, "code", totpCode(secret, totpStep(ws.clock)+1)); code != 200 || browser.cookie == nil {
		t.Fatal("signed in with the code")
	}
}

func TestTwoFactorCanBeRequired(t *testing.T) {
	rc, srv := newReceiver(t)
	ws := newWorkspace(t)
	if _, err := ws.m.addChannel(t.Context(), notifyChannel{Kind: "webhook", Name: "security", URL: srv.URL + "/s", Categories: []string{categorySecurity}}); err != nil {
		t.Fatal(err)
	}
	ws.person(t, "ada", "admin")
	ws.person(t, "bob", "admin")
	ws.person(t, "carol", "viewer")
	ada := ws.signIn(t, "ada")
	settings := func(rule string) string {
		return fmt.Sprintf(`{"passwordMinLength":10,"blockGuessablePasswords":true,"sessionHours":12,"auditRetentionDays":365,"requireTwoFactor":%q}`, rule)
	}
	if code, body := ada.do("PUT", "/api/security", settings("sometimes")); code != 400 {
		t.Fatalf("an unknown rule: %d %s", code, body)
	}
	if code, body := ada.do("PUT", "/api/security", settings("admins")); code != 409 || !strings.Contains(body, "your own account first") {
		t.Fatalf("requiring it without having it: %d %s", code, body)
	}
	ws.enroll(t, ada)
	if code, body := ada.do("PUT", "/api/security", settings("admins")); code != 200 {
		t.Fatalf("require it for administrators: %d %s", code, body)
	}
	ws.m.alerts.pending.Wait()
	if !strings.Contains(fmt.Sprint(rc.last()["detail"]), "Two-factor sign-in: optional → required for administrators") {
		t.Fatalf("the change is described: %v", rc.last())
	}
	if code, body := ada.do("GET", "/api/security", ""); code != 200 || !strings.Contains(body, `"twoFactor":{"people":3,"on":1,"admins":2,"adminsOn":1}`) {
		t.Fatalf("who uses it: %d %s", code, body)
	}
	if code, body := ada.do("DELETE", "/api/account/two-factor", ""); code != 409 || !strings.Contains(body, "required for administrators") {
		t.Fatalf("turning off a required second step: %d %s", code, body)
	}

	// An administrator without it can only set it up, and isn't logged for
	// every refresh the console makes meanwhile.
	bob := ws.signIn(t, "bob")
	if _, body := bob.do("GET", "/api/session", ""); !strings.Contains(body, `"mustEnroll":true`) {
		t.Fatalf("the session says so: %s", body)
	}
	entries := len(auditPageOf(t, ada, "").Items)
	for _, path := range []string{"/api/instances", "/api/users", "/api/account/sessions"} {
		if code, body := bob.do("GET", path, ""); code != 403 || !strings.Contains(body, `"code":"enroll"`) {
			t.Fatalf("%s before setting it up: %d %s", path, code, body)
		}
	}
	if got := len(auditPageOf(t, ada, "").Items); got != entries {
		t.Fatalf("refreshes were logged: %d → %d", entries, got)
	}
	if code, body := bob.do("GET", "/api/account/two-factor", ""); code != 200 || !strings.Contains(body, `"required":true`) {
		t.Fatalf("status: %d %s", code, body)
	}
	ws.enroll(t, bob)
	if code, _ := bob.do("GET", "/api/instances", ""); code != 200 {
		t.Fatal("set up, the console opens")
	}
	// Viewers aren't asked, until everyone is.
	carol := ws.signIn(t, "carol")
	if code, _ := carol.do("GET", "/api/instances", ""); code != 200 {
		t.Fatal("a viewer isn't asked")
	}
	if code, _ := ada.do("PUT", "/api/security", settings("everyone")); code != 200 {
		t.Fatal("require it for everyone")
	}
	if code, body := carol.do("GET", "/api/instances", ""); code != 403 || !strings.Contains(body, `"code":"enroll"`) {
		t.Fatalf("open sessions are asked at once: %d %s", code, body)
	}
	if code, _ := (&client{h: ws.h, bearer: "test-token"}).do("GET", "/api/instances", ""); code != 200 {
		t.Fatal("the API key is never asked")
	}
	if code, _ := carol.do("DELETE", "/api/session", ""); code != 204 {
		t.Fatal("signing out still works")
	}
}

func TestTwoFactorTurnsOffAndResets(t *testing.T) {
	rc, srv := newReceiver(t)
	ws := newWorkspace(t)
	if _, err := ws.m.addChannel(t.Context(), notifyChannel{Kind: "webhook", Name: "security", URL: srv.URL + "/s", Categories: []string{categorySecurity}}); err != nil {
		t.Fatal(err)
	}
	ws.person(t, "ada", "admin")
	bob := ws.person(t, "bob", "operator")
	ada, bobs := ws.signIn(t, "ada"), ws.signIn(t, "bob")
	_, old := ws.enroll(t, bobs)

	// New recovery codes and turning it off need the password again after a while.
	ws.clock = ws.clock.Add(confirmWindow + time.Minute)
	if code, body := bobs.do("POST", "/api/account/two-factor/recovery-codes", ""); code != 403 || !strings.Contains(body, `"code":"confirm"`) {
		t.Fatalf("new codes without the password: %d %s", code, body)
	}
	bobs.do("POST", "/api/session/confirm", `{"password":"bob-password"}`)
	code, body := bobs.do("POST", "/api/account/two-factor/recovery-codes", "")
	var fresh struct{ RecoveryCodes []string }
	if code != 200 || json.Unmarshal([]byte(body), &fresh) != nil || len(fresh.RecoveryCodes) != recoveryCodeCount || slices.Contains(fresh.RecoveryCodes, old[0]) {
		t.Fatalf("new codes: %d %s", code, body)
	}
	challenge := ws.password(t, &client{h: ws.h}, "bob")
	if code, _ := secondStep(&client{h: ws.h}, challenge, "recoveryCode", old[1]); code != 401 {
		t.Fatal("the old codes stop working")
	}

	// An administrator resets it for someone who lost their phone, after
	// entering the password again like for every change an admin makes.
	if code, body := ada.do("DELETE", "/api/users/"+bob.ID+"/two-factor", ""); code != 403 || !strings.Contains(body, `"code":"confirm"`) {
		t.Fatalf("reset without the password: %d %s", code, body)
	}
	ada.do("POST", "/api/session/confirm", `{"password":"ada-password"}`)
	if code, _ := ada.do("DELETE", "/api/users/"+bob.ID+"/two-factor", ""); code != 200 {
		t.Fatal("reset")
	}
	ws.m.alerts.pending.Wait()
	if rc.last()["title"] != "Two-factor sign-in reset for bob" || !strings.Contains(fmt.Sprint(rc.last()["detail"]), "Reset by ada") {
		t.Fatalf("alert: %v", rc.last())
	}
	if code, _ := ada.do("DELETE", "/api/users/"+bob.ID+"/two-factor", ""); code != 409 {
		t.Fatal("reset twice")
	}
	if code, body := ada.do("GET", "/api/users", ""); !strings.Contains(body, `"username":"bob","name":"bob","role":"operator","status":"active"`) || strings.Contains(body, `"twoFactor":true`) {
		t.Fatalf("the list shows it off: %d %s", code, body)
	}
	ws.signIn(t, "bob") // the password alone again

	// Turning your own off.
	ws.enroll(t, ada)
	if code, _ := ada.do("DELETE", "/api/users/"+ws.person(t, "carol", "viewer").ID+"/two-factor", ""); code != 409 {
		t.Fatal("carol has none to reset")
	}
	if code, body := ada.do("DELETE", "/api/account/two-factor", ""); code != 204 {
		t.Fatalf("turn off: %d %s", code, body)
	}
	ws.m.alerts.pending.Wait()
	if rc.last()["title"] != "Two-factor sign-in turned off for ada" {
		t.Fatalf("alert: %v", rc.last())
	}
	p := auditPageOf(t, ada, "q=two-factor")
	for _, action := range []string{"Start two-factor setup", "Turn on two-factor sign-in", "Turn off two-factor sign-in", "Reset user’s two-factor sign-in"} {
		if _, ok := findAudit(p, action, "success"); !ok {
			t.Fatalf("%s is recorded: %+v", action, p.Items)
		}
	}

	// The command line, for the only administrator.
	ws.enroll(t, ada)
	server := httptest.NewServer(ws.h)
	defer server.Close()
	if err := resetTwoFactor(server.URL, "test-token", "carol"); err == nil || !strings.Contains(err.Error(), "doesn’t use") {
		t.Fatalf("carol: %v", err)
	}
	if err := resetTwoFactor(server.URL, "test-token", "ADA"); err != nil {
		t.Fatal(err)
	}
	if u, _ := ws.a.accounts.find(ada.me(t).ID); u.TwoFactor != nil {
		t.Fatal("the command turned it off")
	}
	var out, errOut strings.Builder
	if code := command([]string{"help"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "reset-two-factor") {
		t.Fatal("help text")
	}
}

func (c *client) me(t *testing.T) identity {
	t.Helper()
	code, body := c.do("GET", "/api/session", "")
	var id identity
	if code != 200 || json.Unmarshal([]byte(body), &id) != nil {
		t.Fatalf("session: %d %s", code, body)
	}
	return id
}
