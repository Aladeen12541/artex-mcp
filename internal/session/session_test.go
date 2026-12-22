package session

import (
	"testing"

	"artex-mcp/internal/core"
)

func TestParse(t *testing.T) {
	tests := []struct {
		raw    string
		role   core.Role
		exp    int64
		intent int64
		seg    int
		btw    string
		conv   string
		bound  bool
	}{
		{"exp12-goals", core.RoleGoals, 12, 0, 0, "", "", true},
		{"exp7-planner", core.RolePlanner, 7, 0, 0, "", "", true},
		{"exp12-worker-i41", core.RoleWorker, 12, 41, 0, "", "", true},
		{"exp3-main", core.RoleMainAgent, 3, 0, 0, "", "", true},
		{"exp3-main-s5", core.RoleMainAgent, 3, 0, 5, "", "", true},
		{"exp9-compactor", core.RoleCompactor, 9, 0, 0, "", "", true},
		{"exp9-btw-abc123", core.RoleBtw, 9, 0, 0, "abc123", "", true},
		{"conv-xyz", core.RoleConv, 0, 0, 0, "", "xyz", false},
		{"conntest-deadbeef", core.RoleConnTest, 0, 0, 0, "", "", false},
		// malformed / unknown
		{"", core.RoleUnknown, 0, 0, 0, "", "", false},
		{"exp-goals", core.RoleUnknown, 0, 0, 0, "", "", false},
		{"expabc-goals", core.RoleUnknown, 0, 0, 0, "", "", false},
		{"exp12-frobnicate", core.RoleUnknown, 0, 0, 0, "", "", false},
		{"exp12-worker-iZZ", core.RoleUnknown, 0, 0, 0, "", "", false},
		{"exp12-worker-i0", core.RoleUnknown, 0, 0, 0, "", "", false},
		{"exp0-goals", core.RoleUnknown, 0, 0, 0, "", "", false},
		{"exp12-btw-", core.RoleUnknown, 0, 0, 0, "", "", false},
		{"garbage", core.RoleUnknown, 0, 0, 0, "", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			id := Parse(tc.raw)
			if id.Raw != tc.raw {
				t.Errorf("Raw = %q, want %q", id.Raw, tc.raw)
			}
			if id.Role != tc.role {
				t.Errorf("Role = %q, want %q", id.Role, tc.role)
			}
			if id.ExplorationID != tc.exp {
				t.Errorf("ExplorationID = %d, want %d", id.ExplorationID, tc.exp)
			}
			if id.IntentID != tc.intent {
				t.Errorf("IntentID = %d, want %d", id.IntentID, tc.intent)
			}
			if id.MainSeg != tc.seg {
				t.Errorf("MainSeg = %d, want %d", id.MainSeg, tc.seg)
			}
			if id.BtwID != tc.btw {
				t.Errorf("BtwID = %q, want %q", id.BtwID, tc.btw)
			}
			if id.ConvID != tc.conv {
				t.Errorf("ConvID = %q, want %q", id.ConvID, tc.conv)
			}
			if id.TaskBound() != tc.bound {
				t.Errorf("TaskBound = %v, want %v", id.TaskBound(), tc.bound)
			}
		})
	}
}
