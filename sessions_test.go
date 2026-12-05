package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	macChrome    = "Mozilla/5.0 (Macintosh; Intel Mac OS X 14_5) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	iphoneSafari = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1"
)

func (ws *workspace) signInFrom(t *testing.T, username, agent, remote string) *client {
	t.Helper()
	c := &client{h: ws.h, agent: agent, remote: remote}
	if code, body := c.do("POST", "/api/session", fmt.Sprintf(`{"username":%q,"password":%q}`, username, username+"-password")); code != 200 {
		t.Fatalf("sign in %s: %d %s", username, code, body)
	}
	return c
}

func mySessions(t *testing.T, c *client) []sessionView {
	t.Helper()
	code, body := c.do("GET", "/api/account/sessions", "")
	var list []sessionView
	if code != 200 || json.Unmarshal([]byte(body), &list) != nil {
		t.Fatalf("sessions: %d %s", code, body)
	}
	return list
}

func TestSessionsAreKeptOnTheServer(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "ada", "admin")
	laptop := ws.signInFrom(t, "ada", macChrome, "203.0.113.7:51000")
	ws.clock = ws.clock.Add(time.Minute)
	phone := ws.signInFrom(t, "ada", iphoneSafari, "198.51.100.20:40000")
	ws.clock = ws.clock.Add(time.Minute)

	list := mySessions(t, laptop) // the laptop was just seen, so it comes first
	if len(list) != 2 || !list[0].Current || list[0].Device != "Chrome on macOS" || list[0].IP != "203.0.113.7" ||
		list[1].Current || list[1].Device != "Safari on iPhone" || list[1].IP != "198.51.100.20" {
		t.Fatalf("sessions, most recently seen first, with this one marked: %+v", list)
	}
	// The cookie is an ID and a secret; the server keeps only the secret's hash.
	id, secret, _ := strings.Cut(laptop.cookie.Value, ".")
	if len(id) != 16 || len(secret) != 64 {
		t.Fatalf("cookie %q", laptop.cookie.Value)
	}
	saved, _ := os.ReadFile(filepath.Join(ws.m.dir, "sessions.json"))
	if strings.Contains(string(saved), secret) || !strings.Contains(string(saved), hashSecret(secret)) {
		t.Fatal("sessions.json must hold the hash of the secret, never the secret")
	}

	if code, _ := laptop.do("DELETE", "/api/account/sessions/"+list[0].ID, ""); code != 409 {
		t.Fatal("ending the current session goes through sign-out")
	}
	if code, _ := laptop.do("DELETE", "/api/account/sessions/"+list[1].ID, ""); code != 204 {
		t.Fatal("could not end the phone's session")
	}
	if code, _ := phone.do("GET", "/api/instances", ""); code != 401 {
		t.Fatal("an ended session still works")
	}
	ws.person(t, "bob", "operator")
	bob := ws.signIn(t, "bob")
	if code, _ := bob.do("DELETE", "/api/account/sessions/"+list[0].ID, ""); code != 404 {
		t.Fatal("one account ended another's session")
	}

	// Sessions outlive a restart of the console.
	ws.a.sessions.flush()
	again := openSessions(filepath.Join(ws.m.dir, "sessions.json"))
	if _, ok := again.lookup(laptop.cookie.Value, defaultSecurity()); !ok {
		t.Fatal("the session did not survive a restart")
	}
	// Signing out ends it on the server, not only in the browser.
	value := laptop.cookie.Value
	if code, _ := laptop.do("DELETE", "/api/session", ""); code != 204 || laptop.cookie != nil {
		t.Fatal("sign out")
	}
	if _, ok := ws.a.sessions.lookup(value, defaultSecurity()); ok {
		t.Fatal("the session outlived sign-out")
	}
}

