package cardreader

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"cardtool/partition"
)

// macOS: the cards are found, mounted and unmounted with diskutil, whose
// answers are property lists. The card's partition tables are read and
// written through its raw device, /dev/rdiskN, which belongs to root:
// authopen, the system's own tool, asks the user for an administrator's
// password and hands the app that one device, open. The app itself never
// runs as root.

const (
	diskutil = "/usr/sbin/diskutil"
	authopen = "/usr/libexec/authopen"
	ioreg    = "/usr/sbin/ioreg"
)

// supported is whether this system has a card reader part.
const supported = true

// diskID is what a whole disk is called: disk4.
var diskID = regexp.MustCompile(`^disk[0-9]+$`)

type darwin struct {
	log func(message string)

	mu sync.Mutex
	// What candidates found last and when, and the disks /dev has and
	// since when: diskutil is asked again when the disks change, and now
	// and then.
	last     []disk
	listed   bool
	listedAt time.Time
	dev      string
	devSince time.Time
	// held is how many cards are having their partition tables written:
	// the system looks at their partitions anew then, and what it lists
	// meanwhile is not to be taken for a card leaving.
	held int
	// ignored are the external disks that were said not to be cards, so
	// that each is said once.
	ignored map[string]bool
}

const (
	// refreshEvery is how long the reader goes without asking diskutil
	// while the disks of /dev stay the same.
	refreshEvery = 12 * time.Second
	// settle is how long the disks of /dev have to stay the same before
	// what diskutil says of them is kept: a card that was just inserted
	// gets its partitions and its volumes one after the other.
	settle = 5 * time.Second
)

// devices names the disks and partitions /dev has now.
func devices() string {
	names, err := filepath.Glob("/dev/disk[0-9]*")
	if err != nil {
		return ""
	}
	sort.Strings(names)
	return strings.Join(names, " ")
}

func newSystem(log func(message string)) system {
	return &darwin{log: log, ignored: map[string]bool{}}
}

// run runs diskutil and returns what it printed.
func run(ctx context.Context, args ...string) ([]byte, error) {
	var out, errOut bytes.Buffer
	limited, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(limited, diskutil, args...)
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		said := strings.TrimSpace(errOut.String())
		if said == "" {
			said = strings.TrimSpace(out.String())
		}
		if len(said) > 300 {
			said = said[:300]
		}
		return nil, fmt.Errorf("diskutil %s: %v: %s", strings.Join(args, " "), err, said)
	}
	return out.Bytes(), nil
}

// plist runs diskutil and reads the property list it prints.
func plist(ctx context.Context, args ...string) (map[string]any, error) {
	out, err := run(ctx, args...)
	if err != nil {
		return nil, err
	}
	v, err := decodePlist(out)
	if err != nil {
		return nil, fmt.Errorf("diskutil %s: %w", strings.Join(args, " "), err)
	}
	dict, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("diskutil %s: not a dictionary", strings.Join(args, " "))
	}
	return dict, nil
}

// decodePlist reads an XML property list into maps, slices, strings,
// numbers and booleans.
func decodePlist(data []byte) (any, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("property list: %w", err)
		}
		if start, ok := tok.(xml.StartElement); ok && start.Name.Local == "plist" {
			break
		}
	}
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("property list: %w", err)
		}
		if start, ok := tok.(xml.StartElement); ok {
			return plistValue(dec, start)
		}
	}
}

func plistValue(dec *xml.Decoder, start xml.StartElement) (any, error) {
	switch start.Name.Local {
	case "dict":
		dict := map[string]any{}
		var key string
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.StartElement:
				if t.Name.Local == "key" {
					if err := dec.DecodeElement(&key, &t); err != nil {
						return nil, err
					}
					continue
				}
				v, err := plistValue(dec, t)
				if err != nil {
					return nil, err
				}
				dict[key] = v
			case xml.EndElement:
				return dict, nil
			}
		}
	case "array":
		list := []any{}
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.StartElement:
				v, err := plistValue(dec, t)
				if err != nil {
					return nil, err
				}
				list = append(list, v)
			case xml.EndElement:
				return list, nil
			}
		}
	case "true", "false":
		if err := dec.Skip(); err != nil {
			return nil, err
		}
		return start.Name.Local == "true", nil
	default:
		var text string
		if err := dec.DecodeElement(&text, &start); err != nil {
			return nil, err
		}
		switch start.Name.Local {
		case "integer":
			n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
			if err != nil {
				// A number too large for it, as the I/O registry
				// has: kept as it is written.
				return strings.TrimSpace(text), nil
			}
			return n, nil
		case "real":
			f, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
			if err != nil {
				return nil, err
			}
			return f, nil
		}
		return text, nil // string, date, data
	}
}

