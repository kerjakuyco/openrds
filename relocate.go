package main

// Moving a database's data to another disk of its server: the database
// stops, its files are copied to a volume on the other disk, and it starts
// from there. It works for every engine and for replicas, and needs no memory
// for a second copy; the downtime grows with the data. A move can also wait
// for the database's maintenance window. The data keeps its key, so backups,
// archived WAL and the point-in-time recovery window carry on.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// A move waiting for the maintenance window, for the console.
type diskMove struct {
	Disk string    `json:"disk"` // "" for the system disk
	Name string    `json:"name"`
	At   time.Time `json:"at"` // when the window opens next
}

// A disk's name for people; "" for the system disk.
func (m *manager) diskName(id string) string {
	if id == "" {
		return ""
	}
	if d, ok := m.disk(id); ok {
		return d.Name
	}
	return id
}

func diskLabel(name string) string {
	if name == "" {
		return "the system disk"
	}
	return name
}

func (m *manager) pendingMove(r record, next time.Time) *diskMove {
	if r.PendingDisk == nil {
		return nil
	}
	return &diskMove{Disk: *r.PendingDisk, Name: m.diskName(*r.PendingDisk), At: next}
}

type relocateRequest struct {
	Disk string `json:"disk"` // "" for the system disk
	When string `json:"when"` // now, the default, or maintenance
}

func (m *manager) checkRelocation(r record, target string) error {
	switch {
	case r.PendingRestore:
		return fail(409, "Its restore didn’t finish.")
	case target == r.Disk:
		return fail(400, fmt.Sprintf("%s already keeps its data on %s.", r.Name, diskLabel(m.diskName(target))))
	}
	return m.checkDiskChoice(r.Server, target)
}

// Free space on a disk of a server, as last read; false when unknown.
func (m *manager) diskFree(ctx context.Context, server, id string) (int64, bool) {
	v := m.serverDisks(ctx, server, false)
	if id == "" {
		if v.System == nil {
			return 0, false
		}
		return v.System.FreeBytes, true
	}
	for _, d := range v.Disks {
		if d.ID == id && d.State == "ready" {
			return d.FreeBytes, true
		}
	}
	return 0, false
}

// How much a stopped database's data takes, read by the disk helper.
func (m *manager) storedBytes(ctx context.Context, r record) (int64, error) {
	var out bytes.Buffer
	err := m.on(r).run(ctx, nil, nil, &out, "run", "--rm", "--network=none", "--pull=never",
		"--mount", "type=volume,src="+r.dataVolume()+",dst=/from,readonly",
		"--entrypoint", "du", diskHelperImage(), "-skx", "/from")
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(out.String())
	if len(fields) < 1 {
		return 0, errors.New("missing data size")
	}
	kib, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || kib < 0 {
		return 0, errors.New("invalid data size")
	}
	return kib << 10, nil
}

// Move a database's data to another disk of its server now.
func (m *manager) relocate(ctx context.Context, name, target string) (err error) {
	r, release, err := m.begin(name, nil, false)
	if err != nil {
		return err
	}
	defer release()
	if err := m.checkRelocation(r, target); err != nil {
		return err
	}
	if target != "" && !m.diskUsable(record{instanceSpec: instanceSpec{Server: r.Server, Disk: target}}) {
		return fail(409, fmt.Sprintf("%s is not ready. See the Disks page.", m.diskName(target)))
	}
	states, err := m.states(ctx)
	if err != nil {
		return fail(503, "Cannot read database status: "+err.Error())
	}
	running := states[r.Project] == "running"
	if !running && states[r.Project] != "stopped" {
		return fail(409, fmt.Sprintf("Wait until %s is running or stopped.", r.Name))
	}
	from, to := diskLabel(m.diskName(r.Disk)), diskLabel(m.diskName(target))
	finish := m.trackDetail(ctx, name, "Move to another disk", fmt.Sprintf("from %s to %s", from, to))
	defer func() { finish(err) }()

	// Room on the other disk for the data, with a margin.
	if err := m.prepareData(ctx, r); err != nil {
		return fail(502, "The data was not moved: its current disk is not ready. "+err.Error())
	}
	var used int64
	if running {
		used, err = m.volumeUsage(ctx, r.Name)
	} else {
		used, err = m.storedBytes(ctx, r)
	}
	if err != nil {
		return fail(502, "The data was not moved: its size could not be measured. "+describe(err))
	}
	if free, ok := m.diskFree(ctx, r.Server, target); ok && free < used+used/10+1<<30 {
		return fail(409, fmt.Sprintf("%s has %s free, and %s needs about %s.", to, sizeLabel(uint64(max(free, 0))), r.Name, sizeLabel(uint64(used+used/10+1<<30))))
	}

	next := r
	next.Disk, next.PendingDisk = target, nil
	// A copy left by an earlier move that failed goes first.
	if err := m.dropData(ctx, next); err != nil {
		return fail(502, "The data was not moved: a copy left on "+to+" could not be removed. "+err.Error())
	}
	putBack := func(cause error) error {
		ctx := context.WithoutCancel(ctx)
		m.compose(ctx, next, nil, nil, "rm", "--stop", "--force", "db")
		if err := m.dropData(ctx, next); err != nil {
			log.Printf("removing the partial copy of %s on %s: %v", r.Name, to, err)
		}
		if err := m.save(r); err != nil {
			return fail(502, "The move failed and the database’s settings could not be put back: "+err.Error())
		}
		if running {
			if err := m.start(ctx, &r); err != nil {
				return fail(502, fmt.Sprintf("The move failed, and %s did not start again from %s. Its data there is intact; start it from the console. %s", r.Name, from, describe(cause)))
			}
		} else if err := m.compose(ctx, r, nil, nil, "up", "--no-start", "db"); err != nil {
			log.Printf("recreating the stopped container of %s: %v", r.Name, err)
		}
		return fail(502, fmt.Sprintf("%s was not moved and keeps its data on %s. %s", r.Name, from, describe(cause)))
	}

	// 1. The database stops.
	if running {
		if err := m.compose(ctx, r, nil, nil, "stop", "--timeout", stopWait, "db"); err != nil {
			return fail(502, fmt.Sprintf("%s was not moved: it could not be stopped. %s", r.Name, err))
		}
	}
	// 2. An empty volume on the other disk, with the container made for it.
	if err := m.prepareData(ctx, next); err != nil {
		return putBack(fmt.Errorf("the other disk is not ready: %w", err))
	}
	if err := m.compose(ctx, next, nil, nil, "up", "--no-start", "db"); err != nil {
		return putBack(err)
	}
	// 3. The files, as they are.
	if err := m.on(r).run(ctx, nil, nil, nil, "run", "--rm", "--network=none", "--pull=never",
		"--mount", "type=volume,src="+r.dataVolume()+",dst=/from,readonly",
		"--mount", "type=volume,src="+next.dataVolume()+",dst=/to",
		diskHelperImage(), "copy"); err != nil {
		return putBack(fmt.Errorf("copying the data failed: %w", err))
	}
	// 4. It runs from the other disk.
	if err := m.save(next); err != nil {
		return putBack(err)
	}
	if running {
		if err := m.start(ctx, &next); err != nil {
			return putBack(fmt.Errorf("it did not start from %s: %w", to, err))
		}
	}
	// 5. The old copy goes.
	if err := m.dropData(context.WithoutCancel(ctx), r); err != nil {
		m.note(ctx, name, "Remove the data from the previous disk", "failed", fmt.Sprintf("Its old copy on %s is still there: %s", from, err))
	}
	return nil
}

