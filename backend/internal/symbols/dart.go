package symbols

import (
	"archive/zip"
	"bytes"
	"debug/dwarf"
	"debug/elf"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/ingest"
)

// A dartImage is the symbols file of one build of a Flutter app for one
// processor, the file `flutter build --split-debug-info` writes
// (app.android-arm64.symbols): an ELF file with the DWARF of the snapshot.
//
// An obfuscated release build prints frames as
// "#00 abs 0000000119558913 _kDartIsolateSnapshotInstructions+0x39cd3": an
// offset from the start of the code snapshot, with no name left in it.
type dartImage struct {
	// arch is the processor, as the trace header names it: arm64, arm, x64...
	arch string
	// buildID is the build's id as the header prints it, "" when the file has
	// none (a file for macOS and iOS has not).
	buildID string
	// isolate and vm are where the two code snapshots start in the file.
	isolate, vm uint64
	isolateSize uint64
	vmSize      uint64

	// mu guards what is read from the DWARF after opening: the image is
	// shared by the reports of a build that are being processed together,
	// and debug/dwarf makes no promise about concurrent use.
	mu    sync.Mutex
	data  *dwarf.Data
	funcs []dartFunc
	names map[dwarf.Offset]string
	// tables are the line tables already opened, by unit.
	tables map[dwarf.Offset]*lineTable
}

// A lineTable is the line program of one unit, opened once.
type lineTable struct {
	reader *dwarf.LineReader
	files  []*dwarf.LineFile
}

// A dartFunc is a function that has code: the range of its addresses, and
// where to find it in the DWARF.
type dartFunc struct {
	low, high uint64
	offset    dwarf.Offset
	unit      dwarf.Offset
}

// openDart reads the upload of a Dart symbols file: one file, or a zip with
// the files of several processors.
func openDart(data []byte) ([]*dartImage, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		img, err := openDartELF(data)
		if err != nil {
			return nil, fmt.Errorf("not a Flutter symbols file or a zip of them: %w", err)
		}
		return []*dartImage{img}, nil
	}

	var images []*dartImage
	budget := maxDebugFileSize
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || !strings.HasSuffix(f.Name, ".symbols") || isArchiveJunk(f.Name) {
			continue
		}
		if f.UncompressedSize64 > math.MaxInt64 || int64(f.UncompressedSize64) > budget {
			return nil, fmt.Errorf("%s is too large", f.Name)
		}
		content, err := readZipFile(f, budget)
		if err != nil {
			return nil, err
		}
		budget -= int64(len(content))
		img, err := openDartELF(content)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f.Name, err)
		}
		images = append(images, img)
	}
	if len(images) == 0 {
		return nil, errors.New("no .symbols file in the archive")
	}
	return images, nil
}

// isArchiveJunk is an entry a file manager adds to a zip: the resource fork
// Finder keeps under __MACOSX/, named like the file it belongs to.
func isArchiveJunk(name string) bool {
	return strings.HasPrefix(name, "__MACOSX/") || strings.HasPrefix(path.Base(name), "._")
}

func openDartELF(data []byte) (*dartImage, error) {
	f, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	img := &dartImage{arch: archOf(f), names: map[dwarf.Offset]string{}, tables: map[dwarf.Offset]*lineTable{}}

	syms, _ := f.Symbols()
	dyn, _ := f.DynamicSymbols()
	for _, s := range append(syms, dyn...) {
		switch {
		case s.Name == "_kDartIsolateSnapshotInstructions":
			img.isolate, img.isolateSize = s.Value, s.Size
		case strings.EqualFold(s.Name, "_kDartVmSnapshotInstructions"):
			img.vm, img.vmSize = s.Value, s.Size
		}
	}
	if img.isolateSize == 0 {
		return nil, errors.New("no code snapshot in it: expected the .symbols file of a Flutter build")
	}
	img.buildID = buildID(f)

	img.data, err = f.DWARF()
	if err != nil {
		return nil, fmt.Errorf("no debug information: %w", err)
	}
	if err := img.index(); err != nil {
		return nil, err
	}
	return img, nil
}

