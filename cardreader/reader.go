// Package cardreader is the memory card in a card reader of this
// computer, on macOS, Windows and Linux.
//
// It acts on removable media, and on a disk that may be a CFexpress card
// in a reader that shows its card as a fixed disk only once the user says
// that it is the card (see Choose). It writes two things: a file to the card's file
// system, and, when asked, the card's partition tables (see package
// partition). Each system's part is in reader_<os>.go; this file is what
// they share.
//
// A program follows the reader with Watch, as an app with a window does,
// or names the card itself with List and Select, as the cardtool command
// does. The other methods act on that card.
package cardreader

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"cardtool/partition"
)

// DeviceEnv names a disk for the reader to take as the card, whatever it
// is: "disk7" on macOS, a disk number on Windows. It is for development,
// to try the reader on a disk image, and bypasses the checks that keep
// the reader to removable media.
const DeviceEnv = "ZFLASHKIT_CARD_DEVICE"

// pollEvery is how often the reader looks for a card while it is watched.
const pollEvery = 1500 * time.Millisecond

// maxCardSize is the largest disk that may be a memory card: the largest
// CFexpress cards hold 4 TB. A larger disk is a drive, and the reader never
// offers it as a card.
const maxCardSize = 4_200_000_000_000

// Kind is a type of memory card.
type Kind string

// The cards the cameras take.
const (
	KindCFexpressB Kind = "CFexpress Type B"
	KindSD         Kind = "SD"
	// KindUnknown is a card whose reader does not say which it is.
	KindUnknown Kind = ""
)

// Table is the partition table of a card.
type Table string

// The partition tables. The cameras read cards with an MBR only.
const (
	TableMBR Table = "mbr"
	TableGPT Table = "gpt"
)

// FormatError is a card the cameras cannot use as it is, and which the
// reader does not make usable: its owner has to format it, as FAT32 or
// exFAT. It is a card with another file system, with none, or with
// partitions among which the reader would have to guess.
type FormatError struct {
	// Found is the file system the card has instead, as "NTFS", or ""
	// where the reader cannot tell or the file system is not the trouble.
	Found string
	// Err says what the reader found.
	Err error
}

func (e *FormatError) Error() string { return e.Err.Error() }
func (e *FormatError) Unwrap() error { return e.Err }

// UnfitError is a card the camera cannot start ZFlashCore from, whatever
// is done to its partition table: its boot loader does not read cards of
// its size or of its sectors, or a FAT32 file system of that layout.
type UnfitError struct {
	Why Unfit
	// Err says what the reader found.
	Err error
}

func (e *UnfitError) Error() string { return e.Err.Error() }
func (e *UnfitError) Unwrap() error { return e.Err }

// Unfit is why the camera cannot start from a card.
type Unfit string

// Why the camera cannot start from a card.
const (
	// UnfitLarge is a card of more than 2^32 sectors, 2 TiB of sectors
	// of 512 bytes: the boot loader numbers sectors with 32 bits.
	UnfitLarge Unfit = "large"
	// UnfitSector is a card with sectors of more than 2048 bytes, as
	// cards of 4096-byte sectors ("4Kn") have.
	UnfitSector Unfit = "sector"
	// UnfitFormat is a FAT32 file system with clusters of more than
	// 1 MiB, or with fewer than 65,525 clusters: formatted anew, in the
	// camera, the card is one the boot loader reads.
	UnfitFormat Unfit = "format"
)

// What the camera's boot loader reads.
const (
	loaderMaxSectors    = 1 << 32
	loaderMaxSectorSize = 2048
	loaderMaxCluster    = 1 << 20
	fat32MinClusters    = 65525
)

// unfitDisk returns an *UnfitError for a card the camera's boot loader
// does not read, by its size and its sectors.
func unfitDisk(d disk) error {
	switch {
	case d.blockSize > loaderMaxSectorSize:
		return &UnfitError{Why: UnfitSector, Err: fmt.Errorf("the card has sectors of %d bytes: the camera starts from cards with sectors of %d bytes at most", d.blockSize, loaderMaxSectorSize)}
	case d.blockSize > 0 && d.size/uint64(d.blockSize) > loaderMaxSectors:
		return &UnfitError{Why: UnfitLarge, Err: fmt.Errorf("the card holds %s: the camera starts from cards of 2 TiB (%s) at most", formatSize(d.size), formatSize(loaderMaxSectors*512))}
	}
	return nil
}

