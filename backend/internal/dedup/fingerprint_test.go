package dedup

import (
	"fmt"
	"testing"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/ingest"
)

func crash(platform, typ, reason string, frames ...string) *ingest.Report {
	return &ingest.Report{Platform: platform, Release: &ingest.Release{Version: "2.4.0"}, Crash: &ingest.Crash{Type: typ, Reason: reason, StackTrace: frames}}
}

func TestSameBug(t *testing.T) {
	base := crash("android", "java.lang.IllegalStateException", "Fragment 4f2a not attached",
		"com.example.ProfileFragment.onResume(ProfileFragment.kt:88)",
		"androidx.fragment.app.Fragment.performResume(Fragment.java:3180)")

	same := map[string]*ingest.Report{
		"another version and line numbers": crash("android", "java.lang.IllegalStateException", "Fragment 9b1c not attached",
			"com.example.ProfileFragment.onResume(ProfileFragment.kt:91)",
			"androidx.fragment.app.Fragment.performResume(Fragment.java:3184)"),
		"no reason, same trace": crash("android", "java.lang.IllegalStateException", "",
			"com.example.ProfileFragment.onResume(ProfileFragment.kt:88)",
			"androidx.fragment.app.Fragment.performResume(Fragment.java:3180)"),
	}
	same["another version and line numbers"].Release.Version = "2.5.0"
	for name, r := range same {
		if Fingerprint(r) != Fingerprint(base) {
			t.Errorf("%s: not grouped with the original", name)
		}
	}

	different := map[string]*ingest.Report{
		"another frame": crash("android", "java.lang.IllegalStateException", "",
			"com.example.CartFragment.onResume(CartFragment.kt:88)",
			"androidx.fragment.app.Fragment.performResume(Fragment.java:3180)"),
		"another type": crash("android", "java.lang.NullPointerException", "",
			"com.example.ProfileFragment.onResume(ProfileFragment.kt:88)",
			"androidx.fragment.app.Fragment.performResume(Fragment.java:3180)"),
		"another platform": crash("ios", "java.lang.IllegalStateException", "",
			"com.example.ProfileFragment.onResume(ProfileFragment.kt:88)",
			"androidx.fragment.app.Fragment.performResume(Fragment.java:3180)"),
	}
	for name, r := range different {
		if Fingerprint(r) == Fingerprint(base) {
			t.Errorf("%s: grouped with a different bug", name)
		}
	}
}

func TestIOSFrames(t *testing.T) {
	a := crash("ios", "NSInvalidArgumentException", "", "3   MyApp   0x0000000104a2c3f4 -[CheckoutViewController pay:] + 120")
	b := crash("ios", "NSInvalidArgumentException", "", "4   MyApp   0x00000001029f81a0 -[CheckoutViewController pay:] + 96")
	if Fingerprint(a) != Fingerprint(b) {
		t.Error("frame index, address and offset are not ignored")
	}
}

// Frames as the iOS SDK sends them.
const (
	exceptionPreprocess = "0   CoreFoundation                      0x0000000192f0fa30 __exceptionPreprocess + 176"
	exceptionThrow      = "1   libobjc.A.dylib                     0x00000001929d2b90 objc_exception_throw + 88"
	arrayApply          = "2   CoreFoundation                      0x0000000192f380cc CFArrayApply + 0"
	start               = "9   dyld                                0x0000000192a12b98 start + 6076"
)

