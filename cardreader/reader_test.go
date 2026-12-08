package cardreader

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"cardtool/partition"
)

func TestKindOf(t *testing.T) {
	for name, want := range map[string]Kind{
		"Built In SDXC Reader":                     KindSD,
		"SD Card Reader":                           KindSD,
		"Generic- SD/MMC":                          KindSD,
		"APPLE SD Card Reader Media":               KindSD,
		"USB3.0 CRW -SD":                           KindSD,
		"MicroSD Reader":                           KindSD,
		"ProGrade Digital CFexpress B":             KindCFexpressB,
		"SanDisk PRO-READER CFexpress":             KindCFexpressB,
		"Sony MRW-G1 XQD/CFexpress":                KindCFexpressB,
		"CFX Card Reader":                          KindCFexpressB,
		"CFexpress/SD dual reader":                 KindCFexpressB,
		"TS5 Card Reader":                          KindUnknown,
		"CalDigit TS5 Card Reader Media":           KindUnknown,
		"Mass Storage Device":                      KindUnknown,
		"SanDisk Extreme SSD":                      KindUnknown,
		"USB DISK 3.0":                             KindUnknown,
		"":                                         KindUnknown,
		"Samsung Portable SSD T7 (not a card: sd)": KindUnknown,
	} {
		if got := kindOf(name); got != want {
			t.Errorf("kindOf(%q) = %q, want %q", name, got, want)
		}
	}
	if kindOf("Card Reader", "Generic SD Media") != KindSD {
		t.Error("the second name is not read")
	}
	if !namedCFexpress("PG05.5", "CFexpress B Reader") || !namedCFexpress("Sony XQD") || namedCFexpress("Extreme SSD") {
		t.Error("which readers call themselves CFexpress readers")
	}
	for _, names := range [][]string{
		{"USB3.1 Card Reader"}, {"Generic", "CEB-G128"}, {"SanDisk", "SDCFE-256G"}, {"MC-CF660G"}, {"LCXEXPR128G"},
	} {
		if !namedCFexpress(names...) {
			t.Errorf("%q is not taken for a CFexpress reader or card", names)
		}
	}
	for _, names := range [][]string{
		{"Expansion HDD"}, {"Generic", "VO007680KWUED"}, {"Samsung PSSD T7"}, {"ASM236x series", "ASMedia"}, {""},
	} {
		if namedCFexpress(names...) {
			t.Errorf("%q is taken for a CFexpress reader or card", names)
		}
	}
}

// A card that was in a Nikon camera has its folders under DCIM.
func TestCameraFolders(t *testing.T) {
	dir := t.TempDir()
	card, drive, other := filepath.Join(dir, "card"), filepath.Join(dir, "drive"), filepath.Join(dir, "other")
	os.MkdirAll(filepath.Join(card, "DCIM", "100NCZ_8"), 0o755)
	os.MkdirAll(filepath.Join(drive, "Photos", "100NCZ_8"), 0o755)
	os.MkdirAll(filepath.Join(other, "DCIM", "100CANON"), 0o755)
	os.WriteFile(filepath.Join(other, "DCIM", "101NIKON"), nil, 0o644) // a file, not a folder
	if !cameraFolders("", other, card) {
		t.Error("a Nikon camera's card is not told")
	}
	if cameraFolders(drive, other, filepath.Join(dir, "missing"), "") {
		t.Error("a drive is taken for a Nikon camera's card")
	}
	for _, name := range []string{"100NCZ_9", "101NIKON", "102NCD50"} {
		if !cameraFolder.MatchString(name) {
			t.Errorf("%s is not a camera's folder", name)
		}
	}
}