// unfitFS returns an *UnfitError for a file system the camera's boot
// loader does not read, as far as the system told its layout.
func unfitFS(info cardInfo) error {
	if info.fs != partition.FSFAT32 || info.cluster == 0 {
		return nil
	}
	switch {
	case info.cluster > loaderMaxCluster:
		return &UnfitError{Why: UnfitFormat, Err: fmt.Errorf("the card's FAT32 file system has clusters of %d bytes: the camera reads clusters of 1 MiB at most", info.cluster)}
	case info.clusters > 0 && info.clusters < fat32MinClusters:
		return &UnfitError{Why: UnfitFormat, Err: fmt.Errorf("the card's FAT32 file system has %d clusters: the camera reads FAT32 with %d clusters or more", info.clusters, fat32MinClusters)}
	}
	return nil
}

// ErrCanceled is what the reader's methods return when the user declined
// what the system asked them: its password, or its consent.
var ErrCanceled = errors.New("canceled by the user")

// ErrNoCard is what the reader's methods return without a card.
var ErrNoCard = errors.New("no card in the reader")

// ErrSeveral is what Select returns when it is not told which of several
// cards is meant.
var ErrSeveral = errors.New("more than one disk could be the card")

// ErrUnsupported is what the reader returns on systems it has no part for.
var ErrUnsupported = errors.New("card readers are not supported on this system")

var (
	// errWriteProtected is a card whose write-protect switch is on.
	errWriteProtected = errors.New("the card is write-protected")
	// errSectorSize is a card with sectors of another size than 512
	// bytes, which no such card has been tried with yet.
	errSectorSize = errors.New("cards with sectors of other than 512 bytes are not supported yet")
	// errNotFirst is a card with an MBR whose FAT32 or exFAT partition is
	// not its first: the camera's boot loader reads the first entry alone.
	errNotFirst error = &partition.NoDataPartitionError{Why: "its FAT32 or exFAT partition is not the first of its MBR"}
)

// leftoverGPT is what a system's part says of a card with an MBR of its
// own and what is left of a GPT behind it, where it can see that. The card
// is used as every card with an MBR: the app writes no table of theirs.
const leftoverGPT = "the card has an MBR, and what is left of a GPT behind it: the camera starts from it, and may call it damaged until it is formatted anew"

// unusable returns the error of a card its owner has to format as a
// *FormatError: what package partition, or a system's part, says
// of what the card holds. The errors of reading a card are returned as
// they are.
func unusable(err error) error {
	var format *FormatError
	if err == nil || errors.As(err, &format) {
		return err
	}
	for _, kind := range []error{
		partition.ErrNoPartitionTable, partition.ErrNoGPT, partition.ErrNoDataPartition,
		partition.ErrLayout, partition.ErrHybrid, partition.ErrInconsistent, partition.ErrBootSector,
	} {
		if !errors.Is(err, kind) {
			continue
		}
		format = &FormatError{Err: err}
		var none *partition.NoDataPartitionError
		if errors.As(err, &none) {
			names := make([]string, len(none.Found))
			for i, fs := range none.Found {
				names[i] = string(fs)
			}
			format.Found = strings.Join(names, ", ")
		}
		return format
	}
	return err
}

// disk is a memory card as the system lists it.
type disk struct {
	// id is the system's name for it: "disk4" on macOS, "3" on Windows.
	id string
	// name is what the reader, or the card, calls itself.
	name string
	// size is in bytes, and blockSize the size of its sectors.
	size      uint64
	blockSize int
	kind      Kind
	// readOnly is whether the card's write-protect switch is on.
	readOnly bool
	// unsure is a disk that may be a card, or may be a drive: a fixed
	// disk outside the computer, which some CFexpress readers make of
	// their card. The reader takes it for the card only once the user
	// chose it (see Choose).
	unsure bool
	// pcie is the fastest PCI Express generation the card can run at,
	// or 0 when its reader does not show it (see Card.PCIe).
	pcie int
}

func (d disk) String() string {
	return fmt.Sprintf("%s (%s, %s)", d.id, d.name, formatSize(d.size))
}

// same reports whether two listings are of one card, as far as a listing
// tells: what the card holds is checked again before it is written.
func (d disk) same(o disk) bool { return d.id == o.id && d.size == o.size }