func TestIdleSessionsEndAndRefreshesDontCount(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "ada", "admin")
	admin := ws.signIn(t, "ada")
	s := defaultSecurity()
	s.IdleMinutes = 30
	if _, err := ws.m.saveSecurity(s); err != nil {
		t.Fatal(err)
	}
	refresh := &client{h: ws.h, cookie: admin.cookie, headers: map[string]string{"X-OpenRDS-Refresh": "1"}}
	for range 4 { // an open console refreshing for 40 minutes, with no one there
		ws.clock = ws.clock.Add(10 * time.Minute)
		refresh.do("GET", "/api/instances", "")
	}
	if code, _ := admin.do("GET", "/api/instances", ""); code != 401 {
		t.Fatal("background refreshes kept an idle session alive")
	}
	admin = ws.signIn(t, "ada")
	for range 4 { // someone at work: each click counts
		ws.clock = ws.clock.Add(10 * time.Minute)
		if code, _ := admin.do("GET", "/api/instances", ""); code != 200 {
			t.Fatal("an active session ended")
		}
	}
	// The session's lifetime is a hard limit, active or not.
	s.SessionHours, s.IdleMinutes = 1, 0
	ws.m.saveSecurity(s)
	ws.clock = ws.clock.Add(25 * time.Minute)
	if code, _ := admin.do("GET", "/api/instances", ""); code != 401 {
		t.Fatal("a session outlived the session length")
	}
	// Too many sessions for one account: the least recently used go first.
	ws.m.saveSecurity(defaultSecurity())
	first := ws.signIn(t, "ada")
	for range maxAccountSessions {
		ws.clock = ws.clock.Add(time.Second)
		ws.signIn(t, "ada")
	}
	if code, _ := first.do("GET", "/api/instances", ""); code != 401 {
		t.Fatal("sessions per account are not capped")
	}
}

func TestSensitiveActionsAskForThePasswordAgain(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "ada", "admin")
	admin := ws.signIn(t, "ada")
	if code, _ := admin.do("POST", "/api/instances", `{"name":"orders","engine":"postgres","port":15432}`); code != 201 {
		t.Fatal("create")
	}
	// Right after signing in, nothing more is asked.
	if code, _ := admin.do("GET", "/api/instances/orders/connection", ""); code != 200 {
		t.Fatal("a fresh sign-in counts as confirmation")
	}
	ws.clock = ws.clock.Add(confirmWindow + time.Minute)
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/api/instances/orders/connection", ""},
		{"POST", "/api/users", `{"username":"bob","role":"viewer"}`},
		{"PUT", "/api/security", `{"passwordMinLength":12,"sessionHours":12,"auditRetentionDays":365}`},
		{"DELETE", "/api/instances/orders", ""},
	} {
		code, body := admin.do(c.method, c.path, c.body)
		if code != 403 || !strings.Contains(body, `"code":"confirm"`) {
			t.Fatalf("%s %s without confirmation: %d %s", c.method, c.path, code, body)
		}
	}
	if code, body := admin.do("GET", "/api/instances", ""); code != 200 {
		t.Fatalf("reading needs no confirmation: %d %s", code, body)
	}
	if code, _ := admin.do("POST", "/api/session/confirm", `{"password":"wrong-password"}`); code != 403 {
		t.Fatal("a wrong password confirmed")
	}
	if code, _ := admin.do("POST", "/api/session/confirm", `{"password":"ada-password"}`); code != 204 {
		t.Fatal("confirm")
	}
	_, body := admin.do("GET", "/api/session", "")
	var me sessionReply
	json.Unmarshal([]byte(body), &me)
	if me.ConfirmedUntil == nil || !me.ConfirmedUntil.After(ws.clock) {
		t.Fatalf("the session should say until when it is confirmed: %s", body)
	}
	if code, _ := admin.do("GET", "/api/instances/orders/connection", ""); code != 200 {
		t.Fatal("still asked after confirming")
	}
	// Each sensitive action keeps the window open.
	for range 3 {
		ws.clock = ws.clock.Add(confirmWindow - time.Minute)
		if code, _ := admin.do("GET", "/api/instances/orders/connection", ""); code != 200 {
			t.Fatal("the window closed while in use")
		}
	}
	// Scripts with the API key are never asked.
	ws.clock = ws.clock.Add(time.Hour)
	if code, _ := (&client{h: ws.h, bearer: "test-token"}).do("GET", "/api/instances/orders/connection", ""); code != 200 {
		t.Fatal("the API key was asked to confirm")
	}
	// Wrong passwords here count toward the sign-in lockout.
	for range lockoutAfter {
		admin.do("POST", "/api/session/confirm", `{"password":"wrong-password"}`)
	}
	if code, _ := admin.do("POST", "/api/session/confirm", `{"password":"ada-password"}`); code != 429 {
		t.Fatal("confirmation can be used to guess the password")
	}
}

