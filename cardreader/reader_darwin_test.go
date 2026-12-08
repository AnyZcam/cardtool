package cardreader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"cardtool/partition"
)

// What diskutil info said of real devices, as far as isCard reads it.
func TestIsCard(t *testing.T) {
	for name, c := range map[string]struct {
		info map[string]any
		want bool
	}{
		"an SD card in a dock's reader": {map[string]any{
			"WholeDisk": true, "VirtualOrPhysical": "Physical", "BusProtocol": "USB", "Internal": false,
			"Removable": true, "RemovableMedia": true, "Ejectable": true, "WritableMedia": true,
		}, true},
		"a MacBook's own SD slot": {map[string]any{
			"WholeDisk": true, "VirtualOrPhysical": "Physical", "BusProtocol": "Secure Digital", "Internal": true,
			"RemovableMedia": true, "Ejectable": true, "WritableMedia": true,
		}, true},
		"a USB hard drive": {map[string]any{
			"WholeDisk": true, "VirtualOrPhysical": "Physical", "BusProtocol": "USB", "Internal": false,
			"Removable": false, "RemovableMedia": false, "Ejectable": true, "WritableMedia": true,
		}, false},
		"a CFexpress reader that does not call its media removable": {map[string]any{
			"WholeDisk": true, "VirtualOrPhysical": "Physical", "BusProtocol": "USB", "Internal": false,
			"RemovableMedia": false, "WritableMedia": true, "MediaName": "PG05.5 CFexpress B Reader",
		}, true},
		"a USB SSD": {map[string]any{
			"WholeDisk": true, "VirtualOrPhysical": "Physical", "BusProtocol": "USB", "Internal": false,
			"RemovableMedia": false, "WritableMedia": true, "MediaName": "Extreme SSD",
		}, false},
		"a Thunderbolt SSD": {map[string]any{
			"WholeDisk": true, "VirtualOrPhysical": "Physical", "BusProtocol": "PCI-Express", "Internal": false,
			"RemovableMedia": false, "Ejectable": true, "WritableMedia": true,
		}, false},
		"the Mac's own SSD": {map[string]any{
			"WholeDisk": true, "VirtualOrPhysical": "Physical", "BusProtocol": "Apple Fabric", "Internal": true,
			"RemovableMedia": false, "WritableMedia": true,
		}, false},
		"a disk image": {map[string]any{
			"WholeDisk": true, "VirtualOrPhysical": "Virtual", "BusProtocol": "Disk Image", "Internal": false,
			"RemovableMedia": true, "Ejectable": true, "WritableMedia": true,
		}, false},
		"a partition of a card": {map[string]any{
			"WholeDisk": false, "VirtualOrPhysical": "Physical", "BusProtocol": "USB", "Internal": false,
			"RemovableMedia": true, "WritableMedia": true,
		}, false},
		// A card whose switch is on is a card: the reader says what is
		// the matter with it.
		"a write-protected card": {map[string]any{
			"WholeDisk": true, "VirtualOrPhysical": "Physical", "BusProtocol": "USB", "Internal": false,
			"RemovableMedia": true, "WritableMedia": false,
		}, true},
		"this Mac's own media": {map[string]any{
			"WholeDisk": true, "VirtualOrPhysical": "Physical", "BusProtocol": "USB", "Internal": false,
			"RemovableMedia": true, "WritableMedia": true, "OSInternalMedia": true,
		}, false},
		"removable media on another bus": {map[string]any{
			"WholeDisk": true, "VirtualOrPhysical": "Physical", "BusProtocol": "SATA", "Internal": false,
			"RemovableMedia": true, "WritableMedia": true,
		}, false},
		"a CFexpress reader on Thunderbolt": {map[string]any{
			"WholeDisk": true, "VirtualOrPhysical": "Physical", "BusProtocol": "PCI-Express", "Internal": false,
			"RemovableMedia": false, "WritableMedia": true, "MediaName": "CFexpress Card",
		}, true},
		"a Sony card in a reader on Thunderbolt": {map[string]any{
			"WholeDisk": true, "VirtualOrPhysical": "Physical", "BusProtocol": "PCI-Express", "Internal": false,
			"RemovableMedia": false, "WritableMedia": true, "MediaName": "CEB-G128", "Size": int64(128_035_676_160),
		}, true},
		"a drive larger than any card that calls itself a card reader": {map[string]any{
			"WholeDisk": true, "VirtualOrPhysical": "Physical", "BusProtocol": "USB", "Internal": false,
			"RemovableMedia": false, "WritableMedia": true, "MediaName": "Card Reader", "Size": int64(8_000_000_000_000),
		}, false},
		"something internal that is removable": {map[string]any{
			"WholeDisk": true, "VirtualOrPhysical": "Physical", "BusProtocol": "SATA", "Internal": true,
			"RemovableMedia": true, "WritableMedia": true,
		}, false},
		"nothing known": {map[string]any{}, false},
	} {
		if got := isCard(c.info); got != c.want {
			t.Errorf("%s: isCard = %v, want %v (%s)", name, got, c.want, notCard(c.info))
		}
	}
}