func TestSystemFramesDontCount(t *testing.T) {
	system := []string{exceptionPreprocess, exceptionThrow, arrayApply,
		"3   libsystem_c.dylib 0x0000000192b0a1f0 abort + 180", "4   libc++abi.dylib 0x0000000192c0a2f0 __cxxabiv1::__terminate + 20", "5   libobjc.A.dylib 0x0000000192c0b3f0 _objc_terminate + 96"}
	pay := crash("ios", "NSRangeException", "", append(system[:6:6], "6   ShopApp 0x0000000104802e74 $s7ShopApp8CheckoutC3payyyAA4CartVF + 72", start)...)
	login := crash("ios", "NSRangeException", "", append(system[:6:6], "6   ShopApp 0x0000000104802f80 $s7ShopApp5LoginC6submityyF + 64", start)...)
	if Fingerprint(pay) == Fingerprint(login) {
		t.Error("two bugs below the same system frames are grouped")
	}

	short := crash("ios", "NSRangeException", "", exceptionPreprocess, "1   ShopApp 0x0000000104802e74 $s7ShopApp8CheckoutC3payyyAA4CartVF + 72")
	if Fingerprint(pay) != Fingerprint(short) {
		t.Error("the number of system frames changes the fingerprint")
	}

	android := crash("android", "java.lang.IndexOutOfBoundsException", "",
		"at java.util.ArrayList.get(ArrayList.java:437)", "at com.shop.Checkout.pay(Checkout.kt:88)")
	shorter := crash("android", "java.lang.IndexOutOfBoundsException", "", "at com.shop.Checkout.pay(Checkout.kt:88)")
	if Fingerprint(android) != Fingerprint(shorter) {
		t.Error("android: system frames count")
	}
}

func TestSDKFramesDontCount(t *testing.T) {
	sdk := []string{
		"0   ShopApp 0x0000000100d474b8 $s7MSeismo13CrashReporterC11recordError_5fatalys0C0_p_SbtF + 120",
		"1   ShopApp 0x0000000100d5379c $s7MSeismoAAC11recordError_5fatalys0C0_p_SbtF + 88",
	}
	a := crash("ios", "ShopError", "", append(sdk[:2:2], "2   ShopApp 0x0000000100d98570 $s7ShopApp6OrdersC4syncyyF + 24")...)
	b := crash("ios", "ShopError", "", "0   ShopApp 0x0000000100d98570 $s7ShopApp6OrdersC4syncyyF + 24")
	if Fingerprint(a) != Fingerprint(b) {
		t.Error("frames of the SDK count")
	}
}

func TestOnlySystemFrames(t *testing.T) {
	a := crash("ios", "NSRangeException", "", exceptionPreprocess, exceptionThrow)
	b := crash("ios", "NSRangeException", "", exceptionPreprocess, arrayApply)
	if Fingerprint(a) == "" || Fingerprint(a) == Fingerprint(b) {
		t.Error("system frames are not used when there is nothing else")
	}
}

func TestStackWithoutNames(t *testing.T) {
	stripped := func(version, build string, offset int) *ingest.Report {
		r := crash("ios", "NSRangeException", "", exceptionPreprocess, fmt.Sprintf("3   ShopApp 0x000000010284f0ac ShopApp_main + %d", offset), "4   ShopApp 0x000000010284ebbc ShopApp_main + 1080", start)
		r.Release = &ingest.Release{Version: version, Build: build}
		return r
	}
	pay := Fingerprint(stripped("1.0", "42", 2344))
	if pay == "" {
		t.Fatal("no fingerprint")
	}

	again := stripped("1.0", "42", 2344)
	again.Crash.StackTrace[1] = "4   ShopApp 0x00000001002f90ac ShopApp_main + 2344"
	again.Crash.StackTrace[2] = "5   ShopApp 0x00000001002f8bbc ShopApp_main + 1080"
	if Fingerprint(again) != pay {
		t.Error("same crash on another run not grouped")
	}
	if Fingerprint(stripped("1.0", "42", 2484)) == pay {
		t.Error("two functions of one build grouped")
	}
	if Fingerprint(stripped("1.1", "42", 2344)) == pay {
		t.Error("offsets of another version grouped")
	}
	if Fingerprint(stripped("1.0", "43", 2344)) == pay {
		t.Error("offsets of another build grouped")
	}

	for name, frames := range map[string][]string{
		"module":    {"0   ShopApp 0x0000000100063bec ShopApp + 31724", "1   ShopApp 0x0000000100069c58 ShopApp + 56408"},
		"redacted":  {"3   ShopApp 0x0000000100063bec <redacted> + 124"},
		"no symbol": {"3   ShopApp 0x0000000100063bec 0x0 + 31724"},
	} {
		a, b := crash("ios", "E", "", frames...), crash("ios", "E", "", frames...)
		b.Release.Version = "9.9"
		if Fingerprint(a) == "" || Fingerprint(a) == Fingerprint(b) {
			t.Errorf("%s: not grouped on the build", name)
		}
	}

	noRelease := stripped("1.0", "42", 2344)
	noRelease.Release = nil
	if fp := Fingerprint(noRelease); fp != "" {
		t.Errorf("no release: got fingerprint %q", fp)
	}

	named := crash("ios", "NSRangeException", "", "3   ShopApp 0x0000000104802e74 $s7ShopApp8CheckoutC3payyyAA4CartVF + 72", "4   ShopApp 0x0000000104804e98 ShopApp_main + 1556")
	other := crash("ios", "NSRangeException", "", "3   ShopApp 0x0000000104802e74 $s7ShopApp8CheckoutC3payyyAA4CartVF + 96", "4   ShopApp 0x0000000104804e98 ShopApp_main + 1800")
	other.Release.Version = "9.9"
	if Fingerprint(named) != Fingerprint(other) {
		t.Error("a stack with names depends on the build")
	}
}

