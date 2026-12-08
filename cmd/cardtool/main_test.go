package main

import (
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"cardtool/cardreader"
	"cardtool/partition"
)

// gptImage writes an image of a card of 20 000 sectors with a protective
// MBR and a GPT of one partition, whose first sector is that of an exFAT
// or an NTFS file system, and its backup at the end, as tools make one.
func gptImage(t *testing.T, fs string) string {
	t.Helper()
	const bs, blocks, first, last = 512, 20_000, 2048, 19_000
	img := make([]byte, bs*blocks)
	sector := func(lba int) []byte { return img[lba*bs : (lba+1)*bs] }

	mbr := sector(0)
	copy(mbr[446:], []byte{0, 0xFE, 0xFF, 0xFF, partition.TypeProtective, 0xFE, 0xFF, 0xFF})
	binary.LittleEndian.PutUint32(mbr[454:], 1)
	binary.LittleEndian.PutUint32(mbr[458:], blocks-1)
	mbr[510], mbr[511] = 0x55, 0xAA

	const count, entrySize, entryBlocks = 128, 128, 32
	entries := make([]byte, count*entrySize)
	copy(entries[0:16], partition.BasicData[:])
	copy(entries[16:32], []byte{0xA0, 1, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16})
	binary.LittleEndian.PutUint64(entries[32:40], first)
	binary.LittleEndian.PutUint64(entries[40:48], last)
	copy(img[2*bs:], entries)
	copy(img[(blocks-1-entryBlocks)*bs:], entries)

	h := sector(1)
	copy(h[0:8], "EFI PART")
	binary.LittleEndian.PutUint32(h[8:12], 0x00010000)
	binary.LittleEndian.PutUint32(h[12:16], 92)
	binary.LittleEndian.PutUint64(h[24:32], 1)
	binary.LittleEndian.PutUint64(h[32:40], blocks-1)
	binary.LittleEndian.PutUint64(h[40:48], 2+entryBlocks)
	binary.LittleEndian.PutUint64(h[48:56], blocks-2-entryBlocks)
	copy(h[56:72], []byte{0x24, 0xAD, 0x20, 0xB5, 0xE8, 0x3D, 0xD6, 0x4B, 1, 2, 3, 4, 5, 6, 7, 8})
	binary.LittleEndian.PutUint64(h[72:80], 2)
	binary.LittleEndian.PutUint32(h[80:84], count)
	binary.LittleEndian.PutUint32(h[84:88], entrySize)
	binary.LittleEndian.PutUint32(h[88:92], crc32.ChecksumIEEE(entries))
	binary.LittleEndian.PutUint32(h[16:20], crc32.ChecksumIEEE(h[:92]))

	// The backup header says where it is, where the other is, and where
	// its own copy of the entries starts.
	b := sector(blocks - 1)
	copy(b, h)
	binary.LittleEndian.PutUint64(b[24:32], blocks-1)
	binary.LittleEndian.PutUint64(b[32:40], 1)
	binary.LittleEndian.PutUint64(b[72:80], blocks-1-entryBlocks)
	clear(b[16:20])
	binary.LittleEndian.PutUint32(b[16:20], crc32.ChecksumIEEE(b[:92]))

	boot := sector(first)
	boot[510], boot[511] = 0x55, 0xAA
	switch fs {
	case "exFAT":
		copy(boot[3:], "EXFAT   ")
		boot[108], boot[109] = 9, 3
	case "NTFS":
		copy(boot[3:], "NTFS    ")
	}
	// Something of the card's files, which must stay as it is.
	copy(sector(first+100), "a photograph")

	path := filepath.Join(t.TempDir(), "card.img")
	if err := os.WriteFile(path, img, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// cardtool runs the command with standard output in a file, and returns its
// exit status and what it printed, read as JSON into out.
func cardtool(t *testing.T, out any, args ...string) int {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	stdout := os.Stdout
	os.Stdout = file
	status := run(args)
	os.Stdout = stdout
	data, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			t.Fatalf("cardtool %v printed %q: %v", args, data, err)
		}
	}
	return status
}

