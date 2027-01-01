package v2

import (
	"context"
	"errors"
	"testing"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

// headRecoveryRow is a library row and its commits. late, when set, is an update
// Cassandra still holds: it applies just before the next conditional update.
type headRecoveryRow struct {
	head    string
	parents map[string]string
	late    string
	readErr []error
	casErr  []error
	applies bool // a failing conditional update applies all the same
	updates int
}

func (r *headRecoveryRow) publish(commit, expected string) func() (bool, string, error) {
	return func() (bool, string, error) {
		r.updates++
		if r.late != "" && r.head == expected {
			r.head, r.late = r.late, ""
		}
		var err error
		if len(r.casErr) > 0 {
			err, r.casErr = r.casErr[0], r.casErr[1:]
		}
		if r.head != expected {
			if err != nil {
				return false, "", err
			}
			return false, r.head, nil
		}
		if err == nil || r.applies {
			r.head = commit
		}
		return err == nil, "", err
	}
}

func (r *headRecoveryRow) settle(wait func(int) bool) (LibraryHeadSettlement, string, error) {
	update := LibraryHeadUpdate{RepoID: "repo", CommitID: "mine", ExpectedHead: "base", Publish: r.publish("mine", "base")}
	return settleLibraryHeadUpdate(update,
		func() (string, error) {
			if len(r.readErr) > 0 {
				err := r.readErr[0]
				r.readErr = r.readErr[1:]
				return "", err
			}
			return r.head, nil
		},
		func(_ context.Context, commit string) (string, error) {
			parent, ok := r.parents[commit]
			if !ok {
				return "", gocql.ErrNotFound
			}
			return parent, nil
		},
		wait)
}

func TestSettleLibraryHeadUpdate(t *testing.T) {
	timeout := error(&gocql.RequestErrWriteTimeout{WriteType: "CAS"})
	parents := map[string]string{
		"base": "", "mine": "base", "after-mine": "mine", "later": "after-mine", "other": "base", "after-other": "other",
	}
	repeat := func(err error) []error { return []error{err, err, err, err, err, err} }
	for _, tt := range []struct {
		name    string
		row     headRecoveryRow
		want    LibraryHeadSettlement
		head    string
		updates int
	}{
		{"published", headRecoveryRow{head: "mine"}, LibraryHeadPublished, "mine", 0},
		{"published and superseded", headRecoveryRow{head: "later"}, LibraryHeadPublished, "later", 0},
		{"never published, HEAD unchanged", headRecoveryRow{head: "base"}, LibraryHeadPublished, "mine", 1},
		{"applies after the read", headRecoveryRow{head: "base", late: "mine"}, LibraryHeadPublished, "mine", 1},
		{"another commit wins after the read", headRecoveryRow{head: "base", late: "other"}, LibraryHeadLost, "other", 1},
		{"lost to another commit", headRecoveryRow{head: "after-other"}, LibraryHeadLost, "after-other", 0},
		{"repeated update times out but applies", headRecoveryRow{head: "base", casErr: []error{timeout}, applies: true}, LibraryHeadPublished, "mine", 1},
		{"repeated update times out once", headRecoveryRow{head: "base", casErr: []error{timeout}}, LibraryHeadPublished, "mine", 2},
		{"reads fail for a while", headRecoveryRow{head: "after-other", readErr: []error{timeout, timeout}}, LibraryHeadLost, "after-other", 0},
		{"reads never work", headRecoveryRow{head: "mine", readErr: repeat(timeout)}, LibraryHeadUnsettled, "", 0},
		{"updates never work", headRecoveryRow{head: "base", casErr: repeat(timeout)}, LibraryHeadUnsettled, "base", 5},
		{"HEAD commit not replicated here", headRecoveryRow{head: "remote"}, LibraryHeadUnsettled, "remote", 0},
		{"row without HEAD", headRecoveryRow{}, LibraryHeadUnsettled, "", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			row := tt.row
			row.parents = parents
			got, head, err := row.settle(func(int) bool { return true })
			if got != tt.want || head != tt.head || row.updates != tt.updates {
				t.Fatalf("settlement=%v head=%q updates=%d err=%v, want %v %q %d", got, head, row.updates, err, tt.want, tt.head, tt.updates)
			}
			if (err != nil) != (tt.want == LibraryHeadUnsettled) {
				t.Fatalf("err=%v for settlement %v", err, got)
			}
		})
	}
}

// A repeated update that ends in an error may have published the commit. When no
// attempt is left, HEAD is read once more, and nothing is sent again.
func TestSettleLibraryHeadUpdateReadsHeadAfterItsLastUpdate(t *testing.T) {
	timeout := error(&gocql.RequestErrWriteTimeout{WriteType: "CAS"})
	for _, tt := range []struct {
		name string
		row  headRecoveryRow
		want LibraryHeadSettlement
		head string
	}{
		{"it was published", headRecoveryRow{head: "base", applies: true}, LibraryHeadPublished, "mine"},
		{"another commit won", headRecoveryRow{head: "base", late: "other"}, LibraryHeadLost, "other"},
		{"HEAD has not moved", headRecoveryRow{head: "base"}, LibraryHeadUnsettled, "base"},
		{"HEAD commit not replicated here", headRecoveryRow{head: "base", late: "remote"}, LibraryHeadUnsettled, "remote"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			row := tt.row
			row.parents = map[string]string{"base": "", "mine": "base", "other": "base"}
			row.casErr = []error{timeout}
			got, head, err := row.settle(func(int) bool { return false })
			if got != tt.want || head != tt.head || row.updates != 1 {
				t.Fatalf("settlement=%v head=%q updates=%d err=%v, want %v %q 1", got, head, row.updates, err, tt.want, tt.head)
			}
			if (err != nil) != (tt.want == LibraryHeadUnsettled) {
				t.Fatalf("err=%v for settlement %v", err, got)
			}
		})
	}
}

func TestSettleLibraryHeadUpdateStopsWithItsBudget(t *testing.T) {
	reads := 0
	got, _, err := settleLibraryHeadUpdate(LibraryHeadUpdate{CommitID: "mine", ExpectedHead: "base"},
		func() (string, error) { reads++; return "", errors.New("down") }, nil, func(int) bool { return false })
	if got != LibraryHeadUnsettled || err == nil || reads != 1 {
		t.Fatalf("settlement=%v reads=%d err=%v, want one read and an unsettled outcome", got, reads, err)
	}
}
