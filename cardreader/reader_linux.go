package cardreader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"cardtool/partition"
)

// Linux: the cards are found from what the kernel lists in /sys, which any
// user may read (see linuxscan.go). A card's own sectors are read and
// written through its device, /dev/sdb, which takes root, or a user the
// system lets: the program is run with sudo for that. Where it may not
// read the card, it goes by what udev read of it. Volumes are mounted and
// unmounted by root itself, and through udisks for any other user.

// supported is whether this system has a card reader part.
const supported = true

// errNeedRoot is a card this user may not write.
var errNeedRoot = errors.New("changing a card's partition table takes root on Linux: run this again with sudo")

// mountRoot is where root mounts a card that is not mounted.
const mountRoot = "/run/cardtool"

type linux struct {
	log   func(message string)
	roots lxRoots

	mu sync.Mutex
	// ignored are the USB disks that were said not to be cards, so that
	// each is said once.
	ignored map[string]bool
}

func newSystem(log func(message string)) system {
	return &linux{
		log:     log,
		roots:   lxRoots{sys: "/sys", udev: "/run/udev/data", proc: "/proc", dev: "/dev"},
		ignored: map[string]bool{},
	}
}

// candidates lists the memory cards in this computer's readers.
func (s *linux) candidates(ctx context.Context) ([]disk, error) {
	if override := strings.TrimPrefix(os.Getenv(DeviceEnv), "/dev/"); override != "" {
		if strings.ContainsAny(override, "/.") {
			return nil, fmt.Errorf("%s=%q is not a disk such as sdb", DeviceEnv, override)
		}
		d, err := lxScan(s.roots, override)
		if err != nil || !usable(d) {
			return nil, nil // the disk named is not there (yet)
		}
		return []disk{lxCard(d)}, nil
	}
	mounts := lxMounts(s.roots)
	var cards []disk
	seen := map[string]bool{}
	for _, d := range lxDisks(s.roots) {
		if !usable(d) {
			continue // an empty slot, or a disk this reader cannot address
		}
		if why := lxNotCard(d, mounts); why != "" {
			// Said of the disks someone may have meant as the card.
			if d.usb {
				key := fmt.Sprintf("%s/%d", d.name, d.size)
				seen[key] = true
				s.mu.Lock()
				said := s.ignored[key]
				s.ignored[key] = true
				s.mu.Unlock()
				if !said {
					s.log("card reader: " + lxCard(d).String() + " is not taken for a memory card: " + why)
				}
			}
			continue
		}
		cards = append(cards, lxCard(d))
	}
	s.mu.Lock()
	for key := range s.ignored {
		if !seen[key] {
			delete(s.ignored, key)
		}
	}
	s.mu.Unlock()
	return cards, nil
}

func usable(d lxDisk) bool {
	return d.size != 0 && d.blockSize >= partition.MBRSize && d.blockSize%partition.MBRSize == 0
}

func (s *linux) path(name string) string { return filepath.Join(s.roots.dev, name) }

// scan reads the card again, as the kernel lists it now.
func (s *linux) scan(d disk) (lxDisk, error) {
	now, err := lxScan(s.roots, d.id)
	if err != nil || now.size != d.size {
		return now, partition.ErrChanged
	}
	return now, nil
}

// device is a card's device as package partition reads it.
func device(f *os.File, d disk) fileDevice {
	return fileDevice{f: f, blockSize: d.blockSize, blocks: d.size / uint64(d.blockSize), sync: f.Sync}
}

