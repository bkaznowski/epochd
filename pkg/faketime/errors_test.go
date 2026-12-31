package faketime

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"testing"
)

func TestMissedError(t *testing.T) {
	one := &processError{MissedProcess{1, "/bin/a", io.EOF}}
	two := &processError{MissedProcess{2, "", os.ErrPermission}}
	other := errors.New("preload clock: broken")

	// As a session with a tracked tree makes it: joined errors within joined errors.
	joined := fmt.Errorf("faketime: %w", errors.Join(one, nil, errors.Join(two), other))
	err := withMissed(joined)
	var missed *MissedError
	if !errors.As(err, &missed) {
		t.Fatalf("%v is no MissedError", err)
	}
	if want := []MissedProcess{one.MissedProcess, two.MissedProcess}; !slices.Equal(missed.Processes, want) {
		t.Errorf("Processes = %v, want %v", missed.Processes, want)
	}
	for _, want := range []error{io.EOF, os.ErrPermission, other} {
		if !errors.Is(err, want) {
			t.Errorf("%v does not wrap %v", err, want)
		}
	}
	if want := "faketime: pid 1 (/bin/a): EOF\npid 2 (unknown program): permission denied\npreload clock: broken"; err.Error() != want {
		t.Errorf("Error() = %q, want %q", err, want)
	}

	if err := withMissed(other); err != other { //nolint:errorlint // it must be the same
		t.Errorf("without a process: %#v, want the error as it was", err)
	}
}
