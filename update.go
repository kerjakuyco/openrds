package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Updates from the dashboard.
//
// The install is a git checkout that Docker Compose builds (install.sh). It
// follows one of two channels. On stable, the default, a version is a release:
// a tag named vX.Y.Z on the branch the checkout tracks, and the console offers
// the newest one. On main it offers every new commit on that branch. The
// channel is kept in the checkout's git config (openrds.channel), where the
// installer reads it too. An update only moves forward. Updating restarts the
// console's own container, which would end the process doing it, so the
// console starts a short-lived container from its own image instead. That
// runs `openrds update-run`: it moves the checkout forward, builds the images,
// restarts the console with Compose, and puts the old version back when the
// new one doesn't become healthy. Both read the run's progress from a file in
// the data volume.

// The commit this binary was built from, and its version's name, which
// install.sh passes to the image build: go build -ldflags "-X main.revision=<commit>
// -X main.release=<name>". The name is the release, such as v0.2.0, or between
// releases git describe's name for the commit, such as v0.2.0-3-g1a2b3c4.
var revision, release string

// What `openrds version` prints: v0.2.0 (1a2b3c4).
func versionText() string {
	switch {
	case release != "" && revision != "":
		return release + " (" + shortRevision(revision) + ")"
	case release != "":
		return release
	}
	return cmp.Or(revision, "unknown: built without OPENRDS_REVISION")
}

const (
	channelStable = "stable" // releases
	channelMain   = "main"   // every commit on the branch
)

const (
	defaultUpdateEvery = 6 * time.Hour
	updateListLimit    = 50
	updateLogLimit     = 16 << 10
	updaterGrace       = 30 * time.Second // a new updater may not show as running yet
	commitFormat       = "--format=%H%x1f%cI%x1f%s"
	imageSource        = "https://github.com/kerjakuyco/openrds" // the label on images the Dockerfile builds
)

func shortRevision(rev string) string { return rev[:min(len(rev), 7)] }

// How often to look for a new version: OPENRDS_UPDATE_CHECK_INTERVAL, or 0 for never.
func updateInterval() time.Duration {
	v := os.Getenv("OPENRDS_UPDATE_CHECK_INTERVAL")
	switch v {
	case "":
		return defaultUpdateEvery
	case "0", "off":
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 10*time.Minute {
		log.Printf("OPENRDS_UPDATE_CHECK_INTERVAL must be 0 or a duration of at least 10m; using %s", defaultUpdateEvery)
		return defaultUpdateEvery
	}
	return d
}

type commitInfo struct {
	Revision string    `json:"revision"`
	Short    string    `json:"short"`
	Name     string    `json:"name,omitempty"` // the version's name: v0.2.0, or v0.2.0-3-g1a2b3c4 between releases
	Time     time.Time `json:"time,omitzero"`
	Subject  string    `json:"subject,omitempty"`
}

// The name a person reads for a version: v0.2.0, else its short commit.
func (c commitInfo) label() string { return cmp.Or(c.Name, c.Short) }

// Commits as git log prints them with commitFormat.
func parseCommits(text string) []commitInfo {
	var list []commitInfo
	for line := range strings.Lines(text) {
		fields := strings.SplitN(strings.TrimRight(line, "\r\n"), "\x1f", 3)
		if len(fields) != 3 || fields[0] == "" {
			continue
		}
		c := commitInfo{Revision: fields[0], Short: shortRevision(fields[0]), Subject: fields[2]}
		c.Time, _ = time.Parse(time.RFC3339, fields[1])
		list = append(list, c)
	}
	return list
}

// ---------- git

// Git runs as the owner of the checkout, so the files it writes stay theirs
// and git trusts the repository. It never prompts, and hooks are off.
func runGit(ctx context.Context, dir string, out io.Writer, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir(), "LC_ALL=C",
		"GIT_TERMINAL_PROMPT=0", "GIT_SSH_COMMAND=ssh -o BatchMode=yes"}
	stderr := tailBuffer{limit: 2048}
	cmd.Stdout, cmd.Stderr = out, &stderr
	asOwner(cmd, dir)
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("git %s took too long", args[0])
		}
		if text := strings.TrimSpace(string(stderr.data)); text != "" {
			return errors.New(text)
		}
		return err
	}
	return nil
}

func gitText(ctx context.Context, dir string, args ...string) (string, error) {
	var out bytes.Buffer
	err := runGit(ctx, dir, &out, args...)
	return strings.TrimSpace(out.String()), err
}

// The line of a git error worth showing.
func gitError(err error) string {
	line, _, _ := strings.Cut(err.Error(), "\n")
	return strings.TrimPrefix(strings.TrimPrefix(line, "fatal: "), "error: ")
}

