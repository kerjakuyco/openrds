package main

// Room for capped databases while they run: a larger limit applies without a
// restart, and storage autoscaling raises the limit by itself when the data
// nearly fills it, up to a maximum, as RDS does. Making a limit smaller
// still needs the database stopped; see resizeDisk.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"
)

const (
	// Storage autoscaling grows a limit when this much of it is in use...
	autoscaleAt = 90.0
	// ...and tries again for the same database after this long.
	autoscaleEvery = 5 * time.Minute
	// After a failed try, such as a full disk, it waits longer.
	autoscaleBackoff = time.Hour
)

func checkAutoscale(s instanceSpec) error {
	switch {
	case s.AutoscaleMaxGiB == 0:
		return nil
	case s.AutoscaleMaxGiB < 0 || s.AutoscaleMaxGiB > maxDiskGiB:
		return fail(400, fmt.Sprintf("The autoscaling maximum can be at most %d GiB.", maxDiskGiB))
	case s.DiskGiB == 0:
		return fail(400, "Set a storage limit first. Without one, the database can already use the whole disk.")
	case s.AutoscaleMaxGiB < s.DiskGiB:
		return fail(400, fmt.Sprintf("The autoscaling maximum must be at least the %d GiB limit.", s.DiskGiB))
	}
	return nil
}

// The limit autoscaling grows to: a tenth more and at least 1 GiB, and
// enough to leave a fifth free, but not past the maximum.
func autoscaleTarget(current int, used int64, maxGiB int) int {
	step := max((current+9)/10, 1)
	room := int((used*5/4 + 1<<30 - 1) >> 30)
	return min(max(current+step, room), maxGiB)
}

// A larger limit must fit on the disk that holds the image: the image file
// fills as the database writes.
func (m *manager) checkGrowRoom(ctx context.Context, r record, gib int) error {
	free, ok := m.diskFree(ctx, r.Server, r.Disk)
	if !ok {
		return nil // not known yet; Docker's own errors still stop a full disk
	}
	if need := int64(gib-r.DiskGiB) << 30; need > free {
		return fail(409, fmt.Sprintf("%s has %s free, not enough to grow the limit by %d GiB. Add a disk or grow one first.",
			diskLabel(m.diskName(r.Disk)), sizeLabel(uint64(max(free, 0))), gib-r.DiskGiB))
	}
	return nil
}

// Grow a running capped database's limit without a restart.
func (m *manager) growOnline(ctx context.Context, r *record, gib int, action string) (err error) {
	if err := m.checkGrowRoom(ctx, *r, gib); err != nil {
		return err
	}
	finish := m.trackDetail(ctx, r.Name, action, fmt.Sprintf("%d GiB → %d GiB", r.DiskGiB, gib))
	defer func() { finish(err) }()
	if err := m.diskHelper(ctx, "grow-image", *r, gib, "type=volume,src="+r.dataVolume()+",dst=/data"); err != nil {
		return fail(502, "The storage limit did not grow. "+err.Error())
	}
	r.DiskGiB = gib
	if r.AutoscaleMaxGiB > 0 && gib > r.AutoscaleMaxGiB {
		r.AutoscaleMaxGiB = gib
	}
	return m.save(*r)
}

// Grow the limits of running databases with storage autoscaling that are
// nearly full, from their latest disk readings.
func (m *manager) autoscaleStorage(ctx context.Context, now time.Time) {
	records, err := m.records()
	if err != nil {
		return
	}
	type due struct {
		name   string
		target int
		used   float64
	}
	var list []due
	for _, r := range records {
		if r.AutoscaleMaxGiB <= r.DiskGiB || r.DiskGiB == 0 || r.PendingRestore {
			continue
		}
		p := m.history.latest(r.Project, now)
		if p == nil || p.DiskSize <= 0 {
			continue
		}
		used := float64(p.DiskUsed) / float64(p.DiskSize) * 100
		m.mu.Lock()
		wait := m.autoscaled[r.Project]
		m.mu.Unlock()
		if used < autoscaleAt || now.Before(wait) {
			continue
		}
		list = append(list, due{r.Name, autoscaleTarget(r.DiskGiB, p.DiskUsed, r.AutoscaleMaxGiB), used})
	}
	for _, d := range list {
		go m.autoscaleOne(ctx, d.name, d.target, d.used)
	}
}

func (m *manager) autoscaleOne(ctx context.Context, name string, target int, used float64) {
	r, release, err := m.begin(name, nil, false)
	if err != nil {
		return // busy: the next round tries again
	}
	defer release()
	if target <= r.DiskGiB || r.AutoscaleMaxGiB < target {
		return
	}
	if states, err := m.states(ctx); err != nil || states[r.Project] != "running" {
		return
	}
	next := time.Now().Add(autoscaleEvery)
	from := r.DiskGiB
	err = m.growOnline(ctx, &r, target, "Grow storage automatically")
	if err != nil {
		next = time.Now().Add(autoscaleBackoff)
		var p *problem
		detail := describe(err)
		if errors.As(err, &p) {
			detail = p.text
		}
		log.Printf("storage autoscaling of %s: %v", name, err)
		m.raise(ctx, event{Name: name, Action: "Storage autoscaling could not grow the limit", Result: "failed", Detail: detail},
			alert{Category: categoryDisk, Severity: "warning", Database: name, Title: name + ": storage autoscaling could not grow the limit",
				Detail: fmt.Sprintf("%.0f%% of %d GiB is in use. %s", used, from, detail), At: time.Now().UTC()})
	}
	m.mu.Lock()
	if m.autoscaled == nil {
		m.autoscaled = map[string]time.Time{}
	}
	m.autoscaled[r.Project] = next
	m.mu.Unlock()
}
