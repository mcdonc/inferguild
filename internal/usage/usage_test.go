package usage

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestFprint is the table the package's rendering contract is
// pinned by: the summary line, one block per flag in
// lexicographic order, the description wrapped to COLUMNS with the
// block indent, backquote placeholders, printed defaults, and the
// single-dash spelling of one-character names.
func TestFprint(t *testing.T) {
	for _, tc := range []struct {
		name    string
		columns string
		summary string
		add     func(fs *flag.FlagSet)
		want    string
	}{
		{
			name:    "the description wraps at the width",
			columns: "40",
			summary: "prog",
			add: func(fs *flag.FlagSet) {
				fs.String("addr", "", "the address to listen on, "+
					"worded long enough that the wrap must break"+
					" the line")
			},
			want: "usage: prog\n" +
				"\n  --addr string\n" +
				"        the address to listen on, worded\n" +
				"        long enough that the wrap must\n" +
				"        break the line\n",
		},
		{
			name:    "backquotes name the placeholder",
			columns: "40",
			summary: "prog",
			add: func(fs *flag.FlagSet) {
				fs.String("delay", "", "the `delay` to use between runs")
			},
			want: "usage: prog\n" +
				"\n  --delay delay\n" +
				"        the delay to use between runs\n",
		},
		{
			name:    "empty backquotes fall through to the type name",
			columns: "40",
			summary: "prog",
			add: func(fs *flag.FlagSet) {
				fs.String("retries", "", "the `` count to use")
			},
			want: "usage: prog\n" +
				"\n  --retries string\n" +
				"        the count to use\n",
		},
		{
			name:    "an unclosed backquote stays literal",
			columns: "40",
			summary: "prog",
			add: func(fs *flag.FlagSet) {
				fs.String("tok", "", "the `token to send")
			},
			want: "usage: prog\n" +
				"\n  --tok string\n" +
				"        the `token to send\n",
		},
		{
			name:    "printed defaults follow their type's spelling",
			columns: "40",
			summary: "prog",
			add: func(fs *flag.FlagSet) {
				fs.String("name", "guild", "the node name")
				fs.Int("port", 8080, "the port")
				fs.Float64("ratio", 0.25, "the share")
				fs.Uint("tries", 3, "attempt count")
				fs.Duration("wait", 90*time.Second, "how long to wait")
			},
			want: "usage: prog\n" +
				"\n  --name string\n" +
				"        the node name\n" +
				"        (default \"guild\")\n" +
				"\n  --port int\n" +
				"        the port\n" +
				"        (default 8080)\n" +
				"\n  --ratio float\n" +
				"        the share\n" +
				"        (default 0.25)\n" +
				"\n  --tries uint\n" +
				"        attempt count\n" +
				"        (default 3)\n" +
				"\n  --wait duration\n" +
				"        how long to wait\n" +
				"        (default 1m30s)\n",
		},
		{
			name:    "zero defaults print nothing",
			columns: "40",
			summary: "prog",
			add: func(fs *flag.FlagSet) {
				fs.String("empty", "", "no default")
				fs.Int("zero", 0, "no default")
				fs.Bool("off", false, "no default")
			},
			want: "usage: prog\n" +
				"\n  --empty string\n" +
				"        no default\n" +
				"\n  --off\n" +
				"        no default\n" +
				"\n  --zero int\n" +
				"        no default\n",
		},
		{
			name:    "a one-character name renders single-dash",
			columns: "40",
			summary: "prog",
			add: func(fs *flag.FlagSet) {
				fs.String("o", "out.txt", "the output file")
				fs.Bool("v", false, "chatty output")
			},
			want: "usage: prog\n" +
				"\n  -o string\n" +
				"        the output file\n" +
				"        (default \"out.txt\")\n" +
				"\n  -v\n" +
				"        chatty output\n",
		},
		{
			name:    "an empty summary prints no usage line",
			columns: "40",
			summary: "",
			add: func(fs *flag.FlagSet) {
				fs.String("addr", "", "the address")
			},
			want: "\n  --addr string\n" +
				"        the address\n",
		},
		{
			name:    "a summary that already carries the prefix is not doubled",
			columns: "40",
			summary: "usage: prog run",
			add: func(fs *flag.FlagSet) {
				fs.Bool("addr", false, "the address")
			},
			want: "usage: prog run\n" +
				"\n  --addr\n" +
				"        the address\n",
		},
		{
			name:    "flags print in lexicographic order",
			columns: "40",
			summary: "prog",
			add: func(fs *flag.FlagSet) {
				fs.Bool("zeta", false, "flag")
				fs.Bool("alpha", false, "flag")
				fs.Bool("mid", false, "flag")
			},
			want: "usage: prog\n" +
				"\n  --alpha\n" +
				"        flag\n" +
				"\n  --mid\n" +
				"        flag\n" +
				"\n  --zeta\n" +
				"        flag\n",
		},
		{
			name:    "no flags print only the usage line",
			columns: "40",
			summary: "prog",
			add:     func(fs *flag.FlagSet) {},
			want:    "usage: prog\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("COLUMNS", tc.columns)
			fs := flag.NewFlagSet("prog", flag.ContinueOnError)
			tc.add(fs)
			var buf bytes.Buffer
			Fprint(&buf, fs, tc.summary)
			if got := buf.String(); got != tc.want {
				t.Errorf("Fprint output:\n%q\nwant:\n%q", got, tc.want)
			}
		})
	}
}

