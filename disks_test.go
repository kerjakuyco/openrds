package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// A scan the way disk-helper prints it.
type scanFixture struct {
	devices []blockDevice
	loops   map[string]string
	mounts  []string
	swaps   []string
	holders []string
	byID    []string
	space   []string
	docker  string
	systemd bool
}

func (f scanFixture) String() string {
	var b strings.Builder
	tree, _ := json.Marshal(map[string]any{"blockdevices": f.devices})
	fmt.Fprintf(&b, "== lsblk\n%s\n== loops\n", tree)
	type loop struct {
		Name string `json:"name"`
		Back string `json:"back-file"`
	}
	loops := []loop{}
	for name, back := range f.loops {
		loops = append(loops, loop{"/dev/" + name, back})
	}
	list, _ := json.Marshal(map[string]any{"loopdevices": loops})
	fmt.Fprintf(&b, "%s\n== mounts\n", list)
	for _, l := range f.mounts {
		b.WriteString(l + "\n")
	}
	b.WriteString("== swaps\nFilename Type Size Used Priority\n")
	for _, l := range f.swaps {
		b.WriteString(l + " partition 1048572 0 -2\n")
	}
	b.WriteString("== holders\n")
	for _, l := range f.holders {
		b.WriteString(l + "\n")
	}
	b.WriteString("== byid\n")
	for _, l := range f.byID {
		b.WriteString(l + "\n")
	}
	b.WriteString("== space\n")
	for _, l := range f.space {
		b.WriteString(l + "\n")
	}
	if f.docker != "" {
		b.WriteString("== docker\n" + f.docker + "\n")
	}
	if f.systemd {
		b.WriteString("== systemd\nyes\n")
	} else {
		b.WriteString("== systemd\nno\n")
	}
	return b.String()
}

func mountLine(number, root, path, fstype string) string {
	return fmt.Sprintf("40 1 %s %s %s rw,relatime shared:1 - %s /dev/x rw", number, root, path, fstype)
}

// A Hetzner Cloud server: the system on sda, an empty volume and one the
// provider formatted and mounted itself.
func hetzner() scanFixture {
	return scanFixture{
		devices: []blockDevice{
			{Name: "sda", KName: "sda", Number: "8:0", Type: "disk", Size: 40 << 30, Model: "QEMU HARDDISK", PTType: "gpt", Children: []blockDevice{
				{Name: "sda1", KName: "sda1", Number: "8:1", Type: "part", Size: 39 << 30, FSType: "ext4", UUID: "0a0a0a0a-root", Parent: "sda"},
				{Name: "sda15", KName: "sda15", Number: "8:15", Type: "part", Size: 256 << 20, FSType: "vfat", UUID: "ABCD-1234", Parent: "sda"},
			}},
			{Name: "sdb", KName: "sdb", Number: "8:16", Type: "disk", Size: 100 << 30, Model: "Volume"},
			{Name: "sdc", KName: "sdc", Number: "8:32", Type: "disk", Size: 50 << 30, FSType: "ext4", UUID: "cccccccc-0003", Model: "Volume"},
			{Name: "sr0", KName: "sr0", Number: "11:0", Type: "rom", Size: 1 << 30, RM: true},
		},
		mounts: []string{
			mountLine("8:1", "/", "/", "ext4"),
			mountLine("8:15", "/", "/boot/efi", "vfat"),
			mountLine("8:32", "/", "/mnt/HC_Volume_102", "ext4"),
		},
		byID: []string{
			"scsi-0QEMU_QEMU_HARDDISK_drive-scsi0-0-0-0 ../../sda",
			"scsi-0HC_Volume_101 ../../sdb",
			"wwn-0x5000c500a1b2c3d4 ../../sdb",
			"scsi-0HC_Volume_102 ../../sdc",
		},
		space: []string{
			"8:1 4096 10000000 6000000 5900000 - /",
			"8:15 4096 60000 50000 50000 - /boot/efi",
			"8:32 4096 13107200 13000000 12900000 - /mnt/HC_Volume_102",
		},
		docker:  "4096 10000000 6000000 5900000",
		systemd: true,
	}
}

func viewOf(t *testing.T, f scanFixture, root string, disks []disk, loops string) serverDisks {
	t.Helper()
	s, err := parseScan(f.String())
	if err != nil {
		t.Fatal(err)
	}
	s.Root = root
	return s.view(disks, map[string][]string{"": {"orders"}}, loops)
}

func candidate(v serverDisks, device string) (diskCandidate, bool) {
	i := slices.IndexFunc(v.Found, func(c diskCandidate) bool { return c.Device == device })
	if i < 0 {
		return diskCandidate{}, false
	}
	return v.Found[i], true
}

