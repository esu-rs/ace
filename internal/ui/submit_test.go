package ui

import (
	"errors"
	"testing"
)

func TestFinishSubmitKeepsTextTypedWhileSending(t *testing.T) {
	env := newTestEnv(t, noopClient{})
	a := env.app
	for _, tc := range []struct {
		name, sent, now, want string
		err                   error
	}{
		{"unchanged", "hello", "hello", "", nil},
		{"typed after", "hello", "hello\nand more", "and more", nil},
		{"sent text edited", "hello", "help", "help", nil},
		{"failed send", "hello", "hello", "hello", errors.New("busy")},
	} {
		a.submitting = true
		a.composer.SetText(tc.now)
		a.finishSubmit(tc.sent, nil, tc.err)
		if got := a.composer.Text(); got != tc.want || a.submitting {
			t.Errorf("%s: composer=%q submitting=%v, want %q", tc.name, got, a.submitting, tc.want)
		}
		a.mu.Lock()
		gotErr := a.submitErr
		a.submitErr = ""
		a.mu.Unlock()
		if (tc.err != nil) != (gotErr != "") {
			t.Errorf("%s: submitErr=%q for err %v", tc.name, gotErr, tc.err)
		}
	}
}