// customVal is a flag.Value whose type name the renderer does not
// recognize: the placeholder falls back to "value".
type customVal struct{}

func (customVal) String() string   { return "" }
func (customVal) Set(string) error { return nil }

// recvVal implements flag.Value with value receivers, so the
// reflect check sees a struct rather than a pointer and no
// placeholder is named.
type recvVal struct{}

func (recvVal) String() string   { return "" }
func (recvVal) Set(string) error { return nil }

// panicVal's String panics on any instance — flag's own hazard. The
// renderer must report non-zero rather than crash.
type panicVal struct{}

func (panicVal) String() string   { panic("boom") }
func (panicVal) Set(string) error { return nil }

func flagOf(fs *flag.FlagSet, name string) *flag.Flag {
	return fs.Lookup(name)
}

func newFlagSet() *flag.FlagSet {
	return flag.NewFlagSet("prog", flag.ContinueOnError)
}

// TestPlaceholder pins the placeholder rules: a backquoted name
// wins, empty backquotes fall through to the type name, an unclosed
// backquote stays literal, bool flags carry no placeholder, and the
// type name covers every kind flag's own values report plus the
// fallbacks for unrecognized and absent values.
func TestPlaceholder(t *testing.T) {
	tests := []struct {
		name string
		f    *flag.Flag
		ph   string
		text string
	}{
		{
			"backquotes name the placeholder",
			flagOf(withString("delay", "", "the `delay` to use"), "delay"),
			"delay", "the delay to use",
		},
		{
			"a string flag names string",
			flagOf(withString("addr", "", "the address"), "addr"),
			"string", "the address",
		},
		{
			"int names int",
			flagOf(withInt("n", 1, "the count"), "n"),
			"int", "the count",
		},
		{
			"int64 names int",
			flagOf(withInt64("big", 1, "the big count"), "big"),
			"int", "the big count",
		},
		{
			"uint and uint64 name uint",
			flagOf(withUint("u", 1, "the count"), "u"),
			"uint", "the count",
		},
		{
			"uint64 names uint",
			flagOf(withUint64("big", 1, "the big count"), "big"),
			"uint", "the big count",
		},
		{
			"float64 names float",
			flagOf(withFloat("r", 0.5, "the ratio"), "r"),
			"float", "the ratio",
		},
		{
			"duration names duration",
			flagOf(withDuration("wait", time.Second, "how long"), "wait"),
			"duration", "how long",
		},
		{
			"a bool flag carries no placeholder",
			flagOf(withBool("v", false, "chatty"), "v"),
			"", "chatty",
		},
		{
			"an unrecognized value names value",
			flagOf(withCustom("c", "the custom value"), "c"),
			"value", "the custom value",
		},
		{
			"a value-receiver value has no type to name",
			&flag.Flag{Name: "x", Usage: "u", Value: recvVal{}},
			"", "u",
		},
		{
			"a nil value has no type to name",
			&flag.Flag{Name: "x", Usage: "u", Value: nil},
			"", "u",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ph, text := placeholder(tc.f)
			if ph != tc.ph || text != tc.text {
				t.Errorf("placeholder = (%q, %q), want (%q, %q)",
					ph, text, tc.ph, tc.text)
			}
		})
	}
}

