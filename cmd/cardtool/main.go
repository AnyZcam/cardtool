// Command cardtool finds the memory card in a card reader of this
// computer, tells whether a Nikon Z camera can start from it, and turns a
// card that has a GPT into one with an MBR, keeping its files. It does the
// same to an image of a card in a file, which takes no card, no reader
// and no administrator. See the README.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"cardtool/cardreader"
	"cardtool/partition"
)

const usage = `cardtool: memory cards for a Nikon Z camera to start from

  cardtool list                      the memory cards in this computer's readers
  cardtool inspect [card|image]      its partition table, and whether the camera can use it
  cardtool add-mbr [card|image]      turn a GPT card into an MBR card, keeping its files
  cardtool mount [card]              mount the card's file system and print where
  cardtool copy <file> [card]        copy a file to the root of the card's file system
  cardtool boot <file> [card]        copy ZFlashCore to the card as the file a camera starts from
  cardtool unmount [card]            make the card safe to remove
  cardtool watch                     tell when a card is put in or taken out, until interrupted

A card is named as list names it: disk4 on macOS, 2 on Windows, sdb on
Linux. Without a name, the one card there is is meant. Some CFexpress
readers show their card as a fixed disk, as a drive is shown: list marks
such a disk, and it is used only when it is named. A card in a reader on
Thunderbolt or USB4 says which PCI Express generation it runs at: list
marks a CFexpress 4.0 card, which the camera may not start from. An
image is a file that holds a card sector by sector.

  --json         answer in JSON, on standard output
  --dry-run      add-mbr: say what would be done, and write nothing
  --backup DIR   add-mbr: where the sectors it replaces are kept
                 (default: this user's cache directory)
  --no-backup    add-mbr: keep no copy of them

Exit status: 0 done, 1 failed, 2 not understood, 3 the card has to be
formatted first, 4 declined by the user, 5 no card or more than one, 6 a
card the camera cannot start from (larger than 2 TiB, sectors larger than
2048 bytes, or a FAT32 layout it does not read).
`

// The exit statuses.
const (
	exitOK = iota
	exitFailed
	exitUsage
	exitFormat
	exitCanceled
	exitNoCard
	exitUnfit
)

// options are what the command line said.
type options struct {
	json     bool
	dryRun   bool
	backup   string
	noBackup bool
	args     []string
}

// tool is one run of the command.
type tool struct {
	options
	reader *cardreader.Reader
	// log is what the reader said it did.
	log []string
}

func main() {
	// On Windows the reader starts this program again, as an
	// administrator, to add an MBR to a card: that run does it and ends.
	if code, ran := cardreader.RunHelper(os.Args[1:]); ran {
		os.Exit(code)
	}
	os.Exit(run(os.Args[1:]))
}

