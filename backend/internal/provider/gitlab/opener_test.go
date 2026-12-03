package gitlab

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/issue"
)

func TestReopen(t *testing.T) {
	var gotMethod, gotPath string
	var body map[string]string
	p, c := newTestProvider(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.EscapedPath()
		body = nil
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"iid": 3, "state": "opened"})
	})
	op, err := p.Opener(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}

	ref := issue.Ref{ID: "group/project#3"}
	if err := op.Reopen(context.Background(), ref, []string{"regression", "release:1.4.0"}); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPut || gotPath != "/projects/group%2Fproject/issues/3" {
		t.Errorf("request = %s %s", gotMethod, gotPath)
	}
	if body["state_event"] != "reopen" || body["add_labels"] != "regression,release:1.4.0" {
		t.Errorf("body = %v", body)
	}

	if err := op.Reopen(context.Background(), ref, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["add_labels"]; ok {
		t.Errorf("reopen without labels sent add_labels: %v", body)
	}

	if err := op.Reopen(context.Background(), issue.Ref{ID: "garbage"}, nil); err == nil {
		t.Error("malformed ref accepted")
	}
}
