package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMaintenanceWindows(t *testing.T) {
	for _, w := range []string{"sun:04:00-sun:04:30", "sat:23:45-sun:00:15", "sun:23:30-mon:00:30", "wed:00:00-thu:00:00"} {
		if _, _, ok := parseMaintenance(w); !ok {
			t.Errorf("refused %s", w)
		}
	}
	for _, w := range []string{"", "sun:04:00-sun:04:10", "sun:04:00", "Sun:04:00-Sun:05:00", "sun:24:00-mon:00:30", "mon:00:00-wed:00:00", "sun:04:00-sun:04:00", "04:00-04:30"} {
		if _, _, ok := parseMaintenance(w); ok {
			t.Errorf("accepted %q", w)
		}
	}
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 12, day, hour, minute, 0, 0, time.UTC) } // 6 December 2026 is a Sunday
	cases := []struct {
		window       string
		now          time.Time
		opened, next time.Time
		open         bool
	}{
		{"sun:04:00-sun:04:30", at(6, 4, 10), at(6, 4, 0), at(6, 4, 0), true},
		{"sun:04:00-sun:04:30", at(6, 4, 30), at(6, 4, 0), at(13, 4, 0), false},
		{"sun:04:00-sun:04:30", at(5, 12, 0), at(29, 4, 0).AddDate(0, -1, 0), at(6, 4, 0), false},
		{"sun:23:30-mon:00:30", at(7, 0, 10), at(6, 23, 30), at(6, 23, 30), true},
		{"mon:00:00-mon:01:00", at(7, 0, 0), at(7, 0, 0), at(7, 0, 0), true},
		{"bad", at(6, 4, 10), at(6, 4, 0), at(6, 4, 0), true}, // the default
	}
	for _, c := range cases {
		opened, open := maintenanceWindow(c.window, c.now)
		if !opened.Equal(c.opened) || open != c.open || !nextMaintenance(c.window, c.now).Equal(c.next) {
			t.Errorf("%s at %s: opened %s open %v next %s", c.window, c.now, opened, open, nextMaintenance(c.window, c.now))
		}
	}
}

func digestOf(n int) string { return fmt.Sprintf("sha256:%064x", n) }

func TestBuildsComeFromTheImage(t *testing.T) {
	raw := `{"digests":["postgres@` + digestOf(1) + `"],"created":"2026-09-17T21:30:59.665677387Z","env":["PATH=/usr/bin","PG_VERSION=18.6"]}`
	b, err := parseBuild("postgres", "postgres:18-alpine", []byte(raw))
	if err != nil || b.Digest != digestOf(1) || b.Version != "18.6" || !b.Built.Equal(time.Date(2026, 9, 17, 21, 30, 59, 0, time.UTC)) {
		t.Fatalf("postgres: %+v %v", b, err)
	}
	raw = `{"digests":["docker.io/library/mysql@` + digestOf(2) + `"],"created":"2026-11-23T23:43:59Z","env":["MYSQL_VERSION=8.4.7-1.el9"]}`
	if b, err := parseBuild("mysql", "mysql:8.4", []byte(raw)); err != nil || b.Version != "8.4.7" || b.Digest != digestOf(2) {
		t.Fatalf("mysql: %+v %v", b, err)
	}
	raw = `{"digests":["valkey/valkey@` + digestOf(3) + `"],"created":"2026-09-21T09:02:53Z","env":["VALKEY_VERSION=9.1.2"]}`
	if b, err := parseBuild("valkey", "valkey/valkey:9.1-alpine", []byte(raw)); err != nil || b.Version != "9.1.2" {
		t.Fatalf("valkey: %+v %v", b, err)
	}
	for _, raw := range []string{
		`{"digests":[],"created":"2026-09-21T09:02:53Z","env":[]}`,                          // built on the server
		`{"digests":["mirror.example/postgres@` + digestOf(4) + `"],"created":"","env":[]}`, // another repository
		`not json`,
	} {
		if _, err := parseBuild("postgres", "postgres:18-alpine", []byte(raw)); err == nil {
			t.Errorf("pinned %s", raw)
		}
	}
	if imageRepo("valkey/valkey:9.1-alpine") != "valkey/valkey" || imageRepo("localhost:5000/pg") != "localhost:5000/pg" {
		t.Fatal("repositories")
	}
}

