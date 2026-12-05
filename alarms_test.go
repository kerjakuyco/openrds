package main

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// Readings every 30 seconds from one time to another, as the sampler adds them.
func feed(m *manager, project string, from, to time.Time, p point) {
	for at := from; !at.After(to); at = at.Add(30 * time.Second) {
		p.At = at.Unix()
		m.history.points[project] = append(m.history.points[project], p)
	}
}

func TestRecommendedAlarmsApplyUntilChanged(t *testing.T) {
	m := testManager(t, newFakeDocker().run)
	cfg, err := m.loadAlarms()
	if err != nil || len(cfg.Rules) != len(recommendedAlarms()) {
		t.Fatalf("a new console watches with the recommended alarms: %+v %v", cfg, err)
	}
	if _, err := os.Stat(m.alarmsPath()); !os.IsNotExist(err) {
		t.Fatal("the recommended alarms are not written until something changes")
	}
	for _, a := range cfg.Rules {
		if _, err := checkAlarm(a); err != nil {
			t.Errorf("recommended alarm %s does not validate: %v", a.ID, err)
		}
	}
	titles := map[string]string{}
	for _, a := range cfg.Rules {
		titles[a.ID] = a.title()
	}
	want := map[string]string{"cpu": "CPU above 90%", "connections": "Connections above 80% of the maximum", "replica-lag": "Replica lag above 60 s",
		"disk": "Data volume above 85% full", "long-query": "Statement running over 30 min"}
	for id, title := range want {
		if titles[id] != title {
			t.Errorf("%s: %q, want %q", id, titles[id], title)
		}
	}
}

func TestAlarmRulesAreChecked(t *testing.T) {
	refused := []alarmRule{
		{Metric: "iops", Threshold: 50, Minutes: 5},
		{Metric: "cpu", Threshold: 0, Minutes: 5},
		{Metric: "cpu", Threshold: 101, Minutes: 5},
		{Metric: "replicaLag", Threshold: 90000, Minutes: 5},
		{Metric: "cpu", Threshold: 90, Minutes: 0},
		{Metric: "cpu", Threshold: 90, Minutes: 1441},
		{Metric: "cpu", Threshold: 90, Minutes: 5, Severity: "fatal"},
		{Metric: "cpu", Threshold: 90, Minutes: 5, Databases: []string{"Not A Name"}},
		{Metric: "cpu", Threshold: 90, Minutes: 5, Tags: map[string]string{" env": "prod"}},
	}
	for _, in := range refused {
		if _, err := checkAlarm(in); err == nil {
			t.Errorf("accepted %+v", in)
		}
	}
	a, err := checkAlarm(alarmRule{Metric: "replicaLag", Threshold: 300, Minutes: 15, Databases: []string{" reports", "orders", "reports"}, Tags: map[string]string{}})
	if err != nil || a.Severity != "warning" || strings.Join(a.Databases, ",") != "orders,reports" || a.Tags != nil {
		t.Fatalf("canonical form: %+v %v", a, err)
	}
	if got := a.describe(); got != "Replica lag above 5 min for 15 minutes on orders, reports (off)" {
		t.Fatalf("description: %q", got)
	}
}

func TestAlarmsWatchTheDatabasesTheyNameOrTag(t *testing.T) {
	prod := record{instanceSpec: instanceSpec{Name: "orders", Engine: "postgres", DiskGiB: 20, Tags: map[string]string{"env": "prod", "team": "shop"}}}
	cache := record{instanceSpec: instanceSpec{Name: "cache", Engine: "valkey"}}
	replica := record{instanceSpec: instanceSpec{Name: "orders-read", Engine: "postgres"}, ReplicaOf: "orders"}
	cases := []struct {
		rule alarmRule
		want []bool // orders, cache, orders-read
	}{
		{alarmRule{Metric: "cpu"}, []bool{true, true, true}},
		{alarmRule{Metric: "cpu", Tags: map[string]string{"env": "prod"}}, []bool{true, false, false}},
		{alarmRule{Metric: "cpu", Tags: map[string]string{"env": "prod", "team": "data"}}, []bool{false, false, false}},
		{alarmRule{Metric: "cpu", Databases: []string{"cache", "orders-read"}}, []bool{false, true, true}},
		{alarmRule{Metric: "replicaLag"}, []bool{false, false, true}},
		{alarmRule{Metric: "disk"}, []bool{true, false, false}},
		{alarmRule{Metric: "longQuery"}, []bool{true, false, true}},
	}
	for _, c := range cases {
		for i, r := range []record{prod, cache, replica} {
			if got := c.rule.appliesTo(r); got != c.want[i] {
				t.Errorf("%+v on %s: %v", c.rule, r.Name, got)
			}
		}
	}
}