func TestAdministratorsEndOtherPeoplesSessions(t *testing.T) {
	ws := newWorkspace(t)
	ada := ws.person(t, "ada", "admin")
	bob := ws.person(t, "bob", "operator")
	admin := ws.signIn(t, "ada")
	laptop := ws.signInFrom(t, "bob", macChrome, "203.0.113.7:1")
	ws.clock = ws.clock.Add(time.Minute)
	phone := ws.signInFrom(t, "bob", iphoneSafari, "203.0.113.8:1")
	code, body := admin.do("GET", "/api/users/"+bob.ID+"/sessions", "")
	var list []sessionView
	if json.Unmarshal([]byte(body), &list); code != 200 || len(list) != 2 {
		t.Fatalf("bob's sessions: %d %s", code, body)
	}
	if code, _ := admin.do("DELETE", "/api/users/"+bob.ID+"/sessions/"+list[0].ID, ""); code != 204 {
		t.Fatal("end one session")
	}
	if code, _ := phone.do("GET", "/api/instances", ""); code != 401 {
		t.Fatal("the newest session should have ended")
	}
	if code, _ := laptop.do("GET", "/api/instances", ""); code != 200 {
		t.Fatal("the other session should go on")
	}
	if code, _ := admin.do("POST", "/api/users/"+bob.ID+"/signout", ""); code != 204 {
		t.Fatal("sign out everywhere")
	}
	if code, _ := laptop.do("GET", "/api/instances", ""); code != 401 {
		t.Fatal("bob is still signed in somewhere")
	}
	if code, _ := admin.do("POST", "/api/users/"+ada.ID+"/signout", ""); code != 409 {
		t.Fatal("admins sign themselves out from their account page")
	}
	if code, _ := (&client{h: ws.h}).do("POST", "/api/session", `{"username":"bob","password":"bob-password"}`); code != 200 {
		t.Fatal("signing out everywhere must not lock the account")
	}
	// Disabling an account removes its sessions from the list too.
	ws.signIn(t, "bob")
	admin.do("PATCH", "/api/users/"+bob.ID, `{"disabled":true}`)
	if _, body := admin.do("GET", "/api/users/"+bob.ID+"/sessions", ""); body != "[]\n" {
		t.Fatalf("a disabled account still lists sessions: %s", body)
	}
}

func TestTooManyFailuresFromOneAddressLockItOut(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "ada", "admin")
	attacker := &client{h: ws.h, remote: "203.0.113.66:4000"}
	for i := range addressLimit {
		attacker.do("POST", "/api/session", fmt.Sprintf(`{"username":"user%d","password":"guess-guess-guess"}`, i))
	}
	if code, body := attacker.do("POST", "/api/session", `{"username":"ada","password":"ada-password"}`); code != 429 || !strings.Contains(body, "your address") {
		t.Fatalf("the address was not locked out: %d %s", code, body)
	}
	if c := ws.signInFrom(t, "ada", macChrome, "198.51.100.1:5000"); c == nil {
		t.Fatal("other addresses must still sign in")
	}
	ws.clock = ws.clock.Add(addressWindow + time.Second)
	if code, _ := attacker.do("POST", "/api/session", `{"username":"ada","password":"ada-password"}`); code != 200 {
		t.Fatal("the address lockout did not expire")
	}
}

func TestDeviceNames(t *testing.T) {
	for ua, want := range map[string]string{
		macChrome:    "Chrome on macOS",
		iphoneSafari: "Safari on iPhone",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36 Edg/131.0.0.0": "Edge on Windows",
		"Mozilla/5.0 (X11; Linux x86_64; rv:133.0) Gecko/20100101 Firefox/133.0":                                                        "Firefox on Linux",
		"curl/8.7.1": "curl",
		"":           "Unknown device",
	} {
		if got := deviceOf(ua); got != want {
			t.Errorf("%q: %q, want %q", ua, got, want)
		}
	}
}

func TestANewAPIKeyEndsTheOldKeysSessions(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "ada", "admin")
	person := ws.signIn(t, "ada")
	browser := &client{h: ws.h, bearer: "test-token"}
	if code, _ := browser.do("POST", "/api/session", ""); code != 204 || browser.cookie == nil {
		t.Fatal("no session from the API key")
	}
	browser.bearer = ""
	if code, _ := browser.do("GET", "/api/instances", ""); code != 200 {
		t.Fatal("the API key session works")
	}
	// The console restarts with a new key and the same sessions file.
	a := ws.a
	a.key = &apiKey{value: "a-new-token"}
	h := handler(ws.m, a)
	browser.h, person.h = h, h
	if code, _ := browser.do("GET", "/api/instances", ""); code != 401 {
		t.Fatal("a session started with the old API key still works")
	}
	if code, _ := person.do("GET", "/api/instances", ""); code != 200 {
		t.Fatal("people who signed in with a password stay signed in")
	}
	if n, _ := a.sessions.count(defaultSecurity()); n != 1 {
		t.Fatalf("the old key's session was kept: %d sessions", n)
	}
}
