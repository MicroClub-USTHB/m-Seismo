package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/apperr"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/issue"
)

// fakeGitHub serves the handful of GitHub endpoints the provider calls,
// for both the web (OAuth) and API base URLs.
type fakeGitHub struct {
	mu             sync.Mutex
	createdBody    map[string]any
	comments       []string
	edits          []map[string]any
	addedLabels    []string
	milestoneCalls int
	slowAttempts   int
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/login/oauth/access_token":
		_ = r.ParseForm()
		if r.Form.Get("code") != "good-code" || r.Form.Get("client_secret") != "secret" {
			writeJSON(w, http.StatusOK, map[string]any{"error": "bad_verification_code"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"access_token": "user-token", "token_type": "bearer"})

	case r.Method == http.MethodGet && r.URL.Path == "/user/installations":
		if auth != "Bearer user-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"total_count": 1,
			"installations": []any{
				map[string]any{"id": 42, "account": map[string]any{"login": "octo-org", "type": "Organization"}},
			},
		})

	case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
		if !strings.HasPrefix(auth, "Bearer ") {
			http.Error(w, "missing app jwt", http.StatusUnauthorized)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"token":      "installation-token",
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})

	case auth != "token installation-token" && auth != "Bearer installation-token":
		http.Error(w, "unexpected auth "+auth+" for "+r.URL.Path, http.StatusUnauthorized)

	case r.Method == http.MethodGet && r.URL.Path == "/installation/repositories":
		writeJSON(w, http.StatusOK, map[string]any{
			"total_count": 1,
			"repositories": []any{
				map[string]any{"full_name": "octo-org/app", "private": true, "html_url": "https://github.test/octo-org/app"},
			},
		})

	case r.Method == http.MethodGet && r.URL.Path == "/repos/octo-org/app":
		writeJSON(w, http.StatusOK, map[string]any{"full_name": "octo-org/app"})

	case r.Method == http.MethodGet && r.URL.Path == "/repos/octo-org/app/milestones":
		f.mu.Lock()
		f.milestoneCalls++
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, []any{map[string]any{"number": 3, "title": "v1.0"}})

	// Secondary (abuse) limit on the first attempt only.
	case r.Method == http.MethodPost && r.URL.Path == "/repos/octo-org/slow/issues":
		f.mu.Lock()
		f.slowAttempts++
		attempt := f.slowAttempts
		f.mu.Unlock()
		if attempt == 1 {
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusForbidden, map[string]any{
				"message":           "You have exceeded a secondary rate limit.",
				"documentation_url": "https://docs.github.com/rest/overview/rate-limits-for-the-rest-api#about-secondary-rate-limits",
			})
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"number": 1, "html_url": "https://github.test/octo-org/slow/issues/1"})

	// Primary hourly quota exhausted.
	case r.Method == http.MethodPost && r.URL.Path == "/repos/octo-org/exhausted/issues":
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "API rate limit exceeded for installation."})

	case r.Method == http.MethodPost && r.URL.Path == "/repos/octo-org/app/issues":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.createdBody = body
		f.mu.Unlock()
		writeJSON(w, http.StatusCreated, map[string]any{"number": 7, "html_url": "https://github.test/octo-org/app/issues/7", "state": "open"})

	case r.Method == http.MethodPost && r.URL.Path == "/repos/octo-org/app/issues/7/comments":
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.comments = append(f.comments, string(b))
		f.mu.Unlock()
		writeJSON(w, http.StatusCreated, map[string]any{"id": 1})

	case r.Method == http.MethodPatch && r.URL.Path == "/repos/octo-org/app/issues/7":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.edits = append(f.edits, body)
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"number": 7, "state": "open"})

	case r.Method == http.MethodPost && r.URL.Path == "/repos/octo-org/app/issues/7/labels":
		var labels []string
		_ = json.NewDecoder(r.Body).Decode(&labels)
		f.mu.Lock()
		f.addedLabels = append(f.addedLabels, labels...)
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, []any{})

	case r.Method == http.MethodGet && r.URL.Path == "/repos/octo-org/app/issues/7":
		writeJSON(w, http.StatusOK, map[string]any{"number": 7, "state": "closed"})

	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func newTestProvider(t *testing.T, opts ...func(*Options)) (*Provider, *fakeGitHub) {
	t.Helper()
	fake := &fakeGitHub{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})

	o := Options{
		AppID:        1,
		AppSlug:      "m-seismo",
		ClientID:     "client",
		ClientSecret: "secret",
		PrivateKey:   keyPEM,
		APIURL:       srv.URL,
		WebURL:       srv.URL,
	}
	for _, f := range opts {
		f(&o)
	}
	p, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return p, fake
}

func TestInstallURL(t *testing.T) {
	p, _ := newTestProvider(t)
	got, err := p.InstallURL(context.Background(), uuid.New(), "a b")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(got, "/apps/m-seismo/installations/new?state=a+b") {
		t.Errorf("InstallURL = %s", got)
	}
}