// Fetch the branch and the release tags. A checkout an older installer made
// with --depth 1 gets the rest of its history, without the files of old
// commits, so git can tell which releases come before it.
func fetchUpdates(git func(...string) (string, error)) error {
	args := []string{"fetch", "--quiet", "--tags", "--force"}
	if out, err := git("rev-parse", "--is-shallow-repository"); err == nil && out == "true" {
		args = append(args, "--unshallow", "--filter=blob:none")
	}
	_, err := git(args...)
	return err
}

// A release's numbers from its tag: v1.2.3 is 1, 2, 3. Other tags, such as
// v1.2.3-rc.1, aren't releases.
func releaseNumbers(tag string) ([3]int, bool) {
	var n [3]int
	parts := strings.Split(strings.TrimPrefix(tag, "v"), ".")
	if !strings.HasPrefix(tag, "v") || len(parts) != 3 {
		return n, false
	}
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 || p != strconv.Itoa(v) {
			return n, false
		}
		n[i] = v
	}
	return n, true
}

type releaseTag struct {
	Name   string
	Commit string
}

// The releases on a branch, newest first.
func releasesOn(git func(...string) (string, error), branch string) []releaseTag {
	out, err := git("for-each-ref", "--merged", branch, "--format=%(refname:lstrip=2)%1f%(objectname)%1f%(*objectname)", "refs/tags/v*")
	if err != nil {
		return nil
	}
	var list []releaseTag
	for line := range strings.Lines(out) {
		f := strings.Split(strings.TrimSpace(line), "\x1f")
		if len(f) != 3 {
			continue
		}
		if _, ok := releaseNumbers(f[0]); ok {
			list = append(list, releaseTag{Name: f[0], Commit: cmp.Or(f[2], f[1])}) // an annotated tag points at its commit
		}
	}
	slices.SortFunc(list, func(a, b releaseTag) int {
		x, _ := releaseNumbers(a.Name)
		y, _ := releaseNumbers(b.Name)
		return -slices.Compare(x[:], y[:])
	})
	return list
}

// A commit's version name: its release, or the newest release before it with
// how far it is past it, as git describe names it.
func describeCommit(git func(...string) (string, error), rev string) string {
	out, _ := git("describe", "--tags", "--match", "v[0-9]*", "--exclude", "v*-*", rev)
	return out
}

// Why a source folder can't update itself, or "".
func checkoutReason(dir string) string {
	if dir == "" {
		return "Updates from the dashboard need the standard install, which runs OpenRDS with Docker Compose."
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return "This copy of OpenRDS was downloaded without git, so it can’t update itself. Install git on the server, then run the install command again."
	}
	return ""
}

// The channel a checkout follows.
func updateChannel(ctx context.Context, dir string) string {
	if out, _ := gitText(ctx, dir, "config", "--get", "openrds.channel"); out == channelMain {
		return channelMain
	}
	return channelStable
}

// Where people read about a release, for a checkout of a GitHub repository.
func releaseNotesURL(git func(...string) (string, error), tag string) string {
	origin, err := git("remote", "get-url", "origin")
	if err != nil || tag == "" || !strings.HasPrefix(origin, "https://github.com/") {
		return ""
	}
	return strings.TrimSuffix(strings.TrimSuffix(origin, "/"), ".git") + "/releases/tag/" + tag
}

// ---------- checking

type updateCheck struct {
	Current   *commitInfo  // the running version, as git knows it
	Latest    *commitInfo  // the newest version on the channel: the newest release, or the newest commit on the branch
	Behind    int          // commits from Current to Latest, when Latest is newer
	Changes   []commitInfo // newest first, at most updateListLimit
	Branch    string
	Channel   string
	NotesURL  string // the newest release's notes
	Note      string // why there is nothing to update to on stable, when it isn't plain
	CheckedAt time.Time
	Error     string // the check itself failed, such as without a network
	Reason    string // why this install can't update from the dashboard
	Plan      *updatePlan
}

type updateState struct {
	checkMu sync.Mutex // one check at a time
	runMu   sync.Mutex // starting a run and settling one, which both write its progress file
	mu      sync.Mutex
	last    updateCheck
	running bool // an update runs now, by its progress file
}

// While an update runs, operations wait: the console restarts near its end.
func (m *manager) setUpdating(on bool) {
	m.mu.Lock()
	m.updating = on
	m.mu.Unlock()
	m.updates.mu.Lock()
	m.updates.running = on
	m.updates.mu.Unlock()
}

