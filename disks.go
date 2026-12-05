package main

// Disks attached to a server, such as the volumes VPS providers sell as
// add-ons. OpenRDS finds them, formats or adopts them, mounts them at boot
// and grows them after the provider enlarges them. Each database keeps its
// data on one disk: the system disk, where Docker keeps its volumes, or one
// of these. The work on the server itself is in disk-helper.sh.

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
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// How often every server's disks are read in the background: for the disk
	// space alarm, to mount a disk that is back and to grow an enlarged one.
	diskScanEvery = 5 * time.Minute
	// A reading this recent answers "check again", so a double click reads
	// the disks once.
	diskScanFresh = 3 * time.Second
)

var (
	diskIDPattern   = regexp.MustCompile(`^d[0-9a-f]{8}$`)
	diskPathPattern = regexp.MustCompile(`^(/[A-Za-z0-9._-]+)+$`)
	diskUUIDPattern = regexp.MustCompile(`^[0-9A-Fa-f-]{8,36}$`)
)

type disk struct {
	ID     string `json:"id"`
	Server string `json:"server"` // "local" for the console's own server
	Name   string `json:"name"`
	// The filesystem's UUID finds the disk again when the server names its
	// devices differently, as after a restart.
	UUID   string `json:"uuid"`
	FSType string `json:"fsType"`
	Path   string `json:"path"` // where it is mounted on the server
	// OpenRDS mounted it, keeps its fstab entry and unmounts it when it is
	// released. Otherwise someone else mounts it, such as the provider.
	Managed bool      `json:"managed"`
	Added   time.Time `json:"addedAt"`
}

// Everything of OpenRDS's on a disk is under openrds/.
func (d disk) root() string                    { return d.Path + "/openrds" }
func (d disk) volumePath(volume string) string { return d.root() + "/volumes/" + volume }
func (d disk) imagesPath() string              { return d.root() + "/images" }

type diskState struct {
	mu      sync.Mutex
	loaded  bool
	list    map[string]disk
	views   map[string]serverDisks // the latest reading of each server
	ops     map[string]*sync.Mutex // one change at a time on each server
	watched time.Time
	watch   sync.Mutex
}

func (m *manager) disksDir() string { return filepath.Join(m.dir, "disks") }

func (m *manager) loadDisks() {
	if m.disks.loaded {
		return
	}
	m.disks.list = map[string]disk{}
	entries, _ := os.ReadDir(m.disksDir())
	for _, e := range entries {
		var d disk
		if strings.HasSuffix(e.Name(), ".json") && readJSON(filepath.Join(m.disksDir(), e.Name()), &d) == nil && diskIDPattern.MatchString(d.ID) {
			m.disks.list[d.ID] = d
		}
	}
	m.disks.loaded = true
}

// The disks of one server, or of every server when server is empty, by name.
func (m *manager) diskList(server string) []disk {
	m.disks.mu.Lock()
	defer m.disks.mu.Unlock()
	m.loadDisks()
	var out []disk
	for _, d := range m.disks.list {
		if server == "" || sameServer(d.Server, server) {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b disk) int {
		return strings.Compare(strings.ToLower(a.Name)+a.ID, strings.ToLower(b.Name)+b.ID)
	})
	return out
}

func (m *manager) disk(id string) (disk, bool) {
	m.disks.mu.Lock()
	defer m.disks.mu.Unlock()
	m.loadDisks()
	d, ok := m.disks.list[id]
	return d, ok
}

func (m *manager) saveDisk(d disk) error {
	if err := os.MkdirAll(m.disksDir(), 0700); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(m.disksDir(), d.ID+".json"), d); err != nil {
		return err
	}
	m.disks.mu.Lock()
	m.loadDisks()
	m.disks.list[d.ID] = d
	m.disks.mu.Unlock()
	return nil
}

