package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

const pausedRolesFile = "paused_roles.json"

var pausedRolesMu sync.Mutex

// LoadPausedRoles reads the persisted paused role map (<dataDir>/paused_roles.json).
func LoadPausedRoles(dataDir string) map[string]bool {
	out := map[string]bool{}
	if dataDir == "" {
		return out
	}
	pausedRolesMu.Lock()
	defer pausedRolesMu.Unlock()

	raw, err := os.ReadFile(filepath.Join(dataDir, pausedRolesFile))
	if err != nil {
		return out
	}
	var m map[string]bool
	if err := json.Unmarshal(raw, &m); err != nil {
		return out
	}
	for k, v := range m {
		if v {
			out[k] = true
		}
	}
	return out
}

// SaveRolePaused persists a single role's paused state to <dataDir>/paused_roles.json.
func SaveRolePaused(dataDir, roleName string, paused bool) error {
	if dataDir == "" || roleName == "" {
		return nil
	}
	pausedRolesMu.Lock()
	defer pausedRolesMu.Unlock()

	p := filepath.Join(dataDir, pausedRolesFile)
	m := map[string]bool{}
	if raw, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(raw, &m)
	}
	if paused {
		m[roleName] = true
	} else {
		delete(m, roleName)
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}