func (m *manager) checkUpdates(ctx context.Context) updateCheck {
	c := updateCheck{CheckedAt: time.Now().UTC(), Channel: channelStable}
	dir := os.Getenv("OPENRDS_SOURCE_DIR")
	if c.Reason = checkoutReason(dir); c.Reason != "" {
		return c
	}
	git := func(args ...string) (string, error) { return gitText(ctx, dir, args...) }
	c.Channel = updateChannel(ctx, dir)
	branch, err := git("rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}")
	if err != nil {
		c.Reason = "The OpenRDS folder on the server doesn’t follow a branch, so it can’t update itself."
		return c
	}
	c.Branch = branch
	if err := fetchUpdates(git); err != nil {
		c.Error = "Couldn’t reach the OpenRDS repository: " + gitError(err)
	}
	commit := func(rev string) *commitInfo {
		out, err := git("log", "-1", commitFormat, rev)
		if list := parseCommits(out); err == nil && len(list) == 1 {
			return &list[0]
		}
		return nil
	}
	base := "HEAD"
	if revision != "" {
		if _, err := git("cat-file", "-e", revision+"^{commit}"); err == nil {
			base = revision
		}
	}
	if c.Current = commit(base); c.Current != nil {
		c.Current.Name = describeCommit(git, base)
	}
	releases := releasesOn(git, "@{upstream}")
	names := map[string]string{}
	for _, r := range slices.Backward(releases) { // a commit with two releases goes by the newer
		names[r.Commit] = r.Name
	}
	target := "@{upstream}"
	if c.Channel == channelStable {
		target = ""
		if len(releases) > 0 {
			target = releases[0].Commit
			c.NotesURL = releaseNotesURL(git, releases[0].Name)
		}
	}
	if target != "" {
		if c.Latest = commit(target); c.Latest != nil {
			c.Latest.Name = cmp.Or(names[c.Latest.Revision], describeCommit(git, target))
		}
		if _, err := git("merge-base", "--is-ancestor", base, target); err == nil { // never back to an older release
			if out, err := git("rev-list", "--count", base+".."+target); err == nil {
				c.Behind, _ = strconv.Atoi(out)
			}
		}
	}
	if c.Behind > 0 {
		if out, err := git("log", commitFormat, "-n", strconv.Itoa(updateListLimit), base+".."+target); err == nil {
			c.Changes = parseCommits(out)
			for i := range c.Changes {
				c.Changes[i].Name = names[c.Changes[i].Revision]
			}
		}
	}
	switch {
	case c.Channel != channelStable || c.Behind > 0 || c.Current == nil:
	case len(releases) == 0:
		c.Note = "No release of OpenRDS has come out yet. To follow every change instead, switch to the main channel."
	case c.Latest != nil && c.Current.Revision != c.Latest.Revision:
		c.Note = "This version is newer than " + releases[0].Name + ", the newest release. OpenRDS updates again from the next release."
	}
	switch out, err := git("status", "--porcelain", "--untracked-files=no"); {
	case err != nil:
		c.Reason = "Couldn’t read the OpenRDS folder on the server: " + gitError(err)
	case out != "":
		c.Reason = "Files in the OpenRDS folder on the server were changed by hand. Undo the changes (git checkout -- .) to update from here."
	default:
		if _, err := git("merge-base", "--is-ancestor", "HEAD", "@{upstream}"); err != nil {
			c.Reason = "The OpenRDS folder on the server has commits that aren’t on " + branch + ", so update it from the command line."
		}
	}
	if plan, err := m.planUpdate(ctx); err != nil {
		c.Reason = cmp.Or(c.Reason, err.Error())
	} else {
		c.Plan = &plan
	}
	return c
}

// Check now, unless a check just finished and nothing it read changed since.
func (m *manager) refreshUpdates(ctx context.Context, force bool) {
	m.updates.checkMu.Lock()
	defer m.updates.checkMu.Unlock()
	m.updates.mu.Lock()
	fresh := time.Since(m.updates.last.CheckedAt) < 10*time.Second
	m.updates.mu.Unlock()
	if fresh && !force {
		return
	}
	// A check that a closed page started still finishes; git calls have their own limits.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	c := m.checkUpdates(ctx)
	m.updates.mu.Lock()
	m.updates.last = c
	m.updates.mu.Unlock()
}

// ---------- the plan

// What the updater needs to rebuild and restart the console as Compose runs it.
type updatePlan struct {
	Project string   `json:"project"` // the Compose project
	Dir     string   `json:"dir"`     // the checkout, by its path on the host
	Files   []string `json:"files"`   // Compose files, by their paths on the host
	Image   string   `json:"image"`   // the console's image name
	ImageID string   `json:"imageId"` // the image the console runs, to go back to
	Helpers []string `json:"helpers"` // images built along with the console
	Mounts  []string `json:"mounts"`  // for the updater: the Docker socket, the data volume, the checkout
	Env     []string `json:"env"`     // settings Compose reads, as the console runs with them
}

