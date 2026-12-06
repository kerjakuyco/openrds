package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A remote with three commits, and an install cloned when it had the first.
func updateRepos(t *testing.T) (remote, install string, git func(dir string, args ...string) string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	root := t.TempDir()
	git = func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=Ada", "GIT_AUTHOR_EMAIL=ada@example.com", "GIT_COMMITTER_NAME=Ada", "GIT_COMMITTER_EMAIL=ada@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commit := func(dir, message string) {
		if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte(message), 0644); err != nil {
			t.Fatal(err)
		}
		git(dir, "add", ".")
		git(dir, "commit", "--quiet", "-m", message)
		git(dir, "push", "--quiet", "origin", "HEAD:main")
	}
	remote, work := filepath.Join(root, "remote.git"), filepath.Join(root, "work")
	install = filepath.Join(root, "install")
	git(root, "init", "--quiet", "--bare", "--initial-branch=main", remote)
	git(root, "init", "--quiet", "--initial-branch=main", work)
	git(work, "remote", "add", "origin", remote)
	if err := os.WriteFile(filepath.Join(work, "compose.yaml"), []byte("name: openrds\n"), 0644); err != nil {
		t.Fatal(err)
	}
	commit(work, "✨ feat: first")
	git(root, "clone", "--quiet", "--depth", "1", "file://"+remote, install)
	commit(work, "🐛 fix: second")
	commit(work, "📝 docs: third")
	return remote, install, git
}

func consoleInspect(install, dataDir string) string {
	return fmt.Sprintf(`[{"Image":"sha256:old","Config":{"Image":"openrds-openrds",
		"Labels":{"com.docker.compose.project":"openrds","com.docker.compose.project.working_dir":%q,"com.docker.compose.project.config_files":%q},
		"Env":["OPENRDS_METRICS_INTERVAL=30s","PATH=/usr/bin"]},
		"HostConfig":{"PortBindings":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"18080"}]}},
		"Mounts":[{"Type":"bind","Source":%q,"Destination":%q},
			{"Type":"bind","Source":"/run/host-services/docker.proxy.sock","Destination":"/var/run/docker.sock"},
			{"Type":"volume","Name":"openrds_control","Source":"/var/lib/docker/volumes/openrds_control/_data","Destination":%q}]}]`,
		install, install+"/compose.yaml", install, install, dataDir)
}

func withRevision(t *testing.T, rev string) {
	old := revision
	revision = rev
	t.Cleanup(func() { revision = old })
}

func TestParseCommits(t *testing.T) {
	got := parseCommits("abc1234def\x1f2026-12-05T10:00:00+07:00\x1f✨ feat: a | b\n\nzzz\n")
	if len(got) != 1 || got[0].Short != "abc1234" || got[0].Subject != "✨ feat: a | b" || got[0].Time.UTC().Hour() != 3 {
		t.Fatalf("parsed %+v", got)
	}
	if rollbackTag("openrds-pooler:local") != "openrds-pooler:rollback" || rollbackTag("openrds-openrds") != "openrds-openrds:rollback" ||
		rollbackTag("registry:5000/team/openrds") != "registry:5000/team/openrds:rollback" {
		t.Fatal("rollback tags")
	}
}

