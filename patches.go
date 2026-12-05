package main

// Engine patches, like RDS's minor version upgrades and system updates. Each
// database runs a build of its engine image pinned by digest, so a newer
// download of the same tag changes nothing by surprise. Once a day every
// server downloads the tags its databases use: a build newer than the one a
// database runs is a patch. With automatic patching on, the database applies
// it in its weekly maintenance window; otherwise OpenRDS says it is ready and
// someone applies it. Either way a snapshot comes first, read replicas go
// before their source, and the previous build comes back if the new one does
// not start. A patch changes only the build: settings waiting for a restart
// keep waiting.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	patchCheckEvery = 24 * time.Hour   // each server downloads its tags again after this long, by default
	patchRetry      = time.Hour        // or after this long when the last try failed
	patchFirstCheck = 2 * time.Minute  // after the console starts
	patchPullLimit  = 20 * time.Minute // for one image
	// The snapshot before a patch is an automated backup, kept at least this
	// many days even with automated backups off, so weekly patches don't pile up.
	patchSnapshotDays = 7
)

// One build of an engine image.
type imageBuild struct {
	Digest  string    `json:"digest"`            // the registry's sha256 digest
	Version string    `json:"version,omitempty"` // the engine's full version, such as 18.6
	Built   time.Time `json:"builtAt,omitzero"`
}

// A newer build of the image a database runs.
type patchInfo struct {
	Available imageBuild `json:"available"`
	// "version" for a newer release of the engine; "rebuild" for the same
	// release built again, as for fixes to the image's operating system.
	Kind string `json:"kind"`
	// With automatic patching on: the maintenance window it applies in.
	Scheduled *time.Time `json:"scheduledAt,omitempty"`
}

// What the checks found on one server.
type patchServer struct {
	CheckedAt time.Time             `json:"checkedAt"`
	Error     string                `json:"error,omitempty"`
	Latest    map[string]imageBuild `json:"latest,omitempty"` // the newest build of each tag
}

// patches.json
type patchFile struct {
	Servers map[string]*patchServer `json:"servers,omitempty"` // by server ID
	// The build each database without automatic patching was told about, by
	// Compose project, so each patch is announced once.
	Notified map[string]string `json:"notified,omitempty"`
}

type patchState struct {
	mu       sync.Mutex
	loaded   bool
	file     patchFile
	checking bool
	started  time.Time     // when the maintenance loop first asked, so the first check waits a little
	every    time.Duration // between automatic checks; 0 for none
}

// How often each server downloads its engine images by itself:
// OPENRDS_PATCH_CHECK_INTERVAL, or 0 for only when someone asks. A download
// also moves the tag for anything else on the server that uses it.
func patchInterval() time.Duration {
	v := os.Getenv("OPENRDS_PATCH_CHECK_INTERVAL")
	switch v {
	case "":
		return patchCheckEvery
	case "0", "off":
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < time.Hour {
		log.Printf("OPENRDS_PATCH_CHECK_INTERVAL must be 0 or a duration of at least 1h; using %s", patchCheckEvery)
		return patchCheckEvery
	}
	return d
}

func serverKey(id string) string {
	if id == "" {
		return localServer
	}
	return id
}

func (m *manager) patchPath() string { return filepath.Join(m.dir, "patches.json") }

// With m.patches.mu held.
func (m *manager) loadPatches() {
	if m.patches.loaded {
		return
	}
	var f patchFile
	if err := readJSON(m.patchPath(), &f); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("reading engine patches: %v", err)
	}
	m.patches.file, m.patches.loaded = f, true
}

// A copy of what the checks found.
func (m *manager) patchData() patchFile {
	m.patches.mu.Lock()
	defer m.patches.mu.Unlock()
	m.loadPatches()
	f := patchFile{Servers: make(map[string]*patchServer, len(m.patches.file.Servers)), Notified: maps.Clone(m.patches.file.Notified)}
	for id, s := range m.patches.file.Servers {
		c := *s
		c.Latest = maps.Clone(s.Latest)
		f.Servers[id] = &c
	}
	return f
}

func (m *manager) changePatches(change func(*patchFile)) {
	m.patches.mu.Lock()
	defer m.patches.mu.Unlock()
	m.loadPatches()
	if m.patches.file.Servers == nil {
		m.patches.file.Servers = make(map[string]*patchServer)
	}
	if m.patches.file.Notified == nil {
		m.patches.file.Notified = make(map[string]string)
	}
	change(&m.patches.file)
	if err := writeJSON(m.patchPath(), m.patches.file); err != nil {
		log.Printf("saving engine patches: %v", err)
	}
}

