// Package partition reads the partition tables of a memory card and turns
// a GPT card into an MBR card.
//
// What the camera needs was found out on cameras, and written down in
// GPT-TO-MBR-AGENT-PROMPT.md, which is kept beside this repository, in
// ../docs, and not in it:
//
//   - its boot loader reads the first entry of the MBR and nothing else;
//     a GPT card is no card to it;
//   - in a normal start the camera calls a card damaged when it finds
//     what is left of a GPT beside the MBR (a "hybrid MBR").
//
// The cameras read FAT32 and exFAT, the file systems they format cards
// with: a card with another one is for its owner to format.
//
// A card partitioned as GPT, as Disk Utility's "GUID Partition Map" makes
// it, has a protective MBR: one entry of type 0xEE that hides the whole
// card. AddMBR converts such a card: it writes the card's FAT32 or exFAT
// partition into the MBR as its one, bootable entry, and removes the GPT,
// zeroing its two headers and its two entry arrays. Only sectors of the
// partition tables change: the file system and the files are where they
// were.
//
// Everything here works on a Device, some sectors read and some written,
// so the same code serves macOS, Windows and the tests.
package partition

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"strings"
	"unicode/utf16"
)

// MBRSize is the size of the MBR, the first 512 bytes of a disk whatever
// the size of its sectors.
const MBRSize = 512

// The MBR types this package writes and tells apart.
const (
	TypeEmpty      = 0x00
	TypeExFAT      = 0x07 // exFAT (and NTFS): what AddMBR writes for exFAT
	TypeFAT32LBA   = 0x0C // FAT32, addressed by LBA: what it writes for FAT32
	TypeProtective = 0xEE // the GPT's protective entry
)

// Bootable is the status of the MBR entry a boot loader starts from.
const Bootable = 0x80

// Errors that tell why a card cannot be used.
var (
	// ErrNoPartitionTable is a card without an MBR: a file system
	// written straight to the card, or a blank card.
	ErrNoPartitionTable = errors.New("the card has no partition table")
	// ErrNoGPT is a protective MBR without a valid GPT behind it.
	ErrNoGPT = errors.New("the card's GPT is missing or damaged")
	// ErrNoDataPartition is a card without a FAT32 or exFAT partition
	// where the camera's boot loader looks for one: in the first entry of
	// an MBR, or anywhere in a GPT that is to become one. The errors that
	// wrap it are of type *NoDataPartitionError, which says what the card
	// has instead.
	ErrNoDataPartition = errors.New("the card has no FAT32 or exFAT partition for the camera")
	// ErrTooLarge is a partition an MBR cannot describe: it starts or
	// ends past sector 2^32.
	ErrTooLarge = errors.New("the card's partition is beyond what an MBR can address")
	// ErrChanged is a card that is not the one that was looked at before.
	ErrChanged = errors.New("the card is not the one that was checked")
	// ErrLayout is a GPT card with more than one FAT32 or exFAT
	// partition, or with other partitions beside it: the app would have
	// to guess which the camera is to read.
	ErrLayout = errors.New("the card has other partitions beside the camera's")
	// ErrHybrid is a card with both an MBR that names partitions and a
	// GPT, its protective entry beside them: the camera calls such a
	// card damaged, and which of the two tables is the right one is not
	// the app's to say.
	ErrHybrid = errors.New("the card has both an MBR and a GPT")
	// ErrInconsistent is a GPT card whose protective MBR is not the one
	// entry from sector 1 that it has to be.
	ErrInconsistent = errors.New("the card's protective MBR is not as a GPT card has it")
	// ErrBootSector is a GPT card whose first sector still holds the boot
	// sector of a file system: computers go by the GPT, but a camera that
	// looks at the first sector first would take it for the file system.
	ErrBootSector = errors.New("the card's first sector holds an old boot sector beside its partition table")
	// ErrNotRestored is a card whose partition tables could neither be
	// written nor put back as they were: it may hold neither table whole.
	ErrNotRestored = errors.New("the card's partition tables may be damaged")
)

// Device is a card, read and written by its sectors. Offsets and lengths
// passed to ReadAt and WriteAt are multiples of BlockSize.
type Device interface {
	io.ReaderAt
	io.WriterAt
	// BlockSize is the size of a logical sector: 512, or 4096.
	BlockSize() int
	// Blocks is how many sectors the card has.
	Blocks() uint64
	// Sync makes what was written reach the card.
	Sync() error
}

