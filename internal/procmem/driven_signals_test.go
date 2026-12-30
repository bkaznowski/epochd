//go:build linux

package procmem

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// trapInstruction is what makes a thread stop with a SIGTRAP.
func trapInstruction() []byte {
	if runtime.GOARCH == "arm64" {
		return []byte{0, 0, 0x20, 0xd4} // brk #0
	}
	return []byte{0xcc} // int3
}

// driveThread makes the Tracer drive its tracee in both of the ways it has: over one
// instruction, and up to a trap. It leaves the thread as it was.
func driveThread(t *testing.T, tr *Tracer) {
	t.Helper()
	regs, err := tr.GetRegs()
	if err != nil {
		t.Fatal(err)
	}
	ip := instructionPointer(regs)
	if err := tr.StepOutOf(AddrRange{ip, ip + 1}); err != nil {
		t.Fatalf("StepOutOf: %v", err)
	}
	if err := tr.SetRegs(regs); err != nil {
		t.Fatal(err)
	}
	trapHere(t, tr, ip)
	if err := tr.SetRegs(regs); err != nil {
		t.Fatal(err)
	}
}

// trapHere runs the tracee into a trap put at ip, and takes the trap away again.
func trapHere(t *testing.T, tr *Tracer, ip uintptr) {
	t.Helper()
	orig := make([]byte, 8)
	if _, err := ReadMem(tr.pid, ip, orig); err != nil {
		t.Fatal(err)
	}
	if err := tr.PokeText(ip, trapInstruction()); err != nil {
		t.Fatal(err)
	}
	if err := tr.ContUntilTrap(); err != nil {
		t.Fatalf("ContUntilTrap: %v", err)
	}
	if err := tr.PokeText(ip, orig); err != nil {
		t.Fatal(err)
	}
}

// Signals that arrive while a thread is driven must reach it afterwards as they were sent,
// however many there are.
func TestSignalsWhileDrivingArriveUnchanged(t *testing.T) {
	const sig, count = 40, 100 // a real-time signal: these queue up
	tr, _ := newTracerOffMainThread(t)
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Ptrace: true}
	pid, err := tr.StartAndFollowChild(cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() }) //nolint:errcheck

	const siQueue = -1
	for i := range count {
		info := childInfo{signo: sig, code: siQueue, pid: int32(os.Getpid()), status: int32(i)} // sigqueue's value is where status is
		if _, _, e := unix.Syscall6(unix.SYS_RT_TGSIGQUEUEINFO, uintptr(pid), uintptr(pid), sig, uintptr(unsafe.Pointer(&info)), 0, 0); e != 0 {
			t.Fatalf("rt_tgsigqueueinfo: %v", e)
		}
	}
	driveThread(t, tr)
	if err := tr.RequeueSignals(); err != nil {
		t.Fatal(err)
	}

	for i := range count {
		if err := tr.Cont(0); err != nil {
			t.Fatal(err)
		}
		var info childInfo
		err := tr.do(func() error {
			ws, err := waitStopBounded(pid, true, 10*time.Second, time.Second)
			if err != nil {
				return err
			}
			if !ws.Stopped() || ws.StopSignal() != sig {
				return fmt.Errorf("status %#x, want a stop for signal %d", uint32(ws), sig)
			}
			_, _, e := unix.Syscall6(unix.SYS_PTRACE, unix.PTRACE_GETSIGINFO, uintptr(pid), 0, uintptr(unsafe.Pointer(&info)), 0, 0)
			if e != 0 {
				return e
			}
			return nil
		})
		if err != nil {
			t.Fatalf("after %d signals: %v", i, err)
		}
		if info.code != siQueue || info.status != int32(i) || info.pid != int32(os.Getpid()) {
			t.Fatalf("signal %d arrived with code %d, value %d, from %d; want code %d, value %d, from %d",
				i, info.code, info.status, info.pid, siQueue, i, os.Getpid())
		}
	}
}

func init() {
	if os.Getenv(seizeHelperEnv) != "sigsuspend" {
		return
	}
	usr1 := make(chan os.Signal, 1)
	signal.Notify(usr1, unix.SIGUSR1)
	runtime.LockOSThread()
	set := uint64(1) << (uint(unix.SIGUSR1) - 1)
	syscall.RawSyscall6(syscall.SYS_RT_SIGPROCMASK, unix.SIG_BLOCK, uintptr(unsafe.Pointer(&set)), 0, 8, 0, 0) //nolint:errcheck
	os.Stdout.WriteString("ready\n")                                                                           //nolint:errcheck
	for {
		open := ^set                                                                     // everything but the one it waits for, such as Go's own SIGURG
		syscall.Syscall(syscall.SYS_RT_SIGSUSPEND, uintptr(unsafe.Pointer(&open)), 8, 0) //nolint:errcheck
		select {
		case <-usr1:
			os.Stdout.WriteString("got SIGUSR1\n") //nolint:errcheck
			select {}
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// A thread in sigsuspend blocks a signal until it waits for it. Driving the thread must
// leave it waiting with the same masks, and let the signal through.
func TestDrivingAThreadInSigsuspend(t *testing.T) {
	cmd, lines := startSeizeHelper(t, "sigsuspend")
	pid := cmd.Process.Pid
	waiting := func() string { // the mask of the thread once it is in sigsuspend
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			nr := strconv.Itoa(syscall.SYS_RT_SIGSUSPEND) + " "
			b, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/syscall")
			usr1Blocked, mask := signalPending(pid, "SigBlk", unix.SIGUSR1), statusField(pid, "SigBlk")
			after, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/syscall")
			// It leaves the call now and then, and has its other mask before the kernel is in it.
			if strings.HasPrefix(string(b), nr) && strings.HasPrefix(string(after), nr) && !usr1Blocked {
				return mask
			}
		}
		t.Fatal("the helper never waited in sigsuspend")
		return ""
	}
	before := waiting()

	drive := func(during func()) {
		tr := seizeForTest(t, pid)
		var mask, after uint64
		if err := tr.do(func() error { return ptraceSigmask(unix.PTRACE_GETSIGMASK, pid, &mask) }); err != nil {
			t.Fatal(err)
		}
		if err := tr.SettleSyscallRestart(); err != nil {
			t.Fatal(err)
		}
		settled, err := tr.GetRegs()
		if err != nil {
			t.Fatal(err)
		}
		during()
		driven := *settled
		noRestart(&driven)
		if err := tr.SetRegs(&driven); err != nil {
			t.Fatal(err)
		}
		trapHere(t, tr, instructionPointer(settled))
		if err := tr.SetRegs(settled); err != nil {
			t.Fatal(err)
		}
		if err := tr.do(func() error { return ptraceSigmask(unix.PTRACE_GETSIGMASK, pid, &after) }); err != nil {
			t.Fatal(err)
		}
		if after != mask {
			t.Errorf("the thread blocks %#x after it was driven, want %#x as before", after, mask)
		}
		if err := tr.Detach(); err != nil {
			t.Fatal(err)
		}
	}
	drive(func() {})
	if after := waiting(); after != before {
		t.Errorf("the thread waits with mask %s, want %s as before", after, before)
	}
	drive(func() { unix.Tgkill(pid, pid, unix.SIGUSR1) }) //nolint:errcheck
	requireLine(t, lines, "got SIGUSR1")
}