// The patch a database can apply: a newer build of its tag on its server.
func (f patchFile) patchFor(r record) (imageBuild, string, bool) {
	if r.Image == nil || r.Image.Digest == "" {
		return imageBuild{}, "", false // what it runs is unknown
	}
	s := f.Servers[serverKey(r.Server)]
	if s == nil {
		return imageBuild{}, "", false
	}
	next, ok := s.Latest[r.imageTag()]
	cur := *r.Image
	if !ok || next.Digest == cur.Digest || !next.Built.IsZero() && !cur.Built.IsZero() && !next.Built.After(cur.Built) {
		return imageBuild{}, "", false
	}
	kind := "rebuild"
	if next.Version != "" && cur.Version != "" {
		switch c := compareVersions(next.Version, cur.Version); {
		case c < 0:
			return imageBuild{}, "", false
		case c > 0:
			kind = "version"
		}
	}
	return next, kind, true
}

// What to tell about a database's patch, if it has one.
func (f patchFile) info(r record, now time.Time) *patchInfo {
	next, kind, ok := f.patchFor(r)
	if !ok {
		return nil
	}
	p := &patchInfo{Available: next, Kind: kind}
	if r.AutoPatch {
		at := nextMaintenance(r.MaintenanceWindow, now)
		p.Scheduled = &at
	}
	return p
}

// ---------- reading builds

const buildFormat = `{"digests":{{json .RepoDigests}},"created":{{json .Created}},"env":{{json .Config.Env}}}`

var digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// The repository of an image tag: postgres for postgres:18-alpine.
func imageRepo(tag string) string {
	if i := strings.LastIndex(tag, ":"); i > strings.LastIndex(tag, "/") {
		return tag[:i]
	}
	return tag
}

// postgres for docker.io/library/postgres, as Docker shows names.
func shortRepo(name string) string {
	return strings.TrimPrefix(strings.TrimPrefix(name, "docker.io/"), "library/")
}

