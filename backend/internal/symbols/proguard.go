package symbols

import (
	"bufio"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// A mapping is a parsed R8 or ProGuard mapping file (mapping.txt): for each
// obfuscated class, its real name, its source file and its methods.
type mapping struct {
	classes map[string]*mappedClass
}

type mappedClass struct {
	name string
	// file is the source file R8 recorded for the class, "" when it did not.
	file    string
	methods map[string][]mappedMethod
}

// A mappedMethod is one line of a class in the mapping. Lines is the range
// of line numbers the obfuscated method reports, Orig the range they stand
// for in the source. A method inlined into another has several entries with
// the same Lines, the innermost first.
type mappedMethod struct {
	// class is the class the code is from when it was inlined from another
	// one, "" for the class the entry is under.
	class string
	name  string
	lines lineRange
	orig  lineRange
}

type lineRange struct {
	from, to int
	set      bool
}

func (r lineRange) contains(line int) bool {
	return r.set && line >= r.from && line <= r.to
}

var (
	// "com.example.app.Checkout -> a.b.c:"
	classLine = regexp.MustCompile(`^(\S+) -> (\S+):$`)
	// "    1:3:void pay(int):88:90 -> a", with the ranges on both sides
	// optional: "    void pay(int) -> a", "    1:3:void pay(int) -> a".
	methodLine = regexp.MustCompile(`^\s+(?:(\d+):(\d+):)?\S+ ([^\s(]+)\([^)]*\)(?::(\d+)(?::(\d+))?)? -> (\S+)$`)
	// `# {"id":"sourceFile","fileName":"Checkout.kt"}`
	sourceFileLine = regexp.MustCompile(`^\s*#\s*\{.*"id"\s*:\s*"sourceFile".*"fileName"\s*:\s*"([^"]+)"`)
)

// parseMapping reads a mapping file. Lines it doesn't understand (fields,
// comments, other metadata) are skipped: what matters is classes and methods.
func parseMapping(r io.Reader) (*mapping, error) {
	m := &mapping{classes: map[string]*mappedClass{}}
	var current *mappedClass

	sc := bufio.NewScanner(r)
	// R8 writes long lines for methods with many parameters.
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if c := classLine.FindStringSubmatch(line); c != nil {
			current = &mappedClass{name: c[1], methods: map[string][]mappedMethod{}}
			m.classes[c[2]] = current
			continue
		}
		if current == nil {
			continue
		}
		if f := sourceFileLine.FindStringSubmatch(line); f != nil {
			current.file = f[1]
			continue
		}
		if f := methodLine.FindStringSubmatch(line); f != nil {
			current.methods[f[6]] = append(current.methods[f[6]], newMappedMethod(f))
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read mapping: %w", err)
	}
	if len(m.classes) == 0 {
		return nil, fmt.Errorf("no classes found: not an R8 or ProGuard mapping file")
	}
	return m, nil
}

func newMappedMethod(f []string) mappedMethod {
	method := mappedMethod{name: f[3]}
	// An inlined method is written with its class: "com.example.Util.check".
	if i := strings.LastIndexByte(method.name, '.'); i >= 0 {
		method.class, method.name = method.name[:i], method.name[i+1:]
	}
	if f[1] != "" {
		method.lines = lineRange{from: atoi(f[1]), to: atoi(f[2]), set: true}
	}
	if f[4] != "" {
		method.orig = lineRange{from: atoi(f[4]), to: atoi(f[4]), set: true}
		if f[5] != "" {
			method.orig.to = atoi(f[5])
		}
	}
	return method
}

// atoi is for digits a regexp already checked.
func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// "at a.b.c.a(SourceFile:12)", with or without "at", a file or a line.
var javaFrame = regexp.MustCompile(`^(\s*(?:at\s+)?)([\w$.]+)\.([\w$<>]+)\(([^:()]*)(?::(\d+))?\)\s*$`)

// retraceFrame turns one obfuscated frame into the frames it stands for,
// innermost first: more than one when R8 inlined methods into it. A frame of
// a class the mapping doesn't know (the system, a library that was kept) comes
// back as it is, with ok false.
func (m *mapping) retraceFrame(frame string) (frames []string, ok bool) {
	f := javaFrame.FindStringSubmatch(frame)
	if f == nil {
		return []string{frame}, false
	}
	prefix, className, methodName := f[1], f[2], f[3]
	class, known := m.classes[className]
	if !known {
		return []string{frame}, false
	}

	line, hasLine := 0, f[5] != ""
	if hasLine {
		line = atoi(f[5])
	}

	for _, method := range class.matching(methodName, line, hasLine) {
		owner := class.name
		file := class.file
		if method.class != "" {
			// Inlined from another class, which has its own source file.
			owner = method.class
			file = ""
		}
		if file == "" {
			file = sourceFileOf(owner)
		}
		at := file
		if l, known := method.sourceLine(line, hasLine); known {
			at = file + ":" + strconv.Itoa(l)
		}
		frames = append(frames, fmt.Sprintf("%s%s.%s(%s)", prefix, owner, method.name, at))
	}
	if len(frames) == 0 {
		// The class is known but not this method (kept as it is, or the
		// mapping is from another build): the class name alone still helps.
		at := f[4]
		if hasLine {
			at += ":" + f[5]
		}
		return []string{fmt.Sprintf("%s%s.%s(%s)", prefix, class.name, methodName, at)}, true
	}
	return frames, true
}

// matching returns the entries an obfuscated method and line stand for.
func (c *mappedClass) matching(name string, line int, hasLine bool) []mappedMethod {
	candidates := c.methods[name]
	if hasLine {
		var inRange []mappedMethod
		for _, m := range candidates {
			if m.lines.contains(line) {
				inRange = append(inRange, m)
			}
		}
		if len(inRange) > 0 {
			return inRange
		}
	}
	// Without a line that matches, only one candidate is a safe answer.
	// Overloads share one obfuscated name, so several means we can't tell.
	names := map[string]bool{}
	for _, m := range candidates {
		names[m.class+"."+m.name] = true
	}
	if len(names) == 1 {
		return candidates[:1]
	}
	return nil
}

// sourceLine is the line in the source for an obfuscated line.
func (m mappedMethod) sourceLine(line int, hasLine bool) (int, bool) {
	switch {
	case !m.orig.set:
		// R8 kept the line numbers of this method as they were.
		return line, hasLine && m.lines.contains(line)
	case m.orig.from == m.orig.to || !hasLine || !m.lines.contains(line):
		return m.orig.from, true
	default:
		return m.orig.from + (line - m.lines.from), true
	}
}

// sourceFileOf guesses the file of a class R8 recorded no file for, the way
// retrace does: the outer class, in Kotlin when its name says so.
func sourceFileOf(class string) string {
	name := class[strings.LastIndexByte(class, '.')+1:]
	if i := strings.IndexByte(name, '$'); i > 0 {
		name = name[:i]
	}
	if strings.HasSuffix(name, "Kt") {
		return strings.TrimSuffix(name, "Kt") + ".kt"
	}
	return name + ".java"
}

// retraceClass is the real name of an obfuscated class, e.g. the type of the
// exception that was thrown.
func (m *mapping) retraceClass(name string) (string, bool) {
	c, ok := m.classes[strings.TrimSpace(name)]
	if !ok {
		return name, false
	}
	return c.name, true
}

// retrace turns a whole stack trace back into readable frames. changed is
// false when the mapping knew none of them.
func (m *mapping) retrace(stack []string) (out []string, changed bool) {
	out = make([]string, 0, len(stack))
	for _, frame := range stack {
		frames, ok := m.retraceFrame(frame)
		out = append(out, frames...)
		changed = changed || ok
	}
	return out, changed
}
