package main_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The source-discipline half of the RAM-only discipline (#23): a
// scan, not a runtime check. It parses the beadle's
// content-handling packages and fails the build if any of them
// names a write-capable file API. Its companion is the canary test
// (canary_test.go), which proves the behavior end to end; this test
// catches the code before it runs.

// contentPackages are the beadle packages whose inputs or outputs
// carry member traffic: dial (the guildhall frames), engine (the
// engine request/response streams and the spawned child's argv),
// jobs (job.start bodies and stream.* events), challenge
// (challenge.dispatch prompts and challenge.result captures, #91).
// No code path in these packages may reach disk. The beadle's other
// packages touch disk by design — main reads config, creds stores
// the granted token — and that is the whole sanctioned on-disk set:
// config, the token, engines, and models. The canary test walks
// that set; this one guards the code that must never add to it.
var contentPackages = []string{
	"internal/dial",
	"internal/engine",
	"internal/jobs",
	"internal/challenge",
}

// bannedIdentifiers is the ban list, one place for all of it: every
// stdlib and golang.org/x/sys way a content-handling package could
// reach disk. os carries the file, directory, and mutation calls.
// os.Stdin, os.Stdout, and os.Stderr are banned because writing the
// process's own files bypasses the slog handler and the beadle's log
// discipline. io/ioutil is the deprecated spelling of the same calls.
// os.Pipe and os.NewFile are banned because they mint *os.File values
// outside the read paths. syscall and golang.org/x/sys/unix carry the
// raw escape hatch; x/sys is not a dependency today, but it is one
// `go get` away, and the scan must not be defeated by adding it.
//
// The set is closed for those packages' write surface: with these
// identifiers unnameable, a content package cannot construct a
// writable file handle (os and x/sys) or write by path (the xattr,
// fifo, node, and allocation calls), and therefore cannot redirect a
// child's stdio into a file or pass one through exec.Cmd.ExtraFiles
// (scanned below as well). The remaining sources of *os.File, os.Open
// and os.ReadFile, are read-only. The read side stays legal: reading
// is not the leak. A hole in the list — a write-shaped identifier it
// misses — is a bug report against this map, not a design change.
//
// The residual holes are real and deliberate: a write can be
// laundered through a helper package outside the banned set (the
// scan guards these packages' imports, not the whole module graph),
// and a shell redirect (exec.Command("sh", "-c", "x > f")) in a code
// path the canary does not exercise is behavior, not an identifier —
// neither layer sees it. This scan is the tripwire on the code; the
// canary proves the exercised paths. Neither is a proof of the
// whole program, and neither claims to be.
var bannedIdentifiers = map[string][]string{
	"os": {
		"Create", "CreateTemp", "WriteFile", "OpenFile",
		"Pipe", "NewFile",
		"Mkdir", "MkdirAll", "MkdirTemp", "Remove", "RemoveAll", "Rename",
		"Truncate", "Link", "Symlink",
		"Stdin", "Stdout", "Stderr",
	},
	"io/ioutil": {"Create", "TempFile", "TempDir", "WriteFile"},
	"syscall": {
		"Open", "Creat", "Write",
		"Mkdir", "Mkdirat", "Unlink", "Unlinkat", "Rename", "Renameat",
		"Link", "Linkat", "Symlink", "Symlinkat", "Truncate", "Ftruncate",
		"Dup", "Dup2", "Dup3",
		"Setxattr", "Removexattr", "Mkfifo", "Mknod", "Mknodat", "Fallocate",
	},
	"golang.org/x/sys/unix": {
		"Open", "Openat", "Creat", "Write", "Pwrite", "Writev", "Pwritev",
		"Mkdir", "Mkdirat", "Unlink", "Unlinkat", "Rename", "Renameat",
		"Link", "Linkat", "Symlink", "Symlinkat", "Truncate", "Ftruncate",
		"Dup", "Dup2", "Dup3", "Fallocate",
		"Setxattr", "Lsetxattr", "Fsetxattr",
		"Removexattr", "Lremovexattr", "Fremovexattr",
		"Mkfifo", "Mknod", "Mknodat",
	},
}

// exemptions are the discipline's documented escape hatches: file →
// banned identifier → why it is not a content path. Empty today on
// purpose — the content packages are clean. An entry here is a
// design decision to argue in review, not a convenience; each one
// carries its reason in this map.
var exemptions = map[string]map[string]string{}

// TestContentPackagesStayRAMOnly scans the content-handling packages
// for the ban list above. Non-test files only: the runtime code path
// is the discipline; tests write their own fixtures by design.
func TestContentPackagesStayRAMOnly(t *testing.T) {
	var violations []string
	for _, pkg := range contentPackages {
		entries, err := os.ReadDir(pkg)
		if err != nil {
			t.Fatalf(
				"read %s: %v (this test must run from the beadle directory)",
				pkg,
				err,
			)
		}
		scanned := 0
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") ||
				strings.HasSuffix(name, "_test.go") {
				continue
			}
			scanned++
			path := filepath.Join(pkg, name)
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			violations = append(violations, scanFile(fset, path, f)...)
		}
		// A package that scans nothing would pass vacuously — a
		// renamed file or package must fail loudly, not silently.
		if scanned == 0 {
			t.Fatalf(
				"%s: no non-test .go files found — the scan would pass vacuously",
				pkg,
			)
		}
	}
	for _, v := range violations {
		t.Error(v)
	}
}

