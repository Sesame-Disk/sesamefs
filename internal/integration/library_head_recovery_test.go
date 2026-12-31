//go:build integration

package integration

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	v2pkg "github.com/Sesame-Disk/sesamefs/internal/api/v2"
	"github.com/Sesame-Disk/sesamefs/internal/traffic"
	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

// headErrorHook runs once, when the driver reports the first failed HEAD update
// and before the server reacts to it.
type headErrorHook struct {
	once sync.Once
	run  func()
}

func (o *headErrorHook) ObserveQuery(_ context.Context, q gocql.ObservedQuery) {
	if w2IsHeadCAS(q.Statement) && q.Err != nil {
		o.once.Do(o.run)
	}
}

// Every way of publishing a file loses the request or the response of its HEAD
// update on the wire. The caller must get the true answer, the change must be
// published exactly once, and no change of anyone else may be lost.
func TestLibraryHeadUpdateRecoversFromLostFrames(t *testing.T) {
	requireCassandra(t)
	for _, funnel := range w2ClosureFunnels {
		for _, leg := range []struct {
			name        string
			requestLost bool
			otherCommit bool // someone else publishes before the server checks
			cut         bool // the connection dies, which the driver reports as EOF
		}{
			{"request lost", true, false, false},
			{"response lost, HEAD moved on", false, true, false},
			{"request lost, HEAD moved on", true, true, false},
			{"connection cut before the request", true, false, true},
			{"connection cut before the response", false, false, true},
		} {
			t.Run(funnel+"/"+leg.name, func(t *testing.T) {
				fx, data := w2ClosureFixture(t, funnel)
				helper := v2pkg.NewFSHelper(fx.database)
				otherCommit := ""
				hook := &headErrorHook{run: func() {
					if !leg.otherCommit {
						return
					}
					snapshot, err := helper.GetLibraryHeadSnapshot(fx.repoID)
					if err != nil {
						t.Error(err)
						return
					}
					otherCommit, err = helper.CreateCommit(fx.repoID, fx.userID, snapshot.RootFSID, snapshot.HeadCommitID, "someone else")
					if err == nil {
						err = helper.UpdateLibraryHeadFromSnapshot(snapshot, fx.repoID, otherCommit, snapshot.HeadCommitID)
					}
					if err != nil {
						t.Error(err)
					}
				}}
				proxy := newW2WireProxy(t)
				proxy.single, proxy.cut = true, leg.cut
				writer := w2EvidenceSession(t, proxy.listener.Addr().String(), hook)
				var once sync.Once
				t.Cleanup(v2pkg.SetW2PublicationAfterAuthorityForTest(fx.repoID, func() {
					once.Do(func() { proxy.arm(leg.requestLost, false) })
				}))

				_, filesBefore := headRecoveryDerivedState(t, fx)
				rec := w2InvokeWriter(t, fx, data, writer)
				select {
				case <-proxy.reached:
				default:
					t.Fatal("no HEAD frame was lost")
				}
				if rec.Code < 200 || rec.Code >= 300 {
					t.Fatalf("status=%d body=%s, want success", rec.Code, rec.Body.String())
				}

				// One commit for this change, and the other one if there was one.
				history := map[string]bool{}
				head := borrowedFSReadHead(t, fx.database, fx.orgID, fx.repoID)
				for at := head; at != fx.headBefore; {
					var parent string
					if err := fx.database.Session().Query(`SELECT parent_id FROM commits WHERE library_id = ? AND commit_id = ?`, fx.repoID, at).Scan(&parent); err != nil {
						t.Fatalf("history from %s at %s: %v", head, at, err)
					}
					history[at] = true
					at = parent
				}
				want := 1
				if leg.otherCommit {
					want = 2
					if !history[otherCommit] {
						t.Errorf("the other commit %s is not in the history", otherCommit)
					}
				}
				if len(history) != want {
					t.Errorf("%d new commits, want %d", len(history), want)
				}
				for _, row := range w2Repairs(t, fx) {
					// A desktop commit that lost keeps its repair: another request may share it.
					if row.commitID != data.TargetCommit || history[data.TargetCommit] {
						t.Errorf("repair left: %+v", row)
					}
				}
				if !fx.hasOwnFSReferrer(t) {
					t.Error("the published file has no permanent block reference")
				}

				lookupHead, filesAfter := headRecoveryDerivedState(t, fx)
				if lookupHead != head {
					t.Errorf("libraries_by_id head=%s, want %s", lookupHead, head)
				}
				if filesAfter != filesBefore+1 {
					t.Errorf("administrator list file_count %d -> %d, want one more", filesBefore, filesAfter)
				}
				if !leg.requestLost || !leg.otherCommit {
					// Otherwise the update lost, and an ordinary retry published.
					headRecoveryAssertSerialReads(t, proxy)
				}
			})
		}
	}
}

func headRecoveryDerivedState(t *testing.T, fx *w2CreateFileFixture) (lookupHead string, files int64) {
	t.Helper()
	session := fx.database.Session()
	if err := session.Query(`SELECT head_commit_id FROM libraries_by_id WHERE library_id = ?`, fx.repoID).Scan(&lookupHead); err != nil {
		t.Fatal(err)
	}
	if err := session.Query(`SELECT file_count FROM libraries_by_org_updated WHERE org_id = ? AND library_id = ?`, fx.orgID, fx.repoID).Scan(&files); err != nil {
		t.Fatal(err)
	}
	return lookupHead, files
}