// GUID is a GUID as GPT stores it: its first three fields little-endian.
type GUID [16]byte

// The partition types of GPT this package knows.
var (
	// BasicData holds FAT, exFAT and NTFS file systems.
	BasicData = MustGUID("EBD0A0A2-B9E5-4433-87C0-68B6B72699C7")
	// EFISystem is the EFI system partition Disk Utility puts first.
	EFISystem = MustGUID("C12A7328-F81F-11D2-BA4B-00A0C93EC93B")
	// MicrosoftReserved is the reserved partition Windows puts first.
	MicrosoftReserved = MustGUID("E3C9E316-0B5C-4DB8-817D-F92DF00215AE")
)

// String writes the GUID as text, as tools show it.
func (g GUID) String() string {
	return fmt.Sprintf("%08X-%04X-%04X-%04X-%012X",
		binary.LittleEndian.Uint32(g[0:4]), binary.LittleEndian.Uint16(g[4:6]),
		binary.LittleEndian.Uint16(g[6:8]), g[8:10], g[10:16])
}

// IsZero reports whether the GUID is all zeros: an unused entry.
func (g GUID) IsZero() bool { return g == GUID{} }

// ParseGUID reads a GUID from its text form.
func ParseGUID(s string) (GUID, error) {
	var a uint32
	var b, c, d uint16
	var e uint64
	if len(s) != 36 {
		return GUID{}, fmt.Errorf("partition: %q is not a GUID", s)
	}
	if _, err := fmt.Sscanf(s, "%08x-%04x-%04x-%04x-%012x", &a, &b, &c, &d, &e); err != nil {
		return GUID{}, fmt.Errorf("partition: %q is not a GUID", s)
	}
	var g GUID
	binary.LittleEndian.PutUint32(g[0:4], a)
	binary.LittleEndian.PutUint16(g[4:6], b)
	binary.LittleEndian.PutUint16(g[6:8], c)
	binary.BigEndian.PutUint16(g[8:10], d)
	g[10], g[11], g[12], g[13], g[14], g[15] = byte(e>>40), byte(e>>32), byte(e>>24), byte(e>>16), byte(e>>8), byte(e)
	return g, nil
}

// MustGUID is ParseGUID for GUIDs written in the code.
func MustGUID(s string) GUID {
	g, err := ParseGUID(s)
	if err != nil {
		panic(err)
	}
	return g
}

// MBREntry is one of the four partitions of an MBR.
type MBREntry struct {
	Status  byte
	Type    byte
	First   [3]byte // CHS of the first sector
	Last    [3]byte // CHS of the last sector
	LBA     uint32  // the first sector
	Sectors uint32  // how many sectors
}

// MBR is the partition table in the first sector of a disk.
type MBR struct {
	// Signature is the disk signature Windows knows MBR disks by.
	Signature uint32
	Entries   [4]MBREntry
}

// Scheme is what the MBR says about how a disk is partitioned.
type Scheme string

// The schemes.
const (
	// SchemeMBR is an MBR with partitions of its own.
	SchemeMBR Scheme = "mbr"
	// SchemeProtective is a GPT disk: the MBR holds 0xEE entries alone.
	SchemeProtective Scheme = "gpt"
	// SchemeHybrid is an MBR that names partitions and has a 0xEE entry
	// too.
	SchemeHybrid Scheme = "hybrid"
	// SchemeEmpty is an MBR with no partition in it.
	SchemeEmpty Scheme = "empty"
)

// ParseMBR reads the MBR from the first 512 bytes of a disk. It fails with
// ErrNoPartitionTable when the sector does not end with the MBR signature,
// or has an entry no partition table has, as the boot code of a file
// system's boot sector makes them.
func ParseMBR(sector []byte) (MBR, error) {
	var m MBR
	if len(sector) < MBRSize {
		return m, fmt.Errorf("partition: an MBR is %d bytes, got %d", MBRSize, len(sector))
	}
	if sector[510] != 0x55 || sector[511] != 0xAA {
		return m, ErrNoPartitionTable
	}
	m.Signature = binary.LittleEndian.Uint32(sector[440:444])
	for i := range m.Entries {
		e := sector[446+16*i : 462+16*i]
		// An entry in use is bootable (0x80) or not (0x00): anything
		// else is not a partition table.
		if e[4] != TypeEmpty && e[0] != 0x00 && e[0] != Bootable {
			return MBR{}, ErrNoPartitionTable
		}
		m.Entries[i] = MBREntry{
			Status:  e[0],
			First:   [3]byte{e[1], e[2], e[3]},
			Type:    e[4],
			Last:    [3]byte{e[5], e[6], e[7]},
			LBA:     binary.LittleEndian.Uint32(e[8:12]),
			Sectors: binary.LittleEndian.Uint32(e[12:16]),
		}
	}
	return m, nil
}

