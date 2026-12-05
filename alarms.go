package main

// Metric alarms, like CloudWatch alarms on RDS metrics. A rule watches one
// metric of the databases it applies to: it fires when the metric's average
// over a span stays above a threshold, and resolves when the average falls
// back. The readings are the ones the console already takes for its charts.
// Firing and resolving are recorded in Events and sent to the notification
// channels that receive alarms. Without a saved alarms.json the recommended
// set applies, so every database is watched from the start.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxAlarms        = 100
	maxAlarmMinutes  = 24 * 60 // the metric history covers a day
	alarmStaleAfter  = 10 * time.Minute
	alarmStateChange = 2 // evaluations in a row that must agree before an alarm fires or resolves
)

type alarmRule struct {
	ID        string            `json:"id"`
	Metric    string            `json:"metric"`
	Threshold float64           `json:"threshold"` // percent, or seconds for replica lag and long statements
	Minutes   int               `json:"minutes"`   // the span the average covers
	Severity  string            `json:"severity"`  // warning or critical
	Enabled   bool              `json:"enabled"`
	Databases []string          `json:"databases,omitempty"` // only these databases; none means every database
	Tags      map[string]string `json:"tags,omitempty"`      // only databases with all of these tags
}

type alarmConfig struct {
	Rules []alarmRule `json:"rules"`
	// The recommended alarms the file has seen: one added later appears once
	// in older files, and stays deleted when someone deletes it.
	Version int `json:"version,omitempty"`
}

// 1: disk space.
const alarmsVersion = 1

// What a metric measures in one reading of a database, and which databases have it.
type alarmMetric struct {
	label   string // as a sentence starts: "CPU", "Replica lag"
	seconds bool   // a duration rather than a percent
	applies func(r record) bool
	value   func(p point, r record) (float64, bool)
	// Watches the servers' disks rather than databases: every disk OpenRDS
	// reads, the system disks included. See diskReadings.
	disks bool
}

var alarmMetricOrder = []string{"cpu", "memory", "connections", "replicaLag", "disk", "longQuery", "diskSpace"}

var alarmMetrics = map[string]alarmMetric{
	// Percent of its CPU limit, or of the server's CPUs without one.
	"cpu": {label: "CPU", applies: func(record) bool { return true }, value: func(p point, r record) (float64, bool) {
		limit := r.runningCPUs()
		if limit <= 0 {
			limit = float64(p.Cores)
		}
		if limit <= 0 {
			return 0, false
		}
		return p.CPU / limit, true
	}},
	// Percent of its memory limit, or of the server's memory without one.
	"memory": {label: "Memory", applies: func(record) bool { return true }, value: func(p point, _ record) (float64, bool) {
		if p.Limit <= 0 {
			return 0, false
		}
		return float64(p.Memory) / float64(p.Limit) * 100, true
	}},
	// Percent of the connections the engine allows.
	"connections": {label: "Connections", applies: func(record) bool { return true }, value: func(p point, _ record) (float64, bool) {
		if p.DB == nil || p.DB.MaxConns <= 0 {
			return 0, false
		}
		return p.DB.Conns / float64(p.DB.MaxConns) * 100, true
	}},
	// Seconds a read replica is behind its source.
	"replicaLag": {label: "Replica lag", seconds: true, applies: func(r record) bool { return r.ReplicaOf != "" }, value: func(p point, _ record) (float64, bool) {
		if p.DB == nil || p.DB.Lag == nil {
			return 0, false
		}
		return *p.DB.Lag, true
	}},
	// Percent of a capped data volume in use.
	"disk": {label: "Data volume", applies: func(r record) bool { return r.DiskGiB > 0 }, value: func(p point, _ record) (float64, bool) {
		if p.DiskSize <= 0 {
			return 0, false
		}
		return float64(p.DiskUsed) / float64(p.DiskSize) * 100, true
	}},
	// Percent of a server disk in use: a system disk or an attached one.
	"diskSpace": {label: "Disk space", disks: true, applies: func(record) bool { return false }, value: func(point, record) (float64, bool) { return 0, false }},
	// Seconds the longest running statement has run.
	"longQuery": {label: "Longest statement", seconds: true, applies: func(r record) bool { return r.Engine == "postgres" || r.Engine == "mysql" },
		value: func(p point, _ record) (float64, bool) {
			if p.DB == nil || p.DB.Longest == nil {
				return 0, false
			}
			return *p.DB.Longest, true
		}},
}

