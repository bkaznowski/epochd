package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bkaznowski/epochd/pkg/api"
)

func createNamed(t *testing.T, ctrl *controller, name, selector string) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, ctrl, "POST", "/timeshifts",
		`{"name":"`+name+`","namespace":"default","labelSelector":"`+selector+`","time":"2030-01-01T00:00:00Z"}`)
}

// Every request that takes an ID takes the name too.
func TestANameWorksInPlaceOfTheID(t *testing.T) {
	ctrl, agents, _ := newestController(t, podOf("web-1", "web", "app=container-web"))
	agents.getStatusFn = func(context.Context, string, string) (*api.HandleStatus, error) {
		return &api.HandleStatus{}, nil
	}
	before := time.Now().Add(-time.Second)
	w := createNamed(t, ctrl, "year-end", "app=web")
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	var made api.TimeshiftResponse
	decodeResponse(t, w, &made)
	if made.Name != "year-end" || made.LabelSelector != "app=web" || made.ID == "" || made.ID == made.Name {
		t.Errorf("created %+v", made)
	}
	if at, err := time.Parse(time.RFC3339, made.CreatedAt); err != nil || at.Before(before.Truncate(time.Second)) || at.After(time.Now()) {
		t.Errorf("createdAt = %q (%v), want about now", made.CreatedAt, err)
	}

	for _, ref := range []string{made.Name, made.ID} {
		var got api.TimeshiftResponse
		w = do(t, ctrl, "GET", "/timeshifts/"+ref, "")
		decodeResponse(t, w, &got)
		if w.Code != http.StatusOK || got.ID != made.ID || got.Name != "year-end" {
			t.Errorf("GET %s: %d %+v", ref, w.Code, got)
		}
	}
	var st api.TimeshiftStatusResponse
	w = do(t, ctrl, "GET", "/timeshifts/year-end/status", "")
	decodeResponse(t, w, &st)
	if w.Code != http.StatusOK || st.ID != made.ID || st.Name != "year-end" || len(st.Containers) != 1 {
		t.Errorf("status: %d %+v", w.Code, st)
	}
	for _, c := range []struct{ body, want string }{
		{`{"time":"2031-05-01T00:00:00Z","freeze":true}`, "2031-05-01T00:00:00Z"},
		{`{"duration":"24h"}`, "2031-05-02T00:00:00Z"},
	} {
		var got api.TimeshiftResponse
		w = do(t, ctrl, "PATCH", "/timeshifts/year-end", c.body)
		decodeResponse(t, w, &got)
		if w.Code != http.StatusOK || got.Time != c.want {
			t.Errorf("PATCH %s: %d %+v", c.body, w.Code, got)
		}
	}

	// The registry is keyed by ID, so a delete by name must not leave the entry behind.
	if w = do(t, ctrl, "DELETE", "/timeshifts/year-end", ""); w.Code != http.StatusNoContent {
		t.Fatalf("DELETE: %d %s", w.Code, w.Body)
	}
	if left := ctrl.listTimeshifts(); len(left) != 0 {
		t.Errorf("still listed after the delete: %+v", left)
	}
	if w = createNamed(t, ctrl, "year-end", "app=web"); w.Code != http.StatusCreated {
		t.Errorf("reusing the name of a deleted timeshift: %d %s", w.Code, w.Body)
	}
}

func TestATakenNameIsAConflict(t *testing.T) {
	ctrl, _, _ := newestController(t, podOf("web-1", "web", "app=container-web"), podOf("api-1", "api", "app=container-api"))
	if w := createNamed(t, ctrl, "year-end", "app=web"); w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	w := createNamed(t, ctrl, "year-end", "app=api")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "year-end") {
		t.Errorf("second create: %d %s, want 409 with the name", w.Code, w.Body)
	}
	// The refused create must not have kept the pods for itself.
	if w = createNamed(t, ctrl, "leap-day", "app=api"); w.Code != http.StatusCreated {
		t.Errorf("another name for the same pods: %d %s", w.Code, w.Body)
	}
}