// Set a move for the database's next maintenance window, or cancel it.
func (m *manager) scheduleRelocation(ctx context.Context, name string, target *string) error {
	r, release, err := m.begin(name, nil, false)
	if err != nil {
		return err
	}
	defer release()
	if target == nil {
		if r.PendingDisk == nil {
			return fail(404, "No move to another disk is waiting.")
		}
		r.PendingDisk = nil
		if err := m.save(r); err != nil {
			return err
		}
		m.note(ctx, name, "Cancel move to another disk", "completed", "")
		return nil
	}
	if err := m.checkRelocation(r, *target); err != nil {
		return err
	}
	r.PendingDisk = target
	if err := m.save(r); err != nil {
		return err
	}
	window := r.MaintenanceWindow
	if window == "" {
		window = defaultMaintenanceWindow
	}
	m.note(ctx, name, "Move to another disk in the maintenance window", "completed",
		fmt.Sprintf("To %s, from %s UTC", diskLabel(m.diskName(*target)), nextMaintenance(window, time.Now().UTC()).Format("Mon 2 Jan 15:04")))
	return nil
}

func relocateAttempt(r record) string { return "disk:" + r.Project }

// Claim the databases whose move waits for a maintenance window that is
// open now. Each window gets one attempt; a busy database is retried.
func (m *manager) dueRelocations(now time.Time) []string {
	records, err := m.records()
	if err != nil {
		log.Printf("moves to other disks: %v", err)
		return nil
	}
	var names []string
	for _, r := range records {
		if r.PendingDisk == nil || r.PendingRestore {
			continue
		}
		opened, open := maintenanceWindow(r.MaintenanceWindow, now)
		if !open {
			continue
		}
		key := relocateAttempt(r)
		m.mu.Lock()
		if !m.busy[r.Name] && !m.updating && !m.attempts[key].Equal(opened) {
			m.attempts[key] = opened
			names = append(names, r.Name)
		}
		m.mu.Unlock()
	}
	return names
}

func (m *manager) automatedRelocation(ctx context.Context, name string) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Hour)
	defer cancel()
	r, err := m.record(name)
	if err != nil || r.PendingDisk == nil {
		return
	}
	err = m.relocate(ctx, name, *r.PendingDisk)
	if errors.Is(err, errBusy) {
		m.mu.Lock()
		delete(m.attempts, relocateAttempt(r)) // another operation started first; try again next minute
		m.mu.Unlock()
		return
	}
	if err != nil {
		log.Printf("moving %s to another disk: %v", name, err)
		m.raise(ctx, event{Name: name, Action: "Move to another disk did not finish", Result: "failed", Detail: describe(err)},
			alert{Category: categoryFailures, Severity: "warning", Database: name, Title: name + ": the move to another disk did not finish", Detail: describe(err) + " It is tried again in the next maintenance window.", At: time.Now().UTC()})
	}
}

func relocateRoutes(add func(string, int, endpoint), m *manager) {
	add("POST /api/instances/{name}/relocate", roleOperator, func(w http.ResponseWriter, r *http.Request) error {
		var req relocateRequest
		if err := decode(w, r, &req); err != nil {
			return err
		}
		name := r.PathValue("name")
		noteAudit(r.Context(), name, fmt.Sprintf("To: %s (%s)", diskLabel(m.diskName(req.Disk)), req.When))
		var err error
		switch req.When {
		case "", "now":
			err = m.relocate(r.Context(), name, req.Disk)
		case "maintenance":
			err = m.scheduleRelocation(r.Context(), name, &req.Disk)
		default:
			err = fail(400, "Move now, or in the maintenance window.")
		}
		if err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	add("DELETE /api/instances/{name}/relocate", roleOperator, func(w http.ResponseWriter, r *http.Request) error {
		if err := m.scheduleRelocation(r.Context(), r.PathValue("name"), nil); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}