// key is what a listing of a disk is known by.
func (d disk) key() string { return d.id + "/" + fmt.Sprint(d.size) }

// cardInfo is what the reader found on a card.
type cardInfo struct {
	table Table
	// volume is the system's name for the partition the camera reads:
	// "disk4s1" on macOS, the volume's own name on Windows. It may
	// change when the card's partition table does.
	volume string
	// partitionID is the GUID of that partition in the GPT, or "" on a
	// card with an MBR.
	partitionID string
	// volumeID tells that file system from any other: it stays the same
	// whatever the app does to the card's partition table.
	volumeID string
	// fs is that file system, and cluster and clusters its layout as
	// the system tells it: the size of a cluster in bytes, and how many
	// there are; 0 where the system does not tell.
	fs                partition.FS
	cluster, clusters uint64
}

// system is a system's part of the reader.
type system interface {
	// candidates lists the memory cards in the readers of this computer.
	candidates(ctx context.Context) ([]disk, error)
	// inspect tells the partition table of a card and the partition the
	// camera reads, without writing anything. For a card the camera
	// cannot use it fails with one of package partition's errors.
	inspect(ctx context.Context, d disk) (cardInfo, error)
	// addMBR turns a card with a GPT into one with an MBR. keep is
	// called with the sectors it replaces, as they are, before it does.
	addMBR(ctx context.Context, d disk, info cardInfo, keep func([]partition.Region) error) error
	// mountPoint returns the root directory of the card's file system,
	// mounting it if it is not.
	mountPoint(ctx context.Context, d disk, info cardInfo) (string, error)
	// unmount makes the card safe to remove, and leaves it listed.
	unmount(ctx context.Context, d disk, info cardInfo) error
	// idle is called when a watch of the reader ends: what the system's
	// part holds of a card for as long as it is watched, it lets go.
	idle()
}

// Reader is the memory card in a card reader of this computer.
type Reader struct {
	sys system
	// dir is where the reader keeps the sectors it replaced.
	dir string
	// log is told what the reader does to which disk.
	log func(message string)

	mu   sync.Mutex
	card *disk    // the card in the reader, nil without one
	info cardInfo // what PartitionTable found on it
	// bystanders are the disks that were listed while another was the
	// card: they are not taken for the card in its place.
	bystanders map[string]bool
	// several is whether the reader said that it cannot tell which of
	// several disks is the card.
	several bool
	// unsure are the disks that may be the card, as listed last, and
	// chosen those of them the user said are the card, by key, for as
	// long as they are listed.
	unsure []disk
	chosen map[string]bool
	// onUnsure is told of the disks that may be the card when they
	// change, and wake has a watch look again at once.
	onUnsure func([]Card)
	wake     chan struct{}
}

// New returns the reader of this system. dir is a directory of the
// program's own, where the reader keeps a copy of the sectors it replaces. log,
// which may be nil, is told what the reader does.
func New(dir string, log func(message string)) *Reader {
	if log == nil {
		log = func(string) {}
	}
	return &Reader{sys: newSystem(log), dir: dir, log: log, wake: make(chan struct{}, 1)}
}

// Supported reports whether this system has a card reader part.
func Supported() bool { return supported }

// Card is a memory card as the system lists it.
type Card struct {
	// ID is the system's name for it: "disk4" on macOS, the number of
	// the drive on Windows, "sdb" on Linux.
	ID string `json:"id"`
	// Name is what the reader, or the card, calls itself.
	Name string `json:"name"`
	// Size is in bytes, and BlockSize the size of its sectors.
	Size      uint64 `json:"size"`
	BlockSize int    `json:"blockSize"`
	Kind      Kind   `json:"kind"`
	// ReadOnly is whether the card's write-protect switch is on.
	ReadOnly bool `json:"readOnly"`
	// Unsure is a disk that may be a card or a drive: the reader takes
	// it for the card only when it is chosen, with Choose or Select.
	Unsure bool `json:"unsure,omitempty"`
	// PCIe is the fastest PCI Express generation the card can run at, as
	// the card itself says: 3 for a CFexpress 2.0 card, 4 for a CFexpress
	// 4.0 one. It is 0 when the reader does not show it: only a reader on
	// Thunderbolt or USB4, in a port of that kind, does.
	PCIe int `json:"pcie,omitempty"`
}

// cfexpress4Gen is the PCI Express generation of CFexpress 4.0 cards; those
// of CFexpress 2.0 run at generation 3 at most.
const cfexpress4Gen = 4

