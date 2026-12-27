//go:build integration

package integration

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	v2 "github.com/Sesame-Disk/sesamefs/internal/api/v2"
)

// Desktop clients publish empty files and folders with the all-zeros ID and never upload
// an object for it. After a sync the server may hold a row with that ID and no type.
func TestEmptyItemsOfDesktopClientsCanBeDownloaded(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "empty-desktop-download")
	c := tenant.client
	database := shareProjectionDBForTest(t)
	helper := v2.NewFSHelper(database)
	id, now := fmt.Sprintf("%040d", 0), time.Now().Unix()
	file := func(name string) v2.FSEntry { return v2.FSEntry{Name: name, ID: id, Mode: v2.ModeFile, MTime: now} }
	empty := []v2.FSEntry{file("empty.md"), file("empty.txt"), {Name: "nothing", ID: id, Mode: v2.ModeDir, MTime: now}}

	publish := func(t *testing.T, repoID string, root string) {
		t.Helper()
		snapshot, err := helper.GetLibraryHeadSnapshot(repoID)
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
	}
	body := func(t *testing.T, label string, resp *http.Response) (string, bool) {
		t.Helper()
		content := responseBody(t, resp)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: %d %s", label, resp.StatusCode, content)
			return "", false
		}
		return content, true
	}
	expectEmpty := func(t *testing.T, label string, resp *http.Response) {
		t.Helper()
		if content, ok := body(t, label, resp); ok && content != "" {
			t.Errorf("%s = %q, want an empty file", label, content)
		}
	}
	// zipFiles returns "name=content" for each file of the archive.
	zipFiles := func(t *testing.T, label string, task *http.Response) string {
		t.Helper()
		token, _ := getJSONMap(t, task)["zip_token"].(string)
		content, ok := body(t, label, visitPublicLink(t, "/seafhttp/zip/"+token))
		if !ok {
			return "error"
		}
		archive, err := zip.NewReader(strings.NewReader(content), int64(len(content)))
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		var files []string
		for _, f := range archive.File {
			r, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			var data bytes.Buffer
			if _, err := io.Copy(&data, r); err != nil {
				t.Fatal(err)
			}
			files = append(files, f.Name+"="+data.String())
		}
		sort.Strings(files)
		return strings.Join(files, " ")
	}

	for _, untypedRow := range []bool{false, true} {
		t.Run(fmt.Sprintf("untyped row %v", untypedRow), func(t *testing.T) {
			repoID := createTestLibrary(t, c, fmt.Sprintf("inttest-empty-download-%d", time.Now().UnixNano()))
			uploadTestFile(t, c, repoID, "/", "full.txt", "full")
			current, err := helper.TraverseToPath(repoID, "/")
			if err != nil {
				t.Fatal(err)
			}
			folder, err := helper.CreateDirectoryFSObject(repoID, append(empty[:3:3], current.Entries...))
			if err != nil {
				t.Fatal(err)
			}
			root, err := helper.CreateDirectoryFSObject(repoID, append(empty[:3:3], v2.FSEntry{Name: "folder", ID: folder, Mode: v2.ModeDir, MTime: now}))
			if err != nil {
				t.Fatal(err)
			}
			publish(t, repoID, root)
			if untypedRow {
				if err := database.Session().Query(`UPDATE fs_objects SET obj_name = ?, full_path = ? WHERE library_id = ? AND fs_id = ?`,
					"empty.txt", "/empty.txt", repoID, id).Exec(); err != nil {
					t.Fatal(err)
				}
			}

			for _, path := range []string{"/empty.txt", "/folder/empty.txt"} {
				link, ok := body(t, "download link", c.Get(t, "/api2/repos/"+repoID+"/file/?p="+path))
				if !ok {
					continue
				}
				parsed, err := url.Parse(strings.Trim(link, "\" \r\n"))
				if err != nil {
					t.Fatal(err)
				}
				expectEmpty(t, "download "+path, c.DoAnonymous(t, http.MethodGet, parsed.RequestURI()))
				expectEmpty(t, "preview "+path, c.Get(t, "/repo/"+repoID+"/raw"+path))
			}
			revision := "?obj_id=" + id + "&p=/empty.txt"
			expectEmpty(t, "history download", c.Get(t, "/repo/"+repoID+"/history/download"+revision))
			expectEmpty(t, "history preview", c.Get(t, "/repo/"+repoID+"/history/raw"+revision))

			const inFolder = "empty.md= empty.txt= full.txt=full"
			const inRoot = "empty.md= empty.txt= folder/empty.md= folder/empty.txt= folder/full.txt=full"
			task := "/api/v2.1/repos/" + repoID + "/zip-task/?p="
			if got := zipFiles(t, "ZIP", c.PostJSON(t, task+"/", nil)); got != inRoot {
				t.Errorf("ZIP = %q, want %q", got, inRoot)
			}

			link := newPublicLink(t, c, "share-links", repoID, "preview_download")
			page := "/d/" + link + "/files/?p=/folder/empty.txt"
			expectEmpty(t, "public preview", visitPublicLink(t, page+"&raw=1"))
			expectEmpty(t, "public download", visitPublicLink(t, page+"&dl=1"))
			for _, name := range []string{"empty.txt", "empty.md"} {
				resp := visitPublicLink(t, "/api/v2.1/share-links/"+link+"/files/bootstrap/?p=/folder/"+name)
				assertStatus(t, "public page of "+name, resp, http.StatusOK)
			}
			// A folder is not a file, whether it is empty or not.
			for _, path := range []string{"/folder/nothing", "/folder"} {
				assertStatus(t, "preview of folder "+path, c.Get(t, "/repo/"+repoID+"/raw"+path), http.StatusNotFound)
				page := "/d/" + link + "/files/?p=" + path
				assertStatus(t, "public preview of folder "+path, visitPublicLink(t, page+"&raw=1"), http.StatusNotFound)
				assertStatus(t, "public download of folder "+path, visitPublicLink(t, page+"&dl=1"), http.StatusNotFound)
				assertStatus(t, "public file page of folder "+path,
					visitPublicLink(t, "/api/v2.1/share-links/"+link+"/files/bootstrap/?p="+path), http.StatusNotFound)
			}
			if untypedRow {
				return // The server limits how many ZIPs a client can start per minute.
			}
			if got := zipFiles(t, "public ZIP", visitPublicLink(t, "/api/v2.1/share-link-zip-task/?share_link_token="+link+"&path=/folder")); got != inFolder {
				t.Errorf("public ZIP = %q, want %q", got, inFolder)
			}

			// A client that empties the library publishes a root without an object.
			publish(t, repoID, id)
			if got := zipFiles(t, "ZIP of an empty library", c.PostJSON(t, task+"/", nil)); got != "" {
				t.Errorf("ZIP of an empty library = %q", got)
			}
		})
	}
}

