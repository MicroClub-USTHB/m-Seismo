package worker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/crashprovider"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/issue"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/queue"
)

type fakeLookups struct {
	published []queue.CrashLookup
	err       error
}

func (f *fakeLookups) CrashLookup(_ context.Context, msg queue.CrashLookup) error {
	f.published = append(f.published, msg)
	return f.err
}

// crashFixture is newFixture for a crash report whose crash Crashlytics
// doesn't have yet.
func crashFixture(t *testing.T, trigger string) (*fakeQueries, *fakeIssues, *Processor, *fakeCrashResolver, *fakeLookups) {
	t.Helper()
	q, is, p := newFixture(t, 1)
	q.report.Payload, _ = json.Marshal(map[string]any{
		"platform": "android",
		"trigger":  trigger,
		"crash":    map[string]any{"type": "java.lang.IllegalStateException", "stack_trace": []string{"at a.b(C.kt:1)"}},
	})
	resolver := &fakeCrashResolver{err: crashprovider.ErrCrashPending}
	lookups := &fakeLookups{}
	p.crashes = resolver
	p.WithCrashLookups(lookups)
	return q, is, p, resolver, lookups
}

func TestProcessLooksForAPendingCrashAgainLater(t *testing.T) {
	q, is, p, _, lookups := crashFixture(t, "crash")
	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	if len(is.opened) != 1 || q.processed != 1 {
		t.Fatal("the issue must open without waiting for Crashlytics")
	}
	if len(lookups.published) != 1 || lookups.published[0].ID != q.report.ID || lookups.published[0].AppID != q.report.AppID {
		t.Fatalf("lookups = %+v, want one for the report", lookups.published)
	}
}

func TestProcessDoesNotLookAgainWhenThereIsNothingToWaitFor(t *testing.T) {
	cases := map[string]func(*fakeCrashResolver) string{
		"not a crash report": func(*fakeCrashResolver) string { return "shake" },
		"provider outage": func(r *fakeCrashResolver) string {
			r.err = errors.New("crashlytics down")
			return "crash"
		},
		"crash found": func(r *fakeCrashResolver) string {
			r.err, r.event = nil, &crashprovider.Event{Provider: "crashlytics", Title: "Crash"}
			return "crash"
		},
	}
	for name, set := range cases {
		t.Run(name, func(t *testing.T) {
			resolver := &fakeCrashResolver{err: crashprovider.ErrCrashPending}
			trigger := set(resolver)
			q, _, p, _, lookups := crashFixture(t, trigger)
			p.crashes = resolver
			if err := p.Process(context.Background(), q.report.ID); err != nil {
				t.Fatal(err)
			}
			if len(lookups.published) != 0 {
				t.Fatalf("lookups = %+v, want none", lookups.published)
			}
		})
	}
}

func TestProcessStillOpensTheIssueWhenTheLookupCannotBeScheduled(t *testing.T) {
	q, is, p, _, lookups := crashFixture(t, "non_fatal")
	lookups.err = errors.New("nats down")
	if err := p.Process(context.Background(), q.report.ID); err != nil {
		t.Fatal(err)
	}
	if len(is.opened) != 1 || q.processed != 1 {
		t.Fatal("a failed schedule must not fail the report")
	}
}