func str(m map[string]any, key string) string { s, _ := m[key].(string); return s }
func num(m map[string]any, key string) uint64 {
	n, _ := m[key].(int64)
	if n < 0 {
		return 0
	}
	return uint64(n)
}

// flag reads a boolean, or def when the key is missing.
func flag(m map[string]any, key string, def bool) bool {
	if b, ok := m[key].(bool); ok {
		return b
	}
	return def
}

func dicts(v any) []map[string]any {
	list, _ := v.([]any)
	var out []map[string]any
	for _, e := range list {
		if d, ok := e.(map[string]any); ok {
			out = append(out, d)
		}
	}
	return out
}

// candidates lists the memory cards in this Mac's readers. A card that
// comes or goes changes the disks of /dev, which is cheap to look at: only
// then, and now and then, is diskutil asked.
func (s *darwin) candidates(ctx context.Context) ([]disk, error) {
	dev, now := devices(), time.Now()
	s.mu.Lock()
	if dev != s.dev {
		s.dev, s.devSince = dev, now
	}
	// What was listed last serves while a card's tables are written, and
	// while the disks are the ones it was listed with: after they had
	// settled, and not too long ago.
	fresh := s.listed && dev != "" && s.listedAt.Sub(s.devSince) >= settle && now.Sub(s.listedAt) < refreshEvery
	if s.held > 0 || fresh {
		cards := append([]disk{}, s.last...)
		s.mu.Unlock()
		return cards, nil
	}
	s.mu.Unlock()
	cards, err := s.list(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.last, s.listed, s.listedAt = append([]disk{}, cards...), true, now
	s.mu.Unlock()
	return cards, nil
}

// list asks diskutil for the memory cards in this Mac's readers.
func (s *darwin) list(ctx context.Context) ([]disk, error) {
	override := strings.TrimPrefix(os.Getenv(DeviceEnv), "/dev/")
	args := []string{"list", "-plist", "physical"}
	if override != "" {
		if !diskID.MatchString(override) {
			return nil, fmt.Errorf("%s=%q is not a disk such as disk7", DeviceEnv, override)
		}
		args = []string{"list", "-plist", override}
	}
	list, err := plist(ctx, args...)
	if err != nil {
		if override != "" {
			return nil, nil // the disk named is not there (yet)
		}
		return nil, err
	}

	var cards []disk
	seen := map[string]bool{}
	// once says something of a disk once while it stays.
	once := func(key, message string) {
		seen[key] = true
		s.mu.Lock()
		said := s.ignored[key]
		s.ignored[key] = true
		s.mu.Unlock()
		if !said {
			s.log("card reader: " + message)
		}
	}
	// What the devices the disks are on call themselves, asked of the
	// I/O registry when a disk may be a card.
	var registry map[string][]string
	// The PCI Express generations of the cards on it, asked of the I/O
	// registry when a card is on PCI Express.
	var gens map[string]int
	for _, entry := range dicts(list["AllDisksAndPartitions"]) {
		id := str(entry, "DeviceIdentifier")
		if !diskID.MatchString(id) || (override != "" && id != override) {
			continue
		}
		size := num(entry, "Size")
		info, err := plist(ctx, "info", "-plist", id)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue // it left between the two questions
		}
		name := str(info, "MediaName")
		if name == "" {
			name = str(info, "IORegistryEntryName")
		}
		blockSize := int(num(info, "DeviceBlockSize"))
		if size == 0 || blockSize < partition.MBRSize || blockSize%partition.MBRSize != 0 {
			continue // an empty slot, or a disk this reader cannot address
		}
		d := disk{id: id, name: name, size: size, blockSize: blockSize, readOnly: !flag(info, "WritableMedia", true)}
		key := d.key()
		names := []string{str(info, "MediaName"), str(info, "IORegistryEntryName")}
		why := notCard(info)
		maybe := mayBeCard(info, entry)
		if why != "" && maybe != "" && !flag(info, "Internal", true) && flag(info, "WholeDisk", false) {
			why += ", and " + maybe
		}
		if why != "" && override == "" && maybe == "" {
			// A fixed disk outside this Mac, which a CFexpress
			// reader may make of its card: the card when its reader
			// or the card says so, or when it holds a Nikon
			// camera's pictures; else the user is asked.
			if registry == nil {
				registry = registryNames(ctx)
			}
			names = append(names, registry[id]...)
			switch {
			case namedCFexpress(names...):
				once(key, d.String()+" is taken for a memory card: its reader shows it as a fixed disk, and says it is a CFexpress reader or card ("+strings.Join(nonEmpty(names), ", ")+")")
			case cameraFolders(mounted(entry)...):
				once(key, d.String()+" is taken for a memory card: its reader shows it as a fixed disk, and it holds a Nikon camera's folders")
			default:
				d.unsure = true
				once(key, d.String()+" may be a memory card or a drive: its reader shows it as a fixed disk ("+strings.Join(nonEmpty(names), ", ")+"); it is used only if the user chooses it")
			}
			why = ""
			d.kind = kindOf(names...)
			if d.kind == KindUnknown {
				d.kind = KindCFexpressB // the cards readers show as fixed disks
			}
		}
		if why != "" && override == "" {
			// Said of the disks someone may have meant as the card:
			// the ones outside this Mac.
			if !flag(info, "Internal", true) {
				once(key, d.String()+" is not taken for a memory card: "+why)
			}
			continue
		}
		if d.kind == KindUnknown {
			d.kind = kindOf(names...)
		}
		if str(info, "BusProtocol") == "Secure Digital" {
			d.kind = KindSD
		}
		if protocol := str(info, "BusProtocol"); protocol == "PCI-Express" || protocol == "Thunderbolt" {
			// A card in a reader on Thunderbolt or USB4 is on PCI
			// Express itself, and says what it can run at.
			if gens == nil {
				gens = pcieGens(ctx)
			}
			if d.pcie = gens[id]; d.pcie >= cfexpress4Gen {
				once(key+"/pcie", fmt.Sprintf("%s says it runs at PCI Express %d.0: it is a CFexpress 4.0 card, which the camera may not start from", d, d.pcie))
			}
		}
		cards = append(cards, d)
	}
	s.mu.Lock()
	for key := range s.ignored {
		if !seen[key] {
			delete(s.ignored, key) // it left: it is said again when it comes back
		}
	}
	s.mu.Unlock()
	sort.Slice(cards, func(i, j int) bool { return diskNumber(cards[i].id) < diskNumber(cards[j].id) })
	return cards, nil
}

