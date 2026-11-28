package partition

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

// memDevice is a card in memory: the sectors that were written, zeros
// elsewhere.
type memDevice struct {
	bs      int
	blocks  uint64
	sectors map[uint64][]byte
	// written lists the sectors that were written, in order.
	written []uint64
	// corrupt makes the device keep something else than what the next
	// writes say, that many times; -1 for all.
	corrupt int
	// refuse makes every write fail.
	refuse bool
}

func newDevice(bs int, blocks uint64) *memDevice {
	return &memDevice{bs: bs, blocks: blocks, sectors: map[uint64][]byte{}}
}

func (d *memDevice) BlockSize() int { return d.bs }
func (d *memDevice) Blocks() uint64 { return d.blocks }
func (d *memDevice) Sync() error    { return nil }

func (d *memDevice) ReadAt(p []byte, off int64) (int, error) {
	if off%int64(d.bs) != 0 || len(p)%d.bs != 0 {
		return 0, errors.New("unaligned read")
	}
	for i := 0; i < len(p); i += d.bs {
		lba := uint64(off)/uint64(d.bs) + uint64(i/d.bs)
		if lba >= d.blocks {
			return i, io.EOF
		}
		if s, ok := d.sectors[lba]; ok {
			copy(p[i:i+d.bs], s)
		} else {
			clear(p[i : i+d.bs])
		}
	}
	return len(p), nil
}

func (d *memDevice) WriteAt(p []byte, off int64) (int, error) {
	if off%int64(d.bs) != 0 || len(p)%d.bs != 0 {
		return 0, errors.New("unaligned write")
	}
	if d.refuse {
		return 0, errors.New("write refused")
	}
	bad := d.corrupt != 0
	if d.corrupt > 0 {
		d.corrupt--
	}
	for i := 0; i < len(p); i += d.bs {
		lba := uint64(off)/uint64(d.bs) + uint64(i/d.bs)
		if lba >= d.blocks {
			return i, io.ErrShortWrite
		}
		s := append([]byte{}, p[i:i+d.bs]...)
		if bad {
			s[0] ^= 0xFF
		}
		d.sectors[lba] = s
		d.written = append(d.written, lba)
	}
	return len(p), nil
}

// load puts bytes at the start of the device.
func (d *memDevice) load(data []byte) {
	for i := 0; i+d.bs <= len(data); i += d.bs {
		d.sectors[uint64(i/d.bs)] = append([]byte{}, data[i:i+d.bs]...)
	}
}

func (d *memDevice) sector(lba uint64) []byte {
	b := make([]byte, d.bs)
	d.ReadAt(b, int64(lba)*int64(d.bs))
	return b
}

// snapshot is what the device holds, sector by sector, zeros left out.
func (d *memDevice) snapshot() map[uint64]string {
	held := map[uint64]string{}
	zero := make([]byte, d.bs)
	for lba, s := range d.sectors {
		if !bytes.Equal(s, zero) {
			held[lba] = string(s)
		}
	}
	return held
}