func withString(name, def, usage string) *flag.FlagSet {
	fs := newFlagSet()
	fs.String(name, def, usage)
	return fs
}

func withInt(name string, def int, usage string) *flag.FlagSet {
	fs := newFlagSet()
	fs.Int(name, def, usage)
	return fs
}

func withInt64(name string, def int64, usage string) *flag.FlagSet {
	fs := newFlagSet()
	fs.Int64(name, def, usage)
	return fs
}

func withUint(name string, def uint, usage string) *flag.FlagSet {
	fs := newFlagSet()
	fs.Uint(name, def, usage)
	return fs
}

func withUint64(name string, def uint64, usage string) *flag.FlagSet {
	fs := newFlagSet()
	fs.Uint64(name, def, usage)
	return fs
}

func withFloat(name string, def float64, usage string) *flag.FlagSet {
	fs := newFlagSet()
	fs.Float64(name, def, usage)
	return fs
}

func withDuration(name string, def time.Duration, usage string) *flag.FlagSet {
	fs := newFlagSet()
	fs.Duration(name, def, usage)
	return fs
}

func withBool(name string, def bool, usage string) *flag.FlagSet {
	fs := newFlagSet()
	fs.Bool(name, def, usage)
	return fs
}

func withCustom(name, usage string) *flag.FlagSet {
	fs := newFlagSet()
	fs.Var(&customVal{}, name, usage)
	return fs
}

