package faketime

// The real implementation (Linux on amd64 and arm64) and faketime_stub.go (everything else)
// must expose the same API, or code that builds on a Linux CI machine fails to
// compile on a developer's laptop. The stub is written by hand, so this test parses
// both and compares what they export: functions, methods, types, struct fields,
// constants and variables, with parameter and result types.
//
// It has no build tag on purpose: it reads the source files, so it runs on every
// platform and says the same thing everywhere.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"sort"
	"strings"
	"testing"
)

// exportedAPI returns one entry per exported declaration in files: a key naming it
// and the signature that must match.
func exportedAPI(t *testing.T, files ...string) map[string]string {
	t.Helper()
	fset := token.NewFileSet()
	api := map[string]string{}

	typeList := func(fl *ast.FieldList) string {
		if fl == nil {
			return ""
		}
		var parts []string
		for _, f := range fl.List {
			n := len(f.Names)
			if n == 0 {
				n = 1
			}
			for i := 0; i < n; i++ {
				parts = append(parts, types.ExprString(f.Type))
			}
		}
		return strings.Join(parts, ", ")
	}
	recvName := func(fl *ast.FieldList) string {
		if fl == nil || len(fl.List) == 0 {
			return ""
		}
		return strings.TrimPrefix(types.ExprString(fl.List[0].Type), "*")
	}

	for _, file := range files {
		f, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if !d.Name.IsExported() {
					continue
				}
				key := "func " + d.Name.Name
				if r := recvName(d.Recv); r != "" {
					if !ast.IsExported(r) {
						continue
					}
					key = "method " + r + "." + d.Name.Name
				}
				api[key] = "(" + typeList(d.Type.Params) + ") (" + typeList(d.Type.Results) + ")"
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if !s.Name.IsExported() {
							continue
						}
						kind := types.ExprString(s.Type)
						if st, ok := s.Type.(*ast.StructType); ok {
							kind = "struct"
							for _, fld := range st.Fields.List {
								for _, n := range fld.Names {
									if n.IsExported() {
										api["field "+s.Name.Name+"."+n.Name] = types.ExprString(fld.Type)
									}
								}
							}
						}
						if strings.HasPrefix(kind, "func(") || strings.HasPrefix(kind, "func ") {
							kind = strings.ReplaceAll(kind, " ", "")
						}
						api["type "+s.Name.Name] = kind
					case *ast.ValueSpec:
						for _, n := range s.Names {
							if n.IsExported() {
								api[d.Tok.String()+" "+n.Name] = ""
							}
						}
					}
				}
			}
		}
	}
	return api
}

func TestStubHasTheSameAPIAsTheLinuxImplementation(t *testing.T) {
	real := exportedAPI(t, "faketime.go", "handle.go", "session.go", "start.go", "preload.go",
		"wait.go", "cleanup.go", "options.go", "tracker.go", "stop.go", "testing.go", "testsession.go")
	stub := exportedAPI(t, "faketime_stub.go")

	// The wait status type is the one deliberate difference: golang.org/x/sys/unix
	// cannot be imported on every platform, syscall.WaitStatus can, and both have the
	// same methods.
	for k, v := range real {
		real[k] = strings.ReplaceAll(v, "unix.WaitStatus", "syscall.WaitStatus")
	}

	var problems []string
	for k, sig := range real {
		got, ok := stub[k]
		switch {
		case !ok:
			problems = append(problems, "missing from the stub:   "+k+" "+sig)
		case got != sig:
			problems = append(problems, "signature differs:      "+k+"\n    linux: "+sig+"\n    stub:  "+got)
		}
	}
	for k := range stub {
		if _, ok := real[k]; !ok {
			problems = append(problems, "only in the stub:       "+k)
		}
	}
	sort.Strings(problems)
	if len(problems) > 0 {
		t.Errorf("faketime_stub.go has drifted from the Linux implementation; code that builds on Linux would not build elsewhere:\n  %s",
			strings.Join(problems, "\n  "))
	}
	if len(real) < 60 {
		t.Errorf("only %d exported declarations found in the Linux files: the test is not reading what it should", len(real))
	}
}
