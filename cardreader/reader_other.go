//go:build !darwin && !windows && !linux

package cardreader

import "os"

// supported is whether this system has a card reader part.
const supported = false

// newSystem returns nil: there is no card reader part for this system.
func newSystem(log func(message string)) system { return nil }

// tidy has nothing to remove beside a file that was written.
func tidy(path string) {}

// syncFile makes a file that was written reach the disk.
func syncFile(f *os.File) error { return f.Sync() }
