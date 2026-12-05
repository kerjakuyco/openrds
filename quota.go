package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxDiskGiB = 65536

func quotaBytes(gib int) string { return strconv.FormatInt(int64(gib)<<30, 10) }

type quotaSupport struct {
	State   string `json:"state"`
	Message string `json:"message"`
}

// What each server supports, checked at most every 10 minutes.
type quotaCache struct {
	mu      sync.Mutex
	support map[string]quotaSupport
	expires map[string]time.Time
}

func (c *quotaCache) forget(server string) {
	c.mu.Lock()
	delete(c.expires, server)
	c.mu.Unlock()
}

const diskImageVolume = "openrds_disk_images"

func diskHelperImage() string {
	return env("OPENRDS_DISK_HELPER_IMAGE", "openrds-disk-helper:local")
}

// A Docker volume has no portable size field. The workable approach is a
// fixed-size ext4 image, attached by a privileged helper and mounted by the
// ordinary local volume driver.
func (m *manager) volumeQuota(ctx context.Context, server string) quotaSupport {
	if server == "" {
		server = localServer
	}
	c := &m.quotaCache
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Now().Before(c.expires[server]) {
		return c.support[server]
	}
	probe, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	image := diskHelperImage()
	docker := m.dockerFor(server)
	var support quotaSupport
	err := docker.run(probe, nil, nil, nil, "image", "inspect", "--format", "{{.Id}}", image)
	switch {
	case err != nil && strings.Contains(err.Error(), "No such image") && server != localServer:
		support = quotaSupport{"unsupported", "The disk helper image is not on this server yet. It is copied when the server is reachable and has the console’s architecture."}
	case err != nil && strings.Contains(err.Error(), "No such image"):
		support = quotaSupport{"unsupported", "The disk helper image is not installed. Run sh install.sh on the VPS."}
	case err != nil:
		support = quotaSupport{"unknown", "Could not check disk limits: " + err.Error()}
	default:
		err = docker.run(probe, nil, nil, nil, "run", "--rm", "--privileged", "--pid=host", image, "check")
		if err != nil {
			support = quotaSupport{"unsupported", "This Docker daemon cannot attach loop devices, so a hard disk limit is unavailable. Use rootful Docker on Linux. Helper said: " + err.Error()}
		} else {
			support = quotaSupport{"supported", "A disk limit is a fixed-size ext4 Docker volume. Usable space is slightly less than the size you choose."}
		}
	}
	ttl := 10 * time.Minute
	if support.State == "unknown" {
		ttl = 30 * time.Second
	}
	if c.support == nil {
		c.support, c.expires = map[string]quotaSupport{}, map[string]time.Time{}
	}
	c.support[server], c.expires[server] = support, time.Now().Add(ttl)
	return support
}

func (m *manager) diskImagePath(ctx context.Context, r record) (string, error) {
	project := r.imageKey()
	if err := m.on(r).run(ctx, nil, nil, nil, "volume", "create", "--label", "io.openrds.disk-images=true", diskImageVolume); err != nil {
		return "", err
	}
	var out bytes.Buffer
	if err := m.on(r).run(ctx, nil, nil, &out, "volume", "inspect", "--format", "{{.Mountpoint}}", diskImageVolume); err != nil {
		return "", err
	}
	mountpoint := strings.TrimSpace(out.String())
	if mountpoint == "" || strings.Contains(mountpoint, "..") || !strings.HasSuffix(mountpoint, "/"+diskImageVolume+"/_data") {
		return "", fmt.Errorf("unexpected disk-image volume path %q", mountpoint)
	}
	return mountpoint + "/" + project + ".img", nil
}

// Where a capped database's disk image is, and how the helper mounts its
// folder: the disk-image volume on the system disk, or the images folder on
// an attached disk.
func (m *manager) diskImage(ctx context.Context, r record) (image, mount string, err error) {
	if r.Disk != "" {
		d, ok := m.disk(r.Disk)
		if !ok {
			return "", "", fmt.Errorf("disk %s of %s is not registered", r.Disk, r.Name)
		}
		return d.imagesPath() + "/" + r.imageKey() + ".img", "type=bind,src=" + d.imagesPath() + ",dst=/images", nil
	}
	image, err = m.diskImagePath(ctx, r)
	return image, "type=volume,src=" + diskImageVolume + ",dst=/images", err
}

func (m *manager) diskHelper(ctx context.Context, command string, r record, gib int, mounts ...string) error {
	image, mount, err := m.diskImage(ctx, r)
	if err != nil {
		return err
	}
	args := []string{"run", "--rm", "--privileged", "--pid=host", "--mount", mount}
	for _, extra := range mounts {
		args = append(args, "--mount", extra)
	}
	args = append(args,
		"--env", "OPENRDS_LINK="+r.imageKey(),
		"--env", "OPENRDS_BYTES="+quotaBytes(gib),
		"--env", "OPENRDS_IMAGE="+image,
		diskHelperImage(), command)
	return m.on(r).run(ctx, nil, nil, nil, args...)
}

func (m *manager) attachDisk(ctx context.Context, r record) error {
	return m.diskHelper(ctx, "attach", r, r.DiskGiB)
}

func (m *manager) detachDisk(ctx context.Context, r record) error {
	return m.diskHelper(ctx, "detach", r, r.DiskGiB)
}