func TestWithoutTrace(t *testing.T) {
	a := crash("ios", "EXC_BAD_ACCESS", "address 0x10 in thread 7")
	b := crash("ios", "EXC_BAD_ACCESS", "address 0x7f in thread 3")
	c := crash("ios", "EXC_BAD_ACCESS", "stack overflow")
	if Fingerprint(a) != Fingerprint(b) {
		t.Error("numbers in the reason are not ignored")
	}
	if Fingerprint(a) == Fingerprint(c) {
		t.Error("different reasons grouped")
	}
	placeholder := crash("ios", "EXC_BAD_ACCESS", "address 0x10 in thread 7", noStackTrace)
	if Fingerprint(placeholder) != Fingerprint(a) {
		t.Error("the SDK's placeholder counts as a frame")
	}
}

func TestNotGrouped(t *testing.T) {
	for name, r := range map[string]*ingest.Report{
		"no crash":      {Platform: "ios", UserInput: &ingest.UserInput{Title: "Pay does nothing"}},
		"no crash type": {Platform: "ios", Crash: &ingest.Crash{Type: " "}},
	} {
		if fp := Fingerprint(r); fp != "" {
			t.Errorf("%s: got fingerprint %q", name, fp)
		}
	}
}

func TestDartFrames(t *testing.T) {
	a := crash("android", "FlutterError", "", "#0      Cart.total (package:shop/cart.dart:10:3)")
	b := crash("android", "FlutterError", "", "#12     Cart.total (package:shop/cart.dart:14:9)")
	if Fingerprint(a) != Fingerprint(b) {
		t.Error("frame index and line numbers are not ignored")
	}

	gap := crash("android", "FlutterError", "", "#0      Cart.total (package:shop/cart.dart:10:3)", "<asynchronous suspension>")
	if Fingerprint(gap) != Fingerprint(a) {
		t.Error("an async gap counts as a frame")
	}
}

// Frames of two unrelated bugs, as the Dart VM prints them: both fail in
// the JSON parser, more than topFrames deep, before reaching the app.
func jsonFailure(app string) *ingest.Report {
	return crash("android", "FlutterError", "",
		"#0      _ChunkedJsonParser.fail (dart:convert-patch/convert_patch.dart:1467:5)",
		"#1      _ChunkedJsonParser.parseNumber (dart:convert-patch/convert_patch.dart:1333:9)",
		"#2      _ChunkedJsonParser.parse (dart:convert-patch/convert_patch.dart:935:22)",
		"#3      _parseJson (dart:convert-patch/convert_patch.dart:35:10)",
		"#4      JsonDecoder.convert (dart:convert/json.dart:641:36)",
		"#5      JsonCodec.decode (dart:convert/json.dart:223:41)",
		"#6      jsonDecode (dart:convert/json.dart:160:12)",
		"#7      "+app,
		"#8      main (dart:isolate-patch/isolate_patch.dart:314:19)")
}

