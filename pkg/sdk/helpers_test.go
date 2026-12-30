package sdk_test

import (
	"context"
	"runtime"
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
			if n := fs.statusNotReadyCount.Load(); n > 0 {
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