// A disk that may be the card or a drive is not taken for the card until
// the user chooses it, and only while it stays in the reader.
func TestChoose(t *testing.T) {
	fixed := disk{id: "disk6", name: "USB3.1 NVMe", size: 512_000_000_000, blockSize: 512, kind: KindCFexpressB, unsure: true}
	sys := &fakeSystem{cards: []disk{fixed}, info: gptCard}
	r := New("", nil)
	r.sys = sys
	type event struct {
		present bool
		kind    Kind
	}
	events := make(chan event, 10)
	told := make(chan []Card, 10)
	r.OnUnsure(func(c []Card) { told <- c })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.Watch(ctx, func(present bool, kind Kind) { events <- event{present, kind} })

	wait := func() any {
		t.Helper()
		select {
		case e := <-events:
			return e
		case c := <-told:
			return c
		case <-time.After(5 * time.Second):
			t.Fatal("nothing was told")
		}
		return nil
	}
	if e := wait(); e != (event{false, KindUnknown}) {
		t.Fatalf("first %v", e)
	}
	if c, ok := wait().([]Card); !ok || len(c) != 1 || c[0].ID != "disk6" || !c[0].Unsure {
		t.Fatalf("the disk that may be the card: %v", c)
	}
	if r.Describe() != "" {
		t.Fatal("a disk that may be a drive is taken for the card unasked")
	}
	if err := r.Choose("disk9"); !errors.Is(err, ErrNoCard) {
		t.Errorf("a disk that is not listed was chosen: %v", err)
	}
	if err := r.Choose("disk6"); err != nil {
		t.Fatal(err)
	}
	// The disk is the card, and no longer one that may be.
	gotCard, gotList := false, false
	for i := 0; i < 2; i++ {
		switch got := wait().(type) {
		case event:
			gotCard = got == event{true, KindCFexpressB}
		case []Card:
			gotList = len(got) == 0
		}
	}
	if !gotCard || !gotList {
		t.Fatalf("after the choice: card %v, list emptied %v", gotCard, gotList)
	}
	if !strings.HasPrefix(r.Describe(), "USB3.1 NVMe") {
		t.Errorf("Describe: %q", r.Describe())
	}
	// It is taken out, and put back: it is asked of again.
	sys.mu.Lock()
	sys.cards = nil
	sys.mu.Unlock()
	if e := wait(); e != (event{false, KindCFexpressB}) {
		t.Fatalf("gone: %v", e)
	}
	sys.mu.Lock()
	sys.cards = []disk{fixed}
	sys.mu.Unlock()
	if c, ok := wait().([]Card); !ok || len(c) != 1 {
		t.Fatalf("back: %v", c)
	}
	if r.Describe() != "" {
		t.Error("a disk chosen before it left is taken for the card again unasked")
	}

	// Select takes it only by its name.
	if _, err := r.Select(context.Background(), ""); !errors.Is(err, ErrNoCard) {
		t.Errorf("Select of no name: %v", err)
	}
	if c, err := r.Select(context.Background(), "/dev/disk6"); err != nil || !c.Unsure {
		t.Errorf("Select by name: %v, %v", c, err)
	}
}