func TestPlanFromTheConsoleContainer(t *testing.T) {
	var c []containerInspect
	if err := json.Unmarshal([]byte(consoleInspect("/home/deploy/openrds", "/var/lib/openrds")), &c); err != nil {
		t.Fatal(err)
	}
	p, err := planFrom(c[0], "/home/deploy/openrds", "/var/lib/openrds")
	if err != nil {
		t.Fatal(err)
	}
	if p.Project != "openrds" || p.Dir != "/home/deploy/openrds" || p.ImageID != "sha256:old" || p.Image != "openrds-openrds" ||
		!slices.Equal(p.Files, []string{"/home/deploy/openrds/compose.yaml"}) {
		t.Fatalf("plan %+v", p)
	}
	// The checkout at its host path, so Compose resolves "." as on the host; the socket as the console has it.
	if !slices.Equal(p.Mounts, []string{"/home/deploy/openrds:/home/deploy/openrds", "/run/host-services/docker.proxy.sock:/var/run/docker.sock",
		"openrds_control:/var/lib/openrds"}) {
		t.Fatalf("mounts %v", p.Mounts)
	}
	if !slices.Equal(p.Env, []string{"OPENRDS_PORT=18080", "OPENRDS_METRICS_INTERVAL=30s"}) {
		t.Fatalf("env %v", p.Env)
	}
	c[0].Mounts[0].Source = "/host_mnt/home/deploy/openrds" // as Docker Desktop shows it
	if again, err := planFrom(c[0], "/home/deploy/openrds", "/var/lib/openrds"); err != nil || again.Mounts[0] != "/home/deploy/openrds:/home/deploy/openrds" {
		t.Fatalf("Docker Desktop: %v %v", err, again.Mounts)
	}
	// An install from before updates: no checkout in the container.
	if _, err := planFrom(c[0], "/opt/openrds/source", "/var/lib/openrds"); err == nil || !strings.Contains(err.Error(), "install command") {
		t.Fatalf("missing checkout: %v", err)
	}
	c[0].Config.Labels["com.docker.compose.project.config_files"] = "/home/deploy/openrds/compose.yaml,/etc/openrds/override.yaml"
	if _, err := planFrom(c[0], "/home/deploy/openrds", "/var/lib/openrds"); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("outside file: %v", err)
	}
	c[0].Config.Labels["com.docker.compose.project.working_dir"] = `C:\Users\ada\openrds`
	if _, err := planFrom(c[0], "/home/deploy/openrds", "/var/lib/openrds"); err == nil || !strings.Contains(err.Error(), "command line") {
		t.Fatalf("windows path: %v", err)
	}
}