func TestDisksOnAHetznerServer(t *testing.T) {
	v := viewOf(t, hetzner(), "/var/lib/docker", nil, "")
	if v.System == nil || v.System.Device != "/dev/sda1" || v.System.Path != "/var/lib/docker" || v.System.SizeBytes != 4096*10000000 ||
		v.System.FreeBytes != 4096*5900000 || !slices.Equal(v.System.Databases, []string{"orders"}) || !v.BootMounts {
		t.Fatalf("system disk: %+v", v)
	}
	if len(v.Found) != 2 {
		t.Fatalf("only the two volumes can be used: %+v", v.Found)
	}
	blank, _ := candidate(v, "/dev/sdb")
	if !slices.Equal(blank.Actions, []string{"format"}) || blank.Model != "Hetzner volume" || blank.Suggested != "volume-101" || blank.SizeBytes != 100<<30 {
		t.Fatalf("empty volume: %+v", blank)
	}
	mounted, _ := candidate(v, "/dev/sdc")
	if !slices.Equal(mounted.Actions, []string{"adopt"}) || mounted.Mount != "/mnt/HC_Volume_102" || mounted.FreeBytes != 4096*12900000 {
		t.Fatalf("volume the provider mounted: %+v", mounted)
	}
}

func TestDisksOnAnAWSServer(t *testing.T) {
	f := scanFixture{
		devices: []blockDevice{
			{Name: "nvme0n1", KName: "nvme0n1", Number: "259:0", Type: "disk", Size: 8 << 30, Model: "Amazon Elastic Block Store", Serial: "vol0root", Children: []blockDevice{
				{Name: "nvme0n1p1", KName: "nvme0n1p1", Number: "259:1", Type: "part", Size: 8 << 30, FSType: "xfs", UUID: "root-uuid-0001", Parent: "nvme0n1"},
			}},
			{Name: "nvme1n1", KName: "nvme1n1", Number: "259:2", Type: "disk", Size: 200 << 30, Model: "Amazon Elastic Block Store", Serial: "vol0abc123"},
			{Name: "nvme2n1", KName: "nvme2n1", Number: "259:3", Type: "disk", Size: 50 << 30, FSType: "LVM2_member", Children: []blockDevice{
				{Name: "data-lv", KName: "dm-0", Number: "253:0", Type: "lvm", Size: 50 << 30, FSType: "ext4", UUID: "lvm-uuid-0001", Parent: "nvme2n1"},
			}},
			{Name: "xvdf", KName: "xvdf", Number: "202:80", Type: "disk", Size: 4 << 30, PTType: "dos", Children: []blockDevice{
				{Name: "xvdf1", KName: "xvdf1", Number: "202:81", Type: "part", Size: 4 << 30, FSType: "swap", Parent: "xvdf"},
			}},
			{Name: "xvdg", KName: "xvdg", Number: "202:96", Type: "disk", Size: 10 << 30, PTType: "gpt"},
			{Name: "xvdh", KName: "xvdh", Number: "202:112", Type: "disk", Size: 10 << 30, FSType: "ntfs", UUID: "0123456789ABCDEF"},
		},
		mounts:  []string{mountLine("259:1", "/", "/", "xfs"), mountLine("253:0", "/", "/data", "ext4")},
		holders: []string{"nvme2n1"},
		swaps:   []string{"/dev/xvdf1"},
		byID:    []string{"nvme-Amazon_Elastic_Block_Store_vol0abc123 ../../nvme1n1", "nvme-eui.0123 ../../nvme1n1"},
		docker:  "4096 2000000 1000000 1000000",
	}
	v := viewOf(t, f, "/var/lib/docker", nil, "")
	if v.System == nil || v.System.Device != "/dev/nvme0n1p1" {
		t.Fatalf("system disk: %+v", v.System)
	}
	ebs, _ := candidate(v, "/dev/nvme1n1")
	if !slices.Equal(ebs.Actions, []string{"format"}) || ebs.Model != "Amazon EBS volume" || ebs.Suggested != "vol-0abc123" {
		t.Fatalf("EBS volume: %+v", ebs)
	}
	if lvm, _ := candidate(v, "/dev/nvme2n1"); len(lvm.Actions) != 0 || lvm.Note != "In use by LVM, RAID or encryption." {
		t.Fatalf("a disk LVM holds is left alone: %+v", lvm)
	}
	if _, ok := candidate(v, "/dev/dm-0"); ok {
		t.Fatal("logical volumes are not offered")
	}
	if swap, _ := candidate(v, "/dev/xvdf"); len(swap.Actions) != 0 || swap.Note != "Used as swap." {
		t.Fatalf("a disk with swap on it is left alone: %+v", swap)
	}
	if part, _ := candidate(v, "/dev/xvdf1"); len(part.Actions) != 0 {
		t.Fatalf("swap partition: %+v", part)
	}
	if table, _ := candidate(v, "/dev/xvdg"); !slices.Equal(table.Actions, []string{"erase"}) || table.Note != "Has an empty partition table." {
		t.Fatalf("a partition table needs erasing: %+v", table)
	}
	if ntfs, _ := candidate(v, "/dev/xvdh"); !slices.Equal(ntfs.Actions, []string{"erase"}) || !strings.Contains(ntfs.Note, "ntfs") {
		t.Fatalf("another filesystem can only be erased: %+v", ntfs)
	}
}

