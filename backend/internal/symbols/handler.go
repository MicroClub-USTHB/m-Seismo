package symbols

import (
	"errors"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/apperr"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/config"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/httpx"
)

// formOverhead is room for the form's other fields and its boundaries, on
// top of the file itself.
const formOverhead = 1 << 20

// Handler serves the debug files of an app.
type Handler struct {
	svc      *Service
	require  httpx.AuthMiddleware
	maxBytes int64
}

// NewHandler creates the handler.
func NewHandler(svc *Service, require httpx.AuthMiddleware, cfg *config.Config) *Handler {
	return &Handler{svc: svc, require: require, maxBytes: int64(cfg.Symbols.MaxUploadMB) << 20}
}

// Mount registers the routes under /apps/{appID}/symbols.
func (h *Handler) Mount(r chi.Router) {
	r.With(h.require).Route("/apps/{appID}/symbols", func(r chi.Router) {
		r.Get("/", h.list)
		r.Post("/", h.upload)
		r.Delete("/{symbolFileID}", h.delete)
	})
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	appID, err := httpx.UUIDParam(r, "appID")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	files, err := h.svc.List(r.Context(), httpx.OwnerID(r.Context()), appID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, files)
}

// upload takes a multipart form: kind, version, an optional build, and the
// file itself.
func (h *Handler) upload(w http.ResponseWriter, r *http.Request) {
	appID, err := httpx.UUIDParam(r, "appID")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, h.maxBytes+formOverhead)
	// The file is read into memory just below, so the form keeps none of it
	// there itself.
	if err := r.ParseMultipartForm(formOverhead); err != nil { // #nosec G120 -- the body is capped just above
		httpx.Error(w, r, uploadError(err))
		return
	}
	defer func() { _ = r.MultipartForm.RemoveAll() }()

	file, header, err := r.FormFile("file")
	if err != nil {
		httpx.Error(w, r, apperr.Invalid("the form needs a file field"))
		return
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(file)
	if err != nil {
		httpx.Error(w, r, uploadError(err))
		return
	}

	out, err := h.svc.Upload(r.Context(), httpx.OwnerID(r.Context()), appID, Upload{
		Kind:    Kind(r.FormValue("kind")),
		Version: r.FormValue("version"),
		Build:   r.FormValue("build"),
		Name:    header.Filename,
		Data:    data,
	})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, out)
}

func uploadError(err error) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return apperr.Invalid("the file is too large")
	}
	return apperr.Invalid("the request is not a valid multipart form")
}

func (h *Handler) delete(w http.ResponseWriter, r *http.Request) {
	appID, err := httpx.UUIDParam(r, "appID")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	id, err := httpx.UUIDParam(r, "symbolFileID")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := h.svc.Delete(r.Context(), httpx.OwnerID(r.Context()), appID, id); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.NoContent(w)
}
