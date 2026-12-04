package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func auditPageOf(t *testing.T, c *client, query string) auditPage {
	t.Helper()
	code, body := c.do("GET", "/api/audit?"+query, "")
	var p auditPage
	if code != 200 || json.Unmarshal([]byte(body), &p) != nil {
		t.Fatalf("audit: %d %s", code, body)
	}
	return p
}

func findAudit(p auditPage, action, result string) (auditEntry, bool) {
	i := slices.IndexFunc(p.Items, func(e auditEntry) bool { return e.Action == action && e.Result == result })
	if i < 0 {
		return auditEntry{}, false
	}
	return p.Items[i], true
}

func TestAuditRecordsWhoDidWhatFromWhere(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "ada", "admin")
	ws.person(t, "vic", "viewer")
	// A wrong password and an unknown account, then a sign-in.
	guesser := &client{h: ws.h, agent: macChrome, remote: "203.0.113.9:4000"}
	guesser.do("POST", "/api/session", `{"username":"ADA","password":"not-her-password"}`)
	guesser.do("POST", "/api/session", `{"username":"mallory","password":"whatever-it-is"}`)
	admin := ws.signInFrom(t, "ada", macChrome, "203.0.113.7:51000")
	admin.do("POST", "/api/instances", `{"name":"orders","engine":"postgres","port":15432}`)
	admin.do("GET", "/api/instances/orders/connection", "")
	admin.do("GET", "/api/instances", "") // plain reads are not recorded
	admin.do("POST", "/api/instances/orders/users", `{"name":"report","access":"read-only","password":"Secret-Report-Pass-1"}`)
	viewer := ws.signIn(t, "vic")
	viewer.do("POST", "/api/instances/orders/stop", "")
	(&client{h: ws.h, bearer: "wrong-key", remote: "198.51.100.3:1"}).do("GET", "/api/instances", "")

	p := auditPageOf(t, admin, "limit=100")
	if e, ok := findAudit(p, "Sign in", "failure"); !ok || e.Target != "mallory" || e.Detail != "No such account" || e.Actor != "" {
		t.Errorf("unknown account: %+v", e)
	}
	wrong := slices.IndexFunc(p.Items, func(e auditEntry) bool { return e.Target == "ada" && e.Detail == "Wrong password" })
	if wrong < 0 || p.Items[wrong].IP != "203.0.113.9" || p.Items[wrong].Agent != macChrome {
		t.Errorf("wrong password, with its address and browser: %+v", p.Items)
	}
	if e, ok := findAudit(p, "Sign in", "success"); !ok || e.Actor != "vic" {
		t.Errorf("the latest sign-in: %+v", e)
	}
	if e, ok := findAudit(p, "Create database", "success"); !ok || e.Actor != "ada" || e.Target != "orders" || e.Via != "console" ||
		e.Role != "admin" || e.IP != "203.0.113.7" || e.Status != 201 || e.Request != "POST /api/instances" {
		t.Errorf("create: %+v", e)
	}
	if _, ok := findAudit(p, "Reveal credentials", "success"); !ok {
		t.Error("credential reveals are recorded")
	}
	if e, ok := findAudit(p, "Stop database", "denied"); !ok || e.Actor != "vic" || !strings.Contains(e.Detail, "Operator role") {
		t.Errorf("a refused change is recorded with why: %+v", e)
	}
	if e, ok := findAudit(p, "Use the API", "denied"); !ok || e.IP != "198.51.100.3" {
		t.Errorf("a rejected API key: %+v", e)
	}
	if slices.ContainsFunc(p.Items, func(e auditEntry) bool { return e.Request == "GET /api/instances" }) {
		t.Error("plain reads must not be recorded")
	}
	files, _ := filepath.Glob(filepath.Join(ws.m.dir, "audit", "*.jsonl"))
	for _, f := range files {
		data, _ := os.ReadFile(f)
		for _, secret := range []string{"not-her-password", "ada-password", "Secret-Report-Pass-1", "wrong-key"} {
			if bytes.Contains(data, []byte(secret)) {
				t.Fatalf("the audit log holds %q", secret)
			}
		}
	}
	// Filters.
	if q := auditPageOf(t, admin, "actor=vic&limit=50"); q.Total == 0 || slices.ContainsFunc(q.Items, func(e auditEntry) bool { return e.Actor != "vic" }) {
		t.Errorf("filter by person: %+v", q.Items)
	}
	if q := auditPageOf(t, admin, "result=denied&q=stop"); q.Total != 1 {
		t.Errorf("filter by outcome and text: %+v", q.Items)
	}
	if !slices.Contains(p.Actors, "ada") || !slices.Contains(p.Actors, "vic") {
		t.Errorf("actors: %v", p.Actors)
	}
	if code, _ := viewer.do("GET", "/api/audit", ""); code != 403 {
		t.Error("only administrators read the audit log")
	}
}

