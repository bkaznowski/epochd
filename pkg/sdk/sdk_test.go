package sdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/api"
	"github.com/bkaznowski/epochd/pkg/sdk"
)

// ---------------------------------------------------------------------------
// Fake controller server
// ---------------------------------------------------------------------------

// fakeServer is a minimal in-process HTTP server that mimics the controller.
// It stores one timeshift at a time and is sufficient to test the SDK client.
type fakeServer struct {
	mux    *http.ServeMux
	stored *api.TimeshiftResponse // nil = not found

	// statusNotReadyCount controls how many times GET /status returns a
	// not-yet-injected response (Status: nil) before becoming ready.
	// Set before creating a timeshift; decremented atomically by the handler.
	statusNotReadyCount atomic.Int32

	// statusContainerError, if non-empty, is the Error field returned for the
	// container in every status response. Takes precedence over notReadyCount.
	statusContainerError string

	// conflictOnCreate, when true, makes POST /timeshifts return 409 Conflict.
	conflictOnCreate bool

	// createWarnings is what POST /timeshifts answers as its warnings.
	createWarnings []string

	// noContainersCount is how often the status has no containers before it has one.
	noContainersCount atomic.Int32

	// sentReady is set once a status said that the container has the fake time.
	sentReady atomic.Bool

	// failDelete makes DELETE answer 502 and keep the timeshift.
	failDelete bool

	// pods is returned by GET /resolve.
	pods []api.ResolvedPod
}

func newFakeServer() *fakeServer {
	fs := &fakeServer{mux: http.NewServeMux()}
	fs.mux.HandleFunc("GET /timeshifts", fs.handleList)
	fs.mux.HandleFunc("POST /timeshifts", fs.handleCreate)
	fs.mux.HandleFunc("GET /timeshifts/{id}", fs.handleGet)
	fs.mux.HandleFunc("PATCH /timeshifts/{id}", fs.handleUpdate)
	fs.mux.HandleFunc("DELETE /timeshifts/{id}", fs.handleDelete)
	fs.mux.HandleFunc("GET /timeshifts/{id}/status", fs.handleStatus)
	fs.mux.HandleFunc("GET /resolve", fs.handleResolve)
	return fs
}

func (fs *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fs.mux.ServeHTTP(w, r)
}

