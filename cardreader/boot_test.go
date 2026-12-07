package cardreader

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestBootName(t *testing.T) {
	for name, want := range map[string]bool{
		"SAPPLED.BIN":               true,
		"SAPPLED-ZFLASHCORE-M1.BIN": true,
		"sappled-new.bin":           true,
		"SAPPLED":                   false,
		"SAPPLED.BIN.bak":           false,
		"PARK.BIN":                  false,
		"MY-SAPPLED.BIN":            false,
		"SAPPLED-" + strings.Repeat("X", 60) + ".BIN": false, // longer than a camera reads
	} {
		if got := IsBootName(name); got != want {
			t.Errorf("IsBootName(%q) = %v, want %v", name, got, want)
		}
	}
	for path, want := range map[string]string{
		"/downloads/SAPPLED-ZFLASHCORE-M1.BIN":   "SAPPLED-ZFLASHCORE-M1.BIN",
		"/downloads/zflashcore-zr-SIMULATED.img": BootName,
		"/downloads/core (1).bin":                BootName,
	} {
		if got := bootNameOf(path); got != want {
			t.Errorf("bootNameOf(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestParkOthers(t *testing.T) {
	dir := t.TempDir()
	root := dir + string(os.PathSeparator)
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A card that was used before: the file an earlier setup left, one a
	// camera's own update left, files already moved aside, and others.
	write("SAPPLED-ZFLASHCORE-M1.BIN", "new")
	write("SAPPLED.BIN", "old")
	write("Sappled-old.bin", "older")
	write("PARK.BIN", "parked before")
	write("PARK2.BIN", "parked before, 2")
	write("DCIM.TXT", "a photo, say")
	if err := os.Mkdir(filepath.Join(dir, "SAPPLED-DIR.BIN"), 0o755); err != nil {
		t.Fatal(err)
	}

	parked, err := parkOthers(root, "SAPPLED-ZFLASHCORE-M1.BIN")
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(parked)
	if want := []string{"SAPPLED.BIN -> PARK1.BIN", "Sappled-old.bin -> PARK3.BIN"}; !reflect.DeepEqual(parked, want) {
		t.Errorf("parked %v, want %v", parked, want)
	}
	for name, want := range map[string]string{
		"SAPPLED-ZFLASHCORE-M1.BIN": "new", "PARK.BIN": "parked before", "PARK1.BIN": "old",
		"PARK2.BIN": "parked before, 2", "PARK3.BIN": "older", "DCIM.TXT": "a photo, say",
	} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Errorf("%s holds %q (%v), want %q", name, got, err, want)
		}
	}
	// Exactly one file a camera starts from is left, and nothing was
	// deleted.
	entries, _ := os.ReadDir(dir)
	boot := 0
	for _, e := range entries {
		if !e.IsDir() && IsBootName(e.Name()) {
			boot++
		}
	}
	if boot != 1 || len(entries) != 7 {
		t.Errorf("%d files a camera starts from, %d entries", boot, len(entries))
	}

	// A second time there is nothing to do.
	if parked, err := parkOthers(root, "SAPPLED-ZFLASHCORE-M1.BIN"); err != nil || len(parked) != 0 {
		t.Errorf("a second time: %v %v", parked, err)
	}
	// The file that is kept is found whatever the case of its name.
	if parked, err := parkOthers(root, "sappled-zflashcore-m1.bin"); err != nil || len(parked) != 0 {
		t.Errorf("another case: %v %v", parked, err)
	}
}
