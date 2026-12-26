//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	v2 "github.com/Sesame-Disk/sesamefs/internal/api/v2"
	"github.com/gin-gonic/gin"
)

func uploadThroughV2Route(t *testing.T, c *testClient, repoID, parentDir, filename, content, replace string) *http.Response {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for k, v := range map[string]string{"parent_dir": parentDir, "replace": replace} {
		if err := form.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	part, err := form.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(part, content)
	form.Close()
	req, err := http.NewRequest(http.MethodPost, c.baseURL+"/api/v2.1/repos/"+repoID+"/upload/", &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Authorization", "Token "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// folderNames lists a folder as "name" or "name/", sorted.
func folderNames(t *testing.T, c *testClient, repoID, dir string) string {
	t.Helper()
	resp := c.Get(t, "/api2/repos/"+repoID+"/dir/?p="+url.QueryEscape(dir))
	if resp.StatusCode != http.StatusOK {
		return fmt.Sprintf("status %d", resp.StatusCode)
	}
	var entries []struct{ Name, Type string }
	if err := json.Unmarshal([]byte(responseBody(t, resp)), &entries); err != nil {
		t.Fatalf("parse listing of %s: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Type == "dir" {
			e.Name += "/"
		}
		names = append(names, e.Name)
	}
	sort.Strings(names)
	return strings.Join(names, " ")
}

func assertRefusedWithoutChange(t *testing.T, orgID, repoID string, want int, request func() *http.Response) {
	t.Helper()
	head := libraryHeadCommit(t, orgID, repoID)
	assertStatus(t, "request", request(), want)
	if after := libraryHeadCommit(t, orgID, repoID); after != head {
		t.Errorf("a refused request changed the library: HEAD %s -> %s", head, after)
	}
}

// A file used as the destination folder must be refused: adding an entry to it would
// replace its content with a folder.
func TestFileIsRefusedAsDestinationFolder(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "file-destination")
	c, stamp := tenant.client, time.Now().UnixNano()
	newLibrary := func(name string) string {
		return createContentFixture(t, c, fmt.Sprintf("inttest-destination-%s-%d", name, stamp))
	}
	repoID, otherID := newLibrary("main"), newLibrary("other")
	repo := "/api/v2.1/repos/" + repoID
	uploadTestFile(t, c, repoID, "/", "source.txt", "source")
	uploadTestFile(t, c, repoID, "/", "second.txt", "second")

	// /was-folder existed as a folder with content, and is now a file.
	assertStatus(t, "mkdir", c.PostJSON(t, "/api2/repos/"+repoID+"/dir/?p=/was-folder", nil), http.StatusCreated)
	assertStatus(t, "mkdir", c.PostJSON(t, "/api2/repos/"+repoID+"/dir/?p=/was-folder/sub", nil), http.StatusCreated)
	uploadTestFile(t, c, repoID, "/was-folder", "old.txt", "old")
	history := libraryHeadCommit(t, tenant.orgID, repoID)
	batchDeleteFiles(t, c, repoID, "/", []string{"was-folder"})
	uploadTestFile(t, c, repoID, "/", "was-folder", "now a file")

	batch := func(route, dstRepo string) func() *http.Response {
		return func() *http.Response {
			return c.PostJSON(t, "/api/v2.1/repos/"+route+"/", map[string]interface{}{
				"src_repo_id": repoID, "src_parent_dir": "/", "src_dirents": []string{"source.txt"},
				"dst_repo_id": dstRepo, "dst_parent_dir": "/keep.txt",
			})
		}
	}
	copyFiles := func(names ...string) func() *http.Response {
		return func() *http.Response {
			return c.PostJSON(t, repo+"/file/copy/", map[string]interface{}{"src_dir": "/", "filename": names, "dst_dir": "/keep.txt"})
		}
	}
	revert := func(kind, path string) func() *http.Response {
		return func() *http.Response {
			return c.PostForm(t, repo+"/"+kind+"/?operation=revert&p="+path, url.Values{"commit_id": {history}})
		}
	}
	for _, tc := range []struct {
		name, target string
		status       int
		request      func() *http.Response
	}{
		{"create folder", repoID, http.StatusBadRequest, func() *http.Response {
			return c.PostJSON(t, "/api2/repos/"+repoID+"/dir/?p=/keep.txt/new", nil)
		}},
		{"create file", repoID, http.StatusBadRequest, func() *http.Response {
			return c.PostForm(t, repo+"/file/?p=/keep.txt/new.txt", url.Values{"operation": {"create"}})
		}},
		{"copy one", repoID, http.StatusBadRequest, copyFiles("source.txt")},
		{"copy several", repoID, http.StatusBadRequest, copyFiles("source.txt", "second.txt")},
		{"batch copy", repoID, http.StatusBadRequest, batch("sync-batch-copy-item", repoID)},
		{"batch copy to another library", otherID, http.StatusBadRequest, batch("sync-batch-copy-item", otherID)},
		{"batch move to another library", otherID, http.StatusBadRequest, batch("sync-batch-move-item", otherID)},
		{"batch move", repoID, http.StatusNotFound, batch("sync-batch-move-item", repoID)},
		{"v2 upload", repoID, http.StatusBadRequest, func() *http.Response {
			return uploadThroughV2Route(t, c, repoID, "/keep.txt", "new.txt", "new", "0")
		}},
		{"block upload", repoID, http.StatusBadRequest, func() *http.Response {
			return uploadFileViaBlocksFlow(t, c, repoID, "/keep.txt", "new.txt", [][]byte{[]byte(fmt.Sprint("new", stamp))}, false)
		}},
		{"revert file", repoID, http.StatusBadRequest, revert("file", "/was-folder/old.txt")},
		{"revert folder", repoID, http.StatusBadRequest, revert("dir", "/was-folder/sub")},
		{"v2 upload replacing a folder", repoID, http.StatusBadRequest, func() *http.Response {
			return uploadThroughV2Route(t, c, repoID, "/", "folder", "new", "1")
		}},
		{"block upload replacing a folder", repoID, http.StatusBadRequest, func() *http.Response {
			return uploadFileViaBlocksFlow(t, c, repoID, "/", "folder", [][]byte{[]byte(fmt.Sprint("replace", stamp))}, true)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertRefusedWithoutChange(t, tenant.orgID, tc.target, tc.status, tc.request)
		})
	}
	const want = "folder/ keep.txt second.txt source.txt was-folder"
	if got := folderNames(t, c, repoID, "/"); got != want {
		t.Errorf("library root = %q, want %q", got, want)
	}

	t.Run("folders are still accepted", func(t *testing.T) {
		assertStatus(t, "create folder", c.PostJSON(t, "/api2/repos/"+repoID+"/dir/?p=/folder/sub", nil), http.StatusCreated)
		assertStatus(t, "create file", c.PostForm(t, repo+"/file/?p=/folder/sub/made.txt", url.Values{"operation": {"create"}}), http.StatusCreated)
		assertStatus(t, "copy", c.PostJSON(t, repo+"/file/copy/", map[string]string{"src_path": "/source.txt", "dst_dir": "/folder/sub"}), http.StatusOK)
		assertStatus(t, "v2 upload", uploadThroughV2Route(t, c, repoID, "/folder/sub", "v2.txt", "v2", "0"), http.StatusOK)
		assertStatus(t, "v2 upload replacing a file", uploadThroughV2Route(t, c, repoID, "/folder/sub", "v2.txt", "v2 again", "1"), http.StatusOK)
		if got, want := folderNames(t, c, repoID, "/folder/sub"), "made.txt source.txt v2.txt"; got != want {
			t.Errorf("/folder/sub = %q, want %q", got, want)
		}
		if got := string(downloadRepoFile(t, c, repoID, "/folder/sub/v2.txt")); got != "v2 again" {
			t.Errorf("replaced file = %q", got)
		}
	})
}

// Restoring from the trash puts an item back in its own folder and drops nothing.
func TestTrashRestoreUsesTheOriginalFolder(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "trash-restore-folder")
	c := tenant.client
	restoreFile := func(t *testing.T, repoID, commit, path string) bool {
		resp := c.PostJSON(t, "/api/v2.1/repos/"+repoID+"/file/restore/", map[string]string{"commit_id": commit, "p": path})
		t.Logf("restore %s: status=%d body=%s", path, resp.StatusCode, responseBody(t, resp))
		return resp.StatusCode == http.StatusOK
	}
	revertDirents := func(t *testing.T, repoID, commit, path string) bool {
		resp := c.PostForm(t, "/api/v2.1/repos/"+repoID+"/trash/revert-dirents/", url.Values{"commit_id": {commit}, "path": {path}})
		body := responseBody(t, resp)
		t.Logf("revert %s: status=%d body=%s", path, resp.StatusCode, body)
		var result struct{ Success, Failed []struct{ Path string } }
		return json.Unmarshal([]byte(body), &result) == nil && len(result.Success) == 1 && len(result.Failed) == 0
	}
	for _, route := range []struct {
		name string
		send func(t *testing.T, repoID, commit, path string) bool
	}{{"restore", restoreFile}, {"revert-dirents", revertDirents}} {
		restore := func(t *testing.T, repoID, commit, path string) {
			t.Helper()
			if !route.send(t, repoID, commit, path) {
				t.Errorf("%s was not restored", path)
			}
		}
		// A library with /folder/sub/report.txt, and its HEAD at that point.
		fixture := func(t *testing.T) (string, string) {
			repoID := createContentFixture(t, c, fmt.Sprintf("inttest-trash-folder-%d", time.Now().UnixNano()))
			assertStatus(t, "mkdir", c.PostJSON(t, "/api2/repos/"+repoID+"/dir/?p=/folder/sub", nil), http.StatusCreated)
			uploadTestFile(t, c, repoID, "/folder/sub", "report.txt", "deleted")
			return repoID, libraryHeadCommit(t, tenant.orgID, repoID)
		}
		expect := func(t *testing.T, repoID string, folders, files map[string]string) {
			t.Helper()
			for dir, want := range folders {
				if got := folderNames(t, c, repoID, dir); got != want {
					t.Errorf("%s = %q, want %q", dir, got, want)
				}
			}
			for path, want := range files {
				if t.Failed() {
					return
				}
				if got := string(downloadRepoFile(t, c, repoID, url.QueryEscape(path))); got != want {
					t.Errorf("%s = %q, want %q", path, got, want)
				}
			}
		}
		t.Run(route.name+"/nested", func(t *testing.T) {
			repoID, commit := fixture(t)
			batchDeleteFiles(t, c, repoID, "/folder/sub", []string{"report.txt"})
			uploadTestFile(t, c, repoID, "/folder", "report.txt", "another report")
			restore(t, repoID, commit, "/folder/sub/report.txt")
			expect(t, repoID, map[string]string{"/": "folder/ keep.txt", "/folder": "report.txt sub/", "/folder/sub": "report.txt"},
				map[string]string{"/folder/report.txt": "another report", "/folder/sub/report.txt": "deleted"})
		})
		t.Run(route.name+"/name in use", func(t *testing.T) {
			repoID, commit := fixture(t)
			batchDeleteFiles(t, c, repoID, "/folder/sub", []string{"report.txt"})
			uploadTestFile(t, c, repoID, "/folder/sub", "report.txt", "newer")
			restore(t, repoID, commit, "/folder/sub/report.txt")
			expect(t, repoID, map[string]string{"/folder/sub": "report (1).txt report.txt"},
				map[string]string{"/folder/sub/report.txt": "newer", "/folder/sub/report (1).txt": "deleted"})
		})
		t.Run(route.name+"/folder is gone", func(t *testing.T) {
			repoID, commit := fixture(t)
			uploadTestFile(t, c, repoID, "/", "report.txt", "root report")
			batchDeleteFiles(t, c, repoID, "/folder", []string{"sub"})
			restore(t, repoID, commit, "/folder/sub/report.txt")
			expect(t, repoID, map[string]string{"/": "folder/ keep.txt report (1).txt report.txt", "/folder": ""},
				map[string]string{"/report.txt": "root report", "/report (1).txt": "deleted"})
		})
		t.Run(route.name+"/folder is now a file", func(t *testing.T) {
			repoID, commit := fixture(t)
			batchDeleteFiles(t, c, repoID, "/folder", []string{"sub"})
			uploadTestFile(t, c, repoID, "/folder", "sub", "a file")
			restore(t, repoID, commit, "/folder/sub/report.txt")
			expect(t, repoID, map[string]string{"/": "folder/ keep.txt report.txt", "/folder": "sub"},
				map[string]string{"/folder/sub": "a file", "/report.txt": "deleted"})
		})
		t.Run(route.name+"/same content is back", func(t *testing.T) {
			repoID, commit := fixture(t)
			batchDeleteFiles(t, c, repoID, "/folder/sub", []string{"report.txt"})
			uploadTestFile(t, c, repoID, "/folder/sub", "report.txt", "deleted")
			head := libraryHeadCommit(t, tenant.orgID, repoID)
			restore(t, repoID, commit, "/folder/sub/report.txt")
			if after := libraryHeadCommit(t, tenant.orgID, repoID); after != head {
				t.Errorf("restoring over the same content changed the library: HEAD %s -> %s", head, after)
			}
		})
		// The restore finds the same content in an old version of the library, and the
		// item was deleted since then: it must restore it, not answer that it is there.
		t.Run(route.name+"/same content in an old version", func(t *testing.T) {
			repoID, commit := fixture(t)
			visits := 0
			deleteOnce := func() {
				if visits++; visits == 1 {
					batchDeleteFiles(t, c, repoID, "/folder/sub", []string{"report.txt"})
				}
			}
			t.Cleanup(v2.SetRestoreTrashPublicationBarriersForTest(repoID, nil, deleteOnce))
			t.Cleanup(v2.SetRevertDirentsPublicationBarriersForTest(repoID, nil, func(string) { deleteOnce() }))
			handler := v2.NewTrashHandler(shareProjectionDBForTest(t))
			rec := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(rec)
			ctx.Params = gin.Params{{Key: "repo_id", Value: repoID}}
			ctx.Set("org_id", tenant.orgID)
			ctx.Set("user_id", tenant.userID)
			if route.name == "restore" {
				body := fmt.Sprintf(`{"commit_id":%q,"p":"/folder/sub/report.txt"}`, commit)
				ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
				ctx.Request.Header.Set("Content-Type", "application/json")
				handler.RestoreTrashItem(ctx)
			} else {
				form := url.Values{"commit_id": {commit}, "path": {"/folder/sub/report.txt"}}
				ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode()))
				ctx.Request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				handler.RevertDirents(ctx)
			}
			t.Logf("status=%d body=%s", rec.Code, rec.Body.String())
			if rec.Code != http.StatusOK || visits != 2 {
				t.Errorf("status = %d after %d attempts, want 200 after 2", rec.Code, visits)
			}
			expect(t, repoID, map[string]string{"/folder/sub": "report.txt"}, map[string]string{"/folder/sub/report.txt": "deleted"})
		})
		// A folder object that has not reached this region yet must not read as empty:
		// the restore would publish the folder without its current content.
		for _, dir := range []string{"/", "/folder", "/folder/sub"} {
			t.Run(route.name+"/unreadable "+dir, func(t *testing.T) {
				repoID, commit := fixture(t)
				batchDeleteFiles(t, c, repoID, "/folder/sub", []string{"report.txt"})
				uploadTestFile(t, c, repoID, "/folder/sub", "current.txt", "current")
				database := shareProjectionDBForTest(t)
				helper := v2.NewFSHelper(database)
				current, err := helper.TraverseToPath(repoID, dir)
				if err != nil {
					t.Fatal(err)
				}
				if err := database.Session().Query(`DELETE FROM fs_objects WHERE library_id = ? AND fs_id = ?`, repoID, current.TargetFSID).Exec(); err != nil {
					t.Fatal(err)
				}
				head := libraryHeadCommit(t, tenant.orgID, repoID)
				if route.send(t, repoID, commit, "/folder/sub/report.txt") {
					t.Error("the restore succeeded without reading the current folder")
				}
				if after := libraryHeadCommit(t, tenant.orgID, repoID); after != head {
					t.Errorf("a failed restore changed the library: HEAD %s -> %s", head, after)
				}
			})
		}
	}
}