// nonEmpty keeps the names that say something, each once.
func nonEmpty(names []string) []string {
	var out []string
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// mounted lists where the file systems of a disk, as diskutil list tells
// it, are mounted.
func mounted(entry map[string]any) []string {
	var roots []string
	for _, p := range append([]map[string]any{entry}, dicts(entry["Partitions"])...) {
		if mp := str(p, "MountPoint"); mp != "" {
			roots = append(roots, mp)
		}
	}
	return roots
}

// macContent are the partitions of a Mac's own file systems, which no
// camera makes or reads.
var macContent = []string{"Apple_APFS", "Apple_HFS", "Apple_HFSX", "Apple_CoreStorage", "Apple_Boot", "Apple_APFS_Recovery", "Apple_APFS_ISC"}

// mayBeCard says why a disk that notCard does not take for a memory card
// cannot be one either, or "" for one that may: a whole, physical disk
// outside this Mac, on USB or Thunderbolt, no larger than the largest
// cards and without a Mac's file system. Some CFexpress readers show their
// card so, as an external drive is shown: nothing diskutil says tells the
// two apart.
func mayBeCard(info, entry map[string]any) string {
	protocol := str(info, "BusProtocol")
	switch {
	case !flag(info, "WholeDisk", false):
		return "it is not a whole disk"
	case str(info, "VirtualOrPhysical") == "Virtual" || protocol == "Disk Image":
		return "it is not a physical disk"
	case flag(info, "OSInternalMedia", false) || flag(info, "Internal", true):
		return "it is inside this Mac"
	case protocol != "USB" && protocol != "PCI-Express" && protocol != "Thunderbolt":
		return "it is not on USB or Thunderbolt"
	case num(info, "Size") == 0 || num(info, "Size") > maxCardSize:
		return "it is larger than any memory card"
	}
	for _, p := range append([]map[string]any{entry}, dicts(entry["Partitions"])...) {
		if slices.Contains(macContent, str(p, "Content")) {
			return "it has a Mac's file system, which no camera writes"
		}
	}
	return ""
}

// registryNames returns what the USB devices and the NVMe controllers of
// this Mac call themselves, by the whole disks on them: a card reader's
// own name, which diskutil does not tell, and the model of the card in a
// reader on Thunderbolt. The device nearest a disk names it.
func registryNames(ctx context.Context) map[string][]string {
	names := map[string][]string{}
	for _, class := range []string{"IOUSBHostDevice", "IONVMeController"} {
		limited, cancel := context.WithTimeout(ctx, 10*time.Second)
		out, err := exec.CommandContext(limited, ioreg, "-a", "-l", "-w0", "-r", "-c", class).Output()
		cancel()
		if err != nil {
			continue
		}
		v, err := decodePlist(out)
		if err != nil {
			continue
		}
		for _, root := range dicts(v) {
			registryWalk(root, nil, names)
		}
	}
	return names
}

// registryKeys are what a device in the I/O registry calls itself.
var registryKeys = []string{"USB Product Name", "kUSBProductString", "USB Vendor Name", "Model Number", "Vendor Name"}

func registryWalk(node map[string]any, above []string, names map[string][]string) {
	var own []string
	for _, key := range registryKeys {
		if v := str(node, key); v != "" {
			own = append(own, v)
		}
	}
	if len(own) > 0 {
		above = own
	}
	if bsd := str(node, "BSD Name"); diskID.MatchString(bsd) && flag(node, "Whole", false) && len(above) > 0 {
		names[bsd] = above
	}
	for _, child := range dicts(node["IORegistryEntryChildren"]) {
		registryWalk(child, above, names)
	}
}

// pcieGens returns the fastest PCI Express generation of the NVMe devices of
// this Mac, by the whole disks on them: what a card in a reader on
// Thunderbolt or USB4 says it can run at, in its own link capabilities.
func pcieGens(ctx context.Context) map[string]int {
	gens := map[string]int{}
	limited, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(limited, ioreg, "-a", "-l", "-w0", "-r", "-c", "IOPCIDevice").Output()
	if err != nil {
		return gens
	}
	v, err := decodePlist(out)
	if err != nil {
		return gens
	}
	for _, root := range dicts(v) {
		pcieWalk(root, 0, gens)
	}
	return gens
}

// pcieWalk finds the disks under the PCI devices of the I/O registry. The
// nearest PCI device above a disk is its NVMe controller, the card itself;
// gen is that one's generation, or 0 when it is not an NVMe controller,
// as the USB controller of a USB reader is not.
func pcieWalk(node map[string]any, gen int, gens map[string]int) {
	if caps, ok := node["IOPCIExpressLinkCapabilities"].(int64); ok {
		gen = 0
		if class, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(str(node, "class-code")), "")); err == nil && len(class) >= 3 && class[2] == pciMassStorage && class[1] == pciNVM {
			// Max Link Speed, the low 4 bits: 1 is 2.5 GT/s, 4 is 16.
			gen = int(caps & 0xF)
		}
	}
	if bsd := str(node, "BSD Name"); diskID.MatchString(bsd) && flag(node, "Whole", false) && gen > 0 {
		gens[bsd] = gen
	}
	for _, child := range dicts(node["IORegistryEntryChildren"]) {
		pcieWalk(child, gen, gens)
	}
}

