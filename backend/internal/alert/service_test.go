package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/apperr"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/db"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/httpx"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/secrets"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/testenv"
)

func testCipher(t *testing.T) *secrets.Cipher {
	t.Helper()
	c, err := secrets.New(bytes.Repeat([]byte{7}, secrets.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func ptr[T any](v T) *T { return &v }

func TestApplyValidates(t *testing.T) {
	s := NewService(nil, nil, testCipher(t), NewSender(false), nil)
	valid := func() db.AlertDestination {
		return db.AlertDestination{ID: uuid.New(), Kind: KindSlack, Name: "team", UrlHost: "hooks.slack.com", Events: eventNames(allEvents), SpikeThreshold: 10, SpikeWindowMinutes: 60}
	}
	for name, in := range map[string]Input{
		"unknown kind":         {Kind: ptr("email")},
		"http address":         {URL: ptr("http://example.com/hook")},
		"private address":      {URL: ptr("https://192.168.0.10/hook")},
		"metadata address":     {URL: ptr("https://169.254.169.254/")},
		"name too long":        {Name: ptr(strings.Repeat("n", maxNameLen+1))},
		"unknown event":        {Events: ptr([]string{"new_issue", "deploy"})},
		"no event":             {Events: ptr([]string{})},
		"threshold of zero":    {SpikeThreshold: ptr(0)},
		"threshold too high":   {SpikeThreshold: ptr(maxSpikeThreshold + 1)},
		"window of zero":       {SpikeWindowMinutes: ptr(0)},
		"window over one week": {SpikeWindowMinutes: ptr(maxSpikeWindowMinutes + 1)},
	} {
		row := valid()
		err := s.apply(&row, in)
		if kind, _ := apperr.Classify(err); err == nil || kind != apperr.KindInvalid {
			t.Errorf("%s: err = %v, want an invalid-input error", name, err)
		}
	}

	row := valid()
	const address = "https://hooks.slack.com/services/T0/B0/s3cr3t"
	err := s.apply(&row, Input{
		Kind: ptr(KindTeams), URL: ptr("  " + address + " "), Name: ptr(" "),
		Events: ptr([]string{"spike", "new_issue", "spike"}), SpikeThreshold: ptr(3), SpikeWindowMinutes: ptr(5), Enabled: ptr(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	if row.Kind != KindTeams || row.Name != "hooks.slack.com" || row.UrlHost != "hooks.slack.com" ||
		strings.Join(row.Events, ",") != "new_issue,spike" || row.SpikeThreshold != 3 || row.SpikeWindowMinutes != 5 || row.Enabled {
		t.Errorf("row = %+v", row)
	}
	if bytes.Contains(row.UrlCiphertext, []byte("s3cr3t")) {
		t.Error("the address is stored in clear")
	}
	if plain, err := s.cipher.Open(row.UrlCiphertext, row.ID[:]); err != nil || string(plain) != address {
		t.Errorf("stored address = %q, %v", plain, err)
	}
	// Bound to its row: copied to another destination, it does not open.
	other := uuid.New()
	if _, err := s.cipher.Open(row.UrlCiphertext, other[:]); err == nil {
		t.Error("the address opened under another destination's ID")
	}
}

// receiver is a web address that keeps what it was sent.
type receiver struct {
	*httptest.Server
	mu     sync.Mutex
	bodies []string
	status int
}

func newReceiver(t *testing.T) *receiver {
	t.Helper()
	rc := &receiver{status: http.StatusOK}
	rc.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rc.mu.Lock()
		defer rc.mu.Unlock()
		rc.bodies = append(rc.bodies, string(b))
		w.WriteHeader(rc.status)
	}))
	t.Cleanup(rc.Close)
	return rc
}

// take returns what was received since the last call.
func (rc *receiver) take() []string {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	out := rc.bodies
	rc.bodies = nil
	return out
}

type tokenVerifier struct{ owner uuid.UUID }

func (v tokenVerifier) Verify(string) (uuid.UUID, error) { return v.owner, nil }

// This test needs a migrated database: a container, or the one in
// SEISMO_TEST_DATABASE_URL. It runs the service and its routes against the
// real queries, and sends the alerts to a local HTTP server.
func TestServiceOnPostgres(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	q := db.New(pool)

	newOwner := func() db.Owner {
		o, err := q.CreateOwner(ctx, db.CreateOwnerParams{
			Email: fmt.Sprintf("alert-%d@example.com", time.Now().UnixNano()), PasswordHash: "x", Name: "test",
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := pool.Exec(ctx, "DELETE FROM owners WHERE id = $1", o.ID); err != nil {
				t.Error(err)
			}
		})
		return o
	}
	owner, stranger := newOwner(), newOwner()
	project, err := q.CreateProject(ctx, db.CreateProjectParams{OwnerID: owner.ID, Name: "Shop", Slug: fmt.Sprintf("shop-%d", time.Now().UnixNano())})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := q.LinkProjectRepository(ctx, db.LinkProjectRepositoryParams{ProjectID: project.ID, Tracker: db.TrackerGithub, Repository: "octo-org/shop", IsDefault: true})
	if err != nil {
		t.Fatal(err)
	}
	app, err := q.CreateApp(ctx, db.CreateAppParams{OwnerID: owner.ID, Name: "Shop iOS", Platform: db.AppPlatformIos, BundleID: "com.example.shop"})
	if err != nil {
		t.Fatal(err)
	}
	iss, err := q.CreateIssue(ctx, db.CreateIssueParams{
		ProjectRepositoryID: repo.ID, AppID: &app.ID, ExternalID: "octo-org/shop#7",
		Url: "https://github.com/octo-org/shop/issues/7", Title: "Crash in checkout", Fingerprint: ptr("v2:abc"),
	})
	if err != nil {
		t.Fatal(err)
	}
	// report adds one report of the issue, received `ago` before now.
	report := func(ago time.Duration) {
		t.Helper()
		r, err := q.InsertReport(ctx, db.InsertReportParams{
			AppID: app.ID, ReportID: uuid.New(), InstallationID: uuid.New(), SessionID: "s", Trigger: "crash",
			OccurredAt: time.Now().Add(-ago), Payload: []byte(`{}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, "UPDATE reports SET received_at = now() - make_interval(secs => $2) WHERE id = $1", r.ID, ago.Seconds()); err != nil {
			t.Fatal(err)
		}
		if err := q.CreateReportDelivery(ctx, db.CreateReportDeliveryParams{ReportID: r.ID, ProjectRepositoryID: repo.ID, IssueID: &iss.ID, Url: iss.Url}); err != nil {
			t.Fatal(err)
		}
	}

	rc := newReceiver(t)
	svc := NewService(pool, q, testCipher(t), NewSender(true), nil)
	settle := func() {
		t.Helper()
		waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		svc.Wait(waitCtx)
	}

	router := chi.NewRouter()
	NewHandler(svc, httpx.NewAuthMiddleware(tokenVerifier{owner: owner.ID})).Mount(router)
	call := func(method, path, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer t")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	base := "/projects/" + project.ID.String() + "/alerts"
	address := rc.URL + "/hook/s3cr3t-token"

	var slack Destination
	t.Run("create keeps the address secret", func(t *testing.T) {
		code, body := call(http.MethodPost, base, fmt.Sprintf(`{"kind":"slack","name":"mobile team","url":%q,"spike_threshold":2,"spike_window_minutes":30}`, address))
		if code != http.StatusCreated {
			t.Fatalf("status %d: %s", code, body)
		}
		if strings.Contains(body, "s3cr3t-token") || strings.Contains(body, "/hook") {
			t.Errorf("the answer shows the address: %s", body)
		}
		if err := json.Unmarshal([]byte(body), &slack); err != nil {
			t.Fatal(err)
		}
		if slack.Kind != KindSlack || slack.Name != "mobile team" || slack.URLHost != strings.TrimPrefix(rc.URL, "http://") ||
			strings.Join(slack.Events, ",") != "new_issue,regression,spike" || slack.SpikeThreshold != 2 || slack.SpikeWindowMinutes != 30 || !slack.Enabled {
			t.Errorf("destination = %+v", slack)
		}
		var stored []byte
		if err := pool.QueryRow(ctx, "SELECT url_ciphertext FROM alert_destinations WHERE id = $1", slack.ID).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(stored, []byte("s3cr3t-token")) {
			t.Error("the address is stored in clear")
		}

		code, body = call(http.MethodGet, base, "")
		if code != http.StatusOK || strings.Contains(body, "s3cr3t-token") || !strings.Contains(body, slack.ID.String()) {
			t.Errorf("list: status %d: %s", code, body)
		}
	})

	t.Run("invalid input and other owners are refused", func(t *testing.T) {
		for _, body := range []string{`{"kind":"slack"}`, `{"kind":"email","url":"https://example.com"}`, `{"kind":"slack","url":"ftp://example.com"}`, `{"kind":"slack","url":"https://example.com","secret":"x"}`} {
			if code, out := call(http.MethodPost, base, body); code != http.StatusUnprocessableEntity {
				t.Errorf("POST %s: status %d: %s", body, code, out)
			}
		}
		if _, err := svc.List(ctx, stranger.ID, project.ID); !isNotFound(err) {
			t.Errorf("List as another owner: %v, want not found", err)
		}
		if _, err := svc.Update(ctx, stranger.ID, project.ID, slack.ID, Input{Enabled: ptr(false)}); !isNotFound(err) {
			t.Errorf("Update as another owner: %v, want not found", err)
		}
		if err := svc.Test(ctx, stranger.ID, project.ID, slack.ID); !isNotFound(err) {
			t.Errorf("Test as another owner: %v, want not found", err)
		}
		if err := svc.Delete(ctx, stranger.ID, project.ID, slack.ID); !isNotFound(err) {
			t.Errorf("Delete as another owner: %v, want not found", err)
		}
		if code, _ := call(http.MethodPatch, base+"/"+uuid.NewString(), `{"enabled":false}`); code != http.StatusNotFound {
			t.Errorf("PATCH of an unknown destination: status %d", code)
		}
	})

	t.Run("test alert", func(t *testing.T) {
		code, body := call(http.MethodPost, base+"/"+slack.ID.String()+"/test", "")
		got := rc.take()
		if code != http.StatusNoContent || len(got) != 1 || !strings.Contains(got[0], "Test alert (New issue)") || !strings.Contains(got[0], "Shop") {
			t.Errorf("status %d %s, received %v", code, body, got)
		}

		rc.status = http.StatusGone
		code, body = call(http.MethodPost, base+"/"+slack.ID.String()+"/test", "")
		rc.status = http.StatusOK
		rc.take()
		if code != http.StatusBadGateway || !strings.Contains(body, "answered 410") || strings.Contains(body, "s3cr3t-token") {
			t.Errorf("refused test alert: status %d: %s", code, body)
		}
	})

	t.Run("new issue", func(t *testing.T) {
		svc.NewIssue(ctx, iss.ID)
		settle()
		got := rc.take()
		want := "*New issue*\nShop · Shop iOS · octo-org/shop\n<https://github.com/octo-org/shop/issues/7|Crash in checkout>"
		var msg map[string]string
		if len(got) == 1 {
			_ = json.Unmarshal([]byte(got[0]), &msg)
		}
		if len(got) != 1 || len(msg) != 1 || msg["text"] != want {
			t.Errorf("received %v\nwant the text %q", got, want)
		}
	})

	t.Run("regression entry point", func(t *testing.T) {
		svc.Regression(ctx, iss.ID)
		settle()
		if got := rc.take(); len(got) != 1 || !strings.Contains(got[0], "*Regression*") {
			t.Errorf("received %v", got)
		}
	})

	t.Run("one alert per spike", func(t *testing.T) {
		// Threshold 2 in 30 minutes. Two old reports don't count.
		report(45 * time.Minute)
		report(40 * time.Minute)
		report(time.Minute)
		report(0)
		svc.Occurrence(ctx, iss.ID)
		settle()
		if got := rc.take(); len(got) != 0 {
			t.Fatalf("2 reports in the window, not more than 2: received %v", got)
		}

		report(0)
		svc.Occurrence(ctx, iss.ID)
		settle()
		got := rc.take()
		if len(got) != 1 || !strings.Contains(got[0], "*Spike: 3 reports in 30 minutes*") {
			t.Fatalf("third report: received %v, want one spike alert", got)
		}

		// More reports of the same spike, several at once: no new alert.
		for range 5 {
			report(0)
			svc.Occurrence(ctx, iss.ID)
		}
		settle()
		if got := rc.take(); len(got) != 0 {
			t.Errorf("the same spike alerted again: %v", got)
		}

		// Still over the threshold once the window has passed: told again,
		// once, even when several workers notice at the same moment.
		if _, err := pool.Exec(ctx, "UPDATE alert_spikes SET alerted_at = now() - interval '31 minutes' WHERE alert_destination_id = $1", slack.ID); err != nil {
			t.Fatal(err)
		}
		report(0)
		for range 5 {
			svc.Occurrence(ctx, iss.ID)
		}
		settle()
		if got := rc.take(); len(got) != 1 || !strings.Contains(got[0], "Spike: 9 reports") {
			t.Errorf("after the window: received %v, want one spike alert", got)
		}
	})

	t.Run("each destination has its own events and threshold", func(t *testing.T) {
		code, body := call(http.MethodPost, base, fmt.Sprintf(`{"kind":"webhook","url":%q,"events":["spike"],"spike_threshold":5}`, rc.URL+"/generic"))
		if code != http.StatusCreated {
			t.Fatalf("status %d: %s", code, body)
		}
		var generic Destination
		_ = json.Unmarshal([]byte(body), &generic)

		// Only the first destination wants new issues.
		svc.NewIssue(ctx, iss.ID)
		settle()
		if got := rc.take(); len(got) != 1 || !strings.Contains(got[0], "*New issue*") {
			t.Errorf("new issue: received %v, want the Slack message only", got)
		}

		// 11 reports in the last hour is over the new destination's 5; the
		// first one was already told about this spike.
		svc.Occurrence(ctx, iss.ID)
		settle()
		got := rc.take()
		if len(got) != 1 || !strings.Contains(got[0], `"event":"spike"`) || !strings.Contains(got[0], `"spike":{"reports":11,"threshold":5,"window_minutes":60}`) {
			t.Errorf("spike: received %v, want the webhook body only", got)
		}

		if code, body := call(http.MethodDelete, base+"/"+generic.ID.String(), ""); code != http.StatusNoContent {
			t.Errorf("delete: status %d: %s", code, body)
		}
		if code, _ := call(http.MethodDelete, base+"/"+generic.ID.String(), ""); code != http.StatusNotFound {
			t.Errorf("second delete: status %d, want 404", code)
		}
	})

	t.Run("update", func(t *testing.T) {
		code, body := call(http.MethodPatch, base+"/"+slack.ID.String(), `{"kind":"teams","events":["regression"]}`)
		if code != http.StatusOK || !strings.Contains(body, `"kind":"teams"`) || !strings.Contains(body, `"events":["regression"]`) || !strings.Contains(body, `"name":"mobile team"`) {
			t.Fatalf("status %d: %s", code, body)
		}
		// The address was left as it was, and still opens.
		svc.NewIssue(ctx, iss.ID)
		svc.Regression(ctx, iss.ID)
		settle()
		if got := rc.take(); len(got) != 1 || !strings.Contains(got[0], "AdaptiveCard") || !strings.Contains(got[0], "Regression") {
			t.Errorf("received %v, want one Teams card for the regression", got)
		}

		if code, body := call(http.MethodPatch, base+"/"+slack.ID.String(), `{"enabled":false}`); code != http.StatusOK {
			t.Fatalf("status %d: %s", code, body)
		}
		svc.Regression(ctx, iss.ID)
		settle()
		if got := rc.take(); len(got) != 0 {
			t.Errorf("a disabled destination received %v", got)
		}
	})

	t.Run("at most ten destinations", func(t *testing.T) {
		in := Input{Kind: ptr(KindWebhook), URL: ptr("https://example.com/hook")}
		for i := 2; i < maxDestinations; i++ {
			if _, err := svc.Create(ctx, owner.ID, project.ID, in); err != nil {
				t.Fatalf("destination %d: %v", i, err)
			}
		}

		// One place left and several requests at the same moment: one gets
		// it, the others are refused.
		const requests = 8
		errs := make([]error, requests)
		var wg sync.WaitGroup
		for i := range requests {
			wg.Go(func() { _, errs[i] = svc.Create(ctx, owner.ID, project.ID, in) })
		}
		wg.Wait()
		created := 0
		for _, err := range errs {
			if err == nil {
				created++
			} else if kind, _ := apperr.Classify(err); kind != apperr.KindInvalid {
				t.Errorf("refused with %v, want an invalid-input error", err)
			}
		}
		if created != 1 {
			t.Errorf("%d requests were accepted, want 1", created)
		}
		if rows, err := q.ListAlertDestinations(ctx, project.ID); err != nil || len(rows) != maxDestinations {
			t.Errorf("the project has %d destinations, %v, want %d", len(rows), err, maxDestinations)
		}

		if code, _ := call(http.MethodPost, base, `{"kind":"webhook","url":"https://example.com/hook"}`); code != http.StatusUnprocessableEntity {
			t.Errorf("one too many: status %d, want 422", code)
		}
	})

	t.Run("destinations go away with the project", func(t *testing.T) {
		if _, err := pool.Exec(ctx, "DELETE FROM projects WHERE id = $1", project.ID); err != nil {
			t.Fatal(err)
		}
		var left int
		if err := pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM alert_destinations WHERE project_id = $1) + (SELECT count(*) FROM alert_spikes WHERE issue_id = $2)", project.ID, iss.ID).Scan(&left); err != nil {
			t.Fatal(err)
		}
		if left != 0 {
			t.Errorf("%d rows left after the project was deleted", left)
		}
	})
}

func isNotFound(err error) bool {
	kind, _ := apperr.Classify(err)
	return err != nil && kind == apperr.KindNotFound
}