// inspect tells the card's partition table and the partition the camera
// reads: from the card's own sectors where this user may read them, else
// from what udev read of them. It writes nothing.
func (s *linux) inspect(ctx context.Context, d disk) (cardInfo, error) {
	// A card that was just inserted, or whose table was just written,
	// gets its partitions a moment later.
	for attempt := 0; ; attempt++ {
		info, untold, err := s.inspectOnce(d)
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

// inspectOnce is inspect as things are now. untold is whether the kernel
// has not listed yet what the card holds.
func (s *linux) inspectOnce(d disk) (info cardInfo, untold bool, err error) {
	now, err := s.scan(d)
	if err != nil {
		return info, false, err
	}
	f, err := os.Open(s.path(d.id))
	if err != nil {
		if !errors.Is(err, os.ErrPermission) {
			return info, false, err
		}
		info, told, err := lxInspect(s.roots, now)
		if !told {
			return info, false, fmt.Errorf("the card cannot be read: %s is root's to read, and udev tells nothing of it: run this again with sudo", s.path(d.id))
		}
		return info, false, err
	}
	defer f.Close()
	dev := device(f, d)
	raw, err := partition.Inspect(dev)
	if err != nil {
		return info, false, err
	}
	info.table = TableGPT
	if raw.Ready {
		info.table = TableMBR
	} else {
		info.partitionID = raw.Data.ID.String()
	}
	if raw.Leftover {
		s.log("card reader: " + leftoverGPT)
	}
	boot := make([]byte, d.blockSize)
	if _, err := dev.ReadAt(boot, int64(raw.Data.First)*int64(d.blockSize)); err != nil {
		return info, false, err
	}
	info.volumeID = lxSerial(boot, raw.FS)
	// The partition as the kernel lists it: the one that starts where the
	// card's table says.
	for _, p := range now.parts {
		if p.start == raw.Data.First*uint64(d.blockSize) {
			info.volume = p.name
		}
	}
	if info.volume == "" {
		return info, true, errors.New("Linux has not read the card's partition table as the card has it")
	}
	return info, false, nil
}

// mounted lists where the card's partitions are mounted.
func (s *linux) mounted(d lxDisk) map[string][]lxMount {
	byPart := map[string][]lxMount{}
	for _, m := range lxMounts(s.roots) {
		if m.devno == d.devno {
			byPart[d.name] = append(byPart[d.name], m)
		}
		for _, p := range d.parts {
			if m.devno == p.devno {
				byPart[p.name] = append(byPart[p.name], m)
			}
		}
	}
	return byPart
}

// command runs a program and returns what it said when it failed.
func command(ctx context.Context, name string, args ...string) error {
	limited, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var out bytes.Buffer
	cmd := exec.CommandContext(limited, name, args...)
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		said := strings.TrimSpace(out.String())
		if len(said) > 300 {
			said = said[:300]
		}
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, said)
	}
	return nil
}

// unmountAll unmounts every volume of the card: root does it itself, any
// other user asks udisks.
func (s *linux) unmountAll(ctx context.Context, d lxDisk) error {
	for name, mounts := range s.mounted(d) {
		if os.Geteuid() != 0 {
			if err := command(ctx, "udisksctl", "unmount", "--no-user-interaction", "-b", s.path(name)); err != nil {
				return err
			}
			continue
		}
		for _, m := range mounts {
			if err := unix.Unmount(m.point, 0); err != nil {
				if errors.Is(err, unix.EBUSY) {
					return fmt.Errorf("%s: %w", m.point, errBusy)
				}
				return fmt.Errorf("unmounting %s: %w", m.point, err)
			}
			// The directory root made for it goes with it.
			if filepath.Dir(m.point) == mountRoot {
				os.Remove(m.point)
			}
		}
	}
	return nil
}

// errBusy is a card another program has files open on.
var errBusy = errors.New("the card is in use by another program")

// checkDevice makes sure an open device is the card the reader means: the
// device of that name, of that size. Names such as sdb are given to the
// next disk when a card leaves.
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
	if !aok || !bok || opened.Mode()&os.ModeDevice == 0 || a.Rdev != b.Rdev {
		return partition.ErrChanged
	}
	var size uint64
	var blockSize int32
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), unix.BLKGETSIZE64, uintptr(unsafe.Pointer(&size))); errno != 0 {
		return errno
	}
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), unix.BLKSSZGET, uintptr(unsafe.Pointer(&blockSize))); errno != 0 {
		return errno
	}
	if int(blockSize) != d.blockSize || size != d.size {
		return partition.ErrChanged
	}
	return nil
}

