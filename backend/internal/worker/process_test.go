package worker

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/coordinator"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/crashprovider"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/db"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/ingest"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/issue"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/observability"
	seismov1 "github.com/MicroClub-USTHB/m-Seismo/backend/internal/pb/seismo/v1"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/release"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/routing"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/triage"
)

// screenshotAttachmentID is the fixed id ListReportAttachments answers
// with, so tests can assert on the link fakeLinker built from it.
var screenshotAttachmentID = uuid.MustParse("00000000-0000-0000-0000-00000000a77a")

// fakeLinker returns a fixed, recognizable URL for any attachment id.
type fakeLinker struct{}

func (fakeLinker) SignedURL(id uuid.UUID) string {
	return "https://seismo.example.com/attachments/" + id.String()
}

type fakeQueries struct {
	report     *db.Report
	router     *fakeRouter
	deliveries []db.ReportDelivery
	// projectOf is the project of each repository.
	projectOf map[uuid.UUID]uuid.UUID
	processed int
	// issues are the issues opened so far, as recorded by issue.Service.
	issues []db.Issue
}

func (f *fakeQueries) GetReport(_ context.Context, id uuid.UUID) (db.Report, error) {
	if f.report == nil || f.report.ID != id {
		return db.Report{}, pgx.ErrNoRows
	}
	return *f.report, nil
}

func (f *fakeQueries) ListReportAttachments(context.Context, uuid.UUID) ([]db.ListReportAttachmentsRow, error) {
	return []db.ListReportAttachmentsRow{{ID: screenshotAttachmentID, Name: ingest.ScreenshotName}}, nil
}

func (f *fakeQueries) ListReportDeliveryProjects(_ context.Context, reportID uuid.UUID) ([]uuid.UUID, error) {
	var out []uuid.UUID
	for _, d := range f.deliveries {
		if d.ReportID == reportID {
			out = append(out, f.projectOf[d.ProjectRepositoryID])
		}
	}
	return out, nil
}

func (f *fakeQueries) CreateReportDelivery(_ context.Context, arg db.CreateReportDeliveryParams) error {
	f.deliveries = append(f.deliveries, db.ReportDelivery{ReportID: arg.ReportID, ProjectRepositoryID: arg.ProjectRepositoryID, IssueID: arg.IssueID, Url: arg.Url})
	return nil
}

func (f *fakeQueries) GetOpenIssueByFingerprint(_ context.Context, arg db.GetOpenIssueByFingerprintParams) (db.Issue, error) {
	for _, iss := range slices.Backward(f.issues) {
		if iss.ProjectRepositoryID == arg.ProjectRepositoryID && *iss.Fingerprint == *arg.Fingerprint && iss.State == "open" {
			return iss, nil
		}
	}
	return db.Issue{}, pgx.ErrNoRows
}

// GetIssueOccurrences counts the deliveries to the issue, plus the report
// being delivered; every report comes from another installation.
func (f *fakeQueries) GetIssueOccurrences(_ context.Context, arg db.GetIssueOccurrencesParams) (db.GetIssueOccurrencesRow, error) {
	n := int32(1)
	for _, d := range f.deliveries {
		if d.IssueID != nil && *d.IssueID == arg.IssueID {
			n++
		}
	}
	return db.GetIssueOccurrencesRow{Occurrences: n, Installations: n, Versions: []string{"2.3.1"}}, nil
}

func (f *fakeQueries) ListReportIssues(_ context.Context, reportID uuid.UUID) ([]db.Issue, error) {
	var out []db.Issue
	for _, d := range f.deliveries {
		if d.ReportID != reportID || d.IssueID == nil {
			continue
		}
		for _, iss := range f.issues {
			if iss.ID == *d.IssueID {
				out = append(out, iss)
			}
		}
	}
	return out, nil
}

func (f *fakeQueries) MarkReportProcessed(context.Context, uuid.UUID) error {
	f.processed++
	now := time.Now()
	f.report.ProcessedAt = &now
	return nil
}

// fakeRouter routes every report the same way and keeps the facts it got.
type fakeRouter struct {
	routes []routing.Route
	facts  []routing.Facts
}

func (f *fakeRouter) Routes(_ context.Context, facts routing.Facts) ([]routing.Route, error) {
	f.facts = append(f.facts, facts)
	return f.routes, nil
}

// fakeIssues opens issues and records them in q, or fails with the error
// set for a repository. Issues listed in closed were closed on the tracker.
type fakeIssues struct {
	q        *fakeQueries
	fail     map[uuid.UUID]error
	closed   map[uuid.UUID]bool
	opened   []uuid.UUID
	drafts   []issue.Draft
	comments []string
}

