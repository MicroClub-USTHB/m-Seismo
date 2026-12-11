package symbols

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/apperr"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/db"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/ingest"
)

// fakeDB keeps symbol files in memory, with the rules of the real queries:
// one file per build, and a file without a build as the fallback.
type fakeDB struct {
	db.Querier
	apps  map[uuid.UUID]uuid.UUID // appID -> ownerID
	files []storedFile
	// loads counts how often a file's data was read.
	loads int
}

type storedFile struct {
	row  db.UpsertAppSymbolFileRow
	data []byte
}

func newFakeDB() *fakeDB {
	return &fakeDB{apps: map[uuid.UUID]uuid.UUID{}}
}

func (f *fakeDB) GetApp(_ context.Context, arg db.GetAppParams) (db.App, error) {
	if owner, ok := f.apps[arg.ID]; !ok || owner != arg.OwnerID {
		return db.App{}, pgx.ErrNoRows
	}
	return db.App{ID: arg.ID, OwnerID: arg.OwnerID}, nil
}

func (f *fakeDB) UpsertAppSymbolFile(_ context.Context, arg db.UpsertAppSymbolFileParams) (db.UpsertAppSymbolFileRow, error) {
	row := db.UpsertAppSymbolFileRow{
		ID: uuid.New(), AppID: arg.AppID, Kind: arg.Kind, Version: arg.Version, Build: arg.Build,
		Name: arg.Name, Size: arg.Size, CreatedAt: time.Now(),
	}
	for i, s := range f.files {
		if s.row.AppID == arg.AppID && s.row.Kind == arg.Kind && s.row.Version == arg.Version && s.row.Build == arg.Build {
			row.ID = s.row.ID
			row.CreatedAt = s.row.CreatedAt.Add(time.Second)
			f.files[i] = storedFile{row: row, data: arg.Data}
			return row, nil
		}
	}
	f.files = append(f.files, storedFile{row: row, data: arg.Data})
	return row, nil
}

func (f *fakeDB) ListAppSymbolFiles(_ context.Context, appID uuid.UUID) ([]db.ListAppSymbolFilesRow, error) {
	var out []db.ListAppSymbolFilesRow
	for _, s := range f.files {
		if s.row.AppID == appID {
			out = append(out, db.ListAppSymbolFilesRow(s.row))
		}
	}
	return out, nil
}

func (f *fakeDB) FindAppSymbolFile(_ context.Context, arg db.FindAppSymbolFileParams) (db.FindAppSymbolFileRow, error) {
	var fallback *storedFile
	for i, s := range f.files {
		if s.row.AppID != arg.AppID || s.row.Kind != arg.Kind || s.row.Version != arg.Version {
			continue
		}
		if s.row.Build == arg.Build {
			return db.FindAppSymbolFileRow{ID: s.row.ID, CreatedAt: s.row.CreatedAt}, nil
		}
		if s.row.Build == "" {
			fallback = &f.files[i]
		}
	}
	if fallback != nil {
		return db.FindAppSymbolFileRow{ID: fallback.row.ID, CreatedAt: fallback.row.CreatedAt}, nil
	}
	return db.FindAppSymbolFileRow{}, pgx.ErrNoRows
}

func (f *fakeDB) GetAppSymbolFileData(_ context.Context, id uuid.UUID) ([]byte, error) {
	for _, s := range f.files {
		if s.row.ID == id {
			f.loads++
			return s.data, nil
		}
	}
	return nil, pgx.ErrNoRows
}

func (f *fakeDB) DeleteAppSymbolFile(_ context.Context, arg db.DeleteAppSymbolFileParams) (int64, error) {
	for i, s := range f.files {
		if s.row.ID == arg.ID && s.row.AppID == arg.AppID {
			f.files = append(f.files[:i], f.files[i+1:]...)
			return 1, nil
		}
	}
	return 0, nil
}

func newTestService(t *testing.T) (*Service, *fakeDB, uuid.UUID, uuid.UUID) {
	t.Helper()
	fdb := newFakeDB()
	owner, app := uuid.New(), uuid.New()
	fdb.apps[app] = owner
	return NewService(fdb), fdb, owner, app
}

func androidCrash(version, build string) *ingest.Report {
	return &ingest.Report{
		Platform: "android",
		Release:  &ingest.Release{Version: version, Build: build},
		Crash: &ingest.Crash{
			Type:       "a.b.e",
			StackTrace: []string{"a.b.c.a(SourceFile:2)", "java.lang.Thread.run(Thread.java:1012)"},
		},
	}
}

func isKind(err error, kind apperr.Kind) bool {
	got, _ := apperr.Classify(err)
	return err != nil && got == kind
}