func TestCopyFile(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	payload := bytes.Repeat([]byte{1, 2, 3}, 1_500_000) // 4.5 MB: several chunks
	os.WriteFile(src, payload, 0o644)

	var steps []int
	if err := copyFile(context.Background(), src, dst, func(p int) { steps = append(steps, p) }); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dst); !bytes.Equal(got, payload) {
		t.Error("the copy differs")
	}
	if steps[0] != 0 || steps[len(steps)-1] != 100 || len(steps) < 4 {
		t.Errorf("progress %v", steps)
	}
	// 100 is said once, when the file is in its place.
	for i, p := range steps[:len(steps)-1] {
		if p >= 100 || (i > 0 && p <= steps[i-1]) {
			t.Errorf("progress %v", steps)
			break
		}
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.zflashkit-copy")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}

	// An empty file is a file too, and takes the place of the one there.
	os.WriteFile(src, nil, 0o644)
	steps = nil
	if err := copyFile(context.Background(), src, dst, func(p int) { steps = append(steps, p) }); err != nil {
		t.Fatal(err)
	}
	if stat, _ := os.Stat(dst); stat.Size() != 0 || steps[len(steps)-1] != 100 {
		t.Errorf("empty file: %d bytes, progress %v", stat.Size(), steps)
	}

	// Canceled: nothing is left behind, and what was there stays.
	os.WriteFile(src, payload, 0o644)
	os.WriteFile(dst, []byte("the file before"), 0o644)
	ctx, cancel := context.WithCancel(context.Background())
	err := copyFile(ctx, src, dst, func(p int) {
		if p > 0 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("canceled copy: %v", err)
	}
	if got, _ := os.ReadFile(dst); string(got) != "the file before" {
		t.Error("a copy that was canceled changed the file that was there")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.zflashkit-copy")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}

	// What a copy that was cut short left is in nobody's way.
	os.WriteFile(dst+".zflashkit-copy", []byte("half a file"), 0o644)
	if err := copyFile(context.Background(), src, dst, func(int) {}); err != nil {
		t.Errorf("over what an earlier copy left: %v", err)
	}
	if got, _ := os.ReadFile(dst); !bytes.Equal(got, payload) {
		t.Error("the copy differs")
	}

	// The file the user chose is the one on the card already: it is not
	// emptied by being copied onto itself.
	if err := copyFile(context.Background(), dst, dst, func(int) {}); err != nil {
		t.Errorf("onto itself: %v", err)
	}
	if got, _ := os.ReadFile(dst); !bytes.Equal(got, payload) {
		t.Error("a file copied onto itself changed")
	}

	// A link at the destination is replaced, not written through.
	if runtime.GOOS != "windows" {
		elsewhere, link := filepath.Join(dir, "elsewhere"), filepath.Join(dir, "link")
		os.WriteFile(elsewhere, []byte("not the card's"), 0o644)
		if err := os.Symlink(elsewhere, link); err != nil {
			t.Fatal(err)
		}
		if err := copyFile(context.Background(), src, link, func(int) {}); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(elsewhere); string(got) != "not the card's" {
			t.Error("the copy went through a link")
		}
		if stat, err := os.Lstat(link); err != nil || !stat.Mode().IsRegular() {
			t.Errorf("the link was not replaced by the file: %v", err)
		}
	}

	if err := copyFile(context.Background(), dir, dst, func(int) {}); err == nil {
		t.Error("a directory was copied")
	}
	if err := copyFile(context.Background(), filepath.Join(dir, "missing"), dst, func(int) {}); err == nil {
		t.Error("a missing file was copied")
	}
	if err := copyFile(context.Background(), src, dir, func(int) {}); err == nil {
		t.Error("a file was copied over a folder")
	}
}

// fakeSystem is a system's part of the reader as a test sets it.
type fakeSystem struct {
	mu    sync.Mutex
	cards []disk
	// info and err are what inspect answers.
	info cardInfo
	err  error
	// added counts the calls of addMBR, which answers addErr.
	added  int
	addErr error
	idled  int
}

func (f *fakeSystem) candidates(context.Context) ([]disk, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]disk{}, f.cards...), nil
}

func (f *fakeSystem) inspect(context.Context, disk) (cardInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.info, f.err
}

func (f *fakeSystem) addMBR(ctx context.Context, d disk, info cardInfo, keep func([]partition.Region) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.added++
	if f.addErr != nil {
		return f.addErr
	}
	if err := keep([]partition.Region{{LBA: 0, Data: bytes.Repeat([]byte{0xEE}, 1024)}, {LBA: 99, Data: []byte("the backup header")}}); err != nil {
		return err
	}
	// The card has its MBR, and its volume another name.
	f.info.table, f.info.volume, f.info.partitionID = TableMBR, "v1", ""
	return nil
}

func (f *fakeSystem) mountPoint(context.Context, disk, cardInfo) (string, error) { return "", nil }
func (f *fakeSystem) unmount(context.Context, disk, cardInfo) error              { return nil }
func (f *fakeSystem) idle() {
	f.mu.Lock()
	f.idled++
	f.mu.Unlock()
}

