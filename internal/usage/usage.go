// Package usage renders flag help the way the binaries' docs read:
// one flag per block, `--name` in the long form the parser accepts,
// the description word-wrapped to the terminal with a hanging indent,
// and a blank line between entries. It replaces flag.PrintDefaults,
// whose output collapses each usage string into one terminal-wrapped
// line — mid-token breaks, no alignment, no structure (#166).
//
// Declared flag names stay bare (`flag.StringVar(&x, "addr", …)`);
// the `--` rendering happens here, and Go's parser accepts either
// spelling, so nothing about parsing changes. A declared name of one
// character renders single-dash (`-o`), the short-option convention.
//
// Backquotes in a usage string still name the value placeholder
// ("the `delay` to use"), the same rule PrintDefaults follows;
// otherwise the type name is the placeholder (string, int,
// duration). A non-zero default is appended in PrintDefaults's
// `(default X)` form. #NNN issue references and quoted commands in
// the usage text are preserved verbatim — they are the content.
package usage

import (
	"flag"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
)

// DefaultWidth is the wrap width when COLUMNS is unset or unusable.
const DefaultWidth = 78

// Set installs a wrapped, long-form usage on fs. The summary line
// prints first (callers pass the full invocation, e.g. "guildhall
// key issue --member <name> [--keys keys.json]"), then one block per
// declared flag.
func Set(fs *flag.FlagSet, summary string) {
	fs.Usage = func() {
		Fprint(fs.Output(), fs, summary)
	}
}

// SetCommandLine installs the same rendering on flag.CommandLine,
// the package-level set the main binaries parse with. The summary
// is the binary's invocation line.
func SetCommandLine(summary string) {
	flag.Usage = func() {
		Fprint(os.Stderr, flag.CommandLine, summary)
	}
}

// Fprint renders fs's flags to w: the usage line, then one block per
// flag — the long-form name and placeholder on the first line, the
// description wrapped with a hanging indent, a blank line between
// entries. Flags print in lexicographic order, matching
// PrintDefaults, so the listing is stable across builds.
func Fprint(w io.Writer, fs *flag.FlagSet, summary string) {
	limit := width()
	if summary != "" {
		fmt.Fprintf(w, "usage: %s\n", strings.TrimPrefix(summary, "usage: "))
	}
	var flags []*flag.Flag
	fs.VisitAll(func(f *flag.Flag) {
		flags = append(flags, f)
	})
	for _, f := range flags {
		ph, text := placeholder(f)
		fmt.Fprintf(w, "\n  %s\n", renderName(f, ph))
		for _, line := range wrap(text, 8, limit) {
			fmt.Fprintln(w, line)
		}
		if d := renderDefault(f); d != "" {
			for _, line := range wrap(d, 8, limit) {
				fmt.Fprintln(w, line)
			}
		}
	}
}

// width reads the terminal width the way CLI tools conventionally
// do: COLUMNS, or the default.
func width() int {
	w := DefaultWidth
	if c := os.Getenv("COLUMNS"); c != "" {
		if n := digits(c); n >= 20 && n <= 400 {
			w = n
		}
	}
	return w
}

// digits parses a non-negative integer, -1 on anything else.
func digits(s string) int {
	n := 0
	if s == "" {
		return -1
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return -1
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// renderName is one flag's first line: the long form plus the value
// placeholder. Single-character names keep the short-option dash.
func renderName(f *flag.Flag, ph string) string {
	prefix := "--"
	if len(f.Name) == 1 {
		prefix = "-"
	}
	if ph != "" {
		return prefix + f.Name + " " + ph
	}
	return prefix + f.Name
}

// placeholder is the value's display name: a backquoted word in the
// usage text (consumed from it, PrintDefaults's rule, kept verbatim
// — no case change), else the flag's type name. Booleans take no
// placeholder. The second return is the consumed text.
func placeholder(f *flag.Flag) (string, string) {
	usage := f.Usage
	for {
		start := strings.IndexRune(usage, '`')
		if start < 0 {
			break
		}
		rest := usage[start+1:]
		end := strings.IndexRune(rest, '`')
		if end < 0 {
			break
		}
		name := rest[:end]
		usage = usage[:start] + name + rest[end+1:]
		if name != "" {
			return name, usage
		}
	}
	if _, ok := f.Value.(interface{ IsBoolFlag() bool }); ok {
		return "", usage
	}
	return typeName(f), usage
}

// typeName is the flag's value type, the placeholder PrintDefaults
// prints when the usage text carries no backquoted name.
func typeName(f *flag.Flag) string {
	typ := reflect.TypeOf(f.Value)
	if typ == nil || typ.Kind() != reflect.Pointer {
		return ""
	}
	switch typ.Elem().Name() {
	case "stringValue":
		return "string"
	case "intValue", "int64Value":
		return "int"
	case "uintValue", "uint64Value":
		return "uint"
	case "float64Value":
		return "float"
	case "durationValue":
		return "duration"
	default:
		return "value"
	}
}

// renderDefault is the `(default X)` suffix, printed when the
// default is not the zero value — PrintDefaults's rule, kept so a
// flag at its default stays quiet.
func renderDefault(f *flag.Flag) string {
	if isZeroValue(f, f.DefValue) {
		return ""
	}
	// flag's string value type is unexported; the concrete type's
	// name is the only stable tell.
	typ := reflect.TypeOf(f.Value)
	if typ != nil && typ.Kind() == reflect.Pointer &&
		typ.Elem().Name() == "stringValue" {
		return fmt.Sprintf("(default %q)", f.DefValue)
	}
	return fmt.Sprintf("(default %v)", f.DefValue)
}

// isZeroValue mirrors flag's own check: the String() of a zero of
// the flag value's concrete type, compared against the default. A
// value that cannot be zeroed reports non-zero (its default shows).
func isZeroValue(f *flag.Flag, value string) (zero bool) {
	typ := reflect.TypeOf(f.Value)
	if typ == nil || typ.Kind() != reflect.Pointer {
		return false
	}
	zv, ok := reflect.New(typ.Elem()).Interface().(flag.Value)
	if !ok {
		return false
	}
	// A custom Value whose String panics on the zero instance is
	// flag's own hazard too; report non-zero rather than crash the
	// help rendering.
	defer func() {
		if recover() != nil {
			zero = false
		}
	}()
	return zv.String() == value
}

// wrap hard-wraps one paragraph of already-single-spaced text to
// width, indenting every line but the first by indent spaces. Words
// longer than the line stand alone — a break inside a token is the
// unreadable shape this package exists to prevent. Widths count
// bytes, not runes: usage text's multibyte characters (→, —, §)
// under-fill the line rather than overflow it, the safe direction.
func wrap(text string, indent, width int) []string {
	pad := strings.Repeat(" ", indent)
	var lines []string
	line := pad
	for _, word := range strings.Fields(text) {
		switch {
		case len(line) == indent:
			line += word
		case len(line)+1+len(word) <= width:
			line += " " + word
		default:
			lines = append(lines, line)
			line = pad + word
		}
	}
	if len(line) > indent {
		lines = append(lines, line)
	}
	return lines
}

// unwrap normalizes a usage string's newlines and runs of spaces
// into one paragraph — the multi-line strings the flags declare read
// as sentences, not as layout.
func unwrap(text string) string {
	return strings.Join(strings.Fields(text), " ")
}
