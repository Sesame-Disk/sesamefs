//go:build integration

package integration

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"
)

func releaseBlockSession(t *testing.T, c *testClient, repoID, session string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodDelete, c.baseURL+"/api/v2/repos/"+repoID+"/block-upload-session/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Token "+c.token)
	req.Header.Set("X-Block-Upload-Session", session)
	resp, err := c.http.Do(req)
	if err != nil {
		t.Error(err)
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

// An upload that was cancelled or failed must not hold one of the user's slots.
func TestReleasedBlockUploadSessionsDoNotBlockTheUser(t *testing.T) {
	const slots = 8 // max_uncommitted_block_sessions_per_user of the test stack
	tenant := provisionIsolatedTenant(t, "release-block-session")
	c := tenant.client
	repoID := createTestLibrary(t, c, fmt.Sprintf("inttest-wbu-release-%d", time.Now().UnixNano()))
	content := []byte(fmt.Sprintf("released session %d", time.Now().UnixNano()))
	size := int64(len(content))
	commit := func(session, name string) *http.Response {
		return webCommit(t, c, repoID, map[string]interface{}{
			"session": session, "parent_dir": "/", "filename": name, "size": size, "blocks": blocksManifest([][]byte{content}),
		})
	}
	release := func(label string, client *testClient, repo, session string, want int) {
		t.Helper()
		if got := releaseBlockSession(t, client, repo, session); got != want {
			t.Fatalf("%s: status %d, want %d", label, got, want)
		}
	}
	refused := func(label string) {
		t.Helper()
		assertStatus(t, label, c.PostJSON(t, "/api/v2/repos/"+repoID+"/block-upload-session/",
			map[string]interface{}{"parent_dir": "/", "size": size}), http.StatusTooManyRequests)
	}

	var open []string
	for i := 0; i < slots; i++ {
		open = append(open, webCreateBlockSession(t, c, repoID, "/", size))
	}
	refused("one upload too many")
	assertStatus(t, "block before release", webUploadBlock(t, c, open[0], content), http.StatusCreated)

	release("another user", adminClient, repoID, open[0], http.StatusNotFound)
	release("another library", c, "00000000-0000-0000-0000-000000000001", open[0], http.StatusNotFound)
	release("unknown session", c, repoID, "unknown", http.StatusNotFound)
	release("no session", c, repoID, "", http.StatusBadRequest)
	refused("refused releases free nothing")

	release("release", c, repoID, open[0], http.StatusOK)
	// 409 and not 401: the web logs the user out on a 401.
	assertStatus(t, "block after release", webUploadBlock(t, c, open[0], content), http.StatusConflict)
	assertStatus(t, "check after release", webCheckBlocksResponse(t, c, open[0], []string{sha256hex(content)}), http.StatusConflict)
	assertStatus(t, "commit after release", commit(open[0], "released.txt"), http.StatusConflict)

	next := webCreateBlockSession(t, c, repoID, "/", size)
	release("second release", c, repoID, open[0], http.StatusOK)
	refused("a second release must not free the slot of a newer session")

	assertStatus(t, "block", webUploadBlock(t, c, next, content), http.StatusOK)
	assertStatus(t, "commit", commit(next, "kept.txt"), http.StatusOK)
	release("committed session", c, repoID, next, http.StatusConflict)
	assertStatus(t, "commit again", commit(next, "kept.txt"), http.StatusOK)
	assertStatus(t, "committed file", c.Get(t, "/api2/repos/"+repoID+"/file/detail/?p=/kept.txt"), http.StatusOK)
	assertStatus(t, "released file", c.Get(t, "/api2/repos/"+repoID+"/file/detail/?p=/released.txt"), http.StatusNotFound)

	for _, session := range open[1:] {
		release("release", c, repoID, session, http.StatusOK)
	}
	// A cancel can cross with the commit: either the file exists or the session is released.
	for i := 0; i < 10; i++ {
		name := fmt.Sprintf("race-%d.txt", i)
		session := webCreateBlockSession(t, c, repoID, "/", size)
		assertStatus(t, "block of "+name, webUploadBlock(t, c, session, content), http.StatusOK)
		var released int
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(i) * 5 * time.Millisecond)
			released = releaseBlockSession(t, c, repoID, session)
		}()
		resp := commit(session, name)
		body := responseBody(t, resp)
		wg.Wait()
		file := c.Get(t, "/api2/repos/"+repoID+"/file/detail/?p=/"+name)
		file.Body.Close()
		t.Logf("%s: commit %d, release %d, file %d", name, resp.StatusCode, released, file.StatusCode)
		committed := resp.StatusCode == http.StatusOK && released == http.StatusConflict && file.StatusCode == http.StatusOK
		cancelled := resp.StatusCode == http.StatusConflict && released == http.StatusOK && file.StatusCode == http.StatusNotFound
		if !committed && !cancelled {
			t.Errorf("%s: commit %d %s, release %d, file %d", name, resp.StatusCode, body, released, file.StatusCode)
		}
	}
	for i := 0; i < slots; i++ {
		webCreateBlockSession(t, c, repoID, "/", size)
	}
	refused("every slot was free, and no more than that")
}