func (f *fakeSystem) set(info cardInfo, err error) {
	f.mu.Lock()
	f.info, f.err = info, err
	f.mu.Unlock()
}

var gptCard = cardInfo{table: TableGPT, volume: "v2", partitionID: "D03690C0-A9A9-41E3-95C5-4EE82E545C0A", volumeID: "fs-1"}

// The reader keeps to the card it has while it is there, tells of each
// card going and coming once, and takes no disk for the card that it
// cannot tell from another.
func TestUpdate(t *testing.T) {
	type event struct {
		present bool
		kind    Kind
	}
	var events []event
	fn := func(present bool, kind Kind) { events = append(events, event{present, kind}) }
	var logged []string
	sys := &fakeSystem{info: gptCard}
	r := &Reader{sys: sys, log: func(m string) { logged = append(logged, m) }}
	sd := disk{id: "disk4", name: "SD Reader", size: 100, blockSize: 512, kind: KindSD}
	cf := disk{id: "disk5", name: "CFexpress Reader", size: 200, blockSize: 512, kind: KindCFexpressB}

	step := func(first bool, cards []disk, want ...event) {
		t.Helper()
		events = nil
		r.update(cards, first, fn)
		if len(events) != len(want) {
			t.Fatalf("events %v, want %v", events, want)
		}
		for i := range want {
			if events[i] != want[i] {
				t.Fatalf("events %v, want %v", events, want)
			}
		}
	}
	step(true, nil, event{false, KindUnknown}) // the state of the moment
	step(false, nil)
	step(false, []disk{sd}, event{true, KindSD})
	if r.Describe() != "SD Reader · 100 bytes" {
		t.Errorf("Describe: %q", r.Describe())
	}
	step(false, []disk{sd})
	step(false, []disk{sd, cf}) // another disk: the card stays the card
	// The card left. The disk that stood by is not taken in its place:
	// nobody put it there as the card.
	step(false, []disk{cf}, event{false, KindSD})
	step(false, []disk{cf})
	if r.Describe() != "" {
		t.Errorf("Describe without a card: %q", r.Describe())
	}
	step(false, nil)
	// Once it left and came back, it is a card that was inserted.
	step(false, []disk{cf}, event{true, KindCFexpressB})
	// The same reader, a card of another size: another card.
	other := cf
	other.size = 300
	step(false, []disk{other}, event{false, KindCFexpressB}, event{true, KindCFexpressB})
	step(false, nil, event{false, KindCFexpressB})

	// Two disks at once: neither is taken, and the reader says so once.
	logged = nil
	step(false, []disk{sd, cf})
	step(false, []disk{sd, cf})
	if len(logged) != 1 {
		t.Errorf("said of two disks: %q", logged)
	}
	step(false, []disk{sd}, event{true, KindSD}) // one was taken out: the other is the card

	// A watch that starts is told the card an earlier watch saw come.
	step(true, []disk{sd}, event{true, KindSD})
	step(true, nil, event{false, KindSD})
	step(true, nil, event{false, KindUnknown})

	// What the reader read of a card is forgotten with the card.
	r.update([]disk{sd}, false, fn)
	if table, err := r.PartitionTable(context.Background()); err != nil || table != TableGPT {
		t.Fatalf("%q, %v", table, err)
	}
	if _, info, _ := r.current(); info.volume != "v2" {
		t.Error("what was read is not kept")
	}
	r.update(nil, false, fn)
	r.update([]disk{cf}, false, fn)
	if _, info, _ := r.current(); info.volume != "" {
		t.Error("what was read of the card before is kept")
	}
	r.update(nil, false, fn)
	for name, err := range map[string]error{
		"PartitionTable": func() error { _, err := r.PartitionTable(context.Background()); return err }(),
		"AddMBR":         r.AddMBR(context.Background()),
		"Copy":           r.Copy(context.Background(), "/nothing", func(int) {}),
		"Unmount":        r.Unmount(context.Background()),
	} {
		if !errors.Is(err, ErrNoCard) {
			t.Errorf("%s without a card: %v", name, err)
		}
	}
}

