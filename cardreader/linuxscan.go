package cardreader

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"cardtool/partition"
)

// Linux: what the kernel and udev tell of the disks, in files any user
// may read. This file only reads those files, under the directories of
// lxRoots, and decides by what they say: it is built on every system, so
// that its tests run on every system. What takes Linux itself, opening,
// writing and mounting a card, is in reader_linux.go.

// lxRoots are where the files are: "/sys", "/run/udev/data", "/proc" and
// "/dev" on a system, a directory of the test's own in a test.
type lxRoots struct {
	sys, udev, proc, dev string
}

// lxPart is a partition as the kernel lists it.
type lxPart struct {
	// name is its device: sdb1, mmcblk0p1.
	name string
	// number is its place in the table, from 1.
	number int
	// start and size are in bytes.
	start, size uint64
	// devno is its device number, as "8:17".
	devno string
}

// lxDisk is a disk as the kernel lists it.
type lxDisk struct {
	// name is its device: sdb, mmcblk0.
	name      string
	size      uint64
	blockSize int
	removable bool
	readOnly  bool
	// usb is whether it hangs on USB; mmc is "SD" or "MMC" for a card in
	// a slot of the computer and for storage soldered to it, "" for any
	// other disk.
	usb            bool
	mmc            string
	vendor, model  string
	devno          string
	parts          []lxPart
	virtual, whole bool
}

func lxRead(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func lxNumber(path string) uint64 {
	n, _ := strconv.ParseUint(lxRead(path), 10, 64)
	return n
}

// lxScan reads one disk, or fails when there is none of that name.
func lxScan(roots lxRoots, name string) (lxDisk, error) {
	dir := filepath.Join(roots.sys, "block", name)
	if _, err := os.Stat(filepath.Join(dir, "size")); err != nil {
		return lxDisk{}, fmt.Errorf("%s is not a disk", name)
	}
	d := lxDisk{
		name: name,
		// The kernel counts sizes in units of 512 bytes, whatever the
		// disk's sectors are.
		size:      lxNumber(filepath.Join(dir, "size")) * 512,
		blockSize: int(lxNumber(filepath.Join(dir, "queue", "logical_block_size"))),
		removable: lxRead(filepath.Join(dir, "removable")) == "1",
		readOnly:  lxRead(filepath.Join(dir, "ro")) == "1",
		vendor:    lxRead(filepath.Join(dir, "device", "vendor")),
		model:     lxRead(filepath.Join(dir, "device", "model")),
		devno:     lxRead(filepath.Join(dir, "dev")),
		whole:     true,
	}
	// Where the disk hangs shows in where its directory really is:
	// /sys/devices/pci…/usb2/2-1/…/block/sdb.
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		real = dir
	}
	for _, part := range strings.Split(filepath.ToSlash(real), "/") {
		if strings.HasPrefix(part, "usb") {
			d.usb = true
		}
		if part == "virtual" {
			d.virtual = true
		}
	}
	if strings.HasPrefix(name, "mmcblk") {
		if d.mmc = lxRead(filepath.Join(dir, "device", "type")); d.mmc == "" {
			d.mmc = "MMC"
		}
		d.model = lxRead(filepath.Join(dir, "device", "name"))
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		sub := filepath.Join(dir, e.Name())
		number := lxNumber(filepath.Join(sub, "partition"))
		if number == 0 {
			continue
		}
		d.parts = append(d.parts, lxPart{
			name:   e.Name(),
			number: int(number),
			start:  lxNumber(filepath.Join(sub, "start")) * 512,
			size:   lxNumber(filepath.Join(sub, "size")) * 512,
			devno:  lxRead(filepath.Join(sub, "dev")),
		})
	}
	sort.Slice(d.parts, func(i, j int) bool { return d.parts[i].number < d.parts[j].number })
	return d, nil
}

// lxDisks lists the disks of the system, by name.
func lxDisks(roots lxRoots) []lxDisk {
	entries, _ := os.ReadDir(filepath.Join(roots.sys, "block"))
	var disks []lxDisk
	for _, e := range entries {
		if d, err := lxScan(roots, e.Name()); err == nil {
			disks = append(disks, d)
		}
	}
	sort.Slice(disks, func(i, j int) bool { return disks[i].name < disks[j].name })
	return disks
}

// lxMount is a file system that is mounted.
type lxMount struct {
	devno    string
	point    string
	readOnly bool
}

// lxMounts reads what is mounted, from /proc/self/mountinfo: a line has
// the device number third, the mount point fifth and its options sixth.
func lxMounts(roots lxRoots) []lxMount {
	data, err := os.ReadFile(filepath.Join(roots.proc, "self", "mountinfo"))
	if err != nil {
		return nil
	}
	var mounts []lxMount
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 6 {
			continue
		}
		m := lxMount{devno: f[2], point: lxUnescape(f[4])}
		for _, opt := range strings.Split(f[5], ",") {
			m.readOnly = m.readOnly || opt == "ro"
		}
		mounts = append(mounts, m)
	}
	return mounts
}

// lxUnescape reads a path of mountinfo, where a space is written \040.
func lxUnescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// lxSystemDisk reports whether the system runs from a disk: one of its
// file systems is the root, or holds what the system starts from.
func lxSystemDisk(d lxDisk, mounts []lxMount) bool {
	own := map[string]bool{d.devno: true}
	for _, p := range d.parts {
		own[p.devno] = true
	}
	for _, m := range mounts {
		if !own[m.devno] {
			continue
		}
		switch m.point {
		case "/", "/boot", "/boot/efi", "/efi", "/usr", "/home", "/var":
			return true
		}
	}
	return false
}

