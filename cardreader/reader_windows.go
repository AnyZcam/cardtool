package cardreader

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"cardtool/partition"
)

// Windows: the cards are found by asking each physical drive what it is,
// which any user may. Writing a card's partition tables may take an
// administrator: where Windows does not let the app, it starts itself
// again as the helper below, which Windows asks the user to allow (UAC),
// and which does that one thing to that one card.
//
// None of this has run on Windows yet: it is written from Microsoft's
// documentation and from what other tools do.

// supported is whether this system has a card reader part.
const supported = true

// The control codes of the devices, from winioctl.h.
const (
	ioctlStorageQueryProperty   = 0x002D1400
	ioctlStorageGetDeviceNumber = 0x002D1080
	ioctlDiskGetDriveGeometryEx = 0x000700A0
	ioctlDiskGetDriveLayoutEx   = 0x00070050
	ioctlDiskUpdateProperties   = 0x00070140
	ioctlDiskIsWritable         = 0x00070024
	ioctlVolumeGetDiskExtents   = 0x00560000
	fsctlLockVolume             = 0x00090018
	fsctlDismountVolume         = 0x00090020
)

// The buses card readers are on (STORAGE_BUS_TYPE), and the media a card
// is (MEDIA_TYPE).
const (
	busUSB         = 7
	busSD          = 12
	busMMC         = 13
	busNVMe        = 17
	removableMedia = 11
)

// How a drive is partitioned (PARTITION_STYLE).
const (
	styleMBR = 0
	styleGPT = 1
)

// maxDrives is how many physical drives the reader asks.
const maxDrives = 64

// helperFlag starts the app as the helper that adds an MBR.
const helperFlag = "--zflashkit-card-helper"

// What the helper's exit code says. They are apart from the codes a
// program ends with by itself: 1 and 2 for errors and panics, 259 for one
// that still runs.
const (
	helperOK       = 0
	helperFailed   = 64
	helperUsage    = 65
	helperNotACard = 66
	helperChanged  = 67
	helperUnusable = 68
	helperBusy     = 69
	helperDamaged  = 70
	helperTooLarge = 71
)

type win struct {
	log func(message string)

	mu sync.Mutex
	// locked are the volumes of the cards unmount unmounted, by drive:
	// they stay locked, so that Windows does not mount them again, until
	// the card is taken out or read again, or the reader is no longer
	// watched.
	locked map[int][]windows.Handle
	// looked is what was found of the fixed drives that may be cards,
	// by drive and size, so that their volumes are not read at every
	// look; said is what was said of them, so that it is said once.
	looked map[string]fixedLook
	said   map[string]bool
}

// fixedLook is what was found of a fixed drive that may be a card.
type fixedLook struct {
	// card is a drive taken for the card, and unsure one the user is
	// asked of; a drive that is neither is not a card.
	card, unsure bool
	// pcie is the PCI Express generation of a card on NVMe (see
	// Card.PCIe).
	pcie int
	at   time.Time
}

// lookAgain is how long what was found of a fixed drive is kept: a card's
// volume is mounted a moment after it comes.
const lookAgain = 6 * time.Second

// The Go runtime has Windows show no "there is no disk in the drive" boxes
// for the empty slots of a reader already.
func newSystem(log func(message string)) system {
	return &win{log: log, locked: map[int][]windows.Handle{}, looked: map[string]fixedLook{}, said: map[string]bool{}}
}

func drivePath(n int) string { return `\\.\PhysicalDrive` + strconv.Itoa(n) }

// open opens a device. With no access asked, any user may open any drive,
// to ask it what it is.
func open(path string, access uint32) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(p, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
}

// ioctl sends a control code to a device and returns how much it answered.
func ioctl(h windows.Handle, code uint32, in, out []byte) (int, error) {
	var n uint32
	var inp, outp *byte
	if len(in) > 0 {
		inp = &in[0]
	}
	if len(out) > 0 {
		outp = &out[0]
	}
	err := windows.DeviceIoControl(h, code, inp, uint32(len(in)), outp, uint32(len(out)), &n, nil)
	return int(n), err
}

// drive is what a physical drive says of itself.
type drive struct {
	removable       bool
	bus             uint32
	media           uint32
	vendor, product string
	size            uint64
	blockSize       int
	// readOnly is whether the card's write-protect switch is on.
	readOnly bool
}

// describe asks a drive what it is and how large its media is. It fails
// for a reader with no card in it.
func describe(h windows.Handle) (drive, error) {
	var d drive
	// STORAGE_PROPERTY_QUERY{StorageDeviceProperty, PropertyStandardQuery}
	// answers with a STORAGE_DEVICE_DESCRIPTOR and its strings:
	// RemovableMedia at 10, VendorIdOffset at 12, ProductIdOffset at 16,
	// BusType at 28.
	out := make([]byte, 1024)
	n, err := ioctl(h, ioctlStorageQueryProperty, make([]byte, 12), out)
	if err != nil {
		return d, err
	}
	if n < 36 {
		return d, errors.New("a short device descriptor")
	}
	out = out[:n]
	d.removable = out[10] != 0
	d.vendor = text(out, binary.LittleEndian.Uint32(out[12:16]))
	d.product = text(out, binary.LittleEndian.Uint32(out[16:20]))
	d.bus = binary.LittleEndian.Uint32(out[28:32])

	// DISK_GEOMETRY_EX: MediaType at 8, BytesPerSector at 20, DiskSize
	// at 24.
	geometry := make([]byte, 64)
	n, err = ioctl(h, ioctlDiskGetDriveGeometryEx, nil, geometry)
	if err != nil {
		return d, err
	}
	if n < 32 {
		return d, errors.New("a short disk geometry")
	}
	d.media = binary.LittleEndian.Uint32(geometry[8:12])
	d.blockSize = int(binary.LittleEndian.Uint32(geometry[20:24]))
	d.size = binary.LittleEndian.Uint64(geometry[24:32])
	// A drive says whether it can be written by failing this or not.
	_, err = ioctl(h, ioctlDiskIsWritable, nil, nil)
	d.readOnly = errors.Is(err, windows.ERROR_WRITE_PROTECT)
	return d, nil
}

