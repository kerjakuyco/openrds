package main

// Scoped access: an operator or viewer can be limited to some databases,
// chosen by tag, by server or by name. A database is in reach when any rule
// matches it. Everything else is hidden from them: those databases, their
// backups and their events, and the API answers as if they didn't exist.
// Administrators always reach everything.

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
)

const maxScopeRules = 20

type tagRule struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type accessScope struct {
	Tags    []tagRule `json:"tags,omitempty"`    // databases with any of these tags
	Servers []string  `json:"servers,omitempty"` // or on any of these servers; "local" is the console's own
	Names   []string  `json:"names,omitempty"`   // or with any of these names; one ending in * is a prefix
}

// allows reports whether a database is in reach. A nil scope reaches all.
func (s *accessScope) allows(name string, tags map[string]string, server string) bool {
	if s == nil {
		return true
	}
	for _, t := range s.Tags {
		if v, ok := tags[t.Key]; ok && v == t.Value {
			return true
		}
	}
	for _, id := range s.Servers {
		if sameServer(id, server) {
			return true
		}
	}
	for _, n := range s.Names {
		if prefix, ok := strings.CutSuffix(n, "*"); ok && strings.HasPrefix(name, prefix) || n == name {
			return true
		}
	}
	return false
}

// "env=staging, the server ams-1 or names starting with staging-"
func (s *accessScope) describe(serverName func(string) string) string {
	if s == nil {
		return "all databases"
	}
	var parts []string
	for _, t := range s.Tags {
		parts = append(parts, t.Key+"="+t.Value)
	}
	for _, id := range s.Servers {
		parts = append(parts, "server "+serverName(id))
	}
	for _, n := range s.Names {
		if prefix, ok := strings.CutSuffix(n, "*"); ok {
			parts = append(parts, "names starting with "+prefix)
		} else {
			parts = append(parts, n)
		}
	}
	return strings.Join(parts, ", ")
}

// cleanScope checks a scope an administrator sets: nil or empty rules mean
// all databases.
func (m *manager) cleanScope(s *accessScope) (*accessScope, error) {
	if s == nil || len(s.Tags)+len(s.Servers)+len(s.Names) == 0 {
		return nil, nil
	}
	if len(s.Tags) > maxScopeRules || len(s.Servers) > maxScopeRules || len(s.Names) > maxScopeRules {
		return nil, fail(400, fmt.Sprintf("Use at most %d tags, %d servers and %d names.", maxScopeRules, maxScopeRules, maxScopeRules))
	}
	out := &accessScope{}
	for _, t := range s.Tags {
		t.Key, t.Value = strings.TrimSpace(t.Key), strings.TrimSpace(t.Value)
		if !tagKeyPattern.MatchString(t.Key) || !tagValuePattern.MatchString(t.Value) {
			return nil, fail(400, "Tag keys have 1–128 characters and values up to 256: letters, digits, spaces and _ . : / = + - @.")
		}
		if !slices.Contains(out.Tags, t) {
			out.Tags = append(out.Tags, t)
		}
	}
	known := m.serverList()
	for _, id := range s.Servers {
		if id == "" {
			id = localServer
		}
		if !slices.ContainsFunc(known, func(k server) bool { return k.ID == id }) {
			return nil, fail(400, "There is no server "+id+".")
		}
		if !slices.Contains(out.Servers, id) {
			out.Servers = append(out.Servers, id)
		}
	}
	for _, n := range s.Names {
		n = strings.TrimSpace(n)
		base, prefix := strings.CutSuffix(n, "*")
		if prefix && (base == "" || strings.Contains(base, "*") || !namePrefix(base)) || !prefix && !namePattern.MatchString(n) {
			return nil, fail(400, "Use database names, or the start of one followed by *, such as staging-*.")
		}
		if !slices.Contains(out.Names, n) {
			out.Names = append(out.Names, n)
		}
	}
	return out, nil
}

// Whether s could start a database name.
func namePrefix(s string) bool {
	return len(s) <= 40 && s[0] >= 'a' && s[0] <= 'z' && !strings.ContainsFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-'
	})
}

