package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestScopeRules(t *testing.T) {
	s := &accessScope{Tags: []tagRule{{"env", "staging"}}, Servers: []string{"ams-1"}, Names: []string{"reports", "tmp-*"}}
	for _, c := range []struct {
		name   string
		tags   map[string]string
		server string
		want   bool
	}{
		{"web", map[string]string{"env": "staging"}, "", true},
		{"web", map[string]string{"env": "prod"}, "", false},
		{"web", map[string]string{"env": ""}, "", false},
		{"web", nil, "ams-1", true},
		{"web", nil, "", false},
		{"reports", nil, "", true},
		{"reports-2", nil, "", false},
		{"tmp-a", nil, "", true},
		{"tmp", nil, "", false},
	} {
		if got := s.allows(c.name, c.tags, c.server); got != c.want {
			t.Errorf("%s %v %q: %v", c.name, c.tags, c.server, got)
		}
	}
	if !(*accessScope)(nil).allows("anything", nil, "") {
		t.Fatal("no scope reaches everything")
	}
	local := &accessScope{Servers: []string{localServer}}
	if !local.allows("web", nil, "") || local.allows("web", nil, "ams-1") {
		t.Fatal("the console's own server")
	}
	if d := s.describe(func(id string) string { return "Amsterdam" }); d != "env=staging, server Amsterdam, reports, names starting with tmp-" {
		t.Fatalf("describe: %q", d)
	}
}