// Only the all-zeros ID needs no object. Any other missing object stays an error, never an
// empty file or folder.
func TestDownloadsRefuseAMissingObject(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "missing-object-download")
	c := tenant.client
	session := shareProjectionDBForTest(t).Session()
	for _, path := range []string{"/folder", "/folder/file.txt"} {
		t.Run(path, func(t *testing.T) {
			repoID := createTestLibrary(t, c, fmt.Sprintf("inttest-missing-object-%d", time.Now().UnixNano()))
			uploadTestFile(t, c, repoID, "/folder", "file.txt", "content")
			link := strings.Trim(responseBody(t, c.Get(t, "/api2/repos/"+repoID+"/file/?p=/folder/file.txt")), "\" \r\n")
			parsed, err := url.Parse(link)
			if err != nil {
				t.Fatal(err)
			}
			token, _ := getJSONMap(t, c.PostJSON(t, "/api/v2.1/repos/"+repoID+"/zip-task/?p=/", nil))["zip_token"].(string)
			current, err := v2.NewFSHelper(shareProjectionDBForTest(t)).TraverseToPath(repoID, path)
			if err != nil {
				t.Fatal(err)
			}
			fsID := current.TargetFSID
			if err := session.Query(`DELETE FROM fs_objects WHERE library_id = ? AND fs_id = ?`, repoID, fsID).Exec(); err != nil {
				t.Fatal(err)
			}
			assertStatus(t, "download", c.DoAnonymous(t, http.MethodGet, parsed.RequestURI()), http.StatusServiceUnavailable)
			if path == "/folder/file.txt" {
				assertStatus(t, "ZIP", visitPublicLink(t, "/seafhttp/zip/"+token), http.StatusServiceUnavailable)
				assertStatus(t, "preview", c.Get(t, "/repo/"+repoID+"/raw"+path), http.StatusInternalServerError)
			}
		})
	}
}
