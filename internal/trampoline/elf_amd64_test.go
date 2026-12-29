//go:build linux

package trampoline

import _ "embed"

// trampolineELF is the linked ELF that the payload was flattened from. It is
// only embedded here, in the test binary.
//
//go:embed trampoline_amd64.elf
var trampolineELF []byte
