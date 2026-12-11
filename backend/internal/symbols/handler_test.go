package symbols

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/apperr"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/config"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/httpx"
)

type tokenVerifier struct{ owner uuid.UUID }

func (v tokenVerifier) Verify(token string) (uuid.UUID, error) {
	if token != "valid-token" {
		return uuid.Nil, apperr.Unauthorized("invalid token")
	}
	return v.owner, nil
}

// newTestRouter serves the routes for one owner with one app. maxUploadMB
// is the upload limit.
func newTestRouter(t *testing.T, maxUploadMB int) (http.Handler, uuid.UUID) {
	t.Helper()
	svc, _, owner, app := newTestService(t)
	h := NewHandler(svc, httpx.NewAuthMiddleware(tokenVerifier{owner: owner}), &config.Config{Symbols: config.SymbolsConfig{MaxUploadMB: maxUploadMB}})
	r := chi.NewRouter()
	r.Route("/api/v1", h.Mount)
	return r, app
}

// uploadRequest builds the multipart form an upload is. A nil file leaves
// the file field out.
func uploadRequest(t *testing.T, app uuid.UUID, fields map[string]string, file []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for k, v := range fields {
		if err := form.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if file != nil {
		w, err := form.CreateFormFile("file", "mapping.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(file); err != nil {
			t.Fatal(err)
		}
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/apps/%s/symbols/", app), &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Authorization", "Bearer valid-token")
	return req
}

func do(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func authed(method, url string) *http.Request {
	req := httptest.NewRequest(method, url, nil)
	req.Header.Set("Authorization", "Bearer valid-token")
	return req
}

func TestHandlerNeedsAToken(t *testing.T) {
	h, app := newTestRouter(t, 1)
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/apps/%s/symbols/", app), nil)
	if rec := do(h, req); rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
}

func TestHandlerUploadListDelete(t *testing.T) {
	h, app := newTestRouter(t, 1)
	url := fmt.Sprintf("/api/v1/apps/%s/symbols/", app)

	rec := do(h, uploadRequest(t, app, map[string]string{"kind": "proguard", "version": "2.4.0", "build": "412"}, []byte(testMapping)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload status = %d, body %s", rec.Code, rec.Body)
	}
	var created File
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Kind != KindProguard || created.Version != "2.4.0" || created.Build != "412" || created.Name != "mapping.txt" {
		t.Errorf("created = %+v", created)
	}
	if strings.Contains(rec.Body.String(), "com.example") {
		t.Error("the response carries the file's content")
	}

	rec = do(h, authed(http.MethodGet, url))
	var files []File
	if err := json.Unmarshal(rec.Body.Bytes(), &files); err != nil || len(files) != 1 || files[0].ID != created.ID {
		t.Fatalf("list = %s (%v), want the uploaded file", rec.Body, err)
	}

	if rec := do(h, authed(http.MethodDelete, url+created.ID.String())); rec.Code != http.StatusNoContent {
		t.Errorf("delete status = %d, want 204", rec.Code)
	}
	if rec := do(h, authed(http.MethodDelete, url+created.ID.String())); rec.Code != http.StatusNotFound {
		t.Errorf("second delete status = %d, want 404", rec.Code)
	}
	if rec := do(h, authed(http.MethodGet, url)); strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Errorf("list after delete = %s, want []", rec.Body)
	}
}

func TestHandlerRefusesBadUploads(t *testing.T) {
	h, app := newTestRouter(t, 1)
	valid := map[string]string{"kind": "proguard", "version": "2.4.0"}

	tests := []struct {
		name   string
		fields map[string]string
		file   []byte
	}{
		{"no file", valid, nil},
		{"no version", map[string]string{"kind": "proguard"}, []byte(testMapping)},
		{"unknown kind", map[string]string{"kind": "sourcemap", "version": "2.4.0"}, []byte(testMapping)},
		{"not a mapping file", valid, []byte("hello")},
		{"larger than the limit", valid, bytes.Repeat([]byte("x"), 3<<20)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if rec := do(h, uploadRequest(t, app, tt.fields, tt.file)); rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("status = %d, body %s; want 400", rec.Code, rec.Body)
			}
		})
	}

	t.Run("not a form", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/apps/%s/symbols/", app), strings.NewReader(`{"kind":"proguard"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer valid-token")
		if rec := do(h, req); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("status = %d, want 422", rec.Code)
		}
	})

	t.Run("someone else's app", func(t *testing.T) {
		if rec := do(h, uploadRequest(t, uuid.New(), valid, []byte(testMapping))); rec.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", rec.Code)
		}
	})
}