func TestAuditLogShowsTampering(t *testing.T) {
	m := testManager(t, newFakeDocker().run)
	for i := range 5 {
		m.audit.add(auditEntry{Action: fmt.Sprint("Step ", i), Result: "success", Actor: "ada"})
	}
	if c, err := m.audit.verify(); err != nil || !c.OK || c.Entries != 5 {
		t.Fatalf("an untouched log: %+v %v", c, err)
	}
	name := filepath.Join(m.dir, "audit", time.Now().UTC().Format("2006-01")+".jsonl")
	original, _ := os.ReadFile(name)
	lines := strings.SplitAfter(string(original), "\n")
	edit := func(changed string) auditCheck {
		t.Helper()
		os.WriteFile(name, []byte(changed), 0600)
		c, err := m.audit.verify()
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if c := edit(strings.Replace(string(original), `"actor":"ada","action":"Step 2"`, `"actor":"eve","action":"Step 2"`, 1)); c.OK || !strings.Contains(c.Problem, "changed") {
		t.Fatalf("an edited entry: %+v", c)
	}
	if c := edit(strings.Join(slices.Delete(slices.Clone(lines), 2, 3), "")); c.OK {
		t.Fatalf("a deleted entry: %+v", c)
	}
	if c := edit(strings.Join(lines[:4], "")); c.OK || !strings.Contains(c.Problem, "cut short") {
		t.Fatalf("a log cut short: %+v", c)
	}
	if c := edit(string(original)); !c.OK {
		t.Fatalf("the original log again: %+v", c)
	}
	// After a restart the console continues the chain.
	again := newAuditLog(filepath.Join(m.dir, "audit"), func() int { return 365 })
	again.add(auditEntry{Action: "Step 5", Result: "success"})
	if c, _ := again.verify(); !c.OK || c.Entries != 6 {
		t.Fatalf("the chain broke across a restart: %+v", c)
	}
	if p := again.query(auditQuery{page: page{limit: 10}}); p.Count != 6 || p.Items[0].Action != "Step 5" {
		t.Fatalf("entries after a restart: %+v", p)
	}
}

func TestAuditKeepsMonthsForTheRetentionPeriod(t *testing.T) {
	m := testManager(t, newFakeDocker().run)
	clock := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	m.audit.now = func() time.Time { return clock }
	for range 4 { // January to April
		m.audit.add(auditEntry{Action: "Sign in", Result: "success", Actor: "ada"})
		clock = clock.AddDate(0, 1, 0)
		m.audit.pruned = time.Time{}
	}
	files, _ := m.audit.files()
	if len(files) != 4 {
		t.Fatalf("one file a month: %v", files)
	}
	s := defaultSecurity()
	s.AuditRetentionDays = 60
	if _, err := m.saveSecurity(s); err != nil {
		t.Fatal(err)
	}
	m.audit.add(auditEntry{Action: "Sign in", Result: "success", Actor: "ada"}) // May 10
	files, _ = m.audit.files()
	if !slices.Equal(files, []string{"2026-03.jsonl", "2026-04.jsonl", "2026-05.jsonl"}) {
		t.Fatalf("months older than 60 days stay: %v", files)
	}
	if p := m.audit.query(auditQuery{page: page{limit: 10}}); p.Count != 3 {
		t.Fatalf("pruned entries stay in memory: %d", p.Count)
	}
	if c, _ := m.audit.verify(); !c.OK || c.Entries != 3 {
		t.Fatalf("a pruned log still verifies from its first entry: %+v", c)
	}
}

func TestAuditExport(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "ada", "admin")
	admin := ws.signIn(t, "ada")
	ws.m.audit.add(auditEntry{Action: "=HYPERLINK(\"http://evil\")", Target: "+orders", Result: "success", Actor: "ada"})
	code, body, header := admin.send("GET", "/api/audit/export?format=csv", "")
	if code != 200 || !strings.HasPrefix(header.Get("Content-Type"), "text/csv") || !strings.Contains(header.Get("Content-Disposition"), ".csv") {
		t.Fatalf("csv export: %d %v", code, header)
	}
	rows, err := csv.NewReader(strings.NewReader(body)).ReadAll()
	if err != nil || len(rows) < 3 || rows[0][0] != "Time (UTC)" {
		t.Fatalf("csv: %v %q", err, body)
	}
	if !slices.ContainsFunc(rows, func(r []string) bool { return r[6] == `'=HYPERLINK("http://evil")` && r[7] == "'+orders" }) {
		t.Fatalf("cells that look like formulas must stay text: %q", body)
	}
	code, body, _ = admin.send("GET", "/api/audit/export?format=json&q=hyperlink", "")
	if code != 200 || strings.Count(body, "\n") != 1 || !strings.Contains(body, `"prev":"`) {
		t.Fatalf("json export: %d %q", code, body)
	}
	if code, _ := admin.do("GET", "/api/audit/export?format=xml", ""); code != 400 {
		t.Fatal("unknown format")
	}
	if code, body := admin.do("GET", "/api/audit/verify", ""); code != 200 || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("verify: %d %s", code, body)
	}
	p := auditPageOf(t, admin, "q=export")
	if e, ok := findAudit(p, "Export audit log", "success"); !ok || e.Detail != "Format: json" {
		t.Fatalf("exports are recorded: %+v", p.Items)
	}
}