// What a card holds decides what the page says of it: a card with another
// file system is for its owner to format.
func TestPartitionTable(t *testing.T) {
	sys := &fakeSystem{}
	r := &Reader{sys: sys, log: func(string) {}}
	fn := func(bool, Kind) {}
	card := disk{id: "disk4", name: "SD Reader", size: 100, blockSize: 512}
	r.update([]disk{card}, true, fn)
	ctx := context.Background()

	for name, c := range map[string]struct {
		err   error
		found string
		// format is whether the user is asked to format the card.
		format bool
	}{
		"NTFS":                     {&partition.NoDataPartitionError{Found: []partition.FS{partition.FSNTFS}}, "NTFS", true},
		"two file systems":         {&partition.NoDataPartitionError{Found: []partition.FS{"APFS", partition.FSNTFS}}, "APFS, NTFS", true},
		"no file system":           {&partition.NoDataPartitionError{}, "", true},
		"not the first partition":  {errNotFirst, "", true},
		"no partition table":       {partition.ErrNoPartitionTable, "", true},
		"a damaged GPT":            {partition.ErrNoGPT, "", true},
		"other partitions":         {partition.ErrLayout, "", true},
		"both tables":              {partition.ErrHybrid, "", true},
		"an old boot sector":       {partition.ErrBootSector, "", true},
		"an odd protective entry":  {partition.ErrInconsistent, "", true},
		"another card":             {partition.ErrChanged, "", false},
		"a card that is too large": {partition.ErrTooLarge, "", false},
		"a card that is not read":  {io.ErrUnexpectedEOF, "", false},
	} {
		sys.set(cardInfo{}, c.err)
		_, err := r.PartitionTable(ctx)
		var format *FormatError
		if !errors.Is(err, c.err) {
			t.Errorf("%s: %v does not wrap %v", name, err, c.err)
		}
		if got := errors.As(err, &format); got != c.format || (got && format.Found != c.found) {
			t.Errorf("%s: a card to format: %v, found %+v; want %v, %q", name, got, format, c.format, c.found)
		}
	}

	// A card whose switch is on is not a card to format.
	locked := card
	locked.id, locked.readOnly = "disk6", true
	r.update(nil, false, fn)
	r.update([]disk{locked}, false, fn)
	sys.set(gptCard, nil)
	if _, err := r.PartitionTable(ctx); !errors.Is(err, errWriteProtected) {
		t.Errorf("a write-protected card: %v", err)
	}
}