// The CPU limit the running container has: a change waiting for a restart
// is not in force yet.
func (r record) runningCPUs() float64 {
	if r.Applied != nil {
		return r.Applied.CPUs
	}
	return r.CPUs
}

func recommendedAlarms() []alarmRule {
	return []alarmRule{
		{ID: "cpu", Metric: "cpu", Threshold: 90, Minutes: 10, Severity: "warning", Enabled: true},
		{ID: "memory", Metric: "memory", Threshold: 90, Minutes: 10, Severity: "warning", Enabled: true},
		{ID: "connections", Metric: "connections", Threshold: 80, Minutes: 5, Severity: "warning", Enabled: true},
		{ID: "replica-lag", Metric: "replicaLag", Threshold: 60, Minutes: 5, Severity: "warning", Enabled: true},
		{ID: "disk", Metric: "disk", Threshold: 85, Minutes: 5, Severity: "warning", Enabled: true},
		// Analytics queries can run for long on purpose, so this one starts off.
		{ID: "long-query", Metric: "longQuery", Threshold: 1800, Minutes: 1, Severity: "warning", Enabled: false},
		diskSpaceAlarm(),
	}
}

func diskSpaceAlarm() alarmRule {
	return alarmRule{ID: "disk-space", Metric: "diskSpace", Threshold: 85, Minutes: 5, Severity: "warning", Enabled: true}
}

// ---------- wording