// Scheme tells how the disk is partitioned, as far as the MBR says. A
// 0xEE entry counts by its type alone, as the operating systems count it.
func (m MBR) Scheme() Scheme {
	protective, other := 0, 0
	for _, e := range m.Entries {
		switch e.Type {
		case TypeEmpty:
		case TypeProtective:
			protective++
		default:
			other++
		}
	}
	switch {
	case protective > 0 && other > 0:
		return SchemeHybrid
	case protective > 0:
		return SchemeProtective
	case other > 0:
		return SchemeMBR
	}
	return SchemeEmpty
}

// Partition is a partition of a card.
type Partition struct {
	// Index is its place in its table, from 0.
	Index int
	// Type and ID are the type of a GPT partition and its own GUID;
	// they are zero for a partition of an MBR.
	Type, ID GUID
	// First and Last are its first and last sectors.
	First, Last uint64
	Name        string
}

// Sectors is how many sectors the partition has.
func (p Partition) Sectors() uint64 { return p.Last - p.First + 1 }

// GPT is the GUID partition table of a disk.
type GPT struct {
	DiskID                  GUID
	FirstUsable, LastUsable uint64
	Partitions              []Partition

	// Where the table itself is: the entries after the header in
	// sector 1, and the backup of both at the end of the disk.
	EntriesLBA, EntryBlocks uint64
	// BackupLBA is the sector of the backup header, the disk's last, and
	// BackupEntriesLBA where its entries start. Both are 0 for a table
	// whose backup header is zeroed: a conversion that was interrupted.
	BackupLBA, BackupEntriesLBA uint64
}

// maxEntriesBytes bounds how much of a card ReadGPT reads for the entries:
// tables have 128 entries of 128 bytes, 16 KiB.
const maxEntriesBytes = 1 << 20

// gptHeader is a GPT header, as far as this package reads it.
type gptHeader struct {
	current, alternate      uint64
	firstUsable, lastUsable uint64
	diskID                  GUID
	entriesLBA              uint64
	count, entrySize        uint32
	entriesSum              uint32
}

// readHeader reads the GPT header a sector holds and checks its
// signature, its size, its checksum, and that it says it is where it is.
func readHeader(b []byte, lba uint64) (gptHeader, error) {
	var h gptHeader
	if !bytes.Equal(b[0:8], []byte("EFI PART")) {
		return h, fmt.Errorf("no header at sector %d", lba)
	}
	size := binary.LittleEndian.Uint32(b[12:16])
	if size < 92 || int(size) > len(b) {
		return h, fmt.Errorf("a header of %d bytes", size)
	}
	sum := binary.LittleEndian.Uint32(b[16:20])
	check := append([]byte{}, b[:size]...)
	clear(check[16:20])
	if crc32.ChecksumIEEE(check) != sum {
		return h, fmt.Errorf("the checksum of the header at sector %d does not match", lba)
	}
	// The fields of a header, by their offsets: where it is (24), where
	// the other one is (32), the first and last usable sectors (40, 48),
	// the disk's GUID (56), and the entries: where (72), how many (80),
	// of what size (84), and their checksum (88).
	h.current = binary.LittleEndian.Uint64(b[24:32])
	h.alternate = binary.LittleEndian.Uint64(b[32:40])
	h.firstUsable = binary.LittleEndian.Uint64(b[40:48])
	h.lastUsable = binary.LittleEndian.Uint64(b[48:56])
	copy(h.diskID[:], b[56:72])
	h.entriesLBA = binary.LittleEndian.Uint64(b[72:80])
	h.count = binary.LittleEndian.Uint32(b[80:84])
	h.entrySize = binary.LittleEndian.Uint32(b[84:88])
	h.entriesSum = binary.LittleEndian.Uint32(b[88:92])
	if h.current != lba {
		return h, fmt.Errorf("the header at sector %d says it is at sector %d", lba, h.current)
	}
	return h, nil
}