func TestScopesAreChecked(t *testing.T) {
	ws := newWorkspace(t)
	for _, bad := range []string{
		`{"servers":["nowhere"]}`,
		`{"names":["*"]}`,
		`{"names":["Orders"]}`,
		`{"names":["a*b*"]}`,
		`{"tags":[{"key":"","value":"x"}]}`,
	} {
		if _, err := ws.m.cleanScope(mustScope(t, bad)); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	s, err := ws.m.cleanScope(mustScope(t, `{"tags":[{"key":" env ","value":"staging"},{"key":"env","value":"staging"}],"servers":["","local"],"names":["web-*","web-*"]}`))
	if err != nil || len(s.Tags) != 1 || s.Tags[0].Key != "env" || !slices.Equal(s.Servers, []string{"local"}) || len(s.Names) != 1 {
		t.Fatalf("cleaned: %+v %v", s, err)
	}
	if s, err := ws.m.cleanScope(mustScope(t, `{}`)); s != nil || err != nil {
		t.Fatal("no rules is all databases")
	}
}

func mustScope(t *testing.T, body string) *accessScope {
	t.Helper()
	var s accessScope
	if err := json.Unmarshal([]byte(body), &s); err != nil {
		t.Fatal(err)
	}
	return &s
}

// Records, backups and events written straight to the control volume.
func (ws *workspace) seedDatabase(t *testing.T, name string, port int, tags map[string]string) {
	t.Helper()
	r := record{instanceSpec: instanceSpec{Name: name, Engine: "postgres", Version: "18", Port: port, Tags: tags}, Project: "openrds-" + name, Password: "x", Created: ws.clock}
	if err := ws.m.save(r); err != nil {
		t.Fatal(err)
	}
}

func (ws *workspace) seedBackup(t *testing.T, name string, tags map[string]string, server string) string {
	t.Helper()
	b := backup{ID: randomHex(16), Name: name, Engine: "postgres", Version: "18", Created: ws.clock.Add(-time.Hour), Bytes: 100, Kind: "manual", Tags: tags, Server: server}
	dir := filepath.Join(ws.m.backupDir(), b.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(dir, "meta.json"), b)
	ws.m.backupsChanged()
	return b.ID
}

func names(t *testing.T, c *client, path string) []string {
	t.Helper()
	code, body := c.do("GET", path, "")
	var list []struct{ Name string }
	if code != 200 || json.Unmarshal([]byte(body), &list) != nil {
		t.Fatalf("%s: %d %s", path, code, body)
	}
	out := []string{}
	for _, x := range list {
		out = append(out, x.Name)
	}
	slices.Sort(out)
	return out
}

func TestScopedPeopleReachOnlyTheirDatabases(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "root", "admin")
	bob := ws.person(t, "bob", "operator")
	root := ws.signIn(t, "root")
	ws.seedDatabase(t, "web", 15432, map[string]string{"env": "staging"})
	ws.seedDatabase(t, "orders", 15433, map[string]string{"env": "prod"})
	ws.seedDatabase(t, "staging-cache", 15434, nil)
	webBackup := ws.seedBackup(t, "web", nil, "")
	ordersBackup := ws.seedBackup(t, "orders", map[string]string{"env": "staging"}, localServer) // the database's tags now count
	goneStaging := ws.seedBackup(t, "old", map[string]string{"env": "staging"}, localServer)     // its database is gone
	goneLegacy := ws.seedBackup(t, "legacy", nil, "")                                            // from before backups kept tags
	ctx := t.Context()
	ws.m.note(withIdentity(ctx, tokenIdentity), "web", "Reboot", "completed", "")
	ws.m.note(withIdentity(ctx, tokenIdentity), "orders", "Reboot", "completed", "")
	ws.m.noteUser(ctx, "bob", "Create API token", "")
	ws.m.noteUser(ctx, "root", "Change password", "")
	ws.m.logEvent(ctx, event{Name: "ams-1", Kind: "server", Action: "Server unreachable", Result: "failed"})

	scope := `{"tags":[{"key":"env","value":"staging"}],"names":["staging-*"]}`
	if code, body := root.do("PUT", "/api/users/"+bob.ID+"/scope", scope); code != 200 || !strings.Contains(body, `"scope":{"tags":[{"key":"env","value":"staging"}],"names":["staging-*"]}`) {
		t.Fatalf("set the scope: %d %s", code, body)
	}
	root.do("PUT", "/api/users/"+bob.ID+"/scope", scope) // the same again: nothing to log
	if p := auditPageOf(t, root, "q=access"); len(p.Items) != 1 {
		t.Fatalf("an unchanged scope is logged: %+v", p.Items)
	}
	b := ws.signIn(t, "bob")
	if got := names(t, b, "/api/instances"); !slices.Equal(got, []string{"staging-cache", "web"}) {
		t.Fatalf("bob’s databases: %v", got)
	}
	if got := names(t, root, "/api/instances"); len(got) != 3 {
		t.Fatalf("an administrator sees everything: %v", got)
	}
	for _, call := range [][2]string{{"GET", "/api/instances/orders/logs"}, {"POST", "/api/instances/orders/stop"}, {"GET", "/api/instances/orders/history"}, {"DELETE", "/api/instances/orders"}} {
		if code, body := b.do(call[0], call[1], ""); code != 404 || !strings.Contains(body, "Database instance not found") {
			t.Fatalf("%s %s: %d %s", call[0], call[1], code, body)
		}
	}
	if code, _ := b.do("GET", "/api/instances/web/history", ""); code != 200 {
		t.Fatal("bob reads his own database")
	}

	// Backups follow their database, or what they recorded once it is gone.
	code, body := b.do("GET", "/api/backups?limit=50", "")
	var page backupPage
	if code != 200 || json.Unmarshal([]byte(body), &page) != nil {
		t.Fatalf("backups: %d %s", code, body)
	}
	var ids []string
	for _, x := range page.Items {
		ids = append(ids, x.ID)
	}
	if !slices.Contains(ids, webBackup) || !slices.Contains(ids, goneStaging) || slices.Contains(ids, ordersBackup) || slices.Contains(ids, goneLegacy) ||
		page.Total != 2 || page.Kinds["manual"].Count != 2 || !slices.Equal(page.Names, []string{"old", "web"}) {
		t.Fatalf("bob’s backups: %+v", page)
	}
	if code, _ := b.do("GET", "/api/backups/"+ordersBackup, ""); code != 404 {
		t.Fatal("another database’s backup")
	}
	if code, _ := b.do("POST", "/api/backups/"+ordersBackup+"/restore", `{"name":"copy","port":15500,"tags":{"env":"staging"}}`); code != 404 {
		t.Fatal("restoring another database’s backup")
	}
	if code, _ := b.do("GET", "/api/backups/"+goneStaging, ""); code != 200 {
		t.Fatal("a backup of a deleted staging database")
	}

	// Events: his databases and his own account.
	code, body = b.do("GET", "/api/activity?limit=50", "")
	var events eventPage
	if code != 200 || json.Unmarshal([]byte(body), &events) != nil {
		t.Fatalf("activity: %d %s", code, body)
	}
	seen := fmt.Sprint(events.Names)
	if !strings.Contains(seen, "web") || !strings.Contains(seen, "bob") || strings.Contains(seen, "orders") || strings.Contains(seen, "root") || strings.Contains(seen, "ams-1") ||
		events.Count != events.Total {
		t.Fatalf("bob’s events: %+v", events)
	}

	// New databases and changes stay inside.
	if code, body := b.do("POST", "/api/instances", `{"name":"api","engine":"postgres","port":15440,"tags":{"env":"prod"}}`); code != 403 || !strings.Contains(body, "outside your access") {
		t.Fatalf("create outside: %d %s", code, body)
	}
	if code, body := b.do("POST", "/api/instances", `{"name":"api","engine":"postgres","port":15440,"tags":{"env":"staging"}}`); code != 201 {
		t.Fatalf("create inside: %d %s", code, body)
	}
	if code, body := b.do("POST", "/api/instances", `{"name":"staging-queue","engine":"postgres","port":15441}`); code != 201 {
		t.Fatalf("create by name: %d %s", code, body)
	}
	if code, body := b.do("POST", "/api/instances/web/modify", `{"tags":{"env":"prod"}}`); code != 403 {
		t.Fatalf("retag outside: %d %s", code, body)
	}
	if code, body := b.do("POST", "/api/instances/web/modify", `{"tags":{"env":"staging","team":"web"}}`); code != 200 {
		t.Fatalf("retag inside: %d %s", code, body)
	}
	if code, body := b.do("POST", "/api/instances/web/restore-to-time", `{"name":"web-copy","port":15450,"targetTime":"2026-01-01T00:00:00Z"}`); code == 403 {
		t.Fatalf("a copy keeps the source’s tags: %d %s", code, body)
	}

	// His tokens carry the same scope.
	made := makeToken(t, b, `{"name":"ci"}`)
	if got := names(t, &client{h: ws.h, bearer: made.Secret}, "/api/instances"); slices.Contains(got, "orders") || !slices.Contains(got, "web") {
		t.Fatalf("the token’s databases: %v", got)
	}
	// So does the account page.
	if me := b.me(t); me.Scope == nil || len(me.Scope.Tags) != 1 {
		t.Fatalf("the session names the scope: %+v", me)
	}

	// Lifting it, and administrators.
	if code, body := root.do("PUT", "/api/users/"+bob.ID+"/scope", `{}`); code != 200 || strings.Contains(body, `"scope"`) {
		t.Fatalf("lift: %d %s", code, body)
	}
	if got := names(t, b, "/api/instances"); !slices.Contains(got, "orders") {
		t.Fatalf("all databases again: %v", got)
	}
	root.do("PUT", "/api/users/"+bob.ID+"/scope", scope)
	if code, _ := root.do("PATCH", "/api/users/"+bob.ID, `{"role":"admin"}`); code != 200 {
		t.Fatal("promote")
	}
	if u, _ := ws.a.accounts.find(bob.ID); u.Scope != nil {
		t.Fatal("an administrator keeps a scope")
	}
	if code, body := root.do("PUT", "/api/users/"+bob.ID+"/scope", scope); code != 409 {
		t.Fatalf("scope an administrator: %d %s", code, body)
	}
	p := auditPageOf(t, root, "q=access")
	if e, ok := findAudit(p, "Change user’s access", "success"); !ok || !strings.Contains(e.Detail, "env=staging") || e.Target != "bob" {
		t.Fatalf("the audit entry: %+v %v", e, ok)
	}
}

func TestScopedListsElsewhere(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "root", "admin")
	carol := ws.person(t, "carol", "viewer")
	ws.seedDatabase(t, "web", 15432, map[string]string{"env": "staging"})
	ws.seedDatabase(t, "orders", 15433, nil)
	root := ws.signIn(t, "root")
	root.do("PUT", "/api/users/"+carol.ID+"/scope", `{"names":["web"]}`)
	c := ws.signIn(t, "carol")

	code, body := c.do("GET", "/api/servers", "")
	if code != 200 || strings.Contains(body, "orders") || !strings.Contains(body, `"databases":["web"]`) {
		t.Fatalf("servers: %d %s", code, body)
	}
	code, body = c.do("GET", "/api/patches", "")
	if code != 200 || strings.Contains(body, "orders") {
		t.Fatalf("patches: %d %s", code, body)
	}
	code, body = c.do("GET", "/api/alarms", "")
	if code != 200 {
		t.Fatalf("alarms: %d %s", code, body)
	}
}