func numberLabel(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func secondsLabel(s float64) string {
	switch {
	case s < 90:
		return fmt.Sprintf("%.0f s", s)
	case s < 90*60:
		return fmt.Sprintf("%.0f min", s/60)
	}
	return numberLabel(float64(int(s/360+0.5))/10) + " h"
}

func (m alarmMetric) format(v float64) string {
	if m.seconds {
		return secondsLabel(v)
	}
	if v < 10 {
		return fmt.Sprintf("%.1f%%", v)
	}
	return fmt.Sprintf("%.0f%%", v)
}

func (m alarmMetric) threshold(v float64) string {
	if m.seconds {
		return secondsLabel(v)
	}
	return numberLabel(v) + "%"
}

func minutesLabel(n int) string {
	if n%60 == 0 {
		return countLabel(n/60, "hour")
	}
	return countLabel(n, "minute")
}

func countLabel(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}

// The condition, as the alarm's title: "CPU above 90%".
func (a alarmRule) title() string {
	metric := alarmMetrics[a.Metric]
	switch a.Metric {
	case "connections":
		return "Connections above " + metric.threshold(a.Threshold) + " of the maximum"
	case "disk":
		return "Data volume above " + metric.threshold(a.Threshold) + " full"
	case "diskSpace":
		return "Disk above " + metric.threshold(a.Threshold) + " full"
	case "longQuery":
		return "Statement running over " + metric.threshold(a.Threshold)
	}
	return metric.label + " above " + metric.threshold(a.Threshold)
}

func (a alarmRule) resolvedTitle() string {
	metric := alarmMetrics[a.Metric]
	switch a.Metric {
	case "connections":
		return "Connections back below " + metric.threshold(a.Threshold) + " of the maximum"
	case "disk":
		return "Data volume back below " + metric.threshold(a.Threshold) + " full"
	case "diskSpace":
		return "Disk back below " + metric.threshold(a.Threshold) + " full"
	case "longQuery":
		return "No statement running over " + metric.threshold(a.Threshold)
	}
	return metric.label + " back below " + metric.threshold(a.Threshold)
}

// What a firing alarm saw, and what helps.
func (a alarmRule) detail(r record, value float64, latest *point) string {
	metric := alarmMetrics[a.Metric]
	span := "over the last " + minutesLabel(a.Minutes)
	if a.Minutes == 1 {
		span = "over the last minute"
	}
	v := metric.format(value)
	switch a.Metric {
	case "cpu":
		limit := "its limit of " + cpuLabel(r.runningCPUs())
		if r.runningCPUs() <= 0 {
			limit = "the server’s CPUs"
			if latest != nil && latest.Cores > 0 {
				limit = "the server’s " + cpuLabel(float64(latest.Cores))
			}
		}
		return fmt.Sprintf("CPU averaged %s of %s %s. Its Performance tab shows the busiest statements; a larger size gives it more CPU.", v, limit, span)
	case "memory":
		limit := "the server’s memory"
		if mib := r.runningMemory(); mib > 0 {
			limit = "its " + strconv.Itoa(mib) + " MiB limit"
		}
		return fmt.Sprintf("Memory averaged %s of %s %s. At the limit the kernel stops the server: raise the memory limit, or lower settings that use memory.", v, limit, span)
	case "connections":
		setting := "max_connections"
		if r.Engine == "valkey" {
			setting = "maxclients"
		}
		most := ""
		if latest != nil && latest.DB != nil && latest.DB.MaxConns > 0 {
			most = fmt.Sprintf(" (%d)", latest.DB.MaxConns)
		}
		return fmt.Sprintf("Connections averaged %s of the maximum%s %s. Clients are refused at the limit: close idle connections, pool them, or raise %s.", v, most, span, setting)
	case "replicaLag":
		return fmt.Sprintf("The replica averaged %s behind %s %s, so reads from it return older data.", v, r.ReplicaOf, span)
	case "disk":
		return fmt.Sprintf("The %d GiB data volume averaged %s full %s. Writes fail when it is full: grow it before then.", r.DiskGiB, v, span)
	case "longQuery":
		return fmt.Sprintf("A statement has run for about %s. Its Performance tab lists the statements running now.", v)
	}
	return ""
}

// What a disk space alarm saw, and what helps.
func diskAlarmDetail(d diskReading, value float64) string {
	free := sizeLabel(uint64(max(d.Size-d.Used, 0)))
	return fmt.Sprintf("%s is %.0f%% full: %s free of %s. Databases stop taking writes when it is full. Grow the volume at your provider, add a disk, or move databases to a disk with room.",
		d.Label, value, free, sizeLabel(uint64(d.Size)))
}

func (a alarmRule) resolvedDetail(value float64) string {
	metric := alarmMetrics[a.Metric]
	if a.Metric == "longQuery" {
		return "The long statement finished."
	}
	span := "over the last " + minutesLabel(a.Minutes)
	if a.Minutes == 1 {
		span = "over the last minute"
	}
	return fmt.Sprintf("%s averaged %s %s.", metric.label, metric.format(value), span)
}

func cpuLabel(n float64) string {
	if n == 1 {
		return "1 CPU"
	}
	return numberLabel(n) + " CPUs"
}

func (r record) runningMemory() int {
	if r.Applied != nil {
		return r.Applied.MemoryMiB
	}
	return r.MemoryMiB
}

// ---------- rules

func (m *manager) alarmsPath() string { return filepath.Join(m.dir, "alarms.json") }

func (m *manager) loadAlarms() (alarmConfig, error) {
	var cfg alarmConfig
	err := readJSON(m.alarmsPath(), &cfg)
	if errors.Is(err, os.ErrNotExist) {
		return alarmConfig{Rules: recommendedAlarms(), Version: alarmsVersion}, nil
	}
	if err == nil && cfg.Version < 1 {
		if !slices.ContainsFunc(cfg.Rules, func(r alarmRule) bool { return r.ID == "disk-space" }) && len(cfg.Rules) < maxAlarms {
			cfg.Rules = append(cfg.Rules, diskSpaceAlarm())
		}
		cfg.Version = alarmsVersion
	}
	return cfg, err
}

func (m *manager) changeAlarms(change func(*alarmConfig) error) error {
	m.alarms.cfgMu.Lock()
	defer m.alarms.cfgMu.Unlock()
	cfg, err := m.loadAlarms()
	if err != nil {
		return err
	}
	if err := change(&cfg); err != nil {
		return err
	}
	if cfg.Rules == nil {
		cfg.Rules = []alarmRule{}
	}
	return writeJSON(m.alarmsPath(), cfg)
}

// A rule in canonical form.
func checkAlarm(in alarmRule) (alarmRule, error) {
	a := in
	metric, ok := alarmMetrics[a.Metric]
	if !ok {
		return a, fail(400, "Choose a metric: cpu, memory, connections, replicaLag, disk, longQuery or diskSpace.")
	}
	if metric.seconds {
		if a.Threshold < 1 || a.Threshold > 86400 {
			return a, fail(400, "Use a threshold from 1 second to 86400 seconds (a day).")
		}
	} else if a.Threshold < 1 || a.Threshold > 100 {
		return a, fail(400, "Use a threshold from 1% to 100%.")
	}
	if a.Minutes < 1 || a.Minutes > maxAlarmMinutes {
		return a, fail(400, "Average the metric over 1 to 1440 minutes (a day).")
	}
	if metric.disks {
		a.Databases, a.Tags = nil, nil // it watches disks, every one
	}
	if a.Severity == "" {
		a.Severity = "warning"
	}
	if a.Severity != "warning" && a.Severity != "critical" {
		return a, fail(400, "Choose warning or critical.")
	}
	var names []string
	for _, n := range a.Databases {
		n = strings.TrimSpace(n)
		if !namePattern.MatchString(n) {
			return a, fail(400, fmt.Sprintf("%q is not a database name.", n))
		}
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	if len(names) > 100 {
		return a, fail(400, "Name at most 100 databases.")
	}
	slices.Sort(names)
	a.Databases = names
	if len(a.Tags) > 10 {
		return a, fail(400, "Use at most 10 tags.")
	}
	for key, value := range a.Tags {
		if !tagKeyPattern.MatchString(key) || strings.TrimSpace(key) != key || !tagValuePattern.MatchString(value) {
			return a, fail(400, "Tag keys have 1–128 characters and values up to 256: letters, digits, spaces and _ . : / = + - @.")
		}
	}
	if len(a.Tags) == 0 {
		a.Tags = nil
	}
	return a, nil
}

// Whether a rule watches this database: named, or carrying its tags.
func (a alarmRule) appliesTo(r record) bool {
	if len(a.Databases) > 0 && !slices.Contains(a.Databases, r.Name) {
		return false
	}
	for k, v := range a.Tags {
		if got, ok := r.Tags[k]; !ok || got != v {
			return false
		}
	}
	return alarmMetrics[a.Metric].applies(r)
}

func (a alarmRule) describe() string {
	text := a.title() + " for " + minutesLabel(a.Minutes)
	var scope []string
	if len(a.Databases) > 0 {
		scope = append(scope, strings.Join(a.Databases, ", "))
	}
	for _, k := range slices.Sorted(maps.Keys(a.Tags)) {
		scope = append(scope, k+"="+a.Tags[k])
	}
	if len(scope) > 0 {
		text += " on " + strings.Join(scope, ", ")
	}
	if !a.Enabled {
		text += " (off)"
	}
	return text
}

func (m *manager) noteAlarms(ctx context.Context, action, detail string) {
	m.logEvent(ctx, event{Name: "Alarms", Kind: "alarms", Action: action, Result: "completed", Detail: detail})
}

func (m *manager) addAlarm(ctx context.Context, in alarmRule) (alarmRule, error) {
	a, err := checkAlarm(in)
	if err != nil {
		return a, err
	}
	a.ID = randomHex(6)
	err = m.changeAlarms(func(c *alarmConfig) error {
		if len(c.Rules) >= maxAlarms {
			return fail(409, fmt.Sprintf("Use at most %d alarms.", maxAlarms))
		}
		c.Rules = append(c.Rules, a)
		return nil
	})
	if err == nil {
		m.noteAlarms(ctx, "Add alarm", a.describe())
	}
	return a, err
}

// Fields the request leaves out keep their value.
func (m *manager) updateAlarm(ctx context.Context, id string, change func(*alarmRule) error) (alarmRule, error) {
	var a alarmRule
	err := m.changeAlarms(func(c *alarmConfig) error {
		i := slices.IndexFunc(c.Rules, func(r alarmRule) bool { return r.ID == id })
		if i < 0 {
			return fail(404, "Alarm not found.")
		}
		next := c.Rules[i]
		next.Databases, next.Tags = slices.Clone(next.Databases), maps.Clone(next.Tags)
		if err := change(&next); err != nil {
			return err
		}
		next.ID = id
		checked, err := checkAlarm(next)
		if err != nil {
			return err
		}
		c.Rules[i], a = checked, checked
		return nil
	})
	if err == nil {
		m.noteAlarms(ctx, "Change alarm", a.describe())
		m.alarms.forgetRule(id) // the next evaluation starts it afresh
	}
	return a, err
}

func (m *manager) deleteAlarm(ctx context.Context, id string) error {
	var removed alarmRule
	err := m.changeAlarms(func(c *alarmConfig) error {
		i := slices.IndexFunc(c.Rules, func(r alarmRule) bool { return r.ID == id })
		if i < 0 {
			return fail(404, "Alarm not found.")
		}
		removed = c.Rules[i]
		c.Rules = slices.Delete(c.Rules, i, i+1)
		return nil
	})
	if err == nil {
		m.alarms.forgetRule(id)
		m.noteAlarms(ctx, "Delete alarm", removed.describe())
	}
	return err
}

// Add back the recommended alarms that were deleted. Ones that were changed stay as they are.
func (m *manager) restoreRecommended(ctx context.Context) (int, error) {
	var added []string
	err := m.changeAlarms(func(c *alarmConfig) error {
		for _, a := range recommendedAlarms() {
			if !slices.ContainsFunc(c.Rules, func(r alarmRule) bool { return r.ID == a.ID }) {
				if len(c.Rules) >= maxAlarms {
					return fail(409, fmt.Sprintf("Use at most %d alarms.", maxAlarms))
				}
				c.Rules = append(c.Rules, a)
				added = append(added, a.title())
			}
		}
		return nil
	})
	if err == nil && len(added) > 0 {
		m.noteAlarms(ctx, "Restore recommended alarms", strings.Join(added, "; "))
	}
	return len(added), err
}

// ---------- evaluation

// What the last evaluations saw of one rule on one database.
type alarmMark struct {
	Rule      string    `json:"rule"`
	Project   string    `json:"project"`
	Database  string    `json:"database"`
	Firing    bool      `json:"firing"`
	Since     time.Time `json:"since,omitzero"`
	Value     float64   `json:"value"`
	Title     string    `json:"title"`
	Severity  string    `json:"severity"`
	Metric    string    `json:"metric"`
	Threshold float64   `json:"threshold"`
	Disk      string    `json:"disk,omitempty"` // for disk space: <server>/<disk ID> or <server>/system
	flips     int       // evaluations in a row that disagree with Firing
}

type alarmState struct {
	cfgMu  sync.Mutex // one change to alarms.json at a time
	evalMu sync.Mutex // one evaluation at a time
	mu     sync.Mutex
	loaded bool
	marks  map[string]alarmMark // by rule ID and Compose project
}

func markKey(rule, project string) string { return rule + "\x00" + project }

func (s *alarmState) forgetRule(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.marks, func(_ string, mk alarmMark) bool { return mk.Rule == id })
}

// A firing alarm, as the API shows it.
type firingAlarm struct {
	Rule      string    `json:"rule"`
	Database  string    `json:"database"`
	Metric    string    `json:"metric"`
	Title     string    `json:"title"`
	Severity  string    `json:"severity"`
	Value     float64   `json:"value"`
	Threshold float64   `json:"threshold"`
	Since     time.Time `json:"since"`
	// A disk space alarm's disk, <server>/<disk ID> or <server>/system;
	// Database then names the disk and its server.
	Disk string `json:"disk,omitempty"`
}

func (mk alarmMark) view() firingAlarm {
	return firingAlarm{mk.Rule, mk.Database, mk.Metric, mk.Title, mk.Severity, mk.Value, mk.Threshold, mk.Since, mk.Disk}
}

// The alarms firing now, for one database or, with an empty project, for all.
func (s *alarmState) firing(project string) []firingAlarm {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []firingAlarm
	for _, mk := range s.marks {
		if mk.Firing && (project == "" || mk.Project == project) {
			list = append(list, mk.view())
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Since.Equal(list[j].Since) {
			return list[i].Database+list[i].Title < list[j].Database+list[j].Title
		}
		return list[i].Since.Before(list[j].Since)
	})
	return list
}

// Firing alarms survive a restart of the console, so an update does not send them again.
func (m *manager) alarmStatePath() string { return filepath.Join(m.dir, "alarm-state.json") }

func (m *manager) loadAlarmState() {
	m.alarms.mu.Lock()
	defer m.alarms.mu.Unlock()
	if m.alarms.loaded {
		return
	}
	m.alarms.loaded = true
	m.alarms.marks = make(map[string]alarmMark)
	var saved []alarmMark
	if err := readJSON(m.alarmStatePath(), &saved); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("reading alarm state: %v", err)
		}
		return
	}
	for _, mk := range saved {
		if mk.Firing {
			m.alarms.marks[markKey(mk.Rule, mk.Project)] = mk
		}
	}
}

