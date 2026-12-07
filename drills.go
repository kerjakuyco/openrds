package main

// Restore drills: proof that backups open. Once a week, in its maintenance
// window, OpenRDS restores each database's newest backup into a database of
// its own that nothing can reach, asks the engine what it holds, and removes
// it again. The backup then shows as verified. A drill that fails is a
// failed operation: the database page and the dashboard show it, and the
// notification channels for failed operations hear about it.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// A drill, such as a test restore someone ran, counts for this long:
	// the weekly one skips a database drilled since.
	drillValid = 6 * 24 * time.Hour
	drillLimit = 6 * time.Hour
)

type drillResult struct {
	At       time.Time `json:"at"`
	OK       bool      `json:"ok"`
	Backup   string    `json:"backupId"`
	BackupAt time.Time `json:"backupAt"`
	Seconds  int       `json:"seconds"`
	// What the restored database held, as its engine reports it.
	Tables *int   `json:"tables,omitempty"` // PostgreSQL and MySQL
	Keys   *int64 `json:"keys,omitempty"`   // Valkey
	Bytes  int64  `json:"bytes,omitempty"`
	Detail string `json:"detail"` // what it found, or why it failed
}

type drillState struct {
	mu      sync.Mutex
	loaded  bool
	last    map[string]drillResult // the latest drill of each database, by project
	running map[string]string      // server → the database a drill restores now
}

// Restore drills are on unless turned off, also for databases from before
// drills existed.
func (s instanceSpec) drills() bool { return s.RestoreDrills == nil || *s.RestoreDrills }

func (m *manager) drillPath() string { return filepath.Join(m.dir, "drills.json") }

func (m *manager) loadDrills() {
	if m.drills.loaded {
		return
	}
	m.drills.loaded = true
	if err := readJSON(m.drillPath(), &m.drills.last); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("reading restore drills: %v", err)
	}
	if m.drills.last == nil {
		m.drills.last = make(map[string]drillResult)
	}
}

// The latest drill of each database, by project.
func (m *manager) drillData() map[string]drillResult {
	m.drills.mu.Lock()
	defer m.drills.mu.Unlock()
	m.loadDrills()
	return maps.Clone(m.drills.last)
}

func (m *manager) noteDrill(project string, res drillResult) {
	m.drills.mu.Lock()
	defer m.drills.mu.Unlock()
	m.loadDrills()
	m.drills.last[project] = res
	if err := writeJSON(m.drillPath(), m.drills.last); err != nil {
		log.Printf("recording a restore drill: %v", err)
	}
}

// Claim the server for a drill: one at a time on each, so drills never
// crowd the databases that serve traffic.
func (m *manager) claimDrill(server, name string) (release func(), ok bool) {
	key := serverKey(server)
	m.drills.mu.Lock()
	defer m.drills.mu.Unlock()
	if m.drills.running == nil {
		m.drills.running = make(map[string]string)
	}
	if _, busy := m.drills.running[key]; busy {
		return nil, false
	}
	m.drills.running[key] = name
	return func() {
		m.drills.mu.Lock()
		delete(m.drills.running, key)
		m.drills.mu.Unlock()
	}, true
}

// The database a drill restores into: the backup's engine, a size like its
// source's but at most one CPU, a Compose project and volume of its own, no
// host port and none of the source's gateways, pooler, users or archiving.
// It is never saved, so nothing about the source changes.
func drillRecord(src *record, b backup) record {
	d := record{instanceSpec: instanceSpec{Name: b.Name, Engine: b.Engine, Version: b.version(), CPUs: b.CPUs, MemoryMiB: b.MemoryMiB,
		Parameters: maps.Clone(b.Parameters)}, Password: randomHex(24), Created: time.Now().UTC(), Layout: currentLayout, drill: true}
	d.Project = "openrds-drill-" + strings.ToLower(b.ID)
	if src != nil {
		// On the source's disk: an attached disk usually has the room.
		d.Server, d.Project, d.Disk = src.Server, src.Project+"-drill", src.Disk
		if b.Format != "physical" && compareVersions(src.version(), b.version()) > 0 {
			d.Version = src.version() // newer versions read older dumps
		}
		if d.Version == src.version() {
			d.Image = src.Image // the build the source runs, already on its server
		}
		if d.MemoryMiB == 0 {
			d.MemoryMiB = src.MemoryMiB
		}
	}
	if d.CPUs == 0 || d.CPUs > 1 {
		d.CPUs = 1
	}
	if d.Engine == "mysql" {
		d.RootPassword = randomHex(24)
	}
	return d
}