// A fake Docker with a registry: a pull moves a tag to its newest build, and
// containers run the build their image reference names. With containerd,
// it forgets the name of a build its tag moved away from, as Docker's
// containerd image store does, unless the build was pulled by its digest.
type buildDocker struct {
	*replicaDocker
	bmu        sync.Mutex
	builds     map[string]imageBuild // by digest
	repos      map[string]string     // repository by digest
	latest     map[string]string     // the registry: tag → digest
	gone       map[string]bool       // digests the registry no longer has
	local      map[string]string     // the server: tag → digest
	named      map[string]bool       // the server: digests pulled by digest
	containerd bool
	runs       map[string]string // project → the digest its container runs
	pulls      []string
	removed    []string
}

func newBuildDocker() *buildDocker {
	return &buildDocker{replicaDocker: newReplicaDocker(), builds: map[string]imageBuild{}, repos: map[string]string{},
		latest: map[string]string{}, gone: map[string]bool{}, local: map[string]string{}, named: map[string]bool{}, runs: map[string]string{}}
}

// Whether repo@digest finds the build on the server. Call with bmu held.
func (d *buildDocker) hasName(digest string) bool {
	if !d.containerd || d.named[digest] {
		return true
	}
	for _, local := range d.local {
		if local == digest {
			return true
		}
	}
	return false
}

func (d *buildDocker) resolves(ref string) bool {
	return d.run(context.Background(), nil, nil, io.Discard, "image", "inspect", "--format", "{{.Id}}", ref) == nil
}

func (d *buildDocker) publish(tag string, b imageBuild) {
	d.bmu.Lock()
	defer d.bmu.Unlock()
	d.builds[b.Digest], d.repos[b.Digest], d.latest[tag] = b, imageRepo(tag), b.Digest
}

func (d *buildDocker) localTag(tag string) string {
	d.bmu.Lock()
	defer d.bmu.Unlock()
	return d.local[tag]
}

var envKeys = map[string]string{"postgres": "PG_VERSION", "mysql": "MYSQL_VERSION", "valkey/valkey": "VALKEY_VERSION"}

func (d *buildDocker) run(ctx context.Context, env []string, in io.Reader, out io.Writer, args ...string) error {
	d.bmu.Lock()
	switch {
	case args[0] == "pull":
		ref := args[len(args)-1]
		d.pulls = append(d.pulls, ref)
		if _, digest, ok := strings.Cut(ref, "@"); ok {
			if d.gone[digest] {
				d.bmu.Unlock()
				return errors.New("manifest unknown: " + ref)
			}
			d.named[digest] = true
		} else {
			d.local[ref] = d.latest[ref]
		}
		d.bmu.Unlock()
		return nil
	case args[0] == "image" && args[1] == "inspect":
		ref := args[len(args)-1]
		digest := ref
		if _, after, ok := strings.Cut(ref, "@"); ok {
			digest = after
		} else if !strings.HasPrefix(ref, "sha256:") {
			digest = d.local[ref]
		}
		b, ok := d.builds[digest]
		repo := d.repos[digest]
		named := d.hasName(digest)
		if ok && strings.Contains(ref, "@") && !named {
			ok = false
		}
		tags, digests := []string{}, []string{}
		for tag, local := range d.local {
			if local == digest {
				tags = append(tags, tag)
			}
		}
		if named {
			digests = append(digests, repo+"@"+digest)
		}
		if d.containerd && d.named[digest] {
			tags = append(tags, repo+"@"+digest) // as Docker shows the names of its containerd image store
		}
		d.bmu.Unlock()
		if !ok {
			return errors.New("No such image: " + ref)
		}
		names, _ := json.Marshal(digests)
		switch {
		case slices.Contains(args, buildFormat):
			fmt.Fprintf(out, `{"digests":%s,"created":%q,"env":["%s=%s"]}`, names, b.Built.Format(time.RFC3339Nano), envKeys[repo], b.Version)
		case slices.Contains(args, imageNames):
			json.NewEncoder(out).Encode(map[string][]string{"tags": tags, "digests": digests})
		default:
			fmt.Fprintln(out, b.Digest)
		}
		return nil
	case args[0] == "image" && args[1] == "rm":
		d.removed = append(d.removed, args[len(args)-1])
		d.bmu.Unlock()
		return nil
	case args[0] == "ps" && slices.Contains(args, "--quiet") && slices.Contains(args, "label=com.docker.compose.service=db"):
		for _, a := range args {
			if project, ok := strings.CutPrefix(a, "label=com.docker.compose.project="); ok && d.runs[project] != "" {
				fmt.Fprintln(out, strings.TrimPrefix(project, "openrds-db-"))
			}
		}
		d.bmu.Unlock()
		return nil
	case args[0] == "inspect" && slices.Contains(args, "{{.Image}}"):
		fmt.Fprintln(out, d.runs["openrds-db-"+args[len(args)-1]])
		d.bmu.Unlock()
		return nil
	case args[0] == "compose" && composeVerb(args) == "exec" && slices.Contains(args, "pg_dump"):
		d.bmu.Unlock()
		return d.fakeDocker.run(ctx, env, in, out, args...) // a snapshot
	case args[0] == "compose" && composeVerb(args) == "up" && args[len(args)-1] == "db":
		var image string
		for _, e := range env {
			if v, ok := strings.CutPrefix(e, "OPENRDS_DB_IMAGE="); ok {
				image = v
			}
		}
		tag, digest, pinned := strings.Cut(image, "@")
		if !pinned {
			if d.local[tag] == "" {
				d.local[tag] = d.latest[tag] // Compose pulls a missing image
			}
			digest = d.local[tag]
		}
		d.bmu.Unlock()
		err := d.replicaDocker.run(ctx, env, in, out, args...)
		if err == nil {
			d.bmu.Lock()
			d.runs[args[2]] = digest
			d.bmu.Unlock()
		}
		return err
	}
	d.bmu.Unlock()
	return d.replicaDocker.run(ctx, env, in, out, args...)
}

