package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultSampleInterval = 30 * time.Second
	historySpan           = 24 * time.Hour
	chartPoints           = 240
)

var containerIDPattern = regexp.MustCompile(`^[a-f0-9]{12,64}$`)

// One reading of a database container. Rates cover the time since the previous reading.
type point struct {
	At     int64   `json:"t"`      // Unix seconds
	CPU    float64 `json:"cpu"`    // percent of one CPU core
	Memory int64   `json:"memory"` // bytes, excluding reclaimable page cache
	Limit  int64   `json:"limit"`  // memory limit, or host memory when uncapped
	NetIn  float64 `json:"netIn"`  // bytes per second
	NetOut float64 `json:"netOut"`
	Read   float64 `json:"read"`
	Write  float64 `json:"write"`
	PIDs   int     `json:"pids"`
	Cores  int     `json:"cores,omitempty"` // CPUs online on its server
	// A capped data volume: bytes in use and its usable size, read every few minutes.
	DiskUsed int64 `json:"diskUsed,omitempty"`
	DiskSize int64 `json:"diskSize,omitempty"`
	// What the engine itself reports, when it answered.
	DB *dbPoint `json:"db,omitempty"`
}

// Cumulative counters from the previous reading of a container.
type counters struct {
	id                         string
	at                         time.Time
	cpu, system                uint64
	netIn, netOut, read, write uint64
	db                         *dbSample
}

