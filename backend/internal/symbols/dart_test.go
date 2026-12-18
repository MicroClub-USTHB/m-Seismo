package symbols

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/apperr"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/dedup"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/ingest"
)

// testdata/dart comes from a real build: a Flutter macOS release made with
// --obfuscate --split-debug-info, run to print real traces. The .expected
// files are what `flutter symbolize` prints for them.

func dartFixtureBytes(t *testing.T) []byte {
	t.Helper()
	gz, err := os.ReadFile("testdata/dart/app.darwin-arm64.symbols.gz")
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(zr); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func loadDartFixture(t *testing.T) []*dartImage {
	t.Helper()
	images, err := openDart(dartFixtureBytes(t))
	if err != nil {
		t.Fatalf("openDart: %v", err)
	}
	return images
}

func lines(t *testing.T, name string) []string {
	t.Helper()
	b, err := fs.ReadFile(os.DirFS("testdata/dart"), name)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

var indexOnly = regexp.MustCompile(`^#\d+\s+`)

var fileLine = regexp.MustCompile(`^(.*?)(:\d+(?::\d+)?)?$`)

// frames keeps the frames of a printed trace as "function (file:line:col)",
// without their index and with the file's name only: the paths themselves
// are tested apart (TestDartURI), so a mistake in one can't hide in the
// other.
func frames(stack []string) []string {
	var out []string
	for _, l := range stack {
		l = strings.TrimSpace(l)
		if !indexOnly.MatchString(l) {
			continue
		}
		l = indexOnly.ReplaceAllString(l, "")
		if i := strings.Index(l, " ("); i >= 0 && strings.HasSuffix(l, ")") {
			m := fileLine.FindStringSubmatch(l[i+2 : len(l)-1])
			l = l[:i] + " (" + path.Base(m[1]) + m[2] + ")"
		}
		out = append(out, l)
	}
	return out
}

func TestDartMatchesFlutterSymbolize(t *testing.T) {
	images := loadDartFixture(t)
	for _, c := range []string{"throw-cart", "throw-profile", "json-cart", "json-profile", "async-pay", "range-refund"} {
		t.Run(c, func(t *testing.T) {
			stack := lines(t, c+".trace")
			out, changed := symbolicateDart(images, stack)
			if !changed {
				t.Fatal("nothing translated")
			}
			got, want := frames(out), frames(lines(t, c+".expected"))
			if len(want) < 2 {
				t.Fatalf("the expected trace has %d frames", len(want))
			}
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("frames differ from flutter symbolize\n got:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
			}
		})
	}
}

func TestDartFramesAreReadable(t *testing.T) {
	images := loadDartFixture(t)
	out, _ := symbolicateDart(images, lines(t, "json-cart.trace"))
	text := strings.Join(out, "\n")
	for _, want := range []string{
		// The app's own function, with the line and column of the call.
		"parseCart (",
		"lib/main.dart:10:29)",
		// The SDK and the engine as dart: URIs, which tell them from the app.
		"jsonDecode (dart:convert/json.dart:160:12)",
		"_runMain.<anonymous closure> (dart:ui/hooks.dart:345:23)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
	if strings.Contains(text, "_kDartIsolateSnapshotInstructions") {
		t.Errorf("an obfuscated frame is left in\n%s", text)
	}
	// What a trace says besides its frames stays.
	if !strings.Contains(text, "isolate_instructions:") {
		t.Errorf("the header was dropped:\n%s", text)
	}
	trace := lines(t, "async-pay.trace")
	out, _ = symbolicateDart(images, trace)
	if got := strings.Count(strings.Join(out, "\n"), "<asynchronous suspension>"); got != strings.Count(strings.Join(trace, "\n"), "<asynchronous suspension>") {
		t.Errorf("async gaps: %d kept\n%s", got, strings.Join(out, "\n"))
	}
}

func TestDartPicksTheFileOfTheTrace(t *testing.T) {
	arm64 := &dartImage{arch: "arm64", buildID: "aa"}
	x64 := &dartImage{arch: "x64", buildID: "bb"}
	noID := &dartImage{arch: "arm64"}
	trace := func(arch, id string) []string {
		l := []string{"os: android arch: " + arch + " comp: no sim: no"}
		if id != "" {
			l = append(l, "build_id: '"+id+"'")
		}
		return l
	}
	tests := []struct {
		name   string
		images []*dartImage
		stack  []string
		want   *dartImage
	}{
		{"by processor", []*dartImage{arm64, x64}, trace("x64", ""), x64},
		{"by build id", []*dartImage{arm64, x64}, trace("arm64", "AA"), arm64},
		{"another build", []*dartImage{arm64}, trace("arm64", "ff"), nil},
		{"another processor", []*dartImage{arm64}, trace("x64", ""), nil},
		{"a file with no id is taken on its processor", []*dartImage{noID}, trace("arm64", "ff"), noID},
		{"two files that fit", []*dartImage{arm64, noID}, trace("arm64", ""), nil},
		{"no header", []*dartImage{arm64}, nil, arm64},
	}
	for _, tt := range tests {
		if got := imageFor(tt.images, tt.stack); got != tt.want {
			t.Errorf("%s: picked %+v, want %+v", tt.name, got, tt.want)
		}
	}

	// The other processor's file must not be used, even alone.
	images := loadDartFixture(t)
	stack := lines(t, "throw-cart.trace")
	other := make([]string, len(stack))
	for i, l := range stack {
		other[i] = strings.Replace(l, "arch: arm64", "arch: x64", 1)
	}
	if out, changed := symbolicateDart(images, other); changed || strings.Join(out, "\n") != strings.Join(other, "\n") {
		t.Error("a trace of another processor was translated")
	}
}

func TestOpenDartInputs(t *testing.T) {
	file := dartFixtureBytes(t)

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("symbols/app.android-arm64.symbols")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(file); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if images, err := openDart(buf.Bytes()); err != nil || len(images) != 1 || images[0].arch != "arm64" {
		t.Errorf("zip of symbols: %d images, err = %v", len(images), err)
	}

	var empty bytes.Buffer
	zw = zip.NewWriter(&empty)
	if _, err := zw.Create("readme.txt"); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"text":             []byte("not symbols"),
		"zip with no file": empty.Bytes(),
		"cut off":          file[:len(file)/2],
		"a dSYM":           buildTestBinary(t),
	} {
		if _, err := openDart(data); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSymbolicateDartTrace(t *testing.T) {
	svc, _, owner, app := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Upload(ctx, owner, app, Upload{Kind: KindDart, Version: "1.0.0", Build: "7", Name: "app.android-arm64.symbols", Data: dartFixtureBytes(t)}); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if _, err := svc.Upload(ctx, owner, app, Upload{Kind: KindDart, Version: "1.0.1", Data: []byte("nope")}); !isKind(err, apperr.KindInvalid) {
		t.Errorf("Upload of a file that isn't symbols: err = %v, want invalid", err)
	}

	// A Flutter app reports a Dart trace from whatever platform it runs on.
	for _, platform := range []string{"android", "ios"} {
		r := &ingest.Report{
			Platform: platform,
			Release:  &ingest.Release{Version: "1.0.0", Build: "7"},
			Crash:    &ingest.Crash{Type: "FlutterError", StackTrace: lines(t, "throw-cart.trace")},
		}
		if !svc.Symbolicate(ctx, app, r) {
			t.Fatalf("%s: Symbolicate changed nothing", platform)
		}
		if !strings.Contains(strings.Join(r.Crash.StackTrace, "\n"), "loadCart (") {
			t.Errorf("%s: no loadCart in\n%s", platform, strings.Join(r.Crash.StackTrace, "\n"))
		}
	}

	t.Run("another build has no file", func(t *testing.T) {
		r := &ingest.Report{Platform: "android", Release: &ingest.Release{Version: "9.9.9", Build: "1"}, Crash: &ingest.Crash{Type: "FlutterError", StackTrace: lines(t, "throw-cart.trace")}}
		if svc.Symbolicate(ctx, app, r) {
			t.Error("translated with no file for the build")
		}
	})
}

// A trace with names is grouped on them, so the same bug of two builds is
// one issue and two bugs are two. (The release build folds identical
// functions into one, so json-cart and json-profile are the same code there.)
func TestDartFingerprintAfterTranslation(t *testing.T) {
	images := loadDartFixture(t)
	report := func(trace, build string) *ingest.Report {
		stack, changed := symbolicateDart(images, lines(t, trace+".trace"))
		if !changed {
			t.Fatalf("%s: not translated", trace)
		}
		return &ingest.Report{
			Platform: "android",
			Release:  &ingest.Release{Version: "1.0.0", Build: build},
			Crash:    &ingest.Crash{Type: "FlutterError", StackTrace: stack},
		}
	}
	cart, profile := report("throw-cart", "7"), report("throw-profile", "7")
	if dedup.Fingerprint(cart) == "" || dedup.Fingerprint(cart) == dedup.Fingerprint(profile) {
		t.Error("two different bugs grouped")
	}
	if dedup.Fingerprint(cart) != dedup.Fingerprint(report("throw-cart", "8")) {
		t.Error("the same bug of another build is another issue")
	}
}

// The parsed file of a build is shared by the reports being processed
// together. Run with -race.
func TestDartImageIsSafeForConcurrentUse(t *testing.T) {
	images := loadDartFixture(t)
	traces := [][]string{lines(t, "json-cart.trace"), lines(t, "throw-profile.trace"), lines(t, "async-pay.trace")}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if _, changed := symbolicateDart(images, traces[(g+i)%len(traces)]); !changed {
					t.Error("not translated")
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

// Finder adds a resource fork named like each file to a zip it makes.
func TestOpenDartSkipsWhatAFileManagerAdds(t *testing.T) {
	file := dartFixtureBytes(t)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range map[string][]byte{
		"symbols/app.android-arm64.symbols":            file,
		"__MACOSX/symbols/._app.android-arm64.symbols": []byte("resource fork"),
		"symbols/._app.android-x64.symbols":            []byte("resource fork"),
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	images, err := openDart(buf.Bytes())
	if err != nil || len(images) != 1 {
		t.Fatalf("openDart: %d images, err = %v", len(images), err)
	}
}

func TestDartURI(t *testing.T) {
	for in, want := range map[string]string{
		// As the real build prints them.
		"third_party/dart/sdk/lib/_internal/vm/lib/function.dart": "dart:_internal/vm/lib/function.dart",
		"third_party/dart/sdk/lib/convert/json.dart":              "dart:convert/json.dart",
		"lib/ui/hooks.dart": "dart:ui/hooks.dart",
		// Flutter's own packages and pub packages.
		"/home/ci/flutter/packages/flutter/lib/src/foundation/change_notifier.dart": "package:flutter/src/foundation/change_notifier.dart",
		"/home/ci/.pub-cache/hosted/pub.dev/provider-6.1.2/lib/src/provider.dart":   "package:provider/src/provider.dart",
		"package:shop/cart.dart": "package:shop/cart.dart",
		// The app's own files stay as they are, a lib/ui of its own too.
		"/home/ci/shop/lib/main.dart": "/home/ci/shop/lib/main.dart",
		"lib/ui/checkout_screen.dart": "lib/ui/checkout_screen.dart",
		"lib/ui/widgets/hooks.dart":   "lib/ui/widgets/hooks.dart",
		"":                            "",
	} {
		if got := dartURI(in); got != want {
			t.Errorf("dartURI(%q) = %q, want %q", in, got, want)
		}
	}
}