func (m *manager) serverLabel(id string) string {
	for _, s := range m.serverList() {
		if sameServer(s.ID, id) {
			if s.Name != "" {
				return s.Name
			}
			break
		}
	}
	if sameServer(id, localServer) {
		return "this server"
	}
	return id
}

// The scope of the request's identity; nil for everyone unscoped, as are
// administrators, the API key and the scheduler.
func scopeFrom(ctx context.Context) *accessScope {
	id, ok := identityFrom(ctx)
	if !ok || id.level() >= roleAdmin {
		return nil
	}
	return id.Scope
}

var errNoInstance = fail(404, "Database instance not found.")

// inReach refuses a database outside the request's scope as if it didn't exist.
func (m *manager) inReach(ctx context.Context, name string) error {
	s := scopeFrom(ctx)
	if s == nil {
		return nil
	}
	r, err := m.record(name)
	if err != nil {
		return err
	}
	if !s.allows(r.Name, r.Tags, r.Server) {
		return errNoInstance
	}
	return nil
}

// allowNew refuses a database the request would create, or a change to
// one, that ends outside its scope.
func (m *manager) allowNew(ctx context.Context, name string, tags map[string]string, server string) error {
	s := scopeFrom(ctx)
	if s.allows(name, tags, server) {
		return nil
	}
	return fail(403, "That database would be outside your access: "+s.describe(m.serverLabel)+". Ask an administrator for more.")
}

// The rule for one request: which databases, backups and events it may see.
// Databases that are gone are judged by what their backups recorded.
type reach struct {
	scope *accessScope
	live  map[string]record // by name
	user  string            // the account's own events stay visible
}

func (m *manager) reachOf(ctx context.Context) (*reach, error) {
	s := scopeFrom(ctx)
	if s == nil {
		return nil, nil
	}
	all, err := m.records()
	if err != nil {
		return nil, err
	}
	id, _ := identityFrom(ctx)
	x := &reach{scope: s, live: make(map[string]record, len(all)), user: id.Username}
	for _, r := range all {
		x.live[r.Name] = r
	}
	return x, nil
}

func (x *reach) database(name string) bool {
	if x == nil {
		return true
	}
	if r, ok := x.live[name]; ok {
		return x.scope.allows(r.Name, r.Tags, r.Server)
	}
	return x.scope.allows(name, nil, "\x00") // gone: only a name rule reaches it
}

// A backup follows its database while that exists, then what it recorded.
func (x *reach) backup(b *backup) bool {
	if x == nil {
		return true
	}
	if r, ok := x.live[b.Name]; ok {
		return x.scope.allows(r.Name, r.Tags, r.Server)
	}
	server := b.Server
	if server == "" && b.Tags == nil {
		server = "\x00" // recorded before backups kept these: only a name rule reaches it
	}
	return x.scope.allows(b.Name, b.Tags, server)
}

func (x *reach) event(e *event) bool {
	switch {
	case x == nil:
		return true
	case e.Kind == "user":
		return e.Name == x.user
	case e.Kind == "":
		return x.database(e.Name)
	}
	return false // servers and the console itself
}

// scoped wraps a route about one database or backup so that it answers 404
// for one outside the request's scope.
func (m *manager) scoped(pattern string, h endpoint) endpoint {
	_, path, _ := strings.Cut(pattern, " ")
	switch {
	case strings.HasPrefix(path, "/api/instances/{name}"):
		return func(w http.ResponseWriter, r *http.Request) error {
			if err := m.inReach(r.Context(), r.PathValue("name")); err != nil {
				return err
			}
			return h(w, r)
		}
	case strings.HasPrefix(path, "/api/backups/{id}"):
		return func(w http.ResponseWriter, r *http.Request) error {
			if x, err := m.reachOf(r.Context()); err != nil {
				return err
			} else if x != nil {
				b, err := m.backup(r.PathValue("id"))
				if err != nil {
					return err
				}
				if !x.backup(&b) {
					return fail(404, "Backup not found.")
				}
			}
			return h(w, r)
		}
	case strings.HasPrefix(path, "/api/storage/backups/{id}"):
		return func(w http.ResponseWriter, r *http.Request) error {
			if x, err := m.reachOf(r.Context()); err != nil {
				return err
			} else if x != nil {
				list, err := m.remoteBackups(r.Context())
				if err != nil {
					return err
				}
				i := slices.IndexFunc(list, func(b remoteBackup) bool { return b.ID == r.PathValue("id") })
				if i < 0 || !x.backup(&list[i].backup) {
					return fail(404, "Backup not found in storage.")
				}
			}
			return h(w, r)
		}
	}
	return h
}