func TestDisksOpenRDSUses(t *testing.T) {
	f := hetzner()
	f.devices[1].FSType, f.devices[1].UUID, f.devices[1].Size = "ext4", "bbbbbbbb-0002", 200<<30 // enlarged at the provider
	f.mounts = append(f.mounts,
		mountLine("8:16", "/", "/mnt/openrds/d00000001", "ext4"),
		mountLine("8:16", "/openrds/volumes/openrds-db-1_data_d00000001", "/var/lib/docker/volumes/openrds-db-1_data_d00000001/_data", "ext4"))
	f.space = append(f.space, "8:16 4096 26214400 25000000 25000000 d00000001 /mnt/openrds/d00000001")
	disks := []disk{
		{ID: "d00000001", Server: "local", Name: "volume-101", UUID: "bbbbbbbb-0002", FSType: "ext4", Path: "/mnt/openrds/d00000001", Managed: true},
		{ID: "d00000002", Server: "local", Name: "gone", UUID: "dddddddd-0004", Path: "/mnt/openrds/d00000002", Managed: true},
		{ID: "d00000003", Server: "local", Name: "provider", UUID: "cccccccc-0003", Path: "/mnt/HC_Volume_102"},
	}
	s, err := parseScan(f.String())
	if err != nil {
		t.Fatal(err)
	}
	s.Root = "/var/lib/docker"
	v := s.view(disks, map[string][]string{"d00000001": {"orders"}}, "")
	ready, gone, provider := v.Disks[0], v.Disks[1], v.Disks[2]
	if ready.State != "ready" || ready.Device != "/dev/sdb" || ready.SizeBytes != 4096*26214400 || !ready.Growable || ready.Model != "Hetzner volume" ||
		!slices.Equal(ready.Databases, []string{"orders"}) {
		t.Fatalf("ready disk: %+v", ready)
	}
	if gone.State != "missing" {
		t.Fatalf("detached disk: %+v", gone)
	}
	if provider.State != "conflict" || !strings.Contains(provider.Problem, "folder") {
		t.Fatalf("a mount without OpenRDS's folder is not ready: %+v", provider)
	}
	if len(v.Found) != 0 {
		t.Fatalf("disks in use are not offered again: %+v", v.Found)
	}

	// Somewhere else mounted where the disk belongs.
	f.mounts = []string{mountLine("8:1", "/", "/", "ext4"), mountLine("8:32", "/", "/mnt/openrds/d00000001", "ext4")}
	s, _ = parseScan(f.String())
	if v := s.view(disks[:1], nil, ""); v.Disks[0].State != "conflict" {
		t.Fatalf("another filesystem at the disk's path: %+v", v.Disks[0])
	}
	// Not mounted at all, as after a restart without fstab.
	f.mounts = []string{mountLine("8:1", "/", "/", "ext4")}
	s, _ = parseScan(f.String())
	if v := s.view(disks[:1], nil, ""); v.Disks[0].State != "unmounted" {
		t.Fatalf("unmounted disk: %+v", v.Disks[0])
	}
	// A copy of the volume with the same filesystem.
	f.devices = append(f.devices, blockDevice{Name: "sdd", KName: "sdd", Number: "8:48", Type: "disk", Size: 200 << 30, FSType: "ext4", UUID: "bbbbbbbb-0002"})
	s, _ = parseScan(f.String())
	if v := s.view(disks[:1], nil, ""); v.Disks[0].State != "conflict" {
		t.Fatalf("two disks with one filesystem: %+v", v.Disks[0])
	}
}

func TestDockerOnAnAttachedDiskMakesItTheSystemDisk(t *testing.T) {
	f := hetzner()
	f.mounts[2] = mountLine("8:32", "/", "/data", "ext4")
	v := viewOf(t, f, "/data/docker", nil, "")
	if v.System == nil || v.System.Device != "/dev/sdc" {
		t.Fatalf("Docker's disk: %+v", v.System)
	}
	if _, ok := candidate(v, "/dev/sdc"); ok {
		t.Fatal("the disk with Docker's data is not offered")
	}
}