var errDrillBusy = fail(409, "A restore drill runs on this server now. Try again when it ends.")

// Restore a backup into a drill database, check it and remove it. With no
// backup ID, the database's newest backup. name is the database; for a
// backup whose database is gone, the backup's name.
func (m *manager) drill(ctx context.Context, name, backupID string, auto bool) (res drillResult, err error) {
	src, recErr := m.record(name)
	var srcp *record
	if recErr == nil {
		srcp = &src
	}
	var b backup
	if backupID != "" {
		if b, err = m.backup(backupID); err != nil {
			return res, err
		}
		if recErr == nil && b.Name != name {
			return res, fail(400, "That backup belongs to another database.")
		}
		if recErr != nil || !b.Created.After(src.Created.Add(-time.Second)) {
			srcp = nil // a backup of an earlier database under the name
		}
	} else {
		if recErr != nil {
			return res, recErr
		}
		set, err := m.library()
		if err != nil {
			return res, err
		}
		list := set.current(src)
		if len(list) == 0 {
			return res, fail(409, name+" has no backups to test yet.")
		}
		b = list[0]
	}
	if _, ok := engines[b.Engine]; !ok {
		return res, fail(400, "This backup is for an engine this server does not run.")
	}
	d := drillRecord(srcp, b)
	if _, ok := m.server(d.Server); !ok {
		return res, fail(409, "The database's server is not registered.")
	}
	release, ok := m.claimDrill(d.Server, name)
	if !ok {
		return res, errDrillBusy
	}
	defer release()
	estimate := b.Bytes * 2
	if b.Compression != "" || b.Format == "physical" {
		estimate = b.Bytes * 4
	}
	switch {
	case d.Disk != "":
		if free, ok := m.diskFree(ctx, d.Server, d.Disk); ok && free < estimate {
			return res, fail(409, fmt.Sprintf("%s has %s free, and the restored data needs about %s.", m.diskName(d.Disk), sizeLabel(uint64(max(free, 0))), sizeLabel(uint64(estimate))))
		}
	case d.Server == "":
		// The restored data, on the disk that holds backups on most servers.
		if err := m.checkBackupSpace(estimate); err != nil {
			return res, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, drillLimit)
	defer cancel()
	label := fmt.Sprintf("%s backup of %s UTC", b.label(), b.Created.Format("Jan 2 15:04"))
	m.note(ctx, name, "Restore drill", "started", label)
	started := time.Now()
	res = drillResult{At: started.UTC(), Backup: b.ID, BackupAt: b.Created}
	defer func() {
		res.Seconds = int(time.Since(started).Round(time.Second).Seconds())
		if err != nil {
			res.OK, res.Detail = false, describe(err)
			if p := (*problem)(nil); !errors.As(err, &p) {
				// Docker's errors say why, with passwords already redacted.
				msg := err.Error()
				res.Detail = strings.ToUpper(msg[:1]) + msg[1:]
				err = fail(502, res.Detail)
			}
		}
		if srcp != nil {
			m.noteDrill(srcp.Project, res)
		}
		m.markDrill(b.ID, res)
		if err != nil {
			m.note(ctx, name, "Restore drill", "failed", label+": "+res.Detail)
		} else {
			m.note(ctx, name, "Restore drill", "completed", fmt.Sprintf("%s: %s, in %s", label, res.Detail, durationLabel(res.Seconds)))
		}
	}()
	defer m.dropDrill(context.WithoutCancel(ctx), d)

	err = m.prepareData(ctx, d)
	if err == nil && d.Disk != "" {
		// Start empty: a console that stopped mid-drill leaves the drill's
		// folder on an attached disk, and the next drill reuses its name.
		if err = m.purgeData(ctx, d); err == nil {
			err = m.prepareData(ctx, d)
		}
	}
	if err != nil {
		return res, fmt.Errorf("the disk for the drill is not ready: %w", err)
	}
	if b.Format == "physical" {
		err = m.restorePhysical(ctx, &d, b, nil)
	} else {
		data, closer, openErr := m.openBackupData(b)
		if openErr != nil {
			return res, openErr
		}
		if err = m.up(ctx, d); err == nil {
			err = m.restoreInto(ctx, d, data)
		}
		closer.Close()
	}
	if err != nil {
		return res, fmt.Errorf("the backup did not restore: %w", err)
	}
	if err := m.inspectDrill(ctx, d, &res); err != nil {
		return res, fmt.Errorf("the restored database did not answer: %w", err)
	}
	res.OK = true
	return res, nil
}

func durationLabel(seconds int) string {
	if seconds < 90 {
		return strconv.Itoa(seconds) + " s"
	}
	return strconv.Itoa((seconds+30)/60) + " min"
}

// Ask the restored database what it holds.
func (m *manager) inspectDrill(ctx context.Context, d record, res *drillResult) error {
	var script string
	switch d.Engine {
	case "postgres":
		script = `\pset tuples_only on
\pset format unaligned
SELECT count(*) FILTER (WHERE c.relkind IN ('r', 'p')), pg_database_size(current_database())
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\_toast%';
`
	case "mysql":
		script = "SELECT COUNT(*), COALESCE(SUM(data_length + index_length), 0) FROM information_schema.tables " +
			"WHERE table_schema NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys') AND table_type = 'BASE TABLE';\n"
	default:
		script = "DBSIZE\n"
	}
	out, err := m.query(ctx, d, script)
	if err != nil {
		return err
	}
	fields := strings.FieldsFunc(strings.TrimSpace(out), func(r rune) bool { return r == '|' || r == '\t' || r == '\n' || r == ' ' })
	if d.Engine == "valkey" {
		var keys int64
		if len(fields) == 0 {
			return fmt.Errorf("unexpected answer %q", clip(out, 100))
		}
		if keys, err = strconv.ParseInt(fields[len(fields)-1], 10, 64); err != nil {
			return fmt.Errorf("unexpected answer %q", clip(out, 100))
		}
		res.Keys = &keys
		res.Detail = fmt.Sprintf("Opened with %s", plainCount(keys, "key"))
		return nil
	}
	if len(fields) != 2 {
		return fmt.Errorf("unexpected answer %q", clip(out, 100))
	}
	tables, err1 := strconv.Atoi(fields[0])
	size, err2 := strconv.ParseInt(fields[1], 10, 64)
	if err1 != nil || err2 != nil {
		return fmt.Errorf("unexpected answer %q", clip(out, 100))
	}
	res.Tables, res.Bytes = &tables, size
	res.Detail = fmt.Sprintf("Opened with %s, %s", countLabel(tables, "table"), sizeLabel(uint64(max(size, 0))))
	return nil
}

func plainCount(n int64, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.FormatInt(n, 10) + " " + word + "s"
}

// Remove a drill database, its volume and its certificate.
func (m *manager) dropDrill(ctx context.Context, d record) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := m.compose(ctx, d, nil, nil, "down", "--volumes", "--remove-orphans", "--timeout", "10"); err != nil {
		log.Printf("removing the restore drill of %s: %v", d.Name, err)
	} else if err := m.purgeData(ctx, d); err != nil {
		log.Printf("removing the data of the restore drill of %s: %v", d.Name, err)
	}
	os.Remove(m.tlsPath(d.Project + ".crt"))
	os.Remove(m.tlsPath(d.Project + ".key"))
}

