package main

// The audit log: who did what, from where, and how it ended. Every change
// made through the API, every credential reveal and backup download, and
// every sign-in is one line in audit/YYYY-MM.jsonl in the control volume.
// Each line carries the SHA-256 of the line before it, so an edit or a
// deletion between two lines shows when the log is verified. Months older
// than the retention period in the Security settings are deleted.
//
// Unlike Events, which keeps the last 1,000 operations including scheduled
// work, the audit log holds only what people and scripts did, for as long as
// the settings say.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	auditMemory   = 20000     // the newest entries, kept in memory for the console's pages
	auditMaxBytes = 512 << 20 // beyond this the oldest months go first, whatever the retention
)

var auditFile = regexp.MustCompile(`^(\d{4})-(\d{2})\.jsonl$`)

type auditEntry struct {
	At      time.Time `json:"at"`
	Actor   string    `json:"actor,omitempty"`   // username, "API key" or "command line"; empty before sign-in
	ActorID string    `json:"actorId,omitempty"` // the account
	Via     string    `json:"via,omitempty"`     // console, API key or command line
	Role    string    `json:"role,omitempty"`
	IP      string    `json:"ip,omitempty"`
	Agent   string    `json:"userAgent,omitempty"`
	Action  string    `json:"action"`
	Target  string    `json:"target,omitempty"`
	Result  string    `json:"result"` // success, failure or denied
	Status  int       `json:"status,omitempty"`
	Detail  string    `json:"detail,omitempty"`
	Request string    `json:"request,omitempty"` // method and path, such as "DELETE /api/instances/orders"
	Prev    string    `json:"prev"`              // SHA-256 of the line before, in hex
}

type auditLog struct {
	mu        sync.Mutex
	dir       string
	loaded    bool
	recent    []auditEntry // oldest first, at most auditMemory
	last      string       // hash of the last line written
	pruned    time.Time    // when old months were last checked
	limited   map[string]time.Time
	now       func() time.Time
	retention func() int // days
}

func newAuditLog(dir string, retention func() int) *auditLog {
	return &auditLog{dir: dir, now: time.Now, retention: retention, limited: map[string]time.Time{}}
}

func lineHash(line []byte) string {
	sum := sha256.Sum256(line)
	return hex.EncodeToString(sum[:])
}

// The month files, oldest first.
func (l *auditLog) files() ([]string, error) {
	entries, err := os.ReadDir(l.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && auditFile.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	return names, nil
}

// Each complete line of a file, with its entry; a line that isn't JSON has
// a zero entry and ok false.
func scanAudit(path string, fn func(line []byte, e auditEntry, ok bool) bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var e auditEntry
		ok := json.Unmarshal(line, &e) == nil
		if !fn(line, e, ok) {
			return nil
		}
	}
	return sc.Err()
}

// Read the newest entries and the hash the next line continues from.
// Callers hold mu.
func (l *auditLog) load() {
	if l.loaded {
		return
	}
	l.loaded = true
	names, err := l.files()
	if err != nil {
		log.Printf("reading the audit log: %v", err)
		return
	}
	var chunks [][]auditEntry
	total := 0
	for i := len(names) - 1; i >= 0 && total < auditMemory; i-- {
		var chunk []auditEntry
		var last []byte
		err := scanAudit(filepath.Join(l.dir, names[i]), func(line []byte, e auditEntry, ok bool) bool {
			last = append(last[:0], line...)
			if ok {
				chunk = append(chunk, e)
			}
			return true
		})
		if err != nil {
			log.Printf("reading the audit log: %v", err)
		}
		if i == len(names)-1 && last != nil {
			l.last = lineHash(last)
		}
		chunks = append(chunks, chunk)
		total += len(chunk)
	}
	for i := len(chunks) - 1; i >= 0; i-- {
		l.recent = append(l.recent, chunks[i]...)
	}
	if extra := len(l.recent) - auditMemory; extra > 0 {
		l.recent = slices.Delete(l.recent, 0, extra)
	}
}

