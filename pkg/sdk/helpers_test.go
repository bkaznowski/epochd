package sdk_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/sdk"
)

// fn does not return when it panics or fails the test; the timeshift must go all the same.
func TestWithTimeCleansUpWhenFnDoesNotReturn(t *testing.T) {
	for name, leave := range map[string]func(){
		"panic":   func() { panic("the test's own") },
		"FailNow": runtime.Goexit, // which is how t.FailNow leaves
	} {
		t.Run(name, func(t *testing.T) {
			client, fs := startFake(t)
			created := false
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer func() { _ = recover() }()
				_ = sdk.WithTime(context.Background(), client, "default", "app=svc", time.Now(), time.Hour,
					func(context.Context, *sdk.Timeshift) error {
						created = fs.stored != nil
						leave()
						return nil
					})
			}()
			<-done
			if !created {
				t.Fatal("fn did not run on a timeshift")
			}
			if fs.stored != nil {
				t.Error("the timeshift was left behind")
			}
		})
	}
}

func TestWithTimeTWaitsForActive(t *testing.T) {
	t.Setenv("EPOCHD_URL", "http://fake")
	client, fs := startFake(t)
	fs.statusNotReadyCount.Store(1)
	ran := false
	t.Run("inner", func(t *testing.T) {
		sdk.WithTimeT(t, client, "default", "app=svc", time.Now(), time.Hour, func(t *testing.T, _ *sdk.Timeshift) {
			ran = true
			if !fs.sentReady.Load() {
				t.Error("fn ran before the containers had the fake time")
			}
		})
	})
	if !ran {
		t.Error("fn did not run")
	}
	if fs.stored != nil {
		t.Error("the timeshift was left behind")
	}
}

// WithTime puts the clock back when fn returns, WithTimeT when the test ends.
func TestHowLongTheFakeTimeLasts(t *testing.T) {
	t.Setenv("EPOCHD_URL", "http://fake")
	client, fs := startFake(t)
	if err := sdk.WithTime(context.Background(), client, "default", "app=svc", time.Now(), time.Hour,
		func(context.Context, *sdk.Timeshift) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if fs.stored != nil {
		t.Error("the timeshift outlived fn of WithTime")
	}
	t.Run("inner", func(t *testing.T) {
		sdk.WithTimeT(t, client, "default", "app=svc", time.Now(), time.Hour, func(*testing.T, *sdk.Timeshift) {})
		if fs.stored == nil {
			t.Error("the timeshift went before the test of WithTimeT ended")
		}
	})
	if fs.stored != nil {
		t.Error("the timeshift outlived the test of WithTimeT")
	}
}

// Without a container there is nothing that fn could be right about.
func TestWithTimeDoesNotRunFnWithoutContainers(t *testing.T) {
	client, fs := startFake(t)
	fs.noContainersCount.Store(1 << 30)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := sdk.WithTime(ctx, client, "default", "app=svc", time.Now(), time.Hour,
		func(context.Context, *sdk.Timeshift) error {
			t.Error("fn ran although the timeshift has no containers")
			return nil
		})
	if err == nil || !strings.Contains(err.Error(), "no containers") {
		t.Errorf("WithTime: %v, want an error that there are no containers", err)
	}
	if fs.stored != nil {
		t.Error("the timeshift was left behind")
	}
}

// All pods of a timeshift can go while it is waited for. That is not success.
func TestWaitForActiveNeedsAContainer(t *testing.T) {
	client, fs := startFake(t)
	ts, err := client.CreateTimeshift(context.Background(), "default", "app=svc", time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	fs.noContainersCount.Store(2)
	if err := client.WaitForActive(context.Background(), ts.ID); err != nil {
		t.Fatal(err)
	}
	if !fs.sentReady.Load() {
		t.Error("returned before a container had the fake time")
	}

	fs.noContainersCount.Store(1 << 30)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err = client.WaitForActive(ctx, ts.ID)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "no containers") {
		t.Errorf("with no containers: %v", err)
	}
}

// A timeshift that could not be deleted may still be in force, so the error has to say so
// whatever else went wrong.
func TestWithTimeReportsAFailedDelete(t *testing.T) {
	errFn := errors.New("fn failed")
	for name, tc := range map[string]struct {
		status string
		fn     error
		want   string
	}{
		"fn works":             {want: "node unreachable"},
		"fn fails":             {fn: errFn, want: "fn failed"},
		"containers not ready": {status: "refused", want: "refused"},
	} {
		t.Run(name, func(t *testing.T) {
			client, fs := startFake(t)
			fs.failDelete, fs.statusContainerError = true, tc.status
			err := sdk.WithTime(context.Background(), client, "default", "app=svc", time.Now(), time.Hour,
				func(context.Context, *sdk.Timeshift) error { return tc.fn })
			if err == nil {
				t.Fatal("no error")
			}
			for _, want := range []string{tc.want, "node unreachable", fs.stored.ID} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the error %q does not say %q", err, want)
				}
			}
			if tc.fn != nil && !errors.Is(err, tc.fn) {
				t.Errorf("%v does not wrap the error of fn", err)
			}
			var apiErr *sdk.APIError
			if !errors.As(err, &apiErr) {
				t.Errorf("%v does not wrap the error of the delete", err)
			}
		})
	}
}

