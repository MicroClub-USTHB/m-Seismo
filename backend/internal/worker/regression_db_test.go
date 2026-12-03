package worker

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/db"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/ingest"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/issue"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/routing"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/testenv"
)

// trackerStub stands in for the tracker only: every other part, from the
// stored report to the issue rows, is the real one on Postgres.
type trackerStub struct {
	opened   int
	closed   map[string]bool
	reopened map[string][]string
	comments []string
}

func (s *trackerStub) Opener(context.Context, issue.Connection) (issue.Opener, error) { return s, nil }
func (s *trackerStub) Covers(issue.Connection, string) bool                           { return true }

func (s *trackerStub) Open(_ context.Context, in issue.Issue) (issue.Ref, error) {
	s.opened++
	id := in.Repository + "#" + strconv.Itoa(s.opened)
	return issue.Ref{ID: id, URL: "https://github.test/" + id}, nil
}

func (s *trackerStub) Comment(_ context.Context, ref issue.Ref, body string) error {
	s.comments = append(s.comments, ref.ID+": "+body)
	return nil
}

func (s *trackerStub) IsOpen(_ context.Context, ref issue.Ref) (bool, error) {
	return !s.closed[ref.ID], nil
}

func (s *trackerStub) Reopen(_ context.Context, ref issue.Ref, labels []string) error {
	delete(s.closed, ref.ID)
	s.reopened[ref.ID] = labels
	return nil
}

func TestRegressionOnPostgres(t *testing.T) {
	url := testenv.DatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	q := db.New(pool)

	owner, err := q.CreateOwner(ctx, db.CreateOwnerParams{Email: uuid.NewString() + "@test.invalid", PasswordHash: "test-only", Name: "Regression test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := q.DeleteOwner(context.Background(), owner.ID); err != nil {
			t.Error(err)
		}
	})
	app, err := q.CreateApp(ctx, db.CreateAppParams{OwnerID: owner.ID, Name: "Android", Platform: db.AppPlatformAndroid, BundleID: "com.example.app"})
	if err != nil {
		t.Fatal(err)
	}
	project, err := q.CreateProject(ctx, db.CreateProjectParams{OwnerID: owner.ID, Name: "Test", Slug: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertProviderConnection(ctx, db.UpsertProviderConnectionParams{OwnerID: owner.ID, AppID: app.ID, Tracker: db.TrackerGithub, ExternalID: uuid.NewString(), AccountLogin: "test", AccountType: "Organization"}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.LinkProjectRepository(ctx, db.LinkProjectRepositoryParams{ProjectID: project.ID, Tracker: db.TrackerGithub, Repository: "test/repo", IsDefault: true}); err != nil {
		t.Fatal(err)
	}
	if err := q.LinkAppProject(ctx, db.LinkAppProjectParams{AppID: app.ID, ProjectID: project.ID}); err != nil {
		t.Fatal(err)
	}

	example, err := os.ReadFile("../../../spec/examples/crash-report.json")
	if err != nil {
		t.Fatal(err)
	}
	tracker := &trackerStub{closed: map[string]bool{}, reopened: map[string][]string{}}
	p := NewProcessor(q, issue.NewService(q, tracker, nil), routing.NewRouter(q), pgLocks{pool: pool}, nil, 0, nil, fakeLinker{}, nil)

	// send stores a crash from the example, of the same bug, in release
	// version (build), processes it and returns its deliveries.
	send := func(version, build string) db.ReportDelivery {
		t.Helper()
		r, err := ingest.ParseReport(example)
		if err != nil {
			t.Fatal(err)
		}
		r.ID, r.InstallationID = uuid.NewString(), uuid.NewString()
		r.Release = &ingest.Release{Version: version, Build: build}
		payload, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		saved, err := ingest.NewPGStore(pool).Save(ctx, app.ID, r, payload, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Process(ctx, saved.ID); err != nil {
			t.Fatal(err)
		}
		var d db.ReportDelivery
		err = pool.QueryRow(ctx, `SELECT report_id, project_repository_id, issue_id, url, created_at, regression FROM report_deliveries WHERE report_id = $1`, saved.ID).
			Scan(&d.ReportID, &d.ProjectRepositoryID, &d.IssueID, &d.Url, &d.CreatedAt, &d.Regression)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	state := func(id uuid.UUID) string {
		t.Helper()
		var s string
		if err := pool.QueryRow(ctx, `SELECT state FROM issues WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	first := send("2.4.0", "412")
	if first.IssueID == nil || tracker.opened != 1 {
		t.Fatalf("first crash: delivery %+v, opened %d", first, tracker.opened)
	}
	send("2.4.0", "413")

	// Closed on GitHub, as the webhook records it.
	if err := q.SetIssueState(ctx, db.SetIssueStateParams{ID: *first.IssueID, State: "closed"}); err != nil {
		t.Fatal(err)
	}
	tracker.closed["test/repo#1"] = true

	// An install not updated yet: the same bug from an older build is not a
	// regression and opens a new issue, as before.
	old := send("2.4.0", "410")
	if old.Regression || tracker.opened != 2 || len(tracker.reopened) != 0 {
		t.Fatalf("older build: delivery %+v, opened %d, reopened %v", old, tracker.opened, tracker.reopened)
	}
	if err := q.SetIssueState(ctx, db.SetIssueStateParams{ID: *old.IssueID, State: "closed"}); err != nil {
		t.Fatal(err)
	}
	tracker.closed["test/repo#2"] = true

	// Newer than the old install's issue, but not than the bug's newest
	// build: still not a regression.
	mid := send("2.4.0", "411")
	if mid.Regression || tracker.opened != 3 || len(tracker.reopened) != 0 {
		t.Fatalf("build between: delivery %+v, opened %d, reopened %v", mid, tracker.opened, tracker.reopened)
	}
	if err := q.SetIssueState(ctx, db.SetIssueStateParams{ID: *mid.IssueID, State: "closed"}); err != nil {
		t.Fatal(err)
	}
	tracker.closed["test/repo#3"] = true

	// Back in a newer version: the latest closed issue is reopened, labeled
	// and recorded as open; the delivery says it is a regression.
	back := send("2.5.0", "1")
	if !back.Regression || back.IssueID == nil || *back.IssueID != *mid.IssueID || tracker.opened != 3 {
		t.Fatalf("newer build: delivery %+v, opened %d; want issue %s reopened", back, tracker.opened, *mid.IssueID)
	}
	if got := strings.Join(tracker.reopened["test/repo#3"], ","); got != "regression,release:2.5.0" {
		t.Errorf("labels = %q", got)
	}
	if state(*mid.IssueID) != "open" {
		t.Errorf("issue state = %s, want open", state(*mid.IssueID))
	}
	last := tracker.comments[len(tracker.comments)-1]
	if !strings.HasPrefix(last, "test/repo#3: **Regression**: this bug was closed and is back in version 2.5.0 (build 1) (newest before: version 2.4.0 (build 413)).") {
		t.Errorf("comment = %s", last)
	}

	// Open again: the next report is grouped into it.
	again := send("2.5.0", "1")
	if again.Regression || *again.IssueID != *mid.IssueID || tracker.opened != 3 {
		t.Errorf("after reopening: delivery %+v, opened %d", again, tracker.opened)
	}
}
