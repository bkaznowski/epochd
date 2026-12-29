//go:build linux

package trampoline

import _ "embed"

// Payload is the code injected into a target, followed by its state struct.
//
//go:embed trampoline_amd64.bin
var Payload []byte
