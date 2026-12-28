package main

// Reserved exit codes are a contract with whatever supervises the provider.
// Exit 75 is a planned restart (the thrash watchdog, the liveness self-exit) or
// a rejected network sign-in set aside for a fresh one; systemd, OpenRC, the
// container start scripts and provide --all-operators read it. Exit 78 is an
// expired or invalid token, which the container start scripts answer by
// re-authenticating. A one-shot CLI subcommand must never reuse either code,
// because an operator script that classifies exits by number would then read a
// proxy lock failure as "restart me" or "sign in again".
//
// This test reads the package's own source, so it fails on any new exit path
// that passes a reserved code, whether as a literal or through a constant.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"
)

var reservedExitCodes = map[int64]string{
	75: "planned restart or rejected sign-in; supervisors restart and provide --all-operators reads it",
	78: "expired or invalid token; the container start scripts re-authenticate on it",
}

var exitCallNames = map[string]bool{
	"shmLogFatal":  true,
	"thrashExitFn": true,
}

// exitMethodNames catches the watchdog's exit seam when it is a method value,
// as in w.exitFn(75).
var exitMethodNames = map[string]bool{
	"exitFn": true,
}

var exitSelectors = map[string]map[string]bool{
	"os":  {"Exit": true},
	"log": {"Fatal": true, "Fatalf": true, "Fatalln": true},
}

// allowedReservedExitSites names the only functions allowed to produce a
// reserved code. Every one of them is a provider-runtime path whose exit a
// supervisor is expected to read.
var allowedReservedExitSites = map[string]bool{
	"main.go:provide":                         true, // 75 quarantine
	"account_token.go:exitIfNothingCanRun":    true, // 78 expired token at start
	"thrash_exit_note.go:thrashExitOnRestart": true, // 75 planned restart
}

// reservedExitConstants must keep their values: they are the documented
// supervisor contract, and a renumber is a breaking change.
var reservedExitConstants = map[string]int64{
	"thrashExitCode":              75,
	"providerQuarantinedExitCode": 75,
}

func TestReservedExitCodesOnlyFromRuntimeProducers(t *testing.T) {
	consts := loadIntConsts(t)
	for name, want := range reservedExitConstants {
		got, ok := consts[name]
		if !ok || len(got) != 1 || got[0] != want {
			t.Errorf("reserved exit constant %s = %v (present=%v), want %d", name, got, ok, want)
		}
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok || !isExitCall(call) || len(call.Args) == 0 {
					return true
				}
				code, arg, ok := exitCode(call.Args[0], consts)
				if !ok {
					return true
				}
				reason, reserved := reservedExitCodes[code]
				if !reserved || allowedReservedExitSites[name+":"+fn.Name.Name] {
					return true
				}
				t.Errorf("%s:%d: %s in %s exits %d (%s); only the provider runtime may use a reserved supervisor code",
					name, fset.Position(call.Pos()).Line, arg, fn.Name.Name, code, reason)
				return true
			})
		}
	}
}

func isExitCall(call *ast.CallExpr) bool {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return exitCallNames[fn.Name]
	case *ast.SelectorExpr:
		if exitMethodNames[fn.Sel.Name] {
			return true
		}
		pkg, ok := fn.X.(*ast.Ident)
		return ok && exitSelectors[pkg.Name][fn.Sel.Name]
	}
	return false
}

func exitCode(expr ast.Expr, consts map[string][]int64) (int64, string, bool) {
	switch value := expr.(type) {
	case *ast.BasicLit:
		if value.Kind != token.INT {
			return 0, "", false
		}
		code, err := strconv.ParseInt(value.Value, 0, 64)
		if err != nil {
			return 0, "", false
		}
		return code, value.Value, true
	case *ast.Ident:
		values, ok := consts[value.Name]
		if !ok || len(values) != 1 {
			return 0, "", false
		}
		return values[0], value.Name, true
	}
	return 0, "", false
}

func loadIntConsts(t *testing.T) map[string][]int64 {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	consts := map[string][]int64{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				valueSpec := spec.(*ast.ValueSpec)
				for i, ident := range valueSpec.Names {
					if i >= len(valueSpec.Values) {
						continue
					}
					lit, ok := valueSpec.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.INT {
						continue
					}
					value, err := strconv.ParseInt(lit.Value, 0, 64)
					if err != nil {
						continue
					}
					consts[ident.Name] = append(consts[ident.Name], value)
				}
			}
		}
	}
	return consts
}