func (f *fakeIssues) OpenInRepository(_ context.Context, _, repo uuid.UUID, d issue.Draft) (issue.Result, error) {
	if err := f.fail[repo]; err != nil {
		return issue.Result{Err: err}, err
	}
	f.opened = append(f.opened, repo)
	f.drafts = append(f.drafts, d)
	iss := db.Issue{ID: uuid.New(), ProjectRepositoryID: repo, ExternalID: "1", Url: "https://github.com/o/r/issues/1", State: "open", Fingerprint: &d.Fingerprint}
	f.q.issues = append(f.q.issues, iss)
	return issue.Result{IssueID: iss.ID, Ref: issue.Ref{ID: iss.ExternalID, URL: iss.Url}}, nil
}

func (f *fakeIssues) CommentOn(_ context.Context, _ uuid.UUID, iss db.Issue, body string) (bool, error) {
	if f.closed[iss.ID] {
		return false, nil
	}
	f.comments = append(f.comments, body)
	return true, nil
}

// fakeLocks records the keys locked and checks each is released.
type fakeLocks struct {
	keys []string
	held int
}

func (f *fakeLocks) Lock(_ context.Context, key string) (func(), error) {
	f.keys = append(f.keys, key)
	f.held++
	return func() { f.held-- }, nil
}

// newFixture routes the report to the default repository of `projects`
// projects.
func newFixture(t *testing.T, projects int) (*fakeQueries, *fakeIssues, *Processor) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{
		"platform": "ios",
		"trigger":  "shake",
		"release":  map[string]string{"version": "2.3.1", "build": "87"},
		"user_input": map[string]string{
			"title":       "Pay button does nothing",
			"description": "I tapped pay",
		},
	})
	router := &fakeRouter{}
	q := &fakeQueries{router: router, projectOf: map[uuid.UUID]uuid.UUID{}, report: &db.Report{ID: uuid.New(), AppID: uuid.New(), ReportID: uuid.New(), InstallationID: uuid.New(), Payload: payload}}
	for i := 0; i < projects; i++ {
		route := routing.Route{ProjectID: uuid.New(), ProjectRepositoryID: uuid.New(), Repository: "o/r"}
		router.routes = append(router.routes, route)
		q.projectOf[route.ProjectRepositoryID] = route.ProjectID
	}
	is := &fakeIssues{q: q, fail: map[uuid.UUID]error{}, closed: map[uuid.UUID]bool{}}
	return q, is, NewProcessor(q, is, router, &fakeLocks{}, nil, time.Minute, nil, fakeLinker{}, nil)
}

func TestProcessOpensOneIssuePerProject(t *testing.T) {
	q, is, p := newFixture(t, 2)
	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	if len(is.opened) != 2 || len(q.deliveries) != 2 || q.processed != 1 {
		t.Fatalf("opened %d, recorded %d, processed %d; want 2, 2, 1", len(is.opened), len(q.deliveries), q.processed)
	}
	if is.drafts[0].Title != "Pay button does nothing" {
		t.Errorf("title = %q", is.drafts[0].Title)
	}

	// Delivered again by the queue: nothing new is opened.
	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	if len(is.opened) != 2 {
		t.Errorf("opened %d issues after a redelivery, want 2", len(is.opened))
	}
}

func TestProcessUsesTheRoute(t *testing.T) {
	q, is, p := newFixture(t, 1)
	route := &q.router.routes[0]
	route.Labels, route.Assignees, route.Milestone = []string{"bug", "ios"}, []string{"octocat"}, "v2.4"

	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	if f := q.router.facts[0]; f.AppID != q.report.AppID {
		t.Errorf("routed with app %s, want %s", f.AppID, q.report.AppID)
	}
	if len(is.opened) != 1 || is.opened[0] != route.ProjectRepositoryID {
		t.Fatalf("opened %v, want the route's repository", is.opened)
	}
	d := is.drafts[0]
	if strings.Join(d.Labels, ",") != "bug,ios" || strings.Join(d.Assignees, ",") != "octocat" || d.Milestone != "v2.4" {
		t.Errorf("labels %v, assignees %v, milestone %q", d.Labels, d.Assignees, d.Milestone)
	}
}