// ReadGPT reads the GPT of a device and checks it: the signatures and
// checksums of its header and of its entries, that its partitions lie on
// the device and do not overlap, and its backup in the device's last
// sectors, which is the same table or, after a conversion that was
// interrupted, zeroed. It fails with an error that wraps ErrNoGPT
// otherwise.
func ReadGPT(dev Device) (*GPT, error) {
	bs := dev.BlockSize()
	if bs < MBRSize || bs%MBRSize != 0 {
		return nil, fmt.Errorf("partition: sectors of %d bytes", bs)
	}
	blocks := dev.Blocks()
	if blocks < 8 {
		return nil, fmt.Errorf("%w: a card of %d sectors", ErrNoGPT, blocks)
	}
	sector := make([]byte, bs)
	if _, err := dev.ReadAt(sector, int64(bs)); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoGPT, err)
	}
	h, err := readHeader(sector, 1)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoGPT, err)
	}
	g := &GPT{DiskID: h.diskID, FirstUsable: h.firstUsable, LastUsable: h.lastUsable, EntriesLBA: h.entriesLBA}
	// Entries are 128 bytes in every table tools make, and Linux reads no
	// other.
	if h.entrySize != 128 || h.count == 0 || uint64(h.count)*uint64(h.entrySize) > maxEntriesBytes {
		return nil, fmt.Errorf("%w: %d entries of %d bytes", ErrNoGPT, h.count, h.entrySize)
	}
	length := uint64(h.count) * uint64(h.entrySize)
	g.EntryBlocks = (length + uint64(bs) - 1) / uint64(bs)
	if h.entriesLBA < 2 || h.entriesLBA >= blocks || g.EntryBlocks > blocks-h.entriesLBA {
		return nil, fmt.Errorf("%w: the entries are at sector %d", ErrNoGPT, h.entriesLBA)
	}
	if g.FirstUsable > g.LastUsable || g.LastUsable >= blocks-1 || g.FirstUsable < h.entriesLBA+g.EntryBlocks {
		return nil, fmt.Errorf("%w: usable sectors %d to %d of %d", ErrNoGPT, g.FirstUsable, g.LastUsable, blocks)
	}

	// The backup header is in the card's last sector, its entries right
	// before it and after the last usable sector. A table whose backup is
	// elsewhere was made for a card of another size.
	if h.alternate != blocks-1 {
		return nil, fmt.Errorf("%w: the backup header is at sector %d of %d", ErrNoGPT, h.alternate, blocks)
	}
	if _, err := dev.ReadAt(sector, int64(h.alternate)*int64(bs)); err != nil {
		return nil, fmt.Errorf("%w: the backup: %v", ErrNoGPT, err)
	}
	if !bytes.Equal(sector, make([]byte, bs)) {
		backup, err := readHeader(sector, h.alternate)
		if err != nil {
			return nil, fmt.Errorf("%w: the backup: %v", ErrNoGPT, err)
		}
		if backup.alternate != 1 || backup.diskID != h.diskID || backup.entriesSum != h.entriesSum ||
			backup.count != h.count || backup.entrySize != h.entrySize {
			return nil, fmt.Errorf("%w: the backup header is of another table", ErrNoGPT)
		}
		if backup.entriesLBA <= g.LastUsable || backup.entriesLBA > h.alternate || g.EntryBlocks != h.alternate-backup.entriesLBA {
			return nil, fmt.Errorf("%w: the backup entries are at sector %d", ErrNoGPT, backup.entriesLBA)
		}
		g.BackupLBA, g.BackupEntriesLBA = h.alternate, backup.entriesLBA
	}

	entries := make([]byte, g.EntryBlocks*uint64(bs))
	if _, err := dev.ReadAt(entries, int64(h.entriesLBA)*int64(bs)); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoGPT, err)
	}
	entries = entries[:length]
	if crc32.ChecksumIEEE(entries) != h.entriesSum {
		return nil, fmt.Errorf("%w: the entries' checksum does not match", ErrNoGPT)
	}
	for i := 0; i < int(h.count); i++ {
		e := entries[i*int(h.entrySize) : (i+1)*int(h.entrySize)]
		p := Partition{
			Index: i,
			First: binary.LittleEndian.Uint64(e[32:40]),
			Last:  binary.LittleEndian.Uint64(e[40:48]),
		}
		copy(p.Type[:], e[0:16])
		copy(p.ID[:], e[16:32])
		if p.Type.IsZero() {
			continue
		}
		if p.First > p.Last || p.First < g.FirstUsable || p.Last > g.LastUsable {
			return nil, fmt.Errorf("%w: partition %d spans sectors %d to %d", ErrNoGPT, i+1, p.First, p.Last)
		}
		for _, q := range g.Partitions {
			if p.First <= q.Last && q.First <= p.Last {
				return nil, fmt.Errorf("%w: partitions %d and %d overlap", ErrNoGPT, q.Index+1, i+1)
			}
		}
		name := make([]uint16, 0, 36)
		for j := 56; j+1 < 128; j += 2 {
			c := binary.LittleEndian.Uint16(e[j : j+2])
			if c == 0 {
				break
			}
			name = append(name, c)
		}
		p.Name = string(utf16.Decode(name))
		g.Partitions = append(g.Partitions, p)
	}
	return g, nil
}