func TestDisksInDockerDesktop(t *testing.T) {
	f := scanFixture{
		devices: []blockDevice{
			{Name: "nbd0", KName: "nbd0", Number: "43:0", Type: "disk"},
			{Name: "vda", KName: "vda", Number: "254:0", Type: "disk", Size: 494384709632, Children: []blockDevice{
				{Name: "vda1", KName: "vda1", Number: "254:1", Type: "part", Size: 494383661056, FSType: "ext4", UUID: "5e885e27", Parent: "vda"},
			}},
			{Name: "vdb", KName: "vdb", Number: "254:16", Type: "disk", Size: 676458496, FSType: "erofs", RO: true},
			{Name: "loop0", KName: "loop0", Number: "7:0", Type: "loop", Size: 2 << 30, FSType: "ext4", UUID: "image-uuid"},
			{Name: "loop1", KName: "loop1", Number: "7:1", Type: "loop", Size: 2 << 30},
		},
		loops: map[string]string{"loop0": "/var/lib/docker/volumes/openrds_disk_images/_data/openrds-db-1.img", "loop1": "/var/lib/openrds-test/disk1.img"},
		mounts: []string{
			mountLine("254:16", "/", "/oldroot", "erofs"),
			"32 1 0:26 / / rw,relatime - overlay overlay rw",
			mountLine("254:1", "/", "/var/lib", "ext4"),
			mountLine("254:1", "/docker", "/var/lib/docker", "ext4"),
			mountLine("7:0", "/", "/var/lib/docker/volumes/openrds-db-1_data/_data", "ext4"),
		},
		space:  []string{"254:16 4096 165151 0 0 - /oldroot", "254:1 4096 118523922 108796990 102757938 - /var/lib"},
		docker: "4096 118523922 108796990 102757938",
	}
	v := viewOf(t, f, "/var/lib/docker", nil, "")
	if v.System == nil || v.System.Device != "/dev/vda1" || len(v.Found) != 0 || v.BootMounts {
		t.Fatalf("Docker Desktop has nothing to offer: %+v", v)
	}
	// Tests stand in loop devices backed by files in their folder, and
	// never the images of capped databases.
	v = viewOf(t, f, "/var/lib/docker", nil, "/var/lib/openrds-test")
	if len(v.Found) != 1 || v.Found[0].Device != "/dev/loop1" || !slices.Equal(v.Found[0].Actions, []string{"format"}) || v.Found[0].Kind != "disk" {
		t.Fatalf("test loop devices: %+v", v.Found)
	}
}

func TestDiskWording(t *testing.T) {
	for path, system := range map[string]bool{"/": true, "/boot": true, "/boot/efi": true, "/var/lib/docker": true, "/var/lib/docker/volumes/x": true,
		"/home": true, "/usr/local": true, "/mnt/HC_Volume_1": false, "/data": false, "/srv/db": false, "/var/lib/openrds": false, "/bootstrap": true} {
		if systemMount(path) != system {
			t.Errorf("systemMount(%q) = %v", path, !system)
		}
	}
	if growable(100<<30, 98<<30) || !growable(200<<30, 98<<30) || growable(3<<30, 2500<<20) || growable(10<<30, 0) {
		t.Error("growable")
	}
	if got := unescapeMount(`/mnt/my\040disk`); got != "/mnt/my disk" {
		t.Errorf("unescape: %q", got)
	}
	if title, name := describeDevice(blockDevice{}, "scsi-0DO_Volume_orders-data"); title != "DigitalOcean volume" || name != "orders-data" {
		t.Errorf("DigitalOcean: %q %q", title, name)
	}
	if title, name := describeDevice(blockDevice{}, "scsi-0Linode_Volume_pgdata"); title != "Linode volume" || name != "pgdata" {
		t.Errorf("Linode: %q %q", title, name)
	}
	if title, _ := describeDevice(blockDevice{Model: "Some_Vendor_SSD"}, ""); title != "Some Vendor SSD" {
		t.Errorf("model: %q", title)
	}
}

func TestDataVolumesOnDisks(t *testing.T) {
	r := record{instanceSpec: instanceSpec{Name: "orders", Engine: "postgres"}, Project: "openrds-db-1"}
	if r.dataVolume() != "openrds-db-1_data" || r.imageKey() != "openrds-db-1" {
		t.Fatalf("system disk names: %s %s", r.dataVolume(), r.imageKey())
	}
	r.Disk, r.DataGeneration = "d00000001", 2
	if r.dataVolume() != "openrds-db-1_data2_d00000001" || r.imageKey() != "openrds-db-1-2-d00000001" || r.diskKey() != "openrds-db-1-2" {
		t.Fatalf("attached disk names: %s %s %s", r.dataVolume(), r.imageKey(), r.diskKey())
	}
}