func TestSecurityEventsAreAlerted(t *testing.T) {
	rc, srv := newReceiver(t)
	ws := newWorkspace(t)
	ctx := t.Context()
	if _, err := ws.m.addChannel(ctx, notifyChannel{Kind: "webhook", Name: "security", URL: srv.URL + "/s", Categories: []string{categorySecurity}}); err != nil {
		t.Fatal(err)
	}
	ws.person(t, "ada", "admin")
	bob := ws.person(t, "bob", "viewer")
	before := rc.count()
	guesser := &client{h: ws.h, remote: "203.0.113.9:4000"}
	for range lockoutAfter + 2 {
		guesser.do("POST", "/api/session", `{"username":"ada","password":"not-her-password"}`)
	}
	ws.m.alerts.pending.Wait()
	if rc.count() != before+1 || rc.last()["title"] != "Sign-ins locked for ada" || rc.last()["category"] != "security" ||
		!strings.Contains(fmt.Sprint(rc.last()["detail"]), "203.0.113.9") {
		t.Fatalf("one alert for a lockout: %d %v", rc.count()-before, rc.last())
	}
	ws.clock = ws.clock.Add(time.Hour)
	admin := ws.signIn(t, "ada")
	admin.do("PATCH", "/api/users/"+bob.ID, `{"role":"admin"}`)
	admin.do("PUT", "/api/security", `{"passwordMinLength":14,"blockGuessablePasswords":true,"sessionHours":8,"auditRetentionDays":365}`)
	ws.m.alerts.pending.Wait()
	var titles []string
	for _, b := range rc.bodies[before+1:] {
		titles = append(titles, fmt.Sprint(b["title"]))
	}
	if !slices.Equal(titles, []string{"bob is now an administrator", "Security settings changed"}) {
		t.Fatalf("alerts: %v", titles)
	}
	if !strings.Contains(fmt.Sprint(rc.last()["detail"]), "Password length: 10 → 14 · Session length: 12 → 8 hours") {
		t.Fatalf("the change is described: %v", rc.last())
	}
}

