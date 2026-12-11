package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/coordinator"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/crashprovider"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/db"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/dedup"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/ingest"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/issue"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/observability"
	seismov1 "github.com/MicroClub-USTHB/m-Seismo/backend/internal/pb/seismo/v1"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/queue"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/release"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/routing"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/triage"
)

// Issues opens issues in project repositories. Implemented by
// issue.Service.
type Issues interface {
	OpenInRepository(ctx context.Context, appID, projectRepositoryID uuid.UUID, d issue.Draft) (issue.Result, error)
	CommentOn(ctx context.Context, appID uuid.UUID, iss db.Issue, body string) (bool, error)
}

// Queries is the part of db.Querier the processor uses.
type Queries interface {
	GetReport(ctx context.Context, id uuid.UUID) (db.Report, error)
	ListReportAttachments(ctx context.Context, reportID uuid.UUID) ([]db.ListReportAttachmentsRow, error)
	ListReportDeliveryProjects(ctx context.Context, reportID uuid.UUID) ([]uuid.UUID, error)
	CreateReportDelivery(ctx context.Context, arg db.CreateReportDeliveryParams) error
	MarkReportProcessed(ctx context.Context, id uuid.UUID) error
	GetOpenIssueByFingerprint(ctx context.Context, arg db.GetOpenIssueByFingerprintParams) (db.Issue, error)
	GetIssueOccurrences(ctx context.Context, arg db.GetIssueOccurrencesParams) (db.GetIssueOccurrencesRow, error)
	ListReportIssues(ctx context.Context, reportID uuid.UUID) ([]db.Issue, error)
}

// CrashLookups schedules another look for a report's Crashlytics crash.
// Implemented by *queue.JetStream.
type CrashLookups interface {
	CrashLookup(ctx context.Context, msg queue.CrashLookup) error
}

// Triager produces suggestions for a report targeting a repository.
// Implemented by *triage.Service.
type Triager interface {
	TriageReport(ctx context.Context, r *ingest.Report, repository string) triage.Suggestion
}

// Router picks where a report's issues go. Implemented by
// *routing.Router.
type Router interface {
	Routes(ctx context.Context, f routing.Facts) ([]routing.Route, error)
}

// ServerLogs asks an app's log coordinator for server logs. Implemented by
// *coordinator.Client.
type ServerLogs interface {
	QueryLogs(ctx context.Context, appID uuid.UUID, from, to time.Time) (*seismov1.AggregateResult, error)
}

// ServiceHealth asks an app's log coordinator for a snapshot of its
// services' health (error rate, restarts, configured CPU and memory,
// deployed version), for the "Service health" table. Implemented by
// *coordinator.Client.
type ServiceHealth interface {
	QueryMetrics(ctx context.Context, appID uuid.UUID, from, to time.Time) (*seismov1.AggregateMetrics, error)
	QueryStatus(ctx context.Context, appID uuid.UUID) (*seismov1.AggregateStatus, error)
}

// permanentError marks a failure that trying again won't fix.
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

func permanent(err error) error { return &permanentError{err: err} }

// CrashResolver resolves a persisted report within its app's configured project.
type CrashResolver interface {
	ForReport(context.Context, uuid.UUID, *ingest.Report) (*crashprovider.Event, error)
}

// AttachmentLinker builds the private, expiring link an issue uses to show
// an attachment (FR-48). Implemented by *attachment.Service.
type AttachmentLinker interface {
	SignedURL(id uuid.UUID) string
}

// ObservabilityConfig resolves an app's configured observability platforms.
// Implemented by *observability.Service.
type ObservabilityConfig interface {
	GetConfigForApp(ctx context.Context, appID uuid.UUID) (observability.Config, error)
}

// ReleaseCorrelator correlates a release with its repository tracker links.
// Implemented by *release.Correlator.
type ReleaseCorrelator interface {
	Correlate(ctx context.Context, req release.CorrelateRequest) (*release.CorrelatedRelease, error)
}