func TestProcessUsesTheRouteIssueTemplate(t *testing.T) {
	q, is, p := newFixture(t, 1)
	title, body := "Bug: {{.Title}}", "## Steps\n\n{{.Steps}}\n## Env\n\n{{.Environment}}"
	q.router.routes[0].TitleTemplate, q.router.routes[0].BodyTemplate = &title, &body

	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	d := is.drafts[0]
	if d.Title != "Bug: Pay button does nothing" {
		t.Errorf("title = %q", d.Title)
	}
	if !strings.Contains(d.Body, "## Steps") || !strings.Contains(d.Body, "## Env") {
		t.Errorf("body = %q", d.Body)
	}
	if !strings.Contains(d.Body, "Opened by m-Seismo") {
		t.Errorf("templated body dropped the footer: %q", d.Body)
	}
}

func TestProcessFallsBackToDefaultLayoutOnBadTemplate(t *testing.T) {
	q, is, p := newFixture(t, 1)
	title, body := "{{.NotAField}}", "whatever"
	q.router.routes[0].TitleTemplate, q.router.routes[0].BodyTemplate = &title, &body

	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	if d := is.drafts[0]; d.Title != "Pay button does nothing" {
		t.Errorf("title = %q, want the default layout's", d.Title)
	}
}

func TestProcessSkipsProjectsAlreadyDelivered(t *testing.T) {
	q, is, p := newFixture(t, 1)
	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}

	// A rule changed since and sends the project's issues to another of
	// its repositories, but the project already has this report's issue.
	q.report.ProcessedAt = nil
	moved := uuid.New()
	q.projectOf[moved] = q.router.routes[0].ProjectID
	q.router.routes[0].ProjectRepositoryID = moved
	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	if len(is.opened) != 1 {
		t.Errorf("opened %d issues, want 1", len(is.opened))
	}
}

// crashReport turns the fixture's report into a crash, a new report each
// call, from the same bug.
func crashReport(t *testing.T, q *fakeQueries) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{
		"platform": "android",
		"trigger":  "crash",
		"release":  map[string]string{"version": "2.3.1", "build": "87"},
		"crash": map[string]any{
			"type":        "java.lang.IllegalStateException",
			"reason":      "Fragment not attached",
			"stack_trace": []string{"com.example.ProfileFragment.onResume(ProfileFragment.kt:88)"},
		},
	})
	q.report = &db.Report{ID: uuid.New(), AppID: q.report.AppID, ReportID: uuid.New(), InstallationID: uuid.New(), Payload: payload}
}

func TestProcessGroupsReportsOfTheSameBug(t *testing.T) {
	q, is, p := newFixture(t, 1)
	locks := p.locks.(*fakeLocks)

	crashReport(t, q)
	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	first := q.issues[0]
	if *first.Fingerprint == "" || len(is.opened) != 1 {
		t.Fatalf("first crash: opened %d issues with fingerprint %q", len(is.opened), *first.Fingerprint)
	}

	for range 2 {
		crashReport(t, q)
		if err := p.Process(context.Background(), q.report.ID); err != nil {
			t.Fatal(err)
		}
	}
	if len(is.opened) != 1 || len(is.comments) != 2 {
		t.Fatalf("opened %d issues and %d comments, want 1 and 2", len(is.opened), len(is.comments))
	}
	if !strings.Contains(is.comments[1], "**Seen again**: 3 reports, 3 installations · versions 2.3.1") {
		t.Errorf("comment has no counts:\n%s", is.comments[1])
	}
	if d := q.deliveries[2]; d.IssueID == nil || *d.IssueID != first.ID || d.Url != first.Url {
		t.Errorf("delivery = %+v, want the first issue", d)
	}
	if len(locks.keys) != 3 || locks.keys[0] != q.router.routes[0].ProjectRepositoryID.String()+"/"+*first.Fingerprint || locks.held != 0 {
		t.Errorf("locks %v, still held %d", locks.keys, locks.held)
	}
}

func TestProcessGroupsReportsWithAnIssueTemplate(t *testing.T) {
	q, is, p := newFixture(t, 1)
	title, body := "Bug: {{.Title}}", "{{.Steps}}"
	q.router.routes[0].TitleTemplate, q.router.routes[0].BodyTemplate = &title, &body

	for range 2 {
		crashReport(t, q)
		if err := p.Process(context.Background(), q.report.ID); err != nil {
			t.Fatal(err)
		}
	}
	if len(is.opened) != 1 || len(is.comments) != 1 {
		t.Fatalf("opened %d issues and %d comments, want 1 and 1", len(is.opened), len(is.comments))
	}
}

func TestProcessOpensAgainWhenTheIssueWasClosed(t *testing.T) {
	q, is, p := newFixture(t, 1)
	crashReport(t, q)
	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	is.closed[q.issues[0].ID] = true

	crashReport(t, q)
	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	if len(is.opened) != 2 || len(is.comments) != 0 {
		t.Errorf("opened %d issues and %d comments, want a new issue", len(is.opened), len(is.comments))
	}
}

