//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	v2 "github.com/Sesame-Disk/sesamefs/internal/api/v2"
	"github.com/Sesame-Disk/sesamefs/internal/config"
	"github.com/Sesame-Disk/sesamefs/internal/traffic"
	"github.com/gin-gonic/gin"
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
	return hideDirectoryObject(t, repoID, current.TargetFSID)
}

func hideDirectoryObject(t *testing.T, repoID, fsID string) (show func()) {
	t.Helper()
	session := shareProjectionDBForTest(t).Session()
	var kind, entries string
	var mtime int64
	if err := session.Query(`SELECT obj_type, dir_entries, mtime FROM fs_objects WHERE library_id = ? AND fs_id = ?`,
		repoID, fsID).Scan(&kind, &entries, &mtime); err != nil {
		t.Fatal(err)
	}
	if err := session.Query(`DELETE FROM fs_objects WHERE library_id = ? AND fs_id = ?`, repoID, fsID).Exec(); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := session.Query(`INSERT INTO fs_objects (library_id, fs_id, obj_type, dir_entries, mtime) VALUES (?, ?, ?, ?, ?)`,
			repoID, fsID, kind, entries, mtime).Exec(); err != nil {
			t.Fatal(err)
		}
	}
}

// assertUnavailable expects a 503 that tells the client when to retry, and no change.
func assertUnavailable(t *testing.T, orgID, repoID string, request func() *http.Response) {
	t.Helper()
	assertRefusedWithoutChange(t, orgID, repoID, http.StatusServiceUnavailable, func() *http.Response {
		resp := request()
		if got := resp.Header.Get("Retry-After"); got != "1" {
			t.Errorf("Retry-After = %q, want 1", got)
		}
		return resp
	})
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
		folder  string // content of /folder once the request works
	}{
		{"create folder", func(repoID, _ string) *http.Response {
			return c.PostJSON(t, "/api2/repos/"+repoID+"/dir/?p=/folder/new", nil)
		}, "current.txt new/ sub/"},
		{"create file", form("/file/?p=/folder/new.txt", url.Values{"operation": {"create"}}), "current.txt new.txt sub/"},
		{"v2 upload", func(repoID, _ string) *http.Response {
			return uploadThroughV2Route(t, c, repoID, "/folder", "new.txt", "new", "0")
		}, "current.txt new.txt sub/"},
		{"block upload", func(repoID, _ string) *http.Response {
			return uploadFileViaBlocksFlow(t, c, repoID, "/folder", "new.txt", [][]byte{[]byte(fmt.Sprint(time.Now().UnixNano()))}, false)
		}, "current.txt new.txt sub/"},
		{"copy one", func(repoID, _ string) *http.Response {
			return c.PostJSON(t, "/api/v2.1/repos/"+repoID+"/file/copy/", map[string]string{"src_path": "/source/file.txt", "dst_dir": "/folder"})
		}, "current.txt file.txt sub/"},
		{"copy several", func(repoID, _ string) *http.Response {
			return c.PostJSON(t, "/api/v2.1/repos/"+repoID+"/file/copy/", map[string]interface{}{"src_dir": "/source", "filename": []string{"file.txt", "second.txt"}, "dst_dir": "/folder"})
		}, "current.txt file.txt second.txt sub/"},
		{"move one", func(repoID, _ string) *http.Response {
			return c.PostJSON(t, "/api/v2.1/repos/"+repoID+"/file/move/", map[string]string{"src_path": "/source/file.txt", "dst_dir": "/folder"})
		}, "current.txt file.txt sub/"},
		{"batch copy", transfer("sync-batch-copy-item", "/source", "file.txt", "/folder", false, false), "current.txt file.txt sub/"},
		{"batch copy from another library", transfer("sync-batch-copy-item", "/", "incoming.txt", "/folder", true, false), "current.txt incoming.txt sub/"},
		{"batch move", transfer("sync-batch-move-item", "/source", "file.txt", "/folder", false, false), "current.txt file.txt sub/"},
		{"batch move out", transfer("sync-batch-move-item", "/folder", "current.txt", "/", false, true), "sub/"},
		{"rename file", rename("file", "/folder/current.txt"), "renamed sub/"},
		{"rename folder", rename("dir", "/folder/sub"), "current.txt renamed/"},
		{"delete file", remove("file", "/folder/current.txt"), "sub/"},
		{"delete folder", remove("dir", "/folder/sub"), "current.txt"},
		{"batch delete", func(repoID, _ string) *http.Response {
			return c.DeleteJSON(t, "/api/v2.1/repos/batch-delete-item/", map[string]interface{}{"repo_id": repoID, "parent_dir": "/folder", "dirents": []string{"current.txt"}})
		}, "sub/"},
		{"revert file", revert("file", "/folder/old.txt"), "current.txt old.txt sub/"},
		{"revert folder", revert("dir", "/folder/old"), "current.txt old/ sub/"},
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
				otherHead := libraryHeadCommit(t, tenant.orgID, otherID)
				assertUnavailable(t, tenant.orgID, repoID, func() *http.Response { return tc.request(repoID, history) })
				if libraryHeadCommit(t, tenant.orgID, otherID) != otherHead {
					t.Error("a refused request changed the other library")
				}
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
				if got := folderNames(t, c, repoID, "/folder"); got != tc.folder {
					t.Errorf("/folder = %q, want %q", got, tc.folder)
				}
				for path, want := range map[string]string{"current.txt": "current", "sub/nested.txt": "nested", "renamed/nested.txt": "nested"} {
					if !strings.Contains(tc.folder, strings.TrimSuffix(path, "nested.txt")) {
						continue
					}
					if got := string(downloadRepoFile(t, c, repoID, "/folder/"+path)); got != want {
						t.Errorf("%s = %q, want %q", path, got, want)
					}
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
	for _, tc := range []struct {
		name, want string
		request    func(t *testing.T, repoID string)
	}{
		{"create folder", "new/", func(t *testing.T, repoID string) {
			assertStatus(t, "create folder", c.PostJSON(t, "/api2/repos/"+repoID+"/dir/?p=/new", nil), http.StatusCreated)
		}},
		{"upload", "new.txt", func(t *testing.T, repoID string) {
			if status, body := uploadFileThroughLinkStatus(t, c, getUploadLink(t, c, repoID, "/"), "new.txt", "/", "new"); status != http.StatusOK {
				t.Errorf("upload: %d %s", status, body)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			tc.request(t, repoID)
			if got := folderNames(t, c, repoID, "/"); got != tc.want {
				t.Errorf("library root = %q, want %q", got, tc.want)
			}
		})
	}
}

// A batch publishes each item on its own. If a later one cannot be read, the answer must
// say which ones are done instead of inviting the client to repeat, and duplicate, them.
func TestPartialBatchReportsTheCompletedItems(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "partial-batch")
	c := tenant.client
	batch := func(route string) func(string, []string) *http.Response {
		return func(repoID string, names []string) *http.Response {
			return c.PostJSON(t, "/api/v2.1/repos/"+route+"/", map[string]interface{}{
				"src_repo_id": repoID, "src_parent_dir": "/source", "src_dirents": names,
				"dst_repo_id": repoID, "dst_parent_dir": "/folder", "conflict_policy": "autorename",
			})
		}
	}
	for _, tc := range []struct {
		name      string
		request   func(repoID string, names []string) *http.Response
		completed string
	}{
		{"batch copy", batch("sync-batch-copy-item"), "first.txt"},
		{"batch move", batch("sync-batch-move-item"), "first.txt"},
		{"copy several", func(repoID string, names []string) *http.Response {
			return c.PostJSON(t, "/api/v2.1/repos/"+repoID+"/file/copy/", map[string]interface{}{
				"src_dir": "/source", "filename": names, "dst_dir": "/folder", "conflict_policy": "autorename"})
		}, "/source/first.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repoID := createContentFixture(t, c, fmt.Sprintf("inttest-partial-%d", time.Now().UnixNano()))
			uploadTestFile(t, c, repoID, "/source", "first.txt", "first")
			uploadTestFile(t, c, repoID, "/source/sub", "second.txt", "second")
			uploadTestFile(t, c, repoID, "/source/sub", "third.txt", "third")

			show := hideDirectory(t, repoID, "/source/sub")
			// Nothing is done yet: the whole request can be repeated.
			assertUnavailable(t, tenant.orgID, repoID, func() *http.Response {
				return tc.request(repoID, []string{"sub/second.txt", "sub/third.txt"})
			})
			resp := tc.request(repoID, []string{"first.txt", "sub/second.txt"})
			retryAfter, body := resp.Header.Get("Retry-After"), responseBody(t, resp)
			var answer struct{ Completed []string }
			if err := json.Unmarshal([]byte(body), &answer); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusInternalServerError || retryAfter != "" || fmt.Sprint(answer.Completed) != "["+tc.completed+"]" {
				t.Errorf("status=%d Retry-After=%q body=%s", resp.StatusCode, retryAfter, body)
			}
			if got := folderNames(t, c, repoID, "/folder"); got != "first.txt" {
				t.Errorf("/folder = %q, want only the completed item", got)
			}
			show()
			assertStatus(t, "repeat the others", tc.request(repoID, []string{"sub/second.txt"}), http.StatusOK)
			if got := folderNames(t, c, repoID, "/folder"); got != "first.txt second.txt" {
				t.Errorf("/folder = %q", got)
			}
		})
	}
}

