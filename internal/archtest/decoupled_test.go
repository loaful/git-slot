package archtest

import (
	"go/ast"
	"go/token"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// envKeys are the only environment variables git-slot reads (spec I7):
// its own, plus the agent trace id R7 names. Another tool's variable
// (ME_LANE, XDG_*, a CI flag) reaches git-slot only through a hook's
// stdin plan, never through git-slot itself. git and hook children inherit
// the environment; that is passing it on, not reading it.
var envKeys = map[string]bool{
	"GIT_SLOT_STATE_DIR": true, "GIT_SLOT_CD_FILE": true, "GIT_SLOT_TRACE_ID": true, "AGENT_TRACE_ID": true,
}

// envOwner is the one package that may name os.Getenv or os.LookupEnv: it
// injects the lookup into everything else (cli.Process.Getenv).
const envOwner = "internal/cli"

// foreignConcepts are other tools' files and ecosystem names that non-test
// source must not even mention (spec I7 and the goal contract's boundary).
var foreignConcepts = regexp.MustCompile(`ME_LANE|git-command\.toml|wt\.toml|\.superset|git-slot\.json|node_modules|\.gradle`)

func decoupledViolations(t *testing.T, root string) []string {
	t.Helper()
	files := sources(t, root)
	consts := stringConsts(files)
	var bad []string
	for _, f := range files {
		name := f.fset.Position(f.ast.Pos()).Filename
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			if m := foreignConcepts.FindString(line); m != "" {
				bad = append(bad, name+":"+strconv.Itoa(i+1)+" mentions "+m)
			}
		}
		wrappers := passThroughs(f.ast)
		ast.Inspect(f.ast, func(n ast.Node) bool {
			if path, sel, ok := qualified(f, n); ok && path == "os" && (sel == "Getenv" || sel == "LookupEnv") && f.rel != envOwner {
				bad = append(bad, f.fset.Position(n.Pos()).String()+" os."+sel+" outside "+envOwner)
			}
			call, isCall := n.(*ast.CallExpr)
			if !isCall || !isEnvLookup(call.Fun) || len(call.Args) != 1 {
				return true
			}
			if key, ok := envKey(call.Args[0], consts, wrappers); !ok {
				bad = append(bad, f.fset.Position(call.Pos()).String()+" reads env "+key)
			}
			return true
		})
	}
	sort.Strings(bad)
	return bad
}

// isEnvLookup: fun is getenv, Getenv, or x.Getenv / x.LookupEnv.
func isEnvLookup(fun ast.Expr) bool {
	switch e := fun.(type) {
	case *ast.Ident:
		return e.Name == "getenv" || e.Name == "Getenv"
	case *ast.SelectorExpr:
		return e.Sel.Name == "Getenv" || e.Sel.Name == "LookupEnv"
	}
	return false
}

// envKey resolves the key a lookup reads: a string literal, a module
// constant, or a wrapper's own parameter passed through (allowed: the
// wrapper's callers are checked). ok is false for any other key.
func envKey(arg ast.Expr, consts map[string]string, wrappers []wrapper) (string, bool) {
	switch a := arg.(type) {
	case *ast.BasicLit:
		if v, err := strconv.Unquote(a.Value); err == nil {
			return v, envKeys[v]
		}
	case *ast.Ident:
		// A parameter shadows a package constant inside its function.
		for _, w := range wrappers {
			if a.Name == w.param && a.Pos() > w.from && a.Pos() < w.to {
				return a.Name, true
			}
		}
		if v, found := consts[a.Name]; found {
			return v, envKeys[v]
		}
		return a.Name, false
	}
	return "<expression>", false
}

// wrapper is a func(string) string body, whose parameter may be passed
// through to another lookup.
type wrapper struct {
	param    string
	from, to token.Pos
}