func TestProcessNeverGroupsReportsWithoutCrash(t *testing.T) {
	q, is, p := newFixture(t, 1)
	for range 2 {
		q.report.ID, q.report.ProcessedAt = uuid.New(), nil
		if err := p.Process(context.Background(), q.report.ID); err != nil {
			t.Fatal(err)
		}
	}
	if len(is.opened) != 2 || len(p.locks.(*fakeLocks).keys) != 0 {
		t.Errorf("opened %d issues, locked %v; want 2 issues and no lock", len(is.opened), p.locks.(*fakeLocks).keys)
	}
}

type fakeLogs struct {
	calls    int
	from, to time.Time
	err      error
}

func (f *fakeLogs) QueryLogs(_ context.Context, _ uuid.UUID, from, to time.Time) (*seismov1.AggregateResult, error) {
	f.calls++
	f.from, f.to = from, to
	if f.err != nil {
		return nil, f.err
	}
	return &seismov1.AggregateResult{Agents: []*seismov1.AgentSection{{AgentId: "prod-1"}}}, nil
}

// fakeHealth answers every service-health query the same way.
type fakeHealth struct {
	metrics *seismov1.AggregateMetrics
	status  *seismov1.AggregateStatus
}

func (f *fakeHealth) QueryMetrics(context.Context, uuid.UUID, time.Time, time.Time) (*seismov1.AggregateMetrics, error) {
	return f.metrics, nil
}

func (f *fakeHealth) QueryStatus(context.Context, uuid.UUID) (*seismov1.AggregateStatus, error) {
	return f.status, nil
}

func TestProcessAddsServiceHealth(t *testing.T) {
	q, is, _ := newFixture(t, 1)
	health := &fakeHealth{
		metrics: &seismov1.AggregateMetrics{Agents: []*seismov1.AgentMetrics{{
			AgentId:  "agent-1",
			Services: []*seismov1.ServiceMetrics{{Service: "api", Lines: 10, ErrorLines: 1}},
		}}},
	}
	p := NewProcessor(q, is, q.router, &fakeLocks{}, nil, time.Minute, nil, fakeLinker{}, health)

	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	body := is.drafts[0].Body
	if !strings.Contains(body, "### Service health") || !strings.Contains(body, "1/10 (10.0%)") {
		t.Errorf("body missing service health: %q", body)
	}
}

func TestProcessAddsServerLogs(t *testing.T) {
	q, is, _ := newFixture(t, 1)
	q.report.OccurredAt = time.Date(2026, 10, 21, 14, 0, 0, 0, time.UTC)
	logs := &fakeLogs{}
	p := NewProcessor(q, is, q.router, &fakeLocks{}, logs, 2*time.Minute, nil, fakeLinker{}, nil)

	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	if !logs.from.Equal(q.report.OccurredAt.Add(-2*time.Minute)) || !logs.to.Equal(q.report.OccurredAt.Add(2*time.Minute)) {
		t.Errorf("window = [%s, %s]", logs.from, logs.to)
	}
	if !strings.Contains(is.drafts[0].Body, "**Agent `prod-1`**") {
		t.Errorf("issue has no server logs:\n%s", is.drafts[0].Body)
	}

	// Nothing left to open: the coordinator is not asked again.
	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	if logs.calls != 1 {
		t.Errorf("asked for logs %d times, want 1", logs.calls)
	}
}

func TestProcessWithoutServerLogs(t *testing.T) {
	for _, err := range []error{coordinator.ErrNotAttached, errors.New("NATS is down")} {
		q, is, _ := newFixture(t, 1)
		p := NewProcessor(q, is, q.router, &fakeLocks{}, &fakeLogs{err: err}, time.Minute, nil, fakeLinker{}, nil)
		if err := p.Process(context.Background(), q.report.ID); err != nil {
			t.Fatalf("logs failing with %v failed the report: %v", err, err)
		}
		if len(is.opened) != 1 || strings.Contains(is.drafts[0].Body, "Server logs") {
			t.Errorf("logs failing with %v: opened %d issues", err, len(is.opened))
		}
	}
}