// A move between libraries publishes the destination first. If the original cannot be
// removed afterwards, the answer must not invite the client to repeat the move.
func TestMoveBetweenLibrariesReportsAKeptOriginal(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "kept-original")
	c := tenant.client
	newLibrary := func() string {
		return createContentFixture(t, c, fmt.Sprintf("inttest-kept-%d", time.Now().UnixNano()))
	}
	src, dst := newLibrary(), newLibrary()
	uploadTestFile(t, c, src, "/source", "file.txt", "file")
	srcHead, dstHead := libraryHeadCommit(t, tenant.orgID, src), libraryHeadCommit(t, tenant.orgID, dst)

	barrier := &crossRepoMoveDestinationHeadBarrier{dst: dst, reached: make(chan struct{}), release: make(chan struct{})}
	resume := sync.OnceFunc(func() { close(barrier.release) })
	defer resume()
	database := w2EvidenceSession(t, splitEnvOrDefault("CASSANDRA_HOSTS", "cassandra:9042")[0], barrier)
	body, _ := json.Marshal(map[string]interface{}{
		"src_repo_id": src, "src_parent_dir": "/source", "src_dirents": []string{"file.txt"},
		"dst_repo_id": dst, "dst_parent_dir": "/folder", "conflict_policy": "autorename",
	})
	rec, done := httptest.NewRecorder(), make(chan struct{})
	go func() {
		defer close(done)
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		ctx.Request.Header.Set("Content-Type", "application/json")
		ctx.Set("org_id", tenant.orgID)
		ctx.Set("user_id", tenant.userID)
		v2.NewBatchOperationHandler(database, &config.Config{}).SyncBatchMove(ctx)
	}()
	select {
	case <-barrier.reached:
	case <-done:
		t.Fatalf("the move ended before publishing the destination: %d %s", rec.Code, rec.Body)
	case <-time.After(30 * time.Second):
		t.Fatal("the destination was not published")
	}
	show := hideDirectory(t, src, "/source")
	resume()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the move did not end")
	}
	show()

	if rec.Code != http.StatusInternalServerError || rec.Header().Get("Retry-After") != "" || !strings.Contains(rec.Body.String(), "copied to the destination library") {
		t.Errorf("status=%d Retry-After=%q body=%s", rec.Code, rec.Header().Get("Retry-After"), rec.Body)
	}
	if libraryHeadCommit(t, tenant.orgID, src) != srcHead || libraryHeadCommit(t, tenant.orgID, dst) == dstHead {
		t.Error("want the destination published and the source unchanged")
	}
	for name, repoPath := range map[string][2]string{"original": {src, "/source/file.txt"}, "copy": {dst, "/folder/file.txt"}} {
		if got := string(downloadRepoFile(t, c, repoPath[0], repoPath[1])); got != "file" {
			t.Errorf("%s = %q", name, got)
		}
	}
}