// CFexpress4 reports whether the card says it is a CFexpress 4.0 card, which
// the camera may not start from.
func (c Card) CFexpress4() bool { return c.PCIe >= cfexpress4Gen }

func (d disk) card() Card {
	return Card{ID: d.id, Name: d.name, Size: d.size, BlockSize: d.blockSize, Kind: d.kind, ReadOnly: d.readOnly, Unsure: d.unsure, PCIe: d.pcie}
}

// Info is what the reader found on a card.
type Info struct {
	Table Table `json:"table"`
	// Volume is the system's name for the partition the camera reads.
	Volume string `json:"volume"`
	// PartitionID is the GUID of that partition in the GPT, or "" on a
	// card with an MBR.
	PartitionID string `json:"partitionId,omitempty"`
	// VolumeID tells that file system from any other.
	VolumeID string `json:"volumeId"`
}

// List lists the memory cards in the readers of this computer, and the
// disks that may be one, which say they are Unsure.
func (r *Reader) List(ctx context.Context) ([]Card, error) {
	if r.sys == nil {
		return nil, ErrUnsupported
	}
	disks, err := r.sys.candidates(ctx)
	if err != nil {
		return nil, err
	}
	cards := make([]Card, len(disks))
	for i, d := range disks {
		cards[i] = d.card()
	}
	return cards, nil
}

// Select makes the card of that ID the one the reader's methods act on,
// for a program that does not Watch the reader. With "" it takes the one
// card there is, and fails with ErrNoCard or ErrSeveral otherwise: a disk
// that may be a card or a drive is taken only when its ID is given.
func (r *Reader) Select(ctx context.Context, id string) (Card, error) {
	if r.sys == nil {
		return Card{}, ErrUnsupported
	}
	disks, err := r.sys.candidates(ctx)
	if err != nil {
		return Card{}, err
	}
	var found *disk
	unsure := 0
	for i := range disks {
		if id == "" && disks[i].unsure {
			unsure++
			continue
		}
		if id == "" || sameID(disks[i].id, id) {
			if found != nil {
				return Card{}, ErrSeveral
			}
			found = &disks[i]
		}
	}
	if found == nil {
		if id != "" {
			return Card{}, fmt.Errorf("%w: %s is not a memory card in a reader", ErrNoCard, id)
		}
		if unsure > 0 {
			return Card{}, fmt.Errorf("%w: a disk that may be one is listed; name it if it is the card", ErrNoCard)
		}
		return Card{}, ErrNoCard
	}
	if found.unsure {
		r.log("card reader: " + found.String() + " is taken for the card, as it was named")
	}
	r.mu.Lock()
	r.card, r.info = found, cardInfo{}
	r.mu.Unlock()
	return found.card(), nil
}

// OnUnsure has fn told, while the reader is watched, of the disks that
// may be the card or may be a drive, each time they change: those of
// them the user chose are no longer told. Call it before Watch.
func (r *Reader) OnUnsure(fn func([]Card)) {
	r.mu.Lock()
	r.onUnsure = fn
	r.mu.Unlock()
}

// Choose takes a disk that may be the card for the card, as the user
// said it is, while the reader is watched: it is the card from the
// watch's next look on, for as long as it stays in the reader.
func (r *Reader) Choose(id string) error {
	r.mu.Lock()
	var found *disk
	for i := range r.unsure {
		if sameID(r.unsure[i].id, id) {
			found = &r.unsure[i]
			break
		}
	}
	if found == nil {
		r.mu.Unlock()
		return fmt.Errorf("%w: %s is not a disk that may be the card", ErrNoCard, id)
	}
	if r.chosen == nil {
		r.chosen = map[string]bool{}
	}
	r.chosen[found.key()] = true
	said := found.String()
	r.mu.Unlock()
	r.log("card reader: " + said + " was chosen as the card by the user")
	select {
	case r.wake <- struct{}{}:
	default:
	}
	return nil
}

