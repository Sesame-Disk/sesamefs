package v2

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"
)

const (
	libraryHeadRecoveryAttempts = 5
	// No new attempt starts after this. An attempt already running can add the
	// time of its own queries, and a last read of HEAD can follow it. The
	// Cassandra timeout may be longer than this, as it is in config.prod.yaml.
	libraryHeadRecoveryBudget      = 15 * time.Second
	libraryHeadRecoveryWalkTimeout = 10 * time.Second
)

// LibraryHeadSettlement is what became of a HEAD update that ended in an error.
type LibraryHeadSettlement int

const (
	// LibraryHeadUnsettled: the commit may be published, now or later. It never
	// authorizes cleanup.
	LibraryHeadUnsettled LibraryHeadSettlement = iota
	// LibraryHeadPublished: the commit is HEAD, or HEAD descends from it.
	LibraryHeadPublished
	// LibraryHeadLost: HEAD moved from the expected commit without this one, so
	// its update can no longer apply. It is an ordinary conflict.
	LibraryHeadLost
)

// LibraryHeadUpdate identifies one conditional HEAD update. Publish must be the
// update that failed, with the same commit and the same expected HEAD.
type LibraryHeadUpdate struct {
	OrgID        string
	RepoID       string
	CommitID     string
	ExpectedHead string
	Publish      func() (applied bool, currentHead string, err error)
}

// SettleLibraryHeadUpdate finds out what became of a HEAD update that ended in
// an error. It returns the HEAD it observed, and an error only when the outcome
// stays unsettled. Callers bring every error here, not a list of ambiguous ones:
// a dropped connection arrives as a bare io.EOF, and Cassandra answers
// Unavailable when it could not commit a proposal that it had accepted.
func (h *FSHelper) SettleLibraryHeadUpdate(update LibraryHeadUpdate, cause error) (LibraryHeadSettlement, string, error) {
	started := time.Now()
	settlement, currentHead, err := settleLibraryHeadUpdate(update,
		func() (string, error) {
			head, _, err := h.confirmLibraryHeadCommitVisible(update.OrgID, update.RepoID, update.CommitID)
			return head, err
		},
		func(ctx context.Context, commitID string) (string, error) {
			var parentID string
			err := h.db.Session().Query(`
				SELECT parent_id FROM commits WHERE library_id = ? AND commit_id = ?
			`, update.RepoID, commitID).WithContext(ctx).Scan(&parentID)
			return parentID, err
		},
		func(attempt int) bool {
			if time.Since(started) >= libraryHeadRecoveryBudget {
				return false
			}
			time.Sleep(RetryBackoff(attempt))
			return true
		},
	)
	result := "published"
	switch settlement {
	case LibraryHeadLost:
		result = "lost"
	case LibraryHeadUnsettled:
		result = "unsettled"
	}
	log.Printf("[SettleLibraryHeadUpdate] library=%s commit=%s expected=%s head=%s result=%s cause=%v err=%v",
		update.RepoID, update.CommitID, update.ExpectedHead, currentHead, result, cause, err)
	return settlement, currentHead, err
}

// settleLibraryHeadUpdate reads HEAD at SERIAL. While it is still the expected
// commit, the failed update may yet apply, so nothing proves that it did not:
// the same update is sent again, which is idempotent. Once HEAD has moved, that
// update cannot apply any more and the parents of HEAD decide. An update sent
// here that ends in an error is always followed by a read of HEAD, even when no
// attempt is left: it may have published the commit.
func settleLibraryHeadUpdate(
	update LibraryHeadUpdate,
	readHead func() (string, error),
	parentLookup func(context.Context, string) (string, error),
	wait func(attempt int) bool,
) (LibraryHeadSettlement, string, error) {
	var currentHead string
	var lastErr error
	settleMovedHead := func(head string) (LibraryHeadSettlement, error) {
		if head == update.CommitID {
			return LibraryHeadPublished, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), libraryHeadRecoveryWalkTimeout)
		defer cancel()
		walk, err := walkPublishedCommitReachabilityWitnessed(ctx, update.CommitID, head, nil,
			publishedCommitSupersededWitness{TargetParentCommitID: update.ExpectedHead, AnchorHeadCommitID: head},
			publishedCommitReachabilityMaxNodes, parentLookup)
		switch walk.Outcome {
		case publishedBlockReferenceRepairCommitReachable:
			return LibraryHeadPublished, nil
		case publishedBlockReferenceRepairCommitSuperseded:
			return LibraryHeadLost, nil
		}
		// A commit row can reach this region after HEAD does.
		if err == nil {
			err = errors.New("neither the commit nor its parent is an ancestor of HEAD")
		}
		return LibraryHeadUnsettled, err
	}

	repeatUnanswered := false
	for attempt := 1; attempt <= libraryHeadRecoveryAttempts; attempt++ {
		if attempt > 1 && !wait(attempt-1) {
			break
		}
		repeatUnanswered = false
		head, err := readHead()
		if err != nil {
			lastErr = fmt.Errorf("confirmation read failed: %w", err)
			continue
		}
		if head == update.ExpectedHead && head != update.CommitID {
			applied, observed, err := update.Publish()
			if err != nil {
				repeatUnanswered = true
				currentHead = head
				lastErr = fmt.Errorf("repeated conditional update failed: %w", err)
				continue
			}
			if applied {
				return LibraryHeadPublished, update.CommitID, nil
			}
			head = observed
		}
		currentHead = head
		if head == "" || (head == update.ExpectedHead && head != update.CommitID) {
			lastErr = fmt.Errorf("no usable HEAD observed (%q)", head)
			continue
		}
		settlement, err := settleMovedHead(head)
		if settlement != LibraryHeadUnsettled {
			return settlement, head, nil
		}
		lastErr = err
	}

	if repeatUnanswered {
		head, err := readHead()
		if err != nil {
			return LibraryHeadUnsettled, currentHead, errors.Join(lastErr, fmt.Errorf("last confirmation read failed: %w", err))
		}
		if head != "" && head != update.ExpectedHead {
			settlement, err := settleMovedHead(head)
			if settlement != LibraryHeadUnsettled {
				return settlement, head, nil
			}
			return LibraryHeadUnsettled, head, errors.Join(lastErr, err)
		}
	}
	return LibraryHeadUnsettled, currentHead, lastErr
}
