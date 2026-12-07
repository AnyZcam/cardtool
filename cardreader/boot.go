package cardreader

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// A camera starts ZFlashCore from a file in the root of its card whose name
// starts with SAPPLED and ends in .BIN, whatever is between them: SAPPLED.BIN,
// or SAPPLED-ZFLASHCORE-M1.BIN as a release is named. There has to be exactly
// one such file: with two, which one the camera takes is not for the user to
// know.
const (
	bootPrefix = "SAPPLED"
	bootSuffix = ".BIN"
	// BootName is the name the file gets when its own name is not one a
	// camera starts from.
	BootName = "SAPPLED.BIN"
	// maxBootName is how long the name may be, in bytes.
	maxBootName = 60
	// parkedName is what a file that was moved aside is called: PARK.BIN,
	// then PARK1.BIN, PARK2.BIN and so on, as ZFlashCore itself calls the
	// one it replaces.
	parkedName = "PARK"
)

// IsBootName reports whether a camera would start from a file of that name.
func IsBootName(name string) bool {
	upper := strings.ToUpper(name)
	return len(name) <= maxBootName && strings.HasPrefix(upper, bootPrefix) && strings.HasSuffix(upper, bootSuffix)
}

// bootNameOf is the name the file at path gets on the card: its own, when
// a camera starts from a file of that name, and BootName otherwise.
func bootNameOf(path string) string {
	if name := filepath.Base(path); IsBootName(name) {
		return name
	}
	return BootName
}

// CopyBoot copies the file at path to the root of the card's file system
// as the file a camera starts ZFlashCore from, and makes it the only such
// file there: the others are moved aside, to PARK.BIN, PARK1.BIN and so on,
// and none is deleted. It returns the name the file has on the card and the
// files it moved aside, as "old name -> new name". progress, which may be
// nil, is told how far the copy is.
func (r *Reader) CopyBoot(ctx context.Context, path string, progress func(percent int)) (name string, parked []string, err error) {
	if progress == nil {
		progress = func(int) {}
	}
	d, info, err := r.checked(ctx)
	if err != nil {
		return "", nil, err
	}
	if info.table != TableMBR {
		return "", nil, errors.New("the card has no MBR")
	}
	dir, err := r.sys.mountPoint(ctx, d, info)
	if err != nil {
		return "", nil, err
	}
	// The root of a volume ends with its separator, and is not a path
	// to clean: on Windows it may be the volume's own name.
	root := strings.TrimSuffix(dir, string(os.PathSeparator)) + string(os.PathSeparator)
	name = bootNameOf(path)
	r.log("card reader: copying to " + root + name)
	// The new file first: a copy that fails leaves the card as it was.
	if err := copyFile(ctx, path, root+name, progress); err != nil {
		return "", nil, err
	}
	parked, err = parkOthers(root, name)
	for _, p := range parked {
		r.log("card reader: moved aside " + p)
	}
	if err != nil {
		return name, parked, fmt.Errorf("the card has another file a camera could start from, which could not be moved aside: %w", err)
	}
	return name, parked, nil
}

// parkOthers moves aside the files of the directory root a camera could
// start from, other than the one named keep. root ends with its separator.
func parkOthers(root, keep string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	// The names that are taken, as a card's file system tells them apart:
	// whatever their case.
	taken := map[string]bool{}
	for _, e := range entries {
		taken[strings.ToUpper(e.Name())] = true
	}
	var parked []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !IsBootName(name) || strings.EqualFold(name, keep) {
			continue
		}
		to := ""
		for n := 0; ; n++ {
			to = parkedName + bootSuffix
			if n > 0 {
				to = parkedName + strconv.Itoa(n) + bootSuffix
			}
			if !taken[to] {
				break
			}
		}
		if err := os.Rename(root+name, root+to); err != nil {
			return parked, err
		}
		taken[to] = true
		parked = append(parked, name+" -> "+to)
	}
	return parked, nil
}