func (m *manager) saveAlarmState() {
	m.alarms.mu.Lock()
	var list []alarmMark
	for _, mk := range m.alarms.marks {
		if mk.Firing {
			list = append(list, mk)
		}
	}
	m.alarms.mu.Unlock()
	if list == nil {
		list = []alarmMark{}
	}
	if err := writeJSON(m.alarmStatePath(), list); err != nil {
		log.Printf("saving alarm state: %v", err)
	}
}

// Readings of a metric averaged over the last span, when they cover it: the
// first is near the span's start, the last is recent, and at least half of
// the readings the span should hold have the metric.
func (h *history) average(project string, span time.Duration, now time.Time, value func(point) (float64, bool)) (float64, bool) {
	span = max(span, 2*h.interval)
	from := now.Add(-span).Unix()
	step := int64(h.interval / time.Second)
	h.mu.Lock()
	defer h.mu.Unlock()
	pts := h.points[project]
	pts = pts[sort.Search(len(pts), func(i int) bool { return pts[i].At > from }):]
	if len(pts) == 0 || pts[0].At > from+2*step || now.Unix()-pts[len(pts)-1].At > 3*step {
		return 0, false
	}
	var sum float64
	n := 0
	for _, p := range pts {
		if v, ok := value(p); ok {
			sum += v
			n++
		}
	}
	if n == 0 || n*2 < int(span/h.interval) {
		return 0, false
	}
	return sum / float64(n), true
}