// sort splits a listing into the disks that are cards, the chosen ones
// among them, and those that may be one, and forgets the choices of the
// disks that left. It reports whether the second have changed.
func (r *Reader) sort(listed []disk) (cards, unsure []disk, changed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	there := map[string]bool{}
	for _, d := range listed {
		there[d.key()] = true
		switch {
		case !d.unsure:
			cards = append(cards, d)
		case r.chosen[d.key()]:
			d.unsure = false
			cards = append(cards, d)
		default:
			unsure = append(unsure, d)
		}
	}
	for key := range r.chosen {
		if !there[key] {
			delete(r.chosen, key)
		}
	}
	changed = len(unsure) != len(r.unsure)
	for i := 0; !changed && i < len(unsure); i++ {
		changed = unsure[i] != r.unsure[i]
	}
	r.unsure = unsure
	return cards, unsure, changed
}

// sameID reports whether a name someone typed is a card's ID: with or
// without the directory of its device.
func sameID(id, typed string) bool {
	for _, prefix := range []string{"/dev/r", "/dev/", `\\.\PhysicalDrive`, `\\.\PHYSICALDRIVE`} {
		typed = strings.TrimPrefix(typed, prefix)
	}
	return strings.EqualFold(id, typed)
}

// Inspect reads the card's partition table and finds the partition the
// camera reads, as PartitionTable does, and tells all of it.
func (r *Reader) Inspect(ctx context.Context) (Info, error) {
	if _, err := r.PartitionTable(ctx); err != nil {
		return Info{}, err
	}
	_, info, err := r.current()
	return Info{Table: info.table, Volume: info.volume, PartitionID: info.partitionID, VolumeID: info.volumeID}, err
}

// Release lets go of what the reader holds of a card it unmounted, as the
// end of a watch does.
func (r *Reader) Release() {
	if r.sys != nil {
		r.sys.idle()
	}
}

// Describe names the card in the reader, with its size, or returns "".
func (r *Reader) Describe() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.card == nil {
		return ""
	}
	return r.card.name + " · " + formatSize(r.card.size)
}

// Card returns the card in the reader, and false when there is none.
func (r *Reader) Card() (Card, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.card == nil {
		return Card{}, false
	}
	return r.card.card(), true
}

// Watch follows the card reader until ctx is done. A disk that may be the
// card or a drive is not taken for the card until it is chosen: it is told
// to the function given to OnUnsure.
func (r *Reader) Watch(ctx context.Context, fn func(present bool, kind Kind)) {
	if r.sys == nil {
		fn(false, KindUnknown)
		return
	}
	r.mu.Lock()
	r.unsure = nil
	r.mu.Unlock()
	go func() {
		defer r.sys.idle()
		var failed string
		first := true
		for {
			listed, err := r.sys.candidates(ctx)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				// Said once, not every time the reader looks.
				if failed != err.Error() {
					failed = err.Error()
					r.log("card reader: " + failed)
				}
			} else {
				failed = ""
			}
			// A listing that failed says nothing of the card: only
			// the first of a watch, which has to say how things are,
			// takes it for no card.
			if err == nil || first {
				cards, unsure, changed := r.sort(listed)
				r.update(cards, first, fn)
				r.mu.Lock()
				tell := r.onUnsure
				r.mu.Unlock()
				if tell != nil && (changed || first) {
					list := make([]Card, len(unsure))
					for i, d := range unsure {
						list[i] = d.card()
					}
					tell(list)
				}
				first = false
			}
			select {
			case <-ctx.Done():
				return
			case <-r.wake:
			case <-time.After(pollEvery):
			}
		}
	}()
}

// update takes a listing of the cards, and tells fn what changed, or, for
// the first listing of a watch, how things are.
//
// The card in the reader stays the card while it is listed. Another disk
// becomes the card only when it is the one disk listed: of several the
// reader takes none, and a disk that was there beside the card is not
// taken in its place when the card leaves.
func (r *Reader) update(cards []disk, first bool, fn func(bool, Kind)) {
	key := disk.key

	r.mu.Lock()
	if first {
		r.bystanders = nil
	}
	was := r.card
	var now *disk
	if was != nil {
		for i := range cards {
			if cards[i].same(*was) {
				now = was
				break
			}
		}
	}
	gone := was != nil && now == nil
	if now == nil && len(cards) == 1 && !r.bystanders[key(cards[0])] {
		now = &cards[0]
	}
	several := now == nil && len(cards) > 1
	said := r.several
	r.several = several

	// Who stands by, for the next listing: the disks beside the card, and
	// those that stood by already and are still there.
	bystanders := map[string]bool{}
	for _, c := range cards {
		if (now != nil && !c.same(*now)) || r.bystanders[key(c)] {
			bystanders[key(c)] = true
		}
	}
	r.bystanders = bystanders
	if now != was {
		r.card, r.info = now, cardInfo{}
	}
	r.mu.Unlock()

	if gone {
		r.log("card reader: " + was.id + " is gone")
		fn(false, was.kind)
	}
	if several && !said {
		names := make([]string, len(cards))
		for i, c := range cards {
			names[i] = c.String()
		}
		r.log("card reader: more than one disk could be the card: " + strings.Join(names, ", ") + ". Leave only the card in.")
	}
	switch {
	// A watch that starts is told the card that is there already, also
	// the one an earlier watch saw come.
	case now != nil && (now != was || first):
		r.log("card reader: using " + now.String())
		fn(true, now.kind)
	case now == nil && first && !gone:
		fn(false, KindUnknown)
	}
}