// The fields OpenRDS uses from the Docker Engine stats API.
type rawStats struct {
	Read time.Time `json:"read"`
	CPU  struct {
		Usage struct {
			Total uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		System uint64 `json:"system_cpu_usage"`
		Online int    `json:"online_cpus"`
	} `json:"cpu_stats"`
	Memory struct {
		Usage uint64            `json:"usage"`
		Limit uint64            `json:"limit"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
	PIDs struct {
		Current int `json:"current"`
	} `json:"pids_stats"`
	Networks map[string]struct {
		Rx uint64 `json:"rx_bytes"`
		Tx uint64 `json:"tx_bytes"`
	} `json:"networks"`
	Block struct {
		Bytes []struct {
			Op    string `json:"op"`
			Value uint64 `json:"value"`
		} `json:"io_service_bytes_recursive"`
	} `json:"blkio_stats"`
}

type statsReader interface {
	stats(ctx context.Context, id string) (rawStats, error)
}

// The Docker CLI rounds stats to three significant digits, which turns
// long-running byte counters into coarse steps, so history reads the Engine API.
type engineAPI struct {
	client *http.Client
	dial   func(context.Context) (net.Conn, error) // a connection of its own, for exec; nil on other servers
}

func dockerEngine() (statsReader, error) {
	socket := "/var/run/docker.sock"
	if host := os.Getenv("DOCKER_HOST"); host != "" {
		path, ok := strings.CutPrefix(host, "unix://")
		if !ok {
			return nil, errors.New("metric history reads the Docker Engine API through a unix socket, and DOCKER_HOST is another kind of endpoint")
		}
		socket = path
	}
	if _, err := os.Stat(socket); err != nil {
		return nil, fmt.Errorf("metric history needs the Docker socket at %s", socket)
	}
	dial := func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
		MaxIdleConns: 4, IdleConnTimeout: time.Minute}
	return engineAPI{client: &http.Client{Timeout: 20 * time.Second, Transport: transport}, dial: dial}, nil
}

// A request to the Engine API without a stream; its JSON answer goes to out.
func (e engineAPI) call(ctx context.Context, method, path string, body []byte, out any) error {
	var in io.Reader
	if body != nil {
		in = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, in)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var problem struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &problem) == nil && problem.Message != "" {
			return fmt.Errorf("docker: %s", problem.Message)
		}
		return fmt.Errorf("docker: HTTP %d from %s", resp.StatusCode, path)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

var execIDPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// exec runs a command in a container as "docker exec -i" does, through the
// Engine API: engine readings run one in every database each interval, and
// a docker process for each would cost more than the reading itself.
func (e engineAPI) exec(ctx context.Context, container string, cmd []string, stdin io.Reader, stdout io.Writer) error {
	if e.dial == nil {
		return errors.New("running commands through the Engine API needs the local Docker socket")
	}
	spec, err := json.Marshal(map[string]any{"Cmd": cmd, "AttachStdin": true, "AttachStdout": true, "AttachStderr": true})
	if err != nil {
		return err
	}
	var created struct {
		ID string `json:"Id"`
	}
	if err := e.call(ctx, "POST", "/containers/"+url.PathEscape(container)+"/exec", spec, &created); err != nil {
		return err
	}
	if !execIDPattern.MatchString(created.ID) {
		return fmt.Errorf("docker: unexpected exec ID %q", created.ID)
	}
	conn, err := e.dial(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	failed := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	const start = `{"Detach":false,"Tty":false}`
	if _, err := fmt.Fprintf(conn, "POST /exec/%s/start HTTP/1.1\r\nHost: docker\r\nContent-Type: application/json\r\n"+
		"Connection: Upgrade\r\nUpgrade: tcp\r\nContent-Length: %d\r\n\r\n%s", created.ID, len(start), start); err != nil {
		return failed(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		return failed(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols && resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return fmt.Errorf("docker: starting the command: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	// The connection now carries the input one way, then a half-close for
	// its end, and the output the other way in frames.
	go func() {
		if stdin != nil {
			io.Copy(conn, stdin)
		}
		if c, ok := conn.(interface{ CloseWrite() error }); ok {
			c.CloseWrite()
		}
	}()
	stderr := tailBuffer{limit: 2048}
	if err := demux(br, stdout, &stderr); err != nil {
		return failed(err)
	}
	var state struct {
		ExitCode int
		Running  bool
	}
	for range 50 { // the output can end a moment before Docker records the exit
		if err := e.call(ctx, "GET", "/exec/"+created.ID+"/json", nil, &state); err != nil || !state.Running {
			if err != nil {
				return failed(err)
			}
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	if state.ExitCode != 0 {
		text := strings.TrimSpace(string(stderr.data))
		if text == "" {
			text = fmt.Sprintf("the command exited with status %d", state.ExitCode)
		}
		return fmt.Errorf("docker: %s", text)
	}
	return nil
}

// Without a terminal, Docker sends a command's output in frames: a byte for
// the stream (1 stdout, 2 stderr), three zeros, the length, then the bytes.
func demux(r io.Reader, stdout, stderr io.Writer) error {
	var header [8]byte
	for {
		if _, err := io.ReadFull(r, header[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		var to io.Writer = io.Discard
		switch header[0] {
		case 1:
			to = stdout
		case 2:
			to = stderr
		}
		if _, err := io.CopyN(to, r, int64(binary.BigEndian.Uint32(header[4:]))); err != nil {
			return err
		}
	}
}

// The console's own server runs commands through the Engine API.
type commandRunner interface {
	exec(ctx context.Context, container string, cmd []string, stdin io.Reader, stdout io.Writer) error
}

func (m *manager) localExec(server string) (commandRunner, bool) {
	runner, ok := m.engine.(engineAPI)
	return runner, ok && runner.dial != nil && (server == "" || server == localServer)
}

// A container as docker ps lists it.
type listedContainer struct {
	ID, Project, State, Status string
}

type containerLister interface {
	containers(ctx context.Context, label string, running bool) ([]listedContainer, error)
}

// The containers with a label, as docker ps --all lists them, or only the
// running ones.
func (e engineAPI) containers(ctx context.Context, label string, running bool) ([]listedContainer, error) {
	filters := map[string][]string{"label": {label}}
	if running {
		filters["status"] = []string{"running"}
	}
	encoded, err := json.Marshal(filters)
	if err != nil {
		return nil, err
	}
	q := url.Values{"filters": {string(encoded)}}
	if !running {
		q.Set("all", "true")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", "http://docker/containers/json?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("listing containers: HTTP %d", resp.StatusCode)
	}
	var raw []struct {
		ID     string `json:"Id"`
		Labels map[string]string
		State  string
		Status string
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&raw); err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}
	list := make([]listedContainer, len(raw))
	for i, c := range raw {
		list[i] = listedContainer{c.ID, c.Labels["com.docker.compose.project"], c.State, c.Status}
	}
	return list, nil
}

// The console's own Docker lists containers through the Engine API, saving
// a docker CLI start on every refresh.
func (m *manager) localContainers(server string) (containerLister, bool) {
	lister, ok := m.engine.(containerLister)
	return lister, ok && (server == "" || server == localServer)
}

func (e engineAPI) info(ctx context.Context) (serverInfo, error) {
	var raw struct {
		Name            string
		NCPU            int
		MemTotal        int64
		ServerVersion   string
		Architecture    string
		OperatingSystem string
		DockerRootDir   string
	}
	req, err := http.NewRequestWithContext(ctx, "GET", "http://docker/info", nil)
	if err != nil {
		return serverInfo{}, err
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return serverInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return serverInfo{}, fmt.Errorf("docker info: HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&raw); err != nil {
		return serverInfo{}, fmt.Errorf("reading docker info: %w", err)
	}
	return serverInfo{Name: raw.Name, CPUs: raw.NCPU, MemoryBytes: raw.MemTotal, Version: raw.ServerVersion, Arch: raw.Architecture, OS: raw.OperatingSystem, Root: raw.DockerRootDir}, nil
}

func (e engineAPI) stats(ctx context.Context, id string) (rawStats, error) {
	var s rawStats
	req, err := http.NewRequestWithContext(ctx, "GET", "http://docker/containers/"+id+"/stats?stream=false&one-shot=true", nil)
	if err != nil {
		return s, err
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return s, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return s, fmt.Errorf("container stats: HTTP %d", resp.StatusCode)
	}
	return s, json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&s)
}

type history struct {
	mu          sync.Mutex
	path        string
	interval    time.Duration
	unavailable string              // why history cannot be collected, if it cannot
	points      map[string][]point  // by Compose project, oldest first
	last        map[string]counters // baseline for the next rate
	disks       map[string]diskUse  // the last data volume reading, by Compose project
	lastError   string
}

// How full a capped data volume is. Readings come every diskReadEvery and
// carry over to the readings in between.
type diskUse struct {
	at         time.Time
	used, size int64
}

const diskReadEvery = 5 * time.Minute

func (h *history) init(path string, interval time.Duration) {
	h.path, h.interval = path, interval
	h.points = make(map[string][]point)
	h.last = make(map[string]counters)
	h.disks = make(map[string]diskUse)
}

func measure(id string, s rawStats) counters {
	c := counters{id: id, at: s.Read, cpu: s.CPU.Usage.Total, system: s.CPU.System}
	for _, n := range s.Networks {
		c.netIn += n.Rx
		c.netOut += n.Tx
	}
	for _, b := range s.Block.Bytes {
		switch strings.ToLower(b.Op) {
		case "read":
			c.read += b.Value
		case "write":
			c.write += b.Value
		}
	}
	return c
}

// Counters restart from zero with their container, which reads as no traffic.
func perSecond(now, before uint64, seconds float64) float64 {
	if now < before {
		return 0
	}
	return float64(now-before) / seconds
}

func (h *history) add(project, id string, s rawStats, db *dbSample) {
	cur := measure(id, s)
	cur.db = db
	h.mu.Lock()
	defer h.mu.Unlock()
	prev, ok := h.last[project]
	h.last[project] = cur
	seconds := cur.at.Sub(prev.at).Seconds()
	if !ok || prev.id != id || seconds <= 0 {
		return // the first reading of a container is only a baseline
	}
	p := point{At: cur.at.Unix(), Limit: int64(s.Memory.Limit), PIDs: s.PIDs.Current, Cores: s.CPU.Online,
		NetIn: perSecond(cur.netIn, prev.netIn, seconds), NetOut: perSecond(cur.netOut, prev.netOut, seconds),
		Read: perSecond(cur.read, prev.read, seconds), Write: perSecond(cur.write, prev.write, seconds)}
	if cur.system > prev.system && cur.cpu >= prev.cpu {
		cpus := max(s.CPU.Online, 1)
		p.CPU = float64(cur.cpu-prev.cpu) / float64(cur.system-prev.system) * float64(cpus) * 100
	}
	// Match docker stats: page cache the kernel can reclaim is not counted as used.
	used := s.Memory.Usage
	cache, v1 := s.Memory.Stats["total_inactive_file"]
	if !v1 {
		cache = s.Memory.Stats["inactive_file"]
	}
	if cache < used {
		used -= cache
	}
	p.Memory = int64(used)
	if db != nil {
		p.DB = engineRates(prev.db, db)
	}
	if d, ok := h.disks[project]; ok && cur.at.Sub(d.at) < 3*diskReadEvery {
		p.DiskUsed, p.DiskSize = d.used, d.size
	}
	h.points[project] = append(h.points[project], p)
}

// Whether the data volume of a database is due for a reading.
func (h *history) diskDue(project string, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	d, ok := h.disks[project]
	return !ok || now.Sub(d.at) >= diskReadEvery
}

func (h *history) noteDisk(project string, d diskUse) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.disks[project] = d
}

// Drop readings older than the history span and series of removed instances.
func (h *history) prune(keep map[string]bool, now time.Time) {
	cutoff := now.Add(-historySpan).Unix()
	h.mu.Lock()
	defer h.mu.Unlock()
	for project, pts := range h.points {
		if !keep[project] {
			delete(h.points, project)
			continue
		}
		i := sort.Search(len(pts), func(i int) bool { return pts[i].At >= cutoff })
		h.points[project] = pts[i:]
	}
	for project := range h.last {
		if !keep[project] {
			delete(h.last, project)
		}
	}
	for project := range h.disks {
		if !keep[project] {
			delete(h.disks, project)
		}
	}
}

func (h *history) forget(project string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.points, project)
	delete(h.last, project)
	delete(h.disks, project)
}

// The newest reading, if it is recent enough to describe the database now.
func (h *history) latest(project string, now time.Time) *point {
	h.mu.Lock()
	defer h.mu.Unlock()
	pts := h.points[project]
	if len(pts) == 0 || now.Unix()-pts[len(pts)-1].At > int64(3*h.interval/time.Second) {
		return nil
	}
	p := pts[len(pts)-1]
	return &p
}

// Readings within span, averaged into about chartPoints buckets.
func (h *history) series(project string, span time.Duration, now time.Time) []point {
	from := now.Add(-span).Unix()
	h.mu.Lock()
	pts := h.points[project]
	i := sort.Search(len(pts), func(i int) bool { return pts[i].At >= from })
	pts = slices.Clone(pts[i:])
	h.mu.Unlock()
	bucket := int64(span/time.Second) / chartPoints
	if bucket <= int64(h.interval/time.Second) {
		return pts
	}
	out := []point{}
	var sum point
	var n, key int64
	var db dbAverage
	flush := func() {
		if n == 0 {
			return
		}
		f := float64(n)
		out = append(out, point{At: sum.At / n, CPU: sum.CPU / f, Memory: sum.Memory / n, Limit: sum.Limit,
			NetIn: sum.NetIn / f, NetOut: sum.NetOut / f, Read: sum.Read / f, Write: sum.Write / f, PIDs: sum.PIDs,
			Cores: sum.Cores, DiskUsed: sum.DiskUsed, DiskSize: sum.DiskSize, DB: db.point()})
	}
	for _, p := range pts {
		if k := p.At / bucket; n == 0 || k != key {
			flush()
			sum, n, key, db = point{}, 0, k, dbAverage{}
		}
		db.add(p.DB)
		sum.At += p.At
		sum.CPU += p.CPU
		sum.Memory += p.Memory
		sum.Limit = p.Limit
		sum.NetIn += p.NetIn
		sum.NetOut += p.NetOut
		sum.Read += p.Read
		sum.Write += p.Write
		sum.PIDs = max(sum.PIDs, p.PIDs)
		sum.Cores = p.Cores
		if p.DiskSize > 0 {
			sum.DiskUsed, sum.DiskSize = p.DiskUsed, p.DiskSize
		}
		n++
	}
	flush()
	return out
}

// Engine readings averaged over a chart bucket. Readings the engine did not
// answer are left out rather than counted as zero.
type dbAverage struct {
	sum                 dbPoint
	n, active, hit, lag int
	longest             *float64 // the longest in the bucket, rather than an average
}

func (a *dbAverage) add(p *dbPoint) {
	if p == nil {
		return
	}
	a.n++
	a.sum.Conns += p.Conns
	a.sum.Ops += p.Ops
	a.sum.MaxConns = p.MaxConns
	if p.Active != nil {
		a.active++
		a.sum.Active = ptrAdd(a.sum.Active, *p.Active)
	}
	if p.Hit != nil {
		a.hit++
		a.sum.Hit = ptrAdd(a.sum.Hit, *p.Hit)
	}
	if p.Lag != nil {
		a.lag++
		a.sum.Lag = ptrAdd(a.sum.Lag, *p.Lag)
	}
	if p.Longest != nil && (a.longest == nil || *p.Longest > *a.longest) {
		v := *p.Longest
		a.longest = &v
	}
}

func ptrAdd(p *float64, v float64) *float64 {
	if p == nil {
		return &v
	}
	sum := *p + v
	return &sum
}

func (a *dbAverage) point() *dbPoint {
	if a.n == 0 {
		return nil
	}
	f := float64(a.n)
	p := &dbPoint{Conns: a.sum.Conns / f, Ops: a.sum.Ops / f, MaxConns: a.sum.MaxConns}
	if a.active > 0 {
		v := *a.sum.Active / float64(a.active)
		p.Active = &v
	}
	if a.hit > 0 {
		v := *a.sum.Hit / float64(a.hit)
		p.Hit = &v
	}
	if a.lag > 0 {
		v := *a.sum.Lag / float64(a.lag)
		p.Lag = &v
	}
	p.Longest = a.longest
	return p
}

type historyView struct {
	Available bool    `json:"available"`
	Message   string  `json:"message,omitempty"`
	Interval  int     `json:"interval"` // seconds between readings
	Range     int     `json:"range"`    // seconds
	Now       int64   `json:"now"`      // server clock, so charts do not depend on the browser's
	Points    []point `json:"points"`
}

func (h *history) view(project string, span time.Duration, now time.Time) historyView {
	v := historyView{Available: h.unavailable == "", Interval: int(h.interval / time.Second), Range: int(span / time.Second), Now: now.Unix(), Points: []point{}}
	if !v.Available {
		v.Message = h.unavailable
		return v
	}
	if pts := h.series(project, span, now); pts != nil { // a database with no readings yet is [], not null
		v.Points = pts
	}
	return v
}

func (h *history) save() error {
	h.mu.Lock()
	data, err := json.Marshal(h.points)
	h.mu.Unlock()
	if err != nil {
		return err
	}
	return writeFile(h.path, append(data, '\n'))
}

func (h *history) load(now time.Time) {
	saved := map[string][]point{}
	if err := readJSON(h.path, &saved); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("reading metric history: %v", err)
		}
		return
	}
	cutoff := now.Add(-historySpan).Unix()
	h.mu.Lock()
	defer h.mu.Unlock()
	for project, pts := range saved {
		i := sort.Search(len(pts), func(i int) bool { return pts[i].At >= cutoff })
		if i < len(pts) {
			h.points[project] = pts[i:]
		}
	}
}

// Log a repeated failure once instead of every interval.
func (h *history) report(err error) {
	text := ""
	if err != nil {
		text = err.Error()
	}
	h.mu.Lock()
	changed := text != h.lastError
	h.lastError = text
	h.mu.Unlock()
	if changed && text != "" {
		log.Printf("sampling metrics: %s", text)
	}
}

func (m *manager) sample(ctx context.Context, now time.Time) {
	records, err := m.records()
	if err != nil {
		m.history.report(err)
		return
	}
	known := make(map[string]bool, len(records))
	byProject := make(map[string]record, len(records))
	for _, r := range records {
		known[r.Project] = true
		byProject[r.Project] = r
	}
	m.history.prune(known, now)
	// Servers are sampled at the same time; the console's own error wins.
	list := m.serverList()
	errs := make([]error, len(list))
	var wg sync.WaitGroup
	for i, srv := range list {
		engine := m.statsFor(srv.ID)
		if engine == nil || srv.ID != localServer && m.recentlyDown(srv.ID) {
			continue
		}
		wg.Go(func() { errs[i] = m.sampleServer(ctx, srv.ID, engine, known, byProject) })
	}
	wg.Wait()
	for _, e := range errs {
		if e != nil && err == nil {
			err = e
		}
	}
	m.history.report(err)
}

// Databases of one server sampled at once: each reading runs the engine's
// client in its container, which takes a few hundred milliseconds.
const sampleWorkers = 4

// Sample the running databases of one server.
func (m *manager) sampleServer(ctx context.Context, server string, engine statsReader, known map[string]bool, byProject map[string]record) error {
	var out bytes.Buffer
	var err error
	if lister, ok := m.localContainers(server); ok {
		var list []listedContainer
		list, err = lister.containers(ctx, "io.openrds.database=true", true)
		for _, c := range list {
			fmt.Fprintf(&out, "%s|%s\n", c.ID, c.Project)
		}
	} else {
		err = m.dockerFor(server).run(ctx, nil, nil, &out, "ps", "--filter", "label=io.openrds.database=true", "--filter", "status=running",
			"--format", `{{.ID}}|{{.Label "com.docker.compose.project"}}`)
	}
	if err != nil {
		return err
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, sampleWorkers)
	for _, line := range strings.Split(out.String(), "\n") {
		id, project, ok := strings.Cut(strings.TrimSpace(line), "|")
		if !ok || !known[project] || !containerIDPattern.MatchString(id) || !sameServer(byProject[project].Server, server) {
			continue
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			s, statsErr := engine.stats(ctx, id)
			if statsErr != nil {
				mu.Lock()
				err = statsErr
				mu.Unlock()
				return
			}
			// Engine readings are best effort: a starting or overloaded
			// database still gets its container reading.
			r := byProject[project]
			db, _ := m.sampleEngine(ctx, r, id)
			if r.ReplicaOf != "" && !r.PendingRestore {
				st := m.replicationStatus(ctx, r, id)
				m.noteReplication(r.Name, st)
				if db != nil {
					db.lag = st.Lag
				}
			}
			if r.DiskGiB > 0 && m.history.diskDue(project, s.Read) {
				if d, ok := m.readDisk(ctx, r, id); ok {
					d.at = s.Read
					m.history.noteDisk(project, d)
				}
			}
			m.history.add(project, id, s, db)
		})
	}
	wg.Wait()
	return err
}

// How full a capped data volume is, from the filesystem inside the container:
// a statfs call, unlike the recursive scan the storage view runs.
func (m *manager) readDisk(ctx context.Context, r record, container string) (diskUse, bool) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := m.engineClient(ctx, r, container, "exec df -kP "+r.dataMount(), "")
	if err != nil {
		return diskUse{}, false
	}
	return parseDF(out)
}

// The last line of POSIX df output: filesystem, size, used and available in
// KiB, capacity, mount point. The usable size leaves out blocks reserved for root.
func parseDF(out string) (diskUse, bool) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	f := strings.Fields(lines[len(lines)-1])
	if len(f) < 6 {
		return diskUse{}, false
	}
	used, err1 := strconv.ParseInt(f[2], 10, 64)
	avail, err2 := strconv.ParseInt(f[3], 10, 64)
	if err1 != nil || err2 != nil || used < 0 || avail < 0 || used+avail == 0 {
		return diskUse{}, false
	}
	return diskUse{used: used << 10, size: (used + avail) << 10}, true
}

// Sample every interval and keep a copy on disk so an update keeps the charts.
func (m *manager) sampleMetrics(ctx context.Context) {
	tick := time.NewTicker(m.history.interval)
	persist := time.NewTicker(5 * time.Minute)
	defer tick.Stop()
	defer persist.Stop()
	m.sample(ctx, time.Now().UTC())
	m.evaluateAlarms(ctx, time.Now().UTC())
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			m.sample(ctx, now.UTC())
			m.evaluateAlarms(ctx, time.Now().UTC())
		case <-persist.C:
			if err := m.history.save(); err != nil {
				log.Printf("saving metric history: %v", err)
			}
		}
	}
}
