//go:build integration

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	v2 "github.com/Sesame-Disk/sesamefs/internal/api/v2"
	"github.com/google/uuid"
)

// hideDirectory deletes the row of a folder of the current version, as if it had not
// reached this region, and returns how to put it back.
func hideDirectory(t *testing.T, repoID, dir string) (show func()) {
	t.Helper()
	database := shareProjectionDBForTest(t)
	current, err := v2.NewFSHelper(database).TraverseToPath(repoID, dir)
	if err != nil {
		t.Fatal(err)
	}
	session := database.Session()
	var kind, entries string
	var mtime int64
	if err := session.Query(`SELECT obj_type, dir_entries, mtime FROM fs_objects WHERE library_id = ? AND fs_id = ?`,
		repoID, current.TargetFSID).Scan(&kind, &entries, &mtime); err != nil {
		t.Fatal(err)
	}
	if err := session.Query(`DELETE FROM fs_objects WHERE library_id = ? AND fs_id = ?`, repoID, current.TargetFSID).Exec(); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := session.Query(`INSERT INTO fs_objects (library_id, fs_id, obj_type, dir_entries, mtime) VALUES (?, ?, ?, ?, ?)`,
			repoID, current.TargetFSID, kind, entries, mtime).Exec(); err != nil {
			t.Fatal(err)
		}
	}
}

// A write that cannot read a folder must fail and change nothing. Taking the folder as
// empty would publish it with only the new item.
func TestWritesRefuseAnUnreadableFolder(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "unreadable-folder")
	c := tenant.client
	newLibrary := func(t *testing.T) string {
		return createContentFixture(t, c, fmt.Sprintf("inttest-unreadable-%d", time.Now().UnixNano()))
	}
	otherID := newLibrary(t)
	uploadTestFile(t, c, otherID, "/", "incoming.txt", "incoming")

	form := func(path string, values url.Values) func(string, string) *http.Response {
		return func(repoID, _ string) *http.Response {
			return c.PostForm(t, "/api/v2.1/repos/"+repoID+path, values)
		}
	}
	rename := func(kind, path string) func(string, string) *http.Response {
		return func(repoID, _ string) *http.Response {
			return c.PostJSON(t, "/api2/repos/"+repoID+"/"+kind+"/?operation=rename&p="+path, map[string]string{"newname": "renamed"})
		}
	}
	remove := func(kind, path string) func(string, string) *http.Response {
		return func(repoID, _ string) *http.Response {
			return c.Delete(t, "/api/v2.1/repos/"+repoID+"/"+kind+"/?p="+path)
		}
	}
	transfer := func(route, srcDir, name, dstDir string, srcOther, dstOther bool) func(string, string) *http.Response {
		return func(repoID, _ string) *http.Response {
			src, dst := repoID, repoID
			if srcOther {
				src = otherID
			}
			if dstOther {
				dst = otherID
			}
			return c.PostJSON(t, "/api/v2.1/repos/"+route+"/", map[string]interface{}{
				"src_repo_id": src, "src_parent_dir": srcDir, "src_dirents": []string{name},
				"dst_repo_id": dst, "dst_parent_dir": dstDir, "conflict_policy": "autorename",
			})
		}
	}
	revert := func(kind, path string) func(string, string) *http.Response {
		return func(repoID, history string) *http.Response {
			return c.PostForm(t, "/api/v2.1/repos/"+repoID+"/"+kind+"/?operation=revert&p="+path, url.Values{"commit_id": {history}})
		}
	}
	for _, tc := range []struct {
		name    string
		request func(repoID, history string) *http.Response
	}{
		{"create folder", func(repoID, _ string) *http.Response {
			return c.PostJSON(t, "/api2/repos/"+repoID+"/dir/?p=/folder/new", nil)
		}},
		{"create file", form("/file/?p=/folder/new.txt", url.Values{"operation": {"create"}})},
		{"v2 upload", func(repoID, _ string) *http.Response {
			return uploadThroughV2Route(t, c, repoID, "/folder", "new.txt", "new", "0")
		}},
		{"block upload", func(repoID, _ string) *http.Response {
			return uploadFileViaBlocksFlow(t, c, repoID, "/folder", "new.txt", [][]byte{[]byte(fmt.Sprint(time.Now().UnixNano()))}, false)
		}},
		{"copy one", func(repoID, _ string) *http.Response {
			return c.PostJSON(t, "/api/v2.1/repos/"+repoID+"/file/copy/", map[string]string{"src_path": "/source/file.txt", "dst_dir": "/folder"})
		}},
		{"copy several", func(repoID, _ string) *http.Response {
			return c.PostJSON(t, "/api/v2.1/repos/"+repoID+"/file/copy/", map[string]interface{}{"src_dir": "/source", "filename": []string{"file.txt", "second.txt"}, "dst_dir": "/folder"})
		}},
		{"move one", func(repoID, _ string) *http.Response {
			return c.PostJSON(t, "/api/v2.1/repos/"+repoID+"/file/move/", map[string]string{"src_path": "/source/file.txt", "dst_dir": "/folder"})
		}},
		{"batch copy", transfer("sync-batch-copy-item", "/source", "file.txt", "/folder", false, false)},
		{"batch copy from another library", transfer("sync-batch-copy-item", "/", "incoming.txt", "/folder", true, false)},
		{"batch move", transfer("sync-batch-move-item", "/source", "file.txt", "/folder", false, false)},
		{"batch move out", transfer("sync-batch-move-item", "/folder", "current.txt", "/", false, true)},
		{"rename file", rename("file", "/folder/current.txt")},
		{"rename folder", rename("dir", "/folder/sub")},
		{"delete file", remove("file", "/folder/current.txt")},
		{"delete folder", remove("dir", "/folder/sub")},
		{"batch delete", func(repoID, _ string) *http.Response {
			return c.DeleteJSON(t, "/api/v2.1/repos/batch-delete-item/", map[string]interface{}{"repo_id": repoID, "parent_dir": "/folder", "dirents": []string{"current.txt"}})
		}},
		{"revert file", revert("file", "/folder/old.txt")},
		{"revert folder", revert("dir", "/folder/old")},
	} {
		for _, hidden := range []string{"/", "/folder"} {
			t.Run(tc.name+" with "+hidden, func(t *testing.T) {
				repoID := newLibrary(t)
				for path, content := range map[string]string{"old.txt": "old", "old/inside.txt": "inside", "sub/nested.txt": "nested"} {
					dir, name := "/folder", path
					if path != "old.txt" {
						dir, name = "/folder/"+path[:3], path[4:]
					}
					uploadTestFile(t, c, repoID, dir, name, content)
				}
				history := libraryHeadCommit(t, tenant.orgID, repoID)
				batchDeleteFiles(t, c, repoID, "/folder", []string{"old.txt", "old"})
				uploadTestFile(t, c, repoID, "/folder", "current.txt", "current")
				uploadTestFile(t, c, repoID, "/source", "file.txt", "file")
				uploadTestFile(t, c, repoID, "/source", "second.txt", "second")

				show := hideDirectory(t, repoID, hidden)
				assertRefusedWithoutChange(t, tenant.orgID, repoID, http.StatusServiceUnavailable, func() *http.Response { return tc.request(repoID, history) })
				show()
				if t.Failed() {
					return
				}
				// The same request works once the folder can be read, and keeps its content.
				resp := tc.request(repoID, history)
				if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
					t.Fatalf("after the folder is back: status = %d (body: %s)", resp.StatusCode, responseBody(t, resp))
				}
				resp.Body.Close()
				if got := folderNames(t, c, repoID, "/"); got != "folder/ keep.txt source/" {
					t.Errorf("library root = %q", got)
				}
			})
		}
	}
	if got := folderNames(t, c, otherID, "/"); got != "current (1).txt current.txt folder/ incoming.txt keep.txt" {
		t.Errorf("the other library = %q", got)
	}
}