// FS is a file system, as far as its boot sector tells.
type FS string

// The file systems Sniff knows.
const (
	FSFAT32   FS = "FAT32"
	FSExFAT   FS = "exFAT"
	FSFAT16   FS = "FAT16"
	FSNTFS    FS = "NTFS"
	FSUnknown FS = ""
)

// Readable reports whether the cameras read the file system: they read
// FAT32 and exFAT.
func (f FS) Readable() bool { return f == FSFAT32 || f == FSExFAT }

// Sniff tells the file system from its boot sector, the first sector of a
// partition: by the name the boot sector gives, where the rest of it is
// what that file system writes there.
func Sniff(boot []byte) FS {
	if len(boot) < MBRSize || boot[510] != 0x55 || boot[511] != 0xAA {
		return FSUnknown
	}
	switch {
	case bytes.Equal(boot[3:11], []byte("EXFAT   ")):
		// Where FAT has its parameters, exFAT has zeros; its sectors
		// are of 512 to 4096 bytes (2 to the power of byte 108).
		if !bytes.Equal(boot[11:64], make([]byte, 53)) || boot[108] < 9 || boot[108] > 12 {
			return FSUnknown
		}
		return FSExFAT
	case bytes.Equal(boot[3:11], []byte("NTFS    ")):
		return FSNTFS
	case !fatParameters(boot):
		return FSUnknown
	case bytes.Equal(boot[82:90], []byte("FAT32   ")):
		return FSFAT32
	case bytes.Equal(boot[54:62], []byte("FAT16   ")):
		return FSFAT16
	}
	return FSUnknown
}

// fatParameters reports whether a boot sector has the parameters of a FAT
// file system: sectors of a size disks have, clusters of a power of two
// of them, reserved sectors, one or two FATs, and the media byte of a
// disk.
func fatParameters(boot []byte) bool {
	sector := binary.LittleEndian.Uint16(boot[11:13])
	cluster, reserved, fats, media := boot[13], binary.LittleEndian.Uint16(boot[14:16]), boot[16], boot[21]
	return (sector == 512 || sector == 1024 || sector == 2048 || sector == 4096) &&
		cluster != 0 && cluster&(cluster-1) == 0 &&
		reserved != 0 && (fats == 1 || fats == 2) && (media == 0xF0 || media >= 0xF8)
}

// Info is what Inspect finds on a card.
type Info struct {
	Scheme Scheme
	MBR    MBR
	// GPT is the card's GPT, when it has one.
	GPT *GPT
	// Data is the partition the camera is to read: the first entry of
	// an MBR, or the one FAT32 or exFAT partition of a GPT. FS is its
	// file system.
	Data Partition
	FS   FS
	// Ready is whether the camera can read the card as it is: it has an
	// MBR of its own. A GPT card is not, until AddMBR converts it.
	Ready bool
	// Leftover is whether a card with an MBR of its own still has the
	// header of a GPT behind it: a card that got its MBR entry and kept
	// its GPT, or a conversion that was cut short. The camera starts
	// from such a card, and was seen to call one damaged. AddMBR leaves
	// it as it is, as every card with an MBR.
	Leftover bool
}