// archOf names the processor the way a trace header does.
func archOf(f *elf.File) string {
	switch f.Machine {
	case elf.EM_AARCH64:
		return "arm64"
	case elf.EM_ARM:
		return "arm"
	case elf.EM_X86_64:
		return "x64"
	case elf.EM_386:
		return "ia32"
	case elf.EM_RISCV:
		if f.Class == elf.ELFCLASS32 {
			return "riscv32"
		}
		return "riscv64"
	default:
		return ""
	}
}

// buildID is the GNU build id note of the file as hex, or "".
func buildID(f *elf.File) string {
	s := f.Section(".note.gnu.build-id")
	if s == nil {
		return ""
	}
	b, err := s.Data()
	if err != nil || len(b) < 12 {
		return ""
	}
	order := f.ByteOrder
	nameSize, descSize := int(order.Uint32(b[0:4])), int(order.Uint32(b[4:8]))
	start := 12 + (nameSize+3)&^3
	if descSize == 0 || start+descSize > len(b) {
		return ""
	}
	return hex.EncodeToString(b[start : start+descSize])
}

// index lists the functions that have code, so an address finds its
// function without reading the whole file again.
func (img *dartImage) index() error {
	r := img.data.Reader()
	var unit dwarf.Offset
	for {
		e, err := r.Next()
		if err != nil {
			return fmt.Errorf("read the debug information: %w", err)
		}
		if e == nil {
			break
		}
		switch e.Tag {
		case dwarf.TagCompileUnit:
			unit = e.Offset
		case dwarf.TagSubprogram:
			ranges, err := img.data.Ranges(e)
			if err == nil {
				for _, rg := range ranges {
					img.funcs = append(img.funcs, dartFunc{low: rg[0], high: rg[1], offset: e.Offset, unit: unit})
				}
			}
			r.SkipChildren()
		default:
			r.SkipChildren()
		}
	}
	sort.Slice(img.funcs, func(i, j int) bool { return img.funcs[i].low < img.funcs[j].low })
	return nil
}

// A dartFrame is one function of the source and where in it the code was.
type dartFrame struct {
	function string
	file     string
	line     int
	column   int
}

// resolve returns the frames of an address in the file, the innermost first:
// the function that holds the code, then the functions it was inlined into.
func (img *dartImage) resolve(pc uint64, returnAddress bool) []dartFrame {
	if returnAddress && pc > 0 {
		// The address a call returns to can already be the next line.
		pc--
	}
	img.mu.Lock()
	defer img.mu.Unlock()

	i := sort.Search(len(img.funcs), func(i int) bool { return img.funcs[i].low > pc }) - 1
	if i < 0 || pc >= img.funcs[i].high {
		return nil
	}
	fn := img.funcs[i]

	r := img.data.Reader()
	r.Seek(fn.offset)
	top, err := r.Next()
	if err != nil || top == nil {
		return nil
	}

	// Outermost first: the function, then each call inlined at pc.
	type level struct {
		name string
		// where the next, inner level was called from
		callFile int64
		callLine int64
		callCol  int64
	}
	levels := []level{{name: img.nameOf(top)}}
	// walk looks in the children of the entry just read for the call inlined
	// at pc, and reports whether it found one. A call can sit in a block.
	var walk func() bool
	walk = func() bool {
		for {
			e, err := r.Next()
			if err != nil || e == nil || e.Tag == 0 {
				return false
			}
			switch {
			case e.Tag == dwarf.TagLexDwarfBlock && img.covers(e, pc):
				if e.Children && walk() {
					return true
				}
			case e.Tag == dwarf.TagInlinedSubroutine && img.covers(e, pc):
				cf, _ := e.Val(dwarf.AttrCallFile).(int64)
				cl, _ := e.Val(dwarf.AttrCallLine).(int64)
				cc, _ := e.Val(dwarf.AttrCallColumn).(int64)
				levels[len(levels)-1].callFile, levels[len(levels)-1].callLine, levels[len(levels)-1].callCol = cf, cl, cc
				levels = append(levels, level{name: img.nameOf(e)})
				if e.Children {
					walk()
				}
				return true
			default:
				if e.Children {
					r.SkipChildren()
				}
			}
		}
	}
	if top.Children {
		walk()
	}

	// The line table of the unit.
	var files []*dwarf.LineFile
	var entry dwarf.LineEntry
	haveEntry := false
	if lt := img.table(fn.unit); lt != nil {
		haveEntry = lt.reader.SeekPC(pc, &entry) == nil
		files = lt.files
	}
	fileName := func(i int64) string {
		if i >= 0 && int(i) < len(files) && files[i] != nil {
			return files[i].Name
		}
		return ""
	}

	// Innermost first.
	var out []dartFrame
	for k := len(levels) - 1; k >= 0; k-- {
		f := dartFrame{function: levels[k].name}
		if k == len(levels)-1 {
			if haveEntry && entry.File != nil {
				f.file, f.line, f.column = entry.File.Name, entry.Line, entry.Column
			}
		} else {
			f.file, f.line, f.column = fileName(levels[k].callFile), int(levels[k].callLine), int(levels[k].callCol)
		}
		out = append(out, f)
	}
	return out
}