// The card that is written is the card that was read: by its file system,
// which stays the same when its partition table changes.
func TestSameCard(t *testing.T) {
	sys := &fakeSystem{info: gptCard}
	dir := t.TempDir()
	r := &Reader{sys: sys, dir: dir, log: func(string) {}}
	fn := func(bool, Kind) {}
	card := disk{id: "disk4", name: "SD Reader", size: 64 << 20, blockSize: 512}
	r.update([]disk{card}, true, fn)
	ctx := context.Background()

	// Not before the card was read.
	if err := r.AddMBR(ctx); err == nil || sys.added != 0 {
		t.Errorf("AddMBR of a card that was not read: %v", err)
	}
	if table, err := r.PartitionTable(ctx); err != nil || table != TableGPT {
		t.Fatalf("%q, %v", table, err)
	}

	// Another card took its place in the reader, of the same size.
	swapped := gptCard
	swapped.volumeID = "fs-2"
	sys.set(swapped, nil)
	for name, err := range map[string]error{
		"AddMBR":  r.AddMBR(ctx),
		"Copy":    r.Copy(ctx, "/nothing", func(int) {}),
		"Unmount": r.Unmount(ctx),
	} {
		if !errors.Is(err, partition.ErrChanged) {
			t.Errorf("%s of another card: %v", name, err)
		}
	}
	if sys.added != 0 {
		t.Error("another card was written")
	}
	// A card without a file system to tell it by is not written either.
	nameless := gptCard
	nameless.volumeID = ""
	sys.set(nameless, nil)
	if err := r.AddMBR(ctx); !errors.Is(err, partition.ErrChanged) {
		t.Errorf("AddMBR of a card that cannot be told: %v", err)
	}

	// The card itself: its tables are kept, then it has its MBR.
	sys.set(gptCard, nil)
	if err := r.Copy(ctx, "/nothing", func(int) {}); err == nil {
		t.Error("a file was copied to a card without an MBR")
	}
	if err := r.AddMBR(ctx); err != nil || sys.added != 1 {
		t.Fatalf("AddMBR: %v, %d times", err, sys.added)
	}
	if _, info, _ := r.current(); info.table != TableMBR || info.volume != "v1" {
		t.Errorf("what is known of the card after: %+v", info)
	}
	kept, _ := filepath.Glob(filepath.Join(dir, "replaced-sectors", "*.bin"))
	if len(kept) != 1 {
		t.Fatalf("kept: %v", kept)
	}
	data, _ := os.ReadFile(kept[0])
	line, rest, _ := bytes.Cut(data, []byte("\n"))
	if !bytes.Contains(line, []byte("sectors of 512 bytes")) {
		t.Errorf("the first line: %q", line)
	}
	var regions []partition.Region
	for len(rest) >= 16 {
		lba, n := binary.LittleEndian.Uint64(rest[0:8]), binary.LittleEndian.Uint64(rest[8:16])
		if uint64(len(rest)-16) < n {
			t.Fatal("a region is cut short")
		}
		regions = append(regions, partition.Region{LBA: lba, Data: rest[16 : 16+n]})
		rest = rest[16+n:]
	}
	if len(rest) != 0 || len(regions) != 2 || regions[0].LBA != 0 || len(regions[0].Data) != 1024 || regions[0].Data[0] != 0xEE ||
		regions[1].LBA != 99 || string(regions[1].Data) != "the backup header" {
		t.Errorf("what was kept: %d regions, %d bytes over", len(regions), len(rest))
	}

	// Again: the card has its MBR, and is left alone.
	if err := r.AddMBR(ctx); err != nil || sys.added != 1 {
		t.Errorf("a second AddMBR: %v, %d times", err, sys.added)
	}

	// What only the card's own sectors told, when it was open to be
	// written: a card for its owner to format. A user who declined is one
	// who declined.
	sys.set(gptCard, nil)
	r.PartitionTable(ctx)
	sys.addErr = partition.ErrHybrid
	var format *FormatError
	if err := r.AddMBR(ctx); !errors.As(err, &format) || !errors.Is(err, partition.ErrHybrid) {
		t.Errorf("AddMBR of a card with both tables: %v", err)
	}
	sys.addErr = ErrCanceled
	if err := r.AddMBR(ctx); !errors.Is(err, ErrCanceled) || errors.As(err, &format) {
		t.Errorf("AddMBR the user declined: %v", err)
	}
}