// The status leaves out a container that the create did not reach, so all that tells
// about it is the warning.
func TestWithTimeNeedsEveryContainer(t *testing.T) {
	type helper = func(context.Context, *sdk.Client, string, string, time.Time, time.Duration,
		func(context.Context, *sdk.Timeshift) error) error
	for name, withTime := range map[string]helper{"WithTime": sdk.WithTime, "WithFrozenTime": sdk.WithFrozenTime} {
		t.Run(name, func(t *testing.T) {
			client, fs := startFake(t)
			fs.createWarnings = []string{"pod-b/main: node unreachable", "pod-c/main: refused"}
			err := withTime(context.Background(), client, "default", "app=svc", time.Now(), time.Hour,
				func(context.Context, *sdk.Timeshift) error {
					t.Error("fn ran although two containers are on real time")
					return nil
				})
			if err == nil {
				t.Error("no error")
			} else {
				for _, w := range fs.createWarnings {
					if !strings.Contains(err.Error(), w) {
						t.Errorf("the error %q does not say %q", err, w)
					}
				}
			}
			if fs.stored != nil {
				t.Error("the timeshift was left behind")
			}
		})
	}
}

// WithTimeT fails the test it is given, so that happens in a second run of this binary.
func TestWithTimeTNeedsEveryContainer(t *testing.T) {
	const inChild = "EPOCHD_SDK_TEST_CHILD"
	if os.Getenv(inChild) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestWithTimeTNeedsEveryContainer$", "-test.v")
		cmd.Env = append(os.Environ(), inChild+"=1")
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Error("the test passed")
		}
		for _, want := range []string{"pod-b/main: node unreachable", "fn ran: false, left behind: false"} {
			if !strings.Contains(string(out), want) {
				t.Errorf("the output does not say %q", want)
			}
		}
		if t.Failed() {
			t.Logf("%v\n%s", err, out)
		}
		return
	}

	t.Setenv("EPOCHD_URL", "http://fake")
	client, fs := startFake(t)
	fs.createWarnings = []string{"pod-b/main: node unreachable"}
	ran := false
	t.Run("inner", func(t *testing.T) {
		sdk.WithTimeT(t, client, "default", "app=svc", time.Now(), time.Hour,
			func(*testing.T, *sdk.Timeshift) { ran = true })
	})
	t.Logf("fn ran: %v, left behind: %v", ran, fs.stored != nil)
}

// Fractions of a second used to be dropped on the way to the controller.
func TestTimesKeepTheirFraction(t *testing.T) {
	client, fs := startFake(t)
	ctx := context.Background()
	target := time.Date(2030, 1, 1, 12, 0, 0, 999_000_001, time.UTC)

	ts, err := client.CreateFrozenTimeshift(ctx, "default", "app=svc", target, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !ts.Time.Equal(target) {
		t.Errorf("created at %v, want %v", ts.Time, target)
	}
	target = target.Add(time.Hour + time.Millisecond)
	if ts, err = client.FreezeTimeshift(ctx, ts.ID, target); err != nil {
		t.Fatal(err)
	}
	if !ts.Time.Equal(target) {
		t.Errorf("moved to %v (sent %s), want %v", ts.Time, fs.stored.Time, target)
	}
}
