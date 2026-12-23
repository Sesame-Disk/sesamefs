//go:build integration

package integration

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// uploadToURL posts one file to a /seafhttp/upload-api/ path without credentials.
func uploadToURL(t *testing.T, uploadPath, contentRange, content string, fields map[string]string) (int, string) {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	part, err := w.CreateFormFile("file", "sent.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, content); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, adminClient.baseURL+uploadPath+"?ret-json=1", &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	if contentRange != "" {
		req.Header.Set("Content-Range", contentRange)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, responseBody(t, resp)
}

// The destination folder travels in the request, so the server has to keep whoever
// holds a public link inside the folder the link was created for.
func TestPublicLinkUploadsStayInTheirFolder(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "link-upload-folder")
	repoID := createContentFixture(t, tenant.client, fmt.Sprintf("inttest-link-upload-folder-%d", time.Now().UnixNano()))
	// /inbox2 shares a name prefix with the link's folder without being inside it.
	for _, dir := range []string{"/inbox", "/inbox2", "/private"} {
		resp := tenant.client.PostForm(t, "/api2/repos/"+repoID+"/dir/?p="+dir, url.Values{"operation": {"mkdir"}})
		assertStatus(t, "mkdir "+dir, resp, http.StatusCreated)
	}
	uploadPath := func(t *testing.T, route, linkPath, query string) string {
		resp := tenant.client.PostJSON(t, "/api/v2.1/"+route+"/", map[string]interface{}{
			"repo_id": repoID, "path": linkPath,
			"permissions": `{"can_edit":false,"can_download":true,"can_upload":true}`,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("create %s: status=%d body=%s", route, resp.StatusCode, responseBody(t, resp))
		}
		token, _ := responseJSON(t, resp)["token"].(string)
		resp = visitPublicLink(t, "/api/v2.1/"+route+"/"+token+"/upload/"+query)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s upload URL: status=%d body=%s", route, resp.StatusCode, responseBody(t, resp))
		}
		link, _ := responseJSON(t, resp)["upload_link"].(string)
		parsed, err := url.Parse(link)
		if err != nil || parsed.Path == "" {
			t.Fatalf("%s returned upload URL %q: %v", route, link, err)
		}
		return parsed.Path
	}
	names := func(dir string) string {
		resp := tenant.client.Get(t, "/api2/repos/"+repoID+"/dir/?p="+dir)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("list %s: status=%d body=%s", dir, resp.StatusCode, responseBody(t, resp))
		}
		return responseBody(t, resp)
	}

	for _, route := range []string{"upload-links", "share-links"} {
		t.Run(route, func(t *testing.T) {
			target := uploadPath(t, route, "/inbox", "")
			head := libraryHeadCommit(t, tenant.orgID, repoID)
			for name, fields := range map[string]map[string]string{
				"another folder":           {"parent_dir": "/private"},
				"library root":             {"parent_dir": "/"},
				"new folder":               {"parent_dir": "/made-by-visitor"},
				"same name prefix":         {"parent_dir": "/inbox2"},
				"dots in parent_dir":       {"parent_dir": "/inbox/../private"},
				"dots in relative_path":    {"parent_dir": "/inbox", "relative_path": "../private/sent.txt"},
				"dots in relative folder":  {"parent_dir": "/inbox", "relative_path": "../private/"},
				"dots as the file name":    {"parent_dir": "/inbox", "relative_path": "sub/.."},
				"relative_path, no parent": {"relative_path": "../private/sent.txt"},
			} {
				for kind, contentRange := range map[string]string{"single": "", "chunked": "bytes 0-6/7"} {
					if status, body := uploadToURL(t, target, contentRange, "outside", fields); status != http.StatusForbidden {
						t.Errorf("%s (%s): status=%d body=%s, want 403", name, kind, status, body)
					}
				}
			}
			if after := libraryHeadCommit(t, tenant.orgID, repoID); after != head {
				t.Errorf("a refused upload changed the library: HEAD %s -> %s", head, after)
			}

			// What the web client sends: the link's absolute folder, plus the relative
			// folder when a whole directory is uploaded.
			for i, fields := range []map[string]string{
				nil,
				{"parent_dir": "/inbox"},
				{"parent_dir": "/inbox/"},
				{"parent_dir": "/inbox", "relative_path": "album/day1/"},
			} {
				if status, body := uploadToURL(t, target, "", fmt.Sprintf("%s inside %d", route, i), fields); status != http.StatusOK {
					t.Errorf("inside %v: status=%d body=%s, want 200", fields, status, body)
				}
			}
			if status, body := uploadToURL(t, target, "bytes 0-6/7", "chunked", map[string]string{"parent_dir": "/inbox", "resumableIdentifier": route}); status != http.StatusOK {
				t.Errorf("chunked inside: status=%d body=%s, want 200", status, body)
			}
		})
	}
	if got := names("/inbox"); !strings.Contains(got, "sent.txt") {
		t.Errorf("/inbox misses the uploaded file: %s", got)
	}
	if got := names("/inbox/album/day1"); !strings.Contains(got, "sent.txt") {
		t.Errorf("/inbox/album/day1 misses the uploaded file: %s", got)
	}

	// A subfolder opened inside a shared folder, and a link to the whole library.
	sub := uploadPath(t, "share-links", "/inbox", "?path=/album")
	if status, body := uploadToURL(t, sub, "", "subfolder", map[string]string{"parent_dir": "/inbox/album/"}); status != http.StatusOK {
		t.Errorf("subfolder: status=%d body=%s, want 200", status, body)
	}
	root := uploadPath(t, "share-links", "/", "")
	if status, body := uploadToURL(t, root, "", "whole library", map[string]string{"parent_dir": "/private"}); status != http.StatusOK {
		t.Errorf("link to the whole library: status=%d body=%s, want 200", status, body)
	}

	// Authenticated uploads take their folder from the request by design.
	resp := tenant.client.Get(t, "/api2/repos/"+repoID+"/upload-link/?p=/inbox")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("member upload link: status=%d body=%s", resp.StatusCode, responseBody(t, resp))
	}
	own, err := url.Parse(strings.Trim(strings.TrimSpace(responseBody(t, resp)), `"`))
	if err != nil {
		t.Fatal(err)
	}
	if status, body := uploadToURL(t, own.Path, "", "member", map[string]string{"parent_dir": "/inbox2"}); status != http.StatusOK {
		t.Errorf("member upload to another folder: status=%d body=%s, want 200", status, body)
	}
}