// addMBR turns a card with a GPT into one with an MBR. The card's volumes
// are unmounted while its partition tables are written; Linux then reads
// the new table.
func (s *linux) addMBR(ctx context.Context, d disk, info cardInfo, keep func([]partition.Region) error) error {
	// Without the partition that was seen there is nothing to tell the
	// card by once it is open.
	expect, err := partition.ParseGUID(info.partitionID)
	if err != nil || expect.IsZero() {
		return partition.ErrChanged
	}
	if d.blockSize != partition.MBRSize {
		return errSectorSize
	}
	now, err := s.scan(d)
	if err != nil {
		return err
	}
	if now.readOnly {
		return errWriteProtected
	}
	path := s.path(d.id)
	// Asked before anything is unmounted: a user who may not write the
	// card is told so with the card as it was.
	if err := unix.Access(path, unix.W_OK); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return errNeedRoot
		}
		return err
	}
	if err := s.unmountAll(ctx, now); err != nil {
		return err
	}
	// Opened for itself alone, which Linux refuses while a file system of
	// the card is mounted, or another program has it so.
	var f *os.File
	for attempt := 0; ; attempt++ {
		f, err = os.OpenFile(path, os.O_RDWR|unix.O_EXCL, 0)
		if !errors.Is(err, unix.EBUSY) || attempt == 8 {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	switch {
	case errors.Is(err, unix.EBUSY):
		return errBusy
	case errors.Is(err, unix.EROFS):
		return errWriteProtected
	case errors.Is(err, os.ErrPermission):
		return errNeedRoot
	case err != nil:
		return err
	}
	defer f.Close()
	if err := checkDevice(f, path, d); err != nil {
		return err
	}
	res, err := partition.AddMBR(device(f, d), partition.Options{Expect: expect, Backup: keep})
	if err != nil {
		return err
	}
	if !res.Info.Ready {
		return errors.New("the card has no MBR after all")
	}
	// Linux reads the partition table again, and lists the card's
	// partition anew. It may be busy for a moment with the old ones.
	for attempt := 0; attempt < 10; attempt++ {
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), unix.BLKRRPART, 0)
		if errno == 0 {
			return nil
		}
		err = errno
		time.Sleep(300 * time.Millisecond)
	}
	s.log("card reader: Linux did not read the new partition table (" + err.Error() + "): take the card out and put it back")
	return nil
}

// mountPoint returns where the card's file system is mounted, mounting it
// if it is not.
func (s *linux) mountPoint(ctx context.Context, d disk, info cardInfo) (string, error) {
	for attempt := 0; ; attempt++ {
		now, err := s.scan(d)
		if err != nil {
			return "", err
		}
		for _, m := range s.mounted(now)[info.volume] {
			if m.readOnly {
				return "", fmt.Errorf("the card's file system at %s is read-only", m.point)
			}
			return m.point, nil
		}
		if attempt > 0 {
			return "", fmt.Errorf("%s did not mount", info.volume)
		}
		dev := s.path(info.volume)
		if os.Geteuid() != 0 {
			if err := command(ctx, "udisksctl", "mount", "--no-user-interaction", "-b", dev); err != nil {
				return "", err
			}
			continue
		}
		dir := filepath.Join(mountRoot, info.volume)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
		// The two file systems the camera reads, each tried as itself.
		var failed []string
		for _, fs := range []string{"exfat", "vfat"} {
			err := unix.Mount(dev, dir, fs, unix.MS_NOATIME|unix.MS_NODEV|unix.MS_NOSUID, "")
			if err == nil {
				failed = nil
				break
			}
			failed = append(failed, fs+": "+err.Error())
		}
		if failed != nil {
			os.Remove(dir)
			return "", fmt.Errorf("mounting %s: %s", dev, strings.Join(failed, "; "))
		}
	}
}

// unmount unmounts the card's volumes: what was written to them has
// reached the card. The card stays listed, so that the reader sees it
// taken out.
func (s *linux) unmount(ctx context.Context, d disk, info cardInfo) error {
	now, err := s.scan(d)
	if err != nil {
		return err
	}
	if err := s.unmountAll(ctx, now); err != nil {
		return err
	}
	// What the kernel still holds of the card itself.
	if f, err := os.Open(s.path(d.id)); err == nil {
		f.Sync()
		f.Close()
	}
	return nil
}

// idle has nothing to let go: Linux holds nothing of an unmounted card.
func (s *linux) idle() {}

// tidy has nothing to remove: Linux keeps nothing beside the files it
// writes.
func tidy(path string) {}

// syncFile makes a file that was written reach the card.
func syncFile(f *os.File) error { return f.Sync() }
