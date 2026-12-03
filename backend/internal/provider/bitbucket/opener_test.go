package bitbucket

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/issue"
)

func TestReopen(t *testing.T) {
	var gotMethod, gotPath string
	var body map[string]any
	p, c := newTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.EscapedPath()
		body = nil
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 5, "state": "open"})
	})
	op, err := p.Opener(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}

	// Bitbucket issues have no labels: only the state is sent.
	if err := op.Reopen(context.Background(), issue.Ref{ID: "team/app#5"}, []string{"regression"}); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPut || gotPath != "/repositories/team/app/issues/5" {
		t.Errorf("request = %s %s", gotMethod, gotPath)
	}
	if len(body) != 1 || body["state"] != "open" {
		t.Errorf("body = %v", body)
	}

	if err := op.Reopen(context.Background(), issue.Ref{ID: "garbage"}, nil); err == nil {
		t.Error("malformed ref accepted")
	}
}