// current returns the card in the reader.
func (r *Reader) current() (disk, cardInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.card == nil {
		return disk{}, cardInfo{}, ErrNoCard
	}
	return *r.card, r.info, nil
}

// remember keeps what was read of a card, if it still is the card.
func (r *Reader) remember(d disk, info cardInfo) {
	r.mu.Lock()
	if r.card != nil && r.card.same(d) {
		r.info = info
	}
	r.mu.Unlock()
}

// PartitionTable reads which partition table the card has.
func (r *Reader) PartitionTable(ctx context.Context) (Table, error) {
	d, _, err := r.current()
	if err != nil {
		return "", err
	}
	if d.readOnly {
		return "", errWriteProtected
	}
	// What makes a card one the camera cannot start from at all is said
	// first: no partition table makes it one it can.
	if err := unfitDisk(d); err != nil {
		return "", err
	}
	info, err := r.sys.inspect(ctx, d)
	if err != nil {
		return "", unusable(err)
	}
	if err := unfitFS(info); err != nil {
		return "", err
	}
	r.remember(d, info)
	return info.table, nil
}

// checked returns the card in the reader, read again: the card that was
// read before, by its file system, or partition.ErrChanged.
func (r *Reader) checked(ctx context.Context) (disk, cardInfo, error) {
	d, info, err := r.current()
	if err != nil {
		return d, info, err
	}
	if info.volume == "" {
		return d, info, errors.New("the card's partition table was not read")
	}
	now, err := r.sys.inspect(ctx, d)
	if err != nil {
		return d, info, err
	}
	if now.volumeID == "" || now.volumeID != info.volumeID {
		return d, info, partition.ErrChanged
	}
	r.remember(d, now)
	return d, now, nil
}

