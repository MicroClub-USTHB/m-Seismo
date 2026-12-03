package worker

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/db"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/ingest"
)

// regressionLabel is added to an issue reopened because its bug came back.
const regressionLabel = "regression"

// regressionOf tells whether rel, the release of a report whose bug has a
// closed issue, is newer than every release the bug was seen in that it
// can be compared with (FR-57). It also returns the newest of those
// releases, for the comment. A report from the same or an older build is
// most likely an install not updated yet, not a regression; so is one
// that can't be compared with any.
func regressionOf(rel *ingest.Release, seen []db.ListBugReleasesRow) (newest ingest.Release, regression bool) {
	if rel == nil {
		return ingest.Release{}, false
	}
	compared := false
	for _, s := range seen {
		before := ingest.Release{Version: s.Version, Build: s.Build}
		c, ok := compareReleases(*rel, before)
		if !ok {
			continue
		}
		if c <= 0 {
			return ingest.Release{}, false
		}
		if !compared {
			newest = before
		} else if c, ok := compareReleases(before, newest); ok && c > 0 {
			newest = before
		}
		compared = true
	}
	return newest, compared
}

// compareReleases orders two releases by version, then by build when the
// versions are the same: iOS builds often start again at 1 for each
// version. ok is false when they can't be ordered, such as two versions
// that aren't numbers or two builds that aren't.
func compareReleases(a, b ingest.Release) (c int, ok bool) {
	if a.Version != b.Version {
		va, okA := parseVersion(a.Version)
		vb, okB := parseVersion(b.Version)
		if !okA || !okB {
			return 0, false
		}
		if c := compareVersions(va, vb); c != 0 {
			return c, true
		}
	}
	if a.Build == b.Build {
		return 0, true
	}
	ba, errA := strconv.ParseUint(a.Build, 10, 64)
	bb, errB := strconv.ParseUint(b.Build, 10, 64)
	if errA != nil || errB != nil {
		return 0, false
	}
	return cmp.Compare(ba, bb), true
}

type version struct {
	core []uint64
	pre  []string
}

// parseVersion reads a semantic version such as "1.4.0", "v2.0" or
// "2.1.0-beta.2+exp": up to four numbers (Android versionName often has
// four), then an optional pre-release. Build metadata after "+" is
// ignored, as semver says.
func parseVersion(s string) (version, bool) {
	s = strings.TrimPrefix(strings.TrimPrefix(s, "v"), "V")
	s, _, _ = strings.Cut(s, "+")
	s, pre, hasPre := strings.Cut(s, "-")
	parts := strings.Split(s, ".")
	if s == "" || len(parts) > 4 || (hasPre && pre == "") {
		return version{}, false
	}
	v := version{core: make([]uint64, len(parts))}
	for i, p := range parts {
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return version{}, false
		}
		v.core[i] = n
	}
	if hasPre {
		v.pre = strings.Split(pre, ".")
	}
	return v, true
}

// compareVersions follows semver precedence; missing numbers count as 0,
// so "1.4" and "1.4.0" are the same.
func compareVersions(a, b version) int {
	for i := range max(len(a.core), len(b.core)) {
		var x, y uint64
		if i < len(a.core) {
			x = a.core[i]
		}
		if i < len(b.core) {
			y = b.core[i]
		}
		if c := cmp.Compare(x, y); c != 0 {
			return c
		}
	}
	switch {
	case a.pre == nil && b.pre == nil:
		return 0
	case a.pre == nil:
		return 1
	case b.pre == nil:
		return -1
	}
	for i := range min(len(a.pre), len(b.pre)) {
		if c := comparePre(a.pre[i], b.pre[i]); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(a.pre), len(b.pre))
}

// comparePre orders pre-release identifiers: numbers numerically and
// before words, words in ASCII order.
func comparePre(a, b string) int {
	x, errA := strconv.ParseUint(a, 10, 64)
	y, errB := strconv.ParseUint(b, 10, 64)
	switch {
	case errA == nil && errB == nil:
		return cmp.Compare(x, y)
	case errA == nil:
		return -1
	case errB == nil:
		return 1
	}
	return strings.Compare(a, b)
}

// regressionLabels are the labels added to the reopened issue: that it is
// a regression and the release it came back in.
func regressionLabels(rel ingest.Release) []string {
	if rel.Version != "" {
		return []string{regressionLabel, "release:" + rel.Version}
	}
	return []string{regressionLabel, "build:" + rel.Build}
}

// renderRegression is the comment added to an issue reopened because its
// bug came back: which release it came back in and which it was last seen
// in, then the same details as any other occurrence. On trackers without
// labels it is the only place the release shows.
func renderRegression(r *ingest.Report, info reportInfo, n occurrences, before ingest.Release) string {
	return fmt.Sprintf("**Regression**: this bug was closed and is back in %s (newest before: %s).\n\n",
		text(releaseName(*r.Release)), text(releaseName(before))) + renderOccurrence(r, info, n)
}

func releaseName(rel ingest.Release) string {
	switch {
	case rel.Version != "" && rel.Build != "":
		return fmt.Sprintf("version %s (build %s)", rel.Version, rel.Build)
	case rel.Version != "":
		return "version " + rel.Version
	default:
		return "build " + rel.Build
	}
}