func checkNow(t *testing.T, m *manager) {
	t.Helper()
	due := m.claimPatchCheck(time.Now().UTC(), true)
	if due == nil {
		t.Fatal("a forced check runs")
	}
	m.runPatchCheck(t.Context(), due)
}

var (
	pg186 = imageBuild{Digest: digestOf(186), Version: "18.6", Built: time.Date(2026, 9, 17, 21, 30, 59, 0, time.UTC)}
	pg187 = imageBuild{Digest: digestOf(187), Version: "18.7", Built: time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)}
)

func TestDatabasesRunTheBuildTheyWerePinnedTo(t *testing.T) {
	d := newBuildDocker()
	d.publish("postgres:18-alpine", pg186)
	m := testManager(t, d.run)
	ctx := t.Context()
	if err := m.provision(ctx, instanceSpec{Name: "orders", Engine: "postgres", Version: "18", Port: 15432}, nil); err != nil {
		t.Fatal(err)
	}
	r, _ := m.record("orders")
	if r.Image == nil || *r.Image != pg186 || d.lastUp("OPENRDS_DB_IMAGE") != "postgres:18-alpine" {
		t.Fatalf("the first start runs the tag and pins what it got: %+v %s", r.Image, d.lastUp("OPENRDS_DB_IMAGE"))
	}
	if err := m.change(ctx, "orders", "reboot"); err != nil {
		t.Fatal(err)
	}
	if got := d.lastUp("OPENRDS_DB_IMAGE"); got != "postgres:18-alpine@"+pg186.Digest {
		t.Fatalf("then the pinned build: %s", got)
	}

	// A newer build of the tag changes nothing until it is applied.
	d.publish("postgres:18-alpine", pg187)
	checkNow(t, m)
	if d.localTag("postgres:18-alpine") != pg187.Digest {
		t.Fatal("the check downloads the tag")
	}
	if err := m.change(ctx, "orders", "reboot"); err != nil {
		t.Fatal(err)
	}
	if got := d.lastUp("OPENRDS_DB_IMAGE"); got != "postgres:18-alpine@"+pg186.Digest {
		t.Fatalf("a restart keeps the build: %s", got)
	}
	views, err := m.instances(ctx)
	if err != nil || len(views) != 1 {
		t.Fatal(err)
	}
	v := views[0]
	if v.Build == nil || v.Build.Version != "18.6" || v.Patch == nil || v.Patch.Available != pg187 || v.Patch.Kind != "version" || v.Patch.Scheduled != nil {
		t.Fatalf("the view shows the build and the patch, not scheduled without automatic patching: %+v %+v", v.Build, v.Patch)
	}
	if v.MaintenanceWindow != defaultMaintenanceWindow || v.NextMaintenance.Weekday() != time.Sunday {
		t.Fatalf("the default window: %s %s", v.MaintenanceWindow, v.NextMaintenance)
	}
	// New databases start on the newest build.
	if err := m.provision(ctx, instanceSpec{Name: "shop", Engine: "postgres", Version: "18", Port: 15433}, nil); err != nil {
		t.Fatal(err)
	}
	if r, _ := m.record("shop"); r.Image == nil || *r.Image != pg187 {
		t.Fatalf("a new database: %+v", r.Image)
	}
	pv, err := m.patchesView()
	if err != nil || len(pv.Servers) != 1 || len(pv.Servers[0].Images) != 1 || pv.Servers[0].Images[0].Latest == nil || *pv.Servers[0].Images[0].Latest != pg187 ||
		len(pv.Servers[0].Images[0].Databases) != 2 || pv.Servers[0].CheckedAt == nil || pv.Checking {
		t.Fatalf("patches view: %+v %v", pv, err)
	}
}