// TestRenderDefault pins the default line: a non-zero default prints
// in PrintDefaults's form — strings quoted, everything else bare —
// and a zero default prints nothing. The nil and value-receiver
// values report non-zero, the safe side of the hazard.
func TestRenderDefault(t *testing.T) {
	tests := []struct {
		name string
		f    *flag.Flag
		want string
	}{
		{
			"a string default prints quoted",
			flagOf(withString("name", "guild", "the name"), "name"),
			`(default "guild")`,
		},
		{
			"an empty string default prints nothing",
			flagOf(withString("name", "", "the name"), "name"),
			"",
		},
		{
			"an int default prints bare",
			flagOf(withInt("port", 8080, "the port"), "port"),
			"(default 8080)",
		},
		{
			"a zero int default prints nothing",
			flagOf(withInt("port", 0, "the port"), "port"),
			"",
		},
		{
			"a false bool default prints nothing",
			flagOf(withBool("off", false, "off"), "off"),
			"",
		},
		{
			"a duration default prints canonical",
			flagOf(withDuration("wait", 90*time.Second, "how long"), "wait"),
			"(default 1m30s)",
		},
		{
			"a nil value reports non-zero",
			&flag.Flag{Name: "x", Usage: "u", Value: nil, DefValue: "z"},
			"(default z)",
		},
		{
			"a value-receiver value reports non-zero",
			&flag.Flag{Name: "x", Usage: "u", Value: recvVal{},
				DefValue: "abc"},
			"(default abc)",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := renderDefault(tc.f); got != tc.want {
				t.Errorf("renderDefault = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestIsZeroValueRecoversAPanickingString pins the recover: a custom
// Value whose String panics on the zero instance is flag's own
// hazard, and the renderer reports non-zero rather than crash.
func TestIsZeroValueRecoversAPanickingString(t *testing.T) {
	f := &flag.Flag{Name: "x", Usage: "u", Value: &panicVal{},
		DefValue: "x"}
	if isZeroValue(f, "x") {
		t.Fatal("a panicking String must report non-zero, not crash")
	}
}

func TestWidth(t *testing.T) {
	for _, tc := range []struct {
		columns string
		want    int
	}{
		{"40", 40},
		{"20", 20},   // the floor
		{"400", 400}, // the ceiling
		{"19", DefaultWidth},
		{"401", DefaultWidth},
		{"abc", DefaultWidth},
		{"12x", DefaultWidth},
		{"-5", DefaultWidth},
		{"", DefaultWidth},
		// 2^63 overflows int and wraps negative; the range check
		// refuses it.
		{"9223372036854775808", DefaultWidth},
	} {
		t.Setenv("COLUMNS", tc.columns)
		if got := width(); got != tc.want {
			t.Errorf("width() with COLUMNS=%q = %d, want %d",
				tc.columns, got, tc.want)
		}
	}
}

func TestWidthUnsetFallsBackToDefault(t *testing.T) {
	old, had := os.LookupEnv("COLUMNS")
	if err := os.Unsetenv("COLUMNS"); err != nil {
		t.Fatalf("unset COLUMNS: %v", err)
	}
	t.Cleanup(func() {
		var err error
		if had {
			err = os.Setenv("COLUMNS", old)
		} else {
			err = os.Unsetenv("COLUMNS")
		}
		if err != nil {
			t.Errorf("restore COLUMNS: %v", err)
		}
	})
	if got := width(); got != DefaultWidth {
		t.Fatalf("width() = %d, want DefaultWidth %d", got, DefaultWidth)
	}
}

func TestDigits(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
	}{
		{"", -1},
		{"0", 0},
		{"7", 7},
		{"42", 42},
		{"400", 400},
		{"abc", -1},
		{"1a", -1},
		{"-1", -1},
		{"1.5", -1},
		{" 1", -1},
	} {
		if got := digits(tc.in); got != tc.want {
			t.Errorf("digits(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// TestWrap pins the wrap shape: every line carries the indent, the
// break happens between words, a word longer than the line stands
// alone, and empty text yields no lines.
func TestWrap(t *testing.T) {
	for _, tc := range []struct {
		name   string
		text   string
		indent int
		width  int
		want   []string
	}{
		{
			"one short line", "one word here", 8, 40,
			[]string{"        one word here"},
		},
		{
			"exact fit then break", "aaaa b", 8, 12,
			[]string{"        aaaa", "        b"},
		},
		{
			"a long word stands alone", "xxxxxxxxxxxxxxxxxxxx yy", 8, 10,
			[]string{"        xxxxxxxxxxxxxxxxxxxx", "        yy"},
		},
		{
			"empty text yields no lines", "", 8, 40, nil,
		},
		{
			"blank text yields no lines", "   ", 8, 40, nil,
		},
		{
			"runs of spaces collapse", "a  b", 8, 40,
			[]string{"        a b"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := wrap(tc.text, tc.indent, tc.width)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("wrap(%q, %d, %d) = %q, want %q",
					tc.text, tc.indent, tc.width, got, tc.want)
			}
		})
	}
}

// TestSetInstallsTheWrappedUsage pins Set's contract: the installed
// Usage renders the summary and every flag to the FlagSet's output.
func TestSetInstallsTheWrappedUsage(t *testing.T) {
	t.Setenv("COLUMNS", "40")
	var buf bytes.Buffer
	fs := flag.NewFlagSet("prog", flag.ContinueOnError)
	fs.SetOutput(&buf)
	fs.String("addr", "", "the address")

	Set(fs, "prog run [--flags]")
	fs.Usage()

	want := "usage: prog run [--flags]\n" +
		"\n  --addr string\n" +
		"        the address\n"
	if got := buf.String(); got != want {
		t.Errorf("Usage output = %q, want %q", got, want)
	}
}

// TestSetCommandLineRendersToStderr pins SetCommandLine's contract:
// the installed flag.Usage renders to os.Stderr. flag.CommandLine
// carries the testing package's own -test.* flags by the time tests
// run, so the check is the summary line, not the full body.
func TestSetCommandLineRendersToStderr(t *testing.T) {
	t.Setenv("COLUMNS", "40")
	dir := t.TempDir()
	errFile := filepath.Join(dir, "stderr")
	f, err := os.Create(errFile)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	oldUsage, oldErr := flag.Usage, os.Stderr
	func() {
		defer func() {
			os.Stderr = oldErr
			f.Close()
			flag.Usage = oldUsage
		}()
		os.Stderr = f
		SetCommandLine("mock-engine [--flags]")
		flag.Usage()
	}()

	got, err := os.ReadFile(errFile)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.HasPrefix(string(got), "usage: mock-engine [--flags]\n") {
		t.Errorf("stderr = %.60q, want it to start with the summary line",
			string(got))
	}
}
