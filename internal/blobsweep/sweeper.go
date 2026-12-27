// Package blobsweep deletes the cas blobs no update references any more.
package blobsweep

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"
	"xprem/config"
	"xprem/internal/database"
	"xprem/internal/database/postgres/pgdb"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	backfillPageSize = 200
	sweepBatchSize   = 1000
	DeleteTimeout    = 2 * time.Minute
	SettleDelay      = time.Minute
)

type BlobDeleter interface {
	DeleteMany(ctx context.Context, appId string, hashes []string) (map[string]error, error)
}

type Sweeper struct {
	engine        *database.Engine
	blobs         BlobDeleter
	mode          string
	grace         time.Duration
	deleteTimeout time.Duration
	settle        time.Duration
}

func New(engine *database.Engine, blobs BlobDeleter, mode string, grace, deleteTimeout, settle time.Duration) *Sweeper {
	return &Sweeper{engine: engine, blobs: blobs, mode: mode, grace: grace, deleteTimeout: deleteTimeout, settle: settle}
}

func (s *Sweeper) Run(ctx context.Context) error {
	err := s.backfill(ctx)
	if s.mode == config.BlobCleanupOff {
		return err
	}
	apps, listErr := s.engine.Queries.ListAppsWithOrphanedBlobs(ctx)
	if listErr != nil {
		return errors.Join(err, listErr)
	}
	for _, appID := range apps {
		if sweepErr := s.sweepApp(ctx, appID); sweepErr != nil {
			err = errors.Join(err, fmt.Errorf("app %s: %w", appID, sweepErr))
		}
	}
	return err
}

func (s *Sweeper) backfill(ctx context.Context) error {
	apps, err := s.engine.Queries.ListAppsWithoutBlobBackfill(ctx)
	if err != nil {
		return err
	}
	var errs error
	for _, appID := range apps {
		if err := s.backfillApp(ctx, appID); err != nil {
			errs = errors.Join(errs, fmt.Errorf("backfill of app %s: %w", appID, err))
		}
	}
	return errs
}

func (s *Sweeper) backfillApp(ctx context.Context, appID pgtype.UUID) error {
	var last pgdb.BackfillUpdateBlobsRow
	for {
		next, err := s.engine.Queries.BackfillUpdateBlobs(ctx, pgdb.BackfillUpdateBlobsParams{
			AppID:         appID,
			AfterBranchID: last.BranchID,
			AfterUpdateID: last.ID,
			PageSize:      backfillPageSize,
		})
		if database.IsNoRows(err) {
			return s.engine.Queries.MarkBlobBackfillComplete(ctx, appID)
		}
		if err != nil {
			return err
		}
		last = next
	}
}

func (s *Sweeper) sweepApp(ctx context.Context, appID pgtype.UUID) error {
	grace := pgtype.Interval{Microseconds: s.grace.Microseconds(), Valid: true}
	if s.mode == config.BlobCleanupDryRun {
		count, err := s.engine.Queries.CountOrphanedBlobs(ctx, pgdb.CountOrphanedBlobsParams{AppID: appID, Grace: grace})
		if err == nil && count > 0 {
			log.Printf("[blob-sweep] dry run: %d blob(s) of app %s would be deleted", count, appID)
		}
		return err
	}
	deleted := 0
	for {
		count, more, err := s.sweepBatch(ctx, appID, grace)
		deleted += count
		if err != nil || !more {
			if deleted > 0 {
				log.Printf("[blob-sweep] deleted %d blob(s) of app %s", deleted, appID)
			}
			return err
		}
	}
}

// sweepBatch deletes the objects while their rows are locked: a publish naming
// one of them waits, then sees it gone.
func (s *Sweeper) sweepBatch(ctx context.Context, appID pgtype.UUID, grace pgtype.Interval) (deleted int, more bool, err error) {
	// Runs from before the claim, whose hold must outlast every delete sent.
	deleteCtx, cancel := context.WithTimeout(ctx, s.deleteTimeout)
	defer cancel()
	hold := pgtype.Interval{Microseconds: (s.deleteTimeout + s.settle).Microseconds(), Valid: true}
	due, err := s.engine.Queries.ClaimOrphanedBlobs(ctx, pgdb.ClaimOrphanedBlobsParams{AppID: appID, Grace: grace, BatchSize: sweepBatchSize, Hold: hold})
	if err != nil || len(due) == 0 {
		return 0, false, err
	}
	more = len(due) == sweepBatchSize
	// Once objects are deleted the rows must follow, even if the job is stopped.
	txCtx := context.WithoutCancel(ctx)
	err = s.engine.WithTx(txCtx, func(q *pgdb.Queries) error {
		if err := q.DisableIdleInTransactionTimeout(txCtx); err != nil {
			return err
		}
		hashes, err := q.LockClaimedBlobs(ctx, pgdb.LockClaimedBlobsParams{AppID: appID, Hashes: due, Grace: grace})
		if err != nil || len(hashes) == 0 {
			return err
		}
		failures, err := s.blobs.DeleteMany(deleteCtx, appID.String(), hashes)
		if err != nil {
			return err
		}
		if len(failures) > 0 {
			// The store may still run a delete it did not confirm: the rows stay
			// locked meanwhile, or a publish could reuse the blob just before it goes.
			time.Sleep(s.settle)
		}
		deleted, more = len(hashes)-len(failures), more && len(failures) == 0
		var gone, kept []string
		for _, hash := range hashes {
			if failure, notDeleted := failures[hash]; notDeleted {
				log.Printf("[blob-sweep] blob %s of app %s not deleted: %v", hash, appID, failure)
				kept = append(kept, hash)
			} else {
				gone = append(gone, hash)
			}
		}
		if err := q.DeleteTrackedBlobs(txCtx, pgdb.DeleteTrackedBlobsParams{AppID: appID, Hashes: gone}); err != nil {
			return err
		}
		return q.RequeueOrphanedBlobs(txCtx, pgdb.RequeueOrphanedBlobsParams{AppID: appID, Hashes: kept})
	})
	return deleted, more, err
}