// Write an entry. A failure to write is logged, never returned: the action
// it describes has happened.
func (l *auditLog) add(e auditEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.load()
	now := l.now().UTC()
	if e.At.IsZero() {
		e.At = now
	}
	e.At = e.At.UTC()
	e.Prev = l.last
	line, err := json.Marshal(e)
	if err == nil {
		err = os.MkdirAll(l.dir, 0700)
	}
	if err == nil {
		var f *os.File
		if f, err = os.OpenFile(filepath.Join(l.dir, e.At.Format("2006-01")+".jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600); err == nil {
			_, err = f.Write(append(line, '\n'))
			if closeErr := f.Close(); err == nil {
				err = closeErr
			}
		}
	}
	if err != nil {
		log.Printf("writing the audit log: %v", err)
		return
	}
	l.last = lineHash(line)
	l.recent = append(l.recent, e)
	if len(l.recent) > auditMemory {
		l.recent = slices.Delete(l.recent, 0, len(l.recent)-auditMemory)
	}
	if now.Sub(l.pruned) >= time.Hour {
		l.prune(now)
	}
}

// Write an entry at most once a minute per key, for what anyone could repeat
// endlessly, such as a rejected API key.
func (l *auditLog) addLimited(key string, e auditEntry) {
	l.mu.Lock()
	now := l.now()
	if at, ok := l.limited[key]; ok && now.Sub(at) < time.Minute {
		l.mu.Unlock()
		return
	}
	if len(l.limited) > 10000 {
		clear(l.limited)
	}
	l.limited[key] = now
	l.mu.Unlock()
	l.add(e)
}

// Delete months older than the retention period, then the oldest months
// while the log is larger than its cap. Callers hold mu.
func (l *auditLog) prune(now time.Time) {
	l.pruned = now
	names, err := l.files()
	if err != nil {
		return
	}
	days := l.retention()
	cutoff := now.AddDate(0, 0, -days)
	var kept []string
	var size int64
	for _, name := range names {
		m := auditFile.FindStringSubmatch(name)
		year, _ := strconv.Atoi(m[1])
		month, _ := strconv.Atoi(m[2])
		end := time.Date(year, time.Month(month)+1, 1, 0, 0, 0, 0, time.UTC)
		if !end.After(cutoff) && name != now.Format("2006-01")+".jsonl" {
			os.Remove(filepath.Join(l.dir, name))
			continue
		}
		if info, err := os.Stat(filepath.Join(l.dir, name)); err == nil {
			size += info.Size()
		}
		kept = append(kept, name)
	}
	for len(kept) > 1 && size > auditMaxBytes {
		if info, err := os.Stat(filepath.Join(l.dir, kept[0])); err == nil {
			size -= info.Size()
		}
		os.Remove(filepath.Join(l.dir, kept[0]))
		kept = kept[1:]
	}
	// Memory keeps what the files keep: whole months.
	if len(kept) == 0 {
		l.recent = nil
		return
	}
	first, _ := time.Parse("2006-01.jsonl", kept[0])
	i := 0
	for i < len(l.recent) && l.recent[i].At.Before(first) {
		i++
	}
	l.recent = slices.Delete(l.recent, 0, i)
}

// ---------- reading

type auditQuery struct {
	page
	actor, result, text string
	since, until        time.Time
}

type auditPage struct {
	Items     []auditEntry `json:"items"`
	Total     int          `json:"total"` // entries that match
	Count     int          `json:"count"` // entries the console holds in memory
	Offset    int          `json:"offset"`
	Limit     int          `json:"limit"`
	Actors    []string     `json:"actors"`
	Oldest    *time.Time   `json:"oldestAt,omitempty"`
	Retention int          `json:"retentionDays"`
}

func readAuditQuery(q url.Values) (auditQuery, error) {
	aq := auditQuery{page: page{limit: defaultPageSize}, actor: q.Get("actor"), result: q.Get("result"), text: strings.ToLower(strings.TrimSpace(q.Get("q")))}
	if q.Has("limit") || q.Has("offset") {
		p, _, err := readPage(q)
		if err != nil {
			return aq, err
		}
		aq.page = p
	}
	if aq.result != "" && !slices.Contains([]string{"success", "failure", "denied"}, aq.result) {
		return aq, fail(400, "Set result to success, failure or denied.")
	}
	var err error
	if aq.since, err = readSince(q); err != nil {
		return aq, err
	}
	if v := q.Get("until"); v != "" {
		if aq.until, err = time.Parse(time.RFC3339Nano, v); err != nil {
			return aq, fail(400, "Set until to an RFC 3339 time, such as 2026-01-02T03:04:05Z.")
		}
	}
	return aq, nil
}

func (e auditEntry) matches(q auditQuery) bool {
	switch {
	case q.actor != "" && e.Actor != q.actor && e.ActorID != q.actor,
		q.result != "" && e.Result != q.result,
		!q.since.IsZero() && e.At.Before(q.since),
		!q.until.IsZero() && !e.At.Before(q.until):
		return false
	case q.text == "":
		return true
	}
	return strings.Contains(strings.ToLower(strings.Join([]string{e.Action, e.Target, e.Detail, e.Actor, e.IP, e.Request, e.Via}, " ")), q.text)
}

// A page of the newest entries that match, newest first.
func (l *auditLog) query(q auditQuery) auditPage {
	l.mu.Lock()
	l.load()
	recent := l.recent
	l.mu.Unlock()
	p := auditPage{Items: []auditEntry{}, Count: len(recent), Offset: q.offset, Limit: q.limit, Actors: []string{}, Retention: l.retention()}
	seen := map[string]bool{}
	for i := len(recent) - 1; i >= 0; i-- {
		e := recent[i]
		if e.Actor != "" && !seen[e.Actor] {
			seen[e.Actor] = true
			p.Actors = append(p.Actors, e.Actor)
		}
		if !e.matches(q) {
			continue
		}
		if p.Total >= q.offset && p.Total < q.offset+q.limit {
			p.Items = append(p.Items, e)
		}
		p.Total++
	}
	slices.Sort(p.Actors)
	if len(recent) > 0 {
		oldest := recent[0].At
		p.Oldest = &oldest
	}
	return p
}

// Spreadsheets run cells that start like a formula; a quote keeps them text.
func csvCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// Every matching entry on disk, oldest first: JSON Lines exactly as stored,
// so an unfiltered export verifies like the log, or CSV for spreadsheets.
func (l *auditLog) export(w io.Writer, q auditQuery, format string) error {
	names, err := l.files()
	if err != nil {
		return err
	}
	var cw *csv.Writer
	if format == "csv" {
		cw = csv.NewWriter(w)
		cw.Write([]string{"Time (UTC)", "Person", "Via", "Role", "Address", "Browser", "Action", "Target", "Result", "Status", "Detail", "Request"})
	}
	for _, name := range names {
		var werr error
		err := scanAudit(filepath.Join(l.dir, name), func(line []byte, e auditEntry, ok bool) bool {
			if !ok || !e.matches(q) {
				return true
			}
			if cw != nil {
				status := ""
				if e.Status != 0 {
					status = strconv.Itoa(e.Status)
				}
				werr = cw.Write([]string{e.At.Format(time.RFC3339), csvCell(e.Actor), e.Via, e.Role, e.IP, csvCell(e.Agent),
					csvCell(e.Action), csvCell(e.Target), e.Result, status, csvCell(e.Detail), csvCell(e.Request)})
			} else {
				_, werr = w.Write(append(line, '\n'))
			}
			return werr == nil
		})
		if err == nil {
			err = werr
		}
		if err != nil {
			return err
		}
	}
	if cw != nil {
		cw.Flush()
		return cw.Error()
	}
	return nil
}

type auditCheck struct {
	OK      bool       `json:"ok"`
	Entries int        `json:"entries"`
	Files   int        `json:"files"`
	From    *time.Time `json:"from,omitempty"`
	To      *time.Time `json:"to,omitempty"`
	Problem string     `json:"problem,omitempty"`
}

// Walk the whole log and check that each line follows the one before it.
// The first line kept may follow one that retention removed.
func (l *auditLog) verify() (auditCheck, error) {
	l.mu.Lock()
	l.load()
	head := l.last
	l.mu.Unlock()
	names, err := l.files()
	if err != nil {
		return auditCheck{}, err
	}
	c := auditCheck{OK: true, Files: len(names)}
	prev := ""
	for _, name := range names {
		err := scanAudit(filepath.Join(l.dir, name), func(line []byte, e auditEntry, ok bool) bool {
			if !ok {
				c.OK, c.Problem = false, fmt.Sprintf("A line in %s after entry %d is damaged.", name, c.Entries)
				return false
			}
			if c.Entries > 0 && e.Prev != prev {
				c.OK, c.Problem = false, fmt.Sprintf("The entry of %s in %s does not follow the one before it: the log was changed.", e.At.Format(time.RFC3339), name)
				return false
			}
			at := e.At
			if c.From == nil {
				c.From = &at
			}
			c.To = &at
			c.Entries++
			prev = lineHash(line)
			return true
		})
		if err != nil {
			return c, err
		}
		if !c.OK {
			return c, nil
		}
	}
	l.mu.Lock()
	now := l.last // an entry may have arrived while the files were read
	l.mu.Unlock()
	if c.Entries > 0 && prev != head && prev != now {
		c.OK, c.Problem = false, "The newest entries are not the ones OpenRDS wrote last: the log was cut short or changed."
	}
	return c, nil
}

// ---------- requests

// What a handler adds to its audit entry, or that none is wanted.
type auditNote struct {
	target, detail string
	skip           bool
}

type auditNoteKey struct{}

func withAuditNote(ctx context.Context, n *auditNote) context.Context {
	return context.WithValue(ctx, auditNoteKey{}, n)
}

func noteAudit(ctx context.Context, target, detail string) {
	if n, ok := ctx.Value(auditNoteKey{}).(*auditNote); ok {
		if target != "" {
			n.target = target
		}
		if detail != "" {
			n.detail = detail
		}
	}
}

func skipAudit(ctx context.Context) {
	if n, ok := ctx.Value(auditNoteKey{}).(*auditNote); ok {
		n.skip = true
	}
}

// The status of a reply, and the start of an error reply's text.
type auditRecorder struct {
	http.ResponseWriter
	status int
	body   []byte
}

func (r *auditRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *auditRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if r.status >= 400 && len(r.body) < 2048 {
		r.body = append(r.body, b[:min(len(b), 2048-len(r.body))]...)
	}
	return r.ResponseWriter.Write(b)
}

// Downloads still go straight from the file.
func (r *auditRecorder) ReadFrom(src io.Reader) (int64, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if rf, ok := r.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(src)
	}
	return io.Copy(struct{ io.Writer }{r.ResponseWriter}, src)
}

