package symbols

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/db"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/ingest"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/testenv"
)

// This test needs a migrated database: a container, or the one in
// SEISMO_TEST_DATABASE_URL. It runs the service against the real queries.
func TestServiceOnPostgres(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	q := db.New(pool)

	owner, err := q.CreateOwner(ctx, db.CreateOwnerParams{
		Email: fmt.Sprintf("symbols-%d@example.com", time.Now().UnixNano()), PasswordHash: "x", Name: "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, "DELETE FROM owners WHERE id = $1", owner.ID); err != nil {
			t.Error(err)
		}
	})
	app, err := q.CreateApp(ctx, db.CreateAppParams{OwnerID: owner.ID, Name: "app", Platform: db.AppPlatformAndroid, BundleID: "com.example"})
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(q)

	// One file for the version, one for a build of it.
	renamed := "com.example.app.Renamed -> a.b.c:\n    1:3:void start():10:12 -> a\n"
	forVersion, err := svc.Upload(ctx, owner.ID, app.ID, Upload{Kind: KindProguard, Version: "2.4.0", Name: "mapping.txt", Data: []byte(renamed)})
	if err != nil {
		t.Fatalf("Upload for the version: %v", err)
	}
	forBuild, err := svc.Upload(ctx, owner.ID, app.ID, Upload{Kind: KindProguard, Version: "2.4.0", Build: "412", Name: "mapping.txt", Data: []byte(testMapping)})
	if err != nil {
		t.Fatalf("Upload for the build: %v", err)
	}

	t.Run("the build's own file wins over the version's", func(t *testing.T) {
		r := androidCrash("2.4.0", "412")
		if !svc.Symbolicate(ctx, app.ID, r) {
			t.Fatal("Symbolicate changed nothing")
		}
		if want := "com.example.app.ProfileFragment.onResume(ProfileFragment.kt:89)"; r.Crash.StackTrace[0] != want {
			t.Errorf("first frame = %q, want %q", r.Crash.StackTrace[0], want)
		}
	})

	t.Run("another build falls back to the version's file", func(t *testing.T) {
		r := androidCrash("2.4.0", "500")
		svc.Symbolicate(ctx, app.ID, r)
		if want := "com.example.app.Renamed.start(Renamed.java:11)"; r.Crash.StackTrace[0] != want {
			t.Errorf("first frame = %q, want %q", r.Crash.StackTrace[0], want)
		}
	})

	t.Run("uploading the same build again replaces the file", func(t *testing.T) {
		again, err := svc.Upload(ctx, owner.ID, app.ID, Upload{Kind: KindProguard, Version: "2.4.0", Build: "412", Name: "new.txt", Data: []byte(renamed)})
		if err != nil {
			t.Fatal(err)
		}
		if again.ID != forBuild.ID || again.Name != "new.txt" || !again.CreatedAt.After(forBuild.CreatedAt) {
			t.Errorf("replaced file = %+v, want the same id with a newer date", again)
		}
		files, err := svc.List(ctx, owner.ID, app.ID)
		if err != nil || len(files) != 2 {
			t.Fatalf("List = %d files, %v; want 2", len(files), err)
		}
		// The parsed file in memory is the old one: the new one has to be read.
		r := androidCrash("2.4.0", "412")
		svc.Symbolicate(ctx, app.ID, r)
		if want := "com.example.app.Renamed.start(Renamed.java:11)"; r.Crash.StackTrace[0] != want {
			t.Errorf("first frame = %q, want %q from the new file", r.Crash.StackTrace[0], want)
		}
	})

	t.Run("the same version of another kind is a separate file", func(t *testing.T) {
		if _, err := svc.Upload(ctx, owner.ID, app.ID, Upload{Kind: KindDSYM, Version: "2.4.0", Build: "412", Data: zipAsDSYM(t, "MyApp", buildTestBinary(t))}); err != nil {
			t.Fatal(err)
		}
		files, _ := svc.List(ctx, owner.ID, app.ID)
		if len(files) != 3 {
			t.Errorf("List = %d files, want 3", len(files))
		}
	})

	t.Run("a deleted file is no longer used", func(t *testing.T) {
		if err := svc.Delete(ctx, owner.ID, app.ID, forVersion.ID); err != nil {
			t.Fatal(err)
		}
		if svc.Symbolicate(ctx, app.ID, androidCrash("2.4.0", "500")) {
			t.Error("a report was translated with a deleted file")
		}
	})

	t.Run("files go away with the app", func(t *testing.T) {
		if _, err := q.DeleteApp(ctx, db.DeleteAppParams{ID: app.ID, OwnerID: owner.ID}); err != nil {
			t.Fatal(err)
		}
		var left int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM app_symbol_files WHERE app_id = $1", app.ID).Scan(&left); err != nil {
			t.Fatal(err)
		}
		if left != 0 {
			t.Errorf("%d files left after the app was deleted", left)
		}
	})
}

// The dart kind needs the migration that allows it: this stores and uses a
// file on the real database.
func TestDartOnPostgres(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	q := db.New(pool)

	owner, err := q.CreateOwner(ctx, db.CreateOwnerParams{
		Email: fmt.Sprintf("symbols-dart-%d@example.com", time.Now().UnixNano()), PasswordHash: "x", Name: "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, "DELETE FROM owners WHERE id = $1", owner.ID); err != nil {
			t.Error(err)
		}
	})
	app, err := q.CreateApp(ctx, db.CreateAppParams{OwnerID: owner.ID, Name: "app", Platform: db.AppPlatformAndroid, BundleID: "com.example.flutter"})
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(q)

	if _, err := svc.Upload(ctx, owner.ID, app.ID, Upload{Kind: KindDart, Version: "1.0.0", Build: "7", Name: "app.android-arm64.symbols", Data: dartFixtureBytes(t)}); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	r := &ingest.Report{
		Platform: "android",
		Release:  &ingest.Release{Version: "1.0.0", Build: "7"},
		Crash:    &ingest.Crash{Type: "FlutterError", StackTrace: lines(t, "throw-cart.trace")},
	}
	if !svc.Symbolicate(ctx, app.ID, r) {
		t.Fatal("Symbolicate changed nothing")
	}
	if !strings.Contains(strings.Join(r.Crash.StackTrace, "\n"), "loadCart (") {
		t.Errorf("no loadCart in\n%s", strings.Join(r.Crash.StackTrace, "\n"))
	}
}
