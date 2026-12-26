package v2

import (
	"errors"
	"testing"
)

// The original folder and the fallback to the library root must come from the root
// that the HEAD update compares, so every read below starts at that root.
func TestFindTrashRestoreTargetUsesOneRoot(t *testing.T) {
	unreadable := errors.New("not visible")
	tree := map[string][]FSEntry{
		"root":   {{Name: "folder", ID: "folder", Mode: ModeDir}, {Name: "file", ID: "file", Mode: ModeFile}},
		"folder": {{Name: "hidden", ID: "hidden", Mode: ModeDir}, {Name: "old.txt", ID: "old", Mode: ModeFile}},
	}
	readDir := func(_, fsID string) ([]FSEntry, error) {
		if entries, ok := tree[fsID]; ok {
			return entries, nil
		}
		return nil, unreadable
	}
	for _, tc := range []struct {
		dir, want string
		err       error
	}{
		{"/", "/", nil},
		{"/folder", "/folder", nil},
		{"/gone", "/", nil},
		{"/gone/sub", "/", nil},
		{"/file", "/", nil},
		{"/file/sub", "/", nil},
		{"/folder/hidden", "", unreadable},
		{"/folder/hidden/sub", "", unreadable},
	} {
		target, err := findTrashRestoreTarget("repo", "root", tc.dir, readDir)
		if !errors.Is(err, tc.err) {
			t.Errorf("%s: err = %v, want %v", tc.dir, err, tc.err)
			continue
		}
		if err == nil && (target.dir != tc.want || len(target.entries) != 2) {
			t.Errorf("%s: target = %s with %d entries, want %s with 2", tc.dir, target.dir, len(target.entries), tc.want)
		}
	}
}
