package blobmaintenance

import (
	"context"
	"errors"
	"fmt"
	"xprem/internal/database"
	"xprem/internal/database/postgres/pgdb"

	"github.com/jackc/pgx/v5/pgtype"
)

const backfillPageSize = 200

type Maintainer struct {
	engine *database.Engine
}

func NewMaintainer(engine *database.Engine) *Maintainer {
	return &Maintainer{engine: engine}
}

func (m *Maintainer) Run(ctx context.Context) error {
	return m.recordOlderUpdates(ctx)
}

func (m *Maintainer) recordOlderUpdates(ctx context.Context) error {
	apps, err := m.engine.Queries.ListAppsWithoutBlobBackfill(ctx)
	if err != nil {
		return err
	}
	var errs error
	for _, appID := range apps {
		if err := m.recordOlderUpdatesOfApp(ctx, appID); err != nil {
			errs = errors.Join(errs, fmt.Errorf("blob backfill of app %s: %w", appID, err))
		}
	}
	return errs
}

func (m *Maintainer) recordOlderUpdatesOfApp(ctx context.Context, appID pgtype.UUID) error {
	var lastRecorded pgdb.BackfillUpdateBlobsRow
	for {
		lastOfPage, err := m.engine.Queries.BackfillUpdateBlobs(ctx, pgdb.BackfillUpdateBlobsParams{
			AppID:         appID,
			AfterBranchID: lastRecorded.BranchID,
			AfterUpdateID: lastRecorded.ID,
			PageSize:      backfillPageSize,
		})
		if database.IsNoRows(err) {
			return m.engine.Queries.MarkBlobBackfillComplete(ctx, appID)
		}
		if err != nil {
			return err
		}
		lastRecorded = lastOfPage
	}
}
