package service

import (
	"errors"
	"fmt"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

var errStatsCommitUnknown = errors.New("stats commit result is unknown; accounting is blocked")

// Guarded by statsMu. The original target and batch stay together while the
// outer accounting and reset entry points are fenced by statsCommitBarrier.
var uncertainStatsCommit *statsCommitBatch

type statsCommitBatch struct {
	db            *gorm.DB
	stats         []model.Stats
	usage         map[uint]*pendingUserDelta
	writeHistory  bool
	historyBucket int64
	err           error
}

func statsCommitBarrier() error {
	statsMu.Lock()
	defer statsMu.Unlock()
	if uncertainStatsCommit != nil {
		return uncertainStatsCommit.err
	}
	return nil
}

// Observe the actual transaction calls beneath statsCommit. An error returned
// by a caller after a successful Commit does not undo that commit.
type statsCommitReceipt struct {
	gorm.ConnPool
	gorm.TxCommitter
	committed  bool
	rolledBack bool
}

func (r *statsCommitReceipt) Commit() error {
	err := r.TxCommitter.Commit()
	r.committed = r.committed || err == nil
	return err
}

func (r *statsCommitReceipt) Rollback() error {
	err := r.TxCommitter.Rollback()
	r.rolledBack = r.rolledBack || err == nil
	return err
}

func finishStatsCommit(tx *gorm.DB, batch statsCommitBatch, online *onlines, restorePending func()) error {
	pool := tx.Statement.ConnPool
	committer, ok := pool.(gorm.TxCommitter)
	if !ok {
		// There is no commit method to invoke on this transaction.
		restorePending()
		return gorm.ErrInvalidTransaction
	}
	receipt := &statsCommitReceipt{ConnPool: pool, TxCommitter: committer}
	tx.Statement.ConnPool = receipt
	commitErr := statsCommit(tx)
	tx.Statement.ConnPool = pool
	if receipt.committed {
		publishOnlineResources(online)
		return commitErr
	}
	if commitErr == nil {
		commitErr = errors.New("stats commit returned without a transaction receipt")
	}
	if receipt.rolledBack {
		restorePending()
		return commitErr
	}
	rollbackErr := receipt.Rollback()
	if rollbackErr == nil {
		restorePending()
		return commitErr
	}

	// ErrTxDone and connection errors say nothing about whether the write
	// committed. Keep the exact batch out of the automatic retry queue.
	batch.err = fmt.Errorf("%w: %w; rollback: %w", errStatsCommitUnknown, commitErr, rollbackErr)
	statsMu.Lock()
	uncertainStatsCommit = &batch
	statsMu.Unlock()
	return batch.err
}