// table opens the line program of a unit, once.
func (img *dartImage) table(unit dwarf.Offset) *lineTable {
	if lt, ok := img.tables[unit]; ok {
		return lt
	}
	var lt *lineTable
	ur := img.data.Reader()
	ur.Seek(unit)
	if e, err := ur.Next(); err == nil && e != nil {
		if lr, err := img.data.LineReader(e); err == nil && lr != nil {
			lt = &lineTable{reader: lr, files: lr.Files()}
		}
	}
	img.tables[unit] = lt
	return lt
}

// covers reports whether the code of an entry holds pc.
func (img *dartImage) covers(e *dwarf.Entry, pc uint64) bool {
	ranges, err := img.data.Ranges(e)
	if err != nil {
		return false
	}
	for _, rg := range ranges {
		if pc >= rg[0] && pc < rg[1] {
			return true
		}
	}
	return false
}

// nameOf is the function an entry stands for: its own name, or the name of
// the entry it is a copy of.
func (img *dartImage) nameOf(e *dwarf.Entry) string {
	if n, ok := e.Val(dwarf.AttrName).(string); ok && n != "" {
		return n
	}
	origin, ok := e.Val(dwarf.AttrAbstractOrigin).(dwarf.Offset)
	if !ok {
		return ""
	}
	if n, ok := img.names[origin]; ok {
		return n
	}
	r := img.data.Reader()
	r.Seek(origin)
	o, err := r.Next()
	name := ""
	if err == nil && o != nil {
		name, _ = o.Val(dwarf.AttrName).(string)
	}
	img.names[origin] = name
	return name
}

var (
	// "#00 abs 0000000119558913 _kDartIsolateSnapshotInstructions+0x39cd3",
	// with a "virt <address>" between the two in newer builds.
	dartCodeFrame = regexp.MustCompile(`^\s*#\d+\s+abs\s+[0-9a-fA-F]+\s+(?:virt\s+[0-9a-fA-F]+\s+)?(_kDart(Isolate|Vm|VM)SnapshotInstructions)\+0x([0-9a-fA-F]+)\s*$`)
	dartArch      = regexp.MustCompile(`\barch:\s*(\S+)`)
	dartBuildID   = regexp.MustCompile(`^\s*build_id:\s*'([0-9a-fA-F]+)'`)
	dartIndex     = regexp.MustCompile(`^(\s*)#\d+(\s+)`)
)

// isObfuscatedDart reports whether a stack is an obfuscated Dart trace, one
// that needs the symbols file of its build.
func isObfuscatedDart(stack []string) bool {
	for _, l := range stack {
		if dartCodeFrame.MatchString(l) {
			return true
		}
	}
	return false
}

// imageFor picks the file of the build and processor a trace is from. With
// a doubt it picks none: a wrong file would give wrong names and lines.
func imageFor(images []*dartImage, stack []string) *dartImage {
	var arch, id string
	for _, l := range stack {
		if m := dartArch.FindStringSubmatch(l); m != nil && arch == "" {
			arch = m[1]
		}
		if m := dartBuildID.FindStringSubmatch(l); m != nil && id == "" {
			id = strings.ToLower(m[1])
		}
	}
	var found []*dartImage
	for _, img := range images {
		if id != "" && img.buildID != "" && img.buildID != id {
			continue
		}
		if arch != "" && img.arch != "" && img.arch != arch {
			continue
		}
		found = append(found, img)
	}
	if len(found) != 1 {
		return nil
	}
	return found[0]
}