func TestPinnedBuildsKeepTheirNameWhenTheirTagMoves(t *testing.T) {
	d := newBuildDocker()
	d.containerd = true
	d.publish("postgres:18-alpine", pg186)
	m := testManager(t, d.run)
	ctx := t.Context()
	if err := m.provision(ctx, instanceSpec{Name: "orders", Engine: "postgres", Version: "18", Port: 15432}, nil); err != nil {
		t.Fatal(err)
	}
	pulled := func(b imageBuild) int {
		d.bmu.Lock()
		defer d.bmu.Unlock()
		return countOf(d.pulls, "postgres@"+b.Digest)
	}
	d.publish("postgres:18-alpine", pg187)
	checkNow(t, m)
	if pulled(pg186) != 1 || !d.resolves("postgres@"+pg186.Digest) {
		t.Fatalf("the check names the build orders runs, so it starts again without the registry: %v", d.pulls)
	}
	checkNow(t, m)
	if pulled(pg186) != 1 {
		t.Fatalf("only while it has no name: %v", d.pulls)
	}
	if err := m.applyPatch(ctx, "orders", false); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(d.removed, "postgres@"+pg186.Digest) {
		t.Fatalf("the previous build goes by its name: %v", d.removed)
	}

	// Someone else downloads the tag, and the registry drops the build
	// orders runs before a check could name it: it goes by its ID.
	pg188 := imageBuild{Digest: digestOf(188), Version: "18.8", Built: pg187.Built.AddDate(0, 1, 0)}
	d.publish("postgres:18-alpine", pg188)
	d.bmu.Lock()
	d.local["postgres:18-alpine"], d.gone[pg187.Digest] = pg188.Digest, true
	d.bmu.Unlock()
	checkNow(t, m)
	if pulled(pg187) != 1 || d.resolves("postgres@"+pg187.Digest) {
		t.Fatalf("the check tried to name it: %v", d.pulls)
	}
	if err := m.applyPatch(ctx, "orders", false); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(d.removed, pg187.Digest) {
		t.Fatalf("by its ID: %v", d.removed)
	}
}

func countOf(list []string, v string) (n int) {
	for _, x := range list {
		if x == v {
			n++
		}
	}
	return n
}

func TestDatabasesFromBeforePinningKeepWhatTheyRun(t *testing.T) {
	d := newBuildDocker()
	d.publish("postgres:18-alpine", pg186)
	m := testManager(t, d.run)
	if err := m.provision(t.Context(), instanceSpec{Name: "orders", Engine: "postgres", Version: "18", Port: 15432}, nil); err != nil {
		t.Fatal(err)
	}
	r, _ := m.record("orders")
	r.Image = nil
	if err := writeJSON(m.recordPath("orders"), r); err != nil {
		t.Fatal(err)
	}
	d.publish("postgres:18-alpine", pg187)
	checkNow(t, m)
	if r, _ := m.record("orders"); r.Image == nil || *r.Image != pg186 {
		t.Fatalf("pinned to what its container runs before the download: %+v", r.Image)
	}
}