// The PCI class of NVMe controllers: mass storage, non-volatile memory.
const (
	pciMassStorage = 0x01
	pciNVM         = 0x08
)

func diskNumber(id string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(id, "disk"))
	return n
}

// notCard says why a disk is not taken for a memory card in a reader, or
// "" for one that is: removable media in a USB reader or in an SD slot, on
// a physical device that is not this Mac's own storage. A drive in an
// enclosure is not removable media, and is not taken for a card by this.
// Many CFexpress readers do not call their media removable either: those
// count when diskutil's names for them say CFexpress or XQD; the others
// are for mayBeCard. What diskutil does
// not say counts against a disk. A card that is write-protected is a card.
func notCard(info map[string]any) string {
	protocol := str(info, "BusProtocol")
	switch {
	case !flag(info, "WholeDisk", false):
		return "it is not a whole disk"
	case str(info, "VirtualOrPhysical") == "Virtual" || protocol == "Disk Image":
		return "it is not a physical disk"
	case flag(info, "OSInternalMedia", false):
		return "it is this Mac's own storage"
	}
	internal := flag(info, "Internal", true)
	if !flag(info, "RemovableMedia", flag(info, "Removable", false)) {
		external := (protocol == "USB" || protocol == "PCI-Express" || protocol == "Thunderbolt") && !internal
		if external && num(info, "Size") <= maxCardSize && namedCFexpress(str(info, "MediaName"), str(info, "IORegistryEntryName")) {
			return ""
		}
		return "its media is not removable, as a drive's is not"
	}
	// The SD slot of a MacBook is internal; nothing else internal is a
	// card.
	if protocol == "Secure Digital" || (protocol == "USB" && !internal) {
		return ""
	}
	return "it is not in a USB reader or an SD slot"
}