func TestAuditMemoryKeepsTheNewestEntries(t *testing.T) {
	m := testManager(t, newFakeDocker().run)
	m.audit.memory = 5
	people := []string{"ada", "bob", "cy", "dee"}
	for i := range 12 {
		m.audit.add(auditEntry{Actor: people[i%4], Action: fmt.Sprintf("Step %d", i), Result: "success", Target: "Orders-DB"})
	}
	p := m.audit.query(auditQuery{page: page{limit: 3}})
	if p.Count != 5 || p.Total != 5 || len(p.Items) != 3 || p.Items[0].Action != "Step 11" || p.Items[2].Action != "Step 9" {
		t.Fatalf("the newest five, newest first: %+v", p)
	}
	if next := m.audit.query(auditQuery{page: page{limit: 3, offset: 3}}); len(next.Items) != 2 || next.Items[1].Action != "Step 7" {
		t.Fatalf("the second page: %+v", next.Items)
	}
	// Steps 7–11 were by dee, ada, bob, cy and dee: everyone is still there.
	if strings.Join(p.Actors, ",") != "ada,bob,cy,dee" {
		t.Fatalf("people: %v", p.Actors)
	}
	m.audit.add(auditEntry{Actor: "eve", Action: "Step 12", Result: "failure"})
	m.audit.add(auditEntry{Actor: "eve", Action: "Step 13", Result: "failure"})
	if p := m.audit.query(auditQuery{page: page{limit: 50}}); strings.Join(p.Actors, ",") != "bob,cy,dee,eve" {
		t.Fatalf("ada's last entry left memory: %v", p.Actors)
	}
	// Words match in any field and any case, in any order.
	for query, want := range map[string]int{"orders-db step": 3, "STEP 1": 4, "eve": 2, "Orders dee": 1, "nobody": 0, "çà": 0} {
		if got := m.audit.query(auditQuery{page: page{limit: 50}, words: strings.Fields(strings.ToLower(query))}).Total; got != want {
			t.Errorf("%q: %d matches, want %d", query, got, want)
		}
	}
	if got := m.audit.query(auditQuery{page: page{limit: 50}, result: "failure", actor: "eve"}).Total; got != 2 {
		t.Errorf("by outcome and person: %d", got)
	}
	// After a restart, memory holds the newest five again.
	again := newAuditLog(filepath.Join(m.dir, "audit"), func() int { return 365 })
	again.memory = 5
	if p := again.query(auditQuery{page: page{limit: 50}}); p.Count != 5 || p.Items[0].Action != "Step 13" || p.Items[4].Action != "Step 9" {
		t.Fatalf("after a restart: %+v", p.Items)
	}
}

func BenchmarkAuditQuery(b *testing.B) {
	l := newAuditLog(b.TempDir(), func() int { return 365 })
	for i := range auditMemory {
		l.recent.push(auditEntry{At: time.Now(), Actor: fmt.Sprintf("person%d", i%40), Action: "Modify database", Target: fmt.Sprintf("orders-%d", i),
			Result: "success", IP: "203.0.113.7", Via: "console", Request: "POST /api/instances/orders/modify", Detail: "Memory: 1 GiB → 2 GiB"}, l.memory)
	}
	l.loaded = true
	l.recount()
	for _, c := range []struct {
		name string
		q    auditQuery
	}{
		{"first page", auditQuery{page: page{limit: 50}}},
		{"search", auditQuery{page: page{limit: 50}, words: []string{"orders-1999"}}},
		{"person", auditQuery{page: page{limit: 50}, actor: "person7"}},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				l.query(c.q)
			}
		})
	}
	b.Run("add", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			l.mu.Lock()
			if old, full := l.recent.push(auditEntry{Actor: "ada", Action: "Sign in"}, l.memory); full {
				l.countActor(old.Actor, -1)
			}
			l.countActor("ada", 1)
			l.mu.Unlock()
		}
	})
}