// The names OpenRDS gives the disk helper pass the helper's own checks: a
// database's data volume and image link on an attached disk, and the volume
// of its restore drill there.
func TestDiskHelperAcceptsOurNames(t *testing.T) {
	script, err := os.ReadFile("disk-helper.sh")
	if err != nil {
		t.Fatal(err)
	}
	check := func(fn string) *regexp.Regexp {
		m := regexp.MustCompile(fn + `\(\) \{\n(?:\s*#[^\n]*\n)*[^\n]*grep -Eq '([^']+)'`).FindSubmatch(script)
		if m == nil {
			t.Fatalf("no %s in disk-helper.sh", fn)
		}
		return regexp.MustCompile(string(m[1]))
	}
	volume, link := check("volume_ok"), check("link_ok")
	src := record{instanceSpec: instanceSpec{Name: "orders", Engine: "postgres", Version: "18", Disk: "d0a1b2c3d"}, Project: "openrds-db-" + strings.Repeat("ab", 16)}
	later := src
	later.DataGeneration = 12
	drill := drillRecord(&src, backup{ID: randomHex(16), Name: "orders", Engine: "postgres", Version: "18", Format: "logical"})
	for _, r := range []record{src, later, drill} {
		if !volume.MatchString(r.dataVolume()) {
			t.Errorf("the helper refuses the volume %s", r.dataVolume())
		}
		if !r.drill && !link.MatchString(r.imageKey()) {
			t.Errorf("the helper refuses the image link %s", r.imageKey())
		}
	}
	for _, bad := range []string{src.Project + "_data", src.Project + "-x_data_d0a1b2c3d", "../" + src.Project + "_data_d0a1b2c3d", src.Project + "-drill_data_d0a1b2c3d/x"} {
		if volume.MatchString(bad) {
			t.Errorf("the helper accepts the volume %s", bad)
		}
	}
}

// A stand-in for Docker with one attached disk, for moves between disks.
type diskDocker struct {
	mu      sync.Mutex
	state   map[string]string // database state by project
	calls   [][]string
	failRun string // a helper command that fails
	free    int64  // bytes free on the attached disk
	used    int64  // bytes the database's data takes
}

func (f *diskDocker) run(_ context.Context, _ []string, _ io.Reader, out io.Writer, args ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, args)
	joined := strings.Join(args, " ")
	switch args[0] {
	case "info":
		fmt.Fprint(out, `{"hostname":"vps","cpus":2,"memoryBytes":4294967296,"dockerVersion":"29.1.0","architecture":"x86_64","dockerRoot":"/var/lib/docker"}`)
	case "ps":
		for project, state := range f.state {
			fmt.Fprintf(out, "%s|%s|Up\n", project, state)
		}
	case "compose":
		project := args[2]
		switch composeVerb(args) {
		case "up":
			if !slices.Contains(args, "--no-start") {
				f.state[project] = "running"
			}
		case "stop":
			f.state[project] = "exited"
		case "exec":
			if strings.Contains(joined, " du ") {
				fmt.Fprintf(out, "%d /var/lib/postgresql/data\n", f.used>>10)
			}
		}
	case "run":
		command := args[len(args)-1]
		if command == f.failRun {
			return errors.New(command + " failed")
		}
		if command == "scan" {
			fx := hetzner()
			fx.devices[1].FSType, fx.devices[1].UUID = "ext4", "bbbbbbbb-0002"
			fx.mounts = append(fx.mounts, mountLine("8:16", "/", "/mnt/openrds/d00000001", "ext4"))
			fx.space = append(fx.space, fmt.Sprintf("8:16 4096 26214400 %d %d d00000001 /mnt/openrds/d00000001", f.free/4096, f.free/4096))
			fmt.Fprint(out, fx.String())
		}
		if slices.Contains(args, "du") {
			fmt.Fprintf(out, "%d /from\n", f.used>>10)
		}
	}
	return nil
}

func (f *diskDocker) ran(parts ...string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		joined := strings.Join(c, " ")
		if !slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(joined, p) }) {
			return true
		}
	}
	return false
}