// Read a build from docker image inspect --format buildFormat. Images built
// or loaded on a server have no registry digest, so they cannot be pinned.
func parseBuild(engine, tag string, raw []byte) (imageBuild, error) {
	var v struct {
		Digests []string `json:"digests"`
		Created string   `json:"created"`
		Env     []string `json:"env"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(raw), &v); err != nil {
		return imageBuild{}, fmt.Errorf("reading the image: %w", err)
	}
	var b imageBuild
	repo := imageRepo(tag)
	for _, d := range v.Digests {
		name, digest, ok := strings.Cut(d, "@")
		if ok && shortRepo(name) == repo && digestPattern.MatchString(digest) {
			b.Digest = digest
			break
		}
	}
	if b.Digest == "" {
		return b, errors.New("the image has no registry digest: it was built or loaded on the server")
	}
	if t, err := time.Parse(time.RFC3339Nano, v.Created); err == nil {
		b.Built = t.UTC().Truncate(time.Second)
	}
	if key := engineVersions[engine].env; key != "" {
		for _, e := range v.Env {
			if value, ok := strings.CutPrefix(e, key+"="); ok {
				b.Version, _, _ = strings.Cut(value, "-") // MySQL adds its package release: 8.4.7-1.el9
				break
			}
		}
	}
	return b, nil
}

func inspectBuild(ctx context.Context, d dockerRunner, engine, tag, ref string) (imageBuild, error) {
	var out bytes.Buffer
	if err := d.run(ctx, nil, nil, &out, "image", "inspect", "--format", buildFormat, ref); err != nil {
		return imageBuild{}, err
	}
	return parseBuild(engine, tag, out.Bytes())
}

// The build the database's container runs.
func (m *manager) runningBuild(ctx context.Context, r record) (imageBuild, error) {
	d := m.on(r)
	var out bytes.Buffer
	if err := d.run(ctx, nil, nil, &out, "ps", "--all", "--quiet", "--filter", "label=com.docker.compose.project="+r.Project,
		"--filter", "label=com.docker.compose.service=db", "--filter", "label=com.docker.compose.oneoff=False"); err != nil {
		return imageBuild{}, err
	}
	id := strings.TrimSpace(out.String())
	if !containerIDPattern.MatchString(id) {
		return imageBuild{}, fmt.Errorf("the container of %s is missing", r.Name)
	}
	out.Reset()
	if err := d.run(ctx, nil, nil, &out, "inspect", "--format", "{{.Image}}", id); err != nil {
		return imageBuild{}, err
	}
	return inspectBuild(ctx, d, r.Engine, r.imageTag(), strings.TrimSpace(out.String()))
}

// Pin a database that runs an unknown build to what its container runs, as
// m.start does after starting it. Reports whether the record changed.
func (m *manager) pinBuild(ctx context.Context, r *record) bool {
	if r.Image != nil {
		return false
	}
	b, err := m.runningBuild(ctx, *r)
	if err != nil {
		return false // an image built on the server keeps running its tag
	}
	r.Image = &b
	return true
}

// Pin the databases from before builds were pinned to what they run, before
// a newer download of their tag could change it at their next restart.
// Busy ones wait for the next check.
func (m *manager) pinAll(ctx context.Context, servers map[string]bool) {
	records, err := m.records()
	if err != nil {
		log.Printf("pinning engine builds: %v", err)
		return
	}
	for _, r := range records {
		if r.Image != nil || r.PendingRestore || !servers[serverKey(r.Server)] {
			continue
		}
		b, err := m.runningBuild(ctx, r)
		if err != nil {
			continue
		}
		current, release, err := m.begin(r.Name, nil, false)
		if err != nil {
			continue
		}
		if current.Image == nil && current.Project == r.Project && current.Version == r.Version {
			current.Image = &b
			if err := writeJSON(m.recordPath(current.Name), current); err != nil {
				log.Printf("pinning the engine build of %s: %v", r.Name, err)
			}
		}
		release()
	}
}

// ---------- checks

// Claim a check of the servers that are due one, or of all when forced. Nil
// when another check runs or nothing is due. The caller runs the check.
func (m *manager) claimPatchCheck(now time.Time, force bool) map[string]bool {
	list := m.serverList()
	m.patches.mu.Lock()
	defer m.patches.mu.Unlock()
	if m.patches.started.IsZero() {
		m.patches.started = now
	}
	every := m.patches.every
	if m.patches.checking || !force && (every <= 0 || now.Sub(m.patches.started) < patchFirstCheck) {
		return nil
	}
	m.loadPatches()
	due := make(map[string]bool)
	for _, s := range list {
		last := m.patches.file.Servers[s.ID]
		if force || last == nil || now.Sub(last.CheckedAt) >= every || last.Error != "" && now.Sub(last.CheckedAt) >= min(patchRetry, every) {
			due[s.ID] = true
		}
	}
	if len(due) == 0 {
		return nil
	}
	m.patches.checking = true
	return due
}

// Download the tags the databases on each server use, and note their newest
// builds. Databases without automatic patching hear about new ones.
func (m *manager) runPatchCheck(ctx context.Context, due map[string]bool) {
	defer func() {
		m.patches.mu.Lock()
		m.patches.checking = false
		m.patches.mu.Unlock()
	}()
	m.pinAll(ctx, due)
	records, err := m.records()
	if err != nil {
		log.Printf("checking engine patches: %v", err)
		return
	}
	tags := make(map[string]map[string]string)   // server → tag → engine
	pins := make(map[string]map[string][]string) // server → tag → the builds databases are pinned to
	for id := range due {
		tags[id], pins[id] = make(map[string]string), make(map[string][]string)
	}
	for _, r := range records {
		id, tag := serverKey(r.Server), r.imageTag()
		if !due[id] {
			continue
		}
		tags[id][tag] = r.Engine
		if r.Image != nil && !slices.Contains(pins[id][tag], r.Image.Digest) {
			pins[id][tag] = append(pins[id][tag], r.Image.Digest)
		}
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	found := make(map[string]*patchServer, len(due))
	for id := range due {
		wg.Go(func() {
			s := m.checkServer(ctx, id, tags[id], pins[id])
			mu.Lock()
			found[id] = s
			mu.Unlock()
		})
	}
	wg.Wait()
	known := make(map[string]bool)
	for _, s := range m.serverList() {
		known[s.ID] = true
	}
	m.changePatches(func(f *patchFile) {
		for id, s := range found {
			if last := f.Servers[id]; last != nil {
				for tag, b := range last.Latest { // a failed download keeps what the last one found
					if _, ok := s.Latest[tag]; !ok && tags[id][tag] != "" {
						s.Latest[tag] = b
					}
				}
			}
			f.Servers[id] = s
		}
		maps.DeleteFunc(f.Servers, func(id string, _ *patchServer) bool { return !known[id] })
	})
	m.announcePatches(ctx)
}

func (m *manager) checkServer(ctx context.Context, id string, tags map[string]string, pins map[string][]string) *patchServer {
	s := &patchServer{CheckedAt: time.Now().UTC(), Latest: make(map[string]imageBuild)}
	if id != localServer && m.recentlyDown(id) {
		s.Error = "The server is unreachable."
		return s
	}
	d := m.dockerFor(id)
	var problems []string
	for _, tag := range slices.Sorted(maps.Keys(tags)) {
		pull, cancel := context.WithTimeout(ctx, patchPullLimit)
		err := d.run(pull, nil, nil, io.Discard, "pull", "--quiet", tag)
		cancel()
		if err == nil {
			var b imageBuild
			if b, err = inspectBuild(ctx, d, tags[tag], tag, tag); err == nil {
				s.Latest[tag] = b
				keepBuilds(ctx, d, tag, pins[tag], b.Digest)
				continue
			}
		}
		problems = append(problems, fmt.Sprintf("%s: %s", tag, clip(err.Error(), 300)))
	}
	s.Error = strings.Join(problems, " ")
	return s
}

// Keep the older builds databases are pinned to under a name of their own
// once their tag points to a newer one. Docker's containerd image store
// drops the name of a build its tag moved away from, and a database could
// then start again only by downloading its build. Naming it downloads only
// the image's manifest: its layers are on the server.
func keepBuilds(ctx context.Context, d dockerRunner, tag string, pinned []string, latest string) {
	repo := imageRepo(tag)
	for _, digest := range pinned {
		ref := repo + "@" + digest
		if digest == latest || d.run(ctx, nil, nil, io.Discard, "image", "inspect", "--format", "{{.Id}}", ref) == nil {
			continue
		}
		pull, cancel := context.WithTimeout(ctx, patchPullLimit)
		if err := d.run(pull, nil, nil, io.Discard, "pull", "--quiet", ref); err != nil {
			log.Printf("keeping the engine build %s: %v", ref, err)
		}
		cancel()
	}
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// The engine and version a build brings, such as PostgreSQL 18.7.
func buildLabel(engine string, b imageBuild, fallback string) string {
	v := b.Version
	if v == "" {
		v = fallback
	}
	return engines[engine].title + " " + v
}

// What a patch changes, as Events shows it.
func patchDetail(r record, next imageBuild) string {
	var cur imageBuild
	if r.Image != nil {
		cur = *r.Image
	}
	title := engines[r.Engine].title
	if next.Version != "" && cur.Version != "" && next.Version != cur.Version {
		return fmt.Sprintf("%s %s → %s", title, cur.Version, next.Version)
	}
	detail := buildLabel(r.Engine, next, r.version()) + ", rebuilt"
	if !next.Built.IsZero() {
		detail += " " + next.Built.Format("2 Jan 2006")
	}
	return detail
}

// Tell about patches that databases without automatic patching have not
// heard about: one message per new build, naming the databases it fits.
func (m *manager) announcePatches(ctx context.Context) {
	records, err := m.records()
	if err != nil {
		return
	}
	f := m.patchData()
	type group struct {
		engine, major string
		current       string // the version they run, when known
		next          imageBuild
		names         []string
	}
	groups := make(map[string]*group)
	var keys []string
	told := make(map[string]string)
	live := make(map[string]bool)
	for _, r := range records {
		live[r.Project] = true
		next, _, ok := f.patchFor(r)
		if !ok || r.AutoPatch || f.Notified[r.Project] == next.Digest {
			continue
		}
		told[r.Project] = next.Digest
		m.logEvent(ctx, event{Name: r.Name, Action: "Engine patch available", Result: "completed", Detail: patchDetail(r, next)})
		key := serverKey(r.Server) + " " + r.imageTag() + " " + next.Digest
		if groups[key] == nil {
			groups[key] = &group{engine: r.Engine, major: r.version(), current: r.Image.Version, next: next}
			keys = append(keys, key)
		}
		groups[key].names = append(groups[key].names, r.Name)
	}
	for _, key := range keys {
		g := groups[key]
		rebuild := g.next.Version == "" || g.next.Version == g.current
		what := buildLabel(g.engine, g.next, g.major)
		runs := g.current
		if rebuild {
			what = "a rebuilt " + what + " image"
		}
		if rebuild || runs == "" {
			runs = "an older build"
		}
		a := alert{Category: categoryMaintenance, Severity: "info"}
		if len(g.names) == 1 {
			a.Database = g.names[0]
			a.Title = g.names[0] + ": " + what + " is ready"
			a.Detail = fmt.Sprintf("%s runs %s. Apply the patch from its Settings tab: OpenRDS takes a snapshot, then restarts it, usually within a minute. "+
				"Or turn on automatic patching, and patches apply in its maintenance window.", g.names[0], runs)
		} else {
			a.Title = fmt.Sprintf("%s is ready for %d databases", strings.ToUpper(what[:1])+what[1:], len(g.names))
			a.Detail = fmt.Sprintf("%s run %s. Apply the patch from each one's Settings tab: OpenRDS takes a snapshot, then restarts the database, usually within a minute. "+
				"Or turn on automatic patching, and patches apply in each one's maintenance window.", listNames(g.names), runs)
		}
		m.notify(a)
	}
	m.changePatches(func(f *patchFile) {
		maps.Copy(f.Notified, told)
		maps.DeleteFunc(f.Notified, func(project, _ string) bool { return !live[project] })
	})
}

// a, b and c
func listNames(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// ---------- applying

// The record as its container runs: settings that wait for a restart left out.
func (r record) asRunning() record {
	if r.Applied == nil {
		return r
	}
	a := r.Applied
	r.CPUs, r.MemoryMiB, r.Parameters, r.RequireTLS, r.PublicHost = a.CPUs, a.MemoryMiB, a.Parameters, a.RequireTLS, a.PublicHost
	if r.Engine != "mysql" { // MySQL writes its binary log either way
		r.PITR = a.PITR
	}
	r.Applied = nil
	return r
}

// Move a database to the newest build of its engine image. Its read replicas
// go first: replication needs them at least as new as their source.
func (m *manager) applyPatch(ctx context.Context, name string, auto bool) (err error) {
	r, release, err := m.begin(name, nil, false)
	if err != nil {
		return err
	}
	defer release()
	if r.PendingRestore {
		return fail(409, "This instance has an incomplete restore.")
	}
	f := m.patchData()
	next, _, ok := f.patchFor(r)
	if !ok {
		return fail(409, r.Name+" runs the newest build OpenRDS knows of. Check for patches on the Updates page in Settings.")
	}
	states, err := m.states(ctx)
	if err != nil {
		return fail(503, "Cannot read database status: "+err.Error())
	}
	if states[r.Project] != "running" {
		return fail(409, fmt.Sprintf("Start %s and wait until it is healthy: a patch restarts it.", r.Name))
	}
	reps, err := m.replicasOf(r.Name)
	if err != nil {
		return err
	}
	for _, rep := range reps {
		if _, _, ok := f.patchFor(rep); !ok {
			continue
		}
		if err := m.applyPatch(ctx, rep.Name, auto); err != nil {
			if errors.Is(err, errBusy) {
				return err
			}
			return fail(502, fmt.Sprintf("%s was not patched, because its read replica %s was not. %s", r.Name, rep.Name, describe(err)))
		}
	}
	finish := m.trackDetail(ctx, name, "Apply engine patch", patchDetail(r, next))
	defer func() { finish(err) }()

	// 1. The download, so it adds nothing to the downtime.
	ref := imageRepo(r.imageTag()) + "@" + next.Digest
	if m.on(r).run(ctx, nil, nil, io.Discard, "image", "inspect", "--format", "{{.Id}}", ref) != nil {
		if err := m.on(r).run(ctx, nil, nil, io.Discard, "pull", "--quiet", ref); err != nil {
			return fail(502, "The patch did not start: "+ref+" could not be downloaded. "+err.Error())
		}
	}
	// 2. A snapshot. A replica's data is its source's, which has its own.
	if r.ReplicaOf == "" {
		keep := r
		keep.BackupRetentionDays = max(r.BackupRetentionDays, patchSnapshotDays)
		if _, err := m.snapshot(ctx, keep, "automated", false, "Before the patch to "+buildLabel(r.Engine, next, r.version()), false); err != nil {
			return fail(502, "The patch did not start: the snapshot before it failed, and nothing changed. "+describe(err))
		}
	}
	// 3. A restart on the new build, with the settings it runs now.
	patched := r
	patched.Image = &next
	if err := m.save(patched); err != nil {
		return err
	}
	run := patched.asRunning()
	if err := m.start(ctx, &run); err != nil {
		return m.unpatch(ctx, r, err)
	}
	patched.Layout = run.Layout
	if err := m.save(patched); err != nil {
		return err
	}
	m.dropBuild(ctx, r)
	if auto {
		detail := "Applied in its maintenance window."
		if r.ReplicaOf == "" {
			detail += " The snapshot from just before is kept for " + countLabel(max(r.BackupRetentionDays, patchSnapshotDays), "day") + "."
		}
		m.notify(alert{Category: categoryMaintenance, Severity: "info", Database: r.Name,
			Title: fmt.Sprintf("%s: patched to %s", r.Name, buildLabel(r.Engine, next, r.version())), Detail: detail})
	}
	return nil
}

// Put the previous build back after a patch that did not start.
func (m *manager) unpatch(ctx context.Context, previous record, cause error) error {
	detail := describe(cause)
	var p *problem
	if !errors.As(cause, &p) {
		detail = cause.Error() // Docker's errors, with passwords already redacted
	}
	if err := m.save(previous); err != nil {
		return fail(502, "The new build did not start, and the previous one could not be saved. "+detail)
	}
	run := previous.asRunning()
	if err := m.start(ctx, &run); err != nil {
		return fail(502, fmt.Sprintf("The new build did not start, and %s did not start again on its previous build. Its data is intact; start it from the console. %s", previous.Name, detail))
	}
	if run.Layout != previous.Layout {
		previous.Layout = run.Layout
		m.save(previous)
	}
	return fail(502, fmt.Sprintf("The new build did not start, so %s runs its previous build again. %s", previous.Name, detail))
}

// Remove a build no database on its server runs any more, unless something
// else names it: a tag someone pulled for something else, or the same build
// from another repository. Removing the build would remove those names too.
// Docker refuses while a container still uses it, which is fine.
func (m *manager) dropBuild(ctx context.Context, old record) {
	if old.Image == nil {
		return
	}
	records, err := m.records()
	if err != nil {
		return
	}
	for _, r := range records {
		if sameServer(r.Server, old.Server) && r.Image != nil && r.Image.Digest == old.Image.Digest {
			return
		}
	}
	repo := imageRepo(old.imageTag())
	// By its name, or by its ID once a newer download took the name, as in
	// Docker's containerd image store, whose image IDs are these digests.
	for _, ref := range []string{repo + "@" + old.Image.Digest, old.Image.Digest} {
		var out bytes.Buffer
		if m.on(old).run(ctx, nil, nil, &out, "image", "inspect", "--format", imageNames, ref) != nil {
			continue
		}
		var names struct{ Tags, Digests []string }
		if json.Unmarshal(bytes.TrimSpace(out.Bytes()), &names) != nil {
			return
		}
		// The containerd image store lists names by digest with the tags.
		for _, name := range slices.Concat(names.Tags, names.Digests) {
			if name, _, byDigest := strings.Cut(name, "@"); !byDigest || shortRepo(name) != repo {
				return
			}
		}
		m.on(old).run(ctx, nil, nil, io.Discard, "image", "rm", ref)
		return
	}
}

const imageNames = `{"tags":{{json .RepoTags}},"digests":{{json .RepoDigests}}}`

func patchAttempt(r record) string { return "patch:" + r.Project }

// Claim the databases with automatic patching whose maintenance window is
// open and which have a patch. Each window gets one attempt; a busy database
// is retried. A replica whose source is due goes with its source.
func (m *manager) duePatches(ctx context.Context, now time.Time) []string {
	records, err := m.records()
	if err != nil {
		log.Printf("automatic patches: %v", err)
		return nil
	}
	f := m.patchData()
	type candidate struct {
		r      record
		opened time.Time
	}
	var candidates []candidate
	due := make(map[string]bool)
	for _, r := range records {
		if !r.AutoPatch || r.PendingRestore {
			continue
		}
		if _, _, ok := f.patchFor(r); !ok {
			continue
		}
		if opened, open := maintenanceWindow(r.MaintenanceWindow, now); open {
			candidates = append(candidates, candidate{r, opened})
			due[r.Name] = true
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	states, err := m.states(ctx)
	if err != nil {
		log.Printf("automatic patches: cannot read database status: %v", err)
		return nil
	}
	var names []string
	for _, c := range candidates {
		if states[c.r.Project] != "running" || c.r.ReplicaOf != "" && due[c.r.ReplicaOf] {
			continue
		}
		key := patchAttempt(c.r)
		m.mu.Lock()
		if !m.busy[c.r.Name] && !m.updating && !m.attempts[key].Equal(c.opened) {
			m.attempts[key] = c.opened
			names = append(names, c.r.Name)
		}
		m.mu.Unlock()
	}
	return names
}

func (m *manager) automatedPatch(ctx context.Context, name string) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Hour)
	defer cancel()
	err := m.applyPatch(ctx, name, true)
	if errors.Is(err, errBusy) {
		if r, err := m.record(name); err == nil {
			m.mu.Lock()
			delete(m.attempts, patchAttempt(r)) // another operation started first; try again next minute
			m.mu.Unlock()
		}
		return
	}
	if err != nil {
		log.Printf("automatic patch of %s: %v", name, err)
	}
}

// ---------- API

type patchDatabase struct {
	Name      string      `json:"name"`
	Build     *imageBuild `json:"build,omitempty"`
	Patch     *patchInfo  `json:"patch,omitempty"`
	AutoPatch bool        `json:"autoPatch"`
}

type patchImage struct {
	Image     string          `json:"image"`
	Engine    string          `json:"engine"`
	Title     string          `json:"title"` // the engine's name, such as PostgreSQL
	Latest    *imageBuild     `json:"latest,omitempty"`
	Databases []patchDatabase `json:"databases"`
}

type patchServerView struct {
	ID        string       `json:"id"`
	Name      string       `json:"name"`
	CheckedAt *time.Time   `json:"checkedAt,omitempty"`
	Error     string       `json:"error,omitempty"`
	Images    []patchImage `json:"images"`
}

type patchesView struct {
	Checking bool              `json:"checking"`
	Servers  []patchServerView `json:"servers"`
}

func (m *manager) patchesView() (patchesView, error) {
	records, err := m.records()
	if err != nil {
		return patchesView{}, err
	}
	f := m.patchData()
	m.patches.mu.Lock()
	v := patchesView{Checking: m.patches.checking, Servers: []patchServerView{}}
	m.patches.mu.Unlock()
	now := time.Now().UTC()
	for _, s := range m.serverList() {
		sv := patchServerView{ID: s.ID, Name: s.Name, Images: []patchImage{}}
		found := f.Servers[s.ID]
		if found != nil {
			at := found.CheckedAt
			sv.CheckedAt, sv.Error = &at, found.Error
		}
		images := make(map[string]*patchImage)
		for _, r := range records {
			if serverKey(r.Server) != s.ID {
				continue
			}
			tag := r.imageTag()
			img := images[tag]
			if img == nil {
				img = &patchImage{Image: tag, Engine: r.Engine, Title: engines[r.Engine].title, Databases: []patchDatabase{}}
				if found != nil {
					if b, ok := found.Latest[tag]; ok {
						img.Latest = &b
					}
				}
				images[tag] = img
			}
			img.Databases = append(img.Databases, patchDatabase{Name: r.Name, Build: r.Image, Patch: f.info(r, now), AutoPatch: r.AutoPatch})
		}
		for _, tag := range slices.Sorted(maps.Keys(images)) {
			sv.Images = append(sv.Images, *images[tag])
		}
		v.Servers = append(v.Servers, sv)
	}
	return v, nil
}

func patchRoutes(add func(string, int, endpoint), m *manager) {
	add("GET /api/patches", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		x, err := m.reachOf(r.Context())
		if err != nil {
			return err
		}
		v, err := m.patchesView()
		if err != nil {
			return err
		}
		x.patches(&v)
		sendJSON(w, 200, v)
		return nil
	})
	// The check downloads images, which can take minutes: it runs on, and
	// GET /api/patches says when it is done.
	add("POST /api/patches/check", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		if due := m.claimPatchCheck(time.Now().UTC(), true); due != nil {
			go m.runPatchCheck(m.backgroundContext(), due)
		}
		v, err := m.patchesView()
		if err != nil {
			return err
		}
		sendJSON(w, 202, v)
		return nil
	})
	add("POST /api/instances/{name}/patch", roleOperator, func(w http.ResponseWriter, r *http.Request) error {
		if err := m.applyPatch(r.Context(), r.PathValue("name"), false); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}