func (r *auditRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// Reads worth recording: they reveal secrets or carry data away.
var auditedReads = map[string]bool{
	"GET /api/instances/{name}/connection": true,
	"GET /api/backups/{id}/download":       true,
	"GET /api/audit/export":                true,
}

// What each route does, in the words of the console.
var auditActions = map[string]string{
	"POST /api/instances":                              "Create database",
	"DELETE /api/instances/{name}":                     "Delete database",
	"POST /api/instances/{name}/start":                 "Start database",
	"POST /api/instances/{name}/stop":                  "Stop database",
	"POST /api/instances/{name}/reboot":                "Reboot database",
	"POST /api/instances/{name}/modify":                "Modify database",
	"POST /api/instances/{name}/disk":                  "Resize data volume",
	"POST /api/instances/{name}/backups":               "Take snapshot",
	"POST /api/instances/{name}/password":              "Change owner password",
	"POST /api/instances/{name}/users":                 "Create database user",
	"POST /api/instances/{name}/users/{user}/password": "Change database user password",
	"DELETE /api/instances/{name}/users/{user}":        "Delete database user",
	"GET /api/instances/{name}/connection":             "Reveal credentials",
	"POST /api/instances/{name}/insights/reset":        "Reset statement statistics",
	"POST /api/instances/{name}/sessions/{id}/cancel":  "Cancel statement",
	"POST /api/instances/{name}/replicas":              "Create read replica",
	"POST /api/instances/{name}/promote":               "Promote replica",
	"POST /api/instances/{name}/move":                  "Move database",
	"POST /api/instances/{name}/restore-to-time":       "Restore to point in time",
	"POST /api/instances/{name}/upgrade":               "Upgrade engine",
	"GET /api/backups/{id}/download":                   "Download backup",
	"POST /api/backups/{id}/keep":                      "Keep backup as snapshot",
	"POST /api/backups/{id}/restore":                   "Restore backup",
	"DELETE /api/backups/{id}":                         "Delete backup",
	"PUT /api/storage":                                 "Connect backup storage",
	"DELETE /api/storage":                              "Disconnect backup storage",
	"POST /api/storage/test":                           "Test backup storage",
	"POST /api/storage/backups/{id}/import":            "Import backup from storage",
	"DELETE /api/storage/backups/{id}":                 "Delete backup copy in storage",
	"POST /api/notifications/channels":                 "Add notification channel",
	"PATCH /api/notifications/channels/{id}":           "Change notification channel",
	"DELETE /api/notifications/channels/{id}":          "Remove notification channel",
	"POST /api/notifications/channels/{id}/test":       "Send test notification",
	"PUT /api/notifications/smtp":                      "Set up email server",
	"DELETE /api/notifications/smtp":                   "Remove email server",
	"POST /api/servers":                                "Add server",
	"PUT /api/servers/{id}":                            "Change server",
	"DELETE /api/servers/{id}":                         "Remove server",
	"POST /api/servers/scan":                           "Read server host keys",
	"POST /api/servers/{id}/detect":                    "Detect server addresses",
	"POST /api/users":                                  "Invite user",
	"PATCH /api/users/{id}":                            "Change user",
	"POST /api/users/{id}/reset":                       "Reset password",
	"DELETE /api/users/{id}":                           "Delete user",
	"POST /api/users/{id}/signout":                     "Sign user out everywhere",
	"DELETE /api/users/{id}/sessions/{session}":        "End user’s session",
	"PATCH /api/account":                               "Rename account",
	"POST /api/account/password":                       "Change password",
	"POST /api/account/signout":                        "Sign out other sessions",
	"DELETE /api/account/sessions/{id}":                "End session",
	"DELETE /api/session":                              "Sign out",
	"POST /api/session/confirm":                        "Confirm password",
	"PUT /api/security":                                "Change security settings",
	"GET /api/audit/export":                            "Export audit log",
}

// Who acted, as the audit log names them.
func auditActor(id identity) (actor, via string) {
	switch {
	case id.Client != "":
		return id.Client, "command line"
	case id.Token:
		return "API key", "API key"
	default:
		return id.Username, "console"
	}
}

// An entry with who and where filled in from the request.
func auditFrom(ctx context.Context, action, target, result, detail string) auditEntry {
	info := requestInfoFrom(ctx)
	e := auditEntry{IP: info.IP, Agent: info.Agent, Action: action, Target: target, Result: result, Detail: detail}
	if id, ok := identityFrom(ctx); ok {
		e.Actor, e.Via = auditActor(id)
		e.ActorID, e.Role = id.ID, id.Role
	}
	return e
}

func resultOf(status int) string {
	switch {
	case status < 400:
		return "success"
	case status == 401 || status == 403:
		return "denied"
	default:
		return "failure"
	}
}

// Record a request the API answered: every change, sensitive reads, and
// anything refused for want of a role.
func (m *manager) auditRequest(r *http.Request, status int, body []byte, note *auditNote) {
	if note.skip || r.Pattern == "" {
		return
	}
	if status == 0 {
		status = http.StatusOK
	}
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	if read && !auditedReads[r.Pattern] && status != http.StatusForbidden {
		return
	}
	action := auditActions[r.Pattern]
	if action == "" {
		action = strings.Replace(r.Pattern, " /api/", " ", 1)
	}
	target := note.target
	if target == "" {
		target = r.PathValue("name")
		if u := r.PathValue("user"); u != "" {
			target += " · user " + u
		}
	}
	if target == "" {
		target = r.PathValue("id")
	}
	detail := note.detail
	if status >= 400 {
		var reply struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &reply) == nil && reply.Error != "" {
			detail = reply.Error
		}
	}
	e := auditFrom(r.Context(), action, target, resultOf(status), detail)
	e.Status, e.Request = status, r.Method+" "+r.URL.Path
	m.audit.add(e)
}

// ---------- routes

func auditRoutes(add func(string, int, endpoint), m *manager) {
	add("GET /api/audit", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		q, err := readAuditQuery(r.URL.Query())
		if err == nil {
			sendJSON(w, 200, m.audit.query(q))
		}
		return err
	})
	add("GET /api/audit/export", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		q, err := readAuditQuery(r.URL.Query())
		if err != nil {
			return err
		}
		format := r.URL.Query().Get("format")
		if format == "" {
			format = "csv"
		}
		kind, ext := "text/csv; charset=utf-8", "csv"
		switch format {
		case "csv":
		case "json":
			kind, ext = "application/x-ndjson", "jsonl"
		default:
			return fail(400, "Set format to csv or json.")
		}
		noteAudit(r.Context(), "", "Format: "+format)
		w.Header().Set("Content-Type", kind)
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="openrds-audit-%s.%s"`, time.Now().UTC().Format("2006-01-02"), ext))
		return m.audit.export(w, q, format)
	})
	add("GET /api/audit/verify", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		c, err := m.audit.verify()
		if err == nil {
			sendJSON(w, 200, c)
		}
		return err
	})
}