// The error for pods that are taken says what has them, in a form that can be
// pasted into a delete: the name, or else the whole ID.
func TestTheConflictErrorNamesTheOwner(t *testing.T) {
	ctrl, _, _ := newestController(t, podOf("web-1", "web", "app=container-web"), podOf("api-1", "api", "app=container-api"))
	createNamed(t, ctrl, "year-end", "app=web")
	unnamed := mustCreate(t, ctrl, "app=api", false)
	for selector, want := range map[string]string{"app=web": "timeshift year-end)", "app=api": "timeshift " + unnamed.id + ")"} {
		if w := createNamed(t, ctrl, "other", selector); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: %d %s, want 409 with %q", selector, w.Code, w.Body, want)
		}
	}
}

func TestConcurrentCreatesCannotShareAName(t *testing.T) {
	ctrl, agents, _ := newestController(t, podOf("web-1", "web", "app=container-web"), podOf("api-1", "api", "app=container-api"))
	inside, finish := make(chan struct{}), make(chan struct{})
	agents.injectFn = func(ctx context.Context, _, _ string, _ time.Time, _ bool) (string, error) {
		select {
		case inside <- struct{}{}:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		<-finish
		return "h", nil
	}
	first := make(chan error, 1)
	go func() {
		_, err := ctrl.createTimeshift(context.Background(), "same", "default", "app=web", time.Now(), 0, false)
		first <- err
	}()
	select {
	case <-inside:
	case err := <-first:
		t.Fatalf("the first create ended early: %v", err)
	}
	// If this one were let in too, it would block; the context ends it.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := ctrl.createTimeshift(ctx, "same", "default", "app=api", time.Now(), 0, false)
	var taken *nameTakenError
	if !errors.As(err, &taken) {
		t.Errorf("create during another with the same name: %v, want nameTakenError", err)
	}
	close(finish)
	if err := <-first; err != nil {
		t.Errorf("first create: %v", err)
	}
}

func TestAFailedCreateGivesItsNameBack(t *testing.T) {
	ctrl, agents, _ := newestController(t, podOf("web-1", "web", "app=container-web"))
	agents.injectFn = func(context.Context, string, string, time.Time, bool) (string, error) {
		return "", errors.New("no")
	}
	if w := createNamed(t, ctrl, "year-end", "app=web"); w.Code == http.StatusCreated {
		t.Fatal("the create should have failed")
	}
	agents.injectFn = nil
	if w := createNamed(t, ctrl, "year-end", "app=web"); w.Code != http.StatusCreated {
		t.Errorf("retry: %d %s", w.Code, w.Body)
	}
}

func TestBadNamesAreRefused(t *testing.T) {
	ctrl, _, _ := newestController(t, podOf("web-1", "web", "app=container-web"))
	for _, name := range []string{"Year-End", "year end", "-x", "a/b", "a.b", strings.Repeat("a", 64), newID()} {
		if w := createNamed(t, ctrl, name, "app=web"); w.Code != http.StatusBadRequest {
			t.Errorf("%q: %d, want 400", name, w.Code)
		}
	}
	// No name is not a name: it finds nothing, not the first timeshift without one.
	mustCreate(t, ctrl, "app=web", false)
	if _, err := ctrl.getTimeshift(""); err == nil {
		t.Error("an empty reference found a timeshift")
	}
}

func TestANameSurvivesARestart(t *testing.T) {
	ctrl, _, k8s := newestController(t, podOf("web-1", "web", "app=container-web"))
	ctrl.store = newStore(k8s, "epochd")
	createNamed(t, ctrl, "year-end", "app=web")
	loaded, err := newStore(k8s, "epochd").load(context.Background())
	if err != nil || len(loaded) != 1 {
		t.Fatalf("load: %d timeshifts, %v", len(loaded), err)
	}
	for _, s := range loaded {
		if s.name != "year-end" {
			t.Errorf("name after a restart = %q", s.name)
		}
	}
}

func TestDescribe(t *testing.T) {
	s := &timeshift{id: "0123456789abcdef"}
	if got := s.describe(); got != "01234567" {
		t.Errorf("without a name: %q", got)
	}
	s.name = "year-end"
	if got := s.describe(); got != "year-end (01234567)" {
		t.Errorf("with a name: %q", got)
	}
}
