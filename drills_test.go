package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRestoreDrillsOpenBackupsInADatabaseOfTheirOwn(t *testing.T) {
	f := newFakeDocker()
	var mu sync.Mutex
	failRestore := false
	run := func(ctx context.Context, env []string, in io.Reader, out io.Writer, args ...string) error {
		if args[0] == "compose" && strings.HasSuffix(args[2], "-drill") && composeVerb(args) == "exec" && in != nil {
			data, _ := io.ReadAll(in)
			if strings.Contains(string(data), "pg_database_size") {
				fmt.Fprintln(out, "3|123456")
				return nil
			}
			mu.Lock()
			fail := failRestore
			mu.Unlock()
			if fail {
				return errors.New("docker: pg_restore: error: could not read input file: end of file")
			}
			in = bytes.NewReader(data)
		}
		return f.run(ctx, env, in, out, args...)
	}
	m := testManager(t, run)
	ctx := t.Context()
	if err := m.provision(ctx, instanceSpec{Name: "orders", Engine: "postgres", Version: "18", Port: 15432, MemoryMiB: 512, CPUs: 2,
		Pooler: &poolerSpec{Enabled: true, Mode: "transaction", PoolSize: 20, MaxClients: 100, Port: 16432}}, nil); err != nil {
		t.Fatal(err)
	}
	r, _ := m.record("orders")
	before, _ := os.ReadFile(m.recordPath("orders"))
	if _, err := m.drill(ctx, "orders", "", false); status(err) != 409 {
		t.Fatalf("nothing to test without a backup: %v", err)
	}
	b, err := m.makeBackup(ctx, "orders", "manual")
	if err != nil {
		t.Fatal(err)
	}
	res, err := m.drill(ctx, "orders", "", false)
	if err != nil || !res.OK || res.Tables == nil || *res.Tables != 3 || res.Bytes != 123456 || res.Backup != b.ID || res.Detail != "Opened with 3 tables, 120.6 KiB" {
		t.Fatalf("drill: %+v %v", res, err)
	}

	// It ran in a project of its own, without a host port, pooler or the
	// source's network name, and it is gone; the source is untouched.
	project := r.Project + "-drill"
	var calls [][]string
	f.mu.Lock()
	for _, a := range f.args {
		if a[2] == project {
			calls = append(calls, a)
		}
	}
	var alias string
	for _, env := range f.ups {
		for _, v := range env {
			if strings.HasPrefix(v, "OPENRDS_DB_ALIAS=openrds-orders-drill") {
				alias = v
			}
		}
	}
	running := f.running[project]
	f.mu.Unlock()
	if len(calls) == 0 || !slices.ContainsFunc(calls[0], func(a string) bool { return strings.HasSuffix(a, "drill.yaml") }) || alias == "" {
		t.Fatalf("the drill's compose calls: %v, alias %q", calls, alias)
	}
	for _, c := range calls {
		if slices.Contains(c, "pooler") || slices.Contains(c, "gateway") {
			t.Fatalf("a drill starts only the database: %v", c)
		}
	}
	if last := calls[len(calls)-1]; composeVerb(last) != "down" || !slices.Contains(last, "--volumes") || running {
		t.Fatalf("the drill database and its volume are removed: %v", last)
	}
	if after, _ := os.ReadFile(m.recordPath("orders")); !bytes.Equal(before, after) {
		t.Fatal("a drill changes nothing about the source")
	}
	if _, err := os.Stat(m.tlsPath(project + ".crt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the drill's certificate is removed")
	}
	if got, _ := m.backup(b.ID); got.Drill == nil || !got.Drill.OK {
		t.Fatalf("the backup shows the drill: %+v", got.Drill)
	}
	views, _ := m.instances(ctx)
	if len(views) != 1 || !views[0].RestoreDrills || views[0].LastDrill == nil || !views[0].LastDrill.OK {
		t.Fatalf("view: %+v", views)
	}
	items, _ := m.readActivity()
	if items[0].Action != "Restore drill" || items[0].Result != "completed" || !strings.Contains(items[0].Detail, "Opened with 3 tables, 120.6 KiB, in ") {
		t.Fatalf("event: %+v", items[0])
	}

	// A backup that doesn't open: the drill fails, says why, and cleans up.
	mu.Lock()
	failRestore = true
	mu.Unlock()
	if _, err := m.drill(ctx, "orders", b.ID, false); err == nil || !strings.Contains(err.Error(), "did not restore") {
		t.Fatalf("a failed drill: %v", err)
	}
	items, _ = m.readActivity()
	if items[0].Action != "Restore drill" || items[0].Result != "failed" || !strings.Contains(items[0].Detail, "end of file") {
		t.Fatalf("event: %+v", items[0])
	}
	if got, _ := m.backup(b.ID); got.Drill == nil || got.Drill.OK {
		t.Fatalf("the backup shows the failure: %+v", got.Drill)
	}
	if last := m.drillData()[r.Project]; last.OK || last.Backup != b.ID {
		t.Fatalf("the latest drill: %+v", last)
	}
	f.mu.Lock()
	running = f.running[project]
	f.mu.Unlock()
	if running {
		t.Fatal("a failed drill is removed too")
	}

	// One drill at a time on a server.
	release, _ := m.claimDrill("", "other")
	if _, err := m.drill(ctx, "orders", "", false); !errors.Is(err, errDrillBusy) {
		t.Fatalf("a second drill: %v", err)
	}
	release()
	if _, err := m.drill(ctx, "shop", "", false); status(err) != 404 {
		t.Fatalf("an unknown database: %v", err)
	}
}