// isCard reports whether a disk is a memory card in a reader.
func isCard(info map[string]any) bool { return notCard(info) == "" }

// fileSystem names the file system of a partition, as diskutil tells it
// of the partition and of what its table calls it.
func fileSystem(content string, info map[string]any) partition.FS {
	typ := str(info, "FilesystemType")
	name := str(info, "FilesystemName") + " " + str(info, "FilesystemUserVisibleName")
	switch {
	case typ == "exfat":
		return partition.FSExFAT
	case typ == "msdos" && strings.Contains(name, "FAT16"):
		return partition.FSFAT16
	case typ == "msdos" && strings.Contains(name, "FAT12"):
		return "FAT12"
	case typ == "msdos":
		return partition.FSFAT32
	case typ == "ntfs":
		return partition.FSNTFS
	case typ == "apfs" || content == "Apple_APFS":
		return "APFS"
	case typ == "hfs" || content == "Apple_HFS":
		return "Mac OS Extended"
	case str(info, "FilesystemName") != "":
		return partition.FS(str(info, "FilesystemName"))
	}
	return partition.FS(typ)
}

// inspect tells the card's partition table and the partition the camera
// reads, from what diskutil says, without touching the card.
//
// A card that was just inserted, or whose table was just written, gets its
// partitions and their file systems one after the other: what diskutil
// does not tell yet is asked again for a moment before it is taken for
// what the card lacks.
func (s *darwin) inspect(ctx context.Context, d disk) (cardInfo, error) {
	for attempt := 0; ; attempt++ {
		info, untold, err := s.inspectOnce(ctx, d)
		if !untold || attempt == 10 || ctx.Err() != nil {
			return info, err
		}
		select {
		case <-ctx.Done():
			return info, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// inspectOnce is inspect as diskutil answers now. untold is whether its
// answer rests on something diskutil did not say: how the card is
// partitioned, or the file system of one of its partitions.
func (s *darwin) inspectOnce(ctx context.Context, d disk) (info cardInfo, untold bool, err error) {
	list, err := plist(ctx, "list", "-plist", d.id)
	if err != nil {
		return info, false, err
	}
	entries := dicts(list["AllDisksAndPartitions"])
	if len(entries) != 1 || str(entries[0], "DeviceIdentifier") != d.id || num(entries[0], "Size") != d.size {
		return info, false, partition.ErrChanged
	}
	gpt := false
	switch content := str(entries[0], "Content"); content {
	case "FDisk_partition_scheme":
		info.table = TableMBR
	case "GUID_partition_scheme":
		info.table, gpt = TableGPT, true
	default:
		// A file system written straight to the card, or nothing.
		return info, content == "", partition.ErrNoPartitionTable
	}

	// The partitions with a file system the camera reads, and what the
	// others have. On a GPT card the partitions Disk Utility and Windows
	// add are not counted.
	type slice struct {
		id, partitionID, volumeID string
		fs                        partition.FS
		cluster, clusters         uint64
	}
	var readable []slice
	var found []partition.FS
	others := 0
	for _, p := range dicts(entries[0]["Partitions"]) {
		id, content := str(p, "DeviceIdentifier"), str(p, "Content")
		if !strings.HasPrefix(id, d.id+"s") {
			continue
		}
		if gpt && (content == "EFI" || content == "Microsoft Reserved") {
			continue
		}
		pinfo, err := plist(ctx, "info", "-plist", id)
		if err != nil {
			return info, false, err
		}
		fs := fileSystem(content, pinfo)
		switch {
		case !fs.Readable():
			if fs != partition.FSUnknown {
				found = append(found, fs)
			} else {
				untold = true
			}
			others++
		case gpt && content != "Microsoft Basic Data":
			others++
		default:
			// The file system's own identifier stays what it is when
			// the card's table changes; one without is told by its
			// name and its size.
			volumeID := str(pinfo, "VolumeUUID")
			if volumeID == "" {
				volumeID = str(pinfo, "VolumeName") + "/" + strconv.FormatUint(num(p, "Size"), 10)
			}
			// The layout of a mounted file system: its cluster and
			// its size, whose quotient is how many clusters it has.
			s := slice{id: id, partitionID: str(p, "DiskUUID"), volumeID: volumeID, fs: fs, cluster: num(pinfo, "VolumeAllocationBlockSize")}
			if s.cluster > 0 {
				s.clusters = num(pinfo, "VolumeSize") / s.cluster
			}
			readable = append(readable, s)
		}
	}

	var data slice
	switch {
	case len(readable) == 0:
		return info, untold, &partition.NoDataPartitionError{Found: found}
	case gpt && (len(readable) > 1 || others > 0):
		return info, untold, partition.ErrLayout
	case gpt:
		data = readable[0]
		info.partitionID = data.partitionID
	default:
		// The camera's boot loader reads the first entry of an MBR
		// alone, which macOS calls the disk's first slice.
		for _, r := range readable {
			if r.id == d.id+"s1" {
				data = r
			}
		}
		if data.id == "" {
			return info, untold, errNotFirst
		}
	}
	info.volume, info.volumeID = data.id, data.volumeID
	info.fs, info.cluster, info.clusters = data.fs, data.cluster, data.clusters

	// What the card's own sectors say counts for more, where the app may
	// read them: that is root's to do, but for a disk image.
	if f, err := os.Open("/dev/r" + d.id); err == nil {
		raw, rerr := partition.Inspect(device(f, d))
		f.Close()
		if rerr != nil {
			return info, false, rerr
		}
		if raw.Ready != (info.table == TableMBR) {
			// The system may not have read a table that was just
			// written yet.
			return info, true, fmt.Errorf("macOS and the card's first sector do not agree on its partition table (%s)", raw.Scheme)
		}
		if raw.Leftover {
			s.log("card reader: " + leftoverGPT)
		}
	}
	return info, false, nil
}

// unmounted waits until none of a card's volumes is mounted, for a moment:
// a volume that the system mounts again right away would keep the card
// from being opened.
func (s *darwin) unmounted(ctx context.Context, d disk) error {
	for attempt := 0; ; attempt++ {
		list, err := plist(ctx, "list", "-plist", d.id)
		if err != nil {
			return err
		}
		mounted := ""
		for _, entry := range dicts(list["AllDisksAndPartitions"]) {
			if m := str(entry, "MountPoint"); m != "" {
				mounted = m
			}
			for _, p := range dicts(entry["Partitions"]) {
				if m := str(p, "MountPoint"); m != "" {
					mounted = m
				}
			}
		}
		if mounted == "" {
			return nil
		}
		if attempt == 10 {
			return fmt.Errorf("%s stays mounted", mounted)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// The requests of disks, from <sys/disk.h>.
const (
	dkiocGetBlockSize     = 0x40046418 // DKIOCGETBLOCKSIZE: a uint32
	dkiocGetBlockCount    = 0x40086419 // DKIOCGETBLOCKCOUNT: a uint64
	dkiocSynchronizeCache = 0x20006416 // DKIOCSYNCHRONIZECACHE
)

// device is a card's raw device as package partition reads it. Writes to
// a raw device go straight to the card, whose own cache is then told to
// reach it.
func device(f *os.File, d disk) fileDevice {
	return fileDevice{f: f, blockSize: d.blockSize, blocks: d.size / uint64(d.blockSize), sync: func() error {
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), dkiocSynchronizeCache, 0)
		if errno != 0 && errno != syscall.ENOTTY && errno != syscall.ENOTSUP && errno != syscall.EINVAL {
			return errno
		}
		return nil
	}}
}

// checkDevice makes sure an open device is the card the reader means: the
// device node of that name, of that size. Names such as disk4 are given
// to the next disk when a card leaves.
func checkDevice(f *os.File, path string, d disk) error {
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	node, err := os.Stat(path)
	if err != nil {
		return err
	}
	a, aok := opened.Sys().(*syscall.Stat_t)
	b, bok := node.Sys().(*syscall.Stat_t)
	if !aok || !bok || opened.Mode()&os.ModeCharDevice == 0 || a.Rdev != b.Rdev {
		return partition.ErrChanged
	}
	var blockSize uint32
	var blocks uint64
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), dkiocGetBlockSize, uintptr(unsafe.Pointer(&blockSize))); errno != 0 {
		return errno
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), dkiocGetBlockCount, uintptr(unsafe.Pointer(&blocks))); errno != 0 {
		return errno
	}
	if int(blockSize) != d.blockSize || blocks*uint64(blockSize) != d.size {
		return partition.ErrChanged
	}
	return nil
}

// addMBR turns a card with a GPT into one with an MBR. The card's volumes
// are unmounted while its partition tables are written, and mounted again
// after.
func (s *darwin) addMBR(ctx context.Context, d disk, info cardInfo, keep func([]partition.Region) error) error {
	// Without the partition that was seen there is nothing to tell the
	// card by once it is open.
	expect, err := partition.ParseGUID(info.partitionID)
	if err != nil || expect.IsZero() {
		return partition.ErrChanged
	}
	if d.blockSize != partition.MBRSize {
		return errSectorSize
	}
	// Until the card is mounted again, what the system lists of it is
	// not asked for.
	s.mu.Lock()
	s.held++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.held--
		s.listed = false
		s.mu.Unlock()
	}()
	// What can be checked without the user's password is checked before
	// it is asked for: authopen asks each time it is run.
	now, err := plist(ctx, "info", "-plist", d.id)
	if err != nil || num(now, "Size") != d.size {
		return partition.ErrChanged
	}
	if !flag(now, "WritableMedia", true) {
		return errWriteProtected
	}
	// macOS refuses to open a disk for writing while it has volumes
	// mounted. They are mounted again whatever comes of it, also those an
	// unmount that failed halfway had unmounted already.
	defer run(context.WithoutCancel(ctx), "mountDisk", d.id)
	if _, err := run(ctx, "unmountDisk", d.id); err != nil {
		return err
	}
	if err := s.unmounted(ctx, d); err != nil {
		return err
	}

	f, err := openRaw(ctx, "/dev/r"+d.id, s.log)
	if err != nil {
		return err
	}
	// Closed before the card is mounted again: macOS reads the partition
	// table anew when a disk that was open for writing is closed.
	defer f.Close()
	if err := checkDevice(f, "/dev/r"+d.id, d); err != nil {
		return err
	}
	res, err := partition.AddMBR(device(f, d), partition.Options{Expect: expect, Backup: keep})
	if err != nil {
		return err
	}
	if !res.Info.Ready {
		return errors.New("the card has no MBR after all")
	}
	return nil
}