func run(argv []string) int {
	var opts options
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		name, value, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		switch {
		case !strings.HasPrefix(arg, "-") || arg == "-":
			opts.args = append(opts.args, arg)
		case name == "json":
			opts.json = true
		case name == "dry-run" || name == "n":
			opts.dryRun = true
		case name == "no-backup":
			opts.noBackup = true
		case name == "backup":
			if !hasValue {
				if i++; i >= len(argv) {
					fmt.Fprintln(os.Stderr, "cardtool: --backup takes a directory")
					return exitUsage
				}
				value = argv[i]
			}
			opts.backup = value
		case name == "help" || name == "h":
			fmt.Print(usage)
			return exitOK
		default:
			fmt.Fprintf(os.Stderr, "cardtool: unknown option %s (see cardtool --help)\n", arg)
			return exitUsage
		}
	}
	if len(opts.args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return exitUsage
	}
	command, rest := opts.args[0], opts.args[1:]
	opts.args = rest

	t := &tool{options: opts}
	if t.backup == "" {
		if dir, err := os.UserCacheDir(); err == nil {
			t.backup = filepath.Join(dir, "cardtool")
		} else {
			t.backup = filepath.Join(os.TempDir(), "cardtool")
		}
	}
	t.reader = cardreader.New(t.backup, func(message string) {
		t.log = append(t.log, message)
		if !t.json {
			fmt.Fprintln(os.Stderr, message)
		}
	})
	defer t.reader.Release()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	commands := map[string]struct {
		do      func(context.Context) (any, error)
		max     int
		needOne bool
	}{
		"list":    {do: t.list},
		"inspect": {do: t.inspect, max: 1},
		"add-mbr": {do: t.addMBR, max: 1},
		"mount":   {do: t.mount, max: 1},
		"copy":    {do: t.copy, max: 2, needOne: true},
		"boot":    {do: t.boot, max: 2, needOne: true},
		"unmount": {do: t.unmount, max: 1},
		"watch":   {do: t.watch},
	}
	c, ok := commands[command]
	if !ok || len(rest) > c.max || (c.needOne && len(rest) == 0) {
		fmt.Fprintf(os.Stderr, "cardtool: %s: not understood (see cardtool --help)\n", strings.TrimSpace(command+" "+strings.Join(rest, " ")))
		return exitUsage
	}
	result, err := c.do(ctx)
	if err != nil {
		return t.fail(err)
	}
	if t.json && result != nil {
		t.print(result)
	}
	return exitOK
}

