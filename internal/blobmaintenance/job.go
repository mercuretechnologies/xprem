package blobmaintenance

import (
	"context"
	"time"
	"xprem/internal/jobs"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

const (
	maintenanceInterval = time.Hour
	// Also how long the unfinished job of a killed replica holds back the next.
	maintenanceTimeout = time.Hour
)

type maintenanceArgs struct{}

func (maintenanceArgs) Kind() string { return "blob-maintenance" }

func (maintenanceArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       jobs.QueueBlobMaintenance,
		MaxAttempts: 1,
		UniqueOpts: river.UniqueOpts{
			ByState: []rivertype.JobState{
				rivertype.JobStateAvailable,
				rivertype.JobStatePending,
				rivertype.JobStateScheduled,
				rivertype.JobStateRunning,
			},
		},
	}
}

type worker struct {
	river.WorkerDefaults[maintenanceArgs]
	maintainer *Maintainer
}

func (w *worker) Timeout(*river.Job[maintenanceArgs]) time.Duration { return maintenanceTimeout }

func (w *worker) Work(ctx context.Context, _ *river.Job[maintenanceArgs]) error {
	return w.maintainer.Run(ctx)
}

func RegisterWorker(workers *river.Workers, maintainer *Maintainer) {
	river.AddWorker(workers, &worker{maintainer: maintainer})
}

func (m *Maintainer) PeriodicJob() *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(maintenanceInterval),
		func() (river.JobArgs, *river.InsertOpts) { return maintenanceArgs{}, nil },
		&river.PeriodicJobOpts{RunOnStart: true},
	)
}
