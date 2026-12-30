//go:build linux

package preload

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
)

// Loaded reports whether pid has the library loaded. Its clock is then faked already,
// and the library calls the real clock_gettime, which a vDSO patch would shift a second
// time. A process whose maps cannot be read is taken to be without it: whatever is done
// to it next will fail by itself if the process is not ours to touch.
func Loaded(pid int) bool {
	f, err := os.Open(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		if bytes.Contains(sc.Bytes(), []byte(libName)) {
			return true
		}
	}
	return false
}

// ScrubEnv removes epochd's preload variables from the environment cmd will
// run with. A command started in a ptrace mode must not also load the preload
// library, which it would if the starting process is itself under a preload clock
// and cmd inherits its environment: the clock would be shifted twice.
func ScrubEnv(cmd *exec.Cmd) {
	env := cmd.Env
	if env == nil {
		env = cmd.Environ() // what the program would get anyway, with PWD set to cmd.Dir
	}
	if out, changed := StripEnv(env); changed {
		cmd.Env = out
	}
}