func TestDartSDKFramesAreNotTheApps(t *testing.T) {
	cart := jsonFailure("loadCart (package:shop/cart.dart:3:20)")
	profile := jsonFailure("loadProfile (package:shop/profile.dart:4:23)")
	if Fingerprint(cart) == Fingerprint(profile) {
		t.Error("two bugs behind the Dart SDK frames grouped")
	}
	moved := jsonFailure("loadCart (package:shop/cart.dart:9:1)")
	if Fingerprint(cart) != Fingerprint(moved) {
		t.Error("a line change split one bug")
	}

	widgets := func(app string) *ingest.Report {
		return crash("android", "FlutterError", "",
			"#0      State.setState (package:flutter/src/widgets/framework.dart:1202:6)",
			"#1      _rootRun (dart:async/zone.dart:1399:13)",
			"#2      "+app)
	}
	if Fingerprint(widgets("_CartState.load (package:shop/cart.dart:40:5)")) == Fingerprint(widgets("_ProfileState.load (package:shop/profile.dart:22:5)")) {
		t.Error("two bugs behind the Flutter frames grouped")
	}
}

func TestDartOnlySystemFrames(t *testing.T) {
	a := crash("android", "FlutterError", "", "#0      State.setState (package:flutter/src/widgets/framework.dart:1202:6)")
	b := crash("android", "FlutterError", "", "#0      _rootRun (dart:async/zone.dart:1399:13)")
	if Fingerprint(a) == "" || Fingerprint(a) == Fingerprint(b) {
		t.Error("system frames are not used when there is nothing else")
	}
}

// An obfuscated Flutter trace, as a release build prints it
// (--obfuscate --split-debug-info). The header and the addresses change
// on every run; the offsets after the symbol do not.
func obfuscated(pid, base string, offsets ...string) *ingest.Report {
	frames := []string{
		"*** *** *** *** *** *** *** *** *** *** *** *** *** *** *** ***",
		"pid: " + pid + ", tid: 8439732416, name io.flutter.platform",
		"os: macos arch: arm64 comp: no sim: no",
		"build_id: 'b163fc9a021a373fa6d0efb5da12e35e'",
		"isolate_dso_base: " + base + ", vm_dso_base: " + base,
		"isolate_instructions: " + base + "ec40, vm_instructions: " + base + "0440",
	}
	for i, o := range offsets {
		frames = append(frames, fmt.Sprintf("    #%02d abs 000000011%s%s _kDartIsolateSnapshotInstructions+0x%s", i, base[len(base)-4:], o[len(o)-3:], o))
	}
	frames = append(frames, "    #99 abs 0000000119000000 _kDartVMSnapshotInstructions+0x1")
	return crash("macos", "FlutterError", "", frames...)
}

func TestDartObfuscated(t *testing.T) {
	cart := []string{"39cd3", "39c9f", "460e3", "39cef", "46e73", "17417"}
	first := obfuscated("46659", "119514000", cart...)
	if Fingerprint(first) == "" {
		t.Fatal("no fingerprint")
	}
	if Fingerprint(obfuscated("46663", "119084000", cart...)) != Fingerprint(first) {
		t.Error("the same crash on another run not grouped")
	}

	profile := append([]string{"39c83", "39c4f"}, cart[2:]...)
	if Fingerprint(obfuscated("46659", "119514000", profile...)) == Fingerprint(first) {
		t.Error("two functions of one build grouped")
	}

	other := obfuscated("46659", "119514000", cart...)
	other.Release.Build = "43"
	if Fingerprint(other) == Fingerprint(first) {
		t.Error("offsets of another build grouped")
	}

	other = obfuscated("46659", "119514000", cart...)
	other.Release = nil
	if fp := Fingerprint(other); fp != "" {
		t.Errorf("no release: got fingerprint %q", fp)
	}
}

