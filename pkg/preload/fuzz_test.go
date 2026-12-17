//go:build linux

package preload

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// FuzzCheckInterposable feeds the binary checks arbitrary file contents, since they read
// executables a caller names and decide on what an ELF header says. They must not panic,
// every refusal must wrap ErrNotInterposable, and the strict check must never accept what
// the lenient one refuses.
func FuzzCheckInterposable(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte("#!/bin/sh\nexec true\n"))
	f.Add([]byte("\x7fELF"))
	f.Add([]byte("\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x03\x00\x3e\x00\x01\x00\x00\x00"))
	// Real binaries to mutate: a dynamic one, and this (static, Go) test binary.
	for _, p := range []string{"/bin/true", "/bin/sh", os.Args[0]} {
		if b, err := os.ReadFile(p); err == nil && len(b) < 4<<20 {
			f.Add(b)
		}
	}
	dir := f.TempDir()
	f.Fuzz(func(t *testing.T, data []byte) {
		path := filepath.Join(dir, "target")
		if err := os.WriteFile(path, data, 0o755); err != nil {
			t.Skip(err)
		}
		lenient := CheckInterposable(path)
		strict := CheckStrict(path)
		for name, err := range map[string]error{"CheckInterposable": lenient, "CheckStrict": strict} {
			if err != nil && !errors.Is(err, ErrNotInterposable) {
				t.Errorf("%s returned an error that does not wrap ErrNotInterposable: %v", name, err)
			}
		}
		if strict == nil && lenient != nil {
			t.Errorf("CheckStrict accepted a file that CheckInterposable refused: %v", lenient)
		}
	})
}