func TestWeeklyDrillsRunInTheMaintenanceWindow(t *testing.T) {
	f := newFakeDocker()
	m := testManager(t, f.run)
	ctx := t.Context()
	if err := m.provision(ctx, instanceSpec{Name: "orders", Engine: "postgres", Port: 15432, MaintenanceWindow: "mon:01:00-mon:02:00"}, nil); err != nil {
		t.Fatal(err)
	}
	r, _ := m.record("orders")
	monday := time.Date(2026, 12, 7, 1, 30, 0, 0, time.UTC)
	if got := m.dueDrills(monday); len(got) != 0 {
		t.Fatalf("nothing to test without a backup: %v", got)
	}
	if _, err := m.makeBackup(ctx, "orders", "automated"); err != nil {
		t.Fatal(err)
	}
	if got := m.dueDrills(monday.Add(-2 * time.Hour)); len(got) != 0 {
		t.Fatalf("outside the window: %v", got)
	}
	if got := m.dueDrills(monday); !slices.Equal(got, []string{"orders"}) {
		t.Fatalf("in the window: %v", got)
	}
	if got := m.dueDrills(monday.Add(time.Minute)); len(got) != 0 {
		t.Fatalf("once per window: %v", got)
	}
	// A test restore during the week counts for the weekly drill.
	m.noteDrill(r.Project, drillResult{At: monday.Add(6 * 24 * time.Hour), OK: true})
	if got := m.dueDrills(monday.Add(7 * 24 * time.Hour)); len(got) != 0 {
		t.Fatalf("drilled yesterday: %v", got)
	}
	if got := m.dueDrills(monday.Add(14 * 24 * time.Hour)); !slices.Equal(got, []string{"orders"}) {
		t.Fatalf("the week after: %v", got)
	}
	off := false
	if _, err := m.modify(ctx, "orders", modification{RestoreDrills: &off}); err != nil {
		t.Fatal(err)
	}
	if got := m.dueDrills(monday.Add(21 * 24 * time.Hour)); len(got) != 0 {
		t.Fatalf("drills off: %v", got)
	}
	if views, _ := m.instances(ctx); views[0].RestoreDrills {
		t.Fatal("the view says drills are off")
	}
	on := true
	if _, err := m.modify(ctx, "orders", modification{RestoreDrills: &on}); err != nil {
		t.Fatal(err)
	}
	if r, _ := m.record("orders"); r.RestoreDrills != nil {
		t.Fatalf("on is the default and is stored as such: %v", *r.RestoreDrills)
	}
}