// text reads the string at an offset of a descriptor.
func text(b []byte, offset uint32) string {
	if offset == 0 || int(offset) >= len(b) {
		return ""
	}
	s := b[offset:]
	if end := bytes.IndexByte(s, 0); end >= 0 {
		s = s[:end]
	}
	return strings.TrimSpace(string(s))
}

// isCard reports whether a drive is a memory card in a reader: removable
// media on a bus card readers are on. A drive in an enclosure is not
// removable media, and is never taken for a card; nor is a CFexpress
// reader that presents its card as a fixed disk, which nothing tells from
// an external SSD.
func (d drive) isCard() bool {
	return d.removable && d.media == removableMedia && (d.bus == busUSB || d.bus == busSD || d.bus == busMMC)
}

// namedCard reports whether a fixed drive is a CFexpress card all the same:
// one on USB, or on NVMe as a reader on Thunderbolt shows it, no larger
// than a card, whose reader or card says it is a CFexpress one.
func (d drive) namedCard() bool {
	return !d.isCard() && (d.bus == busUSB || d.bus == busNVMe) && d.size > 0 && d.size <= maxCardSize && namedCFexpress(d.vendor, d.product)
}

// mayBeCard reports whether a fixed drive may be a card or a drive: one
// on USB no larger than a card, as some CFexpress readers show their card,
// and as a USB drive is shown. The user is asked which it is.
func (d drive) mayBeCard() bool {
	return !d.isCard() && d.bus == busUSB && d.size > 0 && d.size <= maxCardSize
}

// deviceNumber tells which physical drive a volume is on.
func deviceNumber(volume string) (driveNumber uint32, err error) {
	h, err := open(volume, 0)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(h)
	// STORAGE_DEVICE_NUMBER{DeviceType, DeviceNumber, PartitionNumber}
	var out [12]byte
	n, err := ioctl(h, ioctlStorageGetDeviceNumber, nil, out[:])
	if err != nil {
		return 0, err
	}
	if n < 12 {
		return 0, errors.New("a short device number")
	}
	return binary.LittleEndian.Uint32(out[4:8]), nil
}

// extent tells which physical drive a volume is on, and where on it. A
// volume in several pieces is no card's.
func extent(volume string) (driveNumber uint32, offset uint64, err error) {
	h, err := open(volume, 0)
	if err != nil {
		return 0, 0, err
	}
	defer windows.CloseHandle(h)
	// VOLUME_DISK_EXTENTS: how many extents at 0, then each a DISK_EXTENT:
	// the first one's DiskNumber at 8 and its StartingOffset at 16.
	var out [32]byte
	n, err := ioctl(h, ioctlVolumeGetDiskExtents, nil, out[:])
	if err != nil {
		return 0, 0, err
	}
	if n < 32 || binary.LittleEndian.Uint32(out[0:4]) != 1 {
		return 0, 0, errors.New("not a volume in one piece")
	}
	return binary.LittleEndian.Uint32(out[8:12]), binary.LittleEndian.Uint64(out[16:24]), nil
}