// A watch that ends lets go of what the system's part holds of the card.
func TestWatchEnds(t *testing.T) {
	sys := &fakeSystem{}
	r := &Reader{sys: sys, log: func(string) {}}
	ctx, cancel := context.WithCancel(context.Background())
	said := make(chan bool, 4)
	r.Watch(ctx, func(present bool, kind Kind) { said <- present })
	if <-said {
		t.Error("a card in an empty reader")
	}
	cancel()
	for wait := 0; ; wait++ {
		sys.mu.Lock()
		idled := sys.idled
		sys.mu.Unlock()
		if idled == 1 {
			break
		}
		if wait == 100 {
			t.Fatalf("the system's part was told %d times that the watch ended", idled)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// A reader without a system's part has no card, and says so at once.
	none := &Reader{log: func(string) {}}
	none.Watch(context.Background(), func(present bool, kind Kind) { said <- present })
	if <-said {
		t.Error("a card on a system without card readers")
	}
}

// What the camera's boot loader does not read: cards of more than 2^32
// sectors, sectors of more than 2048 bytes, and FAT32 laid out with
// clusters of more than 1 MiB or fewer than 65,525 of them.
func TestUnfit(t *testing.T) {
	why := func(err error) Unfit {
		var unfit *UnfitError
		if errors.As(err, &unfit) {
			return unfit.Why
		}
		return ""
	}
	for name, c := range map[string]struct {
		d    disk
		want Unfit
	}{
		"a 2 TB card":                        {disk{size: 2_000_398_934_016, blockSize: 512}, ""},
		"2^32 sectors exactly":               {disk{size: 1 << 41, blockSize: 512}, ""},
		"one sector more":                    {disk{size: 1<<41 + 512, blockSize: 512}, UnfitLarge},
		"a 4 TB card":                        {disk{size: 4_096_805_658_624, blockSize: 512}, UnfitLarge},
		"sectors of 2048 bytes":              {disk{size: 256_000_000_000, blockSize: 2048}, ""},
		"sectors of 4096 bytes":              {disk{size: 256_000_000_000, blockSize: 4096}, UnfitSector},
		"a 4 TB card with 4096-byte sectors": {disk{size: 4_096_805_658_624, blockSize: 4096}, UnfitSector},
	} {
		if got := why(unfitDisk(c.d)); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	for name, c := range map[string]struct {
		info cardInfo
		want Unfit
	}{
		"FAT32 as cards come":            {cardInfo{fs: partition.FSFAT32, cluster: 32 << 10, clusters: 7_800_000}, ""},
		"FAT32 with 1 MiB clusters":      {cardInfo{fs: partition.FSFAT32, cluster: 1 << 20, clusters: 70_000}, ""},
		"FAT32 with 2 MiB clusters":      {cardInfo{fs: partition.FSFAT32, cluster: 2 << 20, clusters: 120_000}, UnfitFormat},
		"FAT32 with too few":             {cardInfo{fs: partition.FSFAT32, cluster: 4096, clusters: 65_524}, UnfitFormat},
		"FAT32 with just enough":         {cardInfo{fs: partition.FSFAT32, cluster: 4096, clusters: 65_525}, ""},
		"FAT32 whose layout is not told": {cardInfo{fs: partition.FSFAT32}, ""},
		"exFAT with large clusters":      {cardInfo{fs: partition.FSExFAT, cluster: 4 << 20, clusters: 1000}, ""},
	} {
		if got := why(unfitFS(c.info)); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}

	// PartitionTable says so of the card in the reader, before and after
	// reading its table.
	large := disk{id: "disk8", name: "CFexpress Reader", size: 4_096_805_658_624, blockSize: 512, kind: KindCFexpressB}
	sys := &fakeSystem{cards: []disk{large}, info: gptCard}
	r := &Reader{sys: sys, log: func(string) {}}
	if _, err := r.Select(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := r.PartitionTable(context.Background()); why(err) != UnfitLarge {
		t.Errorf("a 4 TB card: %v", err)
	}
	small := disk{id: "disk9", name: "SD Reader", size: 300 << 20, blockSize: 512, kind: KindSD}
	sys.cards = []disk{small}
	sys.set(cardInfo{table: TableMBR, volume: "v", volumeID: "fs", fs: partition.FSFAT32, cluster: 4096, clusters: 76_647}, nil)
	if _, err := r.Select(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if table, err := r.PartitionTable(context.Background()); err != nil || table != TableMBR {
		t.Errorf("a FAT32 card as cards come: %q, %v", table, err)
	}
	sys.set(cardInfo{table: TableMBR, volume: "v", volumeID: "fs", fs: partition.FSFAT32, cluster: 4096, clusters: 1000}, nil)
	if _, err := r.PartitionTable(context.Background()); why(err) != UnfitFormat {
		t.Errorf("a FAT32 card with too few clusters: %v", err)
	}
}
