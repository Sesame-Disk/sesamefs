//go:build integration

package integration

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	"github.com/google/uuid"

	"github.com/Sesame-Disk/sesamefs/internal/apikeys"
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

	orgUUID, userUUID := gocql.UUID(uuid.MustParse(tenant.orgID)), gocql.UUID(uuid.MustParse(tenant.userID))
	keys := apikeys.NewManager(shareProjectionDBForTest(t))
	t.Cleanup(keys.Stop)
	reader, _ := mintScopedKeyClient(t, keys, orgUUID, userUUID, "release-reader", apikeys.ScopeRead)
	if got := releaseBlockSession(t, reader, repoID, open[0]); got != http.StatusForbidden {
		t.Errorf("read-only key of the same user: status %d, want 403", got)
	}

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

// A cancel can arrive while the commit is running. If that commit then fails, nobody is
// left to release the session again, so it must not come back holding a slot.
func TestReleaseDuringACommitFreesTheSlot(t *testing.T) {
	const slots = 8
	c := provisionIsolatedTenant(t, "release-during-commit").client
	database := shareProjectionDBForTest(t)
	repoID := createTestLibrary(t, c, fmt.Sprintf("inttest-wbu-release-commit-%d", time.Now().UnixNano()))
	content := []byte(fmt.Sprintf("release during commit %d", time.Now().UnixNano()))
	size := int64(len(content))
	claimed := func() string {
		t.Helper()
		session := webCreateBlockSession(t, c, repoID, "/", size)
		if applied, err := database.ClaimBlockUploadSessionForCommit(session, "digest"); err != nil || !applied {
			t.Fatalf("claim: applied=%v err=%v", applied, err)
		}
		return session
	}
	fail := func(session string) {
		t.Helper()
		if err := database.ReleaseBlockUploadSessionCommit(session); err != nil {
			t.Fatal(err)
		}
	}
	committed := func(session string) bool {
		t.Helper()
		s, found, err := database.GetBlockUploadSession(session)
		if err != nil || !found {
			t.Fatalf("read session: found=%v err=%v", found, err)
		}
		return s.Committed
	}
	expectAllFree := func(t *testing.T, label string) {
		t.Helper()
		var opened []string
		for i := 0; i < slots; i++ {
			resp := c.PostJSON(t, "/api/v2/repos/"+repoID+"/block-upload-session/", map[string]interface{}{"parent_dir": "/", "size": size})
			if resp.StatusCode != http.StatusOK {
				t.Errorf("%s: only %d of %d slots are free", label, i, slots)
				resp.Body.Close()
				break
			}
			session, _ := getJSONMap(t, resp)["session_id"].(string)
			opened = append(opened, session)
		}
		for _, session := range opened {
			releaseBlockSession(t, c, repoID, session)
		}
	}

	t.Run("commit fails after the cancel", func(t *testing.T) {
		session := claimed()
		if got := releaseBlockSession(t, c, repoID, session); got != http.StatusConflict {
			t.Fatalf("release during a commit: status %d, want 409", got)
		}
		expectAllFree(t, "while the commit runs")
		fail(session)
		if !committed(session) {
			t.Error("the failed commit reopened a cancelled session")
		}
		assertStatus(t, "block after the failed commit", webUploadBlock(t, c, session, content), http.StatusConflict)
		releaseBlockSession(t, c, repoID, session)
	})
	t.Run("commit fails without a cancel", func(t *testing.T) {
		session := claimed()
		fail(session)
		if committed(session) {
			t.Error("the client cannot retry a failed commit")
		}
		if got := releaseBlockSession(t, c, repoID, session); got != http.StatusOK {
			t.Errorf("release: status %d, want 200", got)
		}
		expectAllFree(t, "after the release")
	})
	t.Run("failing commits race with cancels", func(t *testing.T) {
		for i := 0; i < 8; i++ {
			session := webCreateBlockSession(t, c, repoID, "/missing", size)
			webUploadBlock(t, c, session, content).Body.Close()
			var released int
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				time.Sleep(time.Duration(i) * 5 * time.Millisecond)
				released = releaseBlockSession(t, c, repoID, session)
			}()
			resp := webCommit(t, c, repoID, map[string]interface{}{
				"session": session, "parent_dir": "/missing", "filename": "file.txt", "size": size, "blocks": blocksManifest([][]byte{content}),
			})
			resp.Body.Close()
			wg.Wait()
			t.Logf("commit %d, release %d", resp.StatusCode, released)
			if resp.StatusCode == http.StatusOK {
				t.Error("committed into a missing folder")
			}
		}
		expectAllFree(t, "after every race")
	})
}
