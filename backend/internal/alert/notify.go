package alert

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/db"
)

// NewIssue tells the issue's project that the issue was just opened.
//
// Like Regression and Occurrence, it returns at once: the alerts are sent
// in the background, and a failure is logged and never reaches the caller.
// An alert must not slow down or fail the processing of a report.
func (s *Service) NewIssue(ctx context.Context, issueID uuid.UUID) {
	s.notify(ctx, issueID, EventNewIssue)
}

// Regression tells the issue's project that the bug of this issue came
// back after it was closed. Nothing calls it yet: it is the entry point
// for regression detection (#85).
func (s *Service) Regression(ctx context.Context, issueID uuid.UUID) {
	s.notify(ctx, issueID, EventRegression)
}

// Occurrence is called when another report was added to an open issue. It
// sends a spike alert to each destination whose threshold the issue is now
// over, once per spike.
func (s *Service) Occurrence(ctx context.Context, issueID uuid.UUID) {
	s.notify(ctx, issueID, EventSpike)
}

// Wait returns when the alerts being sent are done, or when ctx ends.
func (s *Service) Wait(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		s.sending.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// notify sends the event's alerts in the background.
//
// Kept simple on purpose: one goroutine per event, bounded only by
// notifyTimeout and the report rate limits. Put a queue in front if a
// deployment ever sends enough alerts for that to matter.
func (s *Service) notify(ctx context.Context, issueID uuid.UUID, event Event) {
	// The caller's context ends with the report; the alert outlives it.
	ctx = context.WithoutCancel(ctx)
	s.sending.Go(func() {
		ctx, cancel := context.WithTimeout(ctx, notifyTimeout)
		defer cancel()
		s.deliver(ctx, issueID, event)
	})
}

func (s *Service) deliver(ctx context.Context, issueID uuid.UUID, event Event) {
	targets, err := s.q.ListAlertTargetsForIssue(ctx, db.ListAlertTargetsForIssueParams{IssueID: issueID, Event: string(event)})
	if err != nil {
		slog.WarnContext(ctx, "alerts not sent, could not list the destinations", "issue", issueID, "event", event, "err", err)
		return
	}
	for _, t := range targets {
		dest := t.AlertDestination
		a := Alert{
			Event:      event,
			ProjectID:  dest.ProjectID,
			Project:    t.ProjectName,
			App:        t.AppName,
			IssueID:    issueID,
			IssueTitle: t.IssueTitle,
			IssueURL:   t.IssueUrl,
			Repository: t.Repository,
			SentAt:     time.Now(),
		}
		if event == EventSpike {
			reports, due, err := s.spike(ctx, issueID, dest)
			if err != nil {
				slog.WarnContext(ctx, "spike alert not sent, could not count the reports", "issue", issueID, "destination", dest.ID, "err", err)
				continue
			}
			if !due {
				continue
			}
			a.Reports, a.Threshold, a.WindowMinutes = reports, int(dest.SpikeThreshold), int(dest.SpikeWindowMinutes)
		}
		// The address is a secret and is not logged; Send's errors leave it out.
		if err := s.send(ctx, dest, a); err != nil {
			slog.WarnContext(ctx, "alert not sent", "issue", issueID, "event", event, "destination", dest.ID, "kind", dest.Kind, "err", err)
			continue
		}
		slog.InfoContext(ctx, "alert sent", "issue", issueID, "event", event, "destination", dest.ID, "kind", dest.Kind)
	}
}

// spike tells whether the destination is due a spike alert for the issue:
// more reports than its threshold within its window, and no spike alert
// for this issue within that window yet. It returns the number of reports.
func (s *Service) spike(ctx context.Context, issueID uuid.UUID, dest db.AlertDestination) (int, bool, error) {
	n, err := s.q.CountIssueReportsSince(ctx, db.CountIssueReportsSinceParams{IssueID: issueID, Minutes: dest.SpikeWindowMinutes})
	if err != nil || n <= dest.SpikeThreshold {
		return int(n), false, err
	}
	claimed, err := s.q.ClaimSpikeAlert(ctx, db.ClaimSpikeAlertParams{
		AlertDestinationID: dest.ID,
		IssueID:            issueID,
		Minutes:            dest.SpikeWindowMinutes,
	})
	return int(n), claimed > 0, err
}
