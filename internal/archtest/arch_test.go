// Package archtest holds the module-wide architecture rules: one stdout
// writer, and one package that starts processes. Each rule is proven on
// planted violations so a broken checker cannot pass silently.
package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const module = "github.com/loaful/git-slot"

// stdoutOwner is the one package allowed to name the process's stdout and
// stderr (envelope.Process).
const stdoutOwner = "internal/envelope"

// execOwners may start processes. gitx is the only place that runs git, so
// its argv guard sees every git command. hook is the one exception: it runs
// a configured hook as /bin/sh -c <command> (spec 3.1), never git directly,
// and only hooks that passed its approval check. Any other package that
// wants a process goes through one of these two.
var execOwners = map[string]bool{"internal/gitx": true, "internal/hook": true}

func moduleRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root not found at %s: %v", root, err)
	}
	return root
}

type file struct {
	rel  string // slash path of the file's directory, relative to root
	fset *token.FileSet
	ast  *ast.File
	// imports maps the local name of each import to its path.
	imports map[string]string
}

// sources parses every non-test .go file under root, skipping testdata,
// vendor, and hidden directories.
func sources(t *testing.T, root string) []file {
	t.Helper()
	var out []file
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if p != root && (name == "testdata" || name == "vendor" || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, filepath.Dir(p))
		imports := map[string]string{}
		for _, im := range f.Imports {
			path, _ := strconv.Unquote(im.Path.Value)
			name := path[strings.LastIndex(path, "/")+1:]
			if im.Name != nil {
				name = im.Name.Name
			}
			imports[name] = path
		}
		out = append(out, file{rel: filepath.ToSlash(rel), fset: fset, ast: f, imports: imports})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// qualified resolves pkg.Name selectors through the file's imports, so an
// aliased import ("o "os"") is still caught.
func qualified(f file, n ast.Node) (path, name string, ok bool) {
	sel, isSel := n.(*ast.SelectorExpr)
	if !isSel {
		return "", "", false
	}
	id, isIdent := sel.X.(*ast.Ident)
	if !isIdent {
		return "", "", false
	}
	path, ok = f.imports[id.Name]
	return path, sel.Sel.Name, ok
}

// builtinPrint reports calls to the print/println builtins, which write to
// stderr behind every other guard. A file that declares its own print or
// println function is not flagged.
func builtinPrint(f file, n ast.Node) (string, bool) {
	call, isCall := n.(*ast.CallExpr)
	if !isCall {
		return "", false
	}
	id, isIdent := call.Fun.(*ast.Ident)
	if !isIdent || (id.Name != "print" && id.Name != "println") {
		return "", false
	}
	for _, d := range f.ast.Decls {
		if fn, isFn := d.(*ast.FuncDecl); isFn && fn.Recv == nil && fn.Name.Name == id.Name {
			return "", false
		}
	}
	return id.Name, true
}

func stdoutViolations(t *testing.T, root string) []string {
	var bad []string
	for _, f := range sources(t, root) {
		owner := f.rel == stdoutOwner
		ast.Inspect(f.ast, func(n ast.Node) bool {
			if name, ok := builtinPrint(f, n); ok {
				bad = append(bad, f.fset.Position(n.Pos()).String()+" builtin "+name)
				return true
			}
			path, name, ok := qualified(f, n)
			if !ok {
				return true
			}
			var hit bool
			switch path {
			case "fmt":
				hit = strings.HasPrefix(name, "Print")
			case "log":
				hit = strings.HasPrefix(name, "Print") || strings.HasPrefix(name, "Fatal") || strings.HasPrefix(name, "Panic")
			case "os":
				hit = !owner && (name == "Stdout" || name == "Stderr" || name == "NewFile")
			case "syscall", "golang.org/x/sys/unix":
				hit = !owner && (name == "Stdout" || name == "Stderr")
			}
			if hit {
				bad = append(bad, f.fset.Position(n.Pos()).String()+" "+path+"."+name)
			}
			return true
		})
	}
	sort.Strings(bad)
	return bad
}

func execViolations(t *testing.T, root string) []string {
	var bad []string
	for _, f := range sources(t, root) {
		if execOwners[f.rel] {
			continue
		}
		for _, im := range f.ast.Imports {
			if p, _ := strconv.Unquote(im.Path.Value); p == "os/exec" {
				bad = append(bad, f.fset.Position(im.Pos()).String()+" imports os/exec")
			}
		}
		ast.Inspect(f.ast, func(n ast.Node) bool {
			path, name, ok := qualified(f, n)
			if !ok {
				return true
			}
			switch {
			case path == "os" && name == "StartProcess",
				(path == "syscall" || path == "golang.org/x/sys/unix") && (name == "Exec" || name == "ForkExec" || name == "StartProcess"):
				bad = append(bad, f.fset.Position(n.Pos()).String()+" "+path+"."+name)
			}
			return true
		})
	}
	sort.Strings(bad)
	return bad
}

// TestStdoutSingleWriter keeps every byte git-slot prints flowing through
// envelope.Write: no other non-test package, cmd/ included, may name
// os.Stdout or os.Stderr, and nothing may call fmt.Print*, log's printers, or
// the print/println builtins.
func TestStdoutSingleWriter(t *testing.T) {
	if bad := stdoutViolations(t, moduleRoot(t)); len(bad) > 0 {
		t.Fatalf("direct output outside envelope.Write:\n%s", strings.Join(bad, "\n"))
	}
}

// TestStdoutSingleWriterCatchesPlantedViolations proves the checker on one
// planted file per forbidden form, including an aliased import and cmd/.
func TestStdoutSingleWriterCatchesPlantedViolations(t *testing.T) {
	root := plantModule(t, map[string]string{
		"cmd/x/main.go":           "package main\nimport \"os\"\nfunc main() { os.Stdout.WriteString(\"x\") }\n",
		"internal/a/a.go":         "package a\nimport \"fmt\"\nfunc A() { fmt.Println(\"x\") }\n",
		"internal/b/b.go":         "package b\nfunc B() { println(\"x\") }\n",
		"internal/c/c.go":         "package c\nimport o \"os\"\nvar W = o.Stderr\n",
		"internal/d/d.go":         "package d\nimport \"log\"\nfunc D() { log.Printf(\"x\") }\n",
		"internal/e/e.go":         "package e\nimport \"os\"\nvar F = os.NewFile(1, \"stdout\")\n",
		"internal/f/f.go":         "package f\nfunc F() { print(1) }\n",
		"internal/envelope/ok.go": "package envelope\nimport \"os\"\nvar Out = os.Stdout\n",
		"internal/g/g_test.go":    "package g\nimport \"fmt\"\nfunc T() { fmt.Println() }\n",
		"internal/h/h.go":         "package h\nfunc println(string) {}\nfunc H() { println(\"mine\") }\n",
	})
	bad := stdoutViolations(t, root)
	for _, want := range []string{"cmd/x/main.go", "internal/a/a.go", "internal/b/b.go", "internal/c/c.go", "internal/d/d.go", "internal/e/e.go", "internal/f/f.go"} {
		if !containsFile(bad, want) {
			t.Errorf("planted violation in %s not caught; got:\n%s", want, strings.Join(bad, "\n"))
		}
	}
	for _, clean := range []string{"internal/envelope/ok.go", "internal/g/g_test.go", "internal/h/h.go"} {
		if containsFile(bad, clean) {
			t.Errorf("%s is allowed but was flagged", clean)
		}
	}
}

// TestForbiddenArgvNoExecOutsideGitx: only gitx (and hook, for /bin/sh)
// start processes, so no git command can bypass gitx's argv guard. Test
// files may exec (the lock tests re-exec the test binary).
func TestForbiddenArgvNoExecOutsideGitx(t *testing.T) {
	if bad := execViolations(t, moduleRoot(t)); len(bad) > 0 {
		t.Fatalf("process start outside gitx:\n%s", strings.Join(bad, "\n"))
	}
}

func TestForbiddenArgvNoExecCatchesPlantedViolations(t *testing.T) {
	root := plantModule(t, map[string]string{
		"internal/a/a.go":        "package a\nimport \"os/exec\"\nvar C = exec.Command(\"git\", \"status\")\n",
		"internal/b/b.go":        "package b\nimport x \"os/exec\"\nvar C = x.Command(\"/bin/sh\")\n",
		"internal/c/c.go":        "package c\nimport \"syscall\"\nfunc C() { _ = syscall.Exec(\"/usr/bin/git\", nil, nil) }\n",
		"internal/d/d.go":        "package d\nimport \"os\"\nfunc D() { _, _ = os.StartProcess(\"git\", nil, nil) }\n",
		"internal/gitx/ok.go":    "package gitx\nimport \"os/exec\"\nvar C = exec.Command(\"git\")\n",
		"internal/hook/ok.go":    "package hook\nimport \"os/exec\"\nvar C = exec.Command(\"/bin/sh\")\n",
		"internal/hook/sub/x.go": "package sub\nimport \"os/exec\"\nvar C = exec.Command(\"/bin/sh\")\n",
		"internal/e/e_test.go":   "package e\nimport \"os/exec\"\nvar C = exec.Command(\"git\")\n",
	})
	bad := execViolations(t, root)
	for _, want := range []string{"internal/a/a.go", "internal/b/b.go", "internal/c/c.go", "internal/d/d.go", "internal/hook/sub/x.go"} {
		if !containsFile(bad, want) {
			t.Errorf("planted exec in %s not caught; got:\n%s", want, strings.Join(bad, "\n"))
		}
	}
	for _, clean := range []string{"internal/gitx/ok.go", "internal/hook/ok.go", "internal/e/e_test.go"} {
		if containsFile(bad, clean) {
			t.Errorf("%s is allowed but was flagged", clean)
		}
	}
}

func plantModule(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	files["go.mod"] = "module " + module + "\n"
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func containsFile(lines []string, rel string) bool {
	for _, l := range lines {
		if strings.Contains(filepath.ToSlash(l), "/"+rel+":") {
			return true
		}
	}
	return false
}
