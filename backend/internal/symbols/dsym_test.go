package symbols

import (
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// testProgram is built for macOS on arm64 to get a real Mach-O file with
// DWARF in it, the same layout a dSYM's DWARF file has. Its functions are
// kept out of line so each has an address of its own.
const testProgram = `package main

import "os"

//go:noinline
func pay(amount int) int {
	if amount < 0 {
		panic("negative amount")
	}
	return amount * 2
}

//go:noinline
func checkout() int {
	return pay(len(os.Args))
}

func main() {
	os.Exit(checkout())
}
`

// buildTestBinary cross-compiles testProgram and returns the file's bytes.
func buildTestBinary(t *testing.T) []byte {
	t.Helper()
	if testing.Short() {
		t.Skip("builds a binary")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte(testProgram), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "MyApp")
	cmd := exec.Command("go", "build", "-o", out, src) // #nosec G204 -- fixed arguments
	cmd.Env = append(os.Environ(), "GOOS=darwin", "GOARCH=arm64", "CGO_ENABLED=0", "GOFLAGS=")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot build the test binary: %v\n%s", err, b)
	}
	data, err := os.ReadFile(out) // #nosec G304 -- a file this test wrote
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// located matches frame 0 of MyApp once it is placed in pay.
var located = regexp.MustCompile(`^0   MyApp   0x0000000104a2c3f4 main\.pay \(main\.go:(\d+)\)$`)

// zipAsDSYM packs a DWARF file the way Xcode lays out a .dSYM bundle.
func zipAsDSYM(t *testing.T, binary string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(binary + ".app.dSYM/Contents/Resources/DWARF/" + binary)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Create(binary + ".app.dSYM/Contents/Info.plist"); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestSymbolicateFrame(t *testing.T) {
	images, err := openDSYM(zipAsDSYM(t, "MyApp", buildTestBinary(t)))
	if err != nil {
		t.Fatalf("openDSYM: %v", err)
	}
	if len(images) != 1 || images[0].name != "MyApp" {
		t.Fatalf("openDSYM found %d images, want MyApp alone", len(images))
	}
	img := images[0]

	pay, ok := img.symbols["main.pay"]
	if !ok {
		t.Fatal("main.pay is not in the symbol table")
	}
	// The line of "func pay" in testProgram, and of its last statement.
	const payFirstLine, payLastLine = 6, 10

	checkLine := func(t *testing.T, got string) {
		t.Helper()
		m := located.FindStringSubmatch(got)
		if m == nil {
			t.Fatalf("got %q, want main.pay in main.go", got)
		}
		if line := atoi(m[1]); line < payFirstLine || line > payLastLine {
			t.Errorf("line %d is outside pay (%d to %d)", line, payFirstLine, payLastLine)
		}
	}

	t.Run("offset from a symbol", func(t *testing.T) {
		got, ok := symbolicateFrame(images, "0   MyApp   0x0000000104a2c3f4 main.pay + 8")
		if !ok {
			t.Fatalf("not symbolicated: %q", got)
		}
		checkLine(t, got)
	})

	t.Run("offset from the start of a stripped binary", func(t *testing.T) {
		frame := fmt.Sprintf("0   MyApp   0x0000000104a2c3f4 MyApp + %d", pay-img.textAddr+8)
		got, ok := symbolicateFrame(images, frame)
		if !ok {
			t.Fatalf("not symbolicated: %q", got)
		}
		checkLine(t, got)
	})

	t.Run("offset from the load address", func(t *testing.T) {
		frame := fmt.Sprintf("0   MyApp   0x0000000104a2c3f4 0x104a00000 + %d", pay-img.textAddr+8)
		got, ok := symbolicateFrame(images, frame)
		if !ok {
			t.Fatalf("not symbolicated: %q", got)
		}
		checkLine(t, got)
	})

	t.Run("a caller's return address still points into the caller", func(t *testing.T) {
		checkout := img.symbols["main.checkout"]
		// The very first address of pay, as a return address, would be the
		// end of whatever is before it. As frame 0 it is pay itself.
		got, ok := symbolicateFrame(images, fmt.Sprintf("0   MyApp   0x0000000104a2c3f4 MyApp + %d", pay-img.textAddr))
		if !ok || !strings.Contains(got, "main.pay") {
			t.Errorf("frame 0 at the start of pay = %q, want main.pay", got)
		}
		got, ok = symbolicateFrame(images, fmt.Sprintf("3   MyApp   0x0000000104a2c3f4 MyApp + %d", checkout-img.textAddr+16))
		if !ok || !strings.Contains(got, "main.checkout (main.go:") {
			t.Errorf("frame 3 inside checkout = %q, want main.checkout in main.go", got)
		}
	})

	t.Run("frames it can't place are left alone", func(t *testing.T) {
		for _, frame := range []string{
			"1   UIKitCore   0x00000001a2b3c4d5 -[UIViewController loadView] + 120",
			"2   MyApp   0x0000000104a2c3f4 not_a_symbol + 12",
			"com.example.app.Checkout.pay(Checkout.kt:88)",
		} {
			if got, ok := symbolicateFrame(images, frame); ok || got != frame {
				t.Errorf("symbolicateFrame(%q) = %q, %v; want it unchanged", frame, got, ok)
			}
		}
	})
}

func TestOpenDSYMAcceptsTheDWARFFileAlone(t *testing.T) {
	images, err := openDSYM(buildTestBinary(t))
	if err != nil {
		t.Fatalf("openDSYM: %v", err)
	}
	// With no name to check, a frame is translated by its symbol.
	got, ok := symbolicateFrame(images, "0   Whatever   0x0000000104a2c3f4 main.pay + 8")
	if !ok || !strings.Contains(got, "main.pay (main.go:") {
		t.Errorf("symbolicateFrame = %q, %v; want main.pay in main.go", got, ok)
	}
}

// A frame of the system must not be moved into the app's code, which is
// what an offset from the start of a binary with no name would do.
func TestDWARFFileAloneLeavesSystemFramesAlone(t *testing.T) {
	images, err := openDSYM(buildTestBinary(t))
	if err != nil {
		t.Fatalf("openDSYM: %v", err)
	}
	pay := images[0].symbols["main.pay"]
	for _, frame := range []string{
		fmt.Sprintf("3   libsystem_kernel.dylib   0x00000001a0c3f4a4 libsystem_kernel.dylib + %d", pay-images[0].textAddr+8),
		fmt.Sprintf("4   UIKitCore   0x00000001a0c3f4a4 0x1a0c00000 + %d", pay-images[0].textAddr+8),
		"5   CoreFoundation   0x00000001a0c3f4a4 __CFRunLoopRun + 2000",
	} {
		if got, ok := symbolicateFrame(images, frame); ok || got != frame {
			t.Errorf("symbolicateFrame(%q) = %q, %v; want it left alone", frame, got, ok)
		}
	}
}

func TestOpenDSYMBudgetCoversTheWholeArchive(t *testing.T) {
	binary := buildTestBinary(t)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range []string{"A", "B", "C"} {
		w, err := zw.Create(name + ".app.dSYM/Contents/Resources/DWARF/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(binary); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	defer func(old int64) { maxDebugFileSize = old }(maxDebugFileSize)

	// Room for two of the three files: each is under the limit, all are not.
	maxDebugFileSize = int64(len(binary))*2 + 1
	if _, err := openDSYM(buf.Bytes()); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("openDSYM of an archive over the budget: err = %v, want too large", err)
	}

	maxDebugFileSize = int64(len(binary)) * 3
	if images, err := openDSYM(buf.Bytes()); err != nil || len(images) != 3 {
		t.Errorf("openDSYM within the budget: %d images, err = %v", len(images), err)
	}
}

func TestOpenDSYMRefusesAFileCutOffByTheLimit(t *testing.T) {
	// The declared size can lie; what is read counts.
	defer func(old int64) { maxDebugFileSize = old }(maxDebugFileSize)
	binary := buildTestBinary(t)
	maxDebugFileSize = int64(len(binary)) - 1
	if _, err := openDSYM(zipAsDSYM(t, "MyApp", binary)); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("err = %v, want too large (not a parse error on a cut file)", err)
	}
}

func TestOpenDSYMRejectsOtherFiles(t *testing.T) {
	if _, err := openDSYM([]byte("not debug information")); err == nil {
		t.Error("openDSYM accepted a text file")
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	if _, err := zw.Create("readme.txt"); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := openDSYM(buf.Bytes()); err == nil {
		t.Error("openDSYM accepted an archive without a DWARF file")
	}
}
