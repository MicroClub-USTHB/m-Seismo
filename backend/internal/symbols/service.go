// Package symbols turns the crash trace of a release build back into file
// names and line numbers (FR-45). The owner uploads the debug file of each
// build: the R8/ProGuard mapping file of an Android build, the dSYM of an
// iOS one. A report from that build then has its frames translated before
// the issue is written.
package symbols

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/apperr"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/db"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/ingest"
)

// Kind is what a debug file is.
type Kind string

const (
	// KindProguard is an R8 or ProGuard mapping file (mapping.txt).
	KindProguard Kind = "proguard"
	// KindDSYM is a zipped .dSYM bundle, or the DWARF file inside one.
	KindDSYM Kind = "dsym"
	// KindDart is the symbols file of an obfuscated Flutter build
	// (--split-debug-info), or a zip of the files of several processors.
	KindDart Kind = "dart"
)

// kindOf is the debug file a platform's crash traces need, "" when the
// platform's traces are readable as they are or can't be translated here.
func kindOf(platform string) Kind {
	switch platform {
	case "android":
		return KindProguard
	case "ios":
		return KindDSYM
	default:
		return ""
	}
}

const (
	maxVersionLen = 128
	maxNameLen    = 255
	// cacheSize is how many parsed files are kept. A crash usually comes in
	// bursts from the same few builds, and parsing a file again for each
	// report of a burst is the slow part.
	cacheSize = 4
)