// When the newest reading of a database was taken; zero without one.
func (h *history) newest(project string) time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	pts := h.points[project]
	if len(pts) == 0 {
		return time.Time{}
	}
	return time.Unix(pts[len(pts)-1].At, 0)
}

// Compare every rule with the readings of the databases it watches, after
// each round of readings. A database busy with an operation keeps its
// alarms as they are; one without recent readings, such as a stopped one,
// drops them quietly.
func (m *manager) evaluateAlarms(ctx context.Context, now time.Time) {
	if !m.alarms.evalMu.TryLock() {
		return
	}
	defer m.alarms.evalMu.Unlock()
	m.loadAlarmState()
	cfg, err := m.loadAlarms()
	if err != nil {
		log.Printf("reading alarms: %v", err)
		return
	}
	records, err := m.records()
	if err != nil {
		return
	}
	m.mu.Lock()
	busy := maps.Clone(m.busy)
	m.mu.Unlock()
	type finding struct {
		e event
		a alert
	}
	var findings []finding
	keep := make(map[string]bool)
	readings := m.diskReadings()
	m.alarms.mu.Lock()
	for _, rule := range cfg.Rules {
		metric, ok := alarmMetrics[rule.Metric]
		if !ok || !rule.Enabled {
			continue
		}
		if metric.disks {
			for _, d := range readings {
				key := markKey(rule.ID, "disk:"+d.Key)
				mark, had := m.alarms.marks[key]
				keep[key] = true
				if !had {
					mark = alarmMark{Rule: rule.ID, Project: "disk:" + d.Key, Disk: d.Key}
				}
				value := float64(d.Used) / float64(d.Size) * 100
				mark.Database, mark.Value, mark.Title, mark.Severity, mark.Metric, mark.Threshold = d.Label, value, rule.title(), rule.Severity, rule.Metric, rule.Threshold
				if breach := value > rule.Threshold; breach == mark.Firing {
					mark.flips = 0
				} else if mark.flips++; mark.flips >= alarmStateChange {
					mark.Firing, mark.flips = breach, 0
					if breach {
						mark.Since = now
						detail := diskAlarmDetail(d, value)
						findings = append(findings, finding{
							event{Name: d.Label, Kind: "disk", Action: "Alarm: " + rule.title(), Result: "failed", Detail: detail},
							alert{Category: categoryAlarms, Severity: rule.Severity, Title: d.Label + ": " + rule.title(), Detail: detail, At: now},
						})
					} else {
						detail := fmt.Sprintf("%s is %.0f%% full.", d.Label, value)
						mark.Since = time.Time{}
						findings = append(findings, finding{
							event{Name: d.Label, Kind: "disk", Action: "Alarm resolved: " + rule.resolvedTitle(), Result: "completed", Detail: detail},
							alert{Category: categoryAlarms, Severity: "resolved", Title: d.Label + ": " + rule.resolvedTitle(), Detail: detail, At: now},
						})
					}
				}
				m.alarms.marks[key] = mark
			}
			continue
		}
		for _, r := range records {
			if r.PendingRestore || !rule.appliesTo(r) {
				continue
			}
			key := markKey(rule.ID, r.Project)
			mark, had := m.alarms.marks[key]
			if busy[r.Name] {
				if had {
					keep[key] = true
				}
				continue
			}
			value, ok := m.history.average(r.Project, time.Duration(rule.Minutes)*time.Minute, now, func(p point) (float64, bool) { return metric.value(p, r) })
			if !ok {
				if had && now.Sub(m.history.newest(r.Project)) < alarmStaleAfter {
					keep[key] = true // a gap, as while a database restarts
				}
				continue
			}
			keep[key] = true
			if !had {
				mark = alarmMark{Rule: rule.ID, Project: r.Project}
			}
			mark.Database, mark.Value, mark.Title, mark.Severity, mark.Metric, mark.Threshold = r.Name, value, rule.title(), rule.Severity, rule.Metric, rule.Threshold
			if breach := value > rule.Threshold; breach == mark.Firing {
				mark.flips = 0
			} else if mark.flips++; mark.flips >= alarmStateChange {
				mark.Firing, mark.flips = breach, 0
				if breach {
					mark.Since = now
					detail := rule.detail(r, value, m.history.latest(r.Project, now))
					findings = append(findings, finding{
						event{Name: r.Name, Action: "Alarm: " + rule.title(), Result: "failed", Detail: detail},
						alert{Category: categoryAlarms, Severity: rule.Severity, Database: r.Name, Title: r.Name + ": " + rule.title(), Detail: detail, At: now},
					})
				} else {
					detail := rule.resolvedDetail(value)
					mark.Since = time.Time{}
					findings = append(findings, finding{
						event{Name: r.Name, Action: "Alarm resolved: " + rule.resolvedTitle(), Result: "completed", Detail: detail},
						alert{Category: categoryAlarms, Severity: "resolved", Database: r.Name, Title: r.Name + ": " + rule.resolvedTitle(), Detail: detail, At: now},
					})
				}
			}
			m.alarms.marks[key] = mark
		}
	}
	dropped := false
	maps.DeleteFunc(m.alarms.marks, func(key string, mk alarmMark) bool {
		if keep[key] {
			return false
		}
		dropped = dropped || mk.Firing
		return true
	})
	m.alarms.mu.Unlock()
	for _, f := range findings {
		m.raise(ctx, f.e, f.a)
	}
	if len(findings) > 0 || dropped {
		m.saveAlarmState()
	}
}

