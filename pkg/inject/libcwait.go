//go:build linux && amd64

package inject

import (
	"bufio"
	"bytes"
	_ "embed"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/bkaznowski/epochd/pkg/procmem"
	"github.com/bkaznowski/epochd/pkg/vdso"
	"golang.org/x/arch/x86/x86asm"
	"golang.org/x/sys/unix"
)

//go:embed libc/wait.bin
var waitBin []byte

// The state (offset, then scratch space) is the last 72 bytes of the blob.
var waitState = uintptr(len(waitBin) - 72)

// LibcWait is an experiment: the patched waits of one process.
type LibcWait struct {
	PID, Sites, Skipped, Moved, Early int
	page                              uintptr
	entry                             uintptr // of the vDSO, for remote calls
}

var waitNR = map[uint32]bool{230: true, 35: true, 202: true, 232: true, 281: true, 7: true, 271: true, 270: true}

type site struct {
	mov, end uintptr
	nr       uint32
	between  []byte
}

// straight reports whether in can be copied elsewhere and leaves eax alone.
func straight(in x86asm.Inst) bool {
	op := in.Op.String()
	if strings.HasPrefix(op, "J") || op == "CALL" || op == "RET" || op == "PUSH" || op == "POP" {
		return false
	}
	for _, a := range in.Args {
		if m, ok := a.(x86asm.Mem); ok && m.Base == x86asm.RIP {
			return false
		}
		if r, ok := a.(x86asm.Reg); ok && (r == x86asm.EAX || r == x86asm.RAX || r == x86asm.AL) {
			return false
		}
	}
	return true
}

func findSites(code []byte, base uintptr) (out []site, skipped int) {
	for i := 0; i+7 <= len(code); i++ {
		if code[i] != 0xb8 {
			continue
		}
		nr := binary.LittleEndian.Uint32(code[i+1:])
		if !waitNR[nr] {
			continue
		}
		j, ok := i+5, false
		for n := 0; n < 6 && j+2 <= len(code); n++ {
			if code[j] == 0x0f && code[j+1] == 0x05 {
				ok = true
				break
			}
			in, err := x86asm.Decode(code[j:], 64)
			if err != nil || !straight(in) {
				break
			}
			j += in.Len
		}
		if !ok {
			skipped++
			continue
		}
		out = append(out, site{base + uintptr(i), base + uintptr(j) + 2, nr, bytes.Clone(code[i+5 : j])})
	}
	return
}

// PatchLibc redirects the timed waits in pid's libc.
func PatchLibc(pid int) (*LibcWait, error) {
	tr := procmem.NewTracer()
	defer tr.Close()
	if err := tr.Seize(pid); err != nil {
		return nil, err
	}
	defer tr.Detach()
	defer tr.RequeueSignals()
	return patchWith(tr, pid)
}

// StartPatched starts cmd and patches its libc before any of the program's own code runs:
// it stops it at its entry point, when the dynamic loader has just finished.
func StartPatched(cmd *exec.Cmd) (*LibcWait, error) {
	tr := procmem.NewTracer()
	defer tr.Close()
	pid, err := tr.StartAndFollowChild(cmd)
	if err != nil {
		return nil, err
	}
	defer tr.Detach()
	defer tr.RequeueSignals()
	aux, err := os.ReadFile(fmt.Sprintf("/proc/%d/auxv", pid))
	if err != nil {
		return nil, err
	}
	var entry uintptr
	for i := 0; i+16 <= len(aux); i += 16 {
		if binary.LittleEndian.Uint64(aux[i:]) == 9 { // AT_ENTRY
			entry = uintptr(binary.LittleEndian.Uint64(aux[i+8:]))
		}
	}
	orig := make([]byte, 1)
	if _, err := procmem.ReadMem(pid, entry, orig); err != nil {
		return nil, err
	}
	if err := tr.PokeText(entry, []byte{0xcc}); err != nil {
		return nil, err
	}
	if err := tr.ContUntilTrap(); err != nil {
		return nil, err
	}
	if err := tr.PokeText(entry, orig); err != nil {
		return nil, err
	}
	r, err := tr.GetRegs()
	if err != nil {
		return nil, err
	}
	if uintptr(r.Rip) != entry+1 {
		return nil, fmt.Errorf("stopped at %x, not the entry point %x", r.Rip, entry)
	}
	r.Rip = uint64(entry)
	if err := tr.SetRegs(r); err != nil {
		return nil, err
	}
	return patchWith(tr, pid)
}

