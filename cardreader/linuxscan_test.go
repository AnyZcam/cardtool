package cardreader

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"cardtool/partition"
)

// lxTree makes the files of a Linux system in a directory of the test's:
// the paths, from the directory, and what each holds. A path that ends
// with "->" is a link to what it holds.
func lxTree(t *testing.T, files map[string]string) lxRoots {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no files named as Linux names these")
	}
	root := t.TempDir()
	for path, content := range files {
		link := strings.HasSuffix(path, "->")
		full := filepath.Join(root, filepath.FromSlash(strings.TrimSuffix(path, "->")))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		var err error
		if link {
			err = os.Symlink(filepath.Join(root, filepath.FromSlash(content)), full)
		} else {
			err = os.WriteFile(full, []byte(content+"\n"), 0o644)
		}
		if err != nil {
			if link {
				t.Skip("this system makes no links: ", err)
			}
			t.Fatal(err)
		}
	}
	return lxRoots{
		sys: filepath.Join(root, "sys"), udev: filepath.Join(root, "run", "udev", "data"),
		proc: filepath.Join(root, "proc"), dev: filepath.Join(root, "dev"),
	}
}

// lxDiskFiles are the files of one disk: where it hangs, what it says of
// itself, and its partitions as "number:start:size", in sectors.
func lxDiskFiles(files map[string]string, bus, name, devno string, sectors int, attrs map[string]string, parts ...string) {
	dir := "sys/devices/" + bus + "/block/" + name
	files["sys/block/"+name+"->"] = dir
	files[dir+"/size"] = itoa(sectors)
	files[dir+"/dev"] = devno
	files[dir+"/queue/logical_block_size"] = "512"
	files[dir+"/removable"] = "0"
	files[dir+"/ro"] = "0"
	for k, v := range attrs {
		files[dir+"/"+k] = v
	}
	major, _, _ := strings.Cut(devno, ":")
	for _, p := range parts {
		f := strings.Split(p, ":")
		sub := name + f[0]
		if strings.HasPrefix(name, "mmcblk") || strings.HasPrefix(name, "nvme") {
			sub = name + "p" + f[0]
		}
		files[dir+"/"+sub+"/partition"] = f[0]
		files[dir+"/"+sub+"/start"] = f[1]
		files[dir+"/"+sub+"/size"] = f[2]
		files[dir+"/"+sub+"/dev"] = major + ":" + f[0]
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	s := ""
	for ; n > 0; n /= 10 {
		s = string(rune('0'+n%10)) + s
	}
	return s
}

func TestLinuxCards(t *testing.T) {
	files := map[string]string{
		"proc/self/mountinfo": "25 1 259:2 / / rw,relatime shared:1 - ext4 /dev/nvme0n1p2 rw\n" +
			"30 25 259:1 / /boot/efi rw,relatime shared:2 - vfat /dev/nvme0n1p1 rw\n" +
			"91 25 8:17 / /media/me/NIKON\\040Z\\0409 rw,nosuid,nodev shared:3 - exfat /dev/sdb1 rw",
	}
	// This computer's own storage, and a loop device.
	lxDiskFiles(files, "pci0000:00/0000:01:00.0/nvme/nvme0", "nvme0n1", "259:0", 1_000_000, nil, "1:2048:1000", "2:4096:900000")
	lxDiskFiles(files, "virtual", "loop0", "7:0", 5000, nil)
	// A card in a USB reader, with a GPT; an empty slot of the same reader.
	lxDiskFiles(files, "pci0000:00/0000:00:14.0/usb2/2-1/2-1:1.0/host2/target2:0:0/2:0:0:0", "sdb", "8:16", 500_000,
		map[string]string{"removable": "1", "device/vendor": "Generic", "device/model": "USB3.0 CRW -SD"}, "1:2048:400000")
	lxDiskFiles(files, "pci0000:00/0000:00:14.0/usb2/2-1/2-1:1.0/host2/target2:0:0/2:0:0:1", "sdc", "8:32", 0,
		map[string]string{"removable": "1", "device/vendor": "Generic", "device/model": "USB3.0 CRW -CF"})
	// A drive in a USB enclosure, and a CFexpress reader that calls its
	// card a fixed disk.
	lxDiskFiles(files, "pci0000:00/0000:00:14.0/usb2/2-2/2-2:1.0/host3/target3:0:0/3:0:0:0", "sdd", "8:48", 900_000,
		map[string]string{"device/vendor": "Samsung", "device/model": "Portable SSD T7"})
	lxDiskFiles(files, "pci0000:00/0000:00:14.0/usb2/2-3/2-3:1.0/host4/target4:0:0/4:0:0:0", "sde", "8:64", 700_000,
		map[string]string{"device/vendor": "ProGrade", "device/model": "CFexpress B", "ro": "1"})
	// A drive that is not on USB, an SD card in the computer's own slot,
	// and storage soldered to it.
	lxDiskFiles(files, "pci0000:00/0000:00:17.0/ata1/host0/target0:0:0/0:0:0:0", "sda", "8:0", 800_000, map[string]string{"removable": "1"})
	lxDiskFiles(files, "pci0000:00/0000:02:00.0/mmc_host/mmc0/mmc0:aaaa", "mmcblk0", "179:0", 600_000,
		map[string]string{"device/type": "SD", "device/name": "SN64G"}, "1:8192:500000")
	lxDiskFiles(files, "platform/soc/mmc_host/mmc1/mmc1:0001", "mmcblk1", "179:8", 600_000, map[string]string{"device/type": "MMC", "device/name": "eMMC"})
	roots := lxTree(t, files)

	mounts := lxMounts(roots)
	if len(mounts) != 3 || mounts[2].point != "/media/me/NIKON Z 9" || mounts[2].devno != "8:17" || mounts[2].readOnly {
		t.Fatalf("mounts: %+v", mounts)
	}
	got := map[string]string{}
	for _, d := range lxDisks(roots) {
		if d.size != 0 {
			got[d.name] = lxNotCard(d, mounts)
		}
	}
	want := map[string]string{
		"nvme0n1": "this system runs from it",
		"loop0":   "it is not a physical disk",
		"sdb":     "",
		"sdd":     "its media is not removable, as a drive's is not",
		"sde":     "",
		"sda":     "it is not in a USB reader or an SD slot",
		"mmcblk0": "",
		"mmcblk1": "it is this computer's own storage",
	}
	for name, why := range want {
		if got[name] != why {
			t.Errorf("%s: %q, want %q", name, got[name], why)
		}
	}
	if len(got) != len(want) {
		t.Errorf("disks: %v", got)
	}

	sdb, err := lxScan(roots, "sdb")
	if err != nil {
		t.Fatal(err)
	}
	if c := lxCard(sdb); c != (disk{id: "sdb", name: "Generic USB3.0 CRW -SD", size: 256_000_000, blockSize: 512, kind: KindSD}) {
		t.Errorf("sdb: %+v", c)
	}
	if len(sdb.parts) != 1 || sdb.parts[0] != (lxPart{name: "sdb1", number: 1, start: 2048 * 512, size: 400_000 * 512, devno: "8:1"}) {
		t.Errorf("sdb's partitions: %+v", sdb.parts)
	}
	sde, _ := lxScan(roots, "sde")
	if c := lxCard(sde); c.kind != KindCFexpressB || !c.readOnly {
		t.Errorf("sde: %+v", c)
	}
	sd, _ := lxScan(roots, "mmcblk0")
	if c := lxCard(sd); c.kind != KindSD || c.name != "SN64G" || len(sd.parts) != 1 || sd.parts[0].name != "mmcblk0p1" {
		t.Errorf("mmcblk0: %+v %+v", c, sd.parts)
	}
	if _, err := lxScan(roots, "sdz"); err == nil {
		t.Error("a disk that is not there was read")
	}
}

func TestLinuxInspect(t *testing.T) {
	const usb = "pci0000:00/usb2/2-1/host2"
	disk := func(table string, parts map[string]string) (lxRoots, lxDisk) {
		files := map[string]string{"run/udev/data/b8:16": "S:disk/by-id/usb-x\nE:DEVTYPE=disk\nE:ID_PART_TABLE_TYPE=" + table}
		var list []string
		for spec, props := range parts {
			list = append(list, spec)
			number, _, _ := strings.Cut(spec, ":")
			files["run/udev/data/b8:"+number] = props
		}
		lxDiskFiles(files, usb, "sdb", "8:16", 500_000, map[string]string{"removable": "1"}, list...)
		if table == "" {
			files["run/udev/data/b8:16"] = "E:DEVTYPE=disk"
		}
		roots := lxTree(t, files)
		d, err := lxScan(roots, "sdb")
		if err != nil {
			t.Fatal(err)
		}
		return roots, d
	}
	const (
		exfat = "E:ID_FS_TYPE=exfat\nE:ID_FS_UUID=1A2B-3C4D\nE:ID_PART_ENTRY_UUID=d03690c0-a9a9-41e3-95c5-4ee82e545c0a\nE:ID_PART_ENTRY_TYPE=" + lxTypeBasicData
		fat32 = "E:ID_FS_TYPE=vfat\nE:ID_FS_VERSION=FAT32\nE:ID_FS_UUID=AAAA-BBBB\nE:ID_PART_ENTRY_TYPE=0xc"
		ntfs  = "E:ID_FS_TYPE=ntfs\nE:ID_FS_UUID=0123456789ABCDEF\nE:ID_PART_ENTRY_TYPE=" + lxTypeBasicData
		efi   = "E:ID_FS_TYPE=vfat\nE:ID_FS_VERSION=FAT32\nE:ID_PART_ENTRY_TYPE=" + lxTypeEFI
	)

	// A GPT card as Disk Utility makes it: an EFI partition, then the
	// camera's.
	roots, d := disk("gpt", map[string]string{"1:40:409600": efi, "2:411648:80000": exfat})
	info, told, err := lxInspect(roots, d)
	if err != nil || !told || info != (cardInfo{table: TableGPT, volume: "sdb2", partitionID: "D03690C0-A9A9-41E3-95C5-4EE82E545C0A", volumeID: "1A2B-3C4D"}) {
		t.Errorf("a GPT card: %+v, %v", info, err)
	}
	if _, err := partition.ParseGUID(info.partitionID); err != nil {
		t.Error(err)
	}
	// A card as a camera formats it.
	roots, d = disk("dos", map[string]string{"1:2048:400000": fat32})
	if info, _, err := lxInspect(roots, d); err != nil || info != (cardInfo{table: TableMBR, volume: "sdb1", volumeID: "AAAA-BBBB"}) {
		t.Errorf("an MBR card: %+v, %v", info, err)
	}
	// Cards for their owners to format.
	roots, d = disk("gpt", map[string]string{"1:2048:400000": ntfs})
	var none *partition.NoDataPartitionError
	if _, _, err := lxInspect(roots, d); !errors.As(err, &none) || len(none.Found) != 1 || none.Found[0] != partition.FSNTFS {
		t.Errorf("an NTFS card: %v", err)
	}
	roots, d = disk("gpt", map[string]string{"1:2048:100000": exfat, "2:200000:100000": exfat})
	if _, _, err := lxInspect(roots, d); !errors.Is(err, partition.ErrLayout) {
		t.Errorf("a GPT card with two partitions: %v", err)
	}
	roots, d = disk("dos", map[string]string{"1:2048:100000": ntfs, "2:200000:100000": fat32})
	if _, _, err := lxInspect(roots, d); !errors.Is(err, partition.ErrNoDataPartition) {
		t.Errorf("an MBR card whose FAT32 partition is the second: %v", err)
	}
	roots, d = disk("", nil)
	if _, told, err := lxInspect(roots, d); !told || !errors.Is(err, partition.ErrNoPartitionTable) {
		t.Errorf("a card without a partition table: %v, %v", told, err)
	}
	// A system without udev tells nothing, which is not a card to format.
	d.devno = "8:99"
	if _, told, _ := lxInspect(roots, d); told {
		t.Error("udev was taken to have told of a card it knows nothing of")
	}
}

func TestLinuxSerial(t *testing.T) {
	boot := make([]byte, 512)
	copy(boot[100:], []byte{0x4D, 0x3C, 0x2B, 0x1A})
	copy(boot[67:], []byte{0xBB, 0xBB, 0xAA, 0xAA})
	if s := lxSerial(boot, partition.FSExFAT); s != "1A2B-3C4D" {
		t.Errorf("exFAT: %s", s)
	}
	if s := lxSerial(boot, partition.FSFAT32); s != "AAAA-BBBB" {
		t.Errorf("FAT32: %s", s)
	}
}