// ---------- API

type alarmView struct {
	alarmRule
	Title  string `json:"title"`
	Firing int    `json:"firing"` // databases it fires for now
}

type alarmsView struct {
	Rules  []alarmView   `json:"rules"`
	Firing []firingAlarm `json:"firing"`
	// Recommended alarms that were deleted, which restoring adds back.
	MissingRecommended int `json:"missingRecommended"`
	// Whether a notification channel receives alarms.
	Notified bool `json:"notified"`
}

func (m *manager) alarmsView() (alarmsView, error) {
	cfg, err := m.loadAlarms()
	if err != nil {
		return alarmsView{}, err
	}
	m.loadAlarmState()
	v := alarmsView{Rules: []alarmView{}, Firing: m.alarms.firing("")}
	if v.Firing == nil {
		v.Firing = []firingAlarm{}
	}
	for _, a := range cfg.Rules {
		n := 0
		for _, f := range v.Firing {
			if f.Rule == a.ID {
				n++
			}
		}
		v.Rules = append(v.Rules, alarmView{a, a.title(), n})
	}
	for _, a := range recommendedAlarms() {
		if !slices.ContainsFunc(cfg.Rules, func(r alarmRule) bool { return r.ID == a.ID }) {
			v.MissingRecommended++
		}
	}
	if n, err := m.loadNotify(); err == nil {
		v.Notified = slices.ContainsFunc(n.Channels, func(ch notifyChannel) bool { return slices.Contains(ch.Categories, categoryAlarms) })
	}
	return v, nil
}