func TestImage(t *testing.T) {
	path := gptImage(t, "exFAT")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var in inspection
	if status := cardtool(t, &in, "inspect", "--json", path); status != exitOK {
		t.Fatalf("inspect: status %d", status)
	}
	if in.Table != "gpt" || in.Ready || in.FileSystem != "exFAT" || in.FirstSector != 2048 || in.Sectors != 16953 {
		t.Fatalf("inspect of a GPT image: %+v", in)
	}

	// A dry run says what would be done, and writes nothing.
	var c conversion
	if status := cardtool(t, &c, "add-mbr", "--dry-run", "--json", path); status != exitOK || !c.Changed || !c.DryRun {
		t.Fatalf("add-mbr --dry-run: status %d, %+v", status, c)
	}
	if now, _ := os.ReadFile(path); string(now) != string(before) {
		t.Fatal("add-mbr --dry-run wrote the image")
	}

	backups := t.TempDir()
	c = conversion{}
	if status := cardtool(t, &c, "add-mbr", "--json", "--backup", backups, path); status != exitOK {
		t.Fatalf("add-mbr: status %d", status)
	}
	if !c.Changed || c.Before.Table != "gpt" || c.After.Table != "mbr" || !c.After.Ready || c.After.Leftover {
		t.Fatalf("add-mbr: %+v", c)
	}
	if stat, err := os.Stat(c.Backup); err != nil || stat.Size() == 0 || filepath.Dir(filepath.Dir(c.Backup)) != backups {
		t.Fatalf("add-mbr kept the sectors it replaced in %q: %v", c.Backup, err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// The MBR's first entry is the partition, bootable; the GPT is gone;
	// the file system and its files are where they were.
	entry := after[446:462]
	if entry[0] != partition.Bootable || entry[4] != partition.TypeExFAT ||
		binary.LittleEndian.Uint32(entry[8:12]) != 2048 || binary.LittleEndian.Uint32(entry[12:16]) != 16953 {
		t.Fatalf("the MBR's first entry is % X", entry)
	}
	if string(after[512:520]) == "EFI PART" || string(after[19_999*512:19_999*512+8]) == "EFI PART" {
		t.Fatal("the GPT's headers are still there")
	}
	if string(after[2048*512:]) != string(before[2048*512:19_967*512])+string(after[19_967*512:]) {
		t.Fatal("the file system changed")
	}

	// Again: there is nothing left to do.
	c = conversion{}
	if status := cardtool(t, &c, "add-mbr", "--json", "--backup", backups, path); status != exitOK || c.Changed {
		t.Fatalf("add-mbr of an MBR image: status %d, %+v", status, c)
	}
	in = inspection{}
	if status := cardtool(t, &in, "inspect", "--json", path); status != exitOK || in.Table != "mbr" || !in.Ready {
		t.Fatalf("inspect after add-mbr: status %d, %+v", status, in)
	}
}

func TestImageToFormat(t *testing.T) {
	path := gptImage(t, "NTFS")
	before, _ := os.ReadFile(path)
	for _, command := range []string{"inspect", "add-mbr"} {
		var f failure
		if status := cardtool(t, &f, command, "--json", "--no-backup", path); status != exitFormat || f.Code != "format" || f.Found != "NTFS" {
			t.Fatalf("%s of an NTFS image: status %d, %+v", command, status, f)
		}
	}
	if now, _ := os.ReadFile(path); string(now) != string(before) {
		t.Fatal("an image that has to be formatted was written")
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{{}, {"format"}, {"inspect", "a", "b"}, {"copy"}, {"list", "--nonsense"}} {
		if status := cardtool(t, nil, args...); status != exitUsage {
			t.Errorf("cardtool %v: status %d, want %d", args, status, exitUsage)
		}
	}
}

// A card that says it is a CFexpress 4.0 one is marked; one that says it is
// a 2.0 one, or says nothing, is not.
func TestDescribeCFexpress4(t *testing.T) {
	for pcie, want := range map[int]bool{0: false, 3: false, 4: true, 5: true} {
		c := cardreader.Card{ID: "disk4", Name: "Card", Size: 512e9, Kind: cardreader.KindCFexpressB, PCIe: pcie}
		if got := strings.Contains(describe(c), "CFexpress 4.0"); got != want {
			t.Errorf("PCIe %d: %q", pcie, describe(c))
		}
	}
}