// fixture reads the first sectors of a disk image that hdiutil made.
func fixture(t *testing.T, name string, blocks uint64) *memDevice {
	t.Helper()
	f, err := os.Open("testdata/" + name + ".img.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	d := newDevice(512, blocks)
	d.load(data)
	if bytes.Equal(d.sector(1)[:8], []byte("EFI PART")) {
		d.sectors[blocks-1] = backupHeader(d.sector(1), blocks-1, 32)
	}
	return d
}

// backupHeader is the header a GPT keeps in its last sector: the primary
// one, which says where it is, where the other is, and where its own copy
// of the entries starts.
func backupHeader(primary []byte, lba, entryBlocks uint64) []byte {
	h := append([]byte{}, primary...)
	binary.LittleEndian.PutUint64(h[24:32], lba)
	binary.LittleEndian.PutUint64(h[32:40], 1)
	binary.LittleEndian.PutUint64(h[72:80], lba-entryBlocks)
	size := binary.LittleEndian.Uint32(h[12:16])
	clear(h[16:20])
	binary.LittleEndian.PutUint32(h[16:20], crc32.ChecksumIEEE(h[:size]))
	return h
}

type gptPart struct {
	typ         GUID
	first, last uint64
	name        string
	boot        FS
}

// bootSector is the first sector of a file system, as far as Sniff reads.
func bootSector(fs FS, bs int) []byte {
	b := make([]byte, bs)
	b[510], b[511] = 0x55, 0xAA
	fat := func() {
		copy(b[3:], "MSDOS5.0")
		binary.LittleEndian.PutUint16(b[11:13], uint16(bs)) // bytes in a sector
		b[13] = 8                                           // sectors in a cluster
		binary.LittleEndian.PutUint16(b[14:16], 32)         // reserved sectors
		b[16] = 2                                           // FATs
		b[21] = 0xF8                                        // media
	}
	switch fs {
	case FSExFAT:
		copy(b[3:], "EXFAT   ")
		b[108], b[109] = 9, 3 // sectors of 512 bytes, clusters of 8
		if bs == 4096 {
			b[108] = 12
		}
	case FSNTFS:
		copy(b[3:], "NTFS    ")
	case FSFAT32:
		fat()
		copy(b[82:], "FAT32   ")
	case FSFAT16:
		fat()
		copy(b[54:], "FAT16   ")
	default:
		b[510], b[511] = 0, 0
	}
	return b
}

// putEntry writes an MBR entry, of any type, into its 16 bytes.
func putEntry(b []byte, status, typ byte, first, count uint32) {
	copy(b, []byte{status, 0xFE, 0xFF, 0xFF, typ, 0xFE, 0xFF, 0xFF})
	binary.LittleEndian.PutUint32(b[8:12], first)
	binary.LittleEndian.PutUint32(b[12:16], count)
}

// gptDisk makes a card with a protective MBR and a GPT of the partitions,
// its entries at sector 2 and its backup at the end, as tools make one.
func gptDisk(bs int, blocks uint64, parts ...gptPart) *memDevice {
	return gptDiskAt(bs, blocks, 2, parts...)
}

// gptDiskAt is gptDisk with the entries where the caller wants them.
func gptDiskAt(bs int, blocks, entriesLBA uint64, parts ...gptPart) *memDevice {
	d := newDevice(bs, blocks)
	mbr := make([]byte, bs)
	size := blocks - 1
	if size > 0xFFFFFFFF {
		size = 0xFFFFFFFF
	}
	putEntry(mbr[446:462], 0x00, TypeProtective, 1, uint32(size))
	mbr[510], mbr[511] = 0x55, 0xAA
	d.sectors[0] = mbr

	const count, entrySize = 128, 128
	entries := make([]byte, count*entrySize)
	for i, p := range parts {
		e := entries[i*entrySize:]
		copy(e[0:16], p.typ[:])
		id := GUID{0xA0, byte(i + 1), 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
		copy(e[16:32], id[:])
		binary.LittleEndian.PutUint64(e[32:40], p.first)
		binary.LittleEndian.PutUint64(e[40:48], p.last)
		for j, c := range utf16.Encode([]rune(p.name)) {
			binary.LittleEndian.PutUint16(e[56+2*j:], c)
		}
		if p.boot != "none" {
			d.sectors[p.first] = bootSector(p.boot, bs)
		}
	}
	entryBlocks := uint64((len(entries) + bs - 1) / bs)
	padded := make([]byte, entryBlocks*uint64(bs))
	copy(padded, entries)
	for i := uint64(0); i < entryBlocks; i++ {
		// The primary entries, and their backup before the last sector.
		d.sectors[entriesLBA+i] = padded[i*uint64(bs) : (i+1)*uint64(bs)]
		d.sectors[blocks-1-entryBlocks+i] = padded[i*uint64(bs) : (i+1)*uint64(bs)]
	}

	h := make([]byte, bs)
	copy(h[0:8], "EFI PART")
	binary.LittleEndian.PutUint32(h[8:12], 0x00010000)
	binary.LittleEndian.PutUint32(h[12:16], 92)
	binary.LittleEndian.PutUint64(h[24:32], 1)
	binary.LittleEndian.PutUint64(h[32:40], blocks-1)
	binary.LittleEndian.PutUint64(h[40:48], entriesLBA+entryBlocks)
	binary.LittleEndian.PutUint64(h[48:56], blocks-2-entryBlocks)
	copy(h[56:72], []byte{0x24, 0xAD, 0x20, 0xB5, 0xE8, 0x3D, 0xD6, 0x4B, 1, 2, 3, 4, 5, 6, 7, 8})
	binary.LittleEndian.PutUint64(h[72:80], entriesLBA)
	binary.LittleEndian.PutUint32(h[80:84], count)
	binary.LittleEndian.PutUint32(h[84:88], entrySize)
	binary.LittleEndian.PutUint32(h[88:92], crc32.ChecksumIEEE(entries))
	binary.LittleEndian.PutUint32(h[16:20], crc32.ChecksumIEEE(h[:92]))
	d.sectors[1] = h
	d.sectors[blocks-1] = backupHeader(h, blocks-1, entryBlocks)
	return d
}

// A card of 200 000 sectors with one FAT32 partition, as the tests that
// follow convert it.
const cardBlocks = 200_000

var fat32 = gptPart{typ: BasicData, first: 2048, last: 190_000, name: "NIKON", boot: FSFAT32}

func TestGUID(t *testing.T) {
	const text = "EBD0A0A2-B9E5-4433-87C0-68B6B72699C7"
	g := MustGUID(text)
	want := GUID{0xA2, 0xA0, 0xD0, 0xEB, 0xE5, 0xB9, 0x33, 0x44, 0x87, 0xC0, 0x68, 0xB6, 0xB7, 0x26, 0x99, 0xC7}
	if g != want {
		t.Errorf("on disk % X, want % X", g[:], want[:])
	}
	if g.String() != text {
		t.Errorf("String = %s, want %s", g, text)
	}
	if _, err := ParseGUID("EBD0A0A2-B9E5-4433-87C0-68B6B72699"); err == nil {
		t.Error("a short GUID parsed")
	}
	if lower, _ := ParseGUID("ebd0a0a2-b9e5-4433-87c0-68b6b72699c7"); lower != g {
		t.Error("lower case differs")
	}
}

// The conversion, as it was found to work on a camera: one bootable FAT32
// entry in the MBR, and no GPT left.
func TestConvert(t *testing.T) {
	d := gptDisk(512, cardBlocks, fat32)
	// Boot code, a disk signature and the two bytes after it: all stay.
	for i := 0; i < 446; i++ {
		d.sectors[0][i] = byte(i*7 + 1)
	}
	d.sectors[0][0] = 0 // not the jump of a boot sector
	before := d.sector(0)
	held := d.snapshot()

	info, err := Inspect(d)
	if err != nil || info.Scheme != SchemeProtective || info.Ready || info.Data.Name != "NIKON" || info.FS != FSFAT32 {
		t.Fatalf("before: %+v, %v", info, err)
	}

	var kept []Region
	res, err := AddMBR(d, Options{Expect: info.Data.ID, Backup: func(r []Region) error { kept = r; return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed || res.Info.Scheme != SchemeMBR || !res.Info.Ready || res.Info.GPT != nil || res.Info.Leftover ||
		res.Info.Data.First != 2048 || res.Info.Data.Last != 190_000 || res.Info.FS != FSFAT32 {
		t.Fatalf("after: %+v", res.Info)
	}

	after := d.sector(0)
	wantEntries := make([]byte, 64)
	copy(wantEntries, []byte{
		0x80, 0xFE, 0xFF, 0xFF, 0x0C, 0xFE, 0xFF, 0xFF, // bootable, FAT32 by LBA
		0x00, 0x08, 0x00, 0x00, // from sector 2048
		0x31, 0xDE, 0x02, 0x00, // 187 953 sectors
	})
	if !bytes.Equal(after[446:510], wantEntries) {
		t.Errorf("entries\n got % X\nwant % X", after[446:510], wantEntries)
	}
	if !bytes.Equal(after[:446], before[:446]) || after[510] != 0x55 || after[511] != 0xAA {
		t.Error("the boot code, the disk signature or the MBR's signature changed")
	}

	// Nothing of the GPT is left, at either end of the card.
	zero := make([]byte, 512)
	for lba := uint64(1); lba <= 33; lba++ {
		if !bytes.Equal(d.sector(lba), zero) {
			t.Errorf("sector %d of the GPT is not zeroed", lba)
		}
	}
	for lba := uint64(cardBlocks - 33); lba < cardBlocks; lba++ {
		if !bytes.Equal(d.sector(lba), zero) {
			t.Errorf("sector %d of the backup GPT is not zeroed", lba)
		}
	}
	// Nothing else changed: the file system is where it was.
	now := d.snapshot()
	for lba, s := range held {
		table := lba <= 33 || lba >= cardBlocks-33
		if !table && now[lba] != s {
			t.Errorf("sector %d changed", lba)
		}
	}
	for _, lba := range d.written {
		if lba > 33 && lba < cardBlocks-33 {
			t.Errorf("sector %d was written", lba)
		}
	}
	// The backup goes first, so that the card is never without a table
	// computers read; then the MBR and the GPT before the partition, in
	// one write.
	if len(d.written) != 33+34 || d.written[0] != cardBlocks-33 || d.written[33] != 0 || d.written[66] != 33 {
		t.Errorf("sectors written: %v", d.written)
	}
	// What was kept is what was there.
	if len(kept) != 2 || kept[0].LBA != cardBlocks-33 || kept[1].LBA != 0 || len(kept[1].Data) != 34*512 ||
		!bytes.Equal(kept[1].Data[:512], before) || string(kept[1].Data[512:520]) != "EFI PART" {
		t.Errorf("kept regions: %d", len(kept))
	}

	// Again: the card has its MBR, and is left alone.
	written := len(d.written)
	res, err = AddMBR(d, Options{Backup: func([]Region) error { t.Error("backup of a card left alone"); return nil }})
	if err != nil || res.Changed || len(d.written) != written {
		t.Errorf("second time: changed %v, %d more writes, %v", res.Changed, len(d.written)-written, err)
	}
}

// A card formatted as exFAT, as the cameras format the larger ones, is
// converted as one with FAT32 is: its entry is of the type exFAT has.
func TestConvertExFAT(t *testing.T) {
	d := gptDisk(512, cardBlocks, gptPart{typ: BasicData, first: 2048, last: 190_000, name: "NIKON", boot: FSExFAT})
	boot := d.sector(2048)
	res, err := AddMBR(d, Options{})
	if err != nil || !res.Changed || !res.Info.Ready || res.Info.FS != FSExFAT {
		t.Fatalf("%+v, %v", res.Info, err)
	}
	want := make([]byte, 64)
	copy(want, []byte{
		0x80, 0xFE, 0xFF, 0xFF, 0x07, 0xFE, 0xFF, 0xFF, // bootable, exFAT
		0x00, 0x08, 0x00, 0x00, // from sector 2048
		0x31, 0xDE, 0x02, 0x00, // 187 953 sectors
	})
	if got := d.sector(0)[446:510]; !bytes.Equal(got, want) {
		t.Errorf("entries\n got % X\nwant % X", got, want)
	}
	zero := make([]byte, 512)
	if !bytes.Equal(d.sector(1), zero) || !bytes.Equal(d.sector(cardBlocks-1), zero) {
		t.Error("a header of the GPT is left")
	}
	if !bytes.Equal(d.sector(2048), boot) {
		t.Error("the file system's boot sector changed")
	}
}

// A card as Disk Utility partitions larger ones: an EFI system partition,
// then the data. The MBR names the data alone.
func TestConvertEFIThenData(t *testing.T) {
	const blocks = 250_000_000 // 128 GB
	d := gptDisk(512, blocks,
		gptPart{typ: EFISystem, first: 40, last: 409639, name: "EFI System Partition", boot: FSFAT32},
		gptPart{typ: BasicData, first: 411648, last: blocks - 2048, name: "NIKON", boot: FSFAT32},
	)
	efi := d.sector(40)
	if _, err := AddMBR(d, Options{}); err != nil {
		t.Fatal(err)
	}
	m, err := ParseMBR(d.sector(0))
	if err != nil {
		t.Fatal(err)
	}
	want := MBREntry{Status: Bootable, Type: TypeFAT32LBA, First: [3]byte{0xFE, 0xFF, 0xFF}, Last: [3]byte{0xFE, 0xFF, 0xFF},
		LBA: 411648, Sectors: blocks - 2048 - 411648 + 1}
	if m.Entries[0] != want {
		t.Errorf("entry %+v, want %+v", m.Entries[0], want)
	}
	if m.Entries[1] != (MBREntry{}) || m.Entries[2] != (MBREntry{}) || m.Entries[3] != (MBREntry{}) {
		t.Errorf("entries 2 to 4: %+v", m.Entries[1:])
	}
	if !bytes.Equal(d.sector(40), efi) {
		t.Error("the EFI partition was written")
	}
	// What Windows puts first is no other partition either.
	d = gptDisk(512, 4_000_000,
		gptPart{typ: MicrosoftReserved, first: 34, last: 32_767, name: "Microsoft reserved partition", boot: "none"},
		gptPart{typ: BasicData, first: 32_768, last: 3_900_000, name: "data", boot: FSFAT32},
	)
	if res, err := AddMBR(d, Options{}); err != nil || res.Info.Data.First != 32_768 {
		t.Errorf("reserved and data: %+v, %v", res.Info.Data, err)
	}
}

// A table whose entries are not right after its header is written in two
// writes rather than one.
func TestConvertEntriesElsewhere(t *testing.T) {
	d := gptDiskAt(512, cardBlocks, 100, fat32)
	if _, err := AddMBR(d, Options{}); err != nil {
		t.Fatal(err)
	}
	zero := make([]byte, 512)
	for _, lba := range []uint64{1, 100, 131, cardBlocks - 33, cardBlocks - 1} {
		if !bytes.Equal(d.sector(lba), zero) {
			t.Errorf("sector %d is not zeroed", lba)
		}
	}
	for _, lba := range d.written {
		if lba > 1 && lba < 100 || lba > 131 && lba < cardBlocks-33 {
			t.Errorf("sector %d was written", lba)
		}
	}
}

// Cards with sectors of 4096 bytes: the GPT is at byte 4096, and the MBR
// is the first 512 bytes of the first sector, whose rest stays.
func TestSectorsOf4096(t *testing.T) {
	d := gptDisk(4096, 1_000_000, gptPart{typ: BasicData, first: 256, last: 999_000, name: "4Kn", boot: FSFAT32})
	copy(d.sectors[0][MBRSize:], bytes.Repeat([]byte{0xC3}, 4096-MBRSize))
	res, err := AddMBR(d, Options{})
	if err != nil {
		t.Fatal(err)
	}
	first := d.sector(0)
	m, _ := ParseMBR(first)
	if !res.Changed || m.Entries[0].LBA != 256 || m.Entries[0].Sectors != 999_000-256+1 || m.Entries[0].Status != Bootable {
		t.Errorf("entry %+v", m.Entries[0])
	}
	if !bytes.Equal(first[MBRSize:], bytes.Repeat([]byte{0xC3}, 4096-MBRSize)) {
		t.Error("the rest of the first sector changed")
	}
	if !bytes.Equal(d.sector(1), make([]byte, 4096)) {
		t.Error("the GPT header is not zeroed")
	}
}

// The images hdiutil makes, as Disk Utility formats cards.
func TestFixtures(t *testing.T) {
	// A GPT with an exFAT partition: read right, and converted.
	d := fixture(t, "hdiutil-gpt-exfat", 614400)
	gpt, err := ReadGPT(d)
	if err != nil {
		t.Fatal(err)
	}
	if got := gpt.DiskID.String(); got != "B520AD24-3DE8-4BD6-954C-DB457E1EAC63" {
		t.Errorf("disk GUID %s", got)
	}
	if len(gpt.Partitions) != 1 {
		t.Fatalf("partitions: %+v", gpt.Partitions)
	}
	p := gpt.Partitions[0]
	if p.Type != BasicData || p.First != 2048 || p.Last != 612351 || p.Name != "disk image" ||
		p.ID.String() != "D03690C0-A9A9-41E3-95C5-4EE82E545C0A" {
		t.Errorf("partition %+v (%s)", p, p.ID)
	}
	if gpt.EntriesLBA != 2 || gpt.EntryBlocks != 32 || gpt.BackupLBA != 614399 || gpt.BackupEntriesLBA != 614367 {
		t.Errorf("the table itself: %+v", gpt)
	}
	info, err := Inspect(d)
	if err != nil || info.Ready || info.FS != FSExFAT || info.Data.ID != p.ID {
		t.Errorf("GPT and exFAT: %+v, %v", info, err)
	}
	res, err := AddMBR(d, Options{Expect: p.ID})
	if err != nil || !res.Changed || !res.Info.Ready || res.Info.FS != FSExFAT {
		t.Fatalf("AddMBR of GPT and exFAT: %+v, %v", res.Info, err)
	}
	m, err := ParseMBR(d.sector(0))
	if err != nil {
		t.Fatal(err)
	}
	wantEntry := MBREntry{Status: Bootable, Type: TypeExFAT, First: [3]byte{0xFE, 0xFF, 0xFF}, Last: [3]byte{0xFE, 0xFF, 0xFF},
		LBA: 2048, Sectors: 612351 - 2048 + 1}
	if m.Entries[0] != wantEntry || m.Scheme() != SchemeMBR {
		t.Errorf("entry %+v, want %+v", m.Entries[0], wantEntry)
	}
	if !bytes.Equal(d.sector(1), make([]byte, 512)) || !bytes.Equal(d.sector(614399), make([]byte, 512)) {
		t.Error("a header of the GPT is left")
	}

	// An MBR with a FAT32 partition, and one with exFAT: the camera's own
	// kinds of card.
	d = fixture(t, "hdiutil-mbr-fat32", 131072)
	info, err = Inspect(d)
	if err != nil || info.Scheme != SchemeMBR || !info.Ready || info.GPT != nil || info.Data.First != 1 || info.Data.Last != 131071 || info.FS != FSFAT32 {
		t.Errorf("MBR and FAT32: %+v, %v", info, err)
	}
	if res, err := AddMBR(d, Options{}); err != nil || res.Changed || len(d.written) != 0 {
		t.Errorf("AddMBR of an MBR card: changed %v, %d sectors written, %v", res.Changed, len(d.written), err)
	}
	d = fixture(t, "hdiutil-mbr-exfat", 131072)
	info, err = Inspect(d)
	if err != nil || info.Scheme != SchemeMBR || !info.Ready || info.FS != FSExFAT {
		t.Errorf("MBR and exFAT: %+v, %v", info, err)
	}
	if res, err := AddMBR(d, Options{}); err != nil || res.Changed || len(d.written) != 0 {
		t.Errorf("AddMBR of an MBR card with exFAT: changed %v, %d sectors written, %v", res.Changed, len(d.written), err)
	}

	for name, want := range map[string]error{
		"hdiutil-none-exfat": ErrNoPartitionTable, // a file system written straight to the card
		"hdiutil-gpt-hfs":    ErrNoDataPartition,  // a Mac file system
	} {
		d := fixture(t, name, 131072)
		if _, err := Inspect(d); !errors.Is(err, want) {
			t.Errorf("%s: Inspect: %v, want %v", name, err, want)
		}
		if _, err := AddMBR(d, Options{}); !errors.Is(err, want) || len(d.written) != 0 {
			t.Errorf("%s: AddMBR: %v, %d sectors written", name, err, len(d.written))
		}
	}
	// A blank card.
	if _, err := Inspect(newDevice(512, 1000)); !errors.Is(err, ErrNoPartitionTable) {
		t.Errorf("blank: %v", err)
	}
}

// Cards the app does not convert: nothing is written to any of them.
func TestRefusals(t *testing.T) {
	hfs := MustGUID("48465300-0000-11AA-AA11-00306543ECAC")
	for name, c := range map[string]struct {
		card func() *memDevice
		opts Options
		want error
	}{
		"another card than the one that was checked": {
			card: func() *memDevice { return gptDisk(512, cardBlocks, fat32) },
			opts: Options{Expect: GUID{1, 2, 3}}, want: ErrChanged,
		},
		"the header's checksum": {
			card: func() *memDevice { d := gptDisk(512, cardBlocks, fat32); d.sectors[1][40] ^= 1; return d },
			want: ErrNoGPT,
		},
		"the entries' checksum": {
			card: func() *memDevice { d := gptDisk(512, cardBlocks, fat32); d.sectors[2][32] ^= 1; return d },
			want: ErrNoGPT,
		},
		"a damaged backup header": {
			card: func() *memDevice { d := gptDisk(512, cardBlocks, fat32); d.sectors[cardBlocks-1][60] ^= 1; return d },
			want: ErrNoGPT,
		},
		"a table made for a card of another size": {
			card: func() *memDevice { d := gptDisk(512, cardBlocks, fat32); d.blocks += 100; return d },
			want: ErrNoGPT,
		},
		"a partition past the card": {
			card: func() *memDevice { d := gptDisk(512, cardBlocks, fat32); d.blocks = 150_000; return d },
			want: ErrNoGPT,
		},
		"overlapping partitions": {
			card: func() *memDevice {
				return gptDisk(512, cardBlocks, fat32, gptPart{typ: EFISystem, first: 100_000, last: 195_000, name: "over", boot: FSFAT32})
			},
			want: ErrNoGPT,
		},
		"no GPT behind the protective entry": {
			card: func() *memDevice { d := gptDisk(512, cardBlocks, fat32); delete(d.sectors, 1); return d },
			want: ErrNoGPT,
		},
		"a protective entry that does not start at sector 1": {
			card: func() *memDevice {
				d := gptDisk(512, cardBlocks, fat32)
				putEntry(d.sectors[0][446:462], 0, TypeProtective, 2, cardBlocks-2)
				return d
			},
			want: ErrInconsistent,
		},
		"two protective entries": {
			card: func() *memDevice {
				d := gptDisk(512, cardBlocks, fat32)
				putEntry(d.sectors[0][462:478], 0, TypeProtective, 1, 100)
				return d
			},
			want: ErrInconsistent,
		},
		"a backup whose entries are not right before its header": {
			card: func() *memDevice {
				// Room after the last usable sector for the entries
				// to be anywhere, and a backup that has them a
				// hundred sectors before its header.
				d := gptDisk(512, cardBlocks, fat32)
				h := d.sectors[1]
				binary.LittleEndian.PutUint64(h[48:56], 195_000)
				clear(h[16:20])
				binary.LittleEndian.PutUint32(h[16:20], crc32.ChecksumIEEE(h[:92]))
				d.sectors[cardBlocks-1] = backupHeader(h, cardBlocks-1, 100)
				return d
			},
			want: ErrNoGPT,
		},
		"a hybrid MBR, with a protective entry beside the partition's": {
			card: func() *memDevice {
				d := gptDisk(512, cardBlocks, fat32)
				putEntry(d.sectors[0][446:462], 0, TypeFAT32LBA, 2048, 190_000-2048+1)
				putEntry(d.sectors[0][462:478], 0, TypeProtective, 1, 2047)
				return d
			},
			want: ErrHybrid,
		},
		"an old boot sector in the first sector": {
			card: func() *memDevice {
				d := gptDisk(512, cardBlocks, fat32)
				copy(d.sectors[0][:446], bootSector(FSFAT32, 512)[:446])
				return d
			},
			want: ErrBootSector,
		},
		"a file system written straight to the card": {
			card: func() *memDevice { d := newDevice(512, cardBlocks); d.sectors[0] = bootSector(FSFAT32, 512); return d },
			want: ErrNoPartitionTable,
		},
		"NTFS, which the cameras do not read": {
			card: func() *memDevice {
				return gptDisk(512, cardBlocks, gptPart{typ: BasicData, first: 2048, last: 190_000, name: "x", boot: FSNTFS})
			},
			want: ErrNoDataPartition,
		},
		"a partition without a file system": {
			card: func() *memDevice {
				return gptDisk(512, cardBlocks, gptPart{typ: BasicData, first: 2048, last: 190_000, name: "x", boot: "none"})
			},
			want: ErrNoDataPartition,
		},
		"FAT32 and exFAT": {
			card: func() *memDevice {
				return gptDisk(512, cardBlocks,
					gptPart{typ: BasicData, first: 2048, last: 90_000, name: "a", boot: FSFAT32},
					gptPart{typ: BasicData, first: 92_160, last: 190_000, name: "b", boot: FSExFAT})
			},
			want: ErrLayout,
		},
		"FAT16": {
			card: func() *memDevice {
				return gptDisk(512, cardBlocks, gptPart{typ: BasicData, first: 2048, last: 190_000, name: "x", boot: FSFAT16})
			},
			want: ErrNoDataPartition,
		},
		"two FAT32 partitions": {
			card: func() *memDevice {
				return gptDisk(512, cardBlocks,
					gptPart{typ: BasicData, first: 2048, last: 90_000, name: "a", boot: FSFAT32},
					gptPart{typ: BasicData, first: 92_160, last: 190_000, name: "b", boot: FSFAT32})
			},
			want: ErrLayout,
		},
		"FAT32 and NTFS": {
			card: func() *memDevice {
				return gptDisk(512, cardBlocks,
					gptPart{typ: BasicData, first: 2048, last: 90_000, name: "a", boot: FSFAT32},
					gptPart{typ: BasicData, first: 92_160, last: 190_000, name: "b", boot: FSNTFS})
			},
			want: ErrLayout,
		},
		"FAT32 and a Mac partition": {
			card: func() *memDevice {
				return gptDisk(512, cardBlocks,
					gptPart{typ: BasicData, first: 2048, last: 90_000, name: "a", boot: FSFAT32},
					gptPart{typ: hfs, first: 92_160, last: 190_000, name: "b", boot: "none"})
			},
			want: ErrLayout,
		},
		"a partition past what an MBR addresses": {
			card: func() *memDevice {
				const blocks = 1 << 33 // 4 TiB
				return gptDisk(512, blocks, gptPart{typ: BasicData, first: 2048, last: blocks - 4096, name: "huge", boot: FSFAT32})
			},
			want: ErrTooLarge,
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := c.card()
			held := d.snapshot()
			_, err := AddMBR(d, c.opts)
			if !errors.Is(err, c.want) {
				t.Errorf("%v, want %v", err, c.want)
			}
			if len(d.written) != 0 || !maps.Equal(d.snapshot(), held) {
				t.Errorf("%d sectors were written", len(d.written))
			}
		})
	}

	t.Run("the copy cannot be kept", func(t *testing.T) {
		d := gptDisk(512, cardBlocks, fat32)
		_, err := AddMBR(d, Options{Backup: func([]Region) error { return errors.New("disk full") }})
		if err == nil || len(d.written) != 0 {
			t.Errorf("%v, %d sectors written", err, len(d.written))
		}
	})
}

// A conversion that was interrupted after its first write left a GPT card
// without its backup: the next one finishes it.
func TestConvertAgainAfterInterruption(t *testing.T) {
	d := gptDisk(512, cardBlocks, fat32)
	for lba := uint64(cardBlocks - 33); lba < cardBlocks; lba++ {
		delete(d.sectors, lba)
	}
	info, err := Inspect(d)
	if err != nil || info.Ready || info.GPT.BackupLBA != 0 {
		t.Fatalf("a GPT card without its backup: %+v, %v", info, err)
	}
	res, err := AddMBR(d, Options{})
	if err != nil || !res.Changed || !res.Info.Ready {
		t.Fatalf("%+v, %v", res, err)
	}
	if !slices.Equal(d.written[:2], []uint64{0, 1}) || len(d.written) != 34 {
		t.Errorf("sectors written: %v", d.written)
	}
}

// A card that does not keep what is written gets its old sectors back.
func TestWritesThatFail(t *testing.T) {
	t.Run("the first write, of the backup", func(t *testing.T) {
		d := gptDisk(512, cardBlocks, fat32)
		held := d.snapshot()
		d.corrupt = 1
		_, err := AddMBR(d, Options{})
		if err == nil || errors.Is(err, ErrNotRestored) {
			t.Fatalf("error %v", err)
		}
		if !maps.Equal(d.snapshot(), held) {
			t.Error("the card is not as it was")
		}
	})

	t.Run("the write of the MBR, after the backup was zeroed", func(t *testing.T) {
		d := &spoilSecond{memDevice: gptDisk(512, cardBlocks, fat32)}
		held := d.snapshot()
		_, err := AddMBR(d, Options{})
		if err == nil || errors.Is(err, ErrNotRestored) {
			t.Fatalf("error %v", err)
		}
		if !maps.Equal(d.snapshot(), held) {
			t.Error("the card is not as it was: both writes are to be put back")
		}
		if info, err := Inspect(d); err != nil || info.Scheme != SchemeProtective || info.GPT.BackupLBA == 0 {
			t.Errorf("the card after: %+v, %v", info, err)
		}
	})

	t.Run("nothing the card is told stays", func(t *testing.T) {
		d := gptDisk(512, cardBlocks, fat32)
		d.corrupt = -1
		if _, err := AddMBR(d, Options{}); !errors.Is(err, ErrNotRestored) {
			t.Errorf("error %v, want ErrNotRestored", err)
		}
	})

	t.Run("the card refuses to be written", func(t *testing.T) {
		d := gptDisk(512, cardBlocks, fat32)
		held := d.snapshot()
		d.refuse = true
		_, err := AddMBR(d, Options{})
		if err == nil || errors.Is(err, ErrNotRestored) {
			t.Errorf("error %v: a card that was not written is not damaged", err)
		}
		if !maps.Equal(d.snapshot(), held) {
			t.Error("the card is not as it was")
		}
	})
}

// spoilSecond is a card that keeps the first write and spoils the second.
type spoilSecond struct {
	*memDevice
	writes int
}

func (d *spoilSecond) WriteAt(p []byte, off int64) (int, error) {
	d.writes++
	if d.writes == 2 {
		d.corrupt = 1
	}
	return d.memDevice.WriteAt(p, off)
}

// Cards with an MBR of their own are the camera's kind, and never
// written.
func TestMBRCards(t *testing.T) {
	card := func(entries ...func(table []byte)) *memDevice {
		d := newDevice(512, 4_000_000)
		mbr := make([]byte, 512)
		mbr[510], mbr[511] = 0x55, 0xAA
		for _, e := range entries {
			e(mbr[446:510])
		}
		d.sectors[0] = mbr
		return d
	}
	one := card(func(tb []byte) { putEntry(tb[0:16], 0x00, 0x0B, 8192, 3_000_000) })
	one.sectors[8192] = bootSector(FSFAT32, 512)
	info, err := Inspect(one)
	if err != nil || !info.Ready || info.Data.First != 8192 || info.Data.Last != 3_008_191 {
		t.Errorf("one FAT32 partition: %+v, %v", info, err)
	}
	if res, err := AddMBR(one, Options{}); err != nil || res.Changed || len(one.written) != 0 {
		t.Errorf("AddMBR: %v, %d sectors written", err, len(one.written))
	}

	// The boot loader reads the first entry, and nothing else: what
	// comes after it does not matter, and FAT32 anywhere else is no use.
	two := card(
		func(tb []byte) { putEntry(tb[0:16], 0x00, 0x0C, 2048, 100_000) },
		func(tb []byte) { putEntry(tb[16:32], 0x00, 0x0C, 200_000, 3_000_000) })
	two.sectors[2048], two.sectors[200_000] = bootSector(FSFAT32, 512), bootSector(FSFAT32, 512)
	if info, err := Inspect(two); err != nil || info.Data.First != 2048 {
		t.Errorf("two FAT32 partitions: %+v, %v", info.Data, err)
	}
	second := card(
		func(tb []byte) { putEntry(tb[0:16], 0x00, 0x83, 2048, 100_000) },
		func(tb []byte) { putEntry(tb[16:32], 0x80, 0x0C, 200_000, 3_000_000) })
	second.sectors[200_000] = bootSector(FSFAT32, 512)
	if _, err := Inspect(second); !errors.Is(err, ErrNoDataPartition) {
		t.Errorf("FAT32 in the second entry: %v", err)
	}
	empty := card(func(tb []byte) { putEntry(tb[16:32], 0x80, 0x0C, 200_000, 3_000_000) })
	empty.sectors[200_000] = bootSector(FSFAT32, 512)
	if _, err := Inspect(empty); !errors.Is(err, ErrNoDataPartition) {
		t.Errorf("an empty first entry: %v", err)
	}

	// exFAT, as the cameras format the larger cards, with no entry marked
	// bootable, as they leave them.
	exfat := card(func(tb []byte) { putEntry(tb[0:16], 0x00, 0x07, 32768, 3_000_000) })
	exfat.sectors[32768] = bootSector(FSExFAT, 512)
	if info, err := Inspect(exfat); err != nil || !info.Ready || info.FS != FSExFAT || info.Data.First != 32768 {
		t.Errorf("exFAT: %+v, %v", info, err)
	}

	// Another file system is for the card's owner to format: the error
	// says which the card has.
	ntfs := card(func(tb []byte) { putEntry(tb[0:16], 0x00, 0x07, 2048, 3_000_000) })
	ntfs.sectors[2048] = bootSector(FSNTFS, 512)
	_, err = Inspect(ntfs)
	var none *NoDataPartitionError
	if !errors.Is(err, ErrNoDataPartition) || !errors.As(err, &none) || !slices.Equal(none.Found, []FS{FSNTFS}) || !strings.Contains(err.Error(), "NTFS") {
		t.Errorf("NTFS: %v", err)
	}
	if _, err := AddMBR(ntfs, Options{}); !errors.Is(err, ErrNoDataPartition) || len(ntfs.written) != 0 {
		t.Errorf("AddMBR of NTFS: %v, %d sectors written", err, len(ntfs.written))
	}

	// The card the first recipe made, and the camera called damaged: the
	// partition's entry where the protective one was, and the GPT kept,
	// or a part of it. It is a card with an MBR: told, and never written.
	for name, drop := range map[string][2]uint64{
		"the whole GPT":   {0, 0},
		"its backup":      {1, 33},
		"its header":      {cardBlocks - 33, cardBlocks - 1},
		"its two headers": {2, 33},
	} {
		d := gptDisk(512, cardBlocks, fat32)
		putEntry(d.sectors[0][446:462], 0x80, TypeFAT32LBA, 2048, 190_000-2048+1)
		for lba := drop[0]; lba != 0 && lba <= drop[1]; lba++ {
			delete(d.sectors, lba)
		}
		if name == "its two headers" {
			for lba := uint64(cardBlocks - 33); lba < cardBlocks-1; lba++ {
				delete(d.sectors, lba)
			}
		}
		info, err := Inspect(d)
		if err != nil || !info.Ready || !info.Leftover || info.Scheme != SchemeMBR || info.Data.First != 2048 {
			t.Errorf("an MBR entry, and of the GPT %s kept: %+v, %v", name, info, err)
		}
		if res, err := AddMBR(d, Options{}); err != nil || res.Changed || len(d.written) != 0 {
			t.Errorf("AddMBR, %s kept: changed %v, %d sectors written, %v", name, res.Changed, len(d.written), err)
		}
	}
	if info, _ := Inspect(one); info.Leftover {
		t.Error("a card without a GPT has what is left of one")
	}

	// A partition that runs from the card's second sector to its last, as
	// hdiutil lays out an MBR: what it holds there is the file system's,
	// whatever it looks like.
	whole := card(func(tb []byte) { putEntry(tb[0:16], 0x00, 0x0B, 1, 3_999_999) })
	whole.sectors[1] = bootSector(FSFAT32, 512)
	whole.sectors[3_999_999] = append([]byte("EFI PART"), make([]byte, 504)...)
	if info, err := Inspect(whole); err != nil || !info.Ready || info.Leftover {
		t.Errorf("a partition over the whole card: %+v, %v", info, err)
	}

	// An entry with a status no partition has is no partition table, and
	// neither is a boot sector whose boot code looks like entries.
	odd := card(func(tb []byte) { putEntry(tb[0:16], 0x41, 0x0C, 2048, 1000) })
	if _, err := Inspect(odd); !errors.Is(err, ErrNoPartitionTable) {
		t.Errorf("a bad status byte: %v", err)
	}
	floppy := newDevice(512, 4_000_000)
	floppy.sectors[0] = bootSector(FSFAT32, 512)
	putEntry(floppy.sectors[0][446:462], 0x00, 0x0C, 63, 1000)
	if _, err := Inspect(floppy); !errors.Is(err, ErrNoPartitionTable) {
		t.Errorf("a boot sector with something like an entry: %v", err)
	}
}

func TestSchemes(t *testing.T) {
	entry := func(types ...byte) MBR {
		var m MBR
		for i, typ := range types {
			m.Entries[i] = MBREntry{Type: typ, LBA: 1, Sectors: 1}
		}
		return m
	}
	for want, m := range map[Scheme]MBR{
		SchemeEmpty:      entry(),
		SchemeMBR:        entry(0x0C),
		SchemeProtective: entry(0xEE),
		SchemeHybrid:     entry(0x07, 0xEE),
	} {
		if got := m.Scheme(); got != want {
			t.Errorf("%+v: %q, want %q", m.Entries, got, want)
		}
	}
	if entry(0xEE, 0x07).Scheme() != SchemeHybrid {
		t.Error("protective first is hybrid too")
	}
	// A protective entry counts by its type alone, whatever its size.
	if (MBR{Entries: [4]MBREntry{{Type: 0xEE}}}).Scheme() != SchemeProtective {
		t.Error("a protective entry of no sectors")
	}
}

func TestEntry(t *testing.T) {
	e, err := Entry(Partition{First: 411648, Last: 411648 + 1000 - 1}, FSFAT32)
	want := []byte{0x80, 0xFE, 0xFF, 0xFF, 0x0C, 0xFE, 0xFF, 0xFF, 0x00, 0x48, 0x06, 0x00, 0xE8, 0x03, 0x00, 0x00}
	if err != nil || !bytes.Equal(e, want) {
		t.Errorf("% X, %v\nwant % X", e, err, want)
	}
	// exFAT has the type the cameras give it; the rest is the same.
	want[4] = 0x07
	if e, err := Entry(Partition{First: 411648, Last: 411648 + 1000 - 1}, FSExFAT); err != nil || !bytes.Equal(e, want) {
		t.Errorf("exFAT: % X, %v\nwant % X", e, err, want)
	}
	for _, fs := range []FS{FSNTFS, FSFAT16, FSUnknown} {
		if _, err := Entry(Partition{First: 2048, Last: 4095}, fs); err == nil {
			t.Errorf("an entry for %q", fs)
		}
	}
	if _, err := Entry(Partition{First: 2048, Last: 1 << 32}, FSFAT32); !errors.Is(err, ErrTooLarge) {
		t.Errorf("past sector 2^32: %v", err)
	}
	if _, err := Entry(Partition{First: 2048, Last: 0xFFFFFFFF}, FSFAT32); err != nil {
		t.Errorf("up to the last sector an MBR addresses: %v", err)
	}
	if _, err := Entry(Partition{First: 1, Last: 100}, FSFAT32); err == nil {
		t.Error("a partition over the GPT's header")
	}
}

func TestSniff(t *testing.T) {
	for _, fs := range []FS{FSExFAT, FSFAT32, FSFAT16, FSNTFS} {
		if got := Sniff(bootSector(fs, 512)); got != fs {
			t.Errorf("%q sniffed as %q", fs, got)
		}
	}
	if Sniff(make([]byte, 512)) != FSUnknown || Sniff(nil) != FSUnknown {
		t.Error("zeros have a file system")
	}
	noSignature := bootSector(FSFAT32, 512)
	noSignature[511] = 0
	if Sniff(noSignature) != FSUnknown {
		t.Error("a boot sector without its signature")
	}
	// The name alone is not a file system.
	named := make([]byte, 512)
	named[510], named[511] = 0x55, 0xAA
	copy(named[82:], "FAT32   ")
	if Sniff(named) != FSUnknown {
		t.Error("FAT32 by its name alone")
	}
	exfat := bootSector(FSExFAT, 512)
	exfat[20] = 1
	if Sniff(exfat) != FSUnknown {
		t.Error("exFAT with something where it has zeros")
	}
	if Sniff(bootSector(FSExFAT, 4096)) != FSExFAT || Sniff(bootSector(FSFAT32, 4096)) != FSFAT32 {
		t.Error("sectors of 4096 bytes")
	}
	// The cameras read FAT32 and exFAT, and nothing else.
	if !FSFAT32.Readable() || !FSExFAT.Readable() || FSFAT16.Readable() || FSNTFS.Readable() || FSUnknown.Readable() {
		t.Error("what the cameras read")
	}
}