// TrackerLookup resolves the tracker type of a project repository linked to an app.
// Implemented by db.Querier.
type TrackerLookup interface {
	GetIssueTarget(ctx context.Context, arg db.GetIssueTargetParams) (db.GetIssueTargetRow, error)
}

// Symbolicator makes the crash trace of a report readable when the app has
// a debug file for the report's build. Implemented by *symbols.Service.
type Symbolicator interface {
	Symbolicate(ctx context.Context, appID uuid.UUID, r *ingest.Report) bool
}

// Alerter tells a project's alert destinations (Slack, Teams, a web
// address) about its issues. Both calls return at once and never fail.
// Implemented by *alert.Service.
type Alerter interface {
	NewIssue(ctx context.Context, issueID uuid.UUID)
	Occurrence(ctx context.Context, issueID uuid.UUID)
}

// ProcessorOption configures optional processor dependencies.
type ProcessorOption func(*Processor)

// WithSymbolicator configures the translation of crash traces.
func WithSymbolicator(s Symbolicator) ProcessorOption {
	return func(p *Processor) { p.symbols = s }
}

// WithAlerts configures the alerts sent on a new issue and on a spike.
func WithAlerts(a Alerter) ProcessorOption {
	return func(p *Processor) { p.alerts = a }
}

// WithObservability configures the observability configuration provider.
func WithObservability(obs ObservabilityConfig) ProcessorOption {
	return func(p *Processor) { p.obs = obs }
}

// WithReleaseCorrelator configures the release correlator.
func WithReleaseCorrelator(rel ReleaseCorrelator) ProcessorOption {
	return func(p *Processor) { p.releases = rel }
}

// WithTrackerLookup configures repository tracker resolution for release correlation.
func WithTrackerLookup(t TrackerLookup) ProcessorOption {
	return func(p *Processor) { p.trackers = t }
}

// Processor turns one stored report into issues.
type Processor struct {
	q      Queries
	issues Issues
	router Router
	locks  Locks
	// logs and health are optional; window is how far around the report
	// they look.
	logs     ServerLogs
	health   ServiceHealth
	window   time.Duration
	crashes  CrashResolver
	links    AttachmentLinker
	obs      ObservabilityConfig
	releases ReleaseCorrelator
	trackers TrackerLookup
	triager  Triager
	// symbols is optional: without it a trace stays as the SDK sent it.
	symbols Symbolicator
	// lookups is optional: without it, a crash Crashlytics doesn't have
	// yet is never looked for again.
	lookups CrashLookups
	// alerts is optional: without it no alert is sent.
	alerts Alerter
}

// WithTriager sets the triager used to enrich reports.
func WithTriager(t Triager) ProcessorOption {
	return func(p *Processor) {
		p.triager = t
	}
}