func (m *manager) forgetDisk(id string) error {
	if err := os.Remove(filepath.Join(m.disksDir(), id+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	m.disks.mu.Lock()
	m.loadDisks()
	delete(m.disks.list, id)
	m.disks.mu.Unlock()
	return nil
}

func (m *manager) diskLock(server string) *sync.Mutex {
	m.disks.mu.Lock()
	defer m.disks.mu.Unlock()
	if m.disks.ops == nil {
		m.disks.ops = map[string]*sync.Mutex{}
	}
	l, ok := m.disks.ops[serverOrLocal(server)]
	if !ok {
		l = &sync.Mutex{}
		m.disks.ops[serverOrLocal(server)] = l
	}
	return l
}

// Tests stand in loop devices backed by files in this folder for disks.
func diskTestLoops() string { return env("OPENRDS_DISK_TEST_LOOPS", "") }

// Where OpenRDS mounts the disks it formats. Tests on Docker Desktop move it
// under /var/lib: Desktop refuses bind mounts from /mnt.
func diskMountRoot() string { return env("OPENRDS_DISK_TEST_ROOT", "/mnt/openrds") }

// Run the disk helper on a server: privileged and in the host's PID
// namespace, which takes it into the host's mount namespace and /proc/1/root.
func (m *manager) runDiskHelper(ctx context.Context, server string, vars, mounts []string, out io.Writer, command string) error {
	args := []string{"run", "--rm", "--privileged", "--pid=host", "--network=none", "--pull=never"}
	for _, mount := range mounts {
		args = append(args, "--mount", mount)
	}
	vars = slices.Clone(vars)
	if loops := diskTestLoops(); loops != "" {
		vars = append(vars, "OPENRDS_TEST_LOOPS="+loops)
	}
	if fstab := env("OPENRDS_DISK_TEST_FSTAB", ""); fstab != "" {
		vars = append(vars, "OPENRDS_FSTAB="+fstab)
	}
	for _, v := range vars {
		args = append(args, "--env", v)
	}
	args = append(args, diskHelperImage(), command)
	if err := m.dockerFor(serverOrLocal(server)).run(ctx, nil, nil, out, args...); err != nil {
		return helperError{err}
	}
	return nil
}

// The helper's own words, without the prefix the Docker runner adds.
type helperError struct{ err error }

func (e helperError) Error() string { return strings.TrimPrefix(e.err.Error(), "docker: ") }
func (e helperError) Unwrap() error { return e.err }

func (d disk) vars() []string {
	return []string{"OPENRDS_DISK_ID=" + d.ID, "OPENRDS_PATH=" + d.Path, "OPENRDS_UUID=" + d.UUID}
}

// ---------- reading a server's disks

type blockDevice struct {
	Name     string        `json:"name"`
	KName    string        `json:"kname"`
	Path     string        `json:"path"`
	Number   string        `json:"maj:min"`
	Type     string        `json:"type"`
	Size     int64         `json:"size"`
	FSType   string        `json:"fstype"`
	PTType   string        `json:"pttype"`
	UUID     string        `json:"uuid"`
	Label    string        `json:"label"`
	Model    string        `json:"model"`
	Serial   string        `json:"serial"`
	RO       bool          `json:"ro"`
	RM       bool          `json:"rm"`
	Parent   string        `json:"pkname"`
	Children []blockDevice `json:"children,omitempty"`
}

type mountEntry struct {
	Number string // the device, as major:minor
	Root   string // the folder of the filesystem mounted here; / for all of it
	Path   string
	FSType string
}

type fsSpace struct {
	Size, Used, Free int64 // free as df's Avail: what a database can still use
	Marker           string
	Path             string
}

type diskScan struct {
	Root    string // Docker's data root
	Devices []blockDevice
	Loops   map[string]string // loop device → its backing file
	Mounts  []mountEntry
	Swaps   map[string]bool
	Holders map[string]bool   // devices LVM, RAID or encryption hold
	ByID    map[string]string // device → its most telling /dev/disk/by-id name
	Space   map[string]fsSpace
	Docker  *fsSpace
	Systemd bool
}

func unescapeMount(s string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(s)
}

// How telling a /dev/disk/by-id name is: a provider's volume name beats a
// bus name, and a WWN or EUI says nothing to a person.
func byIDRank(name string) int {
	switch {
	case strings.HasPrefix(name, "wwn-"), strings.HasPrefix(name, "nvme-eui."), strings.HasPrefix(name, "nvme-nvme."), strings.Contains(name, "-part"):
		return 0
	case strings.Contains(name, "Volume") || strings.Contains(name, "_vol"):
		return 3
	case strings.HasPrefix(name, "scsi-0"), strings.HasPrefix(name, "virtio-"):
		return 2
	}
	return 1
}

func parseScan(out string) (diskScan, error) {
	s := diskScan{Loops: map[string]string{}, Swaps: map[string]bool{}, Holders: map[string]bool{}, ByID: map[string]string{}, Space: map[string]fsSpace{}}
	sections := map[string][]string{}
	current := ""
	for _, line := range strings.Split(out, "\n") {
		if name, ok := strings.CutPrefix(line, "== "); ok {
			current = strings.TrimSpace(name)
			sections[current] = nil
			continue
		}
		if current != "" {
			sections[current] = append(sections[current], line)
		}
	}
	lsblk, ok := sections["lsblk"]
	if !ok {
		return s, errors.New("the disk helper did not list the server's devices")
	}
	var tree struct {
		Devices []blockDevice `json:"blockdevices"`
	}
	if err := json.Unmarshal([]byte(strings.Join(lsblk, "\n")), &tree); err != nil {
		return s, fmt.Errorf("reading the server's devices: %w", err)
	}
	seen := map[string]bool{}
	var walk func([]blockDevice, string)
	walk = func(list []blockDevice, parent string) {
		for _, d := range list {
			children := d.Children
			d.Children = nil
			if d.KName == "" {
				d.KName = d.Name
			}
			if d.Parent == "" {
				d.Parent = parent
			}
			d.Model, d.Serial = strings.TrimSpace(d.Model), strings.TrimSpace(d.Serial)
			if !seen[d.KName] { // a device held by two others is listed under both
				seen[d.KName] = true
				s.Devices = append(s.Devices, d)
			}
			walk(children, d.KName)
		}
	}
	walk(tree.Devices, "")
	var loops struct {
		List []struct {
			Name string `json:"name"`
			Back string `json:"back-file"`
		} `json:"loopdevices"`
	}
	if json.Unmarshal([]byte(strings.Join(sections["loops"], "\n")), &loops) == nil {
		for _, l := range loops.List {
			s.Loops[strings.TrimPrefix(l.Name, "/dev/")] = strings.TrimSpace(l.Back)
		}
	}
	for _, line := range sections["mounts"] {
		before, after, ok := strings.Cut(line, " - ")
		f, post := strings.Fields(before), strings.Fields(after)
		if !ok || len(f) < 5 || len(post) < 1 {
			continue
		}
		s.Mounts = append(s.Mounts, mountEntry{Number: f[2], Root: unescapeMount(f[3]), Path: unescapeMount(f[4]), FSType: post[0]})
	}
	for i, line := range sections["swaps"] {
		if f := strings.Fields(line); i > 0 && len(f) > 0 {
			s.Swaps[f[0]] = true
		}
	}
	for _, line := range sections["holders"] {
		if name := strings.TrimSpace(line); name != "" {
			s.Holders[name] = true
		}
	}
	for _, line := range sections["byid"] {
		name, target, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		dev := filepath.Base(target)
		if have, ok := s.ByID[dev]; !ok || byIDRank(name) > byIDRank(have) {
			if byIDRank(name) > 0 {
				s.ByID[dev] = name
			}
		}
	}
	statfs := func(f []string) (fsSpace, bool) {
		var n [4]int64
		for i := range n {
			v, err := strconv.ParseInt(f[i], 10, 64)
			if err != nil || v < 0 {
				return fsSpace{}, false
			}
			n[i] = v
		}
		bs, blocks, free, avail := n[0], n[1], n[2], n[3]
		return fsSpace{Size: bs * blocks, Used: bs * (blocks - free), Free: bs * avail}, blocks >= free
	}
	for _, line := range sections["space"] {
		f := strings.SplitN(strings.TrimSpace(line), " ", 7)
		if len(f) < 7 {
			continue
		}
		if sp, ok := statfs(f[1:5]); ok {
			sp.Path = f[6]
			if f[5] != "-" {
				sp.Marker = f[5]
			}
			s.Space[f[0]] = sp
		}
	}
	if lines := sections["docker"]; len(lines) > 0 {
		if f := strings.Fields(lines[0]); len(f) == 4 {
			if sp, ok := statfs(f); ok {
				s.Docker = &sp
			}
		}
	}
	if lines := sections["systemd"]; len(lines) > 0 {
		s.Systemd = strings.TrimSpace(lines[0]) == "yes"
	}
	return s, nil
}

// Mount points that belong to the system: a disk with one of them holds the
// operating system, and OpenRDS leaves all of it alone.
func systemMount(path string) bool {
	switch path {
	case "/", "/efi", "/home", "/root", "/tmp", "/etc", "/opt", "/nix", "/var", "/var/lib":
		return true
	}
	for _, prefix := range []string{"/boot", "/usr", "/var/log", "/var/lib/docker", "/var/lib/containerd", "/proc", "/sys", "/dev", "/run", "/snap", "/oldroot"} {
		if path == prefix || strings.HasPrefix(path, prefix+"/") || prefix == "/boot" && strings.HasPrefix(path, "/boot") {
			return true
		}
	}
	return false
}

// The mount that holds a path: the deepest one above it.
func mountOf(mounts []mountEntry, path string) *mountEntry {
	var best *mountEntry
	for i, mt := range mounts {
		if path == mt.Path || mt.Path == "/" || strings.HasPrefix(path, mt.Path+"/") {
			if best == nil || len(mt.Path) >= len(best.Path) {
				best = &mounts[i]
			}
		}
	}
	return best
}

var diskProviders = []struct{ match, title, cut string }{
	{"HC_Volume_", "Hetzner volume", "HC_Volume_"},
	{"DO_Volume_", "DigitalOcean volume", "DO_Volume_"},
	{"Linode_Volume_", "Linode volume", "Linode_Volume_"},
	{"Amazon_Elastic_Block_Store", "Amazon EBS volume", ""},
	{"Amazon Elastic Block Store", "Amazon EBS volume", ""},
	{"PersistentDisk", "Google persistent disk", ""},
	{"Msft", "Azure disk", ""},
	{"Virtual_Disk", "Virtual disk", ""},
	{"QEMU", "Virtual disk", ""},
}

// What a person calls the device, and a name to suggest for it.
func describeDevice(d blockDevice, byID string) (title, suggest string) {
	hay := byID + " " + d.Model + " " + d.Serial
	for _, p := range diskProviders {
		if !strings.Contains(hay, p.match) {
			continue
		}
		title = p.title
		if p.cut != "" {
			if _, rest, ok := strings.Cut(byID, p.cut); ok {
				suggest = rest
				if p.cut == "HC_Volume_" {
					suggest = "volume-" + rest
				}
			}
		}
		if strings.HasPrefix(d.Serial, "vol") && strings.Contains(p.title, "EBS") {
			suggest = "vol-" + strings.TrimPrefix(strings.TrimPrefix(d.Serial, "vol"), "-")
		}
		break
	}
	if title == "" {
		title = strings.TrimSpace(strings.ReplaceAll(d.Model, "_", " "))
	}
	if title == "" {
		title = "Disk"
	}
	if suggest != "" && !serverNamePattern.MatchString(suggest) {
		suggest = ""
	}
	return title, suggest
}

// Whether the provider made the device larger than its filesystem: more
// than the filesystem's own overhead.
func growable(device, filesystem int64) bool {
	return filesystem > 0 && device-filesystem > max(1<<30, device/20)
}

type systemDisk struct {
	Device    string   `json:"device,omitempty"`
	Path      string   `json:"path"` // Docker's data root
	SizeBytes int64    `json:"sizeBytes"`
	UsedBytes int64    `json:"usedBytes"`
	FreeBytes int64    `json:"freeBytes"`
	Databases []string `json:"databases"`
}

type diskView struct {
	disk
	// ready; unmounted, missing (not attached) or conflict (two disks with its
	// filesystem, or another one where it should be); unknown before a reading.
	State       string   `json:"state"`
	Problem     string   `json:"problem,omitempty"`
	Device      string   `json:"device,omitempty"`
	Model       string   `json:"model,omitempty"`
	DeviceBytes int64    `json:"deviceBytes,omitempty"`
	SizeBytes   int64    `json:"sizeBytes,omitempty"`
	UsedBytes   int64    `json:"usedBytes,omitempty"`
	FreeBytes   int64    `json:"freeBytes,omitempty"`
	Growable    bool     `json:"growable"`
	Databases   []string `json:"databases"`
	Moving      []string `json:"moving,omitempty"` // databases set to move here in their maintenance window
}

// A device OpenRDS could use, and how: format (empty), keep (a filesystem to
// mount, data kept), adopt (mounted by someone else) or erase (format over
// what is on it, once a person types its name). Without actions, Note says why.
type diskCandidate struct {
	Device    string   `json:"device"`
	Kind      string   `json:"kind"` // disk or partition
	SizeBytes int64    `json:"sizeBytes"`
	FSType    string   `json:"fsType,omitempty"`
	Label     string   `json:"label,omitempty"`
	Model     string   `json:"model"`
	Mount     string   `json:"mount,omitempty"`
	UsedBytes int64    `json:"usedBytes,omitempty"`
	FreeBytes int64    `json:"freeBytes,omitempty"`
	Actions   []string `json:"actions"`
	Note      string   `json:"note,omitempty"`
	Suggested string   `json:"suggestedName,omitempty"`
}

type serverDisks struct {
	Server    string          `json:"server"`
	System    *systemDisk     `json:"system,omitempty"`
	Disks     []diskView      `json:"disks"`
	Found     []diskCandidate `json:"found"`
	CheckedAt time.Time       `json:"checkedAt,omitzero"`
	Problem   string          `json:"problem,omitempty"`
	// systemd mounts the disks OpenRDS formats at boot, before Docker starts.
	// Without it OpenRDS mounts them when it starts their databases.
	BootMounts bool `json:"bootMounts"`
}

func hasFS(t string) bool { return t == "ext4" || t == "xfs" }

// What the scan says about the server's disks: the system disk, the disks
// OpenRDS uses, and the devices it could use. dbs lists the databases on
// each disk, by disk ID ("" for the system disk).
func (s diskScan) view(disks []disk, dbs map[string][]string, testLoops string) serverDisks {
	v := serverDisks{Disks: []diskView{}, Found: []diskCandidate{}, BootMounts: s.Systemd}
	byName := map[string]blockDevice{}
	byNumber := map[string]string{}
	children := map[string][]string{}
	for _, d := range s.Devices {
		byName[d.KName] = d
		byNumber[d.Number] = d.KName
		if d.Parent != "" {
			children[d.Parent] = append(children[d.Parent], d.KName)
		}
	}
	top := func(name string) string {
		for i := 0; i < 8; i++ {
			d, ok := byName[name]
			if !ok || d.Parent == "" {
				break
			}
			name = d.Parent
		}
		return name
	}
	mounts := map[string][]mountEntry{}
	for _, mt := range s.Mounts {
		mounts[mt.Number] = append(mounts[mt.Number], mt)
	}
	// Disks with the system or Docker's data on them.
	system := map[string]bool{}
	root := mountOf(s.Mounts, s.Root)
	for _, mt := range s.Mounts {
		if name, ok := byNumber[mt.Number]; ok && (systemMount(mt.Path) || root != nil && mt.Number == root.Number) {
			system[top(name)] = true
		}
	}
	if s.Root != "" && s.Docker != nil {
		sys := &systemDisk{Path: s.Root, SizeBytes: s.Docker.Size, UsedBytes: s.Docker.Used, FreeBytes: s.Docker.Free, Databases: dbs[""]}
		if root != nil {
			if name, ok := byNumber[root.Number]; ok {
				sys.Device = "/dev/" + name
			}
		}
		if sys.Databases == nil {
			sys.Databases = []string{}
		}
		v.System = sys
	}
	registered := map[string]bool{}
	for _, dk := range disks {
		registered[dk.UUID] = true
		dv := diskView{disk: dk, Databases: dbs[dk.ID]}
		if dv.Databases == nil {
			dv.Databases = []string{}
		}
		var matches []blockDevice
		for _, d := range s.Devices {
			if d.UUID != "" && strings.EqualFold(d.UUID, dk.UUID) {
				matches = append(matches, d)
			}
		}
		switch len(matches) {
		case 0:
			dv.State, dv.Problem = "missing", "Not attached to the server. Attach it again at your provider."
		case 1:
			dev := matches[0]
			dv.Device, dv.DeviceBytes = "/dev/"+dev.KName, dev.Size
			dv.Model, _ = describeDevice(dev, s.ByID[dev.KName])
			var at *mountEntry
			for i, mt := range s.Mounts {
				if mt.Path == dk.Path && mt.Root == "/" {
					at = &s.Mounts[i]
				}
			}
			sp, measured := s.Space[dev.Number]
			switch {
			case at == nil:
				dv.State, dv.Problem = "unmounted", "Not mounted at "+dk.Path+"."
			case at.Number != dev.Number:
				dv.State, dv.Problem = "conflict", "Another filesystem is mounted at "+dk.Path+"."
			case !measured || sp.Marker != dk.ID:
				dv.State, dv.Problem = "conflict", "OpenRDS's folder is missing on the disk."
			default:
				dv.State = "ready"
				dv.SizeBytes, dv.UsedBytes, dv.FreeBytes = sp.Size, sp.Used, sp.Free
				dv.Growable = growable(dev.Size, sp.Size) && dev.Type != "part"
			}
		default:
			dv.State, dv.Problem = "conflict", "More than one disk has this filesystem, such as a copy of the volume. Detach the copy."
		}
		v.Disks = append(v.Disks, dv)
	}
	for _, d := range s.Devices {
		if d.Size <= 0 || d.RO || d.RM {
			continue
		}
		kind := "disk"
		switch d.Type {
		case "disk":
		case "part":
			kind = "partition"
		case "loop":
			if back := s.Loops[d.KName]; testLoops == "" || !strings.HasPrefix(back, testLoops+"/") {
				continue
			}
		default:
			continue // LVM volumes, RAID arrays, encrypted devices, CD drives
		}
		if strings.HasPrefix(d.KName, "zram") || strings.HasPrefix(d.KName, "nbd") || strings.HasPrefix(d.KName, "ram") || system[top(d.KName)] {
			continue
		}
		if d.UUID != "" && registered[d.UUID] {
			continue // one of OpenRDS's disks, listed above
		}
		c := diskCandidate{Device: "/dev/" + d.KName, Kind: kind, SizeBytes: d.Size, FSType: d.FSType, Label: d.Label, Actions: []string{}}
		c.Model, c.Suggested = describeDevice(d, s.ByID[d.KName])
		inUse := func(name string) string {
			dev := byName[name]
			switch {
			case s.Holders[name]:
				return "In use by LVM, RAID or encryption."
			case s.Swaps["/dev/"+name]:
				return "Used as swap."
			case slices.Contains([]string{"LVM2_member", "linux_raid_member", "crypto_LUKS", "swap", "zfs_member", "bcache"}, dev.FSType):
				return "Holds " + dev.FSType + " data."
			}
			return ""
		}
		var partBusy string
		for _, child := range children[d.KName] {
			if why := inUse(child); why != "" {
				partBusy = why
			} else if len(mounts[byName[child].Number]) > 0 {
				partBusy = "A partition on it is mounted."
			}
		}
		var at *mountEntry
		for i, mt := range mounts[d.Number] {
			if at == nil || mt.Root == "/" && at.Root != "/" {
				at = &mounts[d.Number][i]
			}
		}
		switch why := inUse(d.KName); {
		case why != "":
			c.Note = why
		case at != nil:
			c.Mount = at.Path
			if sp, ok := s.Space[d.Number]; ok {
				c.UsedBytes, c.FreeBytes = sp.Used, sp.Free
			}
			switch {
			case at.Root != "/":
				c.Note = "Only a folder of it is mounted, at " + at.Path + "."
			case !hasFS(d.FSType):
				c.Note = "Mounted with " + d.FSType + ". OpenRDS keeps data on ext4 or XFS."
			case !diskPathPattern.MatchString(at.Path):
				c.Note = "Mounted at a path with spaces or other unusual characters."
			default:
				c.Actions = []string{"adopt"}
			}
		case partBusy != "":
			c.Note = partBusy
		case len(children[d.KName]) > 0:
			c.Actions, c.Note = []string{"erase"}, "Has partitions."
		case d.PTType != "":
			c.Actions, c.Note = []string{"erase"}, "Has an empty partition table."
		case d.FSType == "":
			c.Actions = []string{"format"}
		case hasFS(d.FSType):
			c.Actions = []string{"keep", "erase"}
		default:
			c.Actions, c.Note = []string{"erase"}, "Holds a "+d.FSType+" filesystem."
		}
		v.Found = append(v.Found, c)
	}
	return v
}

// The databases on each disk of a server, by disk ID; "" for the system disk.
func (m *manager) databasesByDisk(server string) (map[string][]string, map[string][]string) {
	on, moving := map[string][]string{}, map[string][]string{}
	records, err := m.records()
	if err != nil {
		return on, moving
	}
	for _, r := range records {
		if !sameServer(r.Server, server) {
			continue
		}
		on[r.Disk] = append(on[r.Disk], r.Name)
		if r.PendingDisk != nil {
			moving[*r.PendingDisk] = append(moving[*r.PendingDisk], r.Name)
		}
	}
	return on, moving
}

func diskProblem(server string, err error) string {
	msg := strings.TrimPrefix(err.Error(), "docker: ")
	switch {
	case strings.Contains(msg, "No such image"), strings.Contains(msg, "Unable to find image"), strings.Contains(msg, "pull access denied"):
		if serverOrLocal(server) == localServer {
			return "The disk helper image is not installed. Run sh install.sh on the server."
		}
		return "The disk helper image is not on this server yet. It is copied when the server is reachable and has the console’s architecture."
	}
	return "Could not read the server’s disks: " + msg
}

// The server's disks, read now unless the last reading is fresh enough.
func (m *manager) serverDisks(ctx context.Context, server string, fresh bool) serverDisks {
	server = serverOrLocal(server)
	m.disks.mu.Lock()
	last, ok := m.disks.views[server]
	m.disks.mu.Unlock()
	if ok && (!fresh || time.Since(last.CheckedAt) < diskScanFresh) && last.Problem == "" {
		return m.withDatabases(server, last)
	}
	v := m.readDisks(ctx, server)
	m.disks.mu.Lock()
	if m.disks.views == nil {
		m.disks.views = map[string]serverDisks{}
	}
	m.disks.views[server] = v
	m.disks.mu.Unlock()
	// A copy, like a cached reading: callers trim it for a person's scope.
	return m.withDatabases(server, v)
}

// The latest reading as it stands, without reading the disks again.
func (m *manager) lastDisks(server string) (serverDisks, bool) {
	m.disks.mu.Lock()
	v, ok := m.disks.views[serverOrLocal(server)]
	m.disks.mu.Unlock()
	if !ok {
		return v, false
	}
	return m.withDatabases(server, v), true
}

// A reading with the databases as they are now, and with disks added or
// removed since, so the page never shows a stale list.
func (m *manager) withDatabases(server string, v serverDisks) serverDisks {
	on, moving := m.databasesByDisk(server)
	if v.System != nil {
		sys := *v.System
		sys.Databases = on[""]
		if sys.Databases == nil {
			sys.Databases = []string{}
		}
		v.System = &sys
	}
	known := map[string]diskView{}
	for _, d := range v.Disks {
		known[d.ID] = d
	}
	v.Disks = []diskView{}
	for _, dk := range m.diskList(server) {
		d, ok := known[dk.ID]
		if !ok {
			d = diskView{State: "unknown"}
		}
		d.disk = dk
		d.Databases, d.Moving = on[dk.ID], moving[dk.ID]
		if d.Databases == nil {
			d.Databases = []string{}
		}
		v.Disks = append(v.Disks, d)
	}
	return v
}

func (m *manager) readDisks(ctx context.Context, server string) serverDisks {
	v := serverDisks{Server: server, Disks: []diskView{}, Found: []diskCandidate{}, CheckedAt: time.Now().UTC()}
	info, ok := m.freshInfo(server)
	if !ok {
		var err error
		if info, err = m.dockerInfo(ctx, server); err != nil {
			v.Problem = diskProblem(server, err)
			return m.withDatabases(server, v)
		}
	}
	vars := []string{"OPENRDS_DOCKER_ROOT=" + info.Root}
	var uuids []string
	disks := m.diskList(server)
	for _, d := range disks {
		if diskUUIDPattern.MatchString(d.UUID) {
			uuids = append(uuids, d.UUID)
		}
	}
	if len(uuids) > 0 {
		vars = append(vars, "OPENRDS_RESCAN="+strings.Join(uuids, " "))
	}
	scan, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var out bytes.Buffer
	if err := m.runDiskHelper(scan, server, vars, nil, &out, "scan"); err != nil {
		v.Problem = diskProblem(server, err)
		return m.withDatabases(server, v)
	}
	s, err := parseScan(out.String())
	if err != nil {
		v.Problem = diskProblem(server, err)
		return m.withDatabases(server, v)
	}
	s.Root = info.Root
	on, _ := m.databasesByDisk(server)
	read := s.view(disks, on, diskTestLoops())
	read.Server, read.CheckedAt = server, v.CheckedAt
	return m.withDatabases(server, read)
}

func (m *manager) forgetDisks(server string) {
	m.disks.mu.Lock()
	delete(m.disks.views, serverOrLocal(server))
	m.disks.mu.Unlock()
}

// ---------- changing disks

type diskRequest struct {
	Device string `json:"device"`
	Name   string `json:"name"`
	Mode   string `json:"mode"`  // format, keep or adopt
	Erase  string `json:"erase"` // the device's name, typed, to format over what is on it
}

func checkDiskName(name string, others []disk, id string) error {
	if !serverNamePattern.MatchString(name) {
		return fail(400, "Give the disk a name: up to 40 letters, digits, spaces and ._()- characters.")
	}
	for _, d := range others {
		if d.ID != id && strings.EqualFold(d.Name, name) {
			return fail(409, fmt.Sprintf("Another disk on this server is called %s.", d.Name))
		}
	}
	return nil
}

// Put a device to use: format an empty one, mount one with a filesystem and
// keep its data, or adopt one someone else mounted.
func (m *manager) addDisk(ctx context.Context, serverID string, req diskRequest) (d disk, err error) {
	srv, ok := m.server(serverID)
	if !ok {
		return d, fail(404, "Server not found.")
	}
	lock := m.diskLock(srv.ID)
	lock.Lock()
	defer lock.Unlock()
	name := strings.TrimSpace(req.Name)
	if err := checkDiskName(name, m.diskList(srv.ID), ""); err != nil {
		return d, err
	}
	// What is on the device decides how it may be added, so it is read now,
	// not taken from an earlier reading.
	m.forgetDisks(srv.ID)
	view := m.serverDisks(ctx, srv.ID, true)
	if view.Problem != "" {
		return d, fail(503, view.Problem)
	}
	i := slices.IndexFunc(view.Found, func(c diskCandidate) bool { return c.Device == req.Device })
	if i < 0 {
		return d, fail(404, "That device is not on the server, or the server uses it.")
	}
	c := view.Found[i]
	allowed := slices.Contains(c.Actions, req.Mode)
	if req.Mode == "format" && !allowed && slices.Contains(c.Actions, "erase") {
		if req.Erase != c.Device {
			return d, fail(400, fmt.Sprintf("%s is not empty. Type %s to erase it.", c.Device, c.Device))
		}
		allowed = true
	}
	if !allowed {
		if c.Note != "" {
			return d, fail(409, c.Note)
		}
		return d, fail(400, "Choose format, keep or adopt.")
	}
	d = disk{ID: "d" + randomHex(4), Server: srv.ID, Name: name, Path: c.Mount, Managed: req.Mode != "adopt", Added: time.Now().UTC()}
	if d.Managed {
		d.Path = diskMountRoot() + "/" + d.ID
	}
	if !diskPathPattern.MatchString(d.Path) {
		return d, fail(409, "OpenRDS cannot use the path "+d.Path+".")
	}
	action := map[string]string{"format": "Format and add disk", "keep": "Add disk", "adopt": "Add mounted disk"}[req.Mode]
	finish := m.trackServer(ctx, srv.Name, action)
	defer func() { finish(err) }()
	vars := []string{"OPENRDS_DISK_ID=" + d.ID, "OPENRDS_PATH=" + d.Path, "OPENRDS_DEVICE=" + c.Device, "OPENRDS_MODE=" + req.Mode}
	if req.Mode == "format" && req.Erase == c.Device {
		vars = append(vars, "OPENRDS_ERASE="+c.Device)
	}
	command := "prepare"
	if req.Mode == "adopt" {
		command = "adopt"
	}
	var out bytes.Buffer
	if err := m.runDiskHelper(ctx, srv.ID, vars, nil, &out, command); err != nil {
		return d, fail(502, "The disk was not added. "+strings.TrimPrefix(err.Error(), "docker: "))
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	f := strings.Fields(lines[len(lines)-1])
	if len(f) != 2 || !diskUUIDPattern.MatchString(f[0]) || !hasFS(f[1]) {
		return d, fail(502, "The disk helper did not report the disk's filesystem.")
	}
	d.UUID, d.FSType = f[0], f[1]
	if err := m.saveDisk(d); err != nil {
		return d, err
	}
	m.forgetDisks(srv.ID)
	return d, nil
}

func (m *manager) renameDisk(id, name string) (disk, error) {
	d, ok := m.disk(id)
	if !ok {
		return d, fail(404, "Disk not found.")
	}
	name = strings.TrimSpace(name)
	if err := checkDiskName(name, m.diskList(d.Server), d.ID); err != nil {
		return d, err
	}
	d.Name = name
	return d, m.saveDisk(d)
}

// Mount a disk OpenRDS manages if it is not mounted: after a restart of a
// server without systemd, or a disk attached again.
func (m *manager) mountDisk(ctx context.Context, d disk) error {
	if !d.Managed {
		return fmt.Errorf("%s is mounted by someone else at %s; OpenRDS does not mount it", d.Name, d.Path)
	}
	return m.runDiskHelper(ctx, d.Server, d.vars(), nil, nil, "mount")
}

// Grow a disk's filesystem to the size of the device, after the provider
// enlarged the volume. It stays mounted and in use.
func (m *manager) growDisk(ctx context.Context, id string) (before, after int64, err error) {
	d, ok := m.disk(id)
	if !ok {
		return 0, 0, fail(404, "Disk not found.")
	}
	lock := m.diskLock(d.Server)
	lock.Lock()
	defer lock.Unlock()
	view := m.serverDisks(ctx, d.Server, true)
	i := slices.IndexFunc(view.Disks, func(v diskView) bool { return v.ID == d.ID })
	if i < 0 || view.Disks[i].State != "ready" {
		msg := "The disk is not ready."
		if i >= 0 && view.Disks[i].Problem != "" {
			msg = view.Disks[i].Problem
		}
		return 0, 0, fail(409, msg)
	}
	before = view.Disks[i].SizeBytes
	srv, _ := m.server(d.Server)
	finish := m.trackServer(ctx, srv.Name, "Grow disk "+d.Name)
	defer func() { finish(err) }()
	if err := m.runDiskHelper(ctx, d.Server, d.vars(), []string{"type=bind,src=" + d.Path + ",dst=/disk"}, nil, "grow"); err != nil {
		return before, before, fail(502, "The disk did not grow. "+strings.TrimPrefix(err.Error(), "docker: "))
	}
	m.forgetDisks(d.Server)
	view = m.serverDisks(ctx, d.Server, true)
	after = before
	if i := slices.IndexFunc(view.Disks, func(v diskView) bool { return v.ID == d.ID }); i >= 0 && view.Disks[i].SizeBytes > 0 {
		after = view.Disks[i].SizeBytes
	}
	return before, after, nil
}

// Stop using a disk no database keeps data on: OpenRDS unmounts a disk it
// mounted and removes its fstab entry. Files on the disk stay.
func (m *manager) releaseDisk(ctx context.Context, id string) (err error) {
	d, ok := m.disk(id)
	if !ok {
		return fail(404, "Disk not found.")
	}
	lock := m.diskLock(d.Server)
	lock.Lock()
	defer lock.Unlock()
	on, moving := m.databasesByDisk(d.Server)
	if names := on[d.ID]; len(names) > 0 {
		return fail(409, fmt.Sprintf("Move the databases on %s to another disk first: %s.", d.Name, strings.Join(names, ", ")))
	}
	if names := moving[d.ID]; len(names) > 0 {
		return fail(409, fmt.Sprintf("Databases are set to move to %s: %s. Cancel those moves first.", d.Name, strings.Join(names, ", ")))
	}
	srv, _ := m.server(d.Server)
	finish := m.trackServer(ctx, srv.Name, "Remove disk "+d.Name)
	defer func() { finish(err) }()
	managed := "0"
	if d.Managed {
		managed = "1"
	}
	if err := m.runDiskHelper(ctx, d.Server, append(d.vars(), "OPENRDS_MANAGED="+managed), nil, nil, "release"); err != nil {
		return fail(502, "The disk is still in use. "+strings.TrimPrefix(err.Error(), "docker: "))
	}
	if err := m.forgetDisk(d.ID); err != nil {
		return err
	}
	m.forgetDisks(d.Server)
	return nil
}

// ---------- databases on disks

func (m *manager) checkDiskChoice(server, id string) error {
	if id == "" {
		return nil
	}
	d, ok := m.disk(id)
	if !ok || !sameServer(d.Server, server) {
		return fail(400, "Choose one of the server’s disks from the Disks page.")
	}
	return nil
}

// Where a database on an attached disk keeps its data.
func (m *manager) dataPath(r record) (string, error) {
	d, ok := m.disk(r.Disk)
	if !ok {
		return "", fmt.Errorf("disk %s of %s is not registered", r.Disk, r.Name)
	}
	return d.volumePath(r.dataVolume()), nil
}

// Make the data volume's backing ready before Compose creates or starts the
// database: a capped database's image attached, and on an attached disk the
// disk mounted with the database's folder on it.
func (m *manager) prepareData(ctx context.Context, r record) error {
	if r.Disk != "" {
		d, ok := m.disk(r.Disk)
		if !ok || !sameServer(d.Server, r.Server) {
			return fmt.Errorf("disk %s of %s is not registered on its server", r.Disk, r.Name)
		}
		if d.Managed {
			if err := m.mountDisk(ctx, d); err != nil {
				return fmt.Errorf("%s is not ready: %w", d.Name, err)
			}
		}
		if r.DiskGiB == 0 {
			if err := m.runDiskHelper(ctx, d.Server, append(d.vars(), "OPENRDS_VOLUME="+r.dataVolume()), nil, nil, "volume-dir"); err != nil {
				return fmt.Errorf("%s is not ready: %w", d.Name, err)
			}
			return nil
		}
	}
	if r.DiskGiB > 0 {
		return m.attachDisk(ctx, r)
	}
	return nil
}

// Remove what is left of a data volume once Docker removed the volume: a
// capped database's image, or the folder on an attached disk, which Docker
// leaves behind.
func (m *manager) purgeData(ctx context.Context, r record) error {
	if r.DiskGiB > 0 {
		return m.detachDisk(ctx, r)
	}
	if r.Disk == "" {
		return nil
	}
	d, ok := m.disk(r.Disk)
	if !ok {
		return fmt.Errorf("disk %s is not registered", r.Disk)
	}
	return m.runDiskHelper(ctx, d.Server, append(d.vars(), "OPENRDS_VOLUME="+r.dataVolume()), nil, nil, "purge")
}

// Whether a database's disk could be there: not when the last reading found
// it missing or in conflict, so a restart does not try every minute.
func (m *manager) diskUsable(r record) bool {
	if r.Disk == "" {
		return true
	}
	v, ok := m.lastDisks(r.Server)
	if !ok {
		return true
	}
	for _, d := range v.Disks {
		if d.ID == r.Disk {
			return d.State != "missing" && d.State != "conflict"
		}
	}
	return false
}

// ---------- in the background

// Read every server's disks now and then: the disk space alarm uses the
// readings, a disk OpenRDS manages is mounted again when it is back, and a
// disk the provider enlarged grows.
func (m *manager) watchDisks(ctx context.Context) {
	if !m.disks.watch.TryLock() {
		return
	}
	defer m.disks.watch.Unlock()
	if time.Since(m.disks.watched) < diskScanEvery {
		return
	}
	m.disks.watched = time.Now()
	var wg sync.WaitGroup
	for _, s := range m.serverList() {
		if s.ID != localServer && m.recentlyDown(s.ID) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.tendDisks(ctx, s)
		}()
	}
	wg.Wait()
}

func (m *manager) tendDisks(ctx context.Context, s server) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	view := m.serverDisks(ctx, s.ID, true)
	if view.Problem != "" {
		return
	}
	changed := false
	for _, d := range view.Disks {
		switch {
		case d.State == "unmounted" && d.Managed:
			lock := m.diskLock(s.ID)
			lock.Lock()
			err := m.mountDisk(ctx, d.disk)
			lock.Unlock()
			if err != nil {
				log.Printf("mounting disk %s on %s: %v", d.Name, s.Name, err)
				continue
			}
			m.noteServer(ctx, s.Name, "Mount disk "+d.Name, "Mounted again at "+d.Path+".")
			changed = true
		case d.State == "ready" && d.Growable:
			before, after, err := m.growDisk(ctx, d.ID)
			if err != nil {
				log.Printf("growing disk %s on %s: %v", d.Name, s.Name, err)
				continue
			}
			m.noteServer(ctx, s.Name, "Disk "+d.Name+" grew", fmt.Sprintf("From %s to %s, after the volume was enlarged.", sizeLabel(uint64(before)), sizeLabel(uint64(after))))
		}
	}
	if changed {
		m.forgetDisks(s.ID)
		go m.recoverDisks(context.WithoutCancel(ctx)) // databases that could not start without the disk
	}
}

// One reading of a disk's space for the disk space alarm.
type diskReading struct {
	Key   string // server and disk: <server>/<disk ID>, or <server>/system
	Label string // "volume-1 on db-2"
	Used  int64
	Size  int64
	At    time.Time
}

func (m *manager) diskReadings() []diskReading {
	m.disks.mu.Lock()
	views := maps.Clone(m.disks.views)
	m.disks.mu.Unlock()
	var out []diskReading
	for id, v := range views {
		if v.Problem != "" || time.Since(v.CheckedAt) > 3*diskScanEvery {
			continue
		}
		srv, ok := m.server(id)
		if !ok {
			continue
		}
		if v.System != nil && v.System.SizeBytes > 0 {
			out = append(out, diskReading{id + "/system", "System disk on " + srv.Name, v.System.SizeBytes - v.System.FreeBytes, v.System.SizeBytes, v.CheckedAt})
		}
		for _, d := range v.Disks {
			if d.State == "ready" && d.SizeBytes > 0 {
				out = append(out, diskReading{id + "/" + d.ID, d.Name + " on " + srv.Name, d.SizeBytes - d.FreeBytes, d.SizeBytes, v.CheckedAt})
			}
		}
	}
	slices.SortFunc(out, func(a, b diskReading) int { return strings.Compare(a.Key, b.Key) })
	return out
}

// ---------- API

func diskRoutes(add func(string, int, endpoint), m *manager) {
	add("GET /api/servers/{id}/disks", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		s, ok := m.server(r.PathValue("id"))
		if !ok {
			return fail(404, "Server not found.")
		}
		x, err := m.reachOf(r.Context())
		if err != nil {
			return err
		}
		v := m.serverDisks(r.Context(), s.ID, r.URL.Query().Get("fresh") != "")
		x.disks(&v)
		sendJSON(w, 200, v)
		return nil
	})
	add("POST /api/servers/{id}/disks", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		var req diskRequest
		if err := decode(w, r, &req); err != nil {
			return err
		}
		noteAudit(r.Context(), req.Name, fmt.Sprintf("Device: %s, %s", req.Device, req.Mode))
		d, err := m.addDisk(r.Context(), r.PathValue("id"), req)
		if err == nil {
			sendJSON(w, 201, d)
		}
		return err
	})
	add("PUT /api/disks/{id}", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		var body struct {
			Name string `json:"name"`
		}
		if err := decode(w, r, &body); err != nil {
			return err
		}
		d, err := m.renameDisk(r.PathValue("id"), body.Name)
		if err == nil {
			m.forgetDisks(d.Server)
			sendJSON(w, 200, d)
		}
		return err
	})
	add("POST /api/disks/{id}/grow", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		before, after, err := m.growDisk(r.Context(), r.PathValue("id"))
		if err == nil {
			sendJSON(w, 200, map[string]int64{"beforeBytes": before, "afterBytes": after})
		}
		return err
	})
	add("POST /api/disks/{id}/mount", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		d, ok := m.disk(r.PathValue("id"))
		if !ok {
			return fail(404, "Disk not found.")
		}
		lock := m.diskLock(d.Server)
		lock.Lock()
		err := m.mountDisk(r.Context(), d)
		lock.Unlock()
		if err != nil {
			return fail(502, "The disk was not mounted. "+strings.TrimPrefix(err.Error(), "docker: "))
		}
		m.forgetDisks(d.Server)
		go m.recoverDisks(context.WithoutCancel(r.Context()))
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	add("DELETE /api/disks/{id}", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		if err := m.releaseDisk(r.Context(), r.PathValue("id")); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}