func TestAverageNeedsReadingsThatCoverTheSpan(t *testing.T) {
	var h history
	h.init(t.TempDir()+"/metrics.json", 30*time.Second)
	now := time.Now().Truncate(time.Second)
	cpu := func(p point) (float64, bool) { return p.CPU, true }
	add := func(from, to time.Time, v float64) {
		for at := from; !at.After(to); at = at.Add(30 * time.Second) {
			h.points["p"] = append(h.points["p"], point{At: at.Unix(), CPU: v})
		}
	}
	add(now.Add(-4*time.Minute), now, 50)
	if _, ok := h.average("p", 10*time.Minute, now, cpu); ok {
		t.Fatal("4 minutes of readings do not cover 10")
	}
	if v, ok := h.average("p", 2*time.Minute, now, cpu); !ok || v != 50 {
		t.Fatalf("2 minutes: %v %v", v, ok)
	}
	if _, ok := h.average("p", 2*time.Minute, now.Add(3*time.Minute), cpu); ok {
		t.Fatal("readings that stopped do not describe the database now")
	}
	h.points["p"] = nil
	add(now.Add(-10*time.Minute), now.Add(-8*time.Minute), 10)
	add(now.Add(-time.Minute), now, 90)
	if _, ok := h.average("p", 10*time.Minute, now, cpu); ok {
		t.Fatal("a span with most readings missing is not averaged")
	}
	if _, ok := h.average("p", time.Minute, now, func(point) (float64, bool) { return 0, false }); ok {
		t.Fatal("readings without the metric give no average")
	}
}

func TestAlarmsFireOnceAndResolve(t *testing.T) {
	rc, srv := newReceiver(t)
	m := testManager(t, newFakeDocker().run)
	ctx := t.Context()
	if err := m.provision(ctx, instanceSpec{Name: "orders", Engine: "postgres", Port: 15432, CPUs: 2, MemoryMiB: 1024}, nil); err != nil {
		t.Fatal(err)
	}
	r, _ := m.record("orders")
	if _, err := m.addChannel(ctx, notifyChannel{Kind: "webhook", Name: "pager", URL: srv.URL + "/hook", Categories: []string{categoryAlarms}}); err != nil {
		t.Fatal(err)
	}
	sent := rc.count()
	alerts := func() []map[string]any {
		m.alerts.pending.Wait()
		rc.mu.Lock()
		defer rc.mu.Unlock()
		return slices.Clone(rc.bodies[sent:])
	}
	// 190% of one core is 95% of its 2 CPUs.
	hot := point{CPU: 190, Memory: 200 << 20, Limit: 1 << 30, Cores: 8}
	now := time.Now().UTC().Truncate(time.Second)
	feed(m, r.Project, now.Add(-11*time.Minute), now, hot)
	m.evaluateAlarms(ctx, now)
	if len(m.alarms.firing("")) != 0 {
		t.Fatal("an alarm fires only after two evaluations agree")
	}
	now = now.Add(30 * time.Second)
	feed(m, r.Project, now, now, hot)
	m.evaluateAlarms(ctx, now)
	firing := m.alarms.firing(r.Project)
	if len(firing) != 1 || firing[0].Rule != "cpu" || firing[0].Title != "CPU above 90%" || firing[0].Value < 94.9 || firing[0].Value > 95.1 || !firing[0].Since.Equal(now) {
		t.Fatalf("firing: %+v", firing)
	}
	got := alerts()
	if len(got) != 1 || got[0]["category"] != "alarms" || got[0]["title"] != "orders: CPU above 90%" || got[0]["severity"] != "warning" ||
		!strings.Contains(got[0]["detail"].(string), "95% of its limit of 2 CPUs over the last 10 minutes") {
		t.Fatalf("alerts: %v", got)
	}
	items, _ := m.readActivity()
	if items[0].Name != "orders" || items[0].Action != "Alarm: CPU above 90%" || items[0].Result != "failed" {
		t.Fatalf("event: %+v", items[0])
	}
	list, err := m.instances(ctx)
	if err != nil || len(list) != 1 || len(list[0].Alarms) != 1 || list[0].Alarms[0].Rule != "cpu" {
		t.Fatalf("the database shows its firing alarm: %+v %v", list, err)
	}
	// Still hot: nothing more is sent.
	for range 3 {
		now = now.Add(30 * time.Second)
		feed(m, r.Project, now, now, hot)
		m.evaluateAlarms(ctx, now)
	}
	if len(alerts()) != 1 {
		t.Fatal("a firing alarm is sent once")
	}
	// A console restart keeps it firing without sending it again.
	again, err := openManager(m.dir, "engines", m.docker)
	if err != nil {
		t.Fatal(err)
	}
	again.loadAlarmState()
	if f := again.alarms.firing(""); len(f) != 1 || f[0].Database != "orders" {
		t.Fatalf("after a restart: %+v", f)
	}
	// Cooler readings bring the average back below 90%.
	cool := hot
	cool.CPU = 20
	resolved := false
	for range 10 {
		now = now.Add(30 * time.Second)
		feed(m, r.Project, now, now, cool)
		m.evaluateAlarms(ctx, now)
		if resolved = len(m.alarms.firing("")) == 0; resolved {
			break
		}
	}
	got = alerts()
	if !resolved || len(got) != 2 || got[1]["severity"] != "resolved" || got[1]["title"] != "orders: CPU back below 90%" {
		t.Fatalf("resolving: %v %v", resolved, got)
	}
	items, _ = m.readActivity()
	if items[0].Action != "Alarm resolved: CPU back below 90%" || items[0].Result != "completed" {
		t.Fatalf("resolved event: %+v", items[0])
	}
}

