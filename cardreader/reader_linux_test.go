package cardreader

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cardtool/partition"
)

// loopCard is an image of a card on a loop device, for the test that
// follows. It runs as root with ZFLASHKIT_DISK_TESTS=1 only, and needs
// sfdisk, losetup and the mkfs of the file system:
//
//	sudo ZFLASHKIT_DISK_TESTS=1 go test ./cardreader -run TestLoopCard -v
func loopCard(t *testing.T, label, mkfs string, args ...string) (dev string) {
	t.Helper()
	if os.Getenv("ZFLASHKIT_DISK_TESTS") == "" {
		t.Skip("set ZFLASHKIT_DISK_TESTS=1, as root, to run the tests that attach disk images")
	}
	if os.Geteuid() != 0 {
		t.Skip("the tests that attach disk images run as root")
	}
	for _, tool := range []string{"sfdisk", "losetup", mkfs} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " is not installed")
		}
	}
	run := func(stdin string, name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v: %s", name, args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	path := filepath.Join(t.TempDir(), "card.img")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, 64<<20); err != nil {
		t.Fatal(err)
	}
	typ := "EBD0A0A2-B9E5-4433-87C0-68B6B72699C7"
	if label == "dos" {
		typ = "c"
	}
	run("label: "+label+"\nstart=2048, type="+typ+"\n", "sfdisk", "--quiet", path)
	dev = run("", "losetup", "--find", "--show", "--partscan", path)
	t.Cleanup(func() {
		for _, m := range lxMounts(lxRoots{proc: "/proc"}) {
			if strings.HasPrefix(m.point, mountRoot+"/"+filepath.Base(dev)) {
				exec.Command("umount", m.point).Run()
			}
		}
		exec.Command("losetup", "--detach", dev).Run()
	})
	// Nothing below may run on anything but that image.
	if !strings.HasPrefix(dev, "/dev/loop") {
		t.Fatalf("%s is not a loop device", dev)
	}
	part := dev + "p1"
	for i := 0; i < 50; i++ {
		if _, err := os.Stat(part); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	run("", mkfs, append(args, part)...)
	t.Setenv(DeviceEnv, dev)
	return dev
}

func loopInfo(t *testing.T, dev string) partition.Info {
	t.Helper()
	f, err := os.Open(dev)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := partition.Inspect(fileDevice{f: f, blockSize: 512, blocks: 64 << 20 / 512})
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// The whole memory card step on a card with a GPT alone, with each of the
// file systems the cameras read: found, read, converted, mounted, written
// and unmounted.
func TestLoopCard(t *testing.T) {
	for name, c := range map[string]struct {
		mkfs string
		args []string
		typ  byte
	}{
		"FAT32": {"mkfs.vfat", []string{"-F", "32"}, partition.TypeFAT32LBA},
		"exFAT": {"mkfs.exfat", nil, partition.TypeExFAT},
	} {
		t.Run(name, func(t *testing.T) {
			dev := loopCard(t, "gpt", c.mkfs, c.args...)
			dir := t.TempDir()
			r := New(dir, func(m string) { t.Log(m) })
			ctx := context.Background()
			card, err := r.Select(ctx, "")
			if err != nil || "/dev/"+card.ID != dev || card.Size != 64<<20 {
				t.Fatalf("the card: %+v, %v", card, err)
			}
			info, err := r.Inspect(ctx)
			if err != nil || info.Table != TableGPT || info.Volume != card.ID+"p1" || info.VolumeID == "" {
				t.Fatalf("inspect: %+v, %v", info, err)
			}
			before := loopInfo(t, dev)

			if err := r.AddMBR(ctx); err != nil {
				t.Fatal(err)
			}
			after := loopInfo(t, dev)
			entry := after.MBR.Entries[0]
			if after.Scheme != partition.SchemeMBR || !after.Ready || after.GPT != nil || after.Leftover ||
				entry.Status != partition.Bootable || entry.Type != c.typ || uint64(entry.LBA) != before.Data.First ||
				uint64(entry.Sectors) != before.Data.Sectors() || after.FS != before.FS {
				t.Fatalf("after AddMBR: %q %+v", after.Scheme, after.MBR.Entries)
			}
			now, err := r.Inspect(ctx)
			if err != nil || now.Table != TableMBR || now.VolumeID != info.VolumeID {
				t.Fatalf("inspect after AddMBR: %+v, %v", now, err)
			}
			if kept, _ := filepath.Glob(filepath.Join(dir, "replaced-sectors", "*.bin")); len(kept) != 1 {
				t.Fatalf("kept sectors: %v", kept)
			}

			// Linux still reads the card, and a file reaches it.
			src := filepath.Join(t.TempDir(), "payload.img")
			payload := bytes.Repeat([]byte("ZFlashCore "), 300_000)
			if err := os.WriteFile(src, payload, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := r.Copy(ctx, src, nil); err != nil {
				t.Fatal(err)
			}
			mount, err := r.MountPoint(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(filepath.Join(mount, "payload.img")); err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("the file on the card: %d bytes, %v", len(got), err)
			}
			if err := r.Unmount(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(mount, "payload.img")); err == nil {
				t.Error("the card is still mounted")
			}
		})
	}
}
