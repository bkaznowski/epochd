//go:build linux

package preload

import (
	"debug/elf"
	_ "embed"
)

//go:embed libepochd_preload_arm64.so
var library []byte

// nativeMachine is the only kind of program library can be loaded into.
const (
	nativeMachine = elf.EM_AARCH64
	nativeName    = "64-bit ARM"
)