// What diskutil said of real drives and of disks a CFexpress reader made of
// its card, and whether the user may be asked if it is the card.
func TestMayBeCard(t *testing.T) {
	external := func(protocol string, size int64, media string) map[string]any {
		return map[string]any{
			"WholeDisk": true, "VirtualOrPhysical": "Physical", "BusProtocol": protocol, "Internal": false,
			"RemovableMedia": false, "Ejectable": true, "WritableMedia": true, "MediaName": media, "Size": size,
		}
	}
	exfat := map[string]any{"Content": "GUID_partition_scheme", "Partitions": []any{
		map[string]any{"Content": "EFI"}, map[string]any{"Content": "Microsoft Basic Data", "MountPoint": "/Volumes/NIKON Z 8"},
	}}
	apfs := map[string]any{"Content": "GUID_partition_scheme", "Partitions": []any{
		map[string]any{"Content": "EFI"}, map[string]any{"Content": "Apple_APFS"},
	}}
	for name, c := range map[string]struct {
		info, entry map[string]any
		want        bool
	}{
		"a 24 TB USB hard drive":          {external("USB", 24_000_277_249_536, "Expansion HDD"), exfat, false},
		"a 7.7 TB SSD on Thunderbolt":     {external("PCI-Express", 7_681_501_126_656, "VO007680KWUED"), exfat, false},
		"a card in a USB reader":          {external("USB", 256_060_514_304, "ASM236x series"), exfat, true},
		"a card in a Thunderbolt reader":  {external("PCI-Express", 512_110_190_592, "Generic"), exfat, true},
		"a 4 TB card":                     {external("USB", 4_000_787_030_016, "USB3.2 NVMe"), exfat, true},
		"an SSD with a Mac's file system": {external("USB", 1_000_204_886_016, "Samsung PSSD T7"), apfs, false},
		"an empty card":                   {external("USB", 160_041_885_696, "USB3.2 NVMe"), map[string]any{"Content": ""}, true},
		"the Mac's own SSD": {map[string]any{
			"WholeDisk": true, "VirtualOrPhysical": "Physical", "BusProtocol": "Apple Fabric", "Internal": true,
			"RemovableMedia": false, "WritableMedia": true, "Size": int64(500_000_000_000),
		}, exfat, false},
		"a SATA drive in a dock": {external("SATA", 1_000_000_000_000, "WDC WD10"), exfat, false},
		"a disk image": {map[string]any{
			"WholeDisk": true, "VirtualOrPhysical": "Virtual", "BusProtocol": "Disk Image", "Internal": false,
			"RemovableMedia": false, "Size": int64(1_000_000_000),
		}, exfat, false},
		"a partition": {map[string]any{
			"WholeDisk": false, "VirtualOrPhysical": "Physical", "BusProtocol": "USB", "Internal": false, "Size": int64(1_000_000_000),
		}, exfat, false},
		"nothing known": {map[string]any{}, map[string]any{}, false},
	} {
		if got := mayBeCard(c.info, c.entry) == ""; got != c.want {
			t.Errorf("%s: mayBeCard = %v, want %v (%s)", name, got, c.want, mayBeCard(c.info, c.entry))
		}
	}
	if got := mounted(exfat); len(got) != 1 || got[0] != "/Volumes/NIKON Z 8" {
		t.Errorf("mounted: %q", got)
	}
}

