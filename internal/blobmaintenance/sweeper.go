package blobmaintenance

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
	sweepBatchSize = 1000
	DeleteTimeout  = 2 * time.Minute
	SettleDelay    = time.Minute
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
	settleDelay   time.Duration
}

func NewSweeper(engine *database.Engine, blobs BlobDeleter, mode string, grace, deleteTimeout, settleDelay time.Duration) *Sweeper {
	return &Sweeper{engine: engine, blobs: blobs, mode: mode, grace: grace, deleteTimeout: deleteTimeout, settleDelay: settleDelay}
}

func (s *Sweeper) Sweep(ctx context.Context) error {
	if s.mode == config.BlobCleanupOff {
		return nil
	}
	apps, err := s.engine.Queries.ListAppsWithOrphanedBlobs(ctx)
	if err != nil {
		return err
	}
	var errs error
	for _, appID := range apps {
		if err := s.sweepApp(ctx, appID); err != nil {
			errs = errors.Join(errs, fmt.Errorf("blob sweep of app %s: %w", appID, err))
		}
	}
	return errs
}

func (s *Sweeper) sweepApp(ctx context.Context, appID pgtype.UUID) error {
	grace := postgresInterval(s.grace)
	if s.mode == config.BlobCleanupDryRun {
		deletable, err := s.engine.Queries.CountOrphanedBlobs(ctx, pgdb.CountOrphanedBlobsParams{AppID: appID, Grace: grace})
		if err == nil && deletable > 0 {
			log.Printf("[blob-sweep] dry run: %d blob(s) of app %s would be deleted", deletable, appID)
		}
		return err
	}
	deletedInApp := 0
	for {
		deletedInBatch, mayHaveMore, err := s.sweepBatch(ctx, appID, grace)
		deletedInApp += deletedInBatch
		if err != nil || !mayHaveMore {
			if deletedInApp > 0 {
				log.Printf("[blob-sweep] deleted %d blob(s) of app %s", deletedInApp, appID)
			}
			return err
		}
	}
}

// sweepBatch deletes the objects while their rows are locked: a publish naming
// one of them waits until no delete can reach it any more.
func (s *Sweeper) sweepBatch(ctx context.Context, appID pgtype.UUID, grace pgtype.Interval) (deletedCount int, mayHaveMore bool, err error) {
	// Runs from before the claim, whose hold must outlast every delete sent.
	deleteCtx, cancel := context.WithTimeout(ctx, s.deleteTimeout)
	defer cancel()
	claimedHashes, err := s.engine.Queries.ClaimOrphanedBlobs(ctx, pgdb.ClaimOrphanedBlobsParams{
		AppID:     appID,
		Grace:     grace,
		BatchSize: sweepBatchSize,
		Hold:      postgresInterval(s.deleteTimeout + s.settleDelay),
	})
	if err != nil || len(claimedHashes) == 0 {
		return 0, false, err
	}
	mayHaveMore = len(claimedHashes) == sweepBatchSize
	// Once objects are deleted the rows must follow, even if the job is stopped.
	txCtx := context.WithoutCancel(ctx)
	err = s.engine.WithTx(txCtx, func(q *pgdb.Queries) error {
		if err := q.DisableIdleInTransactionTimeout(txCtx); err != nil {
			return err
		}
		lockedHashes, err := q.LockClaimedBlobs(ctx, pgdb.LockClaimedBlobsParams{AppID: appID, Hashes: claimedHashes, Grace: grace})
		if err != nil || len(lockedHashes) == 0 {
			return err
		}
		failures, err := s.blobs.DeleteMany(deleteCtx, appID.String(), lockedHashes)
		if err != nil {
			return err
		}
		if len(failures) > 0 {
			mayHaveMore = false
			// The store may still run a delete it did not confirm: the rows stay
			// locked meanwhile, or a publish could reuse the blob just before it goes.
			time.Sleep(s.settleDelay)
		}
		var deletedHashes, unconfirmedHashes []string
		for _, hash := range lockedHashes {
			if failure, unconfirmed := failures[hash]; unconfirmed {
				log.Printf("[blob-sweep] blob %s of app %s not deleted: %v", hash, appID, failure)
				unconfirmedHashes = append(unconfirmedHashes, hash)
			} else {
				deletedHashes = append(deletedHashes, hash)
			}
		}
		deletedCount = len(deletedHashes)
		if err := q.DeleteTrackedBlobs(txCtx, pgdb.DeleteTrackedBlobsParams{AppID: appID, Hashes: deletedHashes}); err != nil {
			return err
		}
		return q.RequeueOrphanedBlobs(txCtx, pgdb.RequeueOrphanedBlobsParams{AppID: appID, Hashes: unconfirmedHashes})
	})
	return deletedCount, mayHaveMore, err
}

func postgresInterval(duration time.Duration) pgtype.Interval {
	return pgtype.Interval{Microseconds: duration.Microseconds(), Valid: true}
}