// File describes an uploaded debug file.
type File struct {
	ID      uuid.UUID `json:"id"`
	Kind    Kind      `json:"kind"`
	Version string    `json:"version"`
	Build   string    `json:"build"`
	Name    string    `json:"name"`
	// Size is the size of the upload in bytes.
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"created_at"`
}

// Upload is a debug file to store for one build of an app.
type Upload struct {
	Kind    Kind
	Version string
	// Build is optional: without it the file is used for every build of
	// the version that has no file of its own.
	Build string
	Name  string
	Data  []byte
}

// Querier is the part of db.Querier the service uses.
type Querier interface {
	GetApp(ctx context.Context, arg db.GetAppParams) (db.App, error)
	UpsertAppSymbolFile(ctx context.Context, arg db.UpsertAppSymbolFileParams) (db.UpsertAppSymbolFileRow, error)
	ListAppSymbolFiles(ctx context.Context, appID uuid.UUID) ([]db.ListAppSymbolFilesRow, error)
	FindAppSymbolFile(ctx context.Context, arg db.FindAppSymbolFileParams) (db.FindAppSymbolFileRow, error)
	GetAppSymbolFileData(ctx context.Context, id uuid.UUID) ([]byte, error)
	DeleteAppSymbolFile(ctx context.Context, arg db.DeleteAppSymbolFileParams) (int64, error)
}

// Service stores debug files and translates crash traces with them.
type Service struct {
	q Querier

	mu    sync.Mutex
	cache []cached
}

// translator turns a stack trace into a readable one. changed is false when
// it could do nothing for any frame.
type translator interface {
	translate(c *ingest.Crash) (changed bool)
}

type cached struct {
	id        uuid.UUID
	createdAt time.Time
	t         translator
}

// NewService creates the service.
func NewService(q db.Querier) *Service {
	return &Service{q: q}
}

// Upload checks and stores a debug file, replacing the one already there
// for the same build. A file that can't be read is refused here, so the
// owner hears about it now and not when a crash comes in.
func (s *Service) Upload(ctx context.Context, ownerID, appID uuid.UUID, in Upload) (File, error) {
	in.Version, in.Build, in.Name = strings.TrimSpace(in.Version), strings.TrimSpace(in.Build), strings.TrimSpace(in.Name)
	switch {
	case in.Kind != KindProguard && in.Kind != KindDSYM && in.Kind != KindDart:
		return File{}, apperr.Invalid(fmt.Sprintf("kind must be %q, %q or %q", KindProguard, KindDSYM, KindDart))
	case in.Version == "" || len(in.Version) > maxVersionLen:
		return File{}, apperr.Invalid(fmt.Sprintf("version is required, at most %d characters", maxVersionLen))
	case len(in.Build) > maxVersionLen:
		return File{}, apperr.Invalid(fmt.Sprintf("build must be at most %d characters", maxVersionLen))
	case len(in.Data) == 0:
		return File{}, apperr.Invalid("the file is empty")
	}
	if in.Name == "" || len(in.Name) > maxNameLen {
		in.Name = string(in.Kind)
	}
	if err := s.requireApp(ctx, ownerID, appID); err != nil {
		return File{}, err
	}
	if _, err := parse(in.Kind, in.Data); err != nil {
		return File{}, apperr.Invalid(fmt.Sprintf("cannot read the file: %v", err))
	}

	packed, err := gzipped(in.Data)
	if err != nil {
		return File{}, fmt.Errorf("symbols: compress upload: %w", err)
	}
	row, err := s.q.UpsertAppSymbolFile(ctx, db.UpsertAppSymbolFileParams{
		AppID:   appID,
		Kind:    string(in.Kind),
		Version: in.Version,
		Build:   in.Build,
		Name:    in.Name,
		Size:    int64(len(in.Data)),
		Data:    packed,
	})
	if err != nil {
		return File{}, fmt.Errorf("symbols: store file: %w", err)
	}
	return File{
		ID: row.ID, Kind: Kind(row.Kind), Version: row.Version, Build: row.Build,
		Name: row.Name, Size: row.Size, CreatedAt: row.CreatedAt,
	}, nil
}

// List returns the debug files of an app, newest first.
func (s *Service) List(ctx context.Context, ownerID, appID uuid.UUID) ([]File, error) {
	if err := s.requireApp(ctx, ownerID, appID); err != nil {
		return nil, err
	}
	rows, err := s.q.ListAppSymbolFiles(ctx, appID)
	if err != nil {
		return nil, fmt.Errorf("symbols: list files: %w", err)
	}
	out := make([]File, 0, len(rows))
	for _, r := range rows {
		out = append(out, File{
			ID: r.ID, Kind: Kind(r.Kind), Version: r.Version, Build: r.Build,
			Name: r.Name, Size: r.Size, CreatedAt: r.CreatedAt,
		})
	}
	return out, nil
}

// Delete removes a debug file of an app.
func (s *Service) Delete(ctx context.Context, ownerID, appID, id uuid.UUID) error {
	if err := s.requireApp(ctx, ownerID, appID); err != nil {
		return err
	}
	n, err := s.q.DeleteAppSymbolFile(ctx, db.DeleteAppSymbolFileParams{ID: id, AppID: appID})
	if err != nil {
		return fmt.Errorf("symbols: delete file: %w", err)
	}
	if n == 0 {
		return apperr.NotFound(fmt.Sprintf("symbol file %s not found", id))
	}
	return nil
}

// Symbolicate rewrites the crash trace of a report in place when the app
// has a debug file for the report's build. It reports whether anything
// changed. A missing or unreadable file is never an error for the caller:
// the report then goes out with the trace it came with.
func (s *Service) Symbolicate(ctx context.Context, appID uuid.UUID, r *ingest.Report) bool {
	kind := kindOf(r.Platform)
	if r.Crash != nil && isObfuscatedDart(r.Crash.StackTrace) {
		// A Flutter app's Dart trace, on whatever platform it runs.
		kind = KindDart
	}
	if kind == "" || r.Crash == nil || len(r.Crash.StackTrace) == 0 || r.Release == nil {
		return false
	}

	found, err := s.q.FindAppSymbolFile(ctx, db.FindAppSymbolFileParams{
		AppID: appID, Kind: string(kind), Version: r.Release.Version, Build: r.Release.Build,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false
	}
	if err != nil {
		slog.WarnContext(ctx, "could not look for a symbol file", "app", appID, "err", err)
		return false
	}

	t, err := s.translator(ctx, kind, found.ID, found.CreatedAt)
	if err != nil {
		slog.WarnContext(ctx, "could not read a symbol file", "app", appID, "file", found.ID, "err", err)
		return false
	}
	return t.translate(r.Crash)
}

// translator returns the parsed file id, from the cache when it is there.
func (s *Service) translator(ctx context.Context, kind Kind, id uuid.UUID, createdAt time.Time) (translator, error) {
	s.mu.Lock()
	for _, c := range s.cache {
		if c.id == id && c.createdAt.Equal(createdAt) {
			s.mu.Unlock()
			return c.t, nil
		}
	}
	s.mu.Unlock()

	packed, err := s.q.GetAppSymbolFileData(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("load: %w", err)
	}
	data, err := gunzipped(packed)
	if err != nil {
		return nil, fmt.Errorf("decompress: %w", err)
	}
	t, err := parse(kind, data)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// Newest first; the oldest falls off the end.
	s.cache = append([]cached{{id: id, createdAt: createdAt, t: t}}, s.cache...)
	if len(s.cache) > cacheSize {
		s.cache = s.cache[:cacheSize]
	}
	return t, nil
}

func parse(kind Kind, data []byte) (translator, error) {
	switch kind {
	case KindProguard:
		m, err := parseMapping(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		return proguardTranslator{m}, nil
	case KindDSYM:
		images, err := openDSYM(data)
		if err != nil {
			return nil, err
		}
		return dsymTranslator{images}, nil
	case KindDart:
		images, err := openDart(data)
		if err != nil {
			return nil, err
		}
		return dartTranslator{images}, nil
	default:
		return nil, fmt.Errorf("unknown kind %q", kind)
	}
}

type proguardTranslator struct{ m *mapping }

func (t proguardTranslator) translate(c *ingest.Crash) bool {
	stack, changed := t.m.retrace(c.StackTrace)
	// The exception's own class is obfuscated like any other.
	if name, ok := t.m.retraceClass(c.Type); ok {
		c.Type, changed = name, true
	}
	if changed {
		c.StackTrace = stack
	}
	return changed
}

type dsymTranslator struct{ images []*debugImage }

func (t dsymTranslator) translate(c *ingest.Crash) bool {
	stack, changed := symbolicate(t.images, c.StackTrace)
	if changed {
		c.StackTrace = stack
	}
	return changed
}

func (s *Service) requireApp(ctx context.Context, ownerID, appID uuid.UUID) error {
	_, err := s.q.GetApp(ctx, db.GetAppParams{ID: appID, OwnerID: ownerID})
	if errors.Is(err, pgx.ErrNoRows) {
		return apperr.NotFound(fmt.Sprintf("app %s not found", appID))
	}
	return err
}

func gzipped(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func gunzipped(packed []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return nil, err
	}
	defer func() { _ = zr.Close() }()
	data, err := io.ReadAll(io.LimitReader(zr, maxDebugFileSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxDebugFileSize {
		return nil, errors.New("larger than the limit once unpacked")
	}
	return data, nil
}
