//go:build linux

package procmem

import (
	"bytes"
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
	if err := tr.PokeText(ip, trapInsn); err != nil {
		t.Fatal(err)
	}
	if err := tr.ContUntilTrap(); err != nil {
		t.Fatalf("ContUntilTrap: %v", err)
	}
	if err := tr.PokeText(ip, orig); err != nil {
		t.Fatal(err)
	}
}

// A SIGTRAP that somebody sends just before the thread reaches the trap takes the place of
// the one for the trap: the kernel keeps one of each. The thread must stop there all the
// same, and the program get what was sent. That is rare, so this puts the thread where it
// is then: past the trap, with only the SIGTRAP that was sent.
func TestTrapWhenASentSIGTRAPStandsForIt(t *testing.T) {
	pid := startSleep(t)
	tr := seizeToDrive(t, pid)
	regs, err := tr.GetRegs()
	if err != nil {
		t.Fatal(err)
	}
	ip := instructionPointer(regs) &^ 15
	code := bytes.Repeat(trapInsn, 32/len(trapInsn)) // it stops at the next one if it goes on
	if err := tr.PokeText(ip, code); err != nil {
		t.Fatal(err)
	}
	driven := *regs
	noRestart(&driven)
	want := ip + trapAdvance
	setInstructionPointer(&driven, want)
	if err := tr.SetRegs(&driven); err != nil {
		t.Fatal(err)
	}
	if err := unix.Tgkill(pid, pid, unix.SIGTRAP); err != nil {
		t.Fatal(err)
	}
	if err := tr.ContUntilTrap(); err != nil {
		t.Fatal(err)
	}
	at, err := tr.GetRegs()
	if err != nil {
		t.Fatal(err)
	}
	if got := instructionPointer(at); got != want {
		t.Errorf("the thread went on for %d bytes after the trap", got-want)
	}
	if err := tr.RequeueSignals(); err != nil {
		t.Fatal(err)
	}
	if own := peekSignals(t, tr, 0); len(own) != 1 || own[0].signo != int32(unix.SIGTRAP) {
		t.Errorf("waiting for the thread: %+v, want the SIGTRAP that was sent", own)
	}
}

// peekSignals returns the signals that wait for a stopped thread, or for its whole process.
func peekSignals(t *testing.T, tr *Tracer, shared uint32) []childInfo {
	t.Helper()
	const ptracePeekSiginfo = 0x4209
	args := struct {
		off   uint64
		flags uint32
		nr    int32
	}{flags: shared, nr: 8}
	infos := make([]childInfo, args.nr)
	err := tr.do(func() error {
		n, _, e := unix.Syscall6(unix.SYS_PTRACE, ptracePeekSiginfo, uintptr(tr.pid), uintptr(unsafe.Pointer(&args)), uintptr(unsafe.Pointer(&infos[0])), 0, 0)
		if e != 0 {
			return e
		}
		infos = infos[:n]
		return nil
	})
	if err != nil {
		t.Fatalf("PTRACE_PEEKSIGINFO: %v", err)
	}
	return infos
}

// SIGTRAP and SIGSYS get through to a thread that is driven, even if the program blocks
// them. One that waited must wait again afterwards, for whom it was sent to and with its
// value: another thread can be in sigwait for it.
func TestDrivingKeepsBlockedSignalsThatWait(t *testing.T) {
	const siQueue = -1
	for _, sig := range []unix.Signal{unix.SIGTRAP, unix.SIGSYS} {
		t.Run(unix.SignalName(sig), func(t *testing.T) {
			// A program starts with the mask of the thread that starts it.
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			blocked, old := signalSet(sig), uint64(0)
			mask := func(how int, set, old *uint64) {
				if _, _, e := syscall.RawSyscall6(syscall.SYS_RT_SIGPROCMASK, uintptr(how), uintptr(unsafe.Pointer(set)), uintptr(unsafe.Pointer(old)), 8, 0, 0); e != 0 {
					t.Fatal(e)
				}
			}
			mask(unix.SIG_BLOCK, &blocked, &old)
			pid := startSleep(t)
			mask(unix.SIG_SETMASK, &old, nil)
			if !signalPending(pid, "SigBlk", sig) {
				t.Fatal("the program does not block the signal: the scenario did not arise")
			}

			info := childInfo{signo: int32(sig), code: siQueue, pid: int32(os.Getpid()), status: 77}
			if _, _, e := unix.Syscall(unix.SYS_RT_SIGQUEUEINFO, uintptr(pid), uintptr(sig), uintptr(unsafe.Pointer(&info))); e != 0 {
				t.Fatal(e)
			}
			tr := seizeToDrive(t, pid)
			driveToTrap(t, tr)
			if err := tr.RequeueSignals(); err != nil {
				t.Fatal(err)
			}
			if own := peekSignals(t, tr, 0); len(own) != 0 {
				t.Errorf("%d signals wait for the main thread alone, want none", len(own))
			}
			all := peekSignals(t, tr, 1)
			if len(all) != 1 || all[0].signo != int32(sig) || all[0].code != siQueue || all[0].status != 77 {
				t.Errorf("waiting for the process: %+v, want signal %d with code %d and value 77", all, sig, siQueue)
			}
		})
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