// What the I/O registry tells of the devices the disks are on: the nearest
// names each disk.
func TestRegistryWalk(t *testing.T) {
	tree := map[string]any{
		"USB Product Name": "USB3.0 Hub", "USB Vendor Name": "Hub Maker",
		"IORegistryEntryChildren": []any{
			map[string]any{
				"USB Product Name": "CFexpress Card Reader", "kUSBProductString": "CFexpress Card Reader",
				"IORegistryEntryChildren": []any{
					map[string]any{"IORegistryEntryChildren": []any{
						map[string]any{"BSD Name": "disk7", "Whole": true, "IORegistryEntryChildren": []any{
							map[string]any{"BSD Name": "disk7s1", "Whole": false},
						}},
					}},
				},
			},
			map[string]any{"BSD Name": "disk8", "Whole": true},
		},
	}
	names := map[string][]string{}
	registryWalk(tree, nil, names)
	if got := names["disk7"]; len(got) != 2 || got[0] != "CFexpress Card Reader" {
		t.Errorf("disk7: %q", got)
	}
	if got := names["disk8"]; len(got) != 2 || got[0] != "USB3.0 Hub" {
		t.Errorf("disk8: %q", got)
	}
	if _, ok := names["disk7s1"]; ok {
		t.Error("a partition is named")
	}
	// What ioreg prints is read, with numbers too large for an int64.
	v, err := decodePlist([]byte(`<?xml version="1.0"?><plist version="1.0"><array><dict><key>Model Number</key><string>CEB-G128</string><key>Big</key><integer>18446744073709551615</integer></dict></array></plist>`))
	if err != nil || len(dicts(v)) != 1 || str(dicts(v)[0], "Model Number") != "CEB-G128" {
		t.Errorf("%v, %v", v, err)
	}
}

// A card in a reader on Thunderbolt or USB4 says the PCI Express generation
// it can run at; a disk under a USB controller says none.
func TestPCIeWalk(t *testing.T) {
	// As ioreg -a prints the PCI devices: a bridge (class 06 04), the
	// NUMINUO CFexpress 4.0 card behind it (01 08 02, Gen4 x2, running at
	// Gen4), a CFexpress 2.0 card (Gen3), and a USB controller (0C 03 30)
	// with a reader on it.
	pci := func(class string, caps int, children string) string {
		return fmt.Sprintf(`<dict><key>class-code</key><data>
	%s
	</data><key>IOPCIExpressLinkCapabilities</key><integer>%d</integer><key>IORegistryEntryChildren</key><array>%s</array></dict>`, class, caps, children)
	}
	disk := func(bsd string, partitions string) string {
		return `<dict><key>IORegistryEntryChildren</key><array><dict><key>BSD Name</key><string>` + bsd + `</string><key>Whole</key><true/><key>IORegistryEntryChildren</key><array>` + partitions + `</array></dict></array></dict>`
	}
	partition := `<dict><key>BSD Name</key><string>disk4s1</string><key>Whole</key><false/></dict>`
	tree := `<?xml version="1.0"?><plist version="1.0"><array>` +
		pci("AAQGAA==", 21194769,
			pci("AAQGAA==", 8087620, pci("AggBAA==", 4417572, disk("disk4", partition)))+
				pci("AAQGAA==", 8087620, pci("AggBAA==", 0x436823, disk("disk6", ""))),
		) +
		pci("MAMMAA==", 0x436824, disk("disk5", "")) +
		`</array></plist>`
	v, err := decodePlist([]byte(tree))
	if err != nil {
		t.Fatal(err)
	}
	gens := map[string]int{}
	for _, root := range dicts(v) {
		pcieWalk(root, 0, gens)
	}
	if want := map[string]int{"disk4": 4, "disk6": 3}; !maps.Equal(gens, want) {
		t.Errorf("got %v, want %v", gens, want)
	}
}