// Inspect reads the partition tables of a card and finds the partition
// the camera is to read. It fails for a card that cannot be used, or
// converted, as it is: with ErrNoPartitionTable, ErrNoGPT, ErrHybrid,
// ErrInconsistent, ErrBootSector, ErrNoDataPartition or ErrLayout.
func Inspect(dev Device) (Info, error) {
	info, _, err := inspect(dev)
	return info, err
}

// NoDataPartitionError is ErrNoDataPartition, which says what the card
// has where the camera looks for a FAT32 or exFAT partition.
type NoDataPartitionError struct {
	// Found are the file systems the card has instead, as far as their
	// boot sectors tell.
	Found []FS
	// Why says more, or is "".
	Why string
}

func (e *NoDataPartitionError) Error() string {
	s := ErrNoDataPartition.Error()
	switch {
	case e.Why != "":
		s += " (" + e.Why + ")"
	case len(e.Found) > 0:
		names := make([]string, len(e.Found))
		for i, f := range e.Found {
			names[i] = string(f)
		}
		s += " (it has " + strings.Join(names, ", ") + ")"
	}
	return s
}

// Is makes the error ErrNoDataPartition to errors.Is.
func (e *NoDataPartitionError) Is(target error) bool { return target == ErrNoDataPartition }

// inspect is Inspect, which also returns the first sector as it is.
func inspect(dev Device) (Info, []byte, error) {
	var info Info
	bs := dev.BlockSize()
	if bs < MBRSize || bs%MBRSize != 0 {
		return info, nil, fmt.Errorf("partition: sectors of %d bytes", bs)
	}
	first := make([]byte, bs)
	if _, err := dev.ReadAt(first, 0); err != nil {
		return info, nil, fmt.Errorf("partition: reading the first sector: %w", err)
	}
	mbr, err := ParseMBR(first)
	if err != nil {
		return info, first, err
	}
	info.MBR, info.Scheme = mbr, mbr.Scheme()
	// A file system written straight to the card starts with a boot
	// sector, which ends as an MBR does.
	bootSector := Sniff(first) != FSUnknown

	boot := make([]byte, bs)
	sniff := func(p Partition) (FS, error) {
		if _, err := dev.ReadAt(boot, int64(p.First)*int64(bs)); err != nil {
			return FSUnknown, fmt.Errorf("partition: reading sector %d: %w", p.First, err)
		}
		return Sniff(boot), nil
	}
	var found []FS // the file systems the camera does not read

	switch info.Scheme {
	case SchemeEmpty:
		return info, first, ErrNoPartitionTable

	case SchemeHybrid:
		return info, first, ErrHybrid

	case SchemeMBR:
		if bootSector {
			return info, first, ErrNoPartitionTable
		}
		// The camera's own kind of card. Its boot loader reads the
		// first entry, whatever the others are.
		e := mbr.Entries[0]
		p := Partition{First: uint64(e.LBA), Last: uint64(e.LBA) + uint64(e.Sectors) - 1}
		if e.Type == TypeEmpty || e.Sectors == 0 || e.LBA == 0 || p.Last >= dev.Blocks() {
			return info, first, &NoDataPartitionError{Why: "the first entry of its MBR is not a partition of the card"}
		}
		fs, err := sniff(p)
		if err != nil {
			return info, first, err
		}
		if !fs.Readable() {
			if fs != FSUnknown {
				found = append(found, fs)
			}
			return info, first, &NoDataPartitionError{Found: found}
		}
		// What is left of a GPT behind the MBR is told, not refused: its
		// headers are where a GPT has them, outside the partition.
		for _, lba := range []uint64{1, dev.Blocks() - 1} {
			if lba >= p.First && lba <= p.Last {
				continue
			}
			if _, err := dev.ReadAt(boot, int64(lba)*int64(bs)); err != nil {
				return info, first, fmt.Errorf("partition: reading sector %d: %w", lba, err)
			}
			if bytes.Equal(boot[:8], []byte("EFI PART")) {
				info.Leftover = true
			}
		}
		info.Data, info.FS, info.Ready = p, fs, true
		return info, first, nil
	}

	// A GPT card, as the operating systems tell one: by its protective
	// entry, whatever else the first sector holds.
	gpt, err := ReadGPT(dev)
	if err != nil {
		if bootSector {
			return info, first, ErrNoPartitionTable
		}
		return info, first, err
	}
	info.GPT = gpt
	if bootSector {
		return info, first, ErrBootSector
	}
	// One protective entry, from sector 1: macOS takes a card with two
	// for an MBR card, and Linux shows no partitions of one whose entry
	// starts elsewhere.
	protective := 0
	for _, e := range mbr.Entries {
		if e.Type == TypeProtective {
			protective++
			if e.LBA != 1 {
				return info, first, ErrInconsistent
			}
		}
	}
	if protective != 1 {
		return info, first, ErrInconsistent
	}

	// Its one FAT32 or exFAT partition is the camera's; beside it there
	// may be the partitions Disk Utility and Windows add, which the MBR
	// will not name, and nothing else, so that there is nothing to guess.
	readable, others := 0, 0
	for _, p := range gpt.Partitions {
		switch p.Type {
		case EFISystem, MicrosoftReserved:
			continue
		case BasicData:
			fs, err := sniff(p)
			if err != nil {
				return info, first, err
			}
			if fs.Readable() {
				readable++
				info.Data, info.FS = p, fs
				continue
			}
			if fs != FSUnknown {
				found = append(found, fs)
			}
		}
		others++
	}
	switch {
	case readable == 0:
		info.Data, info.FS = Partition{}, FSUnknown
		return info, first, &NoDataPartitionError{Found: found}
	case readable > 1 || others > 0:
		return info, first, ErrLayout
	}
	return info, first, nil
}