// Once HEAD was settled at SERIAL, this region may still hold an older row. The
// row copied to libraries_by_id and the administrator lists must not be that one.
func headRecoveryAssertSerialReads(t *testing.T, proxy *w2WireProxy) {
	t.Helper()
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	copied := false
	for _, read := range proxy.reads {
		stmt := strings.Join(strings.Fields(strings.ToLower(read.stmt)), " ")
		if strings.Contains(stmt, "storage_class, size_bytes, file_count") && strings.Contains(stmt, " from libraries where") {
			copied = copied || read.consistency == gocql.Serial
		}
	}
	if !copied {
		t.Error("the derived rows were not copied from a SERIAL read of the library")
	}
}

type headRecoveryUsage struct{ library, org, user traffic.StorageSnapshot }

func headRecoveryReadUsage(t *testing.T, fx *w2CreateFileFixture) (usage headRecoveryUsage) {
	t.Helper()
	for scope, into := range map[string]*traffic.StorageSnapshot{
		traffic.LibraryStorageScope(fx.orgID, fx.repoID): &usage.library,
		traffic.OrganizationStorageScope(fx.orgID):       &usage.org,
		traffic.UserStorageScope(fx.orgID, fx.userID):    &usage.user,
	} {
		err := fx.database.Session().Query(`
			SELECT bytes_used, file_count FROM storage_counters WHERE scope = ? AND shard = 0 AND day = ?
		`, scope, time.Unix(0, 0).UTC()).Scan(&into.BytesUsed, &into.FileCount)
		if err != nil && err != gocql.ErrNotFound {
			t.Fatal(err)
		}
	}
	return usage
}

// Two requests publish the same desktop commit and one of them loses its answer.
// Whichever won, the storage of the commit is counted once. It runs without GC,
// whose scanner would correct the totals behind the test.
func TestSyncHeadRecoveryCountsStorageOnce(t *testing.T) {
	if endpoint := os.Getenv("SESAMEFS_E19_ISOLATED_URL"); endpoint != "" && os.Getenv("SESAMEFS_HEAD_RECOVERY_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestSyncHeadRecoveryCountsStorageOnce$", "-test.v", "-test.timeout=5m")
		for _, item := range os.Environ() {
			if !strings.HasPrefix(item, "SESAMEFS_REQUIRE_") {
				cmd.Env = append(cmd.Env, item)
			}
		}
		cmd.Env = append(cmd.Env, "SESAMEFS_HEAD_RECOVERY_CHILD=1", "CASSANDRA_KEYSPACE=sesamefs_e19", "SESAMEFS_URL="+endpoint, "SESAMEFS_URL_2="+endpoint, "SESAMEFS_URL_3="+endpoint)
		output, err := cmd.CombinedOutput()
		t.Logf("isolated run:\n%s", output)
		if err != nil || !strings.Contains(string(output), "--- PASS: TestSyncHeadRecoveryCountsStorageOnce") {
			t.Fatalf("isolated run: %v", err)
		}
		return
	}
	requireCassandra(t)
	if err := e19CheckGCDisabled(superadminClient); err != nil {
		t.Skipf("needs a backend without GC: set SESAMEFS_E19_ISOLATED_URL (%v)", err)
	}
	for _, leg := range []struct {
		name        string
		requestLost bool // the other request wins; otherwise this one does
		otherCommit bool // HEAD moves on before the server checks
	}{
		{"the other request won", true, false},
		{"this request won, the other one repaired", false, false},
		{"the other request won, HEAD moved on", true, true},
	} {
		t.Run(leg.name, func(t *testing.T) {
			fx, data := w2ClosureFixture(t, "SyncDirect")
			helper := v2pkg.NewFSHelper(fx.database)
			hook := &headErrorHook{run: func() {
				if rec := w2InvokeWriter(t, fx, data, fx.database); rec.Code != http.StatusOK {
					t.Errorf("the other request: %d %s", rec.Code, rec.Body.String())
				}
				if !leg.otherCommit {
					return
				}
				snapshot, err := helper.GetLibraryHeadSnapshot(fx.repoID)
				if err != nil {
					t.Error(err)
					return
				}
				next, err := helper.CreateCommit(fx.repoID, fx.userID, snapshot.RootFSID, snapshot.HeadCommitID, "someone else")
				if err == nil {
					err = helper.UpdateLibraryHeadFromSnapshot(snapshot, fx.repoID, next, snapshot.HeadCommitID)
				}
				if err != nil {
					t.Error(err)
				}
			}}
			proxy := newW2WireProxy(t)
			proxy.single = true
			writer := w2EvidenceSession(t, proxy.listener.Addr().String(), hook)
			var once sync.Once
			t.Cleanup(v2pkg.SetW2PublicationAfterAuthorityForTest(fx.repoID, func() {
				once.Do(func() { proxy.arm(leg.requestLost, false) })
			}))

			before := headRecoveryReadUsage(t, fx)
			if rec := w2InvokeWriter(t, fx, data, writer); rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			select {
			case <-proxy.reached:
			default:
				t.Fatal("no HEAD frame was lost")
			}
			after := headRecoveryReadUsage(t, fx)
			size := int64(len(fx.content))
			for _, scope := range []struct {
				name          string
				before, after traffic.StorageSnapshot
			}{
				{"library", before.library, after.library},
				{"organization", before.org, after.org},
				{"user", before.user, after.user},
			} {
				bytes, files := scope.after.BytesUsed-scope.before.BytesUsed, scope.after.FileCount-scope.before.FileCount
				if bytes != size || files != 1 {
					t.Errorf("%s usage grew %d bytes and %d files, want %d and 1", scope.name, bytes, files, size)
				}
			}
		})
	}
}