func NewProcessor(q Queries, issues Issues, router Router, locks Locks, logs ServerLogs, window time.Duration, crashes CrashResolver, links AttachmentLinker, health ServiceHealth, opts ...ProcessorOption) *Processor {
	p := &Processor{q: q, issues: issues, router: router, locks: locks, logs: logs, window: window, crashes: crashes, links: links, health: health}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// WithCrashLookups makes the processor look for a crash again later when
// Crashlytics doesn't have it yet.
func (p *Processor) WithCrashLookups(l CrashLookups) *Processor {
	p.lookups = l
	return p
}

// Process opens the report's issue in every project its app is linked to,
// in the repository and with the labels, assignees and milestone the
// project's routing rules pick.
//
// A report of a bug that already has an open issue in the route's
// repository (same fingerprint, see package dedup) adds a comment to that
// issue instead of opening another one.
//
// The queue delivers a report at least once, so Process can run several
// times for the same report: each project that already got its issue is
// recorded in report_deliveries and skipped, and a processed report is left
// alone. When some projects fail, the others are recorded and the next
// attempt only retries the failed ones.
//
// A returned error is permanent (trying again won't help), an
// *issue.RateLimitError (try again after its wait), or temporary.
func (p *Processor) Process(ctx context.Context, id uuid.UUID) error {
	row, err := p.q.GetReport(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		// Deleted since it was queued, e.g. with its app.
		return permanent(fmt.Errorf("report %s not found", id))
	}
	if err != nil {
		return fmt.Errorf("load report %s: %w", id, err)
	}
	if row.ProcessedAt != nil {
		return nil
	}

	var r ingest.Report
	if err := json.Unmarshal(row.Payload, &r); err != nil {
		return permanent(fmt.Errorf("decode report %s: %w", id, err))
	}

	// First of all, so that routing, the issue and the fingerprint all work
	// from the readable trace. A stripped build then groups on its function
	// names like any other, across builds.
	if p.symbols != nil && p.symbols.Symbolicate(ctx, row.AppID, &r) {
		slog.InfoContext(ctx, "crash trace translated with the build's symbol file", "report", id)
	}

	routes, err := p.router.Routes(ctx, routing.FactsOf(row.AppID, &r))
	if err != nil {
		return err
	}
	if len(routes) == 0 {
		return permanent(fmt.Errorf("report %s: %w", id, issue.ErrNoTargets))
	}

	// One issue per project: a project that got it is skipped, even if
	// its rules changed since and would now pick another repository.
	projects, err := p.q.ListReportDeliveryProjects(ctx, id)
	if err != nil {
		return fmt.Errorf("list deliveries of report %s: %w", id, err)
	}
	var todo []routing.Route
	for _, route := range routes {
		if !slices.Contains(projects, route.ProjectID) {
			todo = append(todo, route)
		}
	}
	if len(todo) == 0 {
		return p.markProcessed(ctx, id)
	}

	attachments, err := p.q.ListReportAttachments(ctx, id)
	if err != nil {
		return fmt.Errorf("list attachments of report %s: %w", id, err)
	}
	enrichCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	var (
		crashEvent   *crashprovider.Event
		crashPending bool
		serverLogs   *seismov1.AggregateResult
		healthRows   []healthRow
		obsLinks     []observability.Link
		releaseRes   *release.CorrelatedRelease
		suggestion   triage.Suggestion
	)

	var wg sync.WaitGroup
	wg.Add(6)

	// 1. Crash event (the processor context bounds provider lookup latency)
	go func() {
		defer wg.Done()
		if p.crashes != nil {
			var resolveErr error
			crashEvent, resolveErr = p.crashes.ForReport(ctx, row.AppID, &r)
			crashPending = errors.Is(resolveErr, crashprovider.ErrCrashPending) && isCrash(&r)
			if resolveErr != nil && !errors.Is(resolveErr, crashprovider.ErrCrashPending) {
				// Crash reporter delays or outages must not discard or indefinitely
				// delay the issue. The Sentry resolver still returns a validated link
				// when its configuration is available.
				slog.WarnContext(ctx, "crash details unavailable", "report", id, "err", resolveErr)
			}
		}
	}()

	// 2. Server logs (keep processor's context timeout)
	go func() {
		defer wg.Done()
		serverLogs = p.serverLogs(ctx, row)
	}()

	// 3. Service health (keep processor's context timeout)
	go func() {
		defer wg.Done()
		healthRows = p.serviceHealth(ctx, row)
	}()

	// 4. Observability links (bounded enrichment timeout)
	go func() {
		defer wg.Done()
		obsLinks = p.observabilityLinks(enrichCtx, row.AppID, r.SessionID, row.OccurredAt)
	}()

	// 5. Release correlation (bounded enrichment timeout)
	go func() {
		defer wg.Done()
		releaseRes = p.correlateRelease(enrichCtx, row.AppID, todo, r.Release)
	}()

	// 6. Auto-triage enrichment
	go func() {
		defer wg.Done()
		repo := ""
		if len(todo) > 0 {
			repo = todo[0].Repository
		}
		if p.triager != nil {
			suggestion = p.triager.TriageReport(ctx, &r, repo)
		} else {
			suggestion = triage.Analyze(&r)
		}
	}()

	wg.Wait()

	info := reportInfo{
		CrashEvent:         crashEvent,
		ID:                 row.ReportID,
		InstallationID:     row.InstallationID,
		ScreenshotURL:      p.screenshotURL(attachments),
		ServerLogs:         serverLogs,
		Health:             healthRows,
		ObservabilityLinks: obsLinks,
		ReleaseCorrelation: releaseRes,
		Triage:             suggestion,
	}
	base := render(&r, info)
	fingerprint := dedup.Fingerprint(&r)

	var errs []error
	for _, t := range todo {
		draft := base
		if t.TitleTemplate != nil && t.BodyTemplate != nil {
			if d, err := renderWithTemplate(*t.TitleTemplate, *t.BodyTemplate, &r, info); err == nil {
				draft = d
			} else {
				slog.WarnContext(ctx, "issue template failed, opening with the default layout", "report", id, "rule", t.RuleID, "err", err)
			}
		}
		draft.Fingerprint = fingerprint
		draft.Labels, draft.Assignees, draft.Milestone = t.Labels, t.Assignees, t.Milestone
		if len(draft.Labels) == 0 && len(suggestion.Labels) > 0 {
			draft.Labels = slices.Clone(suggestion.Labels)
		}
		if len(draft.Assignees) == 0 && suggestion.Owner != "" {
			if rawOwner := strings.TrimPrefix(suggestion.Owner, "@"); rawOwner != "" && !strings.ContainsAny(rawOwner, "/@ \t") {
				draft.Assignees = []string{rawOwner}
			}
		}
		res, err := p.deliver(ctx, row, &r, info, t, draft)
		if err != nil {
			var rl *issue.RateLimitError
			if errors.As(err, &rl) {
				// The rest would most likely hit the same limit; they
				// are tried again with this one.
				return err
			}
			errs = append(errs, err)
			continue
		}

		var issueID *uuid.UUID
		if res.IssueID != uuid.Nil {
			issueID = &res.IssueID
		}
		err = p.q.CreateReportDelivery(ctx, db.CreateReportDeliveryParams{
			ReportID:            id,
			ProjectRepositoryID: t.ProjectRepositoryID,
			IssueID:             issueID,
			Url:                 res.Ref.URL,
		})
		if err != nil {
			// The issue exists but the next attempt can't know it and will
			// open it again. Nothing better can be done than to say so.
			slog.ErrorContext(ctx, "issue opened but delivery not recorded, a retry will open it again",
				"report", id, "repository", t.Repository, "url", res.Ref.URL, "err", err)
			errs = append(errs, fmt.Errorf("record delivery to %s: %w", t.Repository, err))
			continue
		}
		if res.grouped {
			slog.InfoContext(ctx, "report added to an open issue", "report", id, "repository", t.Repository, "url", res.Ref.URL)
		} else {
			slog.InfoContext(ctx, "issue opened", "report", id, "repository", t.Repository, "url", res.Ref.URL)
		}
		p.alert(ctx, res)
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if crashPending {
		p.lookForCrashLater(ctx, row)
	}
	return p.markProcessed(ctx, id)
}

// isCrash tells whether a report is about a crash, the only reports
// Crashlytics can be expected to have.
func isCrash(r *ingest.Report) bool {
	return r.Trigger == "crash" || r.Trigger == "non_fatal"
}

// lookForCrashLater schedules another look for the report's Crashlytics
// crash. Failing to is logged only: the issue is already open.
func (p *Processor) lookForCrashLater(ctx context.Context, row db.Report) {
	if p.lookups == nil {
		return
	}
	if err := p.lookups.CrashLookup(ctx, queue.CrashLookup{ID: row.ID, AppID: row.AppID}); err != nil {
		slog.WarnContext(ctx, "could not schedule another Crashlytics lookup", "report", row.ID, "err", err)
		return
	}
	slog.InfoContext(ctx, "crash not in Crashlytics yet, looking again later", "report", row.ID)
}

// errCrashStillPending is returned by FollowUpCrash while Crashlytics still
// doesn't have the crash.
var errCrashStillPending = errors.New("worker: the crash is still not in Crashlytics")

// FollowUpCrash looks again for the Crashlytics crash of a report whose
// issue was opened without it. When found, it is added as a comment on
// each issue the report went to. It returns errCrashStillPending while
// Crashlytics doesn't have it.
func (p *Processor) FollowUpCrash(ctx context.Context, id uuid.UUID) error {
	if p.crashes == nil {
		return nil
	}
	row, err := p.q.GetReport(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load report %s: %w", id, err)
	}
	var r ingest.Report
	if err := json.Unmarshal(row.Payload, &r); err != nil {
		return nil
	}

	event, err := p.crashes.ForReport(ctx, row.AppID, &r)
	if errors.Is(err, crashprovider.ErrCrashPending) {
		return errCrashStillPending
	}
	if err != nil {
		return err
	}
	if event == nil || event.Provider != "crashlytics" {
		return nil
	}

	issues, err := p.q.ListReportIssues(ctx, id)
	if err != nil {
		return fmt.Errorf("list issues of report %s: %w", id, err)
	}
	body := crashFollowUpComment(row.ReportID.String(), event)
	var errs []error
	for _, iss := range issues {
		if _, err := p.issues.CommentOn(ctx, row.AppID, iss, body); err != nil {
			errs = append(errs, err)
			continue
		}
		slog.InfoContext(ctx, "Crashlytics crash added to the issue", "report", id, "url", iss.Url)
	}
	return errors.Join(errs...)
}

// delivered is where a report went in one repository.
type delivered struct {
	issue.Result
	// grouped is set when the report was added to an issue already open.
	grouped bool
}

// deliver opens the route's issue, or comments on the open issue the
// repository already has for the same bug. The repository and fingerprint
// are locked meanwhile, so two reports of a new bug arriving together open
// one issue between them.
func (p *Processor) deliver(ctx context.Context, row db.Report, r *ingest.Report, info reportInfo, t routing.Route, draft issue.Draft) (delivered, error) {
	if draft.Fingerprint == "" {
		res, err := p.issues.OpenInRepository(ctx, row.AppID, t.ProjectRepositoryID, draft)
		return delivered{Result: res}, err
	}

	unlock, err := p.locks.Lock(ctx, t.ProjectRepositoryID.String()+"/"+draft.Fingerprint)
	if err != nil {
		return delivered{}, err
	}
	defer unlock()

	existing, err := p.q.GetOpenIssueByFingerprint(ctx, db.GetOpenIssueByFingerprintParams{
		ProjectRepositoryID: t.ProjectRepositoryID,
		Fingerprint:         &draft.Fingerprint,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return delivered{}, fmt.Errorf("find the open issue of report %s: %w", row.ID, err)
	default:
		n, err := p.q.GetIssueOccurrences(ctx, db.GetIssueOccurrencesParams{IssueID: existing.ID, ReportID: row.ID})
		if err != nil {
			return delivered{}, fmt.Errorf("count the reports of issue %s: %w", existing.ID, err)
		}
		body := renderOccurrence(r, info, occurrences{Reports: int(n.Occurrences), Installations: int(n.Installations), Versions: n.Versions})
		posted, err := p.issues.CommentOn(ctx, row.AppID, existing, body)
		if err != nil {
			return delivered{}, err
		}
		if posted {
			res := issue.Result{IssueID: existing.ID, Ref: issue.Ref{ID: existing.ExternalID, URL: existing.Url}}
			return delivered{Result: res, grouped: true}, nil
		}
		// Closed on the tracker since: the bug is back, it gets a new
		// issue.
	}

	res, err := p.issues.OpenInRepository(ctx, row.AppID, t.ProjectRepositoryID, draft)
	return delivered{Result: res}, err
}

// alert tells the project's alert destinations where the report went: a
// new issue, or one more report of an open issue, which may be a spike.
// It runs after the delivery is recorded, so a report that is processed
// again does not alert again.
//
// A reopened issue should call the alerter's Regression instead, once
// regression detection (#85) is in.
func (p *Processor) alert(ctx context.Context, res delivered) {
	if p.alerts == nil || res.IssueID == uuid.Nil {
		return
	}
	if res.grouped {
		p.alerts.Occurrence(ctx, res.IssueID)
		return
	}
	p.alerts.NewIssue(ctx, res.IssueID)
}

func (p *Processor) markProcessed(ctx context.Context, id uuid.UUID) error {
	if err := p.q.MarkReportProcessed(ctx, id); err != nil {
		return fmt.Errorf("mark report %s processed: %w", id, err)
	}
	return nil
}

// screenshotURL returns the private, expiring link to the report's
// screenshot, or "" when it sent none.
func (p *Processor) screenshotURL(attachments []db.ListReportAttachmentsRow) string {
	for _, a := range attachments {
		if a.Name == ingest.ScreenshotName {
			return p.links.SignedURL(a.ID)
		}
	}
	return ""
}

// serviceHealth asks the app's coordinator for a snapshot of its services'
// health around the report. The issue is opened without it when there is
// none, or the coordinator can't fully answer.
func (p *Processor) serviceHealth(ctx context.Context, row db.Report) []healthRow {
	if p.health == nil {
		return nil
	}
	metrics, err := p.health.QueryMetrics(ctx, row.AppID, row.OccurredAt.Add(-p.window), row.OccurredAt.Add(p.window))
	switch {
	case errors.Is(err, coordinator.ErrNotAttached):
		return nil
	case err != nil:
		slog.WarnContext(ctx, "service metrics unavailable, opening the issue without them", "report", row.ID, "err", err)
	}
	status, err := p.health.QueryStatus(ctx, row.AppID)
	if err != nil && !errors.Is(err, coordinator.ErrNotAttached) {
		slog.WarnContext(ctx, "service status unavailable, opening the issue without it", "report", row.ID, "err", err)
	}
	return mergeHealth(metrics, status)
}

// serverLogs asks the app's coordinator for the server logs around the
// report. The issue is opened without them when there are none.
func (p *Processor) serverLogs(ctx context.Context, row db.Report) *seismov1.AggregateResult {
	if p.logs == nil {
		return nil
	}
	res, err := p.logs.QueryLogs(ctx, row.AppID, row.OccurredAt.Add(-p.window), row.OccurredAt.Add(p.window))
	switch {
	case errors.Is(err, coordinator.ErrNotAttached):
		slog.DebugContext(ctx, "no coordinator attached, opening the issue without server logs", "report", row.ID)
	case err != nil:
		slog.WarnContext(ctx, "server logs unavailable, opening the issue without them", "report", row.ID, "err", err)
	}
	return res
}

func (p *Processor) observabilityLinks(ctx context.Context, appID uuid.UUID, sessionID string, occurredAt time.Time) []observability.Link {
	if p.obs == nil || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	cfg, err := p.obs.GetConfigForApp(ctx, appID)
	if err != nil {
		slog.WarnContext(ctx, "failed to get observability config", "app_id", appID, "err", err)
		return nil
	}
	return observability.NewBuilder(cfg).BuildLinks(sessionID, occurredAt)
}

func (p *Processor) correlateRelease(ctx context.Context, appID uuid.UUID, todo []routing.Route, rel *ingest.Release) *release.CorrelatedRelease {
	if p.releases == nil || rel == nil || len(todo) == 0 {
		return nil
	}
	route := todo[0]
	tracker := ""
	if p.trackers != nil {
		if target, err := p.trackers.GetIssueTarget(ctx, db.GetIssueTargetParams{
			ID:    route.ProjectRepositoryID,
			AppID: appID,
		}); err == nil {
			tracker = string(target.Tracker)
		}
	}
	res, err := p.releases.Correlate(ctx, release.CorrelateRequest{
		Tracker:    tracker,
		Repository: route.Repository,
		Version:    rel.Version,
		Build:      rel.Build,
	})
	if err != nil {
		slog.WarnContext(ctx, "failed to correlate release", "repository", route.Repository, "err", err)
		return nil
	}
	return res
}