func TestAlarmsKeepStillDuringOperationsAndDropWhenStopped(t *testing.T) {
	m := testManager(t, newFakeDocker().run)
	ctx := t.Context()
	if err := m.provision(ctx, instanceSpec{Name: "orders", Engine: "postgres", Port: 15432, MemoryMiB: 1024}, nil); err != nil {
		t.Fatal(err)
	}
	r, _ := m.record("orders")
	if err := m.changeAlarms(func(c *alarmConfig) error {
		c.Rules = []alarmRule{{ID: "mem", Metric: "memory", Threshold: 50, Minutes: 1, Severity: "critical", Enabled: true, Databases: []string{"orders"}},
			{ID: "other", Metric: "memory", Threshold: 50, Minutes: 1, Enabled: true, Tags: map[string]string{"env": "prod"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	full := point{Memory: 900 << 20, Limit: 1 << 30, Cores: 4}
	now := time.Now().UTC().Truncate(time.Second)
	feed(m, r.Project, now.Add(-2*time.Minute), now, full)
	m.evaluateAlarms(ctx, now)
	now = now.Add(30 * time.Second)
	feed(m, r.Project, now, now, full)
	m.evaluateAlarms(ctx, now)
	firing := m.alarms.firing("")
	if len(firing) != 1 || firing[0].Rule != "mem" || firing[0].Severity != "critical" {
		t.Fatalf("only the rule naming the database fires: %+v", firing)
	}
	// A reboot leaves a gap in the readings: the alarm stays as it is.
	m.mu.Lock()
	m.busy["orders"] = true
	m.mu.Unlock()
	m.evaluateAlarms(ctx, now.Add(5*time.Minute))
	m.mu.Lock()
	delete(m.busy, "orders")
	m.mu.Unlock()
	m.evaluateAlarms(ctx, now.Add(5*time.Minute))
	if len(m.alarms.firing("")) != 1 {
		t.Fatal("a short gap keeps the alarm")
	}
	// Stopped: no readings for long, so it is dropped without a message.
	before, _ := m.readActivity()
	m.evaluateAlarms(ctx, now.Add(15*time.Minute))
	after, _ := m.readActivity()
	if len(m.alarms.firing("")) != 0 || len(after) != len(before) {
		t.Fatal("a database without readings drops its alarms quietly")
	}
	var saved []alarmMark
	if err := readJSON(m.alarmStatePath(), &saved); err != nil || len(saved) != 0 {
		t.Fatalf("the saved state forgets dropped alarms: %+v %v", saved, err)
	}
}

func TestAlarmsAPI(t *testing.T) {
	ws := newWorkspace(t)
	ws.person(t, "ada", "admin")
	ws.person(t, "vic", "viewer")
	admin, viewer := ws.signIn(t, "ada"), ws.signIn(t, "vic")
	read := func(c *client) alarmsView {
		t.Helper()
		code, body := c.do("GET", "/api/alarms", "")
		var v alarmsView
		if err := json.Unmarshal([]byte(body), &v); code != 200 || err != nil {
			t.Fatalf("alarms: %d %s", code, body)
		}
		return v
	}
	if v := read(viewer); len(v.Rules) != 7 || v.MissingRecommended != 0 || v.Notified || v.Rules[0].Title != "CPU above 90%" {
		t.Fatalf("viewers see the alarms: %+v", v)
	}
	if code, _ := viewer.do("POST", "/api/alarms", `{"metric":"cpu","threshold":80,"minutes":5}`); code != 403 {
		t.Fatal("viewers may not add alarms")
	}
	if code, _ := admin.do("POST", "/api/alarms", `{"metric":"cpu","threshold":180,"minutes":5}`); code != 400 {
		t.Fatal("a threshold over 100% was accepted")
	}
	code, body := admin.do("POST", "/api/alarms", `{"metric":"longQuery","threshold":600,"minutes":2,"severity":"critical","tags":{"env":"prod"}}`)
	var added alarmView
	if err := json.Unmarshal([]byte(body), &added); code != 201 || err != nil || added.ID == "" || !added.Enabled || added.Title != "Statement running over 10 min" {
		t.Fatalf("add: %d %s", code, body)
	}
	code, body = admin.do("PATCH", "/api/alarms/"+added.ID, `{"enabled":false}`)
	var changed alarmView
	if err := json.Unmarshal([]byte(body), &changed); code != 200 || err != nil || changed.Enabled || changed.Threshold != 600 || changed.Tags["env"] != "prod" || changed.ID != added.ID {
		t.Fatalf("a change keeps the fields it leaves out: %d %s", code, body)
	}
	if code, body := admin.do("PATCH", "/api/alarms/"+added.ID, `{"tags":{"team":"data"}}`); code != 200 || !strings.Contains(body, `"tags":{"team":"data"}`) {
		t.Fatalf("new tags replace the old ones: %d %s", code, body)
	}
	if code, body := admin.do("PATCH", "/api/alarms/"+added.ID, `{"tags":{}}`); code != 200 || strings.Contains(body, `"tags"`) {
		t.Fatalf("empty tags watch every database: %d %s", code, body)
	}
	if code, _ := admin.do("PATCH", "/api/alarms/"+added.ID, `{"minutes":0}`); code != 400 {
		t.Fatal("a change is checked")
	}
	if code, _ := admin.do("PATCH", "/api/alarms/nope", `{"enabled":false}`); code != 404 {
		t.Fatal("unknown alarm")
	}
	if code, _ := admin.do("DELETE", "/api/alarms/cpu", ""); code != 204 {
		t.Fatal("delete")
	}
	if v := read(admin); len(v.Rules) != 7 || v.MissingRecommended != 1 {
		t.Fatalf("after deleting a recommended alarm: %+v", v)
	}
	code, body = admin.do("POST", "/api/alarms/recommended", "")
	if !strings.Contains(body, `"missingRecommended":0`) || code != 200 {
		t.Fatalf("restore: %d %s", code, body)
	}
	if v := read(admin); len(v.Rules) != 8 || v.Rules[7].ID != "cpu" {
		t.Fatalf("restored: %+v", v.Rules)
	}
	items, _ := ws.m.readActivity()
	if items[0].Action != "Restore recommended alarms" || items[0].Kind != "alarms" || items[0].Detail != "CPU above 90%" {
		t.Fatalf("event: %+v", items[0])
	}
	if p := ws.m.audit.query(auditQuery{page: page{limit: 10}}); len(p.Items) == 0 || p.Items[0].Action != "Restore recommended alarms" || p.Items[0].Detail != "1 alarm added back" {
		t.Fatalf("audit: %+v", p.Items)
	}
}

func TestChannelsFromBeforeAlarmsAndMaintenanceReceiveThem(t *testing.T) {
	m := testManager(t, newFakeDocker().run)
	old := `{"channels":[{"id":"a","kind":"webhook","name":"ops","url":"https://hooks.example.com/x","categories":["health","disk"]},
		{"id":"b","kind":"webhook","name":"sec","url":"https://hooks.example.com/y","categories":["security"]}]}`
	if err := os.WriteFile(m.notifyPath(), []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := m.migrateNotify(); err != nil {
			t.Fatal(err)
		}
	}
	cfg, _ := m.loadNotify()
	if strings.Join(cfg.Channels[0].Categories, ",") != "health,alarms,disk,maintenance" || strings.Join(cfg.Channels[1].Categories, ",") != "security" || cfg.Version != notifyVersion {
		t.Fatalf("after the update: %+v", cfg)
	}
	// Settings from the version with alarms get maintenance messages only.
	since := `{"version":1,"channels":[{"id":"a","kind":"webhook","name":"ops","url":"https://hooks.example.com/x","categories":["health","failures"]}]}`
	if err := os.WriteFile(m.notifyPath(), []byte(since), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.migrateNotify(); err != nil {
		t.Fatal(err)
	}
	if cfg, _ := m.loadNotify(); strings.Join(cfg.Channels[0].Categories, ",") != "health,failures,maintenance" {
		t.Fatalf("from version 1: %+v", cfg.Channels[0])
	}
	// Channels saved since then keep their choice.
	if err := m.changeNotify(func(c *notifyConfig) error {
		c.Channels[0].Categories = []string{"health"}
		c.Version = 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.migrateNotify(); err != nil {
		t.Fatal(err)
	}
	if cfg, _ := m.loadNotify(); strings.Join(cfg.Channels[0].Categories, ",") != "health" {
		t.Fatalf("a channel saved without alarms got them: %+v", cfg.Channels[0])
	}
	fresh := testManager(t, newFakeDocker().run)
	if err := fresh.migrateNotify(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(fresh.notifyPath()); !os.IsNotExist(err) {
		t.Fatal("without settings there is nothing to update")
	}
}

func TestDataVolumeReadings(t *testing.T) {
	cases := map[string]diskUse{
		// BusyBox, in the Alpine images
		"Filesystem           1024-blocks    Used Available Capacity Mounted on\n/dev/loop3             10218772    249108   9429096   3% /var/lib/postgresql\n": {used: 249108 << 10, size: (249108 + 9429096) << 10},
		// GNU coreutils, in the MySQL image
		"Filesystem     1024-blocks   Used Available Capacity Mounted on\n/dev/openrds/abc 20511312 512000 18934352       3% /var/lib/mysql\n": {used: 512000 << 10, size: (512000 + 18934352) << 10},
	}
	for out, want := range cases {
		if got, ok := parseDF(out); !ok || got != want {
			t.Errorf("%q: %+v %v", out, got, ok)
		}
	}
	for _, bad := range []string{"", "df: /nope: No such file or directory\n", "Filesystem 1024-blocks Used Available Capacity Mounted on\nx 0 0 0 0% /data\n"} {
		if _, ok := parseDF(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
	var h history
	h.init(t.TempDir()+"/metrics.json", 30*time.Second)
	t0 := time.Now().Add(-time.Hour).Truncate(time.Second)
	h.add("p", "aaaaaaaaaaaa", reading(t0, 1e9, 100e9, 0, 0, 110<<20), nil)
	if !h.diskDue("p", t0) {
		t.Fatal("a database without a reading is due")
	}
	h.noteDisk("p", diskUse{at: t0, used: 85 << 30, size: 100 << 30})
	if h.diskDue("p", t0.Add(time.Minute)) || !h.diskDue("p", t0.Add(diskReadEvery)) {
		t.Fatal("readings come every few minutes")
	}
	h.add("p", "aaaaaaaaaaaa", reading(t0.Add(30*time.Second), 2e9, 220e9, 0, 0, 110<<20), nil)
	p := h.points["p"][0]
	if p.DiskUsed != 85<<30 || p.DiskSize != 100<<30 || p.Cores != 4 {
		t.Fatalf("the reading carries over: %+v", p)
	}
	h.add("p", "aaaaaaaaaaaa", reading(t0.Add(time.Hour), 3e9, 340e9, 0, 0, 110<<20), nil)
	if p := h.points["p"][1]; p.DiskSize != 0 {
		t.Fatal("an old reading does not carry over")
	}
}

func TestAlarmWording(t *testing.T) {
	for s, want := range map[float64]string{45: "45 s", 60: "60 s", 600: "10 min", 1800: "30 min", 5400: "1.5 h", 7200: "2 h"} {
		if got := secondsLabel(s); got != want {
			t.Errorf("%v s: %q, want %q", s, got, want)
		}
	}
	r := record{instanceSpec: instanceSpec{Name: "orders", Engine: "valkey"}}
	latest := &point{DB: &dbPoint{MaxConns: 10000}}
	a := alarmRule{Metric: "connections", Threshold: 80, Minutes: 60}
	if got := a.detail(r, 85.4, latest); !strings.Contains(got, "85% of the maximum (10000) over the last 1 hour") || !strings.Contains(got, "maxclients") {
		t.Fatalf("connections: %q", got)
	}
	a = alarmRule{Metric: "cpu", Threshold: 75.5, Minutes: 1}
	if a.title() != "CPU above 75.5%" || !strings.Contains(a.detail(r, 80, &point{Cores: 8}), "of the server’s 8 CPUs over the last minute") {
		t.Fatalf("cpu without a limit: %q", a.detail(r, 80, &point{Cores: 8}))
	}
}