func TestProcessRetriesOnlyFailedRepositories(t *testing.T) {
	q, is, p := newFixture(t, 2)
	failing := q.router.routes[1].ProjectRepositoryID
	is.fail[failing] = errors.New("github is down")

	err := p.Process(context.Background(), q.report.ID)
	var perm *permanentError
	if err == nil || errors.As(err, &perm) {
		t.Fatalf("got %v, want a temporary error", err)
	}
	if len(q.deliveries) != 1 || q.processed != 0 {
		t.Fatalf("recorded %d, processed %d; want 1, 0", len(q.deliveries), q.processed)
	}

	delete(is.fail, failing)
	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	if len(is.opened) != 2 || is.opened[1] != failing || q.processed != 1 {
		t.Errorf("opened %v, processed %d; want the failed repository opened once more", is.opened, q.processed)
	}
}

func TestProcessStopsOnRateLimit(t *testing.T) {
	q, is, p := newFixture(t, 2)
	is.fail[q.router.routes[0].ProjectRepositoryID] = &issue.RateLimitError{Tracker: "github", Wait: time.Minute, Err: errors.New("403")}

	err := p.Process(context.Background(), q.report.ID)
	var rl *issue.RateLimitError
	if !errors.As(err, &rl) || rl.Wait != time.Minute {
		t.Fatalf("got %v, want the rate limit error", err)
	}
	if len(is.opened) != 0 {
		t.Errorf("opened %d issues after a rate limit, want 0", len(is.opened))
	}
}

func TestProcessPermanentErrors(t *testing.T) {
	t.Run("report not found", func(t *testing.T) {
		_, _, p := newFixture(t, 1)
		assertPermanent(t, p.Process(context.Background(), uuid.New()))
	})
	t.Run("no target repository", func(t *testing.T) {
		q, _, p := newFixture(t, 0)
		err := p.Process(context.Background(), q.report.ID)
		assertPermanent(t, err)
		if !errors.Is(err, issue.ErrNoTargets) {
			t.Errorf("got %v, want ErrNoTargets", err)
		}
	})
	t.Run("unreadable payload", func(t *testing.T) {
		q, _, p := newFixture(t, 1)
		q.report.Payload = []byte("{")
		assertPermanent(t, p.Process(context.Background(), q.report.ID))
	})
}

func assertPermanent(t *testing.T, err error) {
	t.Helper()
	var perm *permanentError
	if !errors.As(err, &perm) {
		t.Fatalf("got %v, want a permanent error", err)
	}
}

type fakeCrashResolver struct {
	event *crashprovider.Event
	err   error
	app   uuid.UUID
}

func (f *fakeCrashResolver) ForReport(_ context.Context, app uuid.UUID, _ *ingest.Report) (*crashprovider.Event, error) {
	f.app = app
	return f.event, f.err
}
func TestProcessSentryOnlyReportIncludesCrashDetailsAndSurvivesProviderFailure(t *testing.T) {
	for _, unavailable := range []bool{false, true} {
		q, is, p := newFixture(t, 1)
		id := strings.Repeat("a", 32)
		q.report.Payload = []byte(`{"platform":"web","trigger":"crash","sentry":{"event_id":"` + id + `"}}`)
		resolver := &fakeCrashResolver{event: &crashprovider.Event{EventID: id, URL: "https://sentry.example/organizations/club/issues/?query=" + id, Title: "Unhandled error", StackTrace: []string{"render (app.js:12)"}}}
		if unavailable {
			resolver.err = errors.New("provider unavailable")
			resolver.event.Title = ""
			resolver.event.StackTrace = nil
		}
		p.crashes = resolver
		if err := p.Process(context.Background(), q.report.ID); err != nil {
			t.Fatal(err)
		}
		if resolver.app != q.report.AppID {
			t.Fatal("resolver used another app")
		}
		for _, text := range []string{"### Crash", id, "[View in Sentry](" + resolver.event.URL + ")"} {
			if !strings.Contains(is.drafts[0].Body, text) {
				t.Fatalf("missing %q in issue", text)
			}
		}
		if !unavailable && !strings.Contains(is.drafts[0].Body, "render (app.js:12)") {
			t.Fatal("resolved stack missing")
		}
		if q.processed != 1 {
			t.Fatal("Sentry failure prevented issue publication")
		}
	}
}

func TestProcessAutoTriageFallbackLabels(t *testing.T) {
	q, is, p := newFixture(t, 1)
	// Default route in newFixture has empty Labels and Assignees
	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	d := is.drafts[0]
	// Report payload in newFixture has platform "ios"
	if !slices.Contains(d.Labels, "ios") {
		t.Errorf("expected draft labels to fall back to suggestion labels %v, got %v", []string{"ios"}, d.Labels)
	}
}

type fakeTriager struct {
	suggestion triage.Suggestion
	calledWith struct {
		r    *ingest.Report
		repo string
	}
}