type containerInspect struct {
	Image  string `json:"Image"`
	Config struct {
		Image  string            `json:"Image"`
		Labels map[string]string `json:"Labels"`
		Env    []string          `json:"Env"`
	} `json:"Config"`
	HostConfig struct {
		PortBindings map[string][]struct {
			HostPort string `json:"HostPort"`
		} `json:"PortBindings"`
	} `json:"HostConfig"`
	Mounts []struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
	} `json:"Mounts"`
}

func (m *manager) planUpdate(ctx context.Context) (updatePlan, error) {
	host, _ := os.Hostname()
	var out bytes.Buffer
	if err := m.docker.run(ctx, nil, nil, &out, "container", "inspect", host); err != nil {
		return updatePlan{}, fmt.Errorf("OpenRDS can’t find its own container, so it can’t update itself: %w", err)
	}
	var found []containerInspect
	if err := json.Unmarshal(out.Bytes(), &found); err != nil || len(found) != 1 {
		return updatePlan{}, errors.New("OpenRDS can’t read its own container, so it can’t update itself.")
	}
	return planFrom(found[0], os.Getenv("OPENRDS_SOURCE_DIR"), m.dir)
}

func planFrom(c containerInspect, sourceDir, dataDir string) (updatePlan, error) {
	labels := c.Config.Labels
	p := updatePlan{Project: labels["com.docker.compose.project"], Dir: labels["com.docker.compose.project.working_dir"],
		Image: c.Config.Image, ImageID: c.Image}
	again := "Run the install command on the server once more to turn on updates from here."
	if p.Project == "" || p.Dir == "" || p.Image == "" || p.ImageID == "" {
		return p, errors.New("OpenRDS doesn’t run with Docker Compose here, so it can’t update itself.")
	}
	if !strings.HasPrefix(p.Dir, "/") {
		return p, errors.New("Update OpenRDS from the command line on this computer.")
	}
	for _, f := range strings.Split(labels["com.docker.compose.project.config_files"], ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		if rel, err := filepath.Rel(p.Dir, f); err != nil || !filepath.IsLocal(rel) {
			return p, errors.New("A Compose file is outside the OpenRDS folder, so update from the command line.")
		}
		p.Files = append(p.Files, f)
	}
	var source, socket, data bool
	for _, mt := range c.Mounts {
		switch mt.Destination {
		case sourceDir:
			// Docker Desktop shows a folder of the computer under /host_mnt.
			if mt.Type != "bind" || strings.TrimPrefix(filepath.Clean(mt.Source), "/host_mnt") != filepath.Clean(p.Dir) {
				return p, errors.New(again)
			}
			source = true
			p.Mounts = append(p.Mounts, p.Dir+":"+p.Dir) // at the same path, so Compose finds what it found on the host
		case "/var/run/docker.sock":
			socket = true
			p.Mounts = append(p.Mounts, mt.Source+":"+mt.Destination)
		case dataDir:
			data = true
			p.Mounts = append(p.Mounts, cmp.Or(mt.Name, mt.Source)+":"+mt.Destination)
		}
	}
	if !source || !socket || !data {
		return p, errors.New(again)
	}
	if b := c.HostConfig.PortBindings[listenPort()+"/tcp"]; len(b) > 0 && b[0].HostPort != "" {
		p.Env = append(p.Env, "OPENRDS_PORT="+b[0].HostPort)
	}
	for _, kv := range c.Config.Env {
		if key, _, _ := strings.Cut(kv, "="); key == "OPENRDS_METRICS_INTERVAL" || key == "OPENRDS_UPDATE_CHECK_INTERVAL" || key == "OPENRDS_PATCH_CHECK_INTERVAL" {
			p.Env = append(p.Env, kv)
		}
	}
	p.Helpers = []string{diskHelperImage(), env("OPENRDS_POOLER_IMAGE", "openrds-pooler:local")}
	return p, nil
}

// ---------- a run

// An update, as its progress file keeps it.
type updateRun struct {
	ID         string     `json:"id"`
	State      string     `json:"state"` // running, done or failed
	Step       string     `json:"step"`  // download, build, restart or rollback
	From       string     `json:"from"`
	To         string     `json:"to"`
	FromName   string     `json:"fromName,omitempty"` // the versions' names, such as v0.2.0
	ToName     string     `json:"toName,omitempty"`
	Started    time.Time  `json:"startedAt"`
	Finished   time.Time  `json:"finishedAt,omitzero"`
	Error      string     `json:"error,omitempty"`
	RolledBack bool       `json:"rolledBack,omitempty"`
	Log        string     `json:"log,omitempty"`
	By         auditEntry `json:"by"` // who started it, for the audit entry when it ends
	Audited    bool       `json:"audited,omitempty"`
	Plan       updatePlan `json:"plan"`
}

