//go:build linux && (amd64 || arm64)

package faketime

import (
	"bufio"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestSessionInRandomOrder calls the methods of a Session in random order and checks
// after each call that every running program reads the time the calls add up to. It looks
// for what tests written by hand do not think of, such as Stop after Prune.
//
// It tries new orders on every run, for a few seconds. A failure prints its seed;
// repeat it with EPOCHD_RANDOM_SEED. EPOCHD_RANDOM_TIME (a Go duration) runs it for longer.
func TestSessionInRandomOrder(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("needs bash, whose printf reads the clock without starting a program")
	}
	runFor := 3 * time.Second
	if v := os.Getenv("EPOCHD_RANDOM_TIME"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			t.Fatalf("EPOCHD_RANDOM_TIME: %v", err)
		}
		runFor = d
	}
	if v := os.Getenv("EPOCHD_RANDOM_SEED"); v != "" {
		seed, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			t.Fatalf("EPOCHD_RANDOM_SEED: %v", err)
		}
		for name, opts := range stopModes {
			t.Run(name, func(t *testing.T) { randomOrder(t, seed, opts) })
		}
		return
	}
	for name, opts := range stopModes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := 0
			for end := time.Now().Add(runFor); time.Now().Before(end) && !t.Failed(); n++ {
				randomOrder(t, rand.Int63(), opts)
			}
			t.Logf("%d orders", n)
		})
	}
}

// randomProgram answers each line on its input with the time it reads.
type randomProgram struct {
	cmd  *exec.Cmd
	in   io.Writer
	out  *bufio.Reader
	gone bool // stopped or killed
}

func randomOrder(t *testing.T, seed int64, opts []SessionOption) {
	r := rand.New(rand.NewSource(seed))
	var (
		steps    []string
		programs []*randomProgram
		want     = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC) // what the clock read at since
		since    = time.Now()
		frozen   bool
	)
	s := NewSession(want, opts...)
	check := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("seed %d: %s: %v\nafter: %s", seed, what, err, strings.Join(steps, ", "))
		}
	}
	now := func() time.Time {
		if frozen {
			return want
		}
		return want.Add(time.Since(since))
	}
	defer func() {
		for _, p := range programs {
			if !p.gone && r.Intn(2) == 0 {
				check("Stop at the end", s.Stop(p.cmd, syscall.SIGTERM))
			}
		}
		check("Close", s.Close())
		for _, p := range programs {
			check("Stop after Close", s.Stop(p.cmd, syscall.SIGKILL))
		}
	}()

	start := func() error {
		cmd := exec.Command("bash", "-c", `while read -r _; do printf '%(%s)T\n' -1; done`)
		in, err := cmd.StdinPipe()
		if err != nil {
			return err
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			return err
		}
		if err := s.Start(cmd); err != nil {
			return err
		}
		programs = append(programs, &randomProgram{cmd: cmd, in: in, out: bufio.NewReader(out)})
		return nil
	}
	check("Start", start())

	for i := 0; i < 14 && !t.Failed(); i++ {
		var p *randomProgram
		if len(programs) > 0 {
			p = programs[r.Intn(len(programs))]
		}
		date := time.Date(2027+r.Intn(10), 3, 4, 5, 6, 7, 0, time.UTC)
		var name string
		var err error
		switch r.Intn(9) {
		case 0:
			if len(programs) < 5 {
				name, err = "Start", start()
			}
		case 1, 2:
			name, err = "SetTime", s.SetTime(date)
			want, since, frozen = date, time.Now(), false
		case 3:
			d := time.Duration(r.Intn(1000)-300) * time.Hour
			before := now()
			name, err = "Advance", s.Advance(d)
			want, since = before.Add(d), time.Now()
		case 4:
			name, err = "Freeze", s.Freeze(date)
			want, since, frozen = date, time.Now(), true
		case 5:
			if p != nil {
				name, err = "Stop", s.Stop(p.cmd, syscall.SIGTERM)
				p.gone = true
			}
		case 6:
			name = "Prune"
			s.Prune()
		case 7:
			if p != nil {
				name = "kill"
				p.cmd.Process.Kill() //nolint:errcheck // it may have been stopped already
				p.gone = true
			}
		case 8:
			if p != nil && p.gone {
				name = "WaitPID"
				s.WaitPID(p.cmd.Process.Pid) //nolint:errcheck // it may have been collected already
			}
		}
		if name == "" {
			continue
		}
		steps = append(steps, name)
		check(name, err)
		for n, p := range programs {
			if !p.gone {
				check(fmt.Sprintf("program %d", n), p.expect(now))
			}
		}
	}
}

// expect asks the program for the time and compares it, to the second, with now.
func (p *randomProgram) expect(now func() time.Time) error {
	earliest := now()
	if _, err := io.WriteString(p.in, "\n"); err != nil {
		return err
	}
	line, err := p.out.ReadString('\n')
	if err != nil {
		return fmt.Errorf("no answer: %w", err)
	}
	latest := now()
	got, err := strconv.ParseInt(strings.TrimSpace(line), 10, 64)
	if err != nil {
		return err
	}
	if got < earliest.Unix()-1 || got > latest.Unix()+1 {
		return fmt.Errorf("reads %v, want %v", time.Unix(got, 0).UTC(), earliest)
	}
	return nil
}

// A process forked by a program that was itself started with exec has its hooks where
// that program's are, not where the first program's are.
func TestTrackedForkAfterExecFollowsTheClock(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("needs bash")
	}
	start := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	s := NewSession(start, WithTracking())
	defer s.Close() //nolint:errcheck
	// sh starts bash with exec, and bash forks a subshell, which does the reading. The
	// echo keeps each shell from replacing itself with the last command.
	cmd := exec.Command("sh", "-c", `bash -c '(while read -r _; do printf "%(%s)T\n" -1; done; :); echo' ; echo`)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(cmd); err != nil {
		t.Fatal(err)
	}
	p := &randomProgram{cmd: cmd, in: in, out: bufio.NewReader(out)}
	since := time.Now()
	if err := p.expect(func() time.Time { return start.Add(time.Since(since)) }); err != nil {
		t.Fatal(err)
	}
	for year := 2031; year < 2041; year++ {
		date := time.Date(year, 6, 1, 0, 0, 0, 0, time.UTC)
		if err := s.Freeze(date); err != nil {
			t.Fatal(err)
		}
		if err := p.expect(func() time.Time { return date }); err != nil {
			t.Fatal(err)
		}
	}
	in.Close() //nolint:errcheck
	if err := s.Stop(cmd, syscall.SIGTERM); err != nil {
		t.Error(err)
	}
}