func (f *fakeTriager) TriageReport(_ context.Context, r *ingest.Report, repo string) triage.Suggestion {
	f.calledWith.r = r
	f.calledWith.repo = repo
	return f.suggestion
}

func TestProcessor_ConcurrentTriageEnrichment(t *testing.T) {
	q, is, _ := newFixture(t, 1)
	triager := &fakeTriager{
		suggestion: triage.Suggestion{
			Severity:       "critical",
			SeverityReason: "fatal crash detected",
			Owner:          "@core-team",
			OwnerReason:    "matched CODEOWNERS rule '*'",
			Labels:         []string{"crash", "ios"},
			Screen:         "CheckoutScreen",
		},
	}
	p := NewProcessor(q, is, q.router, &fakeLocks{}, nil, time.Minute, nil, fakeLinker{}, nil, WithTriager(triager))

	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}

	if len(is.drafts) == 0 {
		t.Fatal("expected at least one draft")
	}
	body := is.drafts[0].Body
	if !strings.Contains(body, "Auto-Triage Suggestions") {
		t.Errorf("expected body to contain 'Auto-Triage Suggestions', got:\n%s", body)
	}
	if !strings.Contains(body, "Suggested Owner: @core-team") {
		t.Errorf("expected body to contain 'Suggested Owner: @core-team', got:\n%s", body)
	}
	if !strings.Contains(body, "Suggested Severity: critical") {
		t.Errorf("expected body to contain 'Suggested Severity: critical', got:\n%s", body)
	}
	// Verify that empty route assignees fell back to suggested owner
	if !slices.Contains(is.drafts[0].Assignees, "core-team") {
		t.Errorf("expected draft assignees to contain fallback 'core-team', got %v", is.drafts[0].Assignees)
	}
	if triager.calledWith.repo != "o/r" {
		t.Errorf("expected triager to be called with repo 'o/r', got %q", triager.calledWith.repo)
	}

	// Team handles like @org/team must not be passed as GitHub individual assignees.
	q2, is2, _ := newFixture(t, 1)
	teamTriager := &fakeTriager{
		suggestion: triage.Suggestion{
			Severity: "high",
			Owner:    "@myorg/checkout-team",
		},
	}
	p2 := NewProcessor(q2, is2, q2.router, &fakeLocks{}, nil, time.Minute, nil, fakeLinker{}, nil, WithTriager(teamTriager))
	if err := p2.Process(context.Background(), q2.report.ID); err != nil {
		t.Fatal(err)
	}
	if len(is2.drafts[0].Assignees) != 0 {
		t.Errorf("expected team handle not to be added to Assignees, got %v", is2.drafts[0].Assignees)
	}
}

type fakeObservabilityConfig struct {
	cfg   observability.Config
	err   error
	delay time.Duration
}

func (f *fakeObservabilityConfig) GetConfigForApp(ctx context.Context, _ uuid.UUID) (observability.Config, error) {
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return observability.Config{}, ctx.Err()
		}
	}
	return f.cfg, f.err
}

type fakeReleaseCorrelator struct {
	res      *release.CorrelatedRelease
	err      error
	delay    time.Duration
	requests []release.CorrelateRequest
}

func (f *fakeReleaseCorrelator) Correlate(ctx context.Context, req release.CorrelateRequest) (*release.CorrelatedRelease, error) {
	f.requests = append(f.requests, req)
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return f.res, f.err
}

type fakeTrackerLookup struct {
	tracker db.Tracker
}

func (f fakeTrackerLookup) GetIssueTarget(_ context.Context, arg db.GetIssueTargetParams) (db.GetIssueTargetRow, error) {
	return db.GetIssueTargetRow{ProjectRepositoryID: arg.ID, Tracker: f.tracker}, nil
}