func diskManager(t *testing.T) (*manager, *diskDocker, record) {
	t.Helper()
	f := &diskDocker{state: map[string]string{}, free: 90 << 30, used: 2 << 30}
	m := testManager(t, f.run)
	if err := m.saveDisk(disk{ID: "d00000001", Server: localServer, Name: "volume-101", UUID: "bbbbbbbb-0002", FSType: "ext4", Path: "/mnt/openrds/d00000001", Managed: true}); err != nil {
		t.Fatal(err)
	}
	if err := m.provision(t.Context(), instanceSpec{Name: "orders", Engine: "postgres", Port: 15432}, nil); err != nil {
		t.Fatal(err)
	}
	r, err := m.record("orders")
	if err != nil {
		t.Fatal(err)
	}
	return m, f, r
}

// A person limited to some databases gets the disks with the others' names
// taken out. That trims their copy, never the reading everyone shares.
func TestDiskReadingsAreCopies(t *testing.T) {
	m, _, _ := diskManager(t)
	for _, fresh := range []bool{true, false} {
		v := m.serverDisks(t.Context(), localServer, fresh)
		if len(v.Disks) != 1 || v.Disks[0].State != "ready" {
			t.Fatalf("fresh %v: %+v", fresh, v.Disks)
		}
		v.Disks[0].State, v.Disks[0].Databases = "trimmed", nil
		v.System.Databases = nil
		last, _ := m.lastDisks(localServer)
		if last.Disks[0].State != "ready" || !slices.Equal(last.System.Databases, []string{"orders"}) {
			t.Fatalf("fresh %v: a caller's change reached the shared reading: %+v %+v", fresh, last.Disks[0], last.System)
		}
	}
}

func TestMoveToAnotherDisk(t *testing.T) {
	m, f, r := diskManager(t)
	if err := m.relocate(t.Context(), "orders", "d00000001"); err != nil {
		t.Fatal(err)
	}
	moved, _ := m.record("orders")
	newVolume := r.Project + "_data_d00000001"
	if moved.Disk != "d00000001" || moved.diskKey() != r.diskKey() || moved.dataVolume() != newVolume {
		t.Fatalf("moved record: %+v", moved)
	}
	if !f.ran("OPENRDS_VOLUME="+newVolume, "volume-dir") {
		t.Fatal("the database's folder was not made on the disk")
	}
	if !f.ran("type=volume,src="+r.Project+"_data,dst=/from,readonly", "type=volume,src="+newVolume+",dst=/to", "copy") {
		t.Fatal("the data was not copied from the old volume to the new one")
	}
	if !f.ran("volume rm --force " + r.Project + "_data") {
		t.Fatal("the old copy stayed")
	}
	if f.state[r.Project] != "running" {
		t.Fatal("the database does not run again")
	}
	if !f.ran("--file engines/volume-bind.yaml") {
		t.Fatal("the database does not use the disk's folder")
	}
	// And back to the system disk: the folder on the disk goes.
	if err := m.relocate(t.Context(), "orders", ""); err != nil {
		t.Fatal(err)
	}
	if back, _ := m.record("orders"); back.Disk != "" || !f.ran("OPENRDS_VOLUME="+newVolume, "purge") {
		t.Fatalf("moved back: %+v", back)
	}
	if err := m.relocate(t.Context(), "orders", ""); err == nil {
		t.Fatal("a move to the disk it is on")
	}
	if err := m.relocate(t.Context(), "orders", "d00000009"); err == nil {
		t.Fatal("a move to an unknown disk")
	}
}

func TestFailedMoveKeepsTheData(t *testing.T) {
	m, f, r := diskManager(t)
	f.failRun = "copy"
	if err := m.relocate(t.Context(), "orders", "d00000001"); err == nil || !strings.Contains(err.Error(), "was not moved") {
		t.Fatalf("failed copy: %v", err)
	}
	if got, _ := m.record("orders"); got.Disk != "" {
		t.Fatalf("the record moved anyway: %+v", got)
	}
	if !f.ran("volume rm --force "+r.Project+"_data_d00000001") || f.ran("volume rm --force "+r.Project+"_data ") {
		t.Fatal("the partial copy must go, the data must stay")
	}
	if f.state[r.Project] != "running" {
		t.Fatal("the database does not run again after a failed move")
	}
	// Not enough room on the disk: nothing stops.
	f.failRun, f.free = "", 1<<30
	m.forgetDisks(localServer)
	stops := len(f.calls)
	if err := m.relocate(t.Context(), "orders", "d00000001"); err == nil || !strings.Contains(err.Error(), "free") {
		t.Fatalf("a full disk: %v", err)
	}
	for _, c := range f.calls[stops:] {
		if slices.Contains(c, "stop") {
			t.Fatal("the database stopped for a move that cannot fit")
		}
	}
}

