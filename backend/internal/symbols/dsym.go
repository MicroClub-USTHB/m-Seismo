package symbols

import (
	"archive/zip"
	"bytes"
	"debug/dwarf"
	"debug/macho"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// maxDebugFileSize bounds the debug information of an upload once
// unpacked, all the files of an archive together, so a small archive can't
// make the backend allocate without limit. A variable for the tests.
var maxDebugFileSize int64 = 1 << 30

// A debugImage is the debug information of one binary of an app: the app
// itself or one of its frameworks. It comes from the DWARF file inside a
// dSYM bundle.
type debugImage struct {
	// name is the binary's name, which is also the module in a frame.
	name string
	// textAddr is where the binary expects to be loaded. An offset from the
	// start of the binary is an offset from here.
	textAddr uint64
	symbols  map[string]uint64
	dwarf    *dwarf.Data
}

// openDSYM reads the debug information of an upload: a zipped .dSYM bundle,
// or the DWARF file found in one (Contents/Resources/DWARF/<binary>).
func openDSYM(data []byte) ([]*debugImage, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		// Not an archive: the DWARF file itself.
		img, err := openMachO("", data)
		if err != nil {
			return nil, fmt.Errorf("not a zipped dSYM bundle or a DWARF file: %w", err)
		}
		return []*debugImage{img}, nil
	}

	var images []*debugImage
	budget := maxDebugFileSize
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || !strings.Contains(f.Name, "/DWARF/") {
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
		img, err := openMachO(path.Base(f.Name), content)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f.Name, err)
		}
		images = append(images, img)
	}
	if len(images) == 0 {
		return nil, errors.New("no DWARF file in the archive: expected a .dSYM bundle")
	}
	return images, nil
}

func readZipFile(f *zip.File, limit int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", f.Name, err)
	}
	defer func() { _ = rc.Close() }()
	// One more byte than the limit tells a file that fits from one cut off.
	content, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", f.Name, err)
	}
	if int64(len(content)) > limit {
		return nil, fmt.Errorf("%s is too large", f.Name)
	}
	return content, nil
}

// openMachO reads one DWARF file. A universal file holds one binary per
// processor: iPhones and iPads run arm64, so that one is used when present.
func openMachO(name string, data []byte) (*debugImage, error) {
	file, err := machoFile(data)
	if err != nil {
		return nil, err
	}

	img := &debugImage{name: name, symbols: map[string]uint64{}}
	if text := file.Segment("__TEXT"); text != nil {
		img.textAddr = text.Addr
	}
	if file.Symtab != nil {
		for _, s := range file.Symtab.Syms {
			// Debugging entries (N_STAB) repeat names with other values.
			if s.Type&0xe0 == 0 && s.Value != 0 {
				img.symbols[s.Name] = s.Value
			}
		}
	}
	img.dwarf, err = file.DWARF()
	if err != nil {
		return nil, fmt.Errorf("no debug information: %w", err)
	}
	return img, nil
}

func machoFile(data []byte) (*macho.File, error) {
	if fat, err := macho.NewFatFile(bytes.NewReader(data)); err == nil {
		if len(fat.Arches) == 0 {
			return nil, errors.New("empty universal file")
		}
		for _, arch := range fat.Arches {
			if arch.Cpu == macho.CpuArm64 {
				return arch.File, nil
			}
		}
		return fat.Arches[0].File, nil
	}
	file, err := macho.NewFile(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("not a Mach-O file: %w", err)
	}
	return file, nil
}

// A location is where in the source an address of a binary is.
type location struct {
	function string
	file     string
	line     int
}

// locate finds the source location of an address of the binary.
func (img *debugImage) locate(pc uint64) (location, bool) {
	r := img.dwarf.Reader()
	unit, err := r.SeekPC(pc)
	if err != nil || unit == nil {
		return location{}, false
	}

	var loc location
	if lines, err := img.dwarf.LineReader(unit); err == nil && lines != nil {
		var entry dwarf.LineEntry
		if err := lines.SeekPC(pc, &entry); err == nil && entry.File != nil {
			loc.file = path.Base(entry.File.Name)
			loc.line = entry.Line
		}
	}
	loc.function = img.functionAt(r, pc)
	return loc, loc.file != "" || loc.function != ""
}