func (m *manager) runPath() string { return filepath.Join(m.dir, "update", "run.json") }

func (m *manager) loadRun() *updateRun {
	data, err := os.ReadFile(m.runPath())
	if err != nil {
		return nil
	}
	var run updateRun
	if json.Unmarshal(data, &run) != nil {
		return nil
	}
	return &run
}

var errUpdating = &problem{status: 409, text: "OpenRDS is updating. Try again in a few minutes."}

func (m *manager) startUpdate(ctx context.Context, want string) error {
	m.updates.runMu.Lock()
	defer m.updates.runMu.Unlock()
	m.updates.mu.Lock()
	c := m.updates.last
	m.updates.mu.Unlock()
	switch {
	case c.CheckedAt.IsZero():
		return fail(409, "Check for updates first.")
	case c.Reason != "":
		return fail(409, c.Reason)
	case c.Plan == nil || c.Latest == nil || c.Behind == 0:
		return fail(409, "OpenRDS is up to date.")
	case want != "" && want != c.Latest.Revision:
		return fail(409, "A newer version came out. Check again.")
	}
	if run := m.loadRun(); run != nil && run.State == "running" {
		return fail(409, "An update is already running.")
	}
	m.mu.Lock()
	switch {
	case m.updating:
		m.mu.Unlock()
		return fail(409, "An update is already running.")
	case len(m.busy) > 0 || len(m.moving) > 0:
		m.mu.Unlock()
		return fail(409, "Wait for the running operations to finish, then update.")
	}
	m.mu.Unlock()
	m.setUpdating(true)
	current := commitInfo{Revision: revision, Short: shortRevision(revision), Name: release}
	if c.Current != nil && (revision == "" || c.Current.Revision == revision) {
		current = *c.Current
	}
	noteAudit(ctx, "OpenRDS", current.label()+" → "+c.Latest.label())
	run := updateRun{ID: randomHex(8), State: "running", Step: "download", From: current.Revision, To: c.Latest.Revision,
		FromName: current.Name, ToName: c.Latest.Name, Started: time.Now().UTC(), By: auditFrom(ctx, "", "", "", ""), Plan: *c.Plan}
	err := os.MkdirAll(filepath.Dir(m.runPath()), 0700)
	if err == nil {
		err = writeJSON(m.runPath(), run)
	}
	if err == nil {
		if err = m.startUpdater(ctx, run.Plan); err != nil {
			// The request's own audit entry records the failure.
			run.State, run.Error, run.Finished, run.Audited = "failed", "Couldn’t start the update: "+err.Error(), time.Now().UTC(), true
			writeJSON(m.runPath(), run)
			err = fail(500, run.Error)
		}
	}
	if err != nil {
		m.setUpdating(false)
	}
	return err
}

func updaterName(project string) string { return project + "-update" }

// The updater runs from the image the console runs, with what the console has:
// the Docker socket, the data volume, and the checkout at its path on the host.
func (m *manager) startUpdater(ctx context.Context, p updatePlan) error {
	name := updaterName(p.Project)
	m.docker.run(ctx, nil, nil, io.Discard, "container", "rm", name) // one left from a run that ended badly; a running one stays
	args := []string{"run", "--detach", "--rm", "--name", name, "--label", "org.openrds.role=update",
		"--env", "OPENRDS_DATA_DIR=" + m.dir}
	for _, v := range p.Mounts {
		args = append(args, "--volume", v)
	}
	return m.docker.run(ctx, nil, nil, io.Discard, append(args, p.ImageID, "update-run")...)
}

func (m *manager) updaterRunning(ctx context.Context, project string) bool {
	var out bytes.Buffer
	err := m.docker.run(ctx, nil, nil, &out, "container", "inspect", "--format", "{{.State.Running}}", updaterName(project))
	return err == nil && strings.TrimSpace(out.String()) == "true"
}

// Follow the update that runs: notice an updater that stopped before it
// finished, and record in the audit log how the update ended. Whether it
// still runs.
func (m *manager) settleRun(ctx context.Context) bool {
	m.updates.runMu.Lock()
	defer m.updates.runMu.Unlock()
	run := m.loadRun()
	running := run != nil && run.State == "running" &&
		(time.Since(run.Started) < updaterGrace || m.updaterRunning(ctx, run.Plan.Project))
	m.setUpdating(running)
	if run == nil || running || run.Audited {
		return running
	}
	if run.State == "running" {
		run.Finished = time.Now().UTC()
		if revision != "" && revision == run.To {
			run.State = "done" // the new console runs; the updater ended before it said so
		} else {
			run.State, run.Error = "failed", "The update stopped before it finished."
		}
	}
	e := run.By
	e.At, e.Prev, e.Status, e.Request = time.Time{}, "", 0, ""
	e.Action, e.Target = "Finish OpenRDS update", "OpenRDS"
	if run.State == "done" {
		e.Result, e.Detail = "success", "Now on "+cmp.Or(run.ToName, shortRevision(run.To))+"."
	} else {
		e.Result, e.Detail = "failure", run.Error
	}
	m.audit.add(e)
	run.Audited = true
	if err := writeJSON(m.runPath(), run); err != nil {
		log.Printf("updates: %v", err)
	}
	m.updates.mu.Lock()
	m.updates.last.CheckedAt = time.Time{} // what is new changed; look again
	m.updates.mu.Unlock()
	return false
}