// What diskutil says of a partition's file system, and what the cameras
// read of it.
func TestFileSystem(t *testing.T) {
	for name, c := range map[string]struct {
		content string
		info    map[string]any
		want    partition.FS
	}{
		"exFAT":            {"Microsoft Basic Data", map[string]any{"FilesystemType": "exfat", "FilesystemName": "ExFAT"}, partition.FSExFAT},
		"exFAT in an MBR":  {"Windows_NTFS", map[string]any{"FilesystemType": "exfat", "FilesystemName": "ExFAT"}, partition.FSExFAT},
		"FAT32":            {"DOS_FAT_32", map[string]any{"FilesystemType": "msdos", "FilesystemName": "MS-DOS FAT32"}, partition.FSFAT32},
		"FAT16":            {"DOS_FAT_16", map[string]any{"FilesystemType": "msdos", "FilesystemName": "MS-DOS FAT16"}, partition.FSFAT16},
		"FAT12":            {"DOS_FAT_12", map[string]any{"FilesystemType": "msdos", "FilesystemUserVisibleName": "MS-DOS (FAT12)"}, "FAT12"},
		"NTFS":             {"Microsoft Basic Data", map[string]any{"FilesystemType": "ntfs", "FilesystemName": "NTFS"}, partition.FSNTFS},
		"APFS":             {"Apple_APFS", map[string]any{}, "APFS"},
		"Mac OS Extended":  {"Apple_HFS", map[string]any{"FilesystemType": "hfs", "FilesystemName": "Journaled HFS+"}, "Mac OS Extended"},
		"another":          {"Linux", map[string]any{"FilesystemType": "ufsd_ExtFS", "FilesystemName": "Ext4"}, "Ext4"},
		"no file system":   {"Microsoft Basic Data", map[string]any{}, partition.FSUnknown},
		"nothing is known": {"", nil, partition.FSUnknown},
	} {
		got := fileSystem(c.content, c.info)
		if got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
		if readable := c.want == partition.FSExFAT || c.want == partition.FSFAT32; got.Readable() != readable {
			t.Errorf("%s: readable %v", name, got.Readable())
		}
	}
}