// AddMBR turns a card that has a GPT only into one with an MBR.
func (r *Reader) AddMBR(ctx context.Context) error {
	d, info, err := r.checked(ctx)
	if err != nil {
		return err
	}
	if info.table == TableMBR {
		return nil
	}
	r.log("card reader: adding an MBR to " + d.String())
	if err := r.sys.addMBR(ctx, d, info, func(regions []partition.Region) error { return r.keep(d, regions) }); err != nil {
		// What only the card's own sectors tell, which some systems let
		// the app read only now: a card for its owner to format.
		return unusable(err)
	}
	// The card is read again: the system reads the new table, and names
	// the card's volume anew, in its own time.
	var after cardInfo
	deadline := time.Now().Add(20 * time.Second)
	for {
		after, err = r.sys.inspect(ctx, d)
		if err == nil && after.table == TableMBR && after.volumeID == info.volumeID {
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			switch {
			case err == nil && after.table == TableMBR:
				// An MBR, but not the file system that was there.
				err = partition.ErrChanged
			case err == nil:
				err = errors.New("the system still takes it for a GPT card")
			}
			return fmt.Errorf("the card after adding the MBR: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	r.remember(d, after)
	return nil
}

// keep saves the sectors of a card that are about to be replaced, as they
// are, in the reader's directory: a line that says what the file is, then
// for each run of sectors its first sector and its length in bytes, both
// as 8 bytes little-endian, and the bytes themselves.
func (r *Reader) keep(d disk, regions []partition.Region) error {
	path, err := SaveRegions(r.dir, d.id, d.blockSize, d.size, regions)
	if err != nil {
		return err
	}
	r.log("card reader: the card's partition tables, as they were, are kept in " + path)
	return nil
}

// SaveRegions writes the sectors of a card, or of an image of one, that
// are about to be replaced to a new file in the directory
// "replaced-sectors" of dir, in the form keep describes, and returns the
// file. name is what the card is called.
func SaveRegions(dir, name string, blockSize int, size uint64, regions []partition.Region) (string, error) {
	dir = filepath.Join(dir, "replaced-sectors")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	data := []byte(fmt.Sprintf("ZFlashKit: sectors of %d bytes replaced on a card of %d bytes\n", blockSize, size))
	for _, region := range regions {
		data = binary.LittleEndian.AppendUint64(data, region.LBA)
		data = binary.LittleEndian.AppendUint64(data, uint64(len(region.Data)))
		data = append(data, region.Data...)
	}
	file := fmt.Sprintf("%s-%s-%d-bytes.bin", time.Now().Format("20060102-150405"), safeName(name), size)
	path := filepath.Join(dir, file)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// MountPoint returns the root directory of the card's file system,
// mounting it if it is not.
func (r *Reader) MountPoint(ctx context.Context) (string, error) {
	d, info, err := r.checked(ctx)
	if err != nil {
		return "", err
	}
	return r.sys.mountPoint(ctx, d, info)
}

// Copy copies the file at path to the root of the card's file system,
// under its own name. progress, which may be nil, is told how far it is.
func (r *Reader) Copy(ctx context.Context, path string, progress func(percent int)) error {
	if progress == nil {
		progress = func(int) {}
	}
	d, info, err := r.checked(ctx)
	if err != nil {
		return err
	}
	if info.table != TableMBR {
		return errors.New("the card has no MBR")
	}
	dir, err := r.sys.mountPoint(ctx, d, info)
	if err != nil {
		return err
	}
	// The root of a volume ends with its separator, and is not a path
	// to clean: on Windows it may be the volume's own name.
	dst := strings.TrimSuffix(dir, string(os.PathSeparator)) + string(os.PathSeparator) + filepath.Base(path)
	r.log("card reader: copying to " + dst)
	return copyFile(ctx, path, dst, progress)
}

// Unmount makes the card safe to remove.
func (r *Reader) Unmount(ctx context.Context) error {
	d, info, err := r.checked(ctx)
	if err != nil {
		return err
	}
	return r.sys.unmount(ctx, d, info)
}

// copyFile copies src to dst and makes it reach the disk, telling how far
// it is. It writes beside dst and puts the file in its place once it is
// whole, so that what is in the way at dst, a link as well, is replaced
// and never written through; and it leaves nothing behind when it fails.
func copyFile(ctx context.Context, src, dst string, progress func(percent int)) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	stat, err := in.Stat()
	if err != nil {
		return err
	}
	if !stat.Mode().IsRegular() {
		return fmt.Errorf("%s is not a file", src)
	}
	if there, err := os.Lstat(dst); err == nil {
		if there.IsDir() {
			return fmt.Errorf("%s is a folder", dst)
		}
		if os.SameFile(stat, there) {
			// The file the user chose lies on the card already,
			// where it is to be: writing it would empty it.
			progress(100)
			return nil
		}
	}

	tmp := dst + ".zflashkit-copy"
	os.Remove(tmp) // what a copy that was cut short left
	tidy(tmp)
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			out.Close()
		}
		if err != nil {
			os.Remove(tmp)
			tidy(tmp)
		}
	}()

	total, done, last := stat.Size(), int64(0), -1
	report := func() {
		percent := 100
		if total > 0 {
			percent = int(done * 100 / total)
		}
		// 100 is said once the file is in its place on the card.
		if percent > 99 {
			percent = 99
		}
		if percent != last {
			last = percent
			progress(percent)
		}
	}
	report()
	buf := make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := in.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				return werr
			}
			done += int64(n)
			report()
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if done != total {
		return io.ErrUnexpectedEOF
	}
	if err := syncFile(out); err != nil {
		return err
	}
	closed = true
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	tidy(dst)
	progress(100)
	return nil
}

// kindOf tells an SD card from a CFexpress one by what its reader calls
// itself, as far as it says.
func kindOf(names ...string) Kind {
	name := " " + strings.ToLower(strings.Join(names, " ")) + " "
	for _, mark := range []string{"cfexpress", "cfx", "xqd", "cfast"} {
		if strings.Contains(name, mark) {
			return KindCFexpressB
		}
	}
	for _, mark := range []string{"secure digital", "sdxc", "sdhc", "sduc", "microsd", "micro sd", "mmc", " sd ", " sd/", "/sd ", "-sd ", "sd card", "sd reader", "sd-card", "uhs-"} {
		if strings.Contains(name, mark) {
			return KindSD
		}
	}
	return KindUnknown
}

