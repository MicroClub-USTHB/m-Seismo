package worker

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/fx"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/alert"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/attachment"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/config"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/coordinator"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/crashprovider"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/db"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/issue"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/observability"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/queue"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/release"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/routing"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/symbols"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/triage"
)

// Module runs the worker in this process, unless worker.enabled is false.
var Module = fx.Module("worker",
	fx.Provide(
		func(q db.Querier) Queries { return q },
		func(q db.Querier) FailureRecorder { return q },
		func(s *issue.Service) Issues { return s },
		func(pool *pgxpool.Pool) Locks { return pgLocks{pool: pool} },
		func(s *crashprovider.Service) CrashResolver { return s },
		func(s *attachment.Service) AttachmentLinker { return s },
		func(c *coordinator.Client) ServiceHealth { return c },
		func() *triage.Service {
			return triage.NewService(nil, nil)
		},
		func(s *triage.Service) Triager {
			return s
		},
		func(q db.Querier) TrackerLookup { return q },
		func(s *observability.Service) ObservabilityConfig { return s },
		func(c *release.Correlator) ReleaseCorrelator { return c },
		func(s *symbols.Service) Symbolicator { return s },
		func(s *alert.Service) Alerter { return s },
		func(q Queries, is Issues, r *routing.Router, l Locks, c *coordinator.Client, cr CrashResolver, cfg *config.Config, links AttachmentLinker, health ServiceHealth, js jetstream.JetStream, triager Triager, trackers TrackerLookup, obs ObservabilityConfig, rel ReleaseCorrelator, sym Symbolicator, alerts Alerter) (*Processor, error) {
			p := NewProcessor(q, is, r, l, c, cfg.Coordinator.Window, cr, links, health,
				WithTriager(triager),
				WithTrackerLookup(trackers),
				WithObservability(obs),
				WithReleaseCorrelator(rel),
				WithSymbolicator(sym),
				WithAlerts(alerts),
			)
			if !cfg.Worker.Enabled {
				return p, nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			lookups, err := queue.NewJetStream(ctx, js)
			if err != nil {
				return nil, err
			}
			return p.WithCrashLookups(lookups), nil
		},
	),
	fx.Invoke(register),
)

func register(lc fx.Lifecycle, cfg *config.Config, js jetstream.JetStream, p *Processor, f FailureRecorder) {
	if !cfg.Worker.Enabled {
		return
	}
	w := New(js, p, f, cfg.Worker.Concurrency, cfg.Worker.MaxAttempts)
	lc.Append(fx.Hook{OnStart: w.Start, OnStop: w.Stop})
	lookups := NewCrashLookupWorker(js, p, cfg.Worker.Concurrency)
	lc.Append(fx.Hook{OnStart: lookups.Start, OnStop: lookups.Stop})
}
