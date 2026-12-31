package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/api"
)

// The agents get exactly the time that was asked for, and a frozen clock is reported so.
func TestAFrozenClockKeepsItsFraction(t *testing.T) {
	ctrl, agents, _ := newestController(t, podOf("web-1", "web", "app=container-web"))
	var got time.Time
	agents.injectFn = func(_ context.Context, _, _ string, target time.Time, _ bool) (string, error) {
		got = target
		return "handle", nil
	}
	const want = "2030-01-01T12:00:00.999000001Z"
	w := do(t, ctrl, "POST", "/timeshifts", `{"namespace":"default","labelSelector":"app=web","freeze":true,"time":"`+want+`"}`)
	var ts api.TimeshiftResponse
	decodeResponse(t, w, &ts)
	if w.Code != http.StatusCreated || ts.Time != want || got.UTC().Format(time.RFC3339Nano) != want {
		t.Errorf("%d: reported %s, sent the agent %v, want %s", w.Code, ts.Time, got, want)
	}
}

// A container that could not be given the fake time was only mentioned in the log.
func TestCreateNamesTheContainersItMissed(t *testing.T) {
	ctrl, agents, _ := newestController(t,
		podOf("web-1", "web", "app=container-one"), podOf("web-2", "web", "app=container-two"))
	agents.injectFn = func(_ context.Context, _, id string, _ time.Time, _ bool) (string, error) {
		if strings.Contains(id, "two") {
			return "", errors.New("no luck")
		}
		return "handle", nil
	}
	w := do(t, ctrl, "POST", "/timeshifts", `{"namespace":"default","labelSelector":"app=web","time":"2030-01-01T00:00:00Z"}`)
	var ts api.TimeshiftResponse
	decodeResponse(t, w, &ts)
	if len(ts.Warnings) != 1 || !strings.HasPrefix(ts.Warnings[0], "web-2/app: ") || len(ts.AppliedTo) != 1 {
		t.Errorf("%d: applied to %q, warnings %q; want a warning about web-2/app", w.Code, ts.AppliedTo, ts.Warnings)
	}
	w = do(t, ctrl, "GET", "/timeshifts/"+ts.ID, "")
	ts = api.TimeshiftResponse{}
	decodeResponse(t, w, &ts)
	if len(ts.Warnings) != 0 {
		t.Errorf("GET repeats the warnings %q", ts.Warnings)
	}
}

func TestFrozenTimeMustFitUTC(t *testing.T) {
	for _, stamp := range []string{"9999-12-31T23:30:00-01:00", "0000-01-01T00:30:00+01:00"} {
		ctrl, _, _ := newestController(t, podOf("web-1", "web", "app=container-web"))
		body := `{"namespace":"default","labelSelector":"app=web","freeze":true,"time":"` + stamp + `"}`
		if w := do(t, ctrl, "POST", "/timeshifts", body); w.Code != http.StatusBadRequest {
			t.Errorf("create %s: got %d", stamp, w.Code)
		}
		if w := do(t, ctrl, "PATCH", "/timeshifts/missing", `{"freeze":true,"time":"`+stamp+`"}`); w.Code != http.StatusBadRequest {
			t.Errorf("update %s: got %d", stamp, w.Code)
		}
	}
}

func TestTimeshiftExpiryKeepsFraction(t *testing.T) {
	start := time.Date(2030, 1, 1, 0, 0, 0, 100000000, time.UTC)
	s := timeshift{createdAt: start, expiresAt: start.Add(100 * time.Millisecond)}
	r := s.toResponse()
	if r.CreatedAt != "2030-01-01T00:00:00.1Z" || r.ExpiresAt != "2030-01-01T00:00:00.2Z" {
		t.Errorf("created %s, expires %s", r.CreatedAt, r.ExpiresAt)
	}
}

// Older controllers could persist frozen times with a non-UTC offset.
func TestAdvanceChecksUTCYearOfStoredClock(t *testing.T) {
	ctrl, _, _ := newestController(t, podOf("web-1", "web", "app=container-web"))
	target := time.Date(9999, 12, 31, 22, 30, 0, 0, time.FixedZone("west", -3600))
	s, err := ctrl.createTimeshift(t.Context(), "", "default", "app=web", target, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	w := do(t, ctrl, http.MethodPatch, "/timeshifts/"+s.id, `{"duration":"1h"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("advance into UTC year 10000 returned %d, want 400", w.Code)
	}
}