// namedCFexpress reports whether a reader calls itself a CFexpress or XQD
// reader, or a card reader at all, or a card in it calls itself by a
// CFexpress card's model: the readers whose cards systems take for fixed
// disks, and their cards.
func namedCFexpress(names ...string) bool {
	name := strings.ToLower(strings.Join(names, " "))
	for _, mark := range []string{"cfexpress", "xqd", "card reader", "cardreader", "card-reader"} {
		if strings.Contains(name, mark) {
			return true
		}
	}
	for _, word := range strings.FieldsFunc(name, func(r rune) bool { return r == ' ' || r == '_' || r == ',' }) {
		// Sony, SanDisk, Nikon, Lexar, ProGrade and Delkin cards.
		for _, model := range []string{"ceb-g", "sdcfe", "mc-cf", "lcxex", "pgcfx", "dcfx"} {
			if strings.HasPrefix(word, model) {
				return true
			}
		}
	}
	return false
}

// cameraFolder is a folder of DCIM a Nikon camera makes: 100NCZ_8,
// 100NIKON, 100NCD.
var cameraFolder = regexp.MustCompile(`^[1-9][0-9]{2}(NCZ_|NIKON|NCD)`)

// cameraFolders reports whether the root of one of these file systems has
// the folders of a Nikon camera's pictures: a card that was in one.
func cameraFolders(roots ...string) bool {
	for _, root := range roots {
		if root == "" {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(root, "DCIM"))
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() && cameraFolder.MatchString(e.Name()) {
				return true
			}
		}
	}
	return false
}

// safeName keeps the letters and digits of a name, for a file name.
func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, s)
}

// formatSize writes a size as cards are sold: 256.0 GB.
func formatSize(bytes uint64) string {
	switch {
	case bytes >= 1e12:
		return fmt.Sprintf("%.1f TB", float64(bytes)/1e12)
	case bytes >= 1e9:
		return fmt.Sprintf("%.1f GB", float64(bytes)/1e9)
	case bytes >= 1e6:
		return fmt.Sprintf("%.1f MB", float64(bytes)/1e6)
	}
	return fmt.Sprintf("%d bytes", bytes)
}

// fileDevice is a disk opened as a file, read and written by its sectors.
type fileDevice struct {
	f         *os.File
	blockSize int
	blocks    uint64
	// sync makes what was written reach the disk; nil when writes go
	// straight to it.
	sync func() error
}

func (d fileDevice) ReadAt(p []byte, off int64) (int, error)  { return d.f.ReadAt(p, off) }
func (d fileDevice) WriteAt(p []byte, off int64) (int, error) { return d.f.WriteAt(p, off) }
func (d fileDevice) BlockSize() int                           { return d.blockSize }
func (d fileDevice) Blocks() uint64                           { return d.blocks }
func (d fileDevice) Sync() error {
	if d.sync == nil {
		return nil
	}
	return d.sync()
}

var _ partition.Device = fileDevice{}

// Image is an image of a card in a file, read and written as a card is:
// what package partition does to a card, it does to an image, on any
// system and without a card.
type Image struct {
	fileDevice
	// Path is the file, and Size its size in bytes.
	Path string
	Size uint64
}

// OpenImage opens an image of a card, with sectors of 512 bytes, to read
// it, or to write it as well.
func OpenImage(path string, write bool) (*Image, error) {
	mode := os.O_RDONLY
	if write {
		mode = os.O_RDWR
	}
	f, err := os.OpenFile(path, mode, 0)
	if err != nil {
		return nil, err
	}
	stat, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	size := stat.Size()
	if !stat.Mode().IsRegular() || size < 2*partition.MBRSize || size%partition.MBRSize != 0 {
		f.Close()
		return nil, fmt.Errorf("%s is not an image of a card: a file of whole sectors of %d bytes", path, partition.MBRSize)
	}
	return &Image{
		fileDevice: fileDevice{f: f, blockSize: partition.MBRSize, blocks: uint64(size) / partition.MBRSize, sync: f.Sync},
		Path:       path,
		Size:       uint64(size),
	}, nil
}

// Close closes the image's file.
func (i *Image) Close() error { return i.f.Close() }