// Record a drill on its backup, unless the backup was deleted meanwhile.
func (m *manager) markDrill(id string, res drillResult) {
	m.backupMu.Lock()
	defer m.backupMu.Unlock()
	b, err := m.backup(id)
	if err != nil {
		return
	}
	b.Drill = &res
	if err := writeJSON(filepath.Join(m.backupDir(), id, "meta.json"), b); err != nil {
		log.Printf("recording the restore drill of %s: %v", id, err)
	}
	m.backupsChanged()
}

// ---------- the weekly drill

func drillAttempt(r record) string { return "drill:" + r.Project }

// Claim the databases whose maintenance window is open and which are due a
// drill: drills on, a backup to test, none this week. Each window gets one
// attempt; a busy database or server is tried again the next minute.
func (m *manager) dueDrills(now time.Time) []string {
	records, err := m.records()
	if err != nil {
		log.Printf("restore drills: %v", err)
		return nil
	}
	set, err := m.library()
	if err != nil {
		log.Printf("restore drills: %v", err)
		return nil
	}
	last := m.drillData()
	m.drills.mu.Lock()
	running := maps.Clone(m.drills.running)
	m.drills.mu.Unlock()
	claimed := make(map[string]bool)
	var names []string
	for _, r := range records {
		if !r.drills() || r.PendingRestore || len(set.current(r)) == 0 {
			continue
		}
		if l, ok := last[r.Project]; ok && now.Sub(l.At) < drillValid {
			continue
		}
		opened, open := maintenanceWindow(r.MaintenanceWindow, now)
		server := serverKey(r.Server)
		if _, busy := running[server]; !open || busy || claimed[server] {
			continue
		}
		key := drillAttempt(r)
		m.mu.Lock()
		if !m.busy[r.Name] && !m.updating && !m.attempts[key].Equal(opened) {
			m.attempts[key] = opened
			claimed[server] = true
			names = append(names, r.Name)
		}
		m.mu.Unlock()
	}
	return names
}