// Look for new versions now and then, and follow an update that runs.
func (m *manager) watchUpdates(ctx context.Context) {
	every := updateInterval()
	var next time.Time
	for {
		wait := time.Minute
		if m.settleRun(ctx) {
			wait = 3 * time.Second
		}
		m.updates.mu.Lock()
		unchecked := m.updates.last.CheckedAt.IsZero()
		m.updates.mu.Unlock()
		if every > 0 && (unchecked || !time.Now().Before(next)) {
			m.refreshUpdates(ctx, false)
			next = time.Now().Add(every)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// ---------- the API

type updateRunView struct {
	State      string    `json:"state"`
	Step       string    `json:"step"`
	From       string    `json:"from"`
	To         string    `json:"to"`
	FromName   string    `json:"fromName,omitempty"`
	ToName     string    `json:"toName,omitempty"`
	By         string    `json:"by,omitempty"`
	Started    time.Time `json:"startedAt"`
	Finished   time.Time `json:"finishedAt,omitzero"`
	Error      string    `json:"error,omitempty"`
	RolledBack bool      `json:"rolledBack,omitempty"`
	Log        string    `json:"log,omitempty"`
}

type updateView struct {
	Version   commitInfo     `json:"version"`
	Latest    *commitInfo    `json:"latest,omitempty"`
	Behind    int            `json:"behind"`
	Changes   []commitInfo   `json:"changes"`
	Branch    string         `json:"branch,omitempty"`
	Channel   string         `json:"channel"`
	NotesURL  string         `json:"notesUrl,omitempty"`
	Note      string         `json:"note,omitempty"`
	CheckedAt time.Time      `json:"checkedAt,omitzero"`
	Error     string         `json:"checkError,omitempty"`
	Available bool           `json:"available"` // Update now works
	Reason    string         `json:"reason,omitempty"`
	Run       *updateRunView `json:"run,omitempty"` // the update running now, or the last one
}

func (m *manager) updateView() updateView {
	m.updates.mu.Lock()
	c := m.updates.last
	m.updates.mu.Unlock()
	v := updateView{Version: commitInfo{Revision: revision, Short: shortRevision(revision), Name: release}, Latest: c.Latest,
		Behind: c.Behind, Changes: c.Changes, Branch: c.Branch, Channel: cmp.Or(c.Channel, channelStable), NotesURL: c.NotesURL,
		Note: c.Note, CheckedAt: c.CheckedAt, Error: c.Error, Reason: c.Reason}
	if v.Changes == nil {
		v.Changes = []commitInfo{}
	}
	if c.Current != nil && (revision == "" || c.Current.Revision == revision) {
		v.Version = *c.Current
		v.Version.Name = cmp.Or(v.Version.Name, release)
	}
	if run := m.loadRun(); run != nil {
		v.Run = &updateRunView{State: run.State, Step: run.Step, From: run.From, To: run.To, FromName: run.FromName, ToName: run.ToName, By: run.By.Actor,
			Started: run.Started, Finished: run.Finished, Error: run.Error, RolledBack: run.RolledBack, Log: run.Log}
	}
	v.Available = !c.CheckedAt.IsZero() && c.Reason == "" && c.Plan != nil && c.Behind > 0 && (v.Run == nil || v.Run.State != "running")
	return v
}

// For the dashboard and the sidebar, in the host summary.
type updateSummary struct {
	Behind  int    `json:"behind,omitempty"`
	Version string `json:"version,omitempty"` // the release to update to
	Running bool   `json:"running,omitempty"`
}

func (m *manager) updateSummary() *updateSummary {
	m.updates.mu.Lock()
	defer m.updates.mu.Unlock()
	c := m.updates.last
	if c.Behind == 0 && !m.updates.running {
		return nil
	}
	s := &updateSummary{Behind: c.Behind, Running: m.updates.running}
	if c.Behind > 0 && c.Channel == channelStable && c.Latest != nil {
		s.Version = c.Latest.Name
	}
	return s
}

// Switch the channel the install follows, and look again at once.
func (m *manager) setUpdateChannel(ctx context.Context, channel string) error {
	if channel != channelStable && channel != channelMain {
		return fail(400, "The channel is stable or main.")
	}
	dir := os.Getenv("OPENRDS_SOURCE_DIR")
	if reason := checkoutReason(dir); reason != "" {
		return fail(409, reason)
	}
	m.updates.mu.Lock()
	running := m.updates.running
	m.updates.mu.Unlock()
	if running {
		return fail(409, "An update is running. Change the channel when it’s done.")
	}
	if was := updateChannel(ctx, dir); was != channel {
		noteAudit(ctx, "OpenRDS", was+" → "+channel)
	}
	if _, err := gitText(ctx, dir, "config", "openrds.channel", channel); err != nil {
		return fail(500, "Couldn’t save the channel: "+gitError(err))
	}
	m.refreshUpdates(ctx, true)
	return nil
}

func updateRoutes(add func(string, int, endpoint), m *manager) {
	add("GET /api/update", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		if r.URL.Query().Get("check") == "1" {
			m.refreshUpdates(r.Context(), false)
		}
		sendJSON(w, 200, m.updateView())
		return nil
	})
	add("POST /api/update", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Revision string `json:"revision"`
		}
		if err := decode(w, r, &req); err != nil {
			return err
		}
		if err := m.startUpdate(r.Context(), req.Revision); err != nil {
			return err
		}
		sendJSON(w, 202, m.updateView())
		return nil
	})
	add("PUT /api/update/channel", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Channel string `json:"channel"`
		}
		if err := decode(w, r, &req); err != nil {
			return err
		}
		if err := m.setUpdateChannel(r.Context(), req.Channel); err != nil {
			return err
		}
		sendJSON(w, 200, m.updateView())
		return nil
	})
}