func TestMoveInTheMaintenanceWindow(t *testing.T) {
	m, _, _ := diskManager(t)
	target := "d00000001"
	if err := m.scheduleRelocation(t.Context(), "orders", &target); err != nil {
		t.Fatal(err)
	}
	r, _ := m.record("orders")
	if r.PendingDisk == nil || *r.PendingDisk != target {
		t.Fatalf("pending move: %+v", r.PendingDisk)
	}
	open := time.Date(2026, 12, 6, 4, 10, 0, 0, time.UTC) // Sunday, in the default window
	if names := m.dueRelocations(open); !slices.Equal(names, []string{"orders"}) {
		t.Fatalf("due: %v", names)
	}
	if names := m.dueRelocations(open.Add(time.Minute)); len(names) != 0 {
		t.Fatal("one attempt per window")
	}
	if names := m.dueRelocations(open.Add(2 * time.Hour)); len(names) != 0 {
		t.Fatal("outside the window")
	}
	if err := m.releaseDisk(t.Context(), target); err == nil || !strings.Contains(err.Error(), "Cancel") {
		t.Fatalf("a disk with a move waiting cannot go: %v", err)
	}
	if err := m.scheduleRelocation(t.Context(), "orders", nil); err != nil {
		t.Fatal(err)
	}
	if r, _ := m.record("orders"); r.PendingDisk != nil {
		t.Fatal("cancelled move still waits")
	}
	if err := m.scheduleRelocation(t.Context(), "orders", nil); err == nil {
		t.Fatal("nothing to cancel")
	}
}

func TestAddAndReleaseDisks(t *testing.T) {
	var vars []string
	m := testManager(t, func(_ context.Context, _ []string, _ io.Reader, out io.Writer, args ...string) error {
		switch args[0] {
		case "info":
			fmt.Fprint(out, `{"hostname":"vps","dockerRoot":"/var/lib/docker"}`)
		case "run":
			switch args[len(args)-1] {
			case "scan":
				fmt.Fprint(out, hetzner().String())
			case "prepare", "adopt", "release":
				vars = slices.DeleteFunc(slices.Clone(args), func(a string) bool { return !strings.HasPrefix(a, "OPENRDS_") })
				if out != nil {
					fmt.Fprint(out, "mkfs output\n4f3c2b1a-0000-4000-8000-000000000001 ext4\n")
				}
			}
		}
		return nil
	})
	if _, err := m.addDisk(t.Context(), localServer, diskRequest{Device: "/dev/sdb", Name: "orders data", Mode: "keep"}); err == nil {
		t.Fatal("an empty disk has no data to keep")
	}
	if _, err := m.addDisk(t.Context(), localServer, diskRequest{Device: "/dev/sda1", Name: "root", Mode: "format"}); err == nil {
		t.Fatal("the system disk is never offered")
	}
	d, err := m.addDisk(t.Context(), localServer, diskRequest{Device: "/dev/sdb", Name: "orders data", Mode: "format"})
	if err != nil {
		t.Fatal(err)
	}
	if !d.Managed || d.Path != "/mnt/openrds/"+d.ID || d.UUID != "4f3c2b1a-0000-4000-8000-000000000001" || d.FSType != "ext4" ||
		!slices.Contains(vars, "OPENRDS_DEVICE=/dev/sdb") || !slices.Contains(vars, "OPENRDS_MODE=format") || slices.ContainsFunc(vars, func(v string) bool { return strings.HasPrefix(v, "OPENRDS_ERASE") }) {
		t.Fatalf("formatted disk: %+v %v", d, vars)
	}
	if _, err := m.addDisk(t.Context(), localServer, diskRequest{Device: "/dev/sdc", Name: "Orders Data", Mode: "adopt"}); err == nil {
		t.Fatal("two disks with one name")
	}
	adopted, err := m.addDisk(t.Context(), localServer, diskRequest{Device: "/dev/sdc", Name: "provider", Mode: "adopt"})
	if err != nil || adopted.Managed || adopted.Path != "/mnt/HC_Volume_102" {
		t.Fatalf("adopted disk: %+v %v", adopted, err)
	}
	if list := m.diskList(""); len(list) != 2 {
		t.Fatalf("disks: %+v", list)
	}
	if err := m.releaseDisk(t.Context(), adopted.ID); err != nil || !slices.Contains(vars, "OPENRDS_MANAGED=0") {
		t.Fatalf("release: %v %v", err, vars)
	}
	if _, ok := m.disk(adopted.ID); ok {
		t.Fatal("released disk still listed")
	}
}