func TestPatchesGoReplicasFirstAfterASnapshot(t *testing.T) {
	d := newBuildDocker()
	d.publish("postgres:18-alpine", pg186)
	m := testManager(t, d.run)
	ctx := t.Context()
	runningSource(t, m, d.replicaDocker, instanceSpec{Name: "orders", Engine: "postgres", Version: "18", Port: 15432, BackupRetentionDays: 3})
	if err := m.createReplica(ctx, "orders", replicaRequest{Name: "orders-replica", Port: 15433}); err != nil {
		t.Fatal(err)
	}
	if err := m.applyPatch(ctx, "orders", false); status(err) != 409 || !strings.Contains(err.Error(), "newest build") {
		t.Fatalf("nothing to apply yet: %v", err)
	}
	d.publish("postgres:18-alpine", pg187)
	checkNow(t, m)
	if err := m.applyPatch(ctx, "orders", false); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"orders", "orders-replica"} {
		if r, _ := m.record(name); r.Image == nil || *r.Image != pg187 {
			t.Fatalf("%s: %+v", name, r.Image)
		}
	}
	items, _ := m.readActivity() // newest first
	replicaDone, sourceStarted := -1, -1
	for i, e := range items {
		if e.Action == "Apply engine patch" && e.Detail == "PostgreSQL 18.6 → 18.7" {
			switch {
			case e.Name == "orders-replica" && e.Result == "completed":
				replicaDone = i
			case e.Name == "orders" && e.Result == "started":
				sourceStarted = i
			}
		}
	}
	if replicaDone < 0 || sourceStarted < 0 || replicaDone < sourceStarted {
		t.Fatalf("the replica is patched before its source starts: %d %d", replicaDone, sourceStarted)
	}
	list, _ := m.backups()
	if len(list) != 1 || list[0].Name != "orders" || list[0].Kind != "automated" || list[0].Note != "Before the patch to PostgreSQL 18.7" ||
		list[0].Expires == nil || list[0].Expires.Sub(list[0].Created) != 7*24*time.Hour {
		t.Fatalf("one snapshot of the source, kept a week: %+v", list)
	}
	if !slices.Equal(d.removed, []string{"postgres@" + pg186.Digest}) {
		t.Fatalf("the old build is removed once nothing runs it: %v", d.removed)
	}
	if got := d.lastUp("OPENRDS_DB_IMAGE"); got != "postgres:18-alpine@"+pg187.Digest {
		t.Fatalf("the source runs the new build: %s", got)
	}
	// A build a tag still names stays: removing it would remove the tag.
	d.publish("postgres:18-alpine", imageBuild{Digest: digestOf(188), Version: "18.8", Built: pg187.Built.AddDate(0, 1, 0)})
	checkNow(t, m)
	d.bmu.Lock()
	d.local["postgres:18.7-alpine"] = pg187.Digest
	d.bmu.Unlock()
	if err := m.applyPatch(ctx, "orders", false); err != nil {
		t.Fatal(err)
	}
	if len(d.removed) != 1 {
		t.Fatalf("a tagged build is kept: %v", d.removed)
	}
}

func TestAFailedPatchGoesBackToThePreviousBuild(t *testing.T) {
	d := newBuildDocker()
	d.publish("postgres:18-alpine", pg186)
	m := testManager(t, d.run)
	ctx := t.Context()
	if err := m.provision(ctx, instanceSpec{Name: "orders", Engine: "postgres", Version: "18", Port: 15432}, nil); err != nil {
		t.Fatal(err)
	}
	if res, err := m.modify(ctx, "orders", modification{CPUs: ptr(2.0)}); err != nil || !res.PendingRestart {
		t.Fatalf("a change that waits for a restart: %+v %v", res, err)
	}
	d.publish("postgres:18-alpine", pg187)
	checkNow(t, m)
	d.fakeDocker.mu.Lock()
	d.failUp = func(env []string) bool {
		return slices.Contains(env, "OPENRDS_DB_IMAGE=postgres:18-alpine@"+pg187.Digest)
	}
	d.fakeDocker.mu.Unlock()
	err := m.applyPatch(ctx, "orders", false)
	if status(err) != 502 || !strings.Contains(err.Error(), "runs its previous build again") {
		t.Fatalf("a build that does not start: %v", err)
	}
	r, _ := m.record("orders")
	if r.Image == nil || *r.Image != pg186 || r.Applied == nil || r.CPUs != 2 {
		t.Fatalf("the previous build, and the change still waits: %+v", r)
	}
	if d.lastUp("OPENRDS_DB_IMAGE") != "postgres:18-alpine@"+pg186.Digest || d.lastUp("OPENRDS_DB_CPUS") != "0" {
		t.Fatalf("it runs as before: %s %s", d.lastUp("OPENRDS_DB_IMAGE"), d.lastUp("OPENRDS_DB_CPUS"))
	}
	d.fakeDocker.mu.Lock()
	d.failUp = nil
	d.fakeDocker.mu.Unlock()
	if err := m.applyPatch(ctx, "orders", false); err != nil {
		t.Fatal(err)
	}
	if r, _ := m.record("orders"); r.Image == nil || *r.Image != pg187 || r.Applied == nil || r.CPUs != 2 || d.lastUp("OPENRDS_DB_CPUS") != "0" {
		t.Fatalf("a patch changes only the build: %+v %s", r, d.lastUp("OPENRDS_DB_CPUS"))
	}
	items, _ := m.readActivity()
	failed := slices.ContainsFunc(items, func(e event) bool { return e.Action == "Apply engine patch" && e.Result == "failed" })
	if !failed {
		t.Fatal("the failure is in Events")
	}
}

