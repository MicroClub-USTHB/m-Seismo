// Package dedup tells whether two reports are the same bug.
//
// A report with a crash gets a fingerprint made from its platform, the
// crash type and the top frames of the app in its stack trace, with what
// changes between builds and runs taken out: line numbers, memory addresses
// and offsets. Frames of the system, of frameworks and of the SDK are left
// out: they are the same for many bugs. Reports with the same fingerprint go
// to the same issue. The app version is left out on purpose, so one issue
// can show every version a bug affects and a bug coming back in a later
// version is still the same bug.
//
// A stripped build reports every frame as an offset of one symbol, so
// without their offsets different bugs would look the same. A stack without
// function names is therefore grouped on its offsets and the build: they
// mean nothing in another build, so such a bug gets one issue per build. A
// bug hidden in another bug's issue is worse than an issue too many.
//
// Dart frames start with "#N", and "<asynchronous suspension>" lines and the
// header of an obfuscated trace are skipped. "dart:" and Flutter SDK frames
// are the system's. In an obfuscated build (--obfuscate --split-debug-info)
// every frame, the framework's too, is an offset in one snapshot, and the
// addresses move per run. Such a trace is grouped on its offsets and the
// build, like a stripped iOS one. Limit: the framework's frames can't be
// told from the app's, so two bugs that fail in the same first
// frames of the framework can share an issue. Translating the offsets with
// the build's symbols file would fix it.
//
// A report without a crash gets no fingerprint and always opens its own
// issue: what a reporter writes is too loose to group on without merging
// different bugs.
package dedup

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/ingest"
)

// version is part of every fingerprint, so changing how they are made
// can't group old and new reports by accident.
const version = "v2"

// topFrames is how many frames of the app count.
const topFrames = 5

// noStackTrace is what the iOS SDK sends for a crash without frames.
const noStackTrace = "(no stack trace available)"

var (
	// "12  MyApp  0x0000000104a2c3f4 -[Checkout pay:] + 120" on iOS.
	frameIndex  = regexp.MustCompile(`^#?\d+\s+`)
	hexNumber   = regexp.MustCompile(`0x[0-9a-fA-F]+`)
	frameOffset = regexp.MustCompile(`\s\+\s*\d+$`)
	// "#3      Cart.load (package:shop/cart.dart:40:5)" in Dart.
	dartFrame = regexp.MustCompile(`^#\d+\s`)

	// What a Dart trace says besides frames, and changes every run: the
	// async gaps and the header of an obfuscated trace.
	dartNoise = regexp.MustCompile(`^(<asynchronous suspension>|\*\*\*|(pid|tid|os|build_id|isolate_dso_base|vm_dso_base|isolate_instructions|vm_instructions|Build fingerprint|Revision|ABI|Timestamp|Hardware):)`)

	// "Checkout.kt:88)" on Android, "Checkout.swift:88:12" elsewhere.
	lineNumber = regexp.MustCompile(`:\d+(:\d+)?\b`)
	number     = regexp.MustCompile(`\d+`)
	// "abs 000000725f1a2b3c" in an obfuscated Dart frame: where the code
	// was loaded this run.
	absAddress = regexp.MustCompile(`^abs [0-9a-fA-F]+\s*`)
	// "#12 abs 0000000119558913 libflutter.so+0x1234": a Dart frame with an
	// address and no file or function, whatever the symbol is.
	addressFrame = regexp.MustCompile(`^#\d+\s+abs\s+[0-9a-fA-F]+\s+\S+$`)

	// A frame that isn't the app's: "0   CoreFoundation  0x... ..." on iOS,
	// "at java.util..." on Android, node_modules or native code on the web,
	// "dart:" and Flutter packages in Dart,
	// and the SDK, which on iOS is built into the app's own binary, so only
	// its symbols tell it apart.
	systemFrame = regexp.MustCompile(`^\d+\s+(CoreFoundation|Foundation|UIKitCore|SwiftUI|SwiftUICore|GraphicsServices|FrontBoardServices|CFNetwork|Combine|libobjc\S*|libsystem\S*|libdispatch\S*|libc\+\+\S*|libswift\S*|dyld)\s` +
		`|^(at\s+)?(java|javax|kotlin|kotlinx|android|androidx|dalvik|libcore|sun|com\.android|com\.google\.android|org\.microclub\.mseismo)\.` +
		`|_kDart(?:Vm|VM)SnapshotInstructions|node_modules/|\[native code\]|\(native\)|\((dart:|package:(flutter|flutter_test|flutter_driver|flutter_localizations|flutter_web_plugins|m_seismo)/)|\$s7MSeismo|\bCrashReporter\.|\bMSeismo\.|\$sIe|\bthunk for `)

	// "4   MyApp  0x0000000104804e98 MyApp_main + 1556": the module, then the
	// symbol, for a frame with no more than one word as its function.
	symbolFrame = regexp.MustCompile(`^\d+\s+(\S+)\s+0x[0-9a-fA-F]+\s+(\S+)\s+\+\s*\d+$`)
)