func TestEraseNeedsTheDeviceTyped(t *testing.T) {
	f := hetzner()
	f.devices[1].PTType = "gpt"
	m := testManager(t, func(_ context.Context, _ []string, _ io.Reader, out io.Writer, args ...string) error {
		switch args[0] {
		case "info":
			fmt.Fprint(out, `{"hostname":"vps","dockerRoot":"/var/lib/docker"}`)
		case "run":
			if args[len(args)-1] == "scan" {
				fmt.Fprint(out, f.String())
			} else if !slices.Contains(args, "OPENRDS_ERASE=/dev/sdb") {
				return errors.New("erased without the name typed")
			} else if out != nil {
				fmt.Fprint(out, "4f3c2b1a-0000-4000-8000-000000000001 ext4\n")
			}
		}
		return nil
	})
	if _, err := m.addDisk(t.Context(), localServer, diskRequest{Device: "/dev/sdb", Name: "x", Mode: "format"}); err == nil || !strings.Contains(err.Error(), "Type /dev/sdb") {
		t.Fatalf("erase without typing: %v", err)
	}
	if _, err := m.addDisk(t.Context(), localServer, diskRequest{Device: "/dev/sdb", Name: "x", Mode: "format", Erase: "/dev/sdb"}); err != nil {
		t.Fatal(err)
	}
}

func TestStorageAutoscaling(t *testing.T) {
	for _, c := range []struct {
		current int
		used    int64
		max     int
		want    int
	}{
		{10, 9 << 30, 100, 12}, // a tenth more is not enough for a fifth free: 9 GiB / 0.8
		{100, 91 << 30, 500, 114},
		{1, 950 << 20, 10, 2},  // at least 1 GiB
		{50, 46 << 30, 52, 52}, // not past the maximum
		{200, 181 << 30, 1000, 227},
	} {
		if got := autoscaleTarget(c.current, c.used, c.max); got != c.want {
			t.Errorf("autoscaleTarget(%d, %d GiB, %d) = %d, want %d", c.current, c.used>>30, c.max, got, c.want)
		}
	}
	for _, c := range []struct {
		limit, max int
		ok         bool
	}{
		{10, 100, true},
		{10, 0, true},
		{0, 100, false}, // uncapped
		{10, 5, false},
		{10, maxDiskGiB + 1, false},
	} {
		if err := checkAutoscale(instanceSpec{DiskGiB: c.limit, AutoscaleMaxGiB: c.max}); (err == nil) != c.ok {
			t.Errorf("checkAutoscale(%d, %d) = %v", c.limit, c.max, err)
		}
	}
}

func TestDiskSpaceAlarm(t *testing.T) {
	m := testManager(t, newFakeDocker().run)
	m.disks.views = map[string]serverDisks{localServer: {Server: localServer, CheckedAt: time.Now().UTC(),
		System: &systemDisk{SizeBytes: 100 << 30, FreeBytes: 5 << 30},
		Disks:  []diskView{{disk: disk{ID: "d00000001", Name: "volume-1"}, State: "ready", SizeBytes: 100 << 30, FreeBytes: 60 << 30}}}}
	now := time.Now().UTC()
	for i := 0; i < alarmStateChange; i++ {
		m.evaluateAlarms(t.Context(), now.Add(time.Duration(i)*time.Second))
	}
	firing := m.alarms.firing("")
	if len(firing) != 1 || firing[0].Disk != "local/system" || firing[0].Database != "System disk on This server" || firing[0].Title != "Disk above 85% full" {
		t.Fatalf("firing: %+v", firing)
	}
	items, _ := m.readActivity()
	if len(items) == 0 || items[0].Kind != "disk" || !strings.Contains(items[0].Detail, "5.0 GiB free") {
		t.Fatalf("event: %+v", items)
	}
	m.disks.views[localServer].System.FreeBytes = 50 << 30
	for i := 0; i < alarmStateChange; i++ {
		m.evaluateAlarms(t.Context(), now.Add(time.Minute+time.Duration(i)*time.Second))
	}
	if firing := m.alarms.firing(""); len(firing) != 0 {
		t.Fatalf("resolved: %+v", firing)
	}
}

func TestOlderAlarmFilesGetTheDiskSpaceAlarmOnce(t *testing.T) {
	m := testManager(t, newFakeDocker().run)
	if err := writeJSON(m.alarmsPath(), alarmConfig{Rules: recommendedAlarms()[:6]}); err != nil {
		t.Fatal(err)
	}
	cfg, err := m.loadAlarms()
	if err != nil || len(cfg.Rules) != 7 || cfg.Rules[6].ID != "disk-space" {
		t.Fatalf("migrated: %+v %v", cfg, err)
	}
	if err := m.deleteAlarm(t.Context(), "disk-space"); err != nil {
		t.Fatal(err)
	}
	if cfg, _ := m.loadAlarms(); len(cfg.Rules) != 6 {
		t.Fatal("a deleted disk space alarm came back")
	}
}