// Going back to an old version whose folders cannot be read is retryable too: the
// item exists in that version, so it must not be answered as not found.
func TestRestoreFromAnUnreadableVersion(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "unreadable-version")
	c := tenant.client
	helper := v2.NewFSHelper(shareProjectionDBForTest(t))
	revert := func(kind, path string) func(string, string) *http.Response {
		return func(repoID, history string) *http.Response {
			return c.PostForm(t, "/api/v2.1/repos/"+repoID+"/"+kind+"/?operation=revert&p="+path, url.Values{"commit_id": {history}})
		}
	}
	restore := func(path string) func(string, string) *http.Response {
		return func(repoID, history string) *http.Response {
			return c.PostJSON(t, "/api/v2.1/repos/"+repoID+"/file/restore/", map[string]string{"commit_id": history, "p": path})
		}
	}
	for _, tc := range []struct {
		name    string
		request func(repoID, history string) *http.Response
		hidden  []string
		folder  string
	}{
		{"revert file", revert("file", "/folder/old.txt"), []string{"/", "/folder"}, "old.txt"},
		{"revert folder", revert("dir", "/folder/old"), []string{"/", "/folder", "/folder/old", "/folder/old/deep"}, "old/"},
		{"restore file", restore("/folder/old.txt"), []string{"/", "/folder"}, "old.txt"},
		{"restore folder", restore("/folder/old"), []string{"/", "/folder", "/folder/old", "/folder/old/deep"}, "old/"},
	} {
		for _, hidden := range tc.hidden {
			t.Run(tc.name+" with old "+hidden, func(t *testing.T) {
				repoID := createContentFixture(t, c, fmt.Sprintf("inttest-old-version-%d", time.Now().UnixNano()))
				uploadTestFile(t, c, repoID, "/folder", "old.txt", "old")
				uploadTestFile(t, c, repoID, "/folder/old/deep", "inside.txt", "inside")
				history := libraryHeadCommit(t, tenant.orgID, repoID)
				old, err := helper.TraverseToPath(repoID, hidden)
				if err != nil {
					t.Fatal(err)
				}
				batchDeleteFiles(t, c, repoID, "/folder", []string{"old.txt", "old"})

				show := hideDirectoryObject(t, repoID, old.TargetFSID)
				assertUnavailable(t, tenant.orgID, repoID, func() *http.Response { return tc.request(repoID, history) })
				show()
				assertStatus(t, "once the version can be read", tc.request(repoID, history), http.StatusOK)
				if got := folderNames(t, c, repoID, "/folder"); got != tc.folder {
					t.Errorf("/folder = %q, want %q", got, tc.folder)
				}
				if tc.folder == "old/" {
					if got := string(downloadRepoFile(t, c, repoID, "/folder/old/deep/inside.txt")); got != "inside" {
						t.Errorf("inside.txt = %q", got)
					}
				}
			})
		}
	}
}

