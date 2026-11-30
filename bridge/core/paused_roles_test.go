package core

import "testing"

func TestPausedRolesPersistence(t *testing.T) {
	dir := t.TempDir()
	if got := LoadPausedRoles(dir); len(got) != 0 {
		t.Fatalf("expected empty map, got %v", got)
	}
	if err := SaveRolePaused(dir, "gemini", true); err != nil {
		t.Fatalf("SaveRolePaused(true): %v", err)
	}
	if got := LoadPausedRoles(dir); !got["gemini"] {
		t.Fatalf("expected gemini paused, got %v", got)
	}
	if err := SaveRolePaused(dir, "gemini", false); err != nil {
		t.Fatalf("SaveRolePaused(false): %v", err)
	}
	if got := LoadPausedRoles(dir); got["gemini"] {
		t.Fatalf("expected gemini resumed, got %v", got)
	}
}