func TestProcess_ObservabilityAndReleaseCorrelation(t *testing.T) {
	q, is, _ := newFixture(t, 1)

	occurredAt := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	payload, _ := json.Marshal(map[string]any{
		"platform":    "ios",
		"trigger":     "shake",
		"session_id":  "sess-42",
		"occurred_at": occurredAt.Format(time.RFC3339),
		"release":     map[string]string{"version": "1.4.0", "build": "82"},
		"user_input": map[string]string{
			"title": "Bug in checkout",
		},
	})
	q.report.Payload = payload
	q.report.OccurredAt = occurredAt

	obs := &fakeObservabilityConfig{
		cfg: observability.Config{
			Grafana: &observability.GrafanaConfig{
				BaseURL: "https://grafana.example.com",
			},
		},
	}

	rel := &fakeReleaseCorrelator{
		res: &release.CorrelatedRelease{
			Version:    "1.4.0",
			Build:      "82",
			ReleaseURL: "https://github.com/o/r/releases/tag/v1.4.0",
			CompareURL: "https://github.com/o/r/compare/v1.3.0...v1.4.0",
		},
	}

	p := NewProcessor(
		q, is, q.router, &fakeLocks{}, nil, time.Minute, nil, fakeLinker{}, nil,
		WithTrackerLookup(fakeTrackerLookup{tracker: db.TrackerGitlab}),
		WithObservability(obs),
		WithReleaseCorrelator(rel),
	)

	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	if len(rel.requests) != 1 || rel.requests[0].Tracker != "gitlab" {
		t.Fatalf("correlator requests = %+v, want tracker gitlab", rel.requests)
	}

	if len(is.drafts) != 1 {
		t.Fatalf("expected 1 draft, got %d", len(is.drafts))
	}

	body := is.drafts[0].Body

	// Check observability section
	if !strings.Contains(body, "### Observability") {
		t.Errorf("expected observability section in body:\n%s", body)
	}
	if !strings.Contains(body, "* [Grafana](https://grafana.example.com/explore") {
		t.Errorf("expected Grafana link in body:\n%s", body)
	}

	// Check release correlation row
	wantRelease := "| Release | 1.4.0 (82) · [Release Notes](https://github.com/o/r/releases/tag/v1.4.0) · [Compare Changes](https://github.com/o/r/compare/v1.3.0...v1.4.0) |"
	if !strings.Contains(body, wantRelease) {
		t.Errorf("expected release row in body:\nwant: %s\ngot:\n%s", wantRelease, body)
	}
}

func TestProcess_GracefulDegradation(t *testing.T) {
	t.Run("immediate error", func(t *testing.T) {
		q, is, _ := newFixture(t, 1)

		payload, _ := json.Marshal(map[string]any{
			"platform":   "android",
			"trigger":    "shake",
			"session_id": "sess-fail",
			"release":    map[string]string{"version": "1.0.0", "build": "1"},
			"user_input": map[string]string{
				"title": "Crash on login",
			},
		})
		q.report.Payload = payload

		obs := &fakeObservabilityConfig{
			err: errors.New("observability DB failure"),
		}
		rel := &fakeReleaseCorrelator{
			err: errors.New("external git tracker unreachable"),
		}

		p := NewProcessor(
			q, is, q.router, &fakeLocks{}, nil, time.Minute, nil, fakeLinker{}, nil,
			WithObservability(obs),
			WithReleaseCorrelator(rel),
		)

		if err := p.Process(context.Background(), q.report.ID); err != nil {
			t.Fatalf("Process failed despite graceful degradation: %v", err)
		}

		if len(is.drafts) != 1 {
			t.Fatalf("expected 1 issue opened, got %d", len(is.drafts))
		}
		if q.processed != 1 {
			t.Fatalf("expected report to be marked processed, got %d", q.processed)
		}

		body := is.drafts[0].Body
		if strings.Contains(body, "### Observability") {
			t.Errorf("observability section should be omitted on failure")
		}
		wantStandard := "| Release | 1.0.0 (1) |"
		if !strings.Contains(body, wantStandard) {
			t.Errorf("expected standard release row fallback:\nwant: %s\ngot:\n%s", wantStandard, body)
		}
	})

	t.Run("slow external timeout", func(t *testing.T) {
		q, is, _ := newFixture(t, 1)

		payload, _ := json.Marshal(map[string]any{
			"platform":   "android",
			"trigger":    "shake",
			"session_id": "sess-slow",
			"release":    map[string]string{"version": "1.0.0", "build": "1"},
			"user_input": map[string]string{
				"title": "Crash on slow",
			},
		})
		q.report.Payload = payload

		obs := &fakeObservabilityConfig{
			delay: 20 * time.Millisecond,
		}
		rel := &fakeReleaseCorrelator{
			delay: 20 * time.Millisecond,
		}

		p := NewProcessor(
			q, is, q.router, &fakeLocks{}, nil, time.Minute, nil, fakeLinker{}, nil,
			WithObservability(obs),
			WithReleaseCorrelator(rel),
		)

		if err := p.Process(context.Background(), q.report.ID); err != nil {
			t.Fatalf("Process failed: %v", err)
		}

		if len(is.drafts) != 1 {
			t.Fatalf("expected 1 issue opened, got %d", len(is.drafts))
		}
	})
}