// Entry returns the MBR entry of the camera's partition, in its 16 bytes,
// as it was found to work on a camera: bootable, which the boot loader
// goes by, with the cylinder, head and sector fields that say "use the
// LBA". Its type is that of the file system, as the cameras write it when
// they format a card: FAT32 addressed by LBA, or exFAT.
func Entry(data Partition, fs FS) ([]byte, error) {
	typ := byte(TypeFAT32LBA)
	switch fs {
	case FSFAT32:
	case FSExFAT:
		typ = TypeExFAT
	default:
		return nil, fmt.Errorf("partition: no MBR entry for the file system %q", string(fs))
	}
	// The GPT's own sectors come before any partition of a GPT card.
	if data.First < 2 || data.Last < data.First {
		return nil, fmt.Errorf("partition: a partition from sector %d to %d", data.First, data.Last)
	}
	if data.Last > 0xFFFFFFFF || data.Sectors() > 0xFFFFFFFF {
		return nil, ErrTooLarge
	}
	e := []byte{Bootable, 0xFE, 0xFF, 0xFF, typ, 0xFE, 0xFF, 0xFF, 0, 0, 0, 0, 0, 0, 0, 0}
	binary.LittleEndian.PutUint32(e[8:12], uint32(data.First))
	binary.LittleEndian.PutUint32(e[12:16], uint32(data.Sectors()))
	return e, nil
}

// Region is some sectors of a card: where they are, and what they hold.
type Region struct {
	// LBA is the first of the sectors.
	LBA  uint64
	Data []byte
}

// Options are how AddMBR is to work.
type Options struct {
	// Expect, when not zero, is the GUID of the partition the card was
	// seen to have: AddMBR fails with ErrChanged on another card.
	Expect GUID
	// Backup is called with the sectors AddMBR is about to replace, as
	// they are. AddMBR writes nothing when it fails.
	Backup func(regions []Region) error
}

// Result is what AddMBR did.
type Result struct {
	// Changed is whether the card was written: it is false for a card
	// that had an MBR of its own already.
	Changed bool
	Info    Info
}