func TestDartAddressFrames(t *testing.T) {
	// A frame of the engine in an obfuscated trace has no
	// "_kDartIsolateSnapshotInstructions", but it is as nameless.
	trace := func(engine string) *ingest.Report {
		return crash("macos", "FlutterError", "",
			"    #00 abs 0000000119558913 _kDartIsolateSnapshotInstructions+0x39cd3",
			"    #01 abs 00000001195588df "+engine)
	}
	a, b := trace("libflutter.so+0x1234"), trace("libflutter.so+0x9999")
	if Fingerprint(a) == "" || Fingerprint(a) == Fingerprint(b) {
		t.Error("offsets of an engine frame are lost")
	}
	moved := trace("libflutter.so+0x1234")
	moved.Crash.StackTrace[0] = "    #00 abs 0000000100000000 _kDartIsolateSnapshotInstructions+0x39cd3"
	moved.Crash.StackTrace[1] = "    #01 abs 0000000100000010 libflutter.so+0x1234"
	if Fingerprint(a) != Fingerprint(moved) {
		t.Error("the load address of another run splits one bug")
	}
}

func TestAbsIsOnlyAnAddressInDart(t *testing.T) {
	a := crash("android", "E", "", "at com.shop.Money.abs add(Money.kt:3)")
	b := crash("android", "E", "", "at com.shop.Money.abs sub(Money.kt:3)")
	if Fingerprint(a) == Fingerprint(b) {
		t.Error("text after \"abs\" in a non-Dart frame is removed")
	}
}

func TestDartTraceKeepsNativeFrames(t *testing.T) {
	dart := "#0      Cart.pay (package:shop/cart.dart:10:3)"
	a := crash("android", "FlutterError", "", dart, "at com.shop.MainActivity.onMethodCall(MainActivity.kt:40)")
	b := crash("android", "FlutterError", "", dart, "at com.shop.PayPlugin.onMethodCall(PayPlugin.kt:12)")
	if Fingerprint(a) == Fingerprint(b) {
		t.Error("native frames of a Dart trace are dropped")
	}
}

func TestFlutterSDKPackages(t *testing.T) {
	for _, pkg := range []string{"flutter_localizations", "flutter_web_plugins", "flutter_driver", "flutter_test"} {
		// More frames of the SDK than topFrames, before the app.
		trace := func(app string) *ingest.Report {
			var frames []string
			for i := 0; i < topFrames; i++ {
				frames = append(frames, fmt.Sprintf("#%d      Foo.bar%d (package:%s/src/x.dart:1:1)", i, i, pkg))
			}
			return crash("android", "FlutterError", "", append(frames, "#5      "+app)...)
		}
		if Fingerprint(trace("Cart.pay (package:shop/cart.dart:10:3)")) == Fingerprint(trace("Profile.load (package:shop/profile.dart:5:3)")) {
			t.Errorf("%s: its frames count as the app's", pkg)
		}
	}
}

// The VM's code is the engine's, not the app's. Dart prints its symbol as
// _kDartVmSnapshotInstructions. Taken for the app's, its offsets would split
// one bug whenever the engine's frames differ.
func TestDartVMSnapshotFramesAreSystem(t *testing.T) {
	trace := func(vmOffset string) *ingest.Report {
		return crash("macos", "FlutterError", "",
			"    #00 abs 0000000119558913 _kDartVmSnapshotInstructions+0x"+vmOffset,
			"    #01 abs 0000000119558914 _kDartIsolateSnapshotInstructions+0x39cd3",
			"    #02 abs 0000000119558915 _kDartIsolateSnapshotInstructions+0x39c9f")
	}
	a, b := trace("1a2b"), trace("9999")
	if Fingerprint(a) == "" || Fingerprint(a) != Fingerprint(b) {
		t.Error("the VM's frames are taken for the app's")
	}
}