// Reattach capped volumes after a daemon restart. Loop devices do not survive
// a reboot, while Docker may retry the database container before this process starts.
func (m *manager) prepareDisks(ctx context.Context) {
	records, err := m.records()
	if err != nil {
		log.Printf("preparing disk limits: %v", err)
		return
	}
	for _, r := range records {
		if r.DiskGiB == 0 && r.Disk == "" || !sameServer(r.Server, localServer) {
			continue // other servers' are attached when Docker there needs them
		}
		if err := m.prepareData(ctx, r); err != nil {
			log.Printf("the data volume of %s is not ready: %v", r.Name, err)
		}
	}
}

// Capped databases that Docker tried to start while their disk image was not
// attached yet, for example right after Docker Desktop or the server
// restarted. Docker records the failed mount and does not try again. A
// database stopped on purpose has no such error, so it stays stopped.
func (m *manager) failedMounts(ctx context.Context) []record {
	records, err := m.records()
	if err != nil {
		log.Printf("checking disk limits after a restart: %v", err)
		return nil
	}
	var failed []record
	for _, r := range records {
		if r.DiskGiB == 0 && r.Disk == "" || r.PendingRestore || !m.diskUsable(r) {
			continue
		}
		var out bytes.Buffer
		if !sameServer(r.Server, localServer) && m.recentlyDown(r.Server) {
			continue
		}
		err := m.on(r).run(ctx, nil, nil, &out, "ps", "--all", "--quiet", "--filter", "label=com.docker.compose.project="+r.Project,
			"--filter", "label=io.openrds.database=true")
		ids := strings.Fields(out.String())
		if err != nil || len(ids) != 1 { // exactly one database container
			continue
		}
		id := ids[0]
		out.Reset()
		if err := m.on(r).run(ctx, nil, nil, &out, "inspect", "--format", "{{.State.Status}}|{{.State.Error}}", id); err != nil {
			continue
		}
		state, problem, _ := strings.Cut(strings.TrimSpace(out.String()), "|")
		if state == "exited" && strings.Contains(problem, "mounting volume") {
			failed = append(failed, r)
		}
	}
	return failed
}

// Start the databases Docker could not, once their disk images are attached again.
func (m *manager) recoverDisks(ctx context.Context) {
	for _, r := range m.failedMounts(ctx) {
		current, release, err := m.begin(r.Name, nil, false)
		if err != nil {
			continue
		}
		finish := m.track(ctx, r.Name, "Start database after Docker restart")
		err = m.start(ctx, &current)
		finish(err)
		release()
		if err != nil {
			log.Printf("starting %s after a Docker restart: %v", r.Name, err)
		}
	}
}

func (m *manager) checkDiskRequest(ctx context.Context, server string, gib int) error {
	if gib == 0 {
		return nil
	}
	if gib < 0 || gib > maxDiskGiB {
		return fail(400, fmt.Sprintf("Choose a data-volume limit of 1–%d GiB, or zero for uncapped.", maxDiskGiB))
	}
	support := m.volumeQuota(ctx, server)
	switch support.State {
	case "supported":
		return nil
	case "unsupported":
		return fail(422, support.Message)
	default:
		return fail(503, support.Message)
	}
}

// Compose can reuse a pre-existing volume by name. Never adopt an uncapped,
// differently placed or unrelated volume for a capped database or one on an
// attached disk.
func (m *manager) checkExistingVolume(ctx context.Context, r record) error {
	var want string
	switch {
	case r.DiskGiB > 0:
		want = "local|ext4|/dev/openrds/" + r.imageKey() + "|" + r.Project + "|data"
	case r.Disk != "":
		path, err := m.dataPath(r)
		if err != nil {
			return err
		}
		want = "local|none|" + path + "|" + r.Project + "|data"
	default:
		return nil
	}
	name := r.dataVolume()
	var out bytes.Buffer
	if err := m.on(r).run(ctx, nil, nil, &out, "volume", "ls", "--quiet", "--filter", "name=^"+name+"$"); err != nil {
		return err
	}
	if strings.TrimSpace(out.String()) == "" {
		return nil // the quota overlay will create it
	}
	out.Reset()
	format := `{{.Driver}}|{{index .Options "type"}}|{{index .Options "device"}}|{{index .Labels "com.docker.compose.project"}}|{{index .Labels "com.docker.compose.volume"}}`
	if err := m.on(r).run(ctx, nil, nil, &out, "volume", "inspect", "--format", format, name); err != nil {
		return err
	}
	if strings.TrimSpace(out.String()) != want {
		return fmt.Errorf("existing volume %s does not match this database’s data volume; it was left intact", name)
	}
	return nil
}

// Measure only on request. A recursive scan on every metrics poll would be
// expensive for an instance with many data files.
func (m *manager) volumeUsage(ctx context.Context, name string) (int64, error) {
	r, err := m.record(name)
	if err != nil {
		return 0, err
	}
	scan, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var out bytes.Buffer
	if err := m.compose(scan, r, nil, &out, "exec", "-T", "db", "du", "-skx", r.dataMount()); err != nil {
		return 0, fail(502, "Could not measure the running database’s data volume: "+err.Error())
	}
	fields := strings.Fields(out.String())
	if len(fields) < 2 {
		return 0, fmt.Errorf("missing data volume usage")
	}
	kib, err := strconv.ParseInt(fields[0], 10, 54)
	if err != nil || kib < 0 {
		return 0, fmt.Errorf("invalid data volume usage")
	}
	return kib * 1024, nil
}