// lxNotCard says why a disk is not taken for a memory card in a reader,
// or "" for one that is: removable media in a USB reader, or an SD card in
// a slot of the computer, and not a disk the system runs from. A drive in
// an enclosure is not removable media, and is never taken for a card. Some
// CFexpress readers do not call their media removable either: those count
// when they call themselves CFexpress or XQD readers.
func lxNotCard(d lxDisk, mounts []lxMount) string {
	switch {
	case d.virtual:
		return "it is not a physical disk"
	case lxSystemDisk(d, mounts):
		return "this system runs from it"
	case d.mmc == "SD":
		return ""
	case d.mmc != "":
		return "it is this computer's own storage"
	case !d.usb:
		return "it is not in a USB reader or an SD slot"
	case d.removable || namedCFexpress(d.vendor, d.model):
		return ""
	}
	return "its media is not removable, as a drive's is not"
}

// lxCard is a disk as the reader lists its cards.
func lxCard(d lxDisk) disk {
	name := strings.TrimSpace(d.vendor + " " + d.model)
	kind := kindOf(d.vendor, d.model)
	if d.mmc != "" {
		kind = KindSD
		if name == "" {
			name = "SD card"
		}
	}
	if name == "" {
		name = d.name
	}
	return disk{id: d.name, name: name, size: d.size, blockSize: d.blockSize, kind: kind, readOnly: d.readOnly}
}

// lxProps reads what udev knows of a block device, by its device number:
// the lines "E:NAME=value" of its file.
func lxProps(roots lxRoots, devno string) map[string]string {
	props := map[string]string{}
	data, err := os.ReadFile(filepath.Join(roots.udev, "b"+devno))
	if err != nil {
		return props
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "E:"); ok {
			if name, value, ok := strings.Cut(rest, "="); ok {
				props[name] = value
			}
		}
	}
	return props
}

// The types of the partitions of a GPT, as udev writes them.
const (
	lxTypeEFI       = "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"
	lxTypeReserved  = "e3c9e316-0b5c-4db8-817d-f92df00215ae"
	lxTypeBasicData = "ebd0a0a2-b9e5-4433-87c0-68b6b72699c7"
)

// lxFS names the file system of a partition as udev tells it.
func lxFS(props map[string]string) partition.FS {
	typ, version := props["ID_FS_TYPE"], strings.ToUpper(props["ID_FS_VERSION"])
	switch {
	case typ == "exfat":
		return partition.FSExFAT
	case typ == "vfat" && version == "FAT16":
		return partition.FSFAT16
	case typ == "vfat" && version == "FAT12":
		return "FAT12"
	case typ == "vfat":
		return partition.FSFAT32
	case typ == "ntfs":
		return partition.FSNTFS
	}
	return partition.FS(typ)
}

// lxInspect tells the card's partition table and the partition the camera
// reads from what udev says of them, for a user who may not read the card
// itself. told is whether udev said anything of the card at all.
func lxInspect(roots lxRoots, d lxDisk) (info cardInfo, told bool, err error) {
	props := lxProps(roots, d.devno)
	gpt := false
	switch props["ID_PART_TABLE_TYPE"] {
	case "dos":
		info.table = TableMBR
	case "gpt":
		info.table, gpt = TableGPT, true
	default:
		// A file system written straight to the card, or nothing; or a
		// system without udev, which tells nothing.
		return info, len(props) > 0, partition.ErrNoPartitionTable
	}

	type slice struct {
		part                  lxPart
		partitionID, volumeID string
	}
	var readable []slice
	var found []partition.FS
	others := 0
	for _, p := range d.parts {
		pp := lxProps(roots, p.devno)
		typ := strings.ToLower(pp["ID_PART_ENTRY_TYPE"])
		if gpt && (typ == lxTypeEFI || typ == lxTypeReserved) {
			continue
		}
		fs := lxFS(pp)
		switch {
		case !fs.Readable():
			if fs != partition.FSUnknown {
				found = append(found, fs)
			}
			others++
		case gpt && typ != lxTypeBasicData:
			others++
		default:
			volumeID := pp["ID_FS_UUID"]
			if volumeID == "" {
				volumeID = pp["ID_FS_LABEL"] + "/" + strconv.FormatUint(p.size, 10)
			}
			readable = append(readable, slice{part: p, partitionID: strings.ToUpper(pp["ID_PART_ENTRY_UUID"]), volumeID: volumeID})
		}
	}

	var data slice
	switch {
	case len(readable) == 0:
		return info, true, &partition.NoDataPartitionError{Found: found}
	case gpt && (len(readable) > 1 || others > 0):
		return info, true, partition.ErrLayout
	case gpt:
		data = readable[0]
		info.partitionID = data.partitionID
	default:
		// The camera's boot loader reads the first entry of an MBR alone.
		for _, r := range readable {
			if r.part.number == 1 {
				data = r
			}
		}
		if data.part.name == "" {
			return info, true, errNotFirst
		}
	}
	info.volume, info.volumeID = data.part.name, data.volumeID
	return info, true, nil
}

// lxSerial reads the serial number of a FAT32 or exFAT file system from
// its boot sector, written as udev writes it: 1A2B-3C4D. It is what tells
// the file system from any other, and stays what it is when the card's
// partition table changes.
func lxSerial(boot []byte, fs partition.FS) string {
	at := 67 // FAT32: after the drive number and the boot signature
	if fs == partition.FSExFAT {
		at = 100
	}
	if len(boot) < at+4 {
		return ""
	}
	serial := binary.LittleEndian.Uint32(boot[at : at+4])
	return fmt.Sprintf("%04X-%04X", serial>>16, serial&0xFFFF)
}