// Desktop clients publish an empty library with a root that is never stored.
func TestWritesAcceptTheEmptyRootOfDesktopClients(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "empty-desktop-root")
	c := tenant.client
	repoID := createContentFixture(t, c, fmt.Sprintf("inttest-empty-root-%d", time.Now().UnixNano()))
	session := shareProjectionDBForTest(t).Session()
	head := libraryHeadCommit(t, tenant.orgID, repoID)
	empty := fmt.Sprintf("%040x", uuid.New().ID())
	if err := session.Query(`INSERT INTO commits (library_id, commit_id, parent_id, root_fs_id, creator_id, description, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		repoID, empty, head, fmt.Sprintf("%040d", 0), tenant.userID, "all files deleted", time.Now()).Exec(); err != nil {
		t.Fatal(err)
	}
	applied, err := session.Query(`UPDATE libraries SET head_commit_id = ? WHERE org_id = ? AND library_id = ? IF head_commit_id = ?`,
		empty, tenant.orgID, repoID, head).MapScanCAS(map[string]interface{}{})
	if err != nil || !applied {
		t.Fatalf("publish the empty root: applied=%v err=%v", applied, err)
	}
	assertStatus(t, "create folder", c.PostJSON(t, "/api2/repos/"+repoID+"/dir/?p=/new", nil), http.StatusCreated)
	if got := folderNames(t, c, repoID, "/"); got != "new/" {
		t.Errorf("library root = %q, want %q", got, "new/")
	}
}
