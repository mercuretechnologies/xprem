package blobsweep

import (
	"context"
	"time"
	"xprem/internal/jobs"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

const (
	sweepInterval = time.Hour
	// Also how long the unfinished job of a killed replica holds back the next.
	sweepTimeout = time.Hour
)

type sweepArgs struct{}

func (sweepArgs) Kind() string { return "blob-sweep" }

func (sweepArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       jobs.QueueBlobSweep,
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
	river.WorkerDefaults[sweepArgs]
	sweeper *Sweeper
}

func (w *worker) Timeout(*river.Job[sweepArgs]) time.Duration { return sweepTimeout }

func (w *worker) Work(ctx context.Context, _ *river.Job[sweepArgs]) error {
	return w.sweeper.Run(ctx)
}

func RegisterWorker(workers *river.Workers, sweeper *Sweeper) {
	river.AddWorker(workers, &worker{sweeper: sweeper})
}

func (s *Sweeper) PeriodicJob() *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(sweepInterval),
		func() (river.JobArgs, *river.InsertOpts) { return sweepArgs{}, nil },
		&river.PeriodicJobOpts{RunOnStart: true},
	)
}