// systemDrive is the number of the drive Windows runs from, or -1.
func systemDrive() int {
	dir, err := windows.GetSystemWindowsDirectory()
	if err != nil || len(dir) < 2 || dir[1] != ':' {
		return -1
	}
	n, err := deviceNumber(`\\.\` + dir[:2])
	if err != nil {
		return -1
	}
	return int(n)
}

// candidates lists the memory cards in this computer's readers.
func (w *win) candidates(ctx context.Context) ([]disk, error) {
	override := os.Getenv(DeviceEnv)
	if override != "" {
		if n, err := strconv.Atoi(override); err != nil || n < 0 || n >= maxDrives {
			return nil, fmt.Errorf("%s=%q is not the number of a drive", DeviceEnv, override)
		}
	}
	system := systemDrive()
	var cards []disk
	present := map[int]bool{}
	listed := map[string]bool{}
	for n := 0; n < maxDrives; n++ {
		if override != "" && strconv.Itoa(n) != override {
			continue
		}
		h, err := open(drivePath(n), 0)
		if err != nil {
			continue // no such drive
		}
		d, err := describe(h)
		windows.CloseHandle(h)
		if err != nil {
			continue // an empty slot of a reader
		}
		if override == "" && n == system {
			continue
		}
		if d.size == 0 || d.blockSize < partition.MBRSize || d.blockSize%partition.MBRSize != 0 {
			continue
		}
		name := strings.TrimSpace(d.vendor + " " + d.product)
		if name == "" {
			name = "drive " + strconv.Itoa(n)
		}
		c := disk{id: strconv.Itoa(n), name: name, size: d.size, blockSize: d.blockSize, kind: kindOf(d.vendor, d.product), readOnly: d.readOnly}
		if override == "" && !d.isCard() {
			listed[c.key()] = true
			look := w.lookFixed(n, d, c)
			if !look.card && !look.unsure {
				continue
			}
			c.unsure = look.unsure
			c.pcie = look.pcie
			if c.kind == KindUnknown {
				c.kind = KindCFexpressB // the cards readers show as fixed drives
			}
		}
		present[n] = true
		if d.bus == busSD || d.bus == busMMC {
			c.kind = KindSD
		}
		cards = append(cards, c)
	}
	// What was found of the fixed drives that left is forgotten: it is
	// found, and said, again when they come back.
	w.mu.Lock()
	for key := range w.looked {
		if !listed[key] {
			delete(w.looked, key)
			delete(w.said, key)
		}
	}
	w.mu.Unlock()
	// The cards that were taken out no longer need their volumes locked.
	w.mu.Lock()
	for n := range w.locked {
		if !present[n] {
			w.releaseLocked(n)
		}
	}
	w.mu.Unlock()
	return cards, nil
}

// lookFixed tells whether a fixed drive is a CFexpress card in a reader
// that shows it so, or may be one: the card when its reader or the card
// says so, or when it holds a Nikon camera's folders; one the user is
// asked of when it is on USB and has no NTFS volume, which no camera
// makes.
func (w *win) lookFixed(n int, d drive, c disk) fixedLook {
	key := c.key()
	w.mu.Lock()
	look, ok := w.looked[key]
	w.mu.Unlock()
	if ok && time.Since(look.at) < lookAgain {
		return look
	}
	look = fixedLook{at: time.Now()}
	var message string
	switch {
	case d.namedCard():
		look.card = true
		message = c.String() + " is taken for a memory card: its reader shows it as a fixed drive, and says it is a CFexpress reader or card"
	case d.mayBeCard():
		var roots []string
		ntfs := false
		for _, v := range volumes(n) {
			roots = append(roots, v.name)
			if fs, _, err := fileSystem(v); err == nil && (fs == partition.FSNTFS || fs == "ReFS") {
				ntfs = true
			}
		}
		switch {
		case ntfs:
			message = c.String() + " is not taken for a memory card: it is a fixed drive with an NTFS volume"
		case cameraFolders(roots...):
			look.card = true
			message = c.String() + " is taken for a memory card: its reader shows it as a fixed drive, and it holds a Nikon camera's folders"
		default:
			look.unsure = true
			message = c.String() + " may be a memory card or a drive: its reader shows it as a fixed drive; it is used only if the user chooses it"
		}
	}
	if (look.card || look.unsure) && d.bus == busNVMe {
		if look.pcie = pcieGen(n); look.pcie >= cfexpress4Gen && message != "" {
			message += fmt.Sprintf("; it says it runs at PCI Express %d.0: it is a CFexpress 4.0 card, which the camera may not start from", look.pcie)
		}
	}
	w.mu.Lock()
	w.looked[key] = look
	said := w.said[key]
	w.said[key] = true
	w.mu.Unlock()
	if message != "" && !said {
		w.log("card reader: " + message)
	}
	return look
}

// What the device tree is asked with: which device a drive is, the devices
// above it, and what Windows read of a PCI device's registers.
var (
	cfgmgr32                     = windows.NewLazySystemDLL("cfgmgr32.dll")
	cmGetDeviceInterfaceProperty = cfgmgr32.NewProc("CM_Get_Device_Interface_PropertyW")
	cmLocateDevNode              = cfgmgr32.NewProc("CM_Locate_DevNodeW")
	cmGetParent                  = cfgmgr32.NewProc("CM_Get_Parent")
	cmGetDevNodeProperty         = cfgmgr32.NewProc("CM_Get_DevNode_PropertyW")
	guidDiskInterface            = windows.GUID{Data1: 0x53f56307, Data2: 0xb6bf, Data3: 0x11d0, Data4: [8]byte{0x94, 0xf2, 0x00, 0xa0, 0xc9, 0x1e, 0xfb, 0x8b}}
	devpkeyInstanceID            = windows.DEVPROPKEY{FmtID: windows.DEVPROPGUID{Data1: 0x78c34fc8, Data2: 0x104a, Data3: 0x4aca, Data4: [8]byte{0x9e, 0xa4, 0x52, 0x4d, 0x52, 0x99, 0x6e, 0x57}}, PID: 256}
	devpkeyPCIBaseClass          = pciKey(3)
	devpkeyPCISubClass           = pciKey(4)
	devpkeyPCIMaxLinkSpeed       = pciKey(11)
)

// pciKey is one of the properties of PCI devices (pciprop.h).
func pciKey(pid windows.DEVPROPID) windows.DEVPROPKEY {
	return windows.DEVPROPKEY{FmtID: windows.DEVPROPGUID{Data1: 0x3ab22e31, Data2: 0x8264, Data3: 0x4b4e, Data4: [8]byte{0x9a, 0xf5, 0xa8, 0xd2, 0xd8, 0xe3, 0x3e, 0x62}}, PID: pid}
}

// The PCI class of NVMe controllers: mass storage, non-volatile memory.
const (
	pciMassStorage = 0x01
	pciNVM         = 0x08
)

// pcieGen returns the fastest PCI Express generation a drive on NVMe can
// run at, as its controller says, or 0 when that is not known: a card in a
// reader on Thunderbolt or USB4 is on PCI Express itself. Any user may ask.
func pcieGen(n int) int {
	paths, err := windows.CM_Get_Device_Interface_List("", &guidDiskInterface, windows.CM_GET_DEVICE_INTERFACE_LIST_PRESENT)
	if err != nil {
		return 0
	}
	for _, path := range paths {
		if number, err := deviceNumber(path); err != nil || int(number) != n {
			continue
		}
		p, err := windows.UTF16PtrFromString(path)
		if err != nil {
			return 0
		}
		id, ok := property(func(typ *uint32, buf *byte, size *uint32) uintptr {
			r, _, _ := cmGetDeviceInterfaceProperty.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&devpkeyInstanceID)), uintptr(unsafe.Pointer(typ)), uintptr(unsafe.Pointer(buf)), uintptr(unsafe.Pointer(size)), 0)
			return r
		})
		if !ok || len(id) < 2 {
			return 0
		}
		var node windows.DEVINST
		if r, _, _ := cmLocateDevNode.Call(uintptr(unsafe.Pointer(&node)), uintptr(unsafe.Pointer(&id[0])), 0); r != 0 {
			return 0
		}
		// The nearest PCI device above the drive is its controller: the
		// card itself when it is an NVMe one, and the USB controller of a
		// USB reader, which tells nothing of the card, when it is not.
		for range 16 {
			var parent windows.DEVINST
			if r, _, _ := cmGetParent.Call(uintptr(unsafe.Pointer(&parent)), uintptr(node), 0); r != 0 {
				return 0
			}
			node = parent
			base, ok := nodeNumber(node, &devpkeyPCIBaseClass)
			if !ok {
				continue
			}
			if sub, _ := nodeNumber(node, &devpkeyPCISubClass); base != pciMassStorage || sub != pciNVM {
				return 0
			}
			// The Max Link Speed of its link capabilities: 1 is 2.5
			// GT/s, 4 is 16.
			speed, _ := nodeNumber(node, &devpkeyPCIMaxLinkSpeed)
			return int(speed & 0xF)
		}
		return 0
	}
	return 0
}

// property reads a device property with get, which a cfgmgr32 call does
// into the buffer it is given.
func property(get func(typ *uint32, buf *byte, size *uint32) uintptr) ([]uint16, bool) {
	buf := make([]uint16, 256)
	var typ uint32
	size := uint32(len(buf) * 2)
	if r := get(&typ, (*byte)(unsafe.Pointer(&buf[0])), &size); r != 0 {
		return nil, false
	}
	return buf[:size/2], true
}

// nodeNumber reads a device's property that is a number, of one to four
// bytes.
func nodeNumber(node windows.DEVINST, key *windows.DEVPROPKEY) (uint32, bool) {
	var b [8]byte
	var typ uint32
	size := uint32(len(b))
	if r, _, _ := cmGetDevNodeProperty.Call(uintptr(node), uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&typ)), uintptr(unsafe.Pointer(&b[0])), uintptr(unsafe.Pointer(&size)), 0); r != 0 {
		return 0, false
	}
	switch size {
	case 1:
		return uint32(b[0]), true
	case 2:
		return uint32(binary.LittleEndian.Uint16(b[:2])), true
	case 4:
		return binary.LittleEndian.Uint32(b[:4]), true
	}
	return 0, false
}

// releaseLocked lets Windows mount a card's volumes again, with the lock
// held.
func (w *win) releaseLocked(n int) {
	for _, h := range w.locked[n] {
		windows.CloseHandle(h)
	}
	delete(w.locked, n)
}

// release is releaseLocked for a caller without the lock.
func (w *win) release(n int) {
	w.mu.Lock()
	w.releaseLocked(n)
	w.mu.Unlock()
}

// idle lets Windows mount again every card the reader unmounted: a slot
// whose volume stayed locked would take no other card.
func (w *win) idle() {
	w.mu.Lock()
	for n := range w.locked {
		w.releaseLocked(n)
	}
	w.mu.Unlock()
}

// slice is a partition as Windows lists it.
type slice struct {
	// index is its place in the drive's table, from 0: in an MBR, the
	// entry it is.
	index  int
	offset uint64
	length uint64
	// mbrType is the type of a partition of an MBR; typ and id are a
	// GPT partition's type and its own GUID.
	mbrType byte
	typ, id partition.GUID
}

// layout reads how a drive is partitioned (DRIVE_LAYOUT_INFORMATION_EX).
func layout(h windows.Handle) (style uint32, slices []slice, err error) {
	const header, entry = 48, 144
	out := make([]byte, header+entry*16)
	for {
		n, err := ioctl(h, ioctlDiskGetDriveLayoutEx, nil, out)
		if err == windows.ERROR_INSUFFICIENT_BUFFER && len(out) < header+entry*1024 {
			out = make([]byte, 2*len(out))
			continue
		}
		if err != nil {
			return 0, nil, err
		}
		if n < header {
			return 0, nil, errors.New("a short drive layout")
		}
		out = out[:n]
		break
	}
	style = binary.LittleEndian.Uint32(out[0:4])
	count := int(binary.LittleEndian.Uint32(out[4:8]))
	for i := 0; i < count && header+entry*(i+1) <= len(out); i++ {
		// PARTITION_INFORMATION_EX: StartingOffset at 8, PartitionLength
		// at 16, then the MBR's type byte or the GPT's type and
		// partition GUIDs at 32. The entries of an MBR come in the
		// order of its table, the unused ones too.
		e := out[header+entry*i : header+entry*(i+1)]
		s := slice{
			index:  i,
			offset: binary.LittleEndian.Uint64(e[8:16]),
			length: binary.LittleEndian.Uint64(e[16:24]),
		}
		if s.length == 0 {
			continue // an unused entry of an MBR
		}
		switch binary.LittleEndian.Uint32(e[0:4]) {
		case styleMBR:
			if s.mbrType = e[32]; s.mbrType == partition.TypeEmpty {
				continue
			}
		case styleGPT:
			copy(s.typ[:], e[32:48])
			copy(s.id[:], e[48:64])
		}
		slices = append(slices, s)
	}
	return style, slices, nil
}

// volume is a volume on a physical drive.
type volume struct {
	// name is the volume's own name, which ends with a backslash:
	// \\?\Volume{…}\. It is the volume's root directory, with or
	// without a drive letter.
	name string
	// offset is where on the drive the volume starts: that of its
	// partition.
	offset uint64
}

// device is the volume as a device, to open it.
func (v volume) device() string { return strings.TrimSuffix(v.name, `\`) }

// volumes lists the volumes on a physical drive, lettered or not.
func volumes(n int) []volume {
	var buf [windows.MAX_PATH + 1]uint16
	find, err := windows.FindFirstVolume(&buf[0], uint32(len(buf)))
	if err != nil {
		return nil
	}
	defer windows.FindVolumeClose(find)
	var list []volume
	for {
		v := volume{name: windows.UTF16ToString(buf[:])}
		if strings.HasPrefix(v.name, `\\?\`) && strings.HasSuffix(v.name, `\`) {
			if number, offset, err := extent(v.device()); err == nil && int(number) == n {
				v.offset = offset
				list = append(list, v)
			}
		}
		if err := windows.FindNextVolume(find, &buf[0], uint32(len(buf))); err != nil {
			return list
		}
	}
}

// fileSystem names the file system of a volume as Windows does, "exFAT",
// "FAT32", "FAT", "NTFS", or "" for one it does not know, and gives the
// serial number the file system has. It fails for a volume Windows could
// not ask just then, which says nothing of its file system.
func fileSystem(v volume) (partition.FS, uint32, error) {
	root, err := windows.UTF16PtrFromString(v.name)
	if err != nil {
		return partition.FSUnknown, 0, err
	}
	var name [windows.MAX_PATH + 1]uint16
	var serial uint32
	err = windows.GetVolumeInformation(root, nil, 0, &serial, nil, nil, &name[0], uint32(len(name)))
	switch {
	case errors.Is(err, windows.ERROR_UNRECOGNIZED_VOLUME):
		return partition.FSUnknown, 0, nil
	case err != nil:
		return partition.FSUnknown, 0, err
	}
	return partition.FS(windows.UTF16ToString(name[:])), serial, nil
}

// getDiskFreeSpace is GetDiskFreeSpaceW, which golang.org/x/sys does not
// have: it tells a volume's cluster and how many clusters it has.
var getDiskFreeSpace = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetDiskFreeSpaceW")

// clusterLayout returns the size of a volume's cluster in bytes, and how
// many clusters it has, or 0 where Windows does not tell.
func clusterLayout(root string) (cluster, clusters uint64) {
	p, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return 0, 0
	}
	var perCluster, sector, free, total uint32
	ok, _, _ := getDiskFreeSpace.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&perCluster)), uintptr(unsafe.Pointer(&sector)), uintptr(unsafe.Pointer(&free)), uintptr(unsafe.Pointer(&total)))
	if ok == 0 {
		return 0, 0
	}
	return uint64(perCluster) * uint64(sector), uint64(total)
}

func driveNumber(d disk) (int, error) {
	n, err := strconv.Atoi(d.id)
	if err != nil || n < 0 || n >= maxDrives {
		return 0, fmt.Errorf("%q is not the number of a drive", d.id)
	}
	return n, nil
}

// mayHoldData reports whether a partition may be the one the camera
// reads, as far as its table says: not the protective entry of an MBR, nor
// an extended partition, which holds other partitions and no file system.
func mayHoldData(style uint32, s slice) bool {
	if style == styleGPT {
		return s.typ == partition.BasicData
	}
	switch s.mbrType {
	case partition.TypeProtective, 0x05, 0x0F, 0x85:
		return false
	}
	return true
}

// inspect tells the card's partition table and the partition the camera
// reads, from what Windows says, without touching the card.
func (w *win) inspect(ctx context.Context, d disk) (cardInfo, error) {
	var info cardInfo
	n, err := driveNumber(d)
	if err != nil {
		return info, err
	}
	// A card that is read again is mounted again.
	w.release(n)
	h, err := open(drivePath(n), 0)
	if err != nil {
		return info, err
	}
	defer windows.CloseHandle(h)
	if now, err := describe(h); err != nil || now.size != d.size {
		return info, partition.ErrChanged
	}

	// A card that was just inserted, or whose table just changed, takes
	// a moment to get its volumes: the ones the camera may read are
	// waited for.
	var style uint32
	var slices []slice
	var vols []volume
	for attempt := 0; ; attempt++ {
		if style, slices, err = layout(h); err != nil {
			return info, err
		}
		vols = volumes(n)
		pending := false
		for _, s := range slices {
			if !mayHoldData(style, s) {
				continue
			}
			mounted := false
			for _, v := range vols {
				mounted = mounted || v.offset == s.offset
			}
			pending = pending || !mounted
		}
		if !pending || attempt == 10 {
			break
		}
		select {
		case <-ctx.Done():
			return info, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	switch style {
	case styleMBR:
		info.table = TableMBR
	case styleGPT:
		info.table = TableGPT
	default:
		return info, partition.ErrNoPartitionTable
	}

	// The partitions with a file system the camera reads, and what the
	// others have. On a GPT card the partitions Disk Utility and Windows
	// add are not counted.
	type part struct {
		slice
		volume string
		serial uint32
		fs     partition.FS
	}
	var readable []part
	var found []partition.FS
	others := 0
	// untold is the first partition that may be the camera's and whose
	// file system Windows did not tell: one without a volume yet, or with
	// one that could not be asked just then.
	untold, untoldErr := -1, error(nil)
	for _, s := range slices {
		if s.offset == 0 {
			// A file system written straight to the card: Windows
			// shows it as one partition that starts with the card.
			return info, partition.ErrNoPartitionTable
		}
		if style == styleGPT && (s.typ == partition.EFISystem || s.typ == partition.MicrosoftReserved) {
			continue
		}
		if style == styleMBR && s.mbrType == partition.TypeProtective {
			// Windows takes a card for a GPT card only when the
			// protective entry is the one entry of its MBR: this is
			// an MBR that names partitions beside a GPT.
			return info, partition.ErrHybrid
		}
		p := part{slice: s}
		fs := partition.FSUnknown
		asked := errors.New("Windows has no volume for it")
		for _, v := range vols {
			if v.offset == s.offset {
				p.volume = v.name
				fs, p.serial, asked = fileSystem(v)
				p.fs = fs
			}
		}
		if asked != nil && mayHoldData(style, s) && untold < 0 {
			untold, untoldErr = s.index, asked
		}
		switch {
		case !fs.Readable():
			if fs != partition.FSUnknown {
				found = append(found, fs)
			}
			others++
		case !mayHoldData(style, s):
			others++
		default:
			readable = append(readable, p)
		}
	}

	// A file system Windows did not tell is not one the card lacks: where
	// it would decide, the card could not be read, and is tried again.
	unknown := func() error {
		return fmt.Errorf("the file system of the card's partition %d could not be told: %w", untold+1, untoldErr)
	}
	// It decides for the first entry of an MBR, which is all the camera
	// reads there, and for a GPT's one partition; beside others, a GPT
	// card is one to format whatever the partition holds.
	decides := untold == 0
	if style == styleGPT {
		decides = untold >= 0 && len(readable) == 0 && others == 1
	}
	var data part
	switch {
	case decides:
		return info, unknown()
	case len(readable) == 0:
		return info, &partition.NoDataPartitionError{Found: found}
	case style == styleGPT && (len(readable) > 1 || others > 0):
		return info, partition.ErrLayout
	case style == styleGPT:
		data = readable[0]
		info.partitionID = data.id.String()
	default:
		// The camera's boot loader reads the first entry of an MBR
		// alone.
		if data = readable[0]; data.index != 0 {
			return info, errNotFirst
		}
	}
	// The file system's serial number stays what it is when the card's
	// table changes, as its size does; the volume's name may not.
	info.volume = data.volume
	info.volumeID = fmt.Sprintf("%08X/%d", data.serial, data.length)
	info.fs = data.fs
	info.cluster, info.clusters = clusterLayout(data.volume)

	// What the card's own sectors say counts for more, where Windows lets
	// the app read them without an administrator. What is left of a GPT
	// behind an MBR, which a camera may call damaged, shows only there.
	if raw, err := open(drivePath(n), windows.GENERIC_READ); err == nil {
		seen, rerr := partition.Inspect(handleDevice{h: raw, blockSize: d.blockSize, blocks: d.size / uint64(d.blockSize)})
		windows.CloseHandle(raw)
		if rerr != nil {
			return info, rerr
		}
		if seen.Ready != (info.table == TableMBR) {
			return info, fmt.Errorf("Windows and the card's first sector do not agree on its partition table (%s)", seen.Scheme)
		}
		if seen.Leftover {
			w.log("card reader: " + leftoverGPT)
		}
	}
	return info, nil
}

// handleDevice is a physical drive as package partition reads it. A drive
// is read and written whole sectors at a time, from memory aligned as its
// sectors are.
type handleDevice struct {
	h         windows.Handle
	blockSize int
	blocks    uint64
}

func (d handleDevice) BlockSize() int { return d.blockSize }
func (d handleDevice) Blocks() uint64 { return d.blocks }

// Sync has the drive write what it holds back. Writes to a drive go
// straight to it, and are read back: a drive that knows no such request is
// none the worse.
func (d handleDevice) Sync() error {
	err := windows.FlushFileBuffers(d.h)
	if errors.Is(err, windows.ERROR_INVALID_FUNCTION) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) {
		return nil
	}
	return err
}

// aligned returns n bytes that start at a multiple of align.
func aligned(n, align int) []byte {
	b := make([]byte, n+align)
	skip := 0
	if rest := int(uintptr(unsafe.Pointer(&b[0])) % uintptr(align)); rest != 0 {
		skip = align - rest
	}
	return b[skip : skip+n : skip+n]
}

func (d handleDevice) ReadAt(p []byte, off int64) (int, error) {
	buf := aligned(len(p), d.blockSize)
	var done uint32
	at := windows.Overlapped{Offset: uint32(off), OffsetHigh: uint32(off >> 32)}
	if err := windows.ReadFile(d.h, buf, &done, &at); err != nil {
		return 0, err
	}
	if int(done) != len(p) {
		return 0, io.ErrUnexpectedEOF
	}
	return copy(p, buf), nil
}

func (d handleDevice) WriteAt(p []byte, off int64) (int, error) {
	buf := aligned(len(p), d.blockSize)
	copy(buf, p)
	var done uint32
	at := windows.Overlapped{Offset: uint32(off), OffsetHigh: uint32(off >> 32)}
	if err := windows.WriteFile(d.h, buf, &done, &at); err != nil {
		return int(done), err
	}
	if int(done) != len(p) {
		return int(done), io.ErrShortWrite
	}
	return len(p), nil
}

// errBusy is a card another program has files open on.
var errBusy = errors.New("the card is in use by another program")

// lock locks and dismounts a volume, so that nothing reads or writes it
// and what was written to it has reached the card. It returns the handle
// that keeps it so: closing it lets Windows mount the volume again.
func lock(ctx context.Context, v volume) (windows.Handle, error) {
	h, err := open(v.device(), windows.GENERIC_READ|windows.GENERIC_WRITE)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		// Reading is enough to lock and dismount a volume.
		h, err = open(v.device(), windows.GENERIC_READ)
	}
	if err != nil {
		return windows.InvalidHandle, fmt.Errorf("opening %s: %w", v.name, err)
	}
	windows.FlushFileBuffers(h)
	// A volume with files open is not locked, which Windows says by
	// denying access: whoever has them, an indexer or a virus scanner
	// looking at a card that was just written, is given a while to close
	// them. Any other answer is final.
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err = ioctl(h, fsctlLockVolume, nil, nil); err == nil {
			break
		}
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			windows.CloseHandle(h)
			return windows.InvalidHandle, fmt.Errorf("locking %s: %v", v.name, err)
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			windows.CloseHandle(h)
			return windows.InvalidHandle, fmt.Errorf("%s: %w", v.name, errBusy)
		}
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
	if _, err := ioctl(h, fsctlDismountVolume, nil, nil); err != nil {
		windows.CloseHandle(h)
		return windows.InvalidHandle, fmt.Errorf("dismounting %s: %v", v.name, err)
	}
	return h, nil
}

// errNotACard is a drive that is not a memory card in a reader.
var errNotACard = errors.New("the drive is not a memory card")

// addMBRDirect turns the card that is drive n into one with an MBR, if it
// still is the card that was checked: of that size, with that partition.
// Windows may ask for an administrator's rights for it. override is
// whether the drive may be something else than a card, as DeviceEnv lets
// it be.
func addMBRDirect(ctx context.Context, n int, size uint64, partitionID string, override bool, keep func([]partition.Region) error) error {
	// Without the partition that was seen there is nothing to tell the
	// card by once it is open.
	expect, err := partition.ParseGUID(partitionID)
	if err != nil || expect.IsZero() {
		return partition.ErrChanged
	}
	h, err := open(drivePath(n), windows.GENERIC_READ|windows.GENERIC_WRITE)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	d, err := describe(h)
	if err != nil {
		return err
	}
	// Asked again here, of the drive that is open to be written: only a
	// card, and never the drive Windows runs from.
	// A fixed drive is written only as one the user may have chosen as
	// the card: the app asks them before it does.
	if n == systemDrive() || (!override && !d.isCard() && !d.namedCard() && !d.mayBeCard()) {
		return errNotACard
	}
	if d.size != size {
		return partition.ErrChanged
	}
	if d.blockSize != partition.MBRSize {
		return errSectorSize
	}
	if d.readOnly {
		return errWriteProtected
	}

	// The card's volumes are dismounted while its tables change.
	for _, v := range volumes(n) {
		locked, err := lock(ctx, v)
		if err != nil {
			return err
		}
		defer windows.CloseHandle(locked)
	}
	dev := handleDevice{h: h, blockSize: d.blockSize, blocks: d.size / uint64(d.blockSize)}
	res, err := partition.AddMBR(dev, partition.Options{Expect: expect, Backup: keep})
	if err != nil {
		return err
	}
	if !res.Info.Ready {
		return errors.New("the card has no MBR after all")
	}
	// Windows reads the partition table again, and makes the card's
	// volumes anew.
	ioctl(h, ioctlDiskUpdateProperties, nil, nil)
	return nil
}

// addMBR turns a card with a GPT into one with an MBR: itself where
// Windows lets the app write the card, else through the helper, which
// Windows asks the user to allow.
func (w *win) addMBR(ctx context.Context, d disk, info cardInfo, keep func([]partition.Region) error) error {
	n, err := driveNumber(d)
	if err != nil {
		return err
	}
	if d.blockSize != partition.MBRSize {
		return errSectorSize
	}
	w.release(n)
	override := os.Getenv(DeviceEnv) == d.id
	err = addMBRDirect(ctx, n, d.size, info.partitionID, override, keep)
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// The helper keeps no copy of the sectors it replaces: it runs as an
	// administrator, and writes nothing to this computer.
	w.log("card reader: Windows wants an administrator to change the card; no copy of its partition tables is kept this way")
	code, err := runElevated(exe, []string{helperFlag, "add-mbr", d.id, strconv.FormatUint(d.size, 10), info.partitionID})
	if errors.Is(err, windows.ERROR_CANCELLED) {
		return ErrCanceled
	}
	if err != nil {
		return err
	}
	// The reader reads the card again itself: the helper's word is not
	// taken for the card having its MBR.
	switch code {
	case helperOK:
		return nil
	case helperNotACard:
		return errNotACard
	case helperChanged:
		return partition.ErrChanged
	case helperUnusable:
		return &FormatError{Err: errors.New("the card's own sectors show partitions an MBR cannot be made for")}
	case helperBusy:
		return errBusy
	case helperDamaged:
		return partition.ErrNotRestored
	case helperTooLarge:
		return partition.ErrTooLarge
	}
	return fmt.Errorf("adding the MBR failed (code %d)", code)
}

// RunHelper does what the app was started for when it was started as the
// card reader's helper, and reports true with the exit code; it reports
// false for the app started as itself.
//
// The helper runs as an administrator, on the word of whoever started it:
// it takes the number of a drive, its size and its partition, and turns
// that drive's GPT into an MBR if it is a memory card of that size with
// that partition, and not the drive Windows runs from. It writes nothing
// else, to the card or to this computer, and answers with its exit code
// alone.
func RunHelper(args []string) (code int, ran bool) {
	if len(args) == 0 || args[0] != helperFlag {
		return 0, false
	}
	if len(args) != 5 || args[1] != "add-mbr" {
		return helperUsage, true
	}
	n, err := strconv.Atoi(args[2])
	if err != nil || n < 0 || n >= maxDrives {
		return helperUsage, true
	}
	size, err := strconv.ParseUint(args[3], 10, 64)
	if err != nil {
		return helperUsage, true
	}
	// The sectors it replaces are not kept: a file an administrator's
	// program writes where a user says is no thing to offer. A drive is a
	// card or it is refused: what DeviceEnv lets the app do, it does not
	// let the helper do.
	err = addMBRDirect(context.Background(), n, size, args[4], false, nil)
	var format *FormatError
	switch {
	case err == nil:
		return helperOK, true
	case errors.Is(err, errNotACard):
		return helperNotACard, true
	case errors.Is(err, partition.ErrChanged):
		return helperChanged, true
	case errors.Is(err, partition.ErrNotRestored):
		return helperDamaged, true
	case errors.Is(err, partition.ErrTooLarge):
		return helperTooLarge, true
	case errors.As(unusable(err), &format):
		return helperUnusable, true
	case errors.Is(err, errBusy):
		return helperBusy, true
	}
	return helperFailed, true
}

// shellExecuteInfo is SHELLEXECUTEINFOW, as 64-bit Windows lays it out.
type shellExecuteInfo struct {
	size       uint32
	mask       uint32
	hwnd       windows.Handle
	verb       *uint16
	file       *uint16
	parameters *uint16
	directory  *uint16
	show       int32
	instApp    windows.Handle
	idList     uintptr
	class      *uint16
	keyClass   windows.Handle
	hotKey     uint32
	icon       windows.Handle
	process    windows.Handle
}

var shellExecuteEx = windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteExW")

// runElevated runs a program as an administrator, which Windows asks the
// user to allow, waits for it and returns its exit code. It fails with
// ERROR_CANCELLED when the user does not allow it. Once started, the
// program is left to finish what it does to the card.
func runElevated(exe string, args []string) (int, error) {
	const (
		noCloseProcess = 0x00000040 // SEE_MASK_NOCLOSEPROCESS
		noAsync        = 0x00000100 // SEE_MASK_NOASYNC
		noUI           = 0x00000400 // SEE_MASK_FLAG_NO_UI
		hide           = 0          // SW_HIDE
	)
	verb, _ := windows.UTF16PtrFromString("runas")
	file, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return 0, err
	}
	parameters, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(args))
	if err != nil {
		return 0, err
	}

	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	// The shell is called on a thread of its own, set up for it.
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		const apartmentThreaded, disableOLE1DDE = 0x2, 0x4
		if err := windows.CoInitializeEx(0, apartmentThreaded|disableOLE1DDE); err == nil {
			defer windows.CoUninitialize()
		}
		info := shellExecuteInfo{mask: noCloseProcess | noAsync | noUI, verb: verb, file: file, parameters: parameters, show: hide}
		info.size = uint32(unsafe.Sizeof(info))
		if ok, _, err := shellExecuteEx.Call(uintptr(unsafe.Pointer(&info))); ok == 0 {
			done <- result{0, err}
			return
		}
		if info.process == 0 {
			done <- result{0, errors.New("the helper did not start")}
			return
		}
		defer windows.CloseHandle(info.process)
		if _, err := windows.WaitForSingleObject(info.process, windows.INFINITE); err != nil {
			done <- result{0, err}
			return
		}
		var code uint32
		if err := windows.GetExitCodeProcess(info.process, &code); err != nil {
			done <- result{0, err}
			return
		}
		done <- result{int(code), nil}
	}()
	r := <-done
	return r.code, r.err
}

// mountPoint returns the root of the card's file system.
func (w *win) mountPoint(ctx context.Context, d disk, info cardInfo) (string, error) {
	n, err := driveNumber(d)
	if err != nil {
		return "", err
	}
	w.release(n)
	v := volume{name: info.volume}
	if number, _, err := extent(v.device()); err != nil || int(number) != n {
		return "", errors.New("the card's volume is not there any more")
	}
	return v.name, nil
}

// unmount dismounts the card's volumes: what was written to them has
// reached the card. They stay locked, so that Windows does not mount them
// again, and the card stays listed, so that the reader sees it taken out.
func (w *win) unmount(ctx context.Context, d disk, info cardInfo) error {
	n, err := driveNumber(d)
	if err != nil {
		return err
	}
	w.release(n)
	var handles []windows.Handle
	closeAll := func() {
		for _, h := range handles {
			windows.CloseHandle(h)
		}
	}
	// The volume the file went to has to be among them: a card whose
	// volumes Windows does not list just then is not unmounted.
	target := false
	for _, v := range volumes(n) {
		h, err := lock(ctx, v)
		if err != nil {
			closeAll()
			return err
		}
		handles = append(handles, h)
		target = target || strings.EqualFold(v.name, info.volume)
	}
	if !target {
		closeAll()
		return errors.New("the card's volume is not there to unmount")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	// Work that was canceled may outlast the watch of the reader, whose
	// end let go of the volumes that were locked: these would stay locked
	// with nobody to let go of them.
	if err := ctx.Err(); err != nil {
		closeAll()
		return err
	}
	w.locked[n] = handles
	return nil
}

// tidy has nothing to remove: Windows keeps nothing beside the files it
// writes.
func tidy(path string) {}

// syncFile makes a file that was written reach the card.
func syncFile(f *os.File) error { return f.Sync() }
