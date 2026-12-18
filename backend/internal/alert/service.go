// Package alert sends a project's alerts to Slack, Microsoft Teams or any
// web address: on a new issue, a regression and a spike (FR-64, FR-65).
package alert

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/apperr"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/db"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/ratelimit"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/secrets"
)

const (
	// maxDestinations per project bounds the requests one report can cause.
	maxDestinations = 10
	maxNameLen      = 100

	defaultSpikeThreshold     = 10
	defaultSpikeWindowMinutes = 60
	// maxSpikeWindowMinutes is one week.
	maxSpikeWindowMinutes = 7 * 24 * 60
	maxSpikeThreshold     = 100000

	// testsPerMinute throttles the test action per destination, so it
	// can't be used to flood somebody's address.
	testsPerMinute = 10
	// notifyTimeout bounds the work one event causes in the background:
	// maxDestinations requests of sendTimeout each, and the queries.
	notifyTimeout = time.Minute
)

// Destination is where a project sends alerts. The address itself is never
// returned, only its host.
type Destination struct {
	ID        uuid.UUID `json:"id"`
	ProjectID uuid.UUID `json:"project_id"`
	Kind      string    `json:"kind"`
	Name      string    `json:"name"`
	URLHost   string    `json:"url_host"`
	Events    []string  `json:"events"`
	// A spike is more than SpikeThreshold reports of one issue within
	// SpikeWindowMinutes.
	SpikeThreshold     int32     `json:"spike_threshold"`
	SpikeWindowMinutes int32     `json:"spike_window_minutes"`
	Enabled            bool      `json:"enabled"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

func toDestination(r db.AlertDestination) Destination {
	return Destination{
		ID:                 r.ID,
		ProjectID:          r.ProjectID,
		Kind:               r.Kind,
		Name:               r.Name,
		URLHost:            r.UrlHost,
		Events:             r.Events,
		SpikeThreshold:     r.SpikeThreshold,
		SpikeWindowMinutes: r.SpikeWindowMinutes,
		Enabled:            r.Enabled,
		CreatedAt:          r.CreatedAt,
		UpdatedAt:          r.UpdatedAt,
	}
}

// Input creates or changes a destination. A nil field takes its default
// when creating and is left as it is when changing. Kind and URL are
// required when creating.
type Input struct {
	Kind               *string   `json:"kind"`
	Name               *string   `json:"name"`
	URL                *string   `json:"url"`
	Events             *[]string `json:"events"`
	SpikeThreshold     *int      `json:"spike_threshold"`
	SpikeWindowMinutes *int      `json:"spike_window_minutes"`
	Enabled            *bool     `json:"enabled"`
}

// DeliveryError is a test alert the destination did not accept.
type DeliveryError struct{ Err error }

func (e *DeliveryError) Error() string { return e.Err.Error() }
func (e *DeliveryError) Unwrap() error { return e.Err }

// Limiter checks a rate limit. Implemented by *ratelimit.Limiter.
type Limiter interface {
	Allow(ctx context.Context, key string, limit ratelimit.Limit) (ratelimit.Result, error)
}

// Service manages the alert destinations of an owner's projects and sends
// their alerts.
type Service struct {
	// pool opens the transaction of Create.
	pool   *pgxpool.Pool
	q      db.Querier
	cipher *secrets.Cipher
	sender *Sender
	// limiter throttles Test; nil disables the throttle.
	limiter Limiter
	// sending counts the alerts being sent in the background.
	sending sync.WaitGroup
}

func NewService(pool *pgxpool.Pool, q db.Querier, cipher *secrets.Cipher, sender *Sender, limiter Limiter) *Service {
	return &Service{pool: pool, q: q, cipher: cipher, sender: sender, limiter: limiter}
}

// List returns the project's destinations, oldest first.
func (s *Service) List(ctx context.Context, ownerID, projectID uuid.UUID) ([]Destination, error) {
	if _, err := s.ownProject(ctx, ownerID, projectID); err != nil {
		return nil, err
	}
	rows, err := s.q.ListAlertDestinations(ctx, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]Destination, len(rows))
	for i, r := range rows {
		out[i] = toDestination(r)
	}
	return out, nil
}

func (s *Service) Create(ctx context.Context, ownerID, projectID uuid.UUID, in Input) (Destination, error) {
	if _, err := s.ownProject(ctx, ownerID, projectID); err != nil {
		return Destination{}, err
	}
	if in.Kind == nil || in.URL == nil {
		return Destination{}, apperr.Invalid("kind and url are required")
	}

	// The ID is chosen here because the sealed address is bound to it.
	row := db.AlertDestination{
		ID:                 uuid.New(),
		ProjectID:          projectID,
		Events:             eventNames(allEvents),
		SpikeThreshold:     defaultSpikeThreshold,
		SpikeWindowMinutes: defaultSpikeWindowMinutes,
		Enabled:            true,
	}
	if err := s.apply(&row, in); err != nil {
		return Destination{}, err
	}

	// The count and the insert share one transaction that holds the
	// project's lock, so requests arriving together cannot each see a free
	// place and take the project over maxDestinations.
	var created db.AlertDestination
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		if _, err := q.LockProjectAlertDestinations(ctx, projectID); err != nil {
			return err
		}
		existing, err := q.ListAlertDestinations(ctx, projectID)
		if err != nil {
			return err
		}
		if len(existing) >= maxDestinations {
			return apperr.Invalid(fmt.Sprintf("a project can have at most %d alert destinations", maxDestinations))
		}
		created, err = q.CreateAlertDestination(ctx, db.CreateAlertDestinationParams{
			ID:                 row.ID,
			ProjectID:          row.ProjectID,
			Kind:               row.Kind,
			Name:               row.Name,
			UrlCiphertext:      row.UrlCiphertext,
			UrlHost:            row.UrlHost,
			Events:             row.Events,
			SpikeThreshold:     row.SpikeThreshold,
			SpikeWindowMinutes: row.SpikeWindowMinutes,
			Enabled:            row.Enabled,
		})
		return err
	})
	if err != nil {
		return Destination{}, err
	}
	return toDestination(created), nil
}

// Update changes the fields of in that are set.
func (s *Service) Update(ctx context.Context, ownerID, projectID, id uuid.UUID, in Input) (Destination, error) {
	row, err := s.get(ctx, ownerID, projectID, id)
	if err != nil {
		return Destination{}, err
	}
	if err := s.apply(&row, in); err != nil {
		return Destination{}, err
	}
	updated, err := s.q.UpdateAlertDestination(ctx, db.UpdateAlertDestinationParams{
		ID:                 row.ID,
		ProjectID:          row.ProjectID,
		Kind:               row.Kind,
		Name:               row.Name,
		UrlCiphertext:      row.UrlCiphertext,
		UrlHost:            row.UrlHost,
		Events:             row.Events,
		SpikeThreshold:     row.SpikeThreshold,
		SpikeWindowMinutes: row.SpikeWindowMinutes,
		Enabled:            row.Enabled,
	})
	if err != nil {
		return Destination{}, notFound(err)
	}
	return toDestination(updated), nil
}

func (s *Service) Delete(ctx context.Context, ownerID, projectID, id uuid.UUID) error {
	if _, err := s.ownProject(ctx, ownerID, projectID); err != nil {
		return err
	}
	n, err := s.q.DeleteAlertDestination(ctx, db.DeleteAlertDestinationParams{ID: id, ProjectID: projectID})
	if err != nil {
		return err
	}
	if n == 0 {
		return apperr.NotFound("alert destination not found")
	}
	return nil
}

// Test sends a sample alert to the destination, enabled or not, and waits
// for the answer. A destination that does not accept it gives a
// *DeliveryError.
func (s *Service) Test(ctx context.Context, ownerID, projectID, id uuid.UUID) error {
	project, err := s.ownProject(ctx, ownerID, projectID)
	if err != nil {
		return err
	}
	row, err := s.q.GetAlertDestination(ctx, db.GetAlertDestinationParams{ID: id, ProjectID: projectID})
	if err != nil {
		return notFound(err)
	}
	if s.limiter != nil {
		res, err := s.limiter.Allow(ctx, "test_alert:"+id.String(), ratelimit.Limit{PerMinute: testsPerMinute, Burst: testsPerMinute})
		if err != nil {
			return err
		}
		if !res.Allowed {
			return apperr.RateLimited("too many test alerts for this destination; retry later", res.RetryAfter)
		}
	}
	err = s.send(ctx, row, Alert{
		Event:      EventNewIssue,
		Test:       true,
		ProjectID:  project.ID,
		Project:    project.Name,
		IssueTitle: "This is a test alert from m-Seismo. Nothing is wrong.",
		SentAt:     time.Now(),
	})
	if err != nil {
		return &DeliveryError{Err: err}
	}
	return nil
}

func (s *Service) get(ctx context.Context, ownerID, projectID, id uuid.UUID) (db.AlertDestination, error) {
	if _, err := s.ownProject(ctx, ownerID, projectID); err != nil {
		return db.AlertDestination{}, err
	}
	row, err := s.q.GetAlertDestination(ctx, db.GetAlertDestinationParams{ID: id, ProjectID: projectID})
	return row, notFound(err)
}

func (s *Service) ownProject(ctx context.Context, ownerID, projectID uuid.UUID) (db.Project, error) {
	p, err := s.q.GetProject(ctx, db.GetProjectParams{ID: projectID, OwnerID: ownerID})
	if kind, _ := apperr.Classify(err); err != nil && kind == apperr.KindNotFound {
		return p, apperr.NotFound("project not found")
	}
	return p, err
}

func notFound(err error) error {
	if kind, _ := apperr.Classify(err); err != nil && kind == apperr.KindNotFound {
		return apperr.NotFound("alert destination not found")
	}
	return err
}

// apply checks the fields of in that are set and writes them to row.
func (s *Service) apply(row *db.AlertDestination, in Input) error {
	if in.Kind != nil {
		if !slices.Contains([]string{KindSlack, KindTeams, KindWebhook}, *in.Kind) {
			return apperr.Invalid("kind must be slack, teams or webhook")
		}
		row.Kind = *in.Kind
	}
	if in.URL != nil {
		u, err := s.sender.Check(strings.TrimSpace(*in.URL))
		if err != nil {
			return err
		}
		sealed, err := s.cipher.Seal([]byte(u.String()), row.ID[:])
		if err != nil {
			return fmt.Errorf("alert: seal the address: %w", err)
		}
		row.UrlCiphertext, row.UrlHost = sealed, u.Host
	}
	if in.Name != nil {
		row.Name = strings.TrimSpace(*in.Name)
	}
	if row.Name == "" {
		row.Name = row.UrlHost
	}
	if utf8.RuneCountInString(row.Name) > maxNameLen {
		return apperr.Invalid(fmt.Sprintf("name must be at most %d characters", maxNameLen))
	}
	if in.Events != nil {
		events := make([]string, 0, len(allEvents))
		// Kept in a fixed order, without duplicates.
		for _, e := range eventNames(allEvents) {
			if slices.Contains(*in.Events, e) {
				events = append(events, e)
			}
		}
		for _, e := range *in.Events {
			if !slices.Contains(events, e) {
				return apperr.Invalid("events must be new_issue, regression or spike")
			}
		}
		if len(events) == 0 {
			return apperr.Invalid("events must name at least one event; disable the destination to stop its alerts")
		}
		row.Events = events
	}
	if in.SpikeThreshold != nil {
		if *in.SpikeThreshold < 1 || *in.SpikeThreshold > maxSpikeThreshold {
			return apperr.Invalid(fmt.Sprintf("spike_threshold must be between 1 and %d", maxSpikeThreshold))
		}
		row.SpikeThreshold = int32(*in.SpikeThreshold)
	}
	if in.SpikeWindowMinutes != nil {
		if *in.SpikeWindowMinutes < 1 || *in.SpikeWindowMinutes > maxSpikeWindowMinutes {
			return apperr.Invalid(fmt.Sprintf("spike_window_minutes must be between 1 and %d", maxSpikeWindowMinutes))
		}
		row.SpikeWindowMinutes = int32(*in.SpikeWindowMinutes)
	}
	if in.Enabled != nil {
		row.Enabled = *in.Enabled
	}
	return nil
}

func eventNames(events []Event) []string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = string(e)
	}
	return out
}

// send writes the alert in the destination's format and posts it.
func (s *Service) send(ctx context.Context, row db.AlertDestination, a Alert) error {
	address, err := s.cipher.Open(row.UrlCiphertext, row.ID[:])
	if err != nil {
		return fmt.Errorf("the stored address can't be read: %w", err)
	}
	body, err := encode(row.Kind, a)
	if err != nil {
		return err
	}
	return s.sender.Send(ctx, string(address), body)
}