// scanFile returns one file's violations. locals maps the local
// names of banned-package imports to their paths, so an aliased
// import (foo "os") stays inside the ban; a dot-import defeats the
// scan and is itself a violation.
func scanFile(fset *token.FileSet, path string, f *ast.File) []string {
	var violations []string
	report := func(pos token.Pos, ident string) {
		// A documented exemption — its reason is the map's value.
		if exemptions[path][ident] != "" {
			return
		}
		violations = append(violations, fmt.Sprintf(
			"%s: %s — banned in a content-handling package (RAM-only, #23); if this "+
				"is not a content path, argue it in exemptions",
			fset.Position(pos),
			ident,
		))
	}

	locals := map[string]string{}
	for _, imp := range f.Imports {
		ipath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		if _, banned := bannedIdentifiers[ipath]; !banned {
			continue
		}
		name := ipath
		if imp.Name != nil {
			name = imp.Name.Name
		}
		locals[name] = ipath
	}
	if _, dot := locals["."]; dot {
		violations = append(violations, fmt.Sprintf(
			"%s: dot-import of a banned package defeats the scan",
			fset.Position(f.Pos()),
		))
	}

	// handled marks selector positions already judged at their call
	// site, so a call's function expression is not reported twice.
	handled := map[token.Pos]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			sel, ok := node.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			ipath, ident, banned := bannedSelector(locals, sel)
			if !banned {
				return true
			}
			handled[sel.Pos()] = true
			// os.OpenFile with provably read-only flags is the one
			// allowed form of a banned call; the flags argument is
			// still ordinary code and gets scanned.
			if ipath == "os" && ident == "OpenFile" && readOnlyFlags(node, locals) {
				return true
			}
			report(sel.Pos(), ipath+"."+ident)
			return true
		case *ast.SelectorExpr:
			if handled[node.Pos()] {
				return true
			}
			if ipath, ident, banned := bannedSelector(locals, node); banned {
				report(node.Pos(), ipath+"."+ident)
				return false
			}
			// exec-based redirection: ExtraFiles hands opened files
			// to a child. The field is scanned on any receiver — a
			// type mistake here is a naming coincidence the tripwire
			// may as well catch.
			if node.Sel.Name == "ExtraFiles" {
				report(node.Pos(), "exec.Cmd.ExtraFiles")
			}
		}
		return true
	})
	return violations
}

// bannedSelector reports whether sel names a banned identifier: X
// is the local name of a banned import and Sel is on that package's
// list.
func bannedSelector(
	locals map[string]string,
	sel *ast.SelectorExpr,
) (ipath, ident string, banned bool) {
	x, ok := sel.X.(*ast.Ident)
	if !ok {
		return "", "", false
	}
	ipath, ok = locals[x.Name]
	if !ok {
		return "", "", false
	}
	for _, b := range bannedIdentifiers[ipath] {
		if sel.Sel.Name == b {
			return ipath, sel.Sel.Name, true
		}
	}
	return ipath, sel.Sel.Name, false
}

// readOnlyFlags reports whether an os.OpenFile call's flags argument
// is provably read-only: the literal 0 or a bare os.O_RDONLY (the
// zero flag itself), with the qualifier checked against the file's
// own os import so a lookalike constant from another package cannot
// pass the gate. Anything else — a variable, arithmetic, any other
// O_* constant — reads as write-capable, the conservative verdict a
// static scan can give.
func readOnlyFlags(call *ast.CallExpr, locals map[string]string) bool {
	if len(call.Args) < 2 {
		return false
	}
	switch a := call.Args[1].(type) {
	case *ast.BasicLit:
		return a.Kind == token.INT && a.Value == "0"
	case *ast.SelectorExpr:
		if a.Sel == nil || a.Sel.Name != "O_RDONLY" {
			return false
		}
		x, ok := a.X.(*ast.Ident)
		return ok && locals[x.Name] == "os"
	}
	return false
}
