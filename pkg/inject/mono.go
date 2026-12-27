//go:build linux

package inject

import (
	"encoding/binary"
	"github.com/bkaznowski/epochd/pkg/procmem"
	"golang.org/x/sys/unix"
	"os"
	"strconv"
)

// JumpMono is an experiment: moves CLOCK_MONOTONIC forward by sec in total.
func (h *Handle) JumpMono(sec int64) error {
	b := make([]byte, 16)
	binary.LittleEndian.PutUint64(b, 1)
	binary.LittleEndian.PutUint64(b[8:], uint64(sec))
	_, err := procmem.WriteMem(h.PID, h.StateAddr-32, b)
	return err
}

func SignalThreads(pid int, sig unix.Signal) (n int) {
	es, _ := os.ReadDir("/proc/" + strconv.Itoa(pid) + "/task")
	for _, e := range es {
		t, _ := strconv.Atoi(e.Name())
		if unix.Tgkill(pid, t, sig) == nil {
			n++
		}
	}
	return
}
