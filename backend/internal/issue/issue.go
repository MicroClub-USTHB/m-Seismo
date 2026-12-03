// Package issue opens, updates and closes issues on an external tracker on
// behalf of m-Seismo (PRD section 12).
//
// This package holds the Opener interface, the types it speaks in, and the
// Service that opens issues for apps. Each tracker gets its own provider
// subpackage, which implements Opener next to the tracker's connect flow:
//
//	internal/provider/github/     - GitHub App installations
//	internal/provider/gitlab/     - GitLab, per-app OAuth tokens
//	internal/provider/bitbucket/  - Bitbucket Cloud, per-app OAuth tokens
//
// Nothing outside those subpackages should import a vendor's API client
// directly. Domain code (dedup, routing, ...) depends only on Opener and
// OpenerSource, so adding or swapping a tracker never touches code outside
// its own subpackage.
package issue

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/db"
)

// Connection is one of an app's tracker connections: the credentials an
// issue is opened with (for GitHub, an App installation). Providers receive
// the whole value so trackers that store per-connection secrets (GitLab,
// Bitbucket OAuth tokens) can look them up by ID.
type Connection struct {
	ID uuid.UUID
	// AppID is the app the connection belongs to. GitLab and Bitbucket use
	// it to look up that app's own OAuth application (client ID and
	// secret), since each app brings its own instead of sharing one
	// configured for the whole deployment.
	AppID   uuid.UUID
	Tracker db.Tracker
	// ExternalID is the tracker's identifier for the connection (GitHub: the
	// installation ID).
	ExternalID string
	// AccountLogin is the tracker account the connection grants access to.
	AccountLogin string
}

// ConnectionFromRow converts a provider_connections row.
func ConnectionFromRow(c db.ProviderConnection) Connection {
	return Connection{ID: c.ID, AppID: c.AppID, Tracker: c.Tracker, ExternalID: c.ExternalID, AccountLogin: c.AccountLogin}
}

// RateLimitError is returned by an Opener when the tracker refused the
// request because of a rate limit and waiting was not possible within the
// configured bounds. The request was not processed, so it is safe to retry
// after Wait. Implements apperr.RetryAfterer.
type RateLimitError struct {
	Tracker string
	// Wait is how long until the tracker is expected to accept requests.
	Wait time.Duration
	// Secondary is true for GitHub-style secondary (abuse) limits, false for
	// the primary hourly quota.
	Secondary bool
	Err       error
}

func (e *RateLimitError) Error() string {
	kind := "primary"
	if e.Secondary {
		kind = "secondary"
	}
	return fmt.Sprintf("%s %s rate limit: retry after %s: %v", e.Tracker, kind, e.Wait.Round(time.Second), e.Err)
}

func (e *RateLimitError) Unwrap() error { return e.Err }

// RetryAfter returns Wait.
func (e *RateLimitError) RetryAfter() time.Duration { return e.Wait }

// Ref identifies an issue that was opened on a tracker.
type Ref struct {
	// ID is the tracker-native identifier (e.g. GitHub issue number).
	ID string
	// URL is the tracker's web URL for the issue.
	URL string
}

// Issue is everything needed to open a new issue, independent of which
// tracker receives it (FR-47).
type Issue struct {
	Repository string
	Title      string
	Body       string
	Labels     []string
	Assignees  []string
	Milestone  string
}

// Opener opens and manages issues on a tracker. Implementations live one
// per tracker (github, gitlab, bitbucket, ...).
type Opener interface {
	// Open creates a new issue and returns its tracker reference.
	Open(ctx context.Context, issue Issue) (Ref, error)

	// Comment adds a comment to an existing issue, used when a new report
	// matches an already-open issue (FR-55).
	Comment(ctx context.Context, ref Ref, body string) error

	// IsOpen reports whether the issue is still open, used for two-way
	// status sync (FR-51) and regression detection (FR-57).
	IsOpen(ctx context.Context, ref Ref) (bool, error)

	// Reopen reopens a closed issue and adds labels to it, used when its
	// bug comes back in a newer build (FR-57). Trackers without labels
	// ignore them.
	Reopen(ctx context.Context, ref Ref, labels []string) error
}
