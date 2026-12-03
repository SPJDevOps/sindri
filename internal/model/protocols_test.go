package model

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"testing"
)

// TestProtocols_ListsEveryProtocolConstant parses types.go and collects every
// constant declared with type Protocol, so adding a constant without adding it
// to Protocols fails here.
func TestProtocols_ListsEveryProtocolConstant(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "types.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var declared []string
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "Protocol" {
				continue
			}
			for _, v := range vs.Values {
				lit, ok := v.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					t.Fatalf("a Protocol constant is not a string literal: %v", vs.Names)
				}
				s, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				declared = append(declared, s)
			}
		}
	}
	var listed []string
	for _, p := range Protocols() {
		listed = append(listed, string(p))
	}
	slices.Sort(declared)
	slices.Sort(listed)
	if len(declared) == 0 {
		t.Fatal("found no Protocol constants; the test measures nothing")
	}
	if !slices.Equal(declared, listed) {
		t.Errorf("Protocol constants = %q, Protocols() = %q; list every constant in Protocols", declared, listed)
	}
}