// ---------- the updater: openrds update-run

type updater struct {
	path   string
	docker func(ctx context.Context, env []string, out io.Writer, args ...string) error
	mu     sync.Mutex // run and log
	run    updateRun
	log    tailBuffer
	saveMu sync.Mutex
}

func (u *updater) Write(p []byte) (int, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.log.Write(p)
}

func (u *updater) save() {
	u.saveMu.Lock()
	defer u.saveMu.Unlock()
	u.mu.Lock()
	u.run.Log = string(u.log.data)
	data, err := json.Marshal(u.run)
	u.mu.Unlock()
	if err == nil {
		err = writeFile(u.path, data)
	}
	if err != nil {
		log.Printf("saving update progress: %v", err)
	}
}

func (u *updater) step(name string) {
	u.mu.Lock()
	u.run.Step = name
	u.mu.Unlock()
	u.save()
}

func (u *updater) execute(ctx context.Context) {
	stop, saved := make(chan struct{}), make(chan struct{})
	go func() { // the page shows the log as it grows
		defer close(saved)
		tick := time.NewTicker(3 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				u.save()
			}
		}
	}()
	err := u.update(ctx)
	close(stop)
	<-saved
	u.mu.Lock()
	u.run.Finished = time.Now().UTC()
	if err != nil {
		u.run.State, u.run.Error = "failed", err.Error()
		fmt.Fprintln(&u.log, err)
	} else {
		u.run.State = "done"
	}
	u.mu.Unlock()
	u.save()
}