// symbolicateDart turns the frames of an obfuscated Dart trace into
// functions, files and lines. Lines that are not frames (the header, the
// async gaps) stay, and so does a frame the file can't place.
func symbolicateDart(images []*dartImage, stack []string) (out []string, changed bool) {
	img := imageFor(images, stack)
	if img == nil {
		return stack, false
	}

	n := 0
	first := true
	for _, line := range stack {
		m := dartCodeFrame.FindStringSubmatch(line)
		if m == nil {
			out = append(out, line)
			if strings.Contains(line, "<asynchronous suspension>") {
				// What follows an async gap is where the code resumed, not
				// the place of a call.
				first = true
			}
			continue
		}
		offset, err := strconv.ParseUint(m[3], 16, 64)
		base, size := img.isolate, img.isolateSize
		if m[2] != "Isolate" {
			base, size = img.vm, img.vmSize
		}
		var frames []dartFrame
		if err == nil && offset < size {
			frames = img.resolve(base+offset, !first)
		}
		first = false
		if len(frames) == 0 {
			out = append(out, dartIndex.ReplaceAllString(line, fmt.Sprintf("${1}#%d${2}", n)))
			n++
			continue
		}
		changed = true
		for _, f := range frames {
			out = append(out, fmt.Sprintf("#%-7d%s", n, f.String()))
			n++
		}
	}
	return out, changed
}

// String is a frame as Dart prints it: "loadCart (package:shop/cart.dart:4:20)".
func (f dartFrame) String() string {
	name := f.function
	if name == "" {
		name = "<unknown>"
	}
	file := dartURI(f.file)
	switch {
	case file == "":
		return name
	case f.line <= 0:
		return fmt.Sprintf("%s (%s)", name, file)
	case f.column <= 0:
		return fmt.Sprintf("%s (%s:%d)", name, file, f.line)
	default:
		return fmt.Sprintf("%s (%s:%d:%d)", name, file, f.line, f.column)
	}
}

var (
	pubCache   = regexp.MustCompile(`/hosted/[^/]+/([A-Za-z0-9_]+)-[^/]+/lib/(.+)$`)
	flutterPkg = regexp.MustCompile(`/packages/(flutter[A-Za-z0-9_]*)/lib/(.+)$`)
)

// engineUIFiles are the files of the engine's lib/ui, the dart:ui library.
var engineUIFiles = map[string]bool{
	"annotations.dart": true, "channel_buffers.dart": true, "compositing.dart": true,
	"geometry.dart": true, "hash_codes.dart": true, "hooks.dart": true,
	"isolate_name_server.dart": true, "key.dart": true, "lerp.dart": true,
	"math.dart": true, "natives.dart": true, "painting.dart": true,
	"platform_dispatcher.dart": true, "platform_isolate.dart": true, "plugins.dart": true,
	"pointer.dart": true, "semantics.dart": true, "setup_hooks.dart": true,
	"text.dart": true, "ui.dart": true, "window.dart": true,
}

// dartURI gives a source path the form Dart uses for it: dart: for the SDK
// and the engine, package: for the Flutter framework and pub packages, so
// they tell the app's own code from the rest. The app's files stay as they
// are in the symbols file.
func dartURI(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	switch {
	case p == "":
		return ""
	case strings.HasPrefix(p, "dart:") || strings.HasPrefix(p, "package:"):
		return p
	}
	if i := strings.Index(p, "third_party/dart/sdk/lib/"); i >= 0 {
		return "dart:" + p[i+len("third_party/dart/sdk/lib/"):]
	}
	if name, ok := strings.CutPrefix(p, "lib/ui/"); ok && engineUIFiles[name] {
		// The engine's files have no directory above them, and an app can
		// have a lib/ui of its own.
		return "dart:ui/" + name
	}
	if m := flutterPkg.FindStringSubmatch(p); m != nil {
		return "package:" + m[1] + "/" + m[2]
	}
	if m := pubCache.FindStringSubmatch(p); m != nil {
		return "package:" + m[1] + "/" + m[2]
	}
	return path.Clean(p)
}

type dartTranslator struct{ images []*dartImage }

func (t dartTranslator) translate(c *ingest.Crash) bool {
	stack, changed := symbolicateDart(t.images, c.StackTrace)
	if changed {
		c.StackTrace = stack
	}
	return changed
}
