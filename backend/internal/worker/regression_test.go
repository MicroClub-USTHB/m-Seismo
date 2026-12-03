package worker

import (
	"testing"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/db"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/ingest"
)

func TestCompareReleases(t *testing.T) {
	for _, tc := range []struct {
		a, b ingest.Release
		want int
		ok   bool
	}{
		{ingest.Release{Version: "1.4.0"}, ingest.Release{Version: "1.3.9"}, 1, true},
		{ingest.Release{Version: "1.10.0"}, ingest.Release{Version: "1.9.0"}, 1, true},
		{ingest.Release{Version: "v2.0"}, ingest.Release{Version: "2.0.0"}, 0, true},
		{ingest.Release{Version: "1.2.3.4"}, ingest.Release{Version: "1.2.3"}, 1, true},
		{ingest.Release{Version: "2.0.0-beta.2"}, ingest.Release{Version: "2.0.0-beta.10"}, -1, true},
		{ingest.Release{Version: "2.0.0-rc.1"}, ingest.Release{Version: "2.0.0"}, -1, true},
		{ingest.Release{Version: "2.0.0-alpha"}, ingest.Release{Version: "2.0.0-1"}, 1, true},
		{ingest.Release{Version: "1.0.0+5"}, ingest.Release{Version: "1.0.0+9"}, 0, true},
		// Same version: the build decides, as numbers.
		{ingest.Release{Version: "1.4.0", Build: "100"}, ingest.Release{Version: "1.4.0", Build: "99"}, 1, true},
		// iOS builds start again at 1 for a new version: the version wins.
		{ingest.Release{Version: "1.5.0", Build: "1"}, ingest.Release{Version: "1.4.0", Build: "57"}, 1, true},
		{ingest.Release{Build: "12"}, ingest.Release{Build: "9"}, 1, true},
		{ingest.Release{Version: "1.4.0", Build: "abc"}, ingest.Release{Version: "1.4.0", Build: "abc"}, 0, true},
		{ingest.Release{Version: "1.4.0", Build: "abc"}, ingest.Release{Version: "1.4.0", Build: "abd"}, 0, false},
		{ingest.Release{Version: "nightly"}, ingest.Release{Version: "1.0.0"}, 0, false},
		{ingest.Release{Version: "1.0.0-"}, ingest.Release{Version: "1.0.0"}, 0, false},
		{ingest.Release{Version: "1.2.3.4.5"}, ingest.Release{Version: "1.0"}, 0, false},
		{ingest.Release{Version: "1.0.0"}, ingest.Release{Build: "3"}, 0, false},
	} {
		got, ok := compareReleases(tc.a, tc.b)
		if got != tc.want || ok != tc.ok {
			t.Errorf("compareReleases(%+v, %+v) = %d, %v; want %d, %v", tc.a, tc.b, got, ok, tc.want, tc.ok)
		}
	}
}

func TestRegressionOf(t *testing.T) {
	seen := []db.ListBugReleasesRow{
		{Version: "1.3.0", Build: "50"},
		{Version: "1.3.2", Build: "55"},
		{Version: "beta", Build: "x"}, // can't be compared, left out
	}
	newest, ok := regressionOf(&ingest.Release{Version: "1.4.0", Build: "60"}, seen)
	if !ok || newest != (ingest.Release{Version: "1.3.2", Build: "55"}) {
		t.Errorf("newer release: %+v, %v; want a regression after 1.3.2", newest, ok)
	}

	// Newer than one release but not the newest seen.
	if _, ok := regressionOf(&ingest.Release{Version: "1.3.1", Build: "53"}, seen); ok {
		t.Error("1.3.1 is not newer than 1.3.2")
	}
	if _, ok := regressionOf(&ingest.Release{Version: "1.3.2", Build: "55"}, seen); ok {
		t.Error("the same release is not a regression")
	}
	// Nothing to compare with: not a regression.
	if _, ok := regressionOf(&ingest.Release{Version: "1.4.0"}, []db.ListBugReleasesRow{{Version: "beta"}}); ok {
		t.Error("no comparable release, yet a regression")
	}
	if _, ok := regressionOf(&ingest.Release{Version: "1.4.0"}, nil); ok {
		t.Error("no release seen, yet a regression")
	}
	if _, ok := regressionOf(nil, seen); ok {
		t.Error("a report without release is a regression")
	}
}

func TestRegressionLabels(t *testing.T) {
	if got := regressionLabels(ingest.Release{Version: "1.4.0", Build: "60"}); len(got) != 2 || got[0] != "regression" || got[1] != "release:1.4.0" {
		t.Errorf("labels = %v", got)
	}
	if got := regressionLabels(ingest.Release{Build: "60"}); len(got) != 2 || got[1] != "build:60" {
		t.Errorf("labels without version = %v", got)
	}
}