func TestUploadValidation(t *testing.T) {
	svc, fdb, owner, app := newTestService(t)
	ctx := context.Background()
	mapping := []byte(testMapping)

	tests := []struct {
		name string
		in   Upload
	}{
		{"unknown kind", Upload{Kind: "sourcemap", Version: "1.0", Data: mapping}},
		{"no version", Upload{Kind: KindProguard, Version: "  ", Data: mapping}},
		{"empty file", Upload{Kind: KindProguard, Version: "1.0"}},
		{"a file that isn't a mapping", Upload{Kind: KindProguard, Version: "1.0", Data: []byte("hello")}},
		{"a mapping sent as a dSYM", Upload{Kind: KindDSYM, Version: "1.0", Data: mapping}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := svc.Upload(ctx, owner, app, tt.in); !isKind(err, apperr.KindInvalid) {
				t.Errorf("Upload error = %v, want an invalid input error", err)
			}
		})
	}
	if len(fdb.files) != 0 {
		t.Errorf("%d files stored from refused uploads", len(fdb.files))
	}

	t.Run("someone else's app", func(t *testing.T) {
		_, err := svc.Upload(ctx, uuid.New(), app, Upload{Kind: KindProguard, Version: "1.0", Data: mapping})
		if !isKind(err, apperr.KindNotFound) {
			t.Errorf("Upload error = %v, want not found", err)
		}
	})
}

func TestUploadListDelete(t *testing.T) {
	svc, fdb, owner, app := newTestService(t)
	ctx := context.Background()

	first, err := svc.Upload(ctx, owner, app, Upload{Kind: KindProguard, Version: " 2.4.0 ", Build: "412", Name: "mapping.txt", Data: []byte(testMapping)})
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if first.Version != "2.4.0" || first.Build != "412" || first.Size != int64(len(testMapping)) {
		t.Errorf("stored file = %+v", first)
	}
	if got, err := gunzipped(fdb.files[0].data); err != nil || string(got) != testMapping {
		t.Errorf("stored data does not unpack to the upload: %v", err)
	}

	// The same build again replaces the file instead of adding one.
	again, err := svc.Upload(ctx, owner, app, Upload{Kind: KindProguard, Version: "2.4.0", Build: "412", Data: []byte(testMapping)})
	if err != nil {
		t.Fatalf("second Upload: %v", err)
	}
	files, err := svc.List(ctx, owner, app)
	if err != nil || len(files) != 1 || files[0].ID != again.ID {
		t.Fatalf("List = %+v, %v; want the one replaced file", files, err)
	}

	if err := svc.Delete(ctx, uuid.New(), app, again.ID); !isKind(err, apperr.KindNotFound) {
		t.Errorf("Delete by another owner = %v, want not found", err)
	}
	if err := svc.Delete(ctx, owner, app, again.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := svc.Delete(ctx, owner, app, again.ID); !isKind(err, apperr.KindNotFound) {
		t.Errorf("Delete of a deleted file = %v, want not found", err)
	}
}

func TestSymbolicateAndroid(t *testing.T) {
	svc, fdb, owner, app := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Upload(ctx, owner, app, Upload{Kind: KindProguard, Version: "2.4.0", Build: "412", Data: []byte(testMapping)}); err != nil {
		t.Fatal(err)
	}

	r := androidCrash("2.4.0", "412")
	if !svc.Symbolicate(ctx, app, r) {
		t.Fatal("Symbolicate changed nothing")
	}
	want := []string{
		"com.example.app.ProfileFragment.onResume(ProfileFragment.kt:89)",
		"java.lang.Thread.run(Thread.java:1012)",
	}
	if !reflect.DeepEqual(r.Crash.StackTrace, want) {
		t.Errorf("stack = %q, want %q", r.Crash.StackTrace, want)
	}
	if r.Crash.Type != "com.example.app.PaymentException" {
		t.Errorf("type = %q, want the real class", r.Crash.Type)
	}

	// A second report of the same build doesn't read the file again.
	svc.Symbolicate(ctx, app, androidCrash("2.4.0", "412"))
	if fdb.loads != 1 {
		t.Errorf("file loaded %d times for two reports, want 1", fdb.loads)
	}
}

func TestSymbolicateLeavesOtherReportsAlone(t *testing.T) {
	svc, _, owner, app := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Upload(ctx, owner, app, Upload{Kind: KindProguard, Version: "2.4.0", Build: "412", Data: []byte(testMapping)}); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		r    *ingest.Report
		app  uuid.UUID
	}{
		{"another build", androidCrash("2.4.0", "413"), app},
		{"another version", androidCrash("2.5.0", "412"), app},
		{"another app", androidCrash("2.4.0", "412"), uuid.New()},
		{"another platform", func() *ingest.Report { r := androidCrash("2.4.0", "412"); r.Platform = "web"; return r }(), app},
		{"no release", func() *ingest.Report { r := androidCrash("2.4.0", "412"); r.Release = nil; return r }(), app},
		{"no crash", &ingest.Report{Platform: "android", Release: &ingest.Release{Version: "2.4.0", Build: "412"}}, app},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var before []string
			if tt.r.Crash != nil {
				before = append(before, tt.r.Crash.StackTrace...)
			}
			if svc.Symbolicate(ctx, tt.app, tt.r) {
				t.Error("Symbolicate reported a change")
			}
			if tt.r.Crash != nil && !reflect.DeepEqual(tt.r.Crash.StackTrace, before) {
				t.Errorf("stack changed to %q", tt.r.Crash.StackTrace)
			}
		})
	}
}