func TestAutomaticPatchesWaitForTheMaintenanceWindow(t *testing.T) {
	rc, srv := newReceiver(t)
	d := newBuildDocker()
	d.publish("postgres:18-alpine", pg186)
	m := testManager(t, d.run)
	ctx := t.Context()
	if _, err := m.addChannel(ctx, notifyChannel{Kind: "webhook", Name: "ops", URL: srv.URL + "/m", Categories: []string{categoryMaintenance}}); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []instanceSpec{
		{Name: "orders", Engine: "postgres", Version: "18", Port: 15432, AutoPatch: true, MaintenanceWindow: "sun:04:00-sun:04:30"},
		{Name: "legacy", Engine: "postgres", Version: "18", Port: 15433},
		{Name: "shop", Engine: "postgres", Version: "18", Port: 15434},
	} {
		if err := m.provision(ctx, spec, nil); err != nil {
			t.Fatal(err)
		}
	}
	d.publish("postgres:18-alpine", pg187)
	sent := rc.count()
	checkNow(t, m)
	m.alerts.pending.Wait()
	if rc.count() != sent+1 {
		t.Fatalf("one message for the build: %d", rc.count()-sent)
	}
	if msg := rc.last(); msg["title"] != "PostgreSQL 18.7 is ready for 2 databases" || !strings.Contains(fmt.Sprint(msg["detail"]), "legacy and shop run 18.6.") {
		t.Fatalf("the message: %v", msg)
	}
	checkNow(t, m)
	m.alerts.pending.Wait()
	if rc.count() != sent+1 {
		t.Fatal("each build is announced once")
	}
	items, _ := m.readActivity()
	announced := 0
	for _, e := range items {
		if e.Action == "Engine patch available" {
			announced++
		}
	}
	if announced != 2 {
		t.Fatalf("Events note the patch for each database without automatic patching: %d", announced)
	}

	saturday := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	if due := m.duePatches(ctx, saturday); len(due) != 0 {
		t.Fatalf("outside the window: %v", due)
	}
	sunday := time.Date(2026, 12, 6, 4, 5, 0, 0, time.UTC)
	if due := m.duePatches(ctx, sunday); !slices.Equal(due, []string{"orders"}) {
		t.Fatalf("in the window, only automatic patching: %v", due)
	}
	if due := m.duePatches(ctx, sunday.Add(time.Minute)); len(due) != 0 {
		t.Fatalf("one try per window: %v", due)
	}
	m.automatedPatch(ctx, "orders")
	m.alerts.pending.Wait()
	if r, _ := m.record("orders"); r.Image == nil || *r.Image != pg187 {
		t.Fatalf("applied: %+v", r.Image)
	}
	if msg := rc.last(); msg["title"] != "orders: patched to PostgreSQL 18.7" {
		t.Fatalf("an automatic patch is announced: %v", msg)
	}
	if r, _ := m.record("legacy"); r.Image == nil || *r.Image != pg186 {
		t.Fatal("notify only stays as it is")
	}
}