func TestDecodePlist(t *testing.T) {
	const doc = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>AllDisksAndPartitions</key>
	<array>
		<dict>
			<key>Content</key>
			<string>GUID_partition_scheme</string>
			<key>DeviceIdentifier</key>
			<string>disk4</string>
			<key>OSInternal</key>
			<false/>
			<key>Partitions</key>
			<array>
				<dict>
					<key>DeviceIdentifier</key>
					<string>disk4s1</string>
					<key>Size</key>
					<integer>312475648</integer>
					<key>VolumeName</key>
					<string>A &amp; B</string>
				</dict>
			</array>
			<key>Size</key>
			<integer>314572800</integer>
		</dict>
	</array>
	<key>Empty</key>
	<string></string>
	<key>Ratio</key>
	<real>0.5</real>
	<key>Yes</key>
	<true/>
</dict>
</plist>`
	v, err := decodePlist([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	root := v.(map[string]any)
	disks := dicts(root["AllDisksAndPartitions"])
	if len(disks) != 1 || str(disks[0], "DeviceIdentifier") != "disk4" || num(disks[0], "Size") != 314572800 || flag(disks[0], "OSInternal", true) {
		t.Fatalf("disk: %v", disks)
	}
	parts := dicts(disks[0]["Partitions"])
	if len(parts) != 1 || str(parts[0], "VolumeName") != "A & B" || num(parts[0], "Size") != 312475648 {
		t.Errorf("partitions: %v", parts)
	}
	if !flag(root, "Yes", false) || root["Ratio"] != 0.5 || str(root, "Empty") != "" || !flag(root, "Missing", true) {
		t.Errorf("root: %v", root)
	}
	if _, err := decodePlist([]byte("not a plist")); err == nil {
		t.Error("no error for what is not a property list")
	}
}

// authopen sends the open device over a socket: the app must take it.
func TestReceiveFD(t *testing.T) {
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(pair[0])

	path := filepath.Join(t.TempDir(), "sent")
	if err := os.WriteFile(path, []byte("through the socket"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Sendmsg(pair[1], []byte{0, 0}, syscall.UnixRights(int(f.Fd())), nil, 0); err != nil {
		t.Fatal(err)
	}
	f.Close()
	syscall.Close(pair[1])

	fd, status, err := receiveFD(pair[0])
	if err != nil || status != 0 || fd < 0 {
		t.Fatalf("fd %d, status %d, %v", fd, status, err)
	}
	got := os.NewFile(uintptr(fd), "received")
	defer got.Close()
	data := make([]byte, 64)
	n, _ := got.ReadAt(data, 0)
	if string(data[:n]) != "through the socket" {
		t.Errorf("read %q", data[:n])
	}

	// The user canceled: an error number, and no file descriptor.
	pair, _ = syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	syscall.Sendmsg(pair[1], []byte{0, byte(syscall.ECANCELED)}, nil, nil, 0)
	syscall.Close(pair[1])
	if fd, status, err := receiveFD(pair[0]); err != nil || fd != -1 || syscall.Errno(status) != syscall.ECANCELED {
		t.Errorf("canceled: fd %d, status %d, %v", fd, status, err)
	}
	syscall.Close(pair[0])

	// A sender that goes away without sending anything.
	pair, _ = syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	syscall.Close(pair[1])
	if _, _, err := receiveFD(pair[0]); err == nil {
		t.Error("no error without an answer")
	}
	syscall.Close(pair[0])
}

// image is a disk image attached as a card, for the tests that follow.
// They run with ZFLASHKIT_DISK_TESTS=1 only: they attach disk images.
func image(t *testing.T, layout, fs string) (dev string) {
	t.Helper()
	if os.Getenv("ZFLASHKIT_DISK_TESTS") == "" {
		t.Skip("set ZFLASHKIT_DISK_TESTS=1 to run the tests that attach disk images")
	}
	path := filepath.Join(t.TempDir(), "card.dmg")
	if out, err := exec.Command("/usr/bin/hdiutil", "create", "-size", "64m", "-fs", fs, "-layout", layout, "-volname", "ZPTEST", path).CombinedOutput(); err != nil {
		t.Fatalf("hdiutil create: %v: %s", err, out)
	}
	out, err := exec.Command("/usr/bin/hdiutil", "attach", "-nomount", path).Output()
	if err != nil {
		t.Fatalf("hdiutil attach: %v", err)
	}
	dev = strings.Fields(string(out))[0]
	t.Cleanup(func() { exec.Command("/usr/bin/hdiutil", "detach", "-force", dev).Run() })

	// Nothing below may run on anything but that image.
	info, err := plist(context.Background(), "info", "-plist", strings.TrimPrefix(dev, "/dev/"))
	if err != nil || str(info, "BusProtocol") != "Disk Image" || str(info, "VirtualOrPhysical") != "Virtual" {
		t.Fatalf("%s is not a disk image: %v %v", dev, info["BusProtocol"], err)
	}
	t.Setenv(DeviceEnv, dev)
	return dev
}

// watch starts a reader on the image and waits for it to see the card.
func watch(t *testing.T) (r *Reader, dir string, events chan bool) {
	t.Helper()
	dir = t.TempDir()
	r = New(dir, func(m string) { t.Log(m) })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	events = make(chan bool, 16)
	r.Watch(ctx, func(present bool, kind Kind) { events <- present })
	expect(t, events, true)
	return r, dir, events
}

func expect(t *testing.T, events chan bool, want bool) {
	t.Helper()
	select {
	case got := <-events:
		if got != want {
			t.Fatalf("the reader says present=%v, want %v", got, want)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("the reader did not say present=%v", want)
	}
}

func rawInfo(t *testing.T, dev string) partition.Info {
	t.Helper()
	f, err := os.Open("/dev/r" + strings.TrimPrefix(dev, "/dev/"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	stat, _ := plist(context.Background(), "info", "-plist", strings.TrimPrefix(dev, "/dev/"))
	info, err := partition.Inspect(fileDevice{f: f, blockSize: 512, blocks: num(stat, "Size") / 512})
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// The whole memory card step on a card with a GPT alone, as Disk Utility
// makes one, with each of the file systems the cameras read.
func TestCardWithGPT(t *testing.T) {
	for fs, typ := range map[string]byte{"MS-DOS FAT32": partition.TypeFAT32LBA, "ExFAT": partition.TypeExFAT} {
		t.Run(fs, func(t *testing.T) {
			dev := image(t, "GPTSPUD", fs)
			r, dir, events := watch(t)
			ctx := context.Background()

			table, err := r.PartitionTable(ctx)
			if err != nil || table != TableGPT {
				t.Fatalf("partition table %q, %v", table, err)
			}
			before := rawInfo(t, dev)
			if before.Scheme != partition.SchemeProtective || before.Ready {
				t.Fatalf("the image starts as %q", before.Scheme)
			}

			if err := r.AddMBR(ctx); err != nil {
				t.Fatal(err)
			}
			after := rawInfo(t, dev)
			entry := after.MBR.Entries[0]
			if after.Scheme != partition.SchemeMBR || !after.Ready || after.GPT != nil ||
				entry.Status != partition.Bootable || entry.Type != typ || uint64(entry.LBA) != before.Data.First ||
				uint64(entry.Sectors) != before.Data.Sectors() || after.FS != before.FS {
				t.Fatalf("after AddMBR: %q %+v", after.Scheme, after.MBR.Entries)
			}
			for i, e := range after.MBR.Entries[1:] {
				if e != (partition.MBREntry{}) {
					t.Errorf("entry %d: %+v", i+2, e)
				}
			}
			if table, err := r.PartitionTable(ctx); err != nil || table != TableMBR {
				t.Errorf("partition table after AddMBR %q, %v", table, err)
			}
			kept, _ := filepath.Glob(filepath.Join(dir, "replaced-sectors", "*.bin"))
			if len(kept) != 1 {
				t.Fatalf("kept sectors: %v", kept)
			}
			if data, _ := os.ReadFile(kept[0]); !bytes.HasPrefix(data, []byte("ZFlashKit: sectors of 512 bytes")) || !bytes.Contains(data, []byte("EFI PART")) {
				t.Errorf("what was kept is not the card's tables")
			}
			// Again: nothing to do, nothing kept.
			if err := r.AddMBR(ctx); err != nil {
				t.Error(err)
			}
			if kept, _ := filepath.Glob(filepath.Join(dir, "replaced-sectors", "*.bin")); len(kept) != 1 {
				t.Errorf("kept sectors after the second time: %v", kept)
			}

			// macOS still reads the card, and the file reaches it.
			src := filepath.Join(t.TempDir(), "zflashcore-test.img")
			payload := bytes.Repeat([]byte("ZFlashCore "), 300_000) // 3.3 MB
			if err := os.WriteFile(src, payload, 0o644); err != nil {
				t.Fatal(err)
			}
			var steps []int
			if err := r.Copy(ctx, src, func(p int) { steps = append(steps, p) }); err != nil {
				t.Fatal(err)
			}
			if len(steps) < 3 || steps[0] != 0 || steps[len(steps)-1] != 100 {
				t.Errorf("progress %v", steps)
			}
			for i := 1; i < len(steps); i++ {
				if steps[i] <= steps[i-1] {
					t.Errorf("progress goes back: %v", steps)
					break
				}
			}
			_, info, _ := r.current()
			pinfo, _ := plist(ctx, "info", "-plist", info.volume)
			mount := str(pinfo, "MountPoint")
			if got, err := os.ReadFile(filepath.Join(mount, "zflashcore-test.img")); err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("the file on the card: %d bytes, %v", len(got), err)
			}
			// Nothing of macOS's own beside it, nor of the copy.
			if left, _ := filepath.Glob(filepath.Join(mount, "*zflashcore-test.img*")); len(left) != 1 {
				t.Errorf("on the card beside the file: %v", left)
			}
			if left, _ := filepath.Glob(filepath.Join(mount, "._zflashcore*")); len(left) != 0 {
				t.Errorf("macOS's own file beside it is left on the card: %v", left)
			}

			if err := r.Unmount(ctx); err != nil {
				t.Fatal(err)
			}
			pinfo, _ = plist(ctx, "info", "-plist", info.volume)
			if str(pinfo, "MountPoint") != "" {
				t.Errorf("still mounted at %s", str(pinfo, "MountPoint"))
			}
			// The card stays in the reader until it is taken out.
			select {
			case got := <-events:
				t.Fatalf("after unmounting, the reader says present=%v", got)
			case <-time.After(2 * pollEvery):
			}
			exec.Command("/usr/bin/hdiutil", "detach", dev).Run()
			expect(t, events, false)
		})
	}
}

// A card as the cameras format it: an MBR of its own.
func TestCardWithMBR(t *testing.T) {
	for _, fs := range []string{"MS-DOS FAT32", "ExFAT"} {
		t.Run(fs, func(t *testing.T) {
			dev := image(t, "MBRSPUD", fs)
			r, dir, _ := watch(t)
			ctx := context.Background()
			if table, err := r.PartitionTable(ctx); err != nil || table != TableMBR {
				t.Fatalf("partition table %q, %v", table, err)
			}
			before := rawInfo(t, dev)
			if err := r.AddMBR(ctx); err != nil {
				t.Error(err)
			}
			if kept, _ := filepath.Glob(filepath.Join(dir, "replaced-sectors", "*")); len(kept) != 0 {
				t.Errorf("a sector was replaced: %v", kept)
			}
			if after := rawInfo(t, dev); after.Scheme != partition.SchemeMBR || after.MBR != before.MBR {
				t.Error("the MBR changed")
			}
			src := filepath.Join(t.TempDir(), "os.img")
			os.WriteFile(src, []byte("small"), 0o644)
			if err := r.Copy(ctx, src, func(int) {}); err != nil {
				t.Fatal(err)
			}
			if err := r.Unmount(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Cards the cameras could not use are for their owner to format: the
// reader says so, and leaves them as they are.
func TestCardsRefused(t *testing.T) {
	for name, c := range map[string]struct {
		layout, fs string
		want       error
		found      string
	}{
		"no partition table":        {"NONE", "ExFAT", partition.ErrNoPartitionTable, ""},
		"a Mac file system":         {"GPTSPUD", "HFS+", partition.ErrNoDataPartition, "Mac OS Extended"},
		"an MBR, a Mac file system": {"MBRSPUD", "HFS+", partition.ErrNoDataPartition, "Mac OS Extended"},
	} {
		t.Run(name, func(t *testing.T) {
			image(t, c.layout, c.fs)
			r, dir, _ := watch(t)
			_, err := r.PartitionTable(context.Background())
			var format *FormatError
			if !errors.Is(err, c.want) || !errors.As(err, &format) || format.Found != c.found {
				t.Errorf("PartitionTable: %v (%+v), want %v with %q", err, format, c.want, c.found)
			}
			if err := r.AddMBR(context.Background()); err == nil {
				t.Error("AddMBR did not fail")
			}
			if err := r.Copy(context.Background(), "/etc/hosts", func(int) {}); err == nil {
				t.Error("Copy did not fail")
			}
			if kept, _ := filepath.Glob(filepath.Join(dir, "*")); len(kept) != 0 {
				t.Errorf("the reader wrote %v", kept)
			}
		})
	}
}