// openRaw opens a raw device for reading and writing: by itself where the
// user may (a disk image), else through authopen, which asks the user for
// an administrator's password. It returns ErrCanceled when they
// decline.
func openRaw(ctx context.Context, path string, log func(string)) (*os.File, error) {
	var f *os.File
	var err error
	// Just after its volumes are unmounted a disk may still be busy.
	for attempt := 0; attempt < 8; attempt++ {
		if f, err = os.OpenFile(path, os.O_RDWR, 0); !errors.Is(err, syscall.EBUSY) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	if err == nil {
		return f, nil
	}
	if !errors.Is(err, os.ErrPermission) {
		return nil, err
	}
	return openWithAuthopen(ctx, path, log)
}

// openWithAuthopen has authopen open a device. authopen asks the user to
// authenticate as an administrator, opens the file and sends it, open,
// over its standard output, which must be a socket for that: one message
// of two bytes, a zero and an error number, with the file descriptor
// attached when the error number is zero.
func openWithAuthopen(ctx context.Context, path string, log func(string)) (*os.File, error) {
	syscall.ForkLock.RLock()
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(pair[0])
		syscall.CloseOnExec(pair[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, err
	}
	ours, theirs := os.NewFile(uintptr(pair[0]), "authopen"), os.NewFile(uintptr(pair[1]), "authopen")
	defer ours.Close()

	var said bytes.Buffer
	cmd := exec.CommandContext(ctx, authopen, "-stdoutpipe", "-o", strconv.Itoa(os.O_RDWR), path)
	cmd.Stdout, cmd.Stderr = theirs, &said
	err = cmd.Start()
	theirs.Close()
	if err != nil {
		return nil, err
	}

	// authopen sends its answer and ends; the answer waits in the socket.
	// Ending authopen, as a canceled context does, leaves none.
	exit := cmd.Wait()
	// No program the app starts meanwhile may get the open device: file
	// descriptors that arrive over a socket are inherited until they are
	// marked otherwise, which the lock of fork lets us do first.
	syscall.ForkLock.RLock()
	fd, status, err := receiveFD(int(ours.Fd()))
	syscall.ForkLock.RUnlock()
	// The exit status is authopen's word; the answer must agree with it.
	if err == nil && fd >= 0 && status == 0 && exit == nil {
		return os.NewFile(uintptr(fd), path), nil
	}
	if fd >= 0 {
		syscall.Close(fd)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// Once the user has authenticated, authopen says why it could not
	// open the device with the error number alone.
	message := strings.TrimSpace(said.String())
	// A user who is not let, for want of an administrator's name and
	// password, has declined as one who cancels has: the card is as it
	// was, and they may try again.
	if strings.Contains(message, "AuthorizationCopyRights failed") || strings.Contains(message, "AuthorizationCreate failed") {
		log("card reader: macOS did not authorize changing the card: " + message)
		return nil, ErrCanceled
	}
	switch syscall.Errno(status) {
	case syscall.ECANCELED:
		return nil, ErrCanceled
	case syscall.EACCES:
		return nil, errWriteProtected
	case syscall.EPERM:
		return nil, errors.New("macOS did not let this program use the card: allow it in System Settings, Privacy & Security, under Files and Folders (Removable Volumes) or Full Disk Access")
	case syscall.EBUSY:
		return nil, errors.New("the card is in use by another program")
	case syscall.ENOENT, syscall.ENXIO:
		return nil, partition.ErrChanged
	}
	if strings.Contains(strings.ToLower(message), "cancel") {
		return nil, ErrCanceled
	}
	if message == "" {
		message = fmt.Sprint(exit, " ", err)
	}
	return nil, fmt.Errorf("authopen %s: %s", path, message)
}

// receiveFD takes authopen's answer from a socket: one message of two
// bytes, a zero and an error number, with one file descriptor attached
// when all went well. It returns the file descriptor, or -1, and the
// error number, or -1 for an answer that is not authopen's.
func receiveFD(socket int) (fd, status int, err error) {
	buf := make([]byte, 16)
	oob := make([]byte, syscall.CmsgSpace(4*4))
	var n, oobn int
	for {
		n, oobn, _, _, err = syscall.Recvmsg(socket, buf, oob, 0)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		return -1, -1, err
	}
	var received []int
	if oobn > 0 {
		messages, err := syscall.ParseSocketControlMessage(oob[:oobn])
		if err != nil {
			return -1, -1, err
		}
		for _, m := range messages {
			if fds, err := syscall.ParseUnixRights(&m); err == nil {
				received = append(received, fds...)
			}
		}
	}
	for _, r := range received {
		syscall.CloseOnExec(r)
	}
	if n == 0 && len(received) == 0 {
		return -1, -1, io.ErrUnexpectedEOF // authopen ended without an answer
	}
	status = -1
	if n >= 2 && buf[0] == 0 {
		status = int(buf[1])
	}
	// One file descriptor is the answer; anything else is not kept.
	if len(received) != 1 || status != 0 {
		for _, r := range received {
			syscall.Close(r)
		}
		return -1, status, nil
	}
	return received[0], status, nil
}

// mountPoint returns where the card's file system is mounted, mounting it
// if it is not.
func (s *darwin) mountPoint(ctx context.Context, d disk, info cardInfo) (string, error) {
	for attempt := 0; ; attempt++ {
		pinfo, err := plist(ctx, "info", "-plist", info.volume)
		if err != nil {
			return "", err
		}
		if dir := str(pinfo, "MountPoint"); dir != "" {
			if !flag(pinfo, "WritableVolume", true) {
				return "", fmt.Errorf("the card's file system at %s is read-only", dir)
			}
			return dir, nil
		}
		if attempt > 0 {
			return "", fmt.Errorf("%s did not mount", info.volume)
		}
		if _, err := run(ctx, "mount", info.volume); err != nil {
			return "", err
		}
	}
}

// unmount unmounts the card's volumes. The card stays listed, so that the
// reader sees it taken out.
func (s *darwin) unmount(ctx context.Context, d disk, info cardInfo) error {
	_, err := run(ctx, "unmountDisk", d.id)
	return err
}

// idle has nothing to let go: macOS holds nothing of an unmounted card.
func (s *darwin) idle() {}

// tidy removes what macOS keeps beside a file it wrote to a card: on file
// systems that have no place for a file's attributes, as FAT and exFAT, it
// puts them in a second file, named after the file with "._" before it. A
// camera has no use for it.
func tidy(path string) {
	os.Remove(filepath.Join(filepath.Dir(path), "._"+filepath.Base(path)))
}

// syncFile makes a file that was written reach the card.
func syncFile(f *os.File) error {
	err := f.Sync()
	if errors.Is(err, syscall.ENOTTY) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EINVAL) {
		// Sync has the disk write its own cache too, which not every
		// file system does on request: the plain request will do, and
		// unmounting the card sees to the rest.
		return syscall.Fsync(int(f.Fd()))
	}
	return err
}