func (m *manager) automatedDrill(ctx context.Context, name string) {
	_, err := m.drill(ctx, name, "", true)
	if errors.Is(err, errDrillBusy) {
		if r, err := m.record(name); err == nil {
			m.mu.Lock()
			delete(m.attempts, drillAttempt(r)) // another drill runs on the server; try again next minute
			m.mu.Unlock()
		}
		return
	}
	if err != nil {
		log.Printf("restore drill of %s: %v", name, err)
	}
}

var drillProject = regexp.MustCompile(`^openrds-(db-[a-z0-9]+-drill|drill-[a-z0-9]+)$`)

// Remove drill databases a console that stopped mid-drill left behind.
func (m *manager) cleanDrills(ctx context.Context) {
	for _, s := range m.serverList() {
		if s.ID != localServer && m.recentlyDown(s.ID) {
			continue
		}
		var out strings.Builder
		err := m.dockerFor(s.ID).run(ctx, nil, nil, &out, "ps", "--all", "--filter", "label=io.openrds.drill=true",
			"--format", `{{.Label "com.docker.compose.project"}}`)
		if err != nil {
			continue
		}
		seen := map[string]bool{}
		for _, project := range strings.Fields(out.String()) {
			if seen[project] || !drillProject.MatchString(project) {
				continue
			}
			seen[project] = true
			if err := m.dockerFor(s.ID).run(ctx, nil, nil, nil, "compose", "--project-name", project, "down", "--volumes", "--remove-orphans", "--timeout", "10"); err != nil {
				log.Printf("removing a leftover restore drill %s: %v", project, err)
			}
		}
	}
}

// ---------- API

func drillRoutes(add func(string, int, endpoint), m *manager) {
	respond := func(w http.ResponseWriter, res drillResult, err error) error {
		if err != nil {
			return err
		}
		sendJSON(w, 200, res)
		return nil
	}
	add("POST /api/instances/{name}/drill", roleOperator, func(w http.ResponseWriter, r *http.Request) error {
		res, err := m.drill(r.Context(), r.PathValue("name"), "", false)
		return respond(w, res, err)
	})
	add("POST /api/backups/{id}/drill", roleOperator, func(w http.ResponseWriter, r *http.Request) error {
		b, err := m.backup(r.PathValue("id"))
		if err != nil {
			return err
		}
		res, err := m.drill(r.Context(), b.Name, b.ID, false)
		return respond(w, res, err)
	})
}