func alarmRoutes(add func(string, int, endpoint), m *manager) {
	add("GET /api/alarms", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		x, err := m.reachOf(r.Context())
		if err != nil {
			return err
		}
		v, err := m.alarmsView()
		if err == nil {
			x.alarms(&v)
			sendJSON(w, 200, v)
		}
		return err
	})
	add("POST /api/alarms", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		in := alarmRule{Enabled: true}
		if err := decode(w, r, &in); err != nil {
			return err
		}
		a, err := m.addAlarm(r.Context(), in)
		if err == nil {
			noteAudit(r.Context(), a.ID, a.describe())
			sendJSON(w, 201, alarmView{a, a.title(), 0})
		}
		return err
	})
	add("PATCH /api/alarms/{id}", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		var body json.RawMessage
		if err := decode(w, r, &body); err != nil {
			return err
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			return fail(400, "Send one JSON object.")
		}
		a, err := m.updateAlarm(r.Context(), r.PathValue("id"), func(next *alarmRule) error {
			if _, ok := fields["tags"]; ok {
				next.Tags = nil // decoding into a map adds to it; the request replaces the tags
			}
			dec := json.NewDecoder(bytes.NewReader(body))
			dec.DisallowUnknownFields()
			if err := dec.Decode(next); err != nil {
				return fail(400, "Invalid request: "+err.Error())
			}
			return nil
		})
		if err == nil {
			noteAudit(r.Context(), a.ID, a.describe())
			sendJSON(w, 200, alarmView{a, a.title(), 0}) // changed rules start afresh
		}
		return err
	})
	add("DELETE /api/alarms/{id}", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		if err := m.deleteAlarm(r.Context(), r.PathValue("id")); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	add("POST /api/alarms/recommended", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		n, err := m.restoreRecommended(r.Context())
		if err != nil {
			return err
		}
		noteAudit(r.Context(), "", countLabel(n, "alarm")+" added back")
		v, err := m.alarmsView()
		if err == nil {
			sendJSON(w, 200, v)
		}
		return err
	})
}