// fakeSymbols stands in for the symbol files of one build: it gives the
// obfuscated frame its real name, whichever line of the method it is.
type fakeSymbols struct{ calls int }

func (f *fakeSymbols) Symbolicate(_ context.Context, _ uuid.UUID, r *ingest.Report) bool {
	f.calls++
	if r.Crash == nil {
		return false
	}
	for i, frame := range r.Crash.StackTrace {
		r.Crash.StackTrace[i] = strings.Replace(frame, "a.b.c.a(SourceFile", "com.example.ProfileFragment.onResume(ProfileFragment.kt", 1)
	}
	return true
}

func obfuscatedCrashReport(t *testing.T, q *fakeQueries, build, line string) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{
		"platform": "android",
		"trigger":  "crash",
		"release":  map[string]string{"version": "2.3.1", "build": build},
		"crash": map[string]any{
			"type":        "java.lang.IllegalStateException",
			"reason":      "Fragment not attached",
			"stack_trace": []string{"a.b.c.a(SourceFile:" + line + ")"},
		},
	})
	q.report = &db.Report{ID: uuid.New(), AppID: q.report.AppID, ReportID: uuid.New(), InstallationID: uuid.New(), Payload: payload}
}

func TestProcessWritesAndGroupsOnTheReadableTrace(t *testing.T) {
	q, is, p := newFixture(t, 1)
	symbols := &fakeSymbols{}
	WithSymbolicator(symbols)(p)

	obfuscatedCrashReport(t, q, "87", "2")
	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	if len(is.drafts) != 1 {
		t.Fatalf("opened %d issues, want 1", len(is.drafts))
	}
	body := is.drafts[0].Body
	if !strings.Contains(body, "com.example.ProfileFragment.onResume(ProfileFragment.kt:2)") {
		t.Errorf("the issue does not show the readable frame:\n%s", body)
	}
	if strings.Contains(body, "a.b.c.a(SourceFile") {
		t.Errorf("the issue still shows the obfuscated frame:\n%s", body)
	}

	// The same bug in another build, on another line of the method, joins
	// the first issue: both are grouped on the method's real name.
	obfuscatedCrashReport(t, q, "88", "3")
	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	if len(is.drafts) != 1 || len(is.comments) != 1 {
		t.Errorf("opened %d issues and added %d comments, want 1 and 1", len(is.drafts), len(is.comments))
	}
	if symbols.calls != 2 {
		t.Errorf("Symbolicate called %d times, want once per report", symbols.calls)
	}
}

// fakeAlerter records what the processor told the alert service.
type fakeAlerter struct {
	newIssues, occurrences []uuid.UUID
}

func (f *fakeAlerter) NewIssue(_ context.Context, id uuid.UUID) {
	f.newIssues = append(f.newIssues, id)
}
func (f *fakeAlerter) Occurrence(_ context.Context, id uuid.UUID) {
	f.occurrences = append(f.occurrences, id)
}

func TestProcessTellsTheAlerter(t *testing.T) {
	q, is, p := newFixture(t, 1)
	alerts := &fakeAlerter{}
	WithAlerts(alerts)(p)

	// A new bug: one "new issue".
	crashReport(t, q)
	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	first := q.issues[0].ID
	if len(alerts.newIssues) != 1 || alerts.newIssues[0] != first || len(alerts.occurrences) != 0 {
		t.Fatalf("after a new bug: new issues %v, occurrences %v", alerts.newIssues, alerts.occurrences)
	}

	// The queue delivers the same report again: nothing more is said.
	q.report.ProcessedAt = nil
	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	if len(alerts.newIssues) != 1 || len(alerts.occurrences) != 0 {
		t.Fatalf("after a redelivery: new issues %v, occurrences %v", alerts.newIssues, alerts.occurrences)
	}

	// The same bug again: one more report of the open issue.
	crashReport(t, q)
	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	if len(alerts.newIssues) != 1 || len(alerts.occurrences) != 1 || alerts.occurrences[0] != first {
		t.Fatalf("after the same bug: new issues %v, occurrences %v", alerts.newIssues, alerts.occurrences)
	}

	// An issue that could not be opened says nothing.
	crashReport(t, q)
	is.closed[first] = true
	is.fail[q.router.routes[0].ProjectRepositoryID] = errors.New("tracker down")
	if err := p.Process(context.Background(), q.report.ID); err == nil {
		t.Fatal("Process succeeded with the tracker down")
	}
	if len(alerts.newIssues) != 1 || len(alerts.occurrences) != 1 {
		t.Errorf("after a failure: new issues %v, occurrences %v", alerts.newIssues, alerts.occurrences)
	}
}
