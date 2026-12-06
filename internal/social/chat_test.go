package social

import (
	"errors"
	"testing"
)

func TestIsChannelPermissionError(t *testing.T) {
	if IsChannelPermissionError(nil) {
		t.Fatal("nil error reported as channel permission error")
	}
	if !IsChannelPermissionError(errors.New("NOPERM No permissions to access a channel")) {
		t.Fatal("expected NOPERM error to match")
	}
	if IsChannelPermissionError(errors.New("connection refused")) {
		t.Fatal("ordinary transport error reported as channel permission error")
	}
}
