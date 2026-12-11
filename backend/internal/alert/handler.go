package alert

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/fx"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/config"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/httpx"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/ratelimit"
)

// Module provides the alert destinations API and the Service the worker
// tells about issues.
var Module = fx.Module("alert",
	fx.Provide(
		func(cfg *config.Config) *Sender { return NewSender(cfg.Alerts.AllowInsecureURLs) },
		func(l *ratelimit.Limiter) Limiter { return l },
		NewService,
		httpx.AsRoutes(NewHandler),
	),
	// Lets the alerts being sent finish when the process stops.
	fx.Invoke(func(lc fx.Lifecycle, s *Service) { lc.Append(fx.StopHook(s.Wait)) }),
)

type Handler struct {
	svc     *Service
	require httpx.AuthMiddleware
}

func NewHandler(svc *Service, require httpx.AuthMiddleware) *Handler {
	return &Handler{svc: svc, require: require}
}

func (h *Handler) Mount(r chi.Router) {
	r.With(h.require).Route("/projects/{projectID}/alerts", func(r chi.Router) {
		r.Get("/", h.list)
		r.Post("/", h.create)
		r.Patch("/{alertID}", h.update)
		r.Delete("/{alertID}", h.delete)
		r.Post("/{alertID}/test", h.test)
	})
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	projectID, ok := uuidParam(w, r, "projectID")
	if !ok {
		return
	}
	out, err := h.svc.List(r.Context(), httpx.OwnerID(r.Context()), projectID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	projectID, ok := uuidParam(w, r, "projectID")
	if !ok {
		return
	}
	var in Input
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := h.svc.Create(r.Context(), httpx.OwnerID(r.Context()), projectID, in)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, out)
}

func (h *Handler) update(w http.ResponseWriter, r *http.Request) {
	projectID, alertID, ok := ids(w, r)
	if !ok {
		return
	}
	var in Input
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := h.svc.Update(r.Context(), httpx.OwnerID(r.Context()), projectID, alertID, in)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (h *Handler) delete(w http.ResponseWriter, r *http.Request) {
	projectID, alertID, ok := ids(w, r)
	if !ok {
		return
	}
	if err := h.svc.Delete(r.Context(), httpx.OwnerID(r.Context()), projectID, alertID); err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// test answers 204 when the destination accepted the test alert and 502,
// with the reason, when it did not.
func (h *Handler) test(w http.ResponseWriter, r *http.Request) {
	projectID, alertID, ok := ids(w, r)
	if !ok {
		return
	}
	err := h.svc.Test(r.Context(), httpx.OwnerID(r.Context()), projectID, alertID)
	var failed *DeliveryError
	switch {
	case errors.As(err, &failed):
		httpx.JSON(w, http.StatusBadGateway, map[string]string{"error": "the test alert was not delivered: " + failed.Error()})
	case err != nil:
		httpx.Error(w, r, err)
	default:
		httpx.NoContent(w)
	}
}

func ids(w http.ResponseWriter, r *http.Request) (projectID, alertID uuid.UUID, ok bool) {
	if projectID, ok = uuidParam(w, r, "projectID"); !ok {
		return
	}
	alertID, ok = uuidParam(w, r, "alertID")
	return
}

func uuidParam(w http.ResponseWriter, r *http.Request, name string) (uuid.UUID, bool) {
	id, err := httpx.UUIDParam(r, name)
	if err != nil {
		httpx.Error(w, r, err)
		return uuid.Nil, false
	}
	return id, true
}