// functionAt walks the rest of a compile unit for the function that holds
// pc. r is just past the unit's own entry.
func (img *debugImage) functionAt(r *dwarf.Reader, pc uint64) string {
	for {
		e, err := r.Next()
		if err != nil || e == nil || e.Tag == dwarf.TagCompileUnit {
			return ""
		}
		if e.Tag != dwarf.TagSubprogram {
			continue
		}
		ranges, err := img.dwarf.Ranges(e)
		if err != nil {
			continue
		}
		for _, rg := range ranges {
			if pc >= rg[0] && pc < rg[1] {
				return img.functionName(e)
			}
		}
	}
}

// functionName is the name of a function. The entry with the code often has
// none of its own and points to the declaration that does.
func (img *debugImage) functionName(e *dwarf.Entry) string {
	for range 3 {
		if name, ok := e.Val(dwarf.AttrName).(string); ok && name != "" {
			return name
		}
		ref, ok := e.Val(dwarf.AttrSpecification).(dwarf.Offset)
		if !ok {
			ref, ok = e.Val(dwarf.AttrAbstractOrigin).(dwarf.Offset)
		}
		if !ok {
			return ""
		}
		r := img.dwarf.Reader()
		r.Seek(ref)
		next, err := r.Next()
		if err != nil || next == nil {
			return ""
		}
		e = next
	}
	return ""
}

// "4   MyApp   0x0000000104804e98 MyApp + 418516": the frame's index, the
// binary, the address in memory, then a symbol and the offset from it.
var appleFrame = regexp.MustCompile(`^((\d+)\s+(\S+)\s+0x[0-9a-fA-F]+\s+)(.+?)\s\+\s(\d+)\s*$`)

// symbolicateFrame turns one frame of an Apple stack trace into its function,
// file and line. A frame of a binary without debug information here (the
// system's) comes back as it is, with ok false.
func symbolicateFrame(images []*debugImage, frame string) (string, bool) {
	f := appleFrame.FindStringSubmatch(frame)
	if f == nil {
		return frame, false
	}
	prefix, module, symbol := f[1], f[3], f[4]
	offset, err := strconv.ParseUint(f[5], 10, 64)
	if err != nil {
		return frame, false
	}

	img := imageNamed(images, module)
	if img == nil {
		return frame, false
	}
	pc, ok := img.address(module, symbol, offset)
	if !ok {
		return frame, false
	}
	// Every frame but the first holds the address the call returns to, which
	// can already be the next line. The call itself is just before it.
	if f[2] != "0" && pc > 0 {
		pc--
	}
	loc, ok := img.locate(pc)
	if !ok {
		return frame, false
	}

	function := loc.function
	if function == "" {
		function = symbol
	}
	if loc.file == "" {
		return prefix + function, true
	}
	return fmt.Sprintf("%s%s (%s:%d)", prefix, function, loc.file, loc.line), true
}

func imageNamed(images []*debugImage, module string) *debugImage {
	for _, img := range images {
		// A DWARF file uploaded on its own has no name to check. It still
		// matches, but address only trusts a symbol in it, never an offset
		// from the start of the binary: that would move a frame of the
		// system to an unrelated function of the app.
		if img.name == module || img.name == "" {
			return img
		}
	}
	return nil
}

// address is where in the binary a frame points. A stripped build has no
// symbol to count from, so the offset is from the start of the binary; the
// frame then repeats the binary's name or shows where it was loaded.
func (img *debugImage) address(module, symbol string, offset uint64) (uint64, bool) {
	if img.name != "" && (symbol == module || strings.HasPrefix(symbol, "0x") || strings.TrimLeft(symbol, "_") == "mh_execute_header") {
		return img.textAddr + offset, true
	}
	for _, name := range []string{symbol, "_" + symbol} {
		if addr, ok := img.symbols[name]; ok {
			return addr + offset, true
		}
	}
	return 0, false
}

// symbolicate turns a whole Apple stack trace into readable frames. changed
// is false when none of them could be.
func symbolicate(images []*debugImage, stack []string) (out []string, changed bool) {
	out = make([]string, len(stack))
	for i, frame := range stack {
		var ok bool
		out[i], ok = symbolicateFrame(images, frame)
		changed = changed || ok
	}
	return out, changed
}