func TestSymbolicateFallsBackToTheVersionFile(t *testing.T) {
	svc, _, owner, app := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Upload(ctx, owner, app, Upload{Kind: KindProguard, Version: "2.4.0", Data: []byte(testMapping)}); err != nil {
		t.Fatal(err)
	}
	if !svc.Symbolicate(ctx, app, androidCrash("2.4.0", "999")) {
		t.Error("the file uploaded without a build was not used for build 999")
	}
}

func TestSymbolicateUsesTheReplacedFile(t *testing.T) {
	svc, _, owner, app := newTestService(t)
	ctx := context.Background()
	up := Upload{Kind: KindProguard, Version: "2.4.0", Build: "412", Data: []byte(testMapping)}
	if _, err := svc.Upload(ctx, owner, app, up); err != nil {
		t.Fatal(err)
	}
	svc.Symbolicate(ctx, app, androidCrash("2.4.0", "412"))

	up.Data = []byte("com.example.app.Renamed -> a.b.c:\n    1:3:void start():10:12 -> a\n")
	if _, err := svc.Upload(ctx, owner, app, up); err != nil {
		t.Fatal(err)
	}
	r := androidCrash("2.4.0", "412")
	svc.Symbolicate(ctx, app, r)
	if want := "com.example.app.Renamed.start(Renamed.java:11)"; r.Crash.StackTrace[0] != want {
		t.Errorf("first frame = %q, want %q from the new file", r.Crash.StackTrace[0], want)
	}
}

func TestSymbolicateIOS(t *testing.T) {
	svc, _, owner, app := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Upload(ctx, owner, app, Upload{Kind: KindDSYM, Version: "3.1.0", Build: "87", Name: "MyApp.app.dSYM.zip", Data: zipAsDSYM(t, "MyApp", buildTestBinary(t))}); err != nil {
		t.Fatalf("Upload: %v", err)
	}

	system := "1   UIKitCore   0x00000001a2b3c4d5 -[UIViewController loadView] + 120"
	r := &ingest.Report{
		Platform: "ios",
		Release:  &ingest.Release{Version: "3.1.0", Build: "87"},
		Crash: &ingest.Crash{
			Type:       "EXC_BAD_ACCESS",
			StackTrace: []string{"0   MyApp   0x0000000104a2c3f4 main.pay + 8", system},
		},
	}
	if !svc.Symbolicate(ctx, app, r) {
		t.Fatal("Symbolicate changed nothing")
	}
	if got := r.Crash.StackTrace[0]; !located.MatchString(got) {
		t.Errorf("first frame = %q, want main.pay in main.go", got)
	}
	if r.Crash.StackTrace[1] != system {
		t.Errorf("system frame changed to %q", r.Crash.StackTrace[1])
	}
}

func TestSymbolicateSurvivesAFailingDatabase(t *testing.T) {
	svc := NewService(failingDB{})
	if svc.Symbolicate(context.Background(), uuid.New(), androidCrash("2.4.0", "412")) {
		t.Error("Symbolicate reported a change without a file")
	}
}

type failingDB struct{ db.Querier }

func (failingDB) FindAppSymbolFile(context.Context, db.FindAppSymbolFileParams) (db.FindAppSymbolFileRow, error) {
	return db.FindAppSymbolFileRow{}, errors.New("connection refused")
}

func TestGunzippedRefusesWhatIsLargerThanTheLimit(t *testing.T) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(make([]byte, 2000)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	defer func(old int64) { maxDebugFileSize = old }(maxDebugFileSize)
	maxDebugFileSize = 1000
	if _, err := gunzipped(buf.Bytes()); err == nil {
		t.Error("gunzipped cut the data at the limit without an error")
	}
	maxDebugFileSize = 2000
	if data, err := gunzipped(buf.Bytes()); err != nil || len(data) != 2000 {
		t.Errorf("gunzipped at the limit: %d bytes, err = %v", len(data), err)
	}
}