func TestCheckFindsNewVersions(t *testing.T) {
	_, install, git := updateRepos(t)
	withRevision(t, git(install, "rev-parse", "HEAD"))
	git(install, "config", "openrds.channel", "main")
	t.Setenv("OPENRDS_SOURCE_DIR", install)
	var m *manager
	m = testManager(t, func(_ context.Context, _ []string, _ io.Reader, out io.Writer, args ...string) error {
		if len(args) == 3 && args[0] == "container" && args[1] == "inspect" {
			io.WriteString(out, consoleInspect(install, m.dir))
			return nil
		}
		return errors.New("unexpected docker " + strings.Join(args, " "))
	})
	c := m.checkUpdates(context.Background())
	if c.Error != "" || c.Reason != "" || c.Plan == nil {
		t.Fatalf("check: error %q, reason %q, plan %v", c.Error, c.Reason, c.Plan)
	}
	if c.Behind != 2 || len(c.Changes) != 2 || c.Changes[0].Subject != "📝 docs: third" || c.Changes[1].Subject != "🐛 fix: second" {
		t.Fatalf("changes: %d %+v", c.Behind, c.Changes)
	}
	if c.Current == nil || c.Current.Subject != "✨ feat: first" || c.Latest == nil || c.Latest.Revision != c.Changes[0].Revision ||
		c.Branch != "origin/main" || c.Channel != "main" || c.Current.Name != "" {
		t.Fatalf("current %+v latest %+v branch %q channel %q", c.Current, c.Latest, c.Branch, c.Channel)
	}
	if shallow := git(install, "rev-parse", "--is-shallow-repository"); shallow != "false" {
		t.Fatal("the install from git clone --depth 1 still lacks its history")
	}
	m.updates.last = c
	v := m.updateView()
	if !v.Available || v.Version.Subject != "✨ feat: first" || v.Behind != 2 {
		t.Fatalf("view %+v", v)
	}

	// Hand-made changes would be lost, so the dashboard leaves them alone.
	if err := os.WriteFile(filepath.Join(install, "compose.yaml"), []byte("name: mine\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if c := m.checkUpdates(context.Background()); !strings.Contains(c.Reason, "changed by hand") || c.Behind != 2 {
		t.Fatalf("local change: %q", c.Reason)
	}
	git(install, "checkout", "--", ".")
	git(install, "checkout", "--quiet", "--detach")
	if c := m.checkUpdates(context.Background()); !strings.Contains(c.Reason, "doesn’t follow a branch") {
		t.Fatalf("detached: %q", c.Reason)
	}
	t.Setenv("OPENRDS_SOURCE_DIR", "")
	if c := m.checkUpdates(context.Background()); !strings.Contains(c.Reason, "standard install") {
		t.Fatalf("no checkout: %q", c.Reason)
	}
}

func TestReleaseTags(t *testing.T) {
	for tag, ok := range map[string]bool{"v0.1.0": true, "v12.0.3": true, "v1.2": false, "1.2.3": false, "v01.2.3": false,
		"v1.2.3-rc.1": false, "v1.2.3.4": false, "v1.-2.3": false} {
		if _, got := releaseNumbers(tag); got != ok {
			t.Errorf("%s: %v", tag, got)
		}
	}
	refs := "v0.9.0\x1faaa\x1f\nv0.10.0\x1fbbb\x1fccc\nv0.10.0-rc.1\x1fddd\x1f\nversions\x1feee\x1f\n"
	list := releasesOn(func(...string) (string, error) { return refs, nil }, "@{upstream}")
	if !slices.Equal(list, []releaseTag{{"v0.10.0", "ccc"}, {"v0.9.0", "aaa"}}) {
		t.Fatalf("releases %+v", list)
	}
	origin := func(url string) func(...string) (string, error) {
		return func(...string) (string, error) { return url, nil }
	}
	if got := releaseNotesURL(origin("https://github.com/kerjakuyco/openrds.git"), "v0.2.0"); got != "https://github.com/kerjakuyco/openrds/releases/tag/v0.2.0" {
		t.Fatalf("notes %q", got)
	}
	if got := releaseNotesURL(origin("git@example.com:team/openrds.git"), "v0.2.0"); got != "" {
		t.Fatalf("notes elsewhere %q", got)
	}
	defer func(r, v string) { revision, release = r, v }(revision, release)
	revision, release = "1a2b3c4d5e6f", "v0.2.0"
	if versionText() != "v0.2.0 (1a2b3c4)" {
		t.Fatal(versionText())
	}
	release = ""
	if versionText() != "1a2b3c4d5e6f" {
		t.Fatal(versionText())
	}
}

func TestCheckFollowsReleases(t *testing.T) {
	remote, install, git := updateRepos(t)
	first, second, third := git(install, "rev-parse", "HEAD"), git(remote, "rev-parse", "main~1"), git(remote, "rev-parse", "main")
	withRevision(t, first)
	t.Setenv("OPENRDS_SOURCE_DIR", install)
	var m *manager
	m = testManager(t, func(_ context.Context, _ []string, _ io.Reader, out io.Writer, args ...string) error {
		if len(args) == 3 && args[0] == "container" && args[1] == "inspect" {
			io.WriteString(out, consoleInspect(install, m.dir))
			return nil
		}
		return errors.New("unexpected docker " + strings.Join(args, " "))
	})

	// Stable is the default; with no release yet, there is nothing to update to.
	c := m.checkUpdates(context.Background())
	if c.Channel != "stable" || c.Behind != 0 || c.Latest != nil || !strings.Contains(c.Note, "No release") || c.Reason != "" || c.Error != "" {
		t.Fatalf("no release: %+v", c)
	}

	// v0.2.0 is the newest release: v0.10.0-rc.1 isn't a release, and v1.0.0 isn't on the branch.
	git(remote, "tag", "v0.1.0", first)
	git(remote, "tag", "--annotate", "--message", "OpenRDS v0.2.0", "v0.2.0", second)
	git(remote, "tag", "v0.10.0-rc.1", third)
	git(remote, "tag", "v1.0.0", git(remote, "commit-tree", "main^{tree}", "-p", "main", "-m", "elsewhere"))
	c = m.checkUpdates(context.Background())
	if c.Behind != 1 || c.Latest == nil || c.Latest.Revision != second || c.Latest.Name != "v0.2.0" || c.Current.Name != "v0.1.0" ||
		len(c.Changes) != 1 || c.Changes[0].Name != "v0.2.0" || c.Note != "" || c.Reason != "" {
		t.Fatalf("stable: %+v current %+v latest %+v", c, c.Current, c.Latest)
	}
	m.updates.last = c
	if v := m.updateView(); !v.Available || v.Version.Name != "v0.1.0" || v.Channel != "stable" || v.Latest.Name != "v0.2.0" {
		t.Fatalf("view %+v", v)
	}
	if s := m.updateSummary(); s == nil || s.Version != "v0.2.0" || s.Behind != 1 {
		t.Fatalf("summary %+v", s)
	}

	// Main offers every commit; the release among them keeps its name.
	git(install, "config", "openrds.channel", "main")
	c = m.checkUpdates(context.Background())
	if c.Behind != 2 || c.Latest.Revision != third || !strings.HasPrefix(c.Latest.Name, "v0.2.0-1-g") ||
		c.Changes[0].Name != "" || c.Changes[1].Name != "v0.2.0" || c.Note != "" {
		t.Fatalf("main: %+v latest %+v", c, c.Latest)
	}

	// Back on stable from a commit after the newest release: never back to an older version.
	git(install, "config", "openrds.channel", "stable")
	git(install, "merge", "--ff-only", "--quiet", "origin/main")
	withRevision(t, third)
	c = m.checkUpdates(context.Background())
	if c.Behind != 0 || c.Latest.Name != "v0.2.0" || !strings.HasPrefix(c.Current.Name, "v0.2.0-1-g") || !strings.Contains(c.Note, "newer than v0.2.0") {
		t.Fatalf("ahead: %+v current %+v", c, c.Current)
	}
}

type updateCalls struct {
	list  []string
	env   map[string][]string
	fails map[string]int // a call containing the word fails this many times
}

func (c *updateCalls) docker(_ context.Context, env []string, out io.Writer, args ...string) error {
	call := strings.Join(args, " ")
	c.list = append(c.list, call)
	if c.env == nil {
		c.env = map[string][]string{}
	}
	c.env[args[len(args)-1]] = env
	for word, n := range c.fails {
		if n > 0 && slices.Contains(args, word) {
			c.fails[word]--
			fmt.Fprintln(out, "container openrds-openrds-1 is unhealthy")
			return errors.New("exit status 1")
		}
	}
	return nil
}

func (c *updateCalls) count(word string) int {
	n := 0
	for _, call := range c.list {
		if slices.Contains(strings.Fields(call), word) {
			n++
		}
	}
	return n
}

func testUpdater(t *testing.T, install, from, to string, calls *updateCalls) *updater {
	return &updater{path: filepath.Join(t.TempDir(), "run.json"), docker: calls.docker, log: tailBuffer{limit: updateLogLimit},
		run: updateRun{ID: "test", State: "running", Step: "download", From: from, To: to, Plan: updatePlan{
			Project: "openrds", Dir: install, Files: []string{install + "/compose.yaml"}, Image: "openrds-openrds", ImageID: "sha256:old",
			Helpers: []string{"openrds-disk-helper:local", "openrds-pooler:local"}, Env: []string{"OPENRDS_PORT=18080"}}}}
}

func TestUpdaterMovesForwardBuildsAndRestarts(t *testing.T) {
	remote, install, git := updateRepos(t)
	from, to := git(install, "rev-parse", "HEAD"), git(remote, "rev-parse", "main~1")
	git(remote, "tag", "v0.2.0", to)
	calls := &updateCalls{}
	u := testUpdater(t, install, from, to, calls)
	u.execute(context.Background())
	if u.run.State != "done" || u.run.Error != "" || git(install, "rev-parse", "HEAD") != to || u.run.ToName != "v0.2.0" {
		t.Fatalf("state %s, error %q, name %q, log:\n%s", u.run.State, u.run.Error, u.run.ToName, u.log.data)
	}
	project := "compose --project-name openrds --project-directory " + install + " --file " + install + "/compose.yaml "
	want := []string{
		"image tag sha256:old openrds-openrds:rollback",
		"image tag openrds-disk-helper:local openrds-disk-helper:rollback",
		"image tag openrds-pooler:local openrds-pooler:rollback",
		project + "--profile helper build",
		project + "up --detach --wait --wait-timeout 300",
		"image rm openrds-disk-helper:rollback",
		"image rm openrds-pooler:rollback",
		"image prune --force --filter label=org.opencontainers.image.source=" + imageSource,
	}
	if !slices.Equal(calls.list, want) {
		t.Fatalf("calls:\n%s", strings.Join(calls.list, "\n"))
	}
	if env := calls.env["build"]; !slices.Contains(env, "OPENRDS_REVISION="+to) || !slices.Contains(env, "OPENRDS_VERSION=v0.2.0") ||
		!slices.Contains(env, "OPENRDS_PORT=18080") {
		t.Fatalf("build env %v", env)
	}
	var saved updateRun
	data, err := os.ReadFile(u.path)
	if err != nil || json.Unmarshal(data, &saved) != nil || saved.State != "done" || saved.Finished.IsZero() || !strings.Contains(saved.Log, "$ docker compose up") {
		t.Fatalf("progress file: %v %s", err, data)
	}
}

func TestUpdaterGoesBackWhenTheNewVersionFails(t *testing.T) {
	remote, install, git := updateRepos(t)
	from, to := git(install, "rev-parse", "HEAD"), git(remote, "rev-parse", "main")

	// It doesn't become healthy: the old images and the old folder come back.
	calls := &updateCalls{fails: map[string]int{"up": 1}}
	u := testUpdater(t, install, from, to, calls)
	u.execute(context.Background())
	if u.run.State != "failed" || !u.run.RolledBack || !strings.Contains(u.run.Error, "went back to "+from[:7]) {
		t.Fatalf("state %s, rolled back %v, error %q", u.run.State, u.run.RolledBack, u.run.Error)
	}
	if git(install, "rev-parse", "HEAD") != from || calls.count("up") != 2 || calls.count("rm") != 0 ||
		!slices.Contains(calls.list, "image tag openrds-openrds:rollback openrds-openrds") ||
		!slices.Contains(calls.list, "image tag openrds-pooler:rollback openrds-pooler:local") {
		t.Fatalf("calls:\n%s", strings.Join(calls.list, "\n"))
	}
	if !strings.Contains(string(u.log.data), "is unhealthy") {
		t.Fatalf("log:\n%s", u.log.data)
	}

	// It doesn't build: nothing restarts.
	calls = &updateCalls{fails: map[string]int{"build": 1}}
	u = testUpdater(t, install, from, to, calls)
	u.execute(context.Background())
	if u.run.State != "failed" || u.run.RolledBack || !strings.Contains(u.run.Error, "didn’t build") || calls.count("up") != 0 ||
		git(install, "rev-parse", "HEAD") != from || !slices.Contains(calls.list, "image tag openrds-openrds:rollback openrds-openrds") {
		t.Fatalf("build failure: %s %q\n%s", u.run.State, u.run.Error, strings.Join(calls.list, "\n"))
	}

	// Files changed by hand stay as they are.
	if err := os.WriteFile(filepath.Join(install, "notes.txt"), []byte("mine"), 0644); err != nil {
		t.Fatal(err)
	}
	calls = &updateCalls{}
	u = testUpdater(t, install, from, to, calls)
	u.execute(context.Background())
	if u.run.State != "failed" || !strings.Contains(u.run.Error, "changed by hand") || len(calls.list) != 0 {
		t.Fatalf("local change: %s %q %v", u.run.State, u.run.Error, calls.list)
	}
}

func TestUpdateFromTheAPI(t *testing.T) {
	updater := "stopped"
	var started []string
	m := testManager(t, func(_ context.Context, _ []string, _ io.Reader, out io.Writer, args ...string) error {
		switch {
		case args[0] == "run":
			started = args
			updater = "running"
		case len(args) > 3 && args[0] == "container" && args[1] == "inspect" && args[2] == "--format":
			if updater != "running" {
				return errors.New("no such container")
			}
			io.WriteString(out, "true\n")
		}
		return nil
	})
	a := testAuth(t, m, "test-token")
	ws := &workspace{m: m, a: a, h: handler(m, a), clock: time.Now()}
	ws.person(t, "ada", "admin")
	ws.person(t, "olga", "operator")
	admin, operator := ws.signIn(t, "ada"), ws.signIn(t, "olga")

	if code, _ := operator.do("GET", "/api/update", ""); code != 403 {
		t.Fatalf("operator read updates: %d", code)
	}
	t.Setenv("OPENRDS_SOURCE_DIR", "")
	code, body := admin.do("GET", "/api/update?check=1", "")
	if code != 200 || !strings.Contains(body, `"available":false`) || !strings.Contains(body, "standard install") || !strings.Contains(body, `"checkedAt"`) {
		t.Fatalf("check: %d %s", code, body)
	}
	if code, body := admin.do("POST", "/api/update", `{}`); code != 409 || !strings.Contains(body, "standard install") {
		t.Fatalf("update without a checkout: %d %s", code, body)
	}

	withRevision(t, "1111111aaaa")
	latest := commitInfo{Revision: "2222222bbbb", Short: "2222222", Subject: "✨ feat: more"}
	m.updates.last = updateCheck{Latest: &latest, Behind: 1, Changes: []commitInfo{latest}, CheckedAt: time.Now(),
		Plan: &updatePlan{Project: "openrds", ImageID: "sha256:old", Mounts: []string{"/srv/openrds:/srv/openrds"}}}
	m.mu.Lock()
	m.busy["orders"] = true
	m.mu.Unlock()
	if code, body := admin.do("POST", "/api/update", `{"revision":"2222222bbbb"}`); code != 409 || !strings.Contains(body, "running operations") {
		t.Fatalf("update during an operation: %d %s", code, body)
	}
	m.mu.Lock()
	delete(m.busy, "orders")
	m.mu.Unlock()
	if code, body := admin.do("POST", "/api/update", `{"revision":"3333333"}`); code != 409 || !strings.Contains(body, "newer version") {
		t.Fatalf("stale revision: %d %s", code, body)
	}
	code, body = admin.do("POST", "/api/update", `{"revision":"2222222bbbb"}`)
	if code != 202 || !strings.Contains(body, `"state":"running"`) {
		t.Fatalf("update: %d %s", code, body)
	}
	if !slices.Contains(started, "--rm") || !slices.Contains(started, "/srv/openrds:/srv/openrds") || started[len(started)-1] != "update-run" ||
		started[len(started)-2] != "sha256:old" || !slices.Contains(started, "openrds-update") {
		t.Fatalf("updater: %v", started)
	}
	if _, _, err := m.begin("orders", nil, false); err != errUpdating {
		t.Fatalf("operation during an update: %v", err)
	}
	if code, body := admin.do("POST", "/api/update", `{"revision":"2222222bbbb"}`); code != 409 || !strings.Contains(body, "already running") {
		t.Fatalf("second update: %d %s", code, body)
	}
	if !m.settleRun(context.Background()) || m.updateSummary() == nil || !m.updateSummary().Running {
		t.Fatal("the running update is not followed")
	}

	// The new console comes up; the updater says it is done.
	run := m.loadRun()
	run.State, run.Step, run.Finished = "done", "restart", time.Now()
	if err := writeJSON(m.runPath(), run); err != nil {
		t.Fatal(err)
	}
	updater = "stopped"
	withRevision(t, "2222222bbbb")
	if m.settleRun(context.Background()) {
		t.Fatal("still running")
	}
	if _, _, err := m.begin("orders", nil, false); err == errUpdating {
		t.Fatal("operations still wait after the update")
	}
	p := m.audit.query(auditQuery{page: page{limit: 10}})
	begun := slices.ContainsFunc(p.Items, func(e auditEntry) bool {
		return e.Action == "Start OpenRDS update" && e.Result == "success" && e.Target == "OpenRDS" && e.Detail == "1111111 → 2222222"
	})
	if len(p.Items) < 2 || p.Items[0].Action != "Finish OpenRDS update" || p.Items[0].Result != "success" || p.Items[0].Actor != "ada" ||
		p.Items[0].Detail != "Now on 2222222." || !begun {
		t.Fatalf("audit: %+v", p.Items[:min(3, len(p.Items))])
	}
	if !m.loadRun().Audited || !m.updates.last.CheckedAt.IsZero() {
		t.Fatal("settled run")
	}
	m.settleRun(context.Background()) // once only
	if q := m.audit.query(auditQuery{page: page{limit: 10}, words: []string{"Finish OpenRDS update"}}); q.Total != 1 {
		t.Fatalf("audited %d times", q.Total)
	}

	// An updater that vanished mid-way.
	run = m.loadRun()
	run.State, run.Audited, run.Started, run.To = "running", false, time.Now().Add(-time.Hour), "4444444"
	writeJSON(m.runPath(), run)
	m.settleRun(context.Background())
	if run := m.loadRun(); run.State != "failed" || run.Error != "The update stopped before it finished." {
		t.Fatalf("vanished: %+v", run)
	}
}

func TestUpdateChannelFromTheAPI(t *testing.T) {
	_, install, git := updateRepos(t)
	t.Setenv("OPENRDS_SOURCE_DIR", install)
	m := testManager(t, func(context.Context, []string, io.Reader, io.Writer, ...string) error {
		return errors.New("no docker here")
	})
	a := testAuth(t, m, "test-token")
	ws := &workspace{m: m, a: a, h: handler(m, a), clock: time.Now()}
	ws.person(t, "ada", "admin")
	ws.person(t, "olga", "operator")
	admin, operator := ws.signIn(t, "ada"), ws.signIn(t, "olga")

	if code, _ := operator.do("PUT", "/api/update/channel", `{"channel":"main"}`); code != 403 {
		t.Fatalf("operator: %d", code)
	}
	if code, body := admin.do("PUT", "/api/update/channel", `{"channel":"nightly"}`); code != 400 || !strings.Contains(body, "stable or main") {
		t.Fatalf("unknown channel: %d %s", code, body)
	}
	code, body := admin.do("PUT", "/api/update/channel", `{"channel":"main"}`)
	if code != 200 || !strings.Contains(body, `"channel":"main"`) || !strings.Contains(body, `"behind":2`) || git(install, "config", "openrds.channel") != "main" {
		t.Fatalf("main: %d %s", code, body)
	}
	p := m.audit.query(auditQuery{page: page{limit: 10}})
	if len(p.Items) == 0 || p.Items[0].Action != "Change update channel" || p.Items[0].Detail != "stable → main" || p.Items[0].Result != "success" {
		t.Fatalf("audit: %+v", p.Items[:min(2, len(p.Items))])
	}
	if code, body := admin.do("PUT", "/api/update/channel", `{"channel":"stable"}`); code != 200 || !strings.Contains(body, `"channel":"stable"`) ||
		!strings.Contains(body, "No release") {
		t.Fatalf("stable: %d %s", code, body)
	}
	t.Setenv("OPENRDS_SOURCE_DIR", "")
	if code, body := admin.do("PUT", "/api/update/channel", `{"channel":"main"}`); code != 409 || !strings.Contains(body, "standard install") {
		t.Fatalf("no checkout: %d %s", code, body)
	}
}