func TestFollowUpCrashCommentsTheCrashOnTheReportsIssues(t *testing.T) {
	q, is, p, resolver, _ := crashFixture(t, "crash")
	ctx := context.Background()
	if err := p.Process(ctx, q.report.ID); err != nil {
		t.Fatal(err)
	}

	if err := p.FollowUpCrash(ctx, q.report.ID); !errors.Is(err, errCrashStillPending) {
		t.Fatalf("err = %v, want errCrashStillPending", err)
	}
	if len(is.comments) != 0 {
		t.Fatal("nothing to say while Crashlytics doesn't have the crash")
	}

	resolver.err = nil
	resolver.event = &crashprovider.Event{
		Provider:   "crashlytics",
		Title:      "MainActivity.kt — IllegalStateException",
		StackTrace: []string{"at a.b(MainActivity.kt:12)"},
		URL:        "https://console.firebase.google.com/project/p/crashlytics/app/a/issues/1",
	}
	if err := p.FollowUpCrash(ctx, q.report.ID); err != nil {
		t.Fatal(err)
	}
	if len(is.comments) != 1 {
		t.Fatalf("comments = %d, want 1", len(is.comments))
	}
	for _, want := range []string{
		"### Firebase Crashlytics",
		q.report.ReportID.String(),
		"MainActivity.kt — IllegalStateException",
		"at a.b(MainActivity.kt:12)",
		"[View in Firebase Crashlytics](" + resolver.event.URL + ")",
	} {
		if !strings.Contains(is.comments[0], want) {
			t.Fatalf("comment misses %q:\n%s", want, is.comments[0])
		}
	}
}

func TestFollowUpCrashIgnoresOtherProvidersAndDeletedReports(t *testing.T) {
	q, is, p, resolver, _ := crashFixture(t, "crash")
	ctx := context.Background()
	resolver.err, resolver.event = nil, &crashprovider.Event{Provider: "sentry", URL: "https://sentry.example"}
	if err := p.FollowUpCrash(ctx, q.report.ID); err != nil || len(is.comments) != 0 {
		t.Fatalf("err = %v, comments = %d", err, len(is.comments))
	}
	if err := p.FollowUpCrash(ctx, uuid.New()); err != nil {
		t.Fatalf("deleted report: %v", err)
	}
}

type followUpFunc func(ctx context.Context, id uuid.UUID) error

func (f followUpFunc) FollowUpCrash(ctx context.Context, id uuid.UUID) error { return f(ctx, id) }

func TestCrashLookupWorkerFollowsTheSchedule(t *testing.T) {
	data, _ := json.Marshal(queue.CrashLookup{ID: uuid.New(), AppID: uuid.New()})
	cases := []struct {
		name      string
		delivered uint64
		err       error
		settled   string
		delay     time.Duration
		called    bool
	}{
		{"first delivery waits without looking", 1, nil, "nak", crashLookupSchedule[0], false},
		{"still pending after the first look", 2, errCrashStillPending, "nak", crashLookupSchedule[1], true},
		{"still pending after the third look", 4, errCrashStillPending, "nak", crashLookupSchedule[3], true},
		{"still pending after the last look", 5, errCrashStillPending, "term", 0, true},
		{"found", 3, nil, "ack", 0, true},
		{"rate limited", 2, &issue.RateLimitError{Wait: 42 * time.Second}, "nak", 42 * time.Second, true},
		{"temporary failure", 2, errors.New("tracker down"), "nak", backoff[1], true},
		{"too many deliveries", crashLookupMaxDeliveries, errors.New("tracker down"), "term", 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			called := false
			w := NewCrashLookupWorker(nil, followUpFunc(func(context.Context, uuid.UUID) error {
				called = true
				return c.err
			}), 1)
			msg := &fakeMsg{data: data, delivered: c.delivered}
			w.handle(context.Background(), msg)
			if msg.settled != c.settled || msg.delay != c.delay || called != c.called {
				t.Fatalf("settled %s after %v, called %v; want %s after %v, called %v", msg.settled, msg.delay, called, c.settled, c.delay, c.called)
			}
		})
	}
}

func TestCrashLookupWorkerDropsUnreadableMessages(t *testing.T) {
	w := NewCrashLookupWorker(nil, followUpFunc(func(context.Context, uuid.UUID) error { return nil }), 1)
	msg := &fakeMsg{data: []byte("{"), delivered: 2}
	w.handle(context.Background(), msg)
	if msg.settled != "term" {
		t.Fatalf("settled %s, want term", msg.settled)
	}
}