func (fs *fakeServer) handleList(w http.ResponseWriter, r *http.Request) {
	resp := api.ListTimeshiftsResponse{}
	if fs.stored != nil {
		resp.Timeshifts = []api.TimeshiftResponse{*fs.stored}
	} else {
		resp.Timeshifts = []api.TimeshiftResponse{}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (fs *fakeServer) handleCreate(w http.ResponseWriter, r *http.Request) {
	if fs.conflictOnCreate {
		writeErr(w, http.StatusConflict, "selector conflicts with existing timeshift")
		return
	}
	var req api.CreateTimeshiftRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if req.Namespace == "" || req.LabelSelector == "" {
		writeErr(w, http.StatusBadRequest, "namespace and labelSelector required")
		return
	}
	resp := &api.TimeshiftResponse{
		ID:            "test-id-1234",
		Name:          req.Name,
		Namespace:     req.Namespace,
		LabelSelector: req.LabelSelector,
		Time:          req.Time,
		Frozen:        req.Freeze,
		CreatedAt:     "2026-12-30T09:00:00Z",
		AppliedTo:     []string{"pod-a/main"},
	}
	if req.TTL != "" {
		ttl, _ := time.ParseDuration(req.TTL)
		resp.ExpiresAt = time.Now().UTC().Add(ttl).Format(time.RFC3339)
	}
	fs.stored = resp
	answer := *resp
	answer.Warnings = fs.createWarnings // only in this answer, as from the controller
	writeJSON(w, http.StatusCreated, answer)
}

func (fs *fakeServer) handleGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if fs.stored == nil || fs.stored.ID != id {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	writeJSON(w, http.StatusOK, fs.stored)
}

func (fs *fakeServer) handleUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if fs.stored == nil || fs.stored.ID != id {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	var req api.UpdateTimeshiftRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if req.Time != "" {
		fs.stored.Time = req.Time
	}
	if req.Freeze {
		fs.stored.Frozen = true
	}
	writeJSON(w, http.StatusOK, fs.stored)
}

func (fs *fakeServer) handleResolve(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, api.ResolveResponse{Pods: fs.pods})
}

func (fs *fakeServer) handleDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if fs.stored == nil || fs.stored.ID != id {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if fs.failDelete {
		writeErr(w, http.StatusBadGateway, "node unreachable")
		return
	}
	fs.stored = nil
	w.WriteHeader(http.StatusNoContent)
}

func (fs *fakeServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if fs.stored == nil || fs.stored.ID != id {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}

	if fs.noContainersCount.Add(-1) >= 0 {
		writeJSON(w, http.StatusOK, api.TimeshiftStatusResponse{ID: id, Namespace: fs.stored.Namespace})
		return
	}
	entry := api.ContainerStatusEntry{
		Pod:       "pod-a",
		Container: "main",
		NodeIP:    "10.0.0.1",
	}

	switch {
	case fs.statusContainerError != "":
		entry.Error = fs.statusContainerError
	case fs.statusNotReadyCount.Add(-1) >= 0:
		// Status nil — injection not yet confirmed; leave Status unset.
	default:
		fs.sentReady.Store(true)
		entry.Status = &api.HandleStatus{
			Generation: 0,
			LastTarget: fs.stored.Time,
			PID:        12345,
		}
	}

	writeJSON(w, http.StatusOK, api.TimeshiftStatusResponse{
		ID:         id,
		Namespace:  fs.stored.Namespace,
		Containers: []api.ContainerStatusEntry{entry},
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, api.ErrorResponse{Error: msg})
}

// startFake starts the fake server and returns the SDK client pointing at it.
func startFake(t *testing.T) (*sdk.Client, *fakeServer) {
	t.Helper()
	fs := newFakeServer()
	srv := httptest.NewServer(fs)
	t.Cleanup(srv.Close)
	return sdk.NewClient(srv.URL), fs
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestCreateTimeshift(t *testing.T) {
	client, _ := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	ts, err := client.CreateTimeshift(context.Background(), "default", "app=svc", target, time.Hour)
	if err != nil {
		t.Fatalf("CreateTimeshift: %v", err)
	}
	if ts.ID == "" {
		t.Error("expected non-empty ID")
	}
	if !ts.Time.Equal(target) {
		t.Errorf("Time: got %v want %v", ts.Time, target)
	}
	if ts.Namespace != "default" {
		t.Errorf("Namespace: got %q want %q", ts.Namespace, "default")
	}
	if len(ts.AppliedTo) == 0 {
		t.Error("expected AppliedTo to be non-empty")
	}
}

func TestGetTimeshift(t *testing.T) {
	client, _ := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	created, err := client.CreateTimeshift(context.Background(), "default", "app=svc", target, time.Hour)
	if err != nil {
		t.Fatalf("CreateTimeshift: %v", err)
	}

	got, err := client.GetTimeshift(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("GetTimeshift: %v", err)
	}
	if got.ID != created.ID {
		t.Errorf("ID mismatch: got %q want %q", got.ID, created.ID)
	}
}

func TestGetTimeshiftNotFound(t *testing.T) {
	client, _ := startFake(t)

	_, err := client.GetTimeshift(context.Background(), "no-such-id")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !sdk.IsNotFound(err) {
		t.Errorf("expected IsNotFound, got %v", err)
	}
}

func TestUpdateTimeshift(t *testing.T) {
	client, _ := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	created, err := client.CreateTimeshift(context.Background(), "default", "app=svc", target, time.Hour)
	if err != nil {
		t.Fatalf("CreateTimeshift: %v", err)
	}

	newTarget := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	updated, err := client.UpdateTimeshift(context.Background(), created.ID, newTarget)
	if err != nil {
		t.Fatalf("UpdateTimeshift: %v", err)
	}
	if !updated.Time.Equal(newTarget) {
		t.Errorf("Time after update: got %v want %v", updated.Time, newTarget)
	}
}

func TestDeleteTimeshift(t *testing.T) {
	client, _ := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	created, err := client.CreateTimeshift(context.Background(), "default", "app=svc", target, time.Hour)
	if err != nil {
		t.Fatalf("CreateTimeshift: %v", err)
	}

	if err := client.DeleteTimeshift(context.Background(), created.ID); err != nil {
		t.Fatalf("DeleteTimeshift: %v", err)
	}

	_, err = client.GetTimeshift(context.Background(), created.ID)
	if !sdk.IsNotFound(err) {
		t.Errorf("expected NotFound after delete, got %v", err)
	}
}

func TestDeleteTimeshiftNotFound(t *testing.T) {
	client, _ := startFake(t)

	err := client.DeleteTimeshift(context.Background(), "ghost")
	if !sdk.IsNotFound(err) {
		t.Errorf("expected IsNotFound, got %v", err)
	}
}

func TestAPIError(t *testing.T) {
	client, _ := startFake(t)

	_, err := client.GetTimeshift(context.Background(), "missing")
	if err == nil {
		t.Fatal("expected APIError, got nil")
	}
	ae, ok := err.(*sdk.APIError)
	if !ok {
		t.Fatalf("expected *sdk.APIError, got %T: %v", err, err)
	}
	if ae.StatusCode != http.StatusNotFound {
		t.Errorf("StatusCode: got %d want 404", ae.StatusCode)
	}
	if ae.Message == "" {
		t.Error("expected non-empty Message")
	}
}

func TestAPIErrorString(t *testing.T) {
	ae := &sdk.APIError{StatusCode: 404, Message: "not found"}
	if !strings.Contains(ae.Error(), "404") {
		t.Errorf("Error() should contain status code: %q", ae.Error())
	}
}

func TestWithTime(t *testing.T) {
	client, fs := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	var capturedID string
	err := sdk.WithTime(context.Background(), client, "default", "app=svc", target, time.Hour,
		func(ctx context.Context, ts *sdk.Timeshift) error {
			capturedID = ts.ID
			if !ts.Time.Equal(target) {
				t.Errorf("inside WithTime: Time %v != %v", ts.Time, target)
			}
			return nil
		},
	)
	if err != nil {
		t.Fatalf("WithTime: %v", err)
	}
	// timeshift must be deleted after fn returns
	if fs.stored != nil && fs.stored.ID == capturedID {
		t.Error("timeshift was not deleted after WithTime")
	}
}

func TestWithTimeCleansUpOnFnError(t *testing.T) {
	client, fs := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	sentinelErr := fmt.Errorf("test assertion failed")
	err := sdk.WithTime(context.Background(), client, "default", "app=svc", target, time.Hour,
		func(ctx context.Context, ts *sdk.Timeshift) error {
			return sentinelErr
		},
	)
	if err == nil {
		t.Fatal("expected error from WithTime, got nil")
	}
	if !strings.Contains(err.Error(), sentinelErr.Error()) {
		t.Errorf("expected fn error in WithTime error: %v", err)
	}
	// timeshift must still be deleted even though fn failed
	if fs.stored != nil {
		t.Error("timeshift was not deleted after fn error")
	}
}

func TestListTimeshiftsEmpty(t *testing.T) {
	client, _ := startFake(t)

	list, err := client.ListTimeshifts(context.Background())
	if err != nil {
		t.Fatalf("ListTimeshifts: %v", err)
	}
	if len(list) != 0 {
		t.Errorf("expected empty list, got %d entries", len(list))
	}
}

func TestListTimeshiftsAfterCreate(t *testing.T) {
	client, _ := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	created, err := client.CreateTimeshift(context.Background(), "default", "app=svc", target, time.Hour)
	if err != nil {
		t.Fatalf("CreateTimeshift: %v", err)
	}

	list, err := client.ListTimeshifts(context.Background())
	if err != nil {
		t.Fatalf("ListTimeshifts: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(list))
	}
	if list[0].ID != created.ID {
		t.Errorf("ID mismatch: got %q want %q", list[0].ID, created.ID)
	}
	if !list[0].Time.Equal(target) {
		t.Errorf("Time mismatch: got %v want %v", list[0].Time, target)
	}
}

func TestListTimeshiftsAfterDelete(t *testing.T) {
	client, _ := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	created, err := client.CreateTimeshift(context.Background(), "default", "app=svc", target, time.Hour)
	if err != nil {
		t.Fatalf("CreateTimeshift: %v", err)
	}
	if err := client.DeleteTimeshift(context.Background(), created.ID); err != nil {
		t.Fatalf("DeleteTimeshift: %v", err)
	}

	list, err := client.ListTimeshifts(context.Background())
	if err != nil {
		t.Fatalf("ListTimeshifts after delete: %v", err)
	}
	if len(list) != 0 {
		t.Errorf("expected empty list after delete, got %d entries", len(list))
	}
}

func TestCreateTimeshiftNoTTL(t *testing.T) {
	client, _ := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	ts, err := client.CreateTimeshift(context.Background(), "default", "app=svc", target, 0)
	if err != nil {
		t.Fatalf("CreateTimeshift with no TTL: %v", err)
	}
	if !ts.ExpiresAt.IsZero() {
		t.Errorf("ExpiresAt should be zero for no-TTL timeshift, got %v", ts.ExpiresAt)
	}
}

func TestWithTimeRejectsZeroTTL(t *testing.T) {
	client, _ := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	err := sdk.WithTime(context.Background(), client, "default", "app=svc", target, 0,
		func(ctx context.Context, ts *sdk.Timeshift) error { return nil },
	)
	if err == nil {
		t.Fatal("expected error for zero TTL in WithTime, got nil")
	}
}

func TestWithTimeTSkipsWithoutEnvVar(t *testing.T) {
	t.Setenv("EPOCHD_URL", "") // ensure unset
	client, _ := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	ran := false
	// WithTimeT calls t.Skip on the sub-test's T, so the fn body must not run.
	t.Run("inner", func(t *testing.T) {
		sdk.WithTimeT(t, client, "default", "app=svc", target, time.Hour,
			func(t *testing.T, ts *sdk.Timeshift) {
				ran = true
			},
		)
	})
	if ran {
		t.Error("WithTimeT fn body should not run when EPOCHD_URL is unset")
	}
}

// ---------------------------------------------------------------------------
// WaitForActive tests
// ---------------------------------------------------------------------------

func TestWaitForActive(t *testing.T) {
	client, _ := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	ts, err := client.CreateTimeshift(context.Background(), "default", "app=svc", target, time.Hour)
	if err != nil {
		t.Fatalf("CreateTimeshift: %v", err)
	}
	// fakeServer returns ready status immediately (statusNotReadyCount = 0).
	if err := client.WaitForActive(context.Background(), ts.ID); err != nil {
		t.Fatalf("WaitForActive: %v", err)
	}
}

func TestWaitForActiveRetries(t *testing.T) {
	client, fs := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	// First two status calls return Status: nil; third returns ready.
	fs.statusNotReadyCount.Store(2)

	ts, err := client.CreateTimeshift(context.Background(), "default", "app=svc", target, time.Hour)
	if err != nil {
		t.Fatalf("CreateTimeshift: %v", err)
	}
	if err := client.WaitForActive(context.Background(), ts.ID); err != nil {
		t.Fatalf("WaitForActive after retries: %v", err)
	}
}

func TestWaitForActiveContainerError(t *testing.T) {
	client, fs := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	fs.statusContainerError = "ptrace attach failed: permission denied"

	ts, err := client.CreateTimeshift(context.Background(), "default", "app=svc", target, time.Hour)
	if err != nil {
		t.Fatalf("CreateTimeshift: %v", err)
	}
	err = client.WaitForActive(context.Background(), ts.ID)
	if err == nil {
		t.Fatal("expected error from WaitForActive, got nil")
	}
	if !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("expected container error in message, got: %v", err)
	}
}

func TestWaitForActiveContextCancelled(t *testing.T) {
	client, fs := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	// Never becomes ready.
	fs.statusNotReadyCount.Store(1000)

	ts, err := client.CreateTimeshift(context.Background(), "default", "app=svc", target, time.Hour)
	if err != nil {
		t.Fatalf("CreateTimeshift: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()

	err = client.WaitForActive(ctx, ts.ID)
	if err == nil {
		t.Fatal("expected error from WaitForActive after cancellation, got nil")
	}
}

func TestWithTimeWaitsForActive(t *testing.T) {
	client, fs := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	// Status reports not-ready on the first poll; fn should still receive a
	// confirmed-active timeshift by the time it is called.
	fs.statusNotReadyCount.Store(1)

	called := false
	err := sdk.WithTime(context.Background(), client, "default", "app=svc", target, time.Hour,
		func(ctx context.Context, ts *sdk.Timeshift) error {
			called = true
			if !fs.sentReady.Load() {
				t.Error("fn ran before the containers had the fake time")
			}
			return nil
		},
	)
	if err != nil {
		t.Fatalf("WithTime: %v", err)
	}
	if !called {
		t.Error("WithTime fn was not called")
	}
}

func TestWithTimeCleansUpOnWaitError(t *testing.T) {
	client, fs := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	fs.statusContainerError = "inject failed"

	err := sdk.WithTime(context.Background(), client, "default", "app=svc", target, time.Hour,
		func(ctx context.Context, ts *sdk.Timeshift) error { return nil },
	)
	if err == nil {
		t.Fatal("expected error from WithTime when WaitForActive fails")
	}
	if fs.stored != nil {
		t.Error("timeshift was not deleted after WaitForActive failure")
	}
}

func TestCreateFrozenTimeshift(t *testing.T) {
	client, _ := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	ts, err := client.CreateFrozenTimeshift(context.Background(), "default", "app=svc", target, time.Hour)
	if err != nil {
		t.Fatalf("CreateFrozenTimeshift: %v", err)
	}
	if !ts.Frozen {
		t.Error("expected Frozen=true")
	}
	if !ts.Time.Equal(target) {
		t.Errorf("Time: got %v want %v", ts.Time, target)
	}
}

func TestFreezeTimeshift(t *testing.T) {
	client, _ := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	created, err := client.CreateTimeshift(context.Background(), "default", "app=svc", target, time.Hour)
	if err != nil {
		t.Fatalf("CreateTimeshift: %v", err)
	}

	frozen, err := client.FreezeTimeshift(context.Background(), created.ID, target.Add(time.Hour))
	if err != nil {
		t.Fatalf("FreezeTimeshift: %v", err)
	}
	if !frozen.Frozen {
		t.Error("expected Frozen=true after FreezeTimeshift")
	}
}

func TestAdvanceTimeshift(t *testing.T) {
	client, _ := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	created, err := client.CreateTimeshift(context.Background(), "default", "app=svc", target, time.Hour)
	if err != nil {
		t.Fatalf("CreateTimeshift: %v", err)
	}

	advanced, err := client.AdvanceTimeshift(context.Background(), created.ID, 6*time.Hour)
	if err != nil {
		t.Fatalf("AdvanceTimeshift: %v", err)
	}
	if advanced.ID != created.ID {
		t.Errorf("ID mismatch: got %q want %q", advanced.ID, created.ID)
	}
}

func TestAdvanceTimeshiftNotFound(t *testing.T) {
	client, _ := startFake(t)

	_, err := client.AdvanceTimeshift(context.Background(), "no-such-id", time.Hour)
	if !sdk.IsNotFound(err) {
		t.Errorf("expected IsNotFound, got %v", err)
	}
}

func TestResolve(t *testing.T) {
	client, fs := startFake(t)
	fs.pods = []api.ResolvedPod{
		{Name: "web-abc", Namespace: "default", NodeIP: "10.0.0.1", Containers: []string{"app"}},
	}

	pods, err := client.Resolve(context.Background(), "default", "app=web")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(pods) != 1 {
		t.Fatalf("expected 1 pod, got %d", len(pods))
	}
	if pods[0].Name != "web-abc" {
		t.Errorf("pod name: got %q want %q", pods[0].Name, "web-abc")
	}
}

func TestResolveEmpty(t *testing.T) {
	client, _ := startFake(t)

	pods, err := client.Resolve(context.Background(), "default", "app=nothing")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(pods) != 0 {
		t.Errorf("expected 0 pods, got %d", len(pods))
	}
}

func TestWithFrozenTime(t *testing.T) {
	client, fs := startFake(t)
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	var capturedFrozen bool
	err := sdk.WithFrozenTime(context.Background(), client, "default", "app=svc", target, time.Hour,
		func(ctx context.Context, ts *sdk.Timeshift) error {
			capturedFrozen = ts.Frozen
			return nil
		},
	)
	if err != nil {
		t.Fatalf("WithFrozenTime: %v", err)
	}
	if !capturedFrozen {
		t.Error("expected Frozen=true inside WithFrozenTime callback")
	}
	if fs.stored != nil {
		t.Error("timeshift was not deleted after WithFrozenTime")
	}
}

func TestIsConflict(t *testing.T) {
	client, fs := startFake(t)
	fs.conflictOnCreate = true
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	_, err := client.CreateTimeshift(context.Background(), "default", "app=svc", target, time.Hour)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !sdk.IsConflict(err) {
		t.Errorf("expected IsConflict, got %v", err)
	}
	if sdk.IsNotFound(err) {
		t.Error("IsNotFound should be false for a conflict error")
	}
}

func TestWithHTTPClient(t *testing.T) {
	client, _ := startFake(t)
	custom := &http.Client{Timeout: 5 * time.Second}
	client2 := client.WithHTTPClient(custom)
	if client2 == client {
		t.Error("WithHTTPClient should return a new client, not the same pointer")
	}
}

func TestWithTimeTRunsFn(t *testing.T) {
	client, _ := startFake(t)
	t.Setenv("EPOCHD_URL", "http://fake") // non-empty → WithTimeT should not skip
	target := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	called := false
	t.Run("inner", func(t *testing.T) {
		sdk.WithTimeT(t, client, "default", "app=svc", target, time.Hour,
			func(t *testing.T, ts *sdk.Timeshift) {
				called = true
				if ts.ID == "" {
					t.Error("expected non-empty ID inside WithTimeT")
				}
				if !strings.HasPrefix(ts.Name, "testwithtimetrunsfn-inner-") {
					t.Errorf("name = %q, want one made from the test's", ts.Name)
				}
			},
		)
	})
	if !called {
		t.Error("WithTimeT fn body was not called when EPOCHD_URL is set")
	}
}

// ---------------------------------------------------------------------------
// Authentication, wrapped errors, escaping and cleanup
// ---------------------------------------------------------------------------

// recordingServer captures every request the client makes and answers 204 (or
// the given status for a path) so the client's wire behaviour can be checked.
type recordingServer struct {
	mu       sync.Mutex
	requests []*recordedRequest
	respond  func(r *http.Request) (int, any)
}

type recordedRequest struct {
	method, rawPath, auth string
}

func (rs *recordingServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rs.mu.Lock()
	rs.requests = append(rs.requests, &recordedRequest{r.Method, r.URL.EscapedPath(), r.Header.Get("Authorization")})
	rs.mu.Unlock()
	code, body := http.StatusNoContent, any(nil)
	if rs.respond != nil {
		code, body = rs.respond(r)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if body != nil {
		json.NewEncoder(w).Encode(body) //nolint:errcheck
	}
}

func (rs *recordingServer) seen() []*recordedRequest {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return append([]*recordedRequest(nil), rs.requests...)
}

func TestWithTokenSendsABearerCredential(t *testing.T) {
	rs := &recordingServer{}
	srv := httptest.NewServer(rs)
	defer srv.Close()

	anon := sdk.NewClient(srv.URL)
	authed := anon.WithToken("s3cret")

	anon.DeleteTimeshift(context.Background(), "a")   //nolint:errcheck
	authed.DeleteTimeshift(context.Background(), "b") //nolint:errcheck

	got := rs.seen()
	if len(got) != 2 {
		t.Fatalf("%d requests, want 2", len(got))
	}
	if got[0].auth != "" {
		t.Errorf("the original client sent %q; WithToken must not change it", got[0].auth)
	}
	if got[1].auth != "Bearer s3cret" {
		t.Errorf("authorization = %q, want %q", got[1].auth, "Bearer s3cret")
	}
}

func TestUnauthorizedIsAnAPIErrorWithTheStatus(t *testing.T) {
	rs := &recordingServer{respond: func(*http.Request) (int, any) {
		return http.StatusUnauthorized, api.ErrorResponse{Error: "unauthorized"}
	}}
	srv := httptest.NewServer(rs)
	defer srv.Close()

	err := sdk.NewClient(srv.URL).DeleteTimeshift(context.Background(), "x")
	var ae *sdk.APIError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusUnauthorized {
		t.Errorf("error = %v, want an *APIError with status 401", err)
	}
}

// The classifiers must see through fmt.Errorf("...: %w", err).
func TestErrorClassifiersSeeThroughWrapping(t *testing.T) {
	notFound := &sdk.APIError{StatusCode: http.StatusNotFound, Message: "gone"}
	conflict := &sdk.APIError{StatusCode: http.StatusConflict, Message: "taken"}

	wrapped := fmt.Errorf("deleting the fixture: %w", notFound)
	if !sdk.IsNotFound(wrapped) {
		t.Error("IsNotFound missed a wrapped 404")
	}
	if sdk.IsConflict(wrapped) {
		t.Error("IsConflict reported a 404")
	}
	if !sdk.IsConflict(fmt.Errorf("setup: %w", fmt.Errorf("again: %w", conflict))) {
		t.Error("IsConflict missed a doubly wrapped 409")
	}
	if sdk.IsNotFound(nil) || sdk.IsNotFound(errors.New("plain")) {
		t.Error("IsNotFound matched something that is not an API error")
	}
}

// An id with a slash or query character must not be able to address another
// resource.
func TestIDsAreEscapedInPaths(t *testing.T) {
	rs := &recordingServer{}
	srv := httptest.NewServer(rs)
	defer srv.Close()

	c := sdk.NewClient(srv.URL)
	c.DeleteTimeshift(context.Background(), "../resolve?x=1") //nolint:errcheck

	got := rs.seen()
	if len(got) != 1 {
		t.Fatalf("%d requests", len(got))
	}
	if want := "/timeshifts/..%2Fresolve%3Fx=1"; got[0].rawPath != want {
		t.Errorf("path = %q, want %q", got[0].rawPath, want)
	}
}

func TestWarningsAreExposed(t *testing.T) {
	rs := &recordingServer{respond: func(*http.Request) (int, any) {
		return http.StatusOK, api.TimeshiftResponse{
			ID: "x", Namespace: "default", Time: "2030-01-01T00:00:00Z",
			AppliedTo: []string{"web-1/main"}, Warnings: []string{"web-2/main: node unreachable"},
		}
	}}
	srv := httptest.NewServer(rs)
	defer srv.Close()

	ts, err := sdk.NewClient(srv.URL).AdvanceTimeshift(context.Background(), "x", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(ts.Warnings) != 1 || !strings.Contains(ts.Warnings[0], "web-2/main") {
		t.Errorf("Warnings = %v", ts.Warnings)
	}
}

// If the caller's context is spent by the time fn returns, the delete must still
// go out; with that context it would be refused at once and the timeshift left
// faking the clock until its TTL.
func TestWithTimeStillDeletesAfterTheContextIsCancelled(t *testing.T) {
	var deleted atomic.Int32
	fs := newFakeServer()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deleted.Add(1)
		}
		fs.ServeHTTP(w, r)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	err := sdk.WithTime(ctx, sdk.NewClient(srv.URL), "default", "app=web", time.Now().Add(time.Hour), time.Minute,
		func(context.Context, *sdk.Timeshift) error {
			cancel() // the test deadline fires while fn is running
			return errors.New("fn failed")
		})
	if err == nil {
		t.Fatal("expected fn's error")
	}
	if deleted.Load() != 1 {
		t.Errorf("DELETE requests = %d, want 1: the cleanup was lost with the cancelled context", deleted.Load())
	}
}

// A proxy in front of the controller may answer a delete with 200 and a page of its own.
func TestDeleteIgnoresTheBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "deleted") //nolint:errcheck
	}))
	defer srv.Close()
	if err := sdk.NewClient(srv.URL).DeleteTimeshift(context.Background(), "x"); err != nil {
		t.Errorf("DeleteTimeshift = %v, want nil", err)
	}
}

func TestCreateWithAName(t *testing.T) {
	client, fake := startFake(t)
	target := time.Date(2030, 12, 31, 0, 0, 0, 0, time.UTC)
	ts, err := client.Create(context.Background(), sdk.CreateOptions{
		Name: "year-end", Namespace: "shop", LabelSelector: "app=billing", Time: target, TTL: time.Hour, Freeze: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	if ts.Name != "year-end" || ts.Namespace != "shop" || ts.LabelSelector != "app=billing" || !ts.Time.Equal(target) ||
		!ts.Frozen || ts.ExpiresAt.IsZero() || !ts.CreatedAt.Equal(created) {
		t.Errorf("created %+v", ts)
	}

	// A controller from before names sends none of the new fields.
	fake.stored.Name, fake.stored.LabelSelector, fake.stored.CreatedAt = "", "", ""
	ts, err = client.GetTimeshift(context.Background(), ts.ID)
	if err != nil || ts.Name != "" || !ts.CreatedAt.IsZero() {
		t.Errorf("from an old controller: %+v, %v", ts, err)
	}
}

func TestCreateRejectsNegativeTTL(t *testing.T) {
	client, _ := startFake(t)
	if _, err := client.CreateTimeshift(t.Context(), "default", "app=svc", time.Now(), -time.Second); err == nil {
		t.Error("negative TTL accepted")
	}
	if list, err := client.ListTimeshifts(t.Context()); err != nil || len(list) != 0 {
		t.Fatalf("expected no timeshifts, got %v, err %v", list, err)
	}
}