func TestNewDatabasesTakePatchesAndWindowsCanChange(t *testing.T) {
	d := newBuildDocker()
	d.publish("postgres:18-alpine", pg186)
	m := testManager(t, d.run)
	a := testAuth(t, m, "test-token")
	ws := &workspace{m: m, a: a, h: handler(m, a), clock: time.Now()}
	ws.person(t, "ada", "admin")
	admin := ws.signIn(t, "ada")
	if code, body := admin.do("POST", "/api/instances", `{"name":"orders","engine":"postgres","version":"18","port":15432}`); code != 201 {
		t.Fatalf("create: %d %s", code, body)
	}
	if code, body := admin.do("POST", "/api/instances", `{"name":"quiet","engine":"postgres","version":"18","port":15433,"autoPatch":false,"maintenanceWindow":"Sat:22:00-Sat:23:00"}`); code != 201 {
		t.Fatalf("create: %d %s", code, body)
	}
	if r, _ := m.record("orders"); !r.AutoPatch || r.MaintenanceWindow != defaultMaintenanceWindow {
		t.Fatalf("new databases take patches: %+v", r.instanceSpec)
	}
	if r, _ := m.record("quiet"); r.AutoPatch || r.MaintenanceWindow != "sat:22:00-sat:23:00" {
		t.Fatalf("unless told otherwise: %+v", r.instanceSpec)
	}
	ups := d.upCount()
	if code, body := admin.do("POST", "/api/instances/orders/modify", `{"maintenanceWindow":"sun:04:00-sun:04:10"}`); code != 400 || !strings.Contains(body, "maintenance window") {
		t.Fatalf("a short window: %d %s", code, body)
	}
	if code, body := admin.do("POST", "/api/instances/orders/modify", `{"maintenanceWindow":"wed:01:00-wed:02:00","autoPatch":false}`); code != 200 {
		t.Fatalf("modify: %d %s", code, body)
	}
	if r, _ := m.record("orders"); r.AutoPatch || r.MaintenanceWindow != "wed:01:00-wed:02:00" || d.upCount() != ups {
		t.Fatalf("saved without a restart: %+v", r.instanceSpec)
	}
	if code, body := admin.do("POST", "/api/instances/orders/patch", ""); code != 409 {
		t.Fatalf("nothing to apply: %d %s", code, body)
	}
	if code, body := admin.do("POST", "/api/patches/check", ""); code != 202 || !strings.Contains(body, `"checking":true`) {
		t.Fatalf("check: %d %s", code, body)
	}
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		_, body := admin.do("GET", "/api/patches", "")
		var v patchesView
		json.Unmarshal([]byte(body), &v)
		if !v.Checking {
			break
		}
		if time.Since(start) > 5*time.Second {
			t.Fatal("the check did not finish")
		}
	}
	if items := m.audit.query(auditQuery{page: page{limit: 10}}).Items; len(items) == 0 || items[0].Action != "Check for engine patches" {
		t.Fatalf("audit: %+v", items)
	}
}

func TestPatchChecksRunDailyOrOnlyWhenAsked(t *testing.T) {
	for v, want := range map[string]time.Duration{"": 24 * time.Hour, "0": 0, "off": 0, "6h": 6 * time.Hour, "10m": 24 * time.Hour, "soon": 24 * time.Hour} {
		t.Setenv("OPENRDS_PATCH_CHECK_INTERVAL", v)
		if got := patchInterval(); got != want {
			t.Errorf("%q: %s", v, got)
		}
	}
	m := testManager(t, newFakeDocker().run)
	m.patches.every = 24 * time.Hour
	start := time.Now().UTC()
	if m.claimPatchCheck(start, false) != nil {
		t.Fatal("the first check waits until the console has settled")
	}
	due := m.claimPatchCheck(start.Add(3*time.Minute), false)
	if !due[localServer] {
		t.Fatalf("then the console's own server is due: %v", due)
	}
	if m.claimPatchCheck(start.Add(3*time.Minute), true) != nil {
		t.Fatal("one check at a time")
	}
	m.runPatchCheck(t.Context(), due)
	if m.claimPatchCheck(time.Now().UTC().Add(time.Hour), false) != nil {
		t.Fatal("checked servers wait a day")
	}
	if due := m.claimPatchCheck(time.Now().UTC().Add(25*time.Hour), false); due == nil {
		t.Fatal("and are due again after it")
	} else {
		m.runPatchCheck(t.Context(), due)
	}
	m.patches.every = 0
	if m.claimPatchCheck(time.Now().UTC().Add(72*time.Hour), false) != nil {
		t.Fatal("with automatic checks off, only a request checks")
	}
	if m.claimPatchCheck(time.Now().UTC(), true) == nil {
		t.Fatal("a request still does")
	}
}
