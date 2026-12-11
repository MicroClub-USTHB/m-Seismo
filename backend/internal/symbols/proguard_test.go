package symbols

import (
	"reflect"
	"strings"
	"testing"
)

// A cut-down mapping.txt the way R8 writes it: a header, a source file
// comment, fields, kept line numbers, shifted line numbers and an inlined call.
const testMapping = `# compiler: R8
# compiler_version: 8.5.35
# {"id":"com.android.tools.r8.mapping","version":"2.2"}
com.example.app.ProfileFragment -> a.b.c:
# {"id":"sourceFile","fileName":"ProfileFragment.kt"}
    int retries -> a
    1:3:void onResume():88:90 -> a
    4:4:void com.example.app.util.Checks.requireAttached(android.content.Context):17:17 -> a
    4:4:void onResume():92 -> a
    void onPause() -> b
    5:9:void load(int) -> c
    void save(int) -> d
    void save(java.lang.String) -> d
com.example.app.CheckoutKt -> a.b.d:
    1:1:void pay(int):40:40 -> a
com.example.app.PaymentException -> a.b.e:
    void <init>(java.lang.String) -> <init>
`

func parseTestMapping(t *testing.T) *mapping {
	t.Helper()
	m, err := parseMapping(strings.NewReader(testMapping))
	if err != nil {
		t.Fatalf("parseMapping: %v", err)
	}
	return m
}

func TestRetraceFrame(t *testing.T) {
	m := parseTestMapping(t)

	tests := []struct {
		name  string
		frame string
		want  []string
		ok    bool
	}{
		{
			name:  "line inside a shifted range",
			frame: "a.b.c.a(SourceFile:2)",
			want:  []string{"com.example.app.ProfileFragment.onResume(ProfileFragment.kt:89)"},
			ok:    true,
		},
		{
			name:  "the at prefix is kept",
			frame: "\tat a.b.c.a(SourceFile:1)",
			want:  []string{"\tat com.example.app.ProfileFragment.onResume(ProfileFragment.kt:88)"},
			ok:    true,
		},
		{
			name:  "an inlined call gives both frames, innermost first",
			frame: "a.b.c.a(SourceFile:4)",
			want: []string{
				"com.example.app.util.Checks.requireAttached(Checks.java:17)",
				"com.example.app.ProfileFragment.onResume(ProfileFragment.kt:92)",
			},
			ok: true,
		},
		{
			name:  "line numbers R8 kept as they were",
			frame: "a.b.c.c(SourceFile:7)",
			want:  []string{"com.example.app.ProfileFragment.load(ProfileFragment.kt:7)"},
			ok:    true,
		},
		{
			name:  "a method without line numbers",
			frame: "a.b.c.b(Unknown Source)",
			want:  []string{"com.example.app.ProfileFragment.onPause(ProfileFragment.kt)"},
			ok:    true,
		},
		{
			name:  "overloads under one name keep that name",
			frame: "a.b.c.d(SourceFile:3)",
			want:  []string{"com.example.app.ProfileFragment.save(ProfileFragment.kt)"},
			ok:    true,
		},
		{
			name:  "a Kotlin file class gets a .kt file",
			frame: "a.b.d.a(SourceFile:1)",
			want:  []string{"com.example.app.CheckoutKt.pay(Checkout.kt:40)"},
			ok:    true,
		},
		{
			name:  "a method the mapping doesn't list keeps its name",
			frame: "a.b.c.zz(SourceFile:9)",
			want:  []string{"com.example.app.ProfileFragment.zz(SourceFile:9)"},
			ok:    true,
		},
		{
			name:  "a class the mapping doesn't know is left alone",
			frame: "androidx.fragment.app.Fragment.performResume(Fragment.java:3180)",
			want:  []string{"androidx.fragment.app.Fragment.performResume(Fragment.java:3180)"},
			ok:    false,
		},
		{
			name:  "a line that isn't a frame is left alone",
			frame: "Caused by: a.b.e: card declined",
			want:  []string{"Caused by: a.b.e: card declined"},
			ok:    false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := m.retraceFrame(tt.frame)
			if !reflect.DeepEqual(got, tt.want) || ok != tt.ok {
				t.Errorf("retraceFrame(%q) = %q, %v; want %q, %v", tt.frame, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestRetraceStack(t *testing.T) {
	m := parseTestMapping(t)

	got, changed := m.retrace([]string{
		"a.b.c.a(SourceFile:4)",
		"androidx.fragment.app.Fragment.performResume(Fragment.java:3180)",
	})
	want := []string{
		"com.example.app.util.Checks.requireAttached(Checks.java:17)",
		"com.example.app.ProfileFragment.onResume(ProfileFragment.kt:92)",
		"androidx.fragment.app.Fragment.performResume(Fragment.java:3180)",
	}
	if !changed || !reflect.DeepEqual(got, want) {
		t.Errorf("retrace = %q, %v; want %q, true", got, changed, want)
	}

	system := []string{"java.lang.Thread.run(Thread.java:1012)"}
	if got, changed := m.retrace(system); changed || !reflect.DeepEqual(got, system) {
		t.Errorf("retrace of system frames = %q, %v; want them unchanged", got, changed)
	}
}

func TestRetraceClass(t *testing.T) {
	m := parseTestMapping(t)

	if got, ok := m.retraceClass("a.b.e"); !ok || got != "com.example.app.PaymentException" {
		t.Errorf("retraceClass(a.b.e) = %q, %v", got, ok)
	}
	if got, ok := m.retraceClass("java.lang.IllegalStateException"); ok || got != "java.lang.IllegalStateException" {
		t.Errorf("retraceClass of an unknown class = %q, %v; want it unchanged", got, ok)
	}
}

func TestParseMappingRejectsOtherFiles(t *testing.T) {
	if _, err := parseMapping(strings.NewReader("not a mapping file\n")); err == nil {
		t.Error("parseMapping accepted a file without classes")
	}
}