// ---------- the lists, cut to the request's scope

func (x *reach) instances(list []instanceView) []instanceView {
	if x == nil {
		return list
	}
	return slices.DeleteFunc(list, func(v instanceView) bool { return !x.scope.allows(v.Name, v.Tags, v.Server) })
}

func (x *reach) servers(list []serverView) {
	if x == nil {
		return
	}
	for i := range list {
		list[i].Databases = slices.DeleteFunc(list[i].Databases, func(name string) bool { return !x.database(name) })
	}
}

func (x *reach) disks(v *serverDisks) {
	if x == nil {
		return
	}
	mine := func(names []string) []string {
		return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return !x.database(name) })
	}
	if v.System != nil {
		sys := *v.System
		sys.Databases = mine(sys.Databases)
		v.System = &sys
	}
	for i := range v.Disks {
		v.Disks[i].Databases, v.Disks[i].Moving = mine(v.Disks[i].Databases), mine(v.Disks[i].Moving)
	}
}

func (x *reach) patches(v *patchesView) {
	if x == nil {
		return
	}
	for i := range v.Servers {
		images := v.Servers[i].Images[:0]
		for _, img := range v.Servers[i].Images {
			img.Databases = slices.DeleteFunc(img.Databases, func(d patchDatabase) bool { return !x.database(d.Name) })
			if len(img.Databases) > 0 {
				images = append(images, img)
			}
		}
		v.Servers[i].Images = images
	}
}

func (x *reach) alarms(v *alarmsView) {
	if x == nil {
		return
	}
	v.Firing = slices.DeleteFunc(v.Firing, func(f firingAlarm) bool { return !x.database(f.Database) })
	rules := []alarmView{}
	for _, a := range v.Rules {
		if len(a.Databases) > 0 { // a rule for other databases only isn't theirs to see
			a.Databases = slices.DeleteFunc(slices.Clone(a.Databases), func(name string) bool { return !x.database(name) })
			if len(a.Databases) == 0 {
				continue
			}
		}
		a.Firing = 0
		for _, f := range v.Firing {
			if f.Rule == a.ID {
				a.Firing++
			}
		}
		rules = append(rules, a)
	}
	v.Rules = rules
}

func (x *reach) remote(list []remoteBackup) []remoteBackup {
	if x == nil {
		return list
	}
	return slices.DeleteFunc(list, func(b remoteBackup) bool { return !x.backup(&b.backup) })
}

// ---------- routes

func scopeRoutes(add func(string, int, endpoint), m *manager, a auth) {
	add("PUT /api/users/{id}/scope", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		var body *accessScope
		if err := decode(w, r, &body); err != nil {
			return err
		}
		s, err := m.cleanScope(body)
		if err != nil {
			return err
		}
		before, after, err := a.accounts.setScope(r.PathValue("id"), s)
		if err != nil {
			return err
		}
		if reflect.DeepEqual(before.Scope, after.Scope) {
			skipAudit(r.Context()) // nothing changed
			sendJSON(w, 200, after.view())
			return nil
		}
		detail := "Access: " + before.Scope.describe(m.serverLabel) + " → " + after.Scope.describe(m.serverLabel)
		noteAudit(r.Context(), after.Username, detail)
		m.noteUser(r.Context(), after.Username, "Change access", detail)
		sendJSON(w, 200, after.view())
		return nil
	})
}