func patchWith(tr *procmem.Tracer, pid int) (*LibcWait, error) {
	info, err := vdso.Locate(pid)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	w := &LibcWait{PID: pid, entry: info.ClockGettimeAddr}
	var sites []site
	var near uintptr
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var a, b uintptr
		var perm, off, dev, ino, path string
		if n, _ := fmt.Sscanf(sc.Text(), "%x-%x %s %s %s %s %s", &a, &b, &perm, &off, &dev, &ino, &path); n < 7 || perm != "r-xp" {
			continue
		}
		name := filepath.Base(path)
		if !strings.HasPrefix(name, "libc.so") && !strings.HasPrefix(name, "libc-") && !strings.HasPrefix(name, "ld-musl") {
			continue
		}
		code := make([]byte, b-a)
		if _, err := procmem.ReadMem(pid, a, code); err != nil {
			return nil, err
		}
		s, k := findSites(code, a)
		sites = append(sites, s...)
		w.Skipped += k
		near = b
	}
	if len(sites) == 0 {
		return nil, fmt.Errorf("no waits found")
	}
	if w.page, err = mapNear(tr, pid, info.ClockGettimeAddr, near); err != nil {
		return nil, err
	}
	if _, err := procmem.WriteMem(pid, w.page, waitBin); err != nil {
		return nil, err
	}
	before := map[uint64]uint64{}
	again := map[uint64]uint64{} // after a system call -> into its detour, past the copied instructions
	var detours uintptr
	used := int(pageSize)
	for _, s := range sites {
		if used+64 > int(pageSize) {
			if detours, err = mapNear(tr, pid, info.ClockGettimeAddr, near); err != nil {
				return nil, err
			}
			used = 0
		}
		at := detours + uintptr(used)
		d := bytes.Clone(s.between)
		rel := func(op byte, to uintptr) {
			from := at + uintptr(len(d)) + 5
			d = append(d, op)
			d = binary.LittleEndian.AppendUint32(d, uint32(int32(int64(to)-int64(from))))
		}
		d = append(d, 0xb8) // mov eax, nr
		d = binary.LittleEndian.AppendUint32(d, s.nr)
		d = append(d, 0x48, 0x8d, 0x64, 0x24, 0x80) // step over the red zone
		rel(0xe8, w.page)
		d = append(d, 0x48, 0x8d, 0xa4, 0x24, 0x80, 0, 0, 0)
		rel(0xe9, s.end)
		if _, err := procmem.WriteMem(pid, at, d); err != nil {
			return nil, err
		}
		used += (len(d) + 15) &^ 15
		j := []byte{0xe9}
		j = binary.LittleEndian.AppendUint32(j, uint32(int32(int64(at)-int64(s.mov+5))))
		if err := tr.PokeText(s.mov, j); err != nil {
			return nil, err
		}
		w.Sites++
		again[uint64(s.end)] = uint64(at) + uint64(len(s.between))
		if os.Getenv("NOFIX") == "" {
			// About to make the call, or between loading its number and making it.
			for o := 0; o <= len(s.between); o++ {
				before[uint64(s.mov)+5+uint64(o)] = uint64(at) + uint64(o)
			}
		}
	}
	// Threads that are waiting already go back in, this time through the detour.
	for _, tid := range tr.Threads() {
		r, err := tr.GetRegsPID(tid)
		if err != nil {
			continue
		}
		if to, ok := before[r.Rip]; ok {
			r.Rip = to
			if err := tr.SetRegsPID(tid, r); err != nil {
				return nil, err
			}
			w.Moved++
			w.Early++
			continue
		}
		to, ok := again[r.Rip]
		if e := int64(r.Rax); !ok || int64(r.Orig_rax) < 0 || !(e == -4 || e <= -512 && e >= -516) {
			continue
		}
		if r.Orig_rax != 219 && !waitNR[uint32(r.Orig_rax)] {
			continue
		}
		r.Rip, r.Orig_rax = to, ^uint64(0)
		if err := tr.SetRegsPID(tid, r); err != nil {
			return nil, err
		}
		w.Moved++
	}
	return w, nil
}

// mapNear maps a page within reach of near, making the call at the vDSO entry at.
func mapNear(tr *procmem.Tracer, pid int, at, near uintptr) (uintptr, error) {
	gap, err := findNearbyGapFrom(pid, near, 0)
	if err != nil {
		return 0, err
	}
	return remoteMmap(tr, pid, at, gap)
}

// Jump moves the monotonic clock to sec seconds ahead in total, step more than before.
func (w *LibcWait) Jump(h *Handle, sec, step int64) error {
	tr := procmem.NewTracer()
	defer tr.Close()
	if err := tr.Seize(w.PID); err != nil {
		return err
	}
	defer tr.Detach()
	defer tr.RequeueSignals()
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, uint64(sec))
	if _, err := procmem.WriteMem(w.PID, w.page+waitState, b); err != nil {
		return err
	}
	if err := h.JumpMono(sec); err != nil {
		return err
	}
	// The interval timer that setitimer and alarm start.
	scratch := w.page + waitState + 8
	if _, err := remoteSyscall(tr, w.PID, w.entry, unix.SYS_GETITIMER, 0, uint64(scratch)); err != nil {
		return err
	}
	it := make([]byte, 32)
	if _, err := procmem.ReadMem(w.PID, scratch, it); err != nil {
		return err
	}
	left := int64(binary.LittleEndian.Uint64(it[16:]))*1e6 + int64(binary.LittleEndian.Uint64(it[24:]))
	if left == 0 {
		return nil
	}
	left = max(left-step*1e6, 1)
	binary.LittleEndian.PutUint64(it[16:], uint64(left/1e6))
	binary.LittleEndian.PutUint64(it[24:], uint64(left%1e6))
	if _, err := procmem.WriteMem(w.PID, scratch, it); err != nil {
		return err
	}
	_, err := remoteSyscall(tr, w.PID, w.entry, unix.SYS_SETITIMER, 0, uint64(scratch), 0)
	return err
}
