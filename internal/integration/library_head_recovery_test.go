//go:build integration

package integration

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	v2pkg "github.com/Sesame-Disk/sesamefs/internal/api/v2"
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

// Four v2 ways of publishing a file lose the request or the response of their
// HEAD update on the wire. The caller must get the true answer, the change must
// be published exactly once, and no change of anyone else may be lost. SeafHTTP
// publishes through the same UpdateLibraryHead, but its handlers are not run here.
func TestLibraryHeadUpdateRecoversFromLostFrames(t *testing.T) {
	requireCassandra(t)
	for _, funnel := range w2ClosureFunnels {
		if strings.HasPrefix(funnel, "Sync") {
			continue // Sync answers an unknown outcome with 503
		}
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
					t.Errorf("repair left: %+v", row)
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

// Production waits longer for Cassandra (25 s) than the recovery budget (15 s), so
// one repeated update without an answer uses the budget up. The first request is
// lost and the repeated one applies, but its response is lost: the change is
// published, and the caller must be told so.
func TestLibraryHeadUpdateReadsOnceMoreWhenTheRepeatUsesUpTheBudget(t *testing.T) {
	requireCassandra(t)
	fx, data := w2ClosureFixture(t, "UploadFile")
	proxy := newW2WireProxy(t)
	proxy.single = true
	hook := &headErrorHook{run: func() { proxy.arm(false, false) }}
	writer := w2EvidenceSessionWithTimeout(t, proxy.listener.Addr().String(), hook, 16*time.Second)
	var once sync.Once
	t.Cleanup(v2pkg.SetW2PublicationAfterAuthorityForTest(fx.repoID, func() {
		once.Do(func() { proxy.arm(true, false) })
	}))

	rec := w2InvokeWriter(t, fx, data, writer)
	proxy.mu.Lock()
	dropped := proxy.dropped
	proxy.mu.Unlock()
	if dropped != 2 {
		t.Fatalf("%d HEAD frames lost, want the first request and the second response", dropped)
	}
	head := borrowedFSReadHead(t, fx.database, fx.orgID, fx.repoID)
	var parent string
	if err := fx.database.Session().Query(`SELECT parent_id FROM commits WHERE library_id = ? AND commit_id = ?`, fx.repoID, head).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	if parent != fx.headBefore {
		t.Fatalf("HEAD %s has parent %s, want exactly one new commit after %s", head, parent, fx.headBefore)
	}
	if rec.Code < 200 || rec.Code >= 300 {
		t.Fatalf("status=%d body=%s for a published change, want success", rec.Code, rec.Body.String())
	}
	if !fx.hasOwnFSReferrer(t) {
		t.Error("the published file has no permanent block reference")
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