// print writes a result as JSON.
func (t *tool) print(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

// say writes a line for a person, when the answer is not JSON.
func (t *tool) say(format string, args ...any) {
	if !t.json {
		fmt.Printf(format+"\n", args...)
	}
}

// failure is an error as JSON tells it.
type failure struct {
	Error string `json:"error"`
	// Code is "format", "canceled", "no-card", "several" or "failed".
	Code string `json:"code"`
	// Found is the file system a card that has to be formatted has.
	Found string   `json:"found,omitempty"`
	Log   []string `json:"log,omitempty"`
}

// fail tells an error and returns the exit status for it.
func (t *tool) fail(err error) int {
	f, status := failure{Error: err.Error(), Code: "failed", Log: t.log}, exitFailed
	var format *cardreader.FormatError
	var unfit *cardreader.UnfitError
	var none *partition.NoDataPartitionError
	switch {
	case errors.As(err, &unfit):
		f.Code, f.Found, status = "unfit", string(unfit.Why), exitUnfit
	case errors.As(err, &format):
		f.Code, f.Found, status = "format", format.Found, exitFormat
	case formatting(err):
		// What package partition says of an image no camera could use.
		f.Code, status = "format", exitFormat
		if errors.As(err, &none) {
			names := make([]string, len(none.Found))
			for i, fs := range none.Found {
				names[i] = string(fs)
			}
			f.Found = strings.Join(names, ", ")
		}
	case errors.Is(err, cardreader.ErrCanceled), errors.Is(err, context.Canceled):
		f.Code, status = "canceled", exitCanceled
	case errors.Is(err, cardreader.ErrSeveral):
		f.Code, status = "several", exitNoCard
	case errors.Is(err, cardreader.ErrNoCard):
		f.Code, status = "no-card", exitNoCard
	}
	if t.json {
		t.print(f)
	} else {
		fmt.Fprintln(os.Stderr, "cardtool:", err)
		switch {
		case status == exitFormat:
			fmt.Fprintln(os.Stderr, "cardtool: the card has to be formatted, as FAT32 or exFAT, before a camera can start from it")
		case status == exitUnfit && unfit.Why == cardreader.UnfitFormat:
			fmt.Fprintln(os.Stderr, "cardtool: the camera cannot start from the card as it is formatted: format it in the camera")
		case status == exitUnfit:
			fmt.Fprintln(os.Stderr, "cardtool: the camera cannot start from this card: use another one")
		}
	}
	return status
}

// formatting reports whether an error of package partition is of a card
// its owner has to format.
func formatting(err error) bool {
	for _, kind := range []error{
		partition.ErrNoPartitionTable, partition.ErrNoGPT, partition.ErrNoDataPartition,
		partition.ErrLayout, partition.ErrHybrid, partition.ErrInconsistent, partition.ErrBootSector,
	} {
		if errors.Is(err, kind) {
			return true
		}
	}
	return false
}

// image returns the file an argument names, if it names a file: anything
// else is the name of a card.
func image(arg string) (string, bool) {
	if arg == "" {
		return "", false
	}
	stat, err := os.Stat(arg)
	if err != nil || !stat.Mode().IsRegular() {
		return "", false
	}
	return arg, true
}

func (t *tool) arg(i int) string {
	if i < len(t.args) {
		return t.args[i]
	}
	return ""
}

func size(bytes uint64) string {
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

func describe(c cardreader.Card) string {
	kind := string(c.Kind)
	if kind == "" {
		kind = "card"
	}
	s := fmt.Sprintf("%s  %s  %s  %s", c.ID, size(c.Size), kind, c.Name)
	if c.ReadOnly {
		s += "  (write-protected)"
	}
	if c.Unsure {
		s += "  (a card or a drive: name it if it is the card)"
	}
	if c.CFexpress4() {
		s += fmt.Sprintf("  (CFexpress 4.0, PCI Express %d.0: the camera may not start from it; use a CFexpress 2.0 card)", c.PCIe)
	}
	return s
}

func (t *tool) list(ctx context.Context) (any, error) {
	cards, err := t.reader.List(ctx)
	if err != nil {
		return nil, err
	}
	if cards == nil {
		cards = []cardreader.Card{}
	}
	if len(cards) == 0 {
		t.say("no memory card in a reader")
	}
	for _, c := range cards {
		t.say("%s", describe(c))
	}
	return struct {
		Cards []cardreader.Card `json:"cards"`
		Log   []string          `json:"log,omitempty"`
	}{cards, t.log}, nil
}

// inspection is what inspect tells of a card or of an image.
type inspection struct {
	Card  *cardreader.Card `json:"card,omitempty"`
	Image string           `json:"image,omitempty"`
	// Table is "mbr" or "gpt".
	Table cardreader.Table `json:"table"`
	// Ready is whether the camera can start from it as it is.
	Ready bool `json:"ready"`
	// FileSystem is the file system the camera reads, where the tool
	// read it itself.
	FileSystem string `json:"fileSystem,omitempty"`
	// Volume is the system's name for the partition the camera reads.
	Volume      string `json:"volume,omitempty"`
	PartitionID string `json:"partitionId,omitempty"`
	VolumeID    string `json:"volumeId,omitempty"`
	// FirstSector and Sectors are where that partition lies, in an image.
	FirstSector uint64 `json:"firstSector,omitempty"`
	Sectors     uint64 `json:"sectors,omitempty"`
	// Leftover is whether an MBR card still has what is left of a GPT.
	Leftover bool     `json:"leftover,omitempty"`
	Log      []string `json:"log,omitempty"`
}

func (t *tool) tell(in inspection) {
	if in.Card != nil {
		t.say("%s", describe(*in.Card))
	} else {
		t.say("%s", in.Image)
	}
	t.say("partition table: %s", strings.ToUpper(string(in.Table)))
	if in.FileSystem != "" {
		t.say("file system: %s", in.FileSystem)
	}
	if in.Volume != "" {
		t.say("volume: %s", in.Volume)
	}
	switch {
	case in.Ready && in.Leftover:
		t.say("the camera can start from it, but may call it damaged: it has what is left of a GPT behind its MBR")
	case in.Ready:
		t.say("the camera can start from it")
	default:
		t.say("the camera cannot start from it as it is: add-mbr makes it a card it can")
	}
}

func inspectedImage(path string, info partition.Info) inspection {
	in := inspection{
		Image: path, Table: cardreader.TableGPT, Ready: info.Ready, FileSystem: string(info.FS),
		FirstSector: info.Data.First, Sectors: info.Data.Sectors(), Leftover: info.Leftover,
	}
	if info.Ready {
		in.Table = cardreader.TableMBR
	} else {
		in.PartitionID = info.Data.ID.String()
	}
	return in
}

// card selects the card an argument names and reads what it holds.
func (t *tool) card(ctx context.Context, name string) (inspection, error) {
	card, err := t.reader.Select(ctx, name)
	if err != nil {
		return inspection{}, err
	}
	info, err := t.reader.Inspect(ctx)
	if err != nil {
		return inspection{Card: &card}, err
	}
	return inspection{
		Card: &card, Table: info.Table, Ready: info.Table == cardreader.TableMBR,
		Volume: info.Volume, PartitionID: info.PartitionID, VolumeID: info.VolumeID,
	}, nil
}

func (t *tool) inspect(ctx context.Context) (any, error) {
	var in inspection
	if path, ok := image(t.arg(0)); ok {
		img, err := cardreader.OpenImage(path, false)
		if err != nil {
			return nil, err
		}
		defer img.Close()
		info, err := partition.Inspect(img)
		if err != nil {
			return nil, err
		}
		in = inspectedImage(path, info)
	} else {
		var err error
		if in, err = t.card(ctx, t.arg(0)); err != nil {
			return nil, err
		}
	}
	in.Log = t.log
	t.tell(in)
	return in, nil
}

// conversion is what add-mbr did.
type conversion struct {
	// Changed is whether the card was written. With DryRun it is whether
	// it would be.
	Changed bool `json:"changed"`
	DryRun  bool `json:"dryRun,omitempty"`
	// Backup is the file that holds the sectors that were replaced.
	Backup string     `json:"backup,omitempty"`
	Before inspection `json:"before"`
	After  inspection `json:"after"`
	Log    []string   `json:"log,omitempty"`
}

func (t *tool) addMBR(ctx context.Context) (any, error) {
	var c conversion
	c.DryRun = t.dryRun
	if path, ok := image(t.arg(0)); ok {
		img, err := cardreader.OpenImage(path, !t.dryRun)
		if err != nil {
			return nil, err
		}
		defer img.Close()
		before, err := partition.Inspect(img)
		if err != nil {
			return nil, err
		}
		c.Before, c.After = inspectedImage(path, before), inspectedImage(path, before)
		c.Changed = !before.Ready
		if c.Changed && !t.dryRun {
			res, err := partition.AddMBR(img, partition.Options{Expect: before.Data.ID, Backup: func(regions []partition.Region) error {
				if t.noBackup {
					return nil
				}
				var err error
				c.Backup, err = cardreader.SaveRegions(t.backup, filepath.Base(path), img.BlockSize(), img.Size, regions)
				return err
			}})
			if err != nil {
				return nil, err
			}
			c.Changed, c.After = res.Changed, inspectedImage(path, res.Info)
		}
	} else {
		before, err := t.card(ctx, t.arg(0))
		if err != nil {
			return nil, err
		}
		c.Before, c.After = before, before
		c.Changed = !before.Ready
		if c.Changed && !t.dryRun {
			if t.noBackup {
				return nil, errors.New("--no-backup is for images: a card's sectors are always kept")
			}
			if err := t.reader.AddMBR(ctx); err != nil {
				return nil, err
			}
			info, err := t.reader.Inspect(ctx)
			if err != nil {
				return nil, err
			}
			c.After = inspection{
				Card: before.Card, Table: info.Table, Ready: info.Table == cardreader.TableMBR,
				Volume: info.Volume, PartitionID: info.PartitionID, VolumeID: info.VolumeID,
			}
			const mark = "are kept in "
			for _, line := range t.log {
				if _, path, ok := strings.Cut(line, mark); ok {
					c.Backup = path
				}
			}
		}
	}
	c.Log = t.log
	switch {
	case !c.Changed:
		t.say("it has an MBR already: nothing to do")
	case c.DryRun:
		t.say("it has a GPT: add-mbr would give it an MBR with its %s partition as the one entry, and remove the GPT", orFileSystem(c.Before.FileSystem))
	default:
		t.say("it has an MBR now: the camera can start from it")
		if c.Backup != "" && c.Before.Image != "" {
			t.say("the sectors that were replaced are kept in %s", c.Backup)
		}
	}
	return c, nil
}

func orFileSystem(fs string) string {
	if fs == "" {
		return "FAT32 or exFAT"
	}
	return fs
}

func (t *tool) mount(ctx context.Context) (any, error) {
	in, err := t.card(ctx, t.arg(0))
	if err != nil {
		return nil, err
	}
	dir, err := t.reader.MountPoint(ctx)
	if err != nil {
		return nil, err
	}
	t.say("%s", dir)
	return struct {
		Card       *cardreader.Card `json:"card"`
		MountPoint string           `json:"mountPoint"`
		Log        []string         `json:"log,omitempty"`
	}{in.Card, dir, t.log}, nil
}

func (t *tool) copy(ctx context.Context) (any, error) {
	file := t.arg(0)
	in, err := t.card(ctx, t.arg(1))
	if err != nil {
		return nil, err
	}
	if !in.Ready {
		return nil, errors.New("the card has no MBR: add-mbr first")
	}
	err = t.reader.Copy(ctx, file, func(percent int) {
		if !t.json {
			fmt.Fprintf(os.Stderr, "\r%3d%%", percent)
		}
	})
	if !t.json {
		fmt.Fprintln(os.Stderr)
	}
	if err != nil {
		return nil, err
	}
	t.say("copied %s to the card", filepath.Base(file))
	return struct {
		Card *cardreader.Card `json:"card"`
		File string           `json:"file"`
		Log  []string         `json:"log,omitempty"`
	}{in.Card, filepath.Base(file), t.log}, nil
}

func (t *tool) unmount(ctx context.Context) (any, error) {
	in, err := t.card(ctx, t.arg(0))
	if err != nil {
		return nil, err
	}
	if err := t.reader.Unmount(ctx); err != nil {
		return nil, err
	}
	t.say("the card can be taken out")
	return struct {
		Card *cardreader.Card `json:"card"`
		Log  []string         `json:"log,omitempty"`
	}{in.Card, t.log}, nil
}

// watch tells each card that comes and goes, one line each, until it is
// interrupted.
func (t *tool) watch(ctx context.Context) (any, error) {
	if !cardreader.Supported() {
		return nil, cardreader.ErrUnsupported
	}
	enc := json.NewEncoder(os.Stdout)
	t.reader.Watch(ctx, func(present bool, kind cardreader.Kind) {
		if t.json {
			enc.Encode(struct {
				Present bool            `json:"present"`
				Kind    cardreader.Kind `json:"kind"`
				Card    string          `json:"card,omitempty"`
			}{present, kind, t.reader.Describe()})
			return
		}
		if present {
			fmt.Println("card in:", t.reader.Describe())
		} else {
			fmt.Println("no card")
		}
	})
	<-ctx.Done()
	return nil, nil
}

// boot copies ZFlashCore to the card as the one file a camera starts from.
func (t *tool) boot(ctx context.Context) (any, error) {
	file := t.arg(0)
	in, err := t.card(ctx, t.arg(1))
	if err != nil {
		return nil, err
	}
	if !in.Ready {
		return nil, errors.New("the card has no MBR: add-mbr first")
	}
	name, parked, err := t.reader.CopyBoot(ctx, file, func(percent int) {
		if !t.json {
			fmt.Fprintf(os.Stderr, "\r%3d%%", percent)
		}
	})
	if !t.json {
		fmt.Fprintln(os.Stderr)
	}
	if err != nil {
		return nil, err
	}
	t.say("copied %s to the card as %s", filepath.Base(file), name)
	for _, p := range parked {
		t.say("moved aside %s", p)
	}
	return struct {
		Card   *cardreader.Card `json:"card"`
		File   string           `json:"file"`
		Parked []string         `json:"parked,omitempty"`
		Log    []string         `json:"log,omitempty"`
	}{in.Card, name, parked, t.log}, nil
}