func TestCompleteInstall(t *testing.T) {
	p, _ := newTestProvider(t)
	ctx := context.Background()
	appID := uuid.New()

	acct, err := p.CompleteInstall(ctx, appID, url.Values{"installation_id": {"42"}, "code": {"good-code"}, "setup_action": {"install"}})
	if err != nil {
		t.Fatal(err)
	}
	if acct.ExternalID != "42" || acct.Login != "octo-org" || acct.Type != "Organization" {
		t.Errorf("account = %+v", acct)
	}

	rejects := map[string]url.Values{
		"forged installation id": {"installation_id": {"99"}, "code": {"good-code"}},
		"bad code":               {"installation_id": {"42"}, "code": {"bad-code"}},
		"missing code":           {"installation_id": {"42"}},
		"missing installation":   {"code": {"good-code"}},
		"pending request":        {"setup_action": {"request"}},
	}
	for name, q := range rejects {
		t.Run(name, func(t *testing.T) {
			_, err := p.CompleteInstall(ctx, appID, q)
			if kind, _ := apperr.Classify(err); kind != apperr.KindInvalid {
				t.Errorf("err = %v, want an invalid-input error", err)
			}
		})
	}
}

func TestRepositories(t *testing.T) {
	p, _ := newTestProvider(t)
	ctx := context.Background()

	repos, err := p.ListRepositories(ctx, inst42)
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 1 || repos[0].FullName != "octo-org/app" || !repos[0].Private {
		t.Errorf("repos = %+v", repos)
	}

	if ok, err := p.HasRepository(ctx, inst42, "octo-org/app"); err != nil || !ok {
		t.Errorf("HasRepository(octo-org/app) = %v, %v", ok, err)
	}
	if ok, err := p.HasRepository(ctx, inst42, "octo-org/other"); err != nil || ok {
		t.Errorf("HasRepository(octo-org/other) = %v, %v", ok, err)
	}
	if _, err := p.HasRepository(ctx, inst42, "not-a-repo"); err == nil {
		t.Error("malformed repository accepted")
	}
}

// inst42 is the installation the fake GitHub knows, on octo-org.
var inst42 = issue.Connection{ExternalID: "42", AccountLogin: "octo-org"}

func TestCovers(t *testing.T) {
	p, _ := newTestProvider(t)

	cases := map[string]bool{
		"octo-org/app":   true,
		"Octo-Org/app":   true, // GitHub logins are case-insensitive
		"other-org/app":  false,
		"octo-org":       false,
		"octo-org/a/b":   false,
		"octo-orgx/app":  false,
		"/app":           false,
		"octo-org/":      false,
		"":               false,
		"octo-org/app/x": false,
	}
	for repo, want := range cases {
		if got := p.Covers(inst42, repo); got != want {
			t.Errorf("Covers(%q) = %v, want %v", repo, got, want)
		}
	}
}

func TestValidateRepository(t *testing.T) {
	p, _ := newTestProvider(t)
	if err := p.ValidateRepository("octo-org/app"); err != nil {
		t.Errorf("valid name rejected: %v", err)
	}
	for _, bad := range []string{"", "octo-org", "octo-org/", "/app", "a/b/c"} {
		if err := p.ValidateRepository(bad); err == nil {
			t.Errorf("ValidateRepository(%q) accepted", bad)
		}
	}
}

func TestOpener(t *testing.T) {
	p, fake := newTestProvider(t)
	ctx := context.Background()

	op, err := p.Opener(ctx, inst42)
	if err != nil {
		t.Fatal(err)
	}

	ref, err := op.Open(ctx, issue.Issue{
		Repository: "octo-org/app",
		Title:      "Crash on login",
		Body:       "details",
		Labels:     []string{"bug", "m-seismo"},
		Milestone:  "v1.0",
	})
	if err != nil {
		t.Fatal(err)
	}
	if ref.ID != "octo-org/app#7" || ref.URL != "https://github.test/octo-org/app/issues/7" {
		t.Errorf("ref = %+v", ref)
	}
	body := fake.createdBody
	if body["title"] != "Crash on login" || body["body"] != "details" || body["milestone"] != float64(3) {
		t.Errorf("create body = %v", body)
	}

	if err := op.Comment(ctx, ref, "seen again"); err != nil {
		t.Fatal(err)
	}
	if len(fake.comments) != 1 || !strings.Contains(fake.comments[0], "seen again") {
		t.Errorf("comments = %v", fake.comments)
	}

	open, err := op.IsOpen(ctx, ref)
	if err != nil || open {
		t.Errorf("IsOpen = %v, %v; want closed", open, err)
	}

	if _, err := op.IsOpen(ctx, issue.Ref{ID: "garbage"}); err == nil {
		t.Error("malformed ref accepted")
	}

	if err := op.Reopen(ctx, ref, []string{"regression", "release:1.4.0"}); err != nil {
		t.Fatal(err)
	}
	if len(fake.edits) != 1 || fake.edits[0]["state"] != "open" || fake.edits[0]["state_reason"] != "reopened" || fake.edits[0]["labels"] != nil {
		t.Errorf("reopen edit = %v; want state open, reason reopened, labels untouched", fake.edits)
	}
	if strings.Join(fake.addedLabels, ",") != "regression,release:1.4.0" {
		t.Errorf("added labels = %v", fake.addedLabels)
	}

	if err := op.Reopen(ctx, ref, nil); err != nil {
		t.Fatal(err)
	}
	if len(fake.edits) != 2 || len(fake.addedLabels) != 2 {
		t.Errorf("reopen without labels: edits %v, labels %v", fake.edits, fake.addedLabels)
	}
}