// Desktop clients publish empty folders and files with an ID that is never stored. They
// are not unreadable, so they can be restored and copied.
func TestEmptyItemsOfDesktopClientsCanBeRestoredAndCopied(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "empty-desktop-folder")
	c := tenant.client
	helper := v2.NewFSHelper(shareProjectionDBForTest(t))
	id, now := fmt.Sprintf("%040d", 0), time.Now().Unix()
	empty := []v2.FSEntry{{Name: "empty", ID: id, Mode: v2.ModeDir, MTime: now}, {Name: "empty.txt", ID: id, Mode: v2.ModeFile, MTime: now}}
	storedFiles := func(repoID string) int64 {
		return traffic.ReadStorageSnapshot(shareProjectionDBForTest(t), traffic.LibraryStorageScope(tenant.orgID, repoID)).FileCount
	}
	for _, item := range []string{"parent", "empty", "empty.txt"} {
		newFixture := func(t *testing.T) string {
			repoID := createContentFixture(t, c, fmt.Sprintf("inttest-empty-folder-%d", time.Now().UnixNano()))
			snapshot, err := helper.GetLibraryHeadSnapshot(repoID)
			if err != nil {
				t.Fatal(err)
			}
			parent, err := helper.CreateDirectoryFSObject(repoID, empty)
			if err != nil {
				t.Fatal(err)
			}
			root, err := helper.CreateDirectoryFSObject(repoID, append(empty[:2:2], v2.FSEntry{Name: "parent", ID: parent, Mode: v2.ModeDir, MTime: now}))
			if err != nil {
				t.Fatal(err)
			}
			commit, err := helper.CreateCommit(repoID, tenant.userID, root, snapshot.HeadCommitID, "desktop")
			if err != nil {
				t.Fatal(err)
			}
			if err := helper.UpdateLibraryHeadFromSnapshot(snapshot, repoID, commit, snapshot.HeadCommitID); err != nil {
				t.Fatal(err)
			}
			return repoID
		}
		check := func(t *testing.T, repoID string) {
			t.Helper()
			entry, err := helper.TraverseToPath(repoID, "/"+item)
			if err != nil || entry.TargetEntry == nil {
				t.Fatalf("/%s is missing: %v", item, err)
			}
			if item == "parent" {
				if got := folderNames(t, c, repoID, "/parent"); got != "empty.txt empty/" {
					t.Errorf("/parent = %q", got)
				}
			} else if entry.TargetEntry.ID != id {
				t.Errorf("/%s has ID %s", item, entry.TargetEntry.ID)
			}
		}
		for name, request := range map[string]func(t *testing.T, repoID, history string) *http.Response{
			"restore": func(t *testing.T, repoID, history string) *http.Response {
				return c.PostJSON(t, "/api/v2.1/repos/"+repoID+"/file/restore/", map[string]string{"commit_id": history, "p": "/" + item})
			},
			"revert": func(t *testing.T, repoID, history string) *http.Response {
				kind := "dir"
				if item == "empty.txt" {
					kind = "file"
				}
				return c.PostForm(t, "/api/v2.1/repos/"+repoID+"/"+kind+"/?operation=revert&p=/"+item, url.Values{"commit_id": {history}})
			},
		} {
			t.Run(name+" "+item, func(t *testing.T) {
				repoID := newFixture(t)
				history := libraryHeadCommit(t, tenant.orgID, repoID)
				batchDeleteFiles(t, c, repoID, "/", []string{item})
				assertStatus(t, name, request(t, repoID, history), http.StatusOK)
				check(t, repoID)
			})
		}
		t.Run("copy to another library "+item, func(t *testing.T) {
			src, dst := newFixture(t), createContentFixture(t, c, fmt.Sprintf("inttest-empty-target-%d", time.Now().UnixNano()))
			before, copied := storedFiles(dst), map[string]int64{"parent": 1, "empty.txt": 1}[item]
			copyItem := func() {
				t.Helper()
				assertStatus(t, "copy", c.PostJSON(t, "/api/v2.1/repos/sync-batch-copy-item/", map[string]interface{}{
					"src_repo_id": src, "src_parent_dir": "/", "src_dirents": []string{item}, "dst_repo_id": dst, "dst_parent_dir": "/",
				}), http.StatusOK)
			}
			// The counters change after the answer to a delete.
			waitForCount := func() {
				t.Helper()
				for deadline := time.Now().Add(10 * time.Second); storedFiles(dst) != before; time.Sleep(100 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("%d files counted after deleting the copy, want %d", storedFiles(dst), before)
					}
				}
			}
			copyItem()
			check(t, dst)
			if got := storedFiles(dst) - before; got != copied {
				t.Errorf("the copy counted %d files, want %d", got, copied)
			}
			if item != "empty.txt" {
				folder := map[string]string{"parent": "/parent/empty", "empty": "/empty"}[item]
				if got := folderNames(t, c, dst, folder); got != "" {
					t.Errorf("%s = %q, want an empty folder", folder, got)
				}
				resp := c.Get(t, "/api/v2.1/repos/"+dst+"/dir/?p="+folder)
				assertStatus(t, "open "+folder, resp, http.StatusOK)
				if status, body := uploadFileThroughLinkStatus(t, c, getUploadLink(t, c, dst, folder), "new.txt", folder, "new"); status != http.StatusOK {
					t.Errorf("upload into %s: %d %s", folder, status, body)
				}
				if got := folderNames(t, c, dst, folder); got != "new.txt" {
					t.Errorf("%s after the upload = %q", folder, got)
				}
			}
			batchDeleteFiles(t, c, dst, "/", []string{item})
			waitForCount()
			if item == "empty.txt" {
				copyItem()
				assertStatus(t, "delete one", c.Delete(t, "/api/v2.1/repos/"+dst+"/file/?p=/empty.txt"), http.StatusOK)
				waitForCount()
			}
		})
	}
}