// AddMBR turns a GPT card into an MBR card the camera reads, as the
// package says. A card that has an MBR of its own is left as it is.
//
// It writes twice. First it zeroes the backup of the GPT, at the end of
// the card, which leaves a GPT card computers still read. Then, in one
// write where the table is laid out as tables are, it replaces the first
// sector's four entries by the camera's one and zeroes the GPT's header
// and entries after it, so that a card pulled out in between does not
// keep both tables. The boot code and the disk signature of the first
// sector stay. It reads back what it wrote, and puts the old sectors back
// when that is not what it reads: where that fails too, the error wraps
// ErrNotRestored.
func AddMBR(dev Device, opts Options) (Result, error) {
	info, first, err := inspect(dev)
	res := Result{Info: info}
	if err != nil {
		return res, err
	}
	if info.GPT != nil && !opts.Expect.IsZero() && info.Data.ID != opts.Expect {
		return res, ErrChanged
	}
	if info.Ready {
		return res, nil
	}
	gpt, bs := info.GPT, uint64(dev.BlockSize())
	entry, err := Entry(info.Data, info.FS)
	if err != nil {
		return res, err
	}

	// What is written: the sectors of the two copies of the GPT, which
	// lie before and after every partition.
	head := Region{LBA: 0, Data: make([]byte, 2*bs)} // the MBR, and the header zeroed
	copy(head.Data, first)
	clear(head.Data[446:510])
	copy(head.Data[446:462], entry)
	writes := []Region{head}
	if gpt.EntriesLBA == 2 {
		// The entries follow the header, as tools lay a table out:
		// all of it is one write.
		writes[0].Data = append(writes[0].Data, make([]byte, gpt.EntryBlocks*bs)...)
	} else {
		writes = append(writes, Region{LBA: gpt.EntriesLBA, Data: make([]byte, gpt.EntryBlocks*bs)})
	}
	if gpt.BackupLBA != 0 {
		// The backup goes first.
		tail := Region{LBA: gpt.BackupEntriesLBA, Data: make([]byte, (gpt.BackupLBA+1-gpt.BackupEntriesLBA)*bs)}
		writes = append([]Region{tail}, writes...)
	}
	// Never a sector of the partition, whatever the tables said.
	for _, w := range writes {
		last := w.LBA + uint64(len(w.Data))/bs - 1
		if last >= dev.Blocks() || (w.LBA <= info.Data.Last && info.Data.First <= last) {
			return res, fmt.Errorf("partition: sectors %d to %d are not the partition table's", w.LBA, last)
		}
	}

	// The sectors as they are, to keep and to put back.
	old := make([]Region, len(writes))
	for i, w := range writes {
		old[i] = Region{LBA: w.LBA, Data: make([]byte, len(w.Data))}
		if _, err := dev.ReadAt(old[i].Data, int64(w.LBA*bs)); err != nil {
			return res, fmt.Errorf("partition: reading sector %d: %w", w.LBA, err)
		}
	}
	if opts.Backup != nil {
		if err := opts.Backup(old); err != nil {
			return res, fmt.Errorf("partition: keeping a copy of the partition tables: %w", err)
		}
	}

	for i, w := range writes {
		if err := writeAndCheck(dev, w); err != nil {
			// Put back what was written so far, the last write first;
			// sectors that hold what they held need nothing.
			for j := i; j >= 0; j-- {
				now := make([]byte, len(old[j].Data))
				if _, rerr := dev.ReadAt(now, int64(old[j].LBA*bs)); rerr == nil && bytes.Equal(now, old[j].Data) {
					continue
				}
				if restore := writeAndCheck(dev, old[j]); restore != nil {
					return res, fmt.Errorf("%w: writing sector %d failed (%v), and so did putting sector %d back (%v)",
						ErrNotRestored, w.LBA, err, old[j].LBA, restore)
				}
			}
			return res, fmt.Errorf("partition: writing sector %d, the card is as it was: %w", w.LBA, err)
		}
	}
	after, err := Inspect(dev)
	if err != nil {
		return res, fmt.Errorf("partition: the card after writing: %w", err)
	}
	if !after.Ready || after.Leftover || after.Data.First != info.Data.First || after.Data.Last != info.Data.Last || after.FS != info.FS {
		return res, errors.New("partition: the card is not as it was meant to be after writing")
	}
	res.Changed, res.Info = true, after
	return res, nil
}

// writeAndCheck writes some sectors and reads them back.
func writeAndCheck(dev Device, r Region) error {
	off := int64(r.LBA) * int64(dev.BlockSize())
	if _, err := dev.WriteAt(r.Data, off); err != nil {
		return err
	}
	if err := dev.Sync(); err != nil {
		return err
	}
	back := make([]byte, len(r.Data))
	if _, err := dev.ReadAt(back, off); err != nil {
		return err
	}
	if !bytes.Equal(back, r.Data) {
		return errors.New("the card did not keep what was written")
	}
	return nil
}