func passThroughs(f *ast.File) []wrapper {
	var out []wrapper
	ast.Inspect(f, func(n ast.Node) bool {
		var ft *ast.FuncType
		var body *ast.BlockStmt
		switch fn := n.(type) {
		case *ast.FuncLit:
			ft, body = fn.Type, fn.Body
		case *ast.FuncDecl:
			ft, body = fn.Type, fn.Body
		default:
			return true
		}
		if body == nil || ft.Results == nil || len(ft.Params.List) != 1 || len(ft.Params.List[0].Names) != 1 || len(ft.Results.List) != 1 {
			return true
		}
		if isString(ft.Params.List[0].Type) && isString(ft.Results.List[0].Type) {
			out = append(out, wrapper{param: ft.Params.List[0].Names[0].Name, from: body.Pos(), to: body.End()})
		}
		return true
	})
	return out
}

func isString(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "string"
}

// stringConsts maps every package-level string constant name in files to
// its value. Names are unique enough across git-slot's packages for this
// check; a clash would only make a lookup fail closed.
func stringConsts(files []file) map[string]string {
	out := map[string]string{}
	for _, f := range files {
		for _, d := range f.ast.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok || g.Tok != token.CONST {
				continue
			}
			for _, s := range g.Specs {
				vs := s.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if i >= len(vs.Values) {
						continue
					}
					if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if v, err := strconv.Unquote(lit.Value); err == nil {
							if prev, dup := out[name.Name]; dup && prev != v {
								v = "<ambiguous " + name.Name + ">"
							}
							out[name.Name] = v
						}
					}
				}
			}
		}
	}
	return out
}

// TestDecoupledReadsNoForeignConfig (spec I7): git-slot reads only its own
// environment variables, names os.Getenv only where it injects the lookup,
// and its non-test source mentions no other tool's config or ecosystem
// directory.
func TestDecoupledReadsNoForeignConfig(t *testing.T) {
	if bad := decoupledViolations(t, moduleRoot(t)); len(bad) > 0 {
		t.Fatalf("I7 violations:\n%s", strings.Join(bad, "\n"))
	}
}

func TestDecoupledCatchesPlantedViolations(t *testing.T) {
	root := plantModule(t, map[string]string{
		"internal/a/a.go":      "package a\nimport \"os\"\nvar U = os.Getenv(\"ME_X\")\n",
		"internal/b/b.go":      "package b\nfunc B(getenv func(string) string) string { return getenv(\"XDG_CONFIG_HOME\") }\n",
		"internal/c/c.go":      "package c\n// reads .config/wt.toml\nvar C = 1\n",
		"internal/d/d.go":      "package d\nconst k = \"CI\"\nfunc D(getenv func(string) string) string { return getenv(k) }\n",
		"internal/e/e.go":      "package e\nimport \"os\"\nfunc E() (string, bool) { return os.LookupEnv(\"GIT_SLOT_STATE_DIR\") }\n",
		"internal/f/f.go":      "package f\nfunc F(getenv func(string) string, k string) string { return getenv(k + \"X\") }\n",
		"internal/cli/x.go":    "package cli\nimport \"os\"\nconst own = \"GIT_SLOT_CD_FILE\"\nvar G = os.Getenv\nfunc X() string { return G(own) }\nfunc W(getenv func(string) string) func(string) string { return func(k string) string { return getenv(k) } }\nfunc T(getenv func(string) string) string { return getenv(\"AGENT_TRACE_ID\") }\n",
		"internal/g/g_test.go": "package g\nimport \"os\"\nvar U = os.Getenv(\"ME_LANE\")\n",
		"internal/h/h.go":      "package h\n// hooks see ME_LANE=delegated\nvar H = 1\n",
	})
	bad := decoupledViolations(t, root)
	for _, want := range []string{"internal/a/a.go", "internal/b/b.go", "internal/c/c.go", "internal/d/d.go", "internal/e/e.go", "internal/f/f.go", "internal/h/h.go"} {
		if !containsFile(bad, want) {
			t.Errorf("planted violation in %s not caught; got:\n%s", want, strings.Join(bad, "\n"))
		}
	}
	for _, clean := range []string{"internal/cli/x.go", "internal/g/g_test.go"} {
		if containsFile(bad, clean) {
			t.Errorf("%s is allowed but was flagged:\n%s", clean, strings.Join(bad, "\n"))
		}
	}
}