// Fingerprint returns the report's fingerprint, or "" when the report is
// not grouped.
func Fingerprint(r *ingest.Report) string {
	c := r.Crash
	if c == nil || strings.TrimSpace(c.Type) == "" {
		return ""
	}

	parts := []string{version, r.Platform, strings.TrimSpace(c.Type)}
	var all, app, offsets []string
	named := false
	dart := isDart(c.StackTrace)
	for _, f := range c.StackTrace {
		if dart && dartNoise.MatchString(oneLine(f)) {
			continue
		}
		n := normalizeFrame(f)
		if n == "" || n == noStackTrace {
			continue
		}
		all = append(all, n)
		if !systemFrame.MatchString(f) {
			app = append(app, n)
			offsets = append(offsets, withOffset(f))
			named = named || hasName(f)
		}
	}
	switch {
	case len(app) > 0 && !named:
		if r.Release == nil {
			return ""
		}
		parts = append(parts, r.Release.Version, r.Release.Build)
		parts = append(parts, top(offsets)...)
	case len(app) > 0:
		parts = append(parts, top(app)...)
	case len(all) > 0:
		// Nothing but system frames: they are all there is.
		parts = append(parts, top(all)...)
	default:
		// Without a trace the reason is all there is. Numbers in it are
		// mostly ids and sizes, which differ for the same bug.
		parts = append(parts, number.ReplaceAllString(hexNumber.ReplaceAllString(oneLine(c.Reason), "N"), "N"))
	}

	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])
}

// isDart reports whether the stack is a Dart one, whose frames start
// with "#N".
func isDart(stack []string) bool {
	for _, f := range stack {
		if dartFrame.MatchString(oneLine(f)) {
			return true
		}
	}
	return false
}

func top(frames []string) []string {
	return frames[:min(len(frames), topFrames)]
}

// hasName reports whether a frame tells which function it is. A stripped
// build gives the module, the entry point or nothing instead of one.
func hasName(f string) bool {
	if strings.Contains(f, "SnapshotInstructions") || addressFrame.MatchString(oneLine(f)) {
		return false
	}
	m := symbolFrame.FindStringSubmatch(oneLine(f))
	if m == nil {
		return true
	}
	symbol := m[2]
	return symbol != m[1] && symbol != "main" && symbol != "<redacted>" &&
		!strings.HasSuffix(symbol, "_main") && !strings.HasPrefix(symbol, "0x")
}

// withOffset is a frame without its index and address. Its offset stays:
// in a stack without names, that is what tells two functions apart.
func withOffset(f string) string {
	if strings.Contains(f, "SnapshotInstructions") || addressFrame.MatchString(oneLine(f)) {
		// "abs 0000000119558913 _kDartIsolateSnapshotInstructions+0x39cd3":
		// the address moves per run, the offset after the symbol is the
		// function.
		return oneLine(absAddress.ReplaceAllString(frameIndex.ReplaceAllString(oneLine(f), ""), ""))
	}
	return oneLine(hexNumber.ReplaceAllString(absAddress.ReplaceAllString(frameIndex.ReplaceAllString(oneLine(f), ""), ""), ""))
}

func normalizeFrame(f string) string {
	f = oneLine(f)
	f = frameIndex.ReplaceAllString(f, "")
	f = absAddress.ReplaceAllString(f, "")
	f = frameOffset.ReplaceAllString(f, "")
	f = hexNumber.ReplaceAllString(f, "")
	f = lineNumber.ReplaceAllString(f, "")
	return oneLine(f)
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