func (u *updater) update(ctx context.Context) error {
	p := u.run.Plan
	git := func(args ...string) (string, error) {
		fmt.Fprintf(u, "$ git %s\n", strings.Join(args, " "))
		var out bytes.Buffer
		err := runGit(ctx, p.Dir, &out, args...)
		u.Write(out.Bytes())
		if err != nil {
			fmt.Fprintln(u, err)
		}
		return strings.TrimSpace(out.String()), err
	}
	u.step("download")
	if out, err := git("status", "--porcelain", "--untracked-files=no"); err != nil {
		return fmt.Errorf("Couldn’t read the OpenRDS folder on the server: %s", gitError(err))
	} else if out != "" {
		return errors.New("Files in the OpenRDS folder on the server were changed by hand. Undo the changes, then try again.")
	}
	head, err := git("rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("Couldn’t read the OpenRDS folder on the server: %s", gitError(err))
	}
	if err := fetchUpdates(git); err != nil {
		return fmt.Errorf("Couldn’t download the new version: %s", gitError(err))
	}
	if _, err := git("merge-base", "--is-ancestor", u.run.To, "@{upstream}"); err != nil {
		return errors.New("That version isn’t on the branch anymore. Check again.")
	}
	if _, err := git("merge", "--ff-only", "--quiet", u.run.To); err != nil {
		return fmt.Errorf("Couldn’t move the OpenRDS folder forward: %s", gitError(err))
	}
	if now, err := git("rev-parse", "HEAD"); err == nil {
		name := describeCommit(func(args ...string) (string, error) { return gitText(ctx, p.Dir, args...) }, now)
		u.mu.Lock()
		u.run.To, u.run.ToName = now, name
		u.mu.Unlock()
	}
	stay := cmp.Or(u.run.FromName, shortRevision(cmp.Or(u.run.From, head)))
	back := func() { // the folder and the images as they were
		git("reset", "--hard", "--quiet", head)
		u.restoreImages(ctx)
	}

	u.step("build")
	if err := u.keepImages(ctx); err != nil {
		git("reset", "--hard", "--quiet", head)
		return fmt.Errorf("Couldn’t keep the current version to go back to: %v", err)
	}
	if err := u.compose(ctx, "--profile", "helper", "build"); err != nil {
		back()
		return fmt.Errorf("The new version didn’t build, so OpenRDS stays on %s.", stay)
	}

	u.step("restart")
	if err := u.compose(ctx, "up", "--detach", "--wait", "--wait-timeout", "300"); err != nil {
		u.step("rollback")
		back()
		if err := u.compose(ctx, "up", "--detach", "--wait", "--wait-timeout", "300"); err != nil {
			return errors.New("The new version didn’t start, and neither did the old one. Run the install command on the server.")
		}
		u.mu.Lock()
		u.run.RolledBack = true
		u.mu.Unlock()
		return fmt.Errorf("The new version didn’t start, so OpenRDS went back to %s.", stay)
	}
	u.cleanup(ctx)
	return nil
}

func (u *updater) compose(ctx context.Context, args ...string) error {
	p := u.run.Plan
	full := []string{"compose", "--project-name", p.Project, "--project-directory", p.Dir}
	for _, f := range p.Files {
		full = append(full, "--file", f)
	}
	u.mu.Lock()
	vars := append([]string{"OPENRDS_REVISION=" + u.run.To, "OPENRDS_VERSION=" + u.run.ToName, "BUILDKIT_PROGRESS=plain"}, p.Env...)
	u.mu.Unlock()
	fmt.Fprintf(u, "$ docker compose %s\n", strings.Join(args, " "))
	err := u.docker(ctx, vars, u, append(full, args...)...)
	if err != nil {
		fmt.Fprintln(u, err)
	}
	return err
}

// The image name with the tag "rollback": openrds-pooler:local → openrds-pooler:rollback.
func rollbackTag(image string) string {
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		image = image[:i]
	}
	return image + ":rollback"
}

// Tag the images in use now, so a failed update can put them back.
func (u *updater) keepImages(ctx context.Context) error {
	p := u.run.Plan
	if err := u.docker(ctx, nil, u, "image", "tag", p.ImageID, rollbackTag(p.Image)); err != nil {
		return err
	}
	for _, image := range p.Helpers {
		u.docker(ctx, nil, io.Discard, "image", "tag", image, rollbackTag(image)) // one never built has nothing to keep
	}
	return nil
}

func (u *updater) restoreImages(ctx context.Context) {
	p := u.run.Plan
	for _, image := range append([]string{p.Image}, p.Helpers...) {
		u.docker(ctx, nil, io.Discard, "image", "tag", rollbackTag(image), image)
	}
}

// The old helper images go, and older builds nothing uses. The console's
// previous image stays as <image>:rollback until the next update: the updater
// itself runs from it.
func (u *updater) cleanup(ctx context.Context) {
	for _, image := range u.run.Plan.Helpers {
		u.docker(ctx, nil, io.Discard, "image", "rm", rollbackTag(image))
	}
	u.docker(ctx, nil, io.Discard, "image", "prune", "--force", "--filter", "label=org.opencontainers.image.source="+imageSource)
}

// Docker with its output, both streams, in the run's log.
func dockerLogged(ctx context.Context, env []string, out io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker %s: %w", strings.Join(args[:min(len(args), 2)], " "), err)
	}
	return nil
}

func runUpdate(errOut io.Writer) int {
	path := filepath.Join(env("OPENRDS_DATA_DIR", ".openrds"), "update", "run.json")
	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintln(errOut, "No update is waiting:", err)
		return 1
	}
	u := &updater{path: path, docker: dockerLogged, log: tailBuffer{limit: updateLogLimit}}
	if err := json.Unmarshal(data, &u.run); err != nil || u.run.State != "running" {
		fmt.Fprintln(errOut, "No update is waiting.")
		return 1
	}
	u.log.Write([]byte(u.run.Log))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	u.execute(ctx)
	if u.run.State != "done" {
		fmt.Fprintln(errOut, u.run.Error)
		return 1
	}
	return 0
}
