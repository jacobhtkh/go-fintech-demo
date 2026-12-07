// Package go2ts converts Go DTO structs into TypeScript declarations by
// parsing Go source files into an AST. It uses only the standard library and
// never imports the packages it reads, so it works on any Go file.
package go2ts

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Field is one struct field after the JSON tag rules have been applied.
type Field struct {
	JSONName string // name on the wire, from the json tag (or the Go name)
	TSType   string // e.g. "string", "number[]", "string | null"
	Optional bool   // true when the tag has omitempty -> "name?: T"
}

// Struct is one Go struct that becomes a TypeScript interface.
type Struct struct {
	Name   string
	Fields []Field
}

// NamedType is a non-struct type declaration such as `type Currency string`.
// If typed constants were found it becomes a union, otherwise an alias.
type NamedType struct {
	Name   string
	Base   string   // TS base type: "string" or "number"
	Values []string // const values in sorted order; empty -> alias to Base
}

// Result is everything collected from all input files.
type Result struct {
	Structs    []Struct
	NamedTypes []NamedType
}

// ParseFiles parses every Go file in paths and collects their DTOs.
// All files are parsed first so constants can live in a different file
// from the type they belong to.
func ParseFiles(paths []string) (*Result, error) {
	fset := token.NewFileSet()
	files := make([]*ast.File, 0, len(paths))
	for _, p := range paths {
		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", p, err)
		}
		files = append(files, f)
	}
	return collect(files)
}

// collect walks the parsed files and builds the Result in three steps:
// pass 1 finds types, pass 2 attaches constants, then everything is sorted.
func collect(files []*ast.File) (*Result, error) {
	res := &Result{}
	named := map[string]*NamedType{} // keyed by Go type name, e.g. "Currency"

	if err := addTypes(files, res, named); err != nil {
		return nil, err
	}
	if err := addConsts(files, named); err != nil {
		return nil, err
	}

	// Map iteration order is random, so copy into a slice and sort everything
	// to make the generated file byte-for-byte identical on every run.
	for _, nt := range named {
		slices.Sort(nt.Values)
		nt.Values = slices.Compact(nt.Values) // drop duplicate const values
		res.NamedTypes = append(res.NamedTypes, *nt)
	}
	slices.SortFunc(res.NamedTypes, func(a, b NamedType) int {
		return strings.Compare(a.Name, b.Name)
	})
	slices.SortFunc(res.Structs, func(a, b Struct) int {
		return strings.Compare(a.Name, b.Name)
	})
	return res, nil
}

// addTypes is pass 1: collect exported structs into res.Structs and exported
// named basic types (e.g. `type Currency string`) into named.
func addTypes(files []*ast.File, res *Result, named map[string]*NamedType) error {
	for _, f := range files {
		for _, decl := range f.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue // skip funcs, imports, vars, consts
			}
			for _, spec := range gen.Specs {
				ts := spec.(*ast.TypeSpec) // always a TypeSpec when Tok == TYPE
				if !ts.Name.IsExported() || ts.Assign.IsValid() {
					continue // skip unexported types and aliases (type A = B)
				}
				switch t := ts.Type.(type) {
				case *ast.StructType:
					s, err := parseStruct(ts.Name.Name, t)
					if err != nil {
						return err
					}
					res.Structs = append(res.Structs, s)
				case *ast.Ident: // type Currency string
					if base, ok := basicTSType(t.Name); ok {
						named[ts.Name.Name] = &NamedType{Name: ts.Name.Name, Base: base}
					}
				}
			}
		}
	}
	return nil
}

// parseStruct converts one struct's fields into a Struct with fields sorted
// by JSON name.
func parseStruct(name string, st *ast.StructType) (Struct, error) {
	s := Struct{Name: name}
	for _, f := range st.Fields.List {
		if len(f.Names) == 0 {
			return Struct{}, fmt.Errorf("%s: embedded fields are not supported", name)
		}
		tag, err := jsonTag(f)
		if err != nil {
			return Struct{}, fmt.Errorf("%s: %w", name, err)
		}
		for _, n := range f.Names { // `A, B string` declares two fields
			if !n.IsExported() {
				continue // encoding/json ignores unexported fields
			}
			info := parseJSONTag(tag, n.Name)
			if info.Skip {
				continue
			}
			ts, err := tsType(f.Type, info.AsString)
			if err != nil {
				return Struct{}, fmt.Errorf("%s.%s: %w", name, n.Name, err)
			}
			s.Fields = append(s.Fields, Field{JSONName: info.Name, TSType: ts, Optional: info.Optional})
		}
	}
	slices.SortFunc(s.Fields, func(a, b Field) int {
		return strings.Compare(a.JSONName, b.JSONName)
	})
	return s, nil
}

// tsType maps a field's Go type expression to TypeScript, recursing through
// pointers and slices. asString applies the json ",string" option.
func tsType(expr ast.Expr, asString bool) (string, error) {
	switch t := expr.(type) {
	case *ast.Ident: // string, int64, Currency, TransferResponse, ...
		if base, ok := basicTSType(t.Name); ok {
			if asString {
				return "string", nil // ",string": 1000 is sent as "1000"
			}
			return base, nil
		}
		return t.Name, nil // a named type or struct declared in the input files

	case *ast.SelectorExpr: // pkg.Type, e.g. uuid.UUID
		if pkg, ok := t.X.(*ast.Ident); ok {
			switch pkg.Name + "." + t.Sel.Name {
			case "uuid.UUID", "time.Time":
				return "string", nil // both marshal to JSON strings
			}
		}
		return "", fmt.Errorf("unsupported external type %s", t.Sel.Name)

	case *ast.StarExpr: // *T -> T | null
		inner, err := tsType(t.X, asString)
		if err != nil {
			return "", err
		}
		return inner + " | null", nil

	case *ast.ArrayType: // []T or [N]T -> T[]
		if elt, ok := t.Elt.(*ast.Ident); ok && t.Len == nil &&
			(elt.Name == "byte" || elt.Name == "uint8") {
			return "string", nil // []byte is base64-encoded into a JSON string
		}
		inner, err := tsType(t.Elt, false) // ",string" never applies to elements
		if err != nil {
			return "", err
		}
		if strings.Contains(inner, "|") {
			inner = "(" + inner + ")" // (string | null)[], not string | null[]
		}
		return inner + "[]", nil
	}
	return "", fmt.Errorf("unsupported type %T", expr)
}

// jsonTag returns the value of a field's `json:"..."` tag key, or "" if the
// field has no tag or no json key.
func jsonTag(f *ast.Field) (string, error) {
	if f.Tag == nil {
		return "", nil
	}
	raw, err := strconv.Unquote(f.Tag.Value) // strip the surrounding backticks
	if err != nil {
		return "", fmt.Errorf("unquote tag %s: %w", f.Tag.Value, err)
	}
	return reflect.StructTag(raw).Get("json"), nil
}

// tagInfo is what a json tag tells us about one field.
type tagInfo struct {
	Name     string // JSON key
	Optional bool   // omitempty / omitzero -> "name?: T"
	AsString bool   // ",string" -> numbers and bools are sent as JSON strings
	Skip     bool   // json:"-" -> field never appears in JSON
}

// parseJSONTag applies encoding/json's rules to a tag value:
//
//	"-"            -> skip the field entirely
//	"-,"           -> a field literally named "-"
//	""  or ",opts" -> use the Go field name
//	"omitempty" / "omitzero" in opts -> optional ("name?: T")
//	"string" in opts -> int/float/bool encoded as a JSON string
func parseJSONTag(tag, goName string) tagInfo {
	if tag == "-" {
		return tagInfo{Skip: true}
	}
	name, opts, _ := strings.Cut(tag, ",")
	if name == "" {
		name = goName
	}
	info := tagInfo{Name: name}
	for _, opt := range strings.Split(opts, ",") {
		switch opt {
		case "omitempty", "omitzero":
			info.Optional = true
		case "string":
			info.AsString = true
		}
	}
	return info
}

// basicTSType maps a Go builtin type name to its TypeScript equivalent.
func basicTSType(goName string) (string, bool) {
	switch goName {
	case "string":
		return "string", true
	case "bool":
		return "boolean", true
	case "int", "int8", "int16", "int32", "int64",
		"uint", "uint8", "uint16", "uint32", "uint64",
		"float32", "float64", "byte", "rune":
		return "number", true
	}
	return "", false
}

// addConsts is pass 2: attach typed string constants to their named type,
// e.g. `GBP Currency = "GBP"` adds "GBP" to named["Currency"].Values.
func addConsts(files []*ast.File, named map[string]*NamedType) error {
	for _, f := range files {
		for _, decl := range f.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				vs := spec.(*ast.ValueSpec)
				typ, ok := vs.Type.(*ast.Ident) // nil Type (untyped const) -> ok == false
				if !ok || len(vs.Values) != len(vs.Names) {
					continue // untyped, or an implicit repeat with no value
				}
				nt, ok := named[typ.Name]
				if !ok || nt.Base != "string" {
					continue // not one of our named string types (e.g. iota ints)
				}
				for _, v := range vs.Values {
					lit, ok := v.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					s, err := strconv.Unquote(lit.Value) // `"GBP"` -> GBP
					if err != nil {
						return fmt.Errorf("unquote const %s: %w", lit.Value, err)
					}
					nt.Values = append(nt.Values, s)
				}
			}
		}
	}
	return nil
}

// Render writes res as TypeScript source: a header comment, one
// `export type` per named type, then one `export interface` per struct.
func Render(res *Result) string {
	var b strings.Builder
	b.WriteString("// Code generated by go2ts. DO NOT EDIT.\n")
	for _, nt := range res.NamedTypes {
		def := nt.Base // no constants -> plain alias, e.g. `= string`
		if len(nt.Values) > 0 {
			quoted := make([]string, len(nt.Values))
			for i, v := range nt.Values {
				quoted[i] = strconv.Quote(v) // GBP -> "GBP"
			}
			def = strings.Join(quoted, " | ")
		}
		fmt.Fprintf(&b, "\nexport type %s = %s;\n", nt.Name, def)
	}
	for _, s := range res.Structs {
		fmt.Fprintf(&b, "\nexport interface %s {\n", s.Name)
		for _, f := range s.Fields {
			opt := ""
			if f.Optional {
				opt = "?"
			}
			fmt.Fprintf(&b, "  %s%s: %s;\n", tsKey(f.JSONName), opt, f.TSType)
		}
		b.WriteString("}\n")
	}
	return b.String()
}

// tsKey returns name as a TS property key, quoting it when it is not a
// plain identifier (e.g. "-" from json:"-," or "event-type").
func tsKey(name string) string {
	for i, r := range name {
		ok := r == '_' || r == '$' || unicode.IsLetter(r) || (i > 0 && unicode.IsDigit(r))
		if !ok {
			return strconv.Quote(name)
		}
	}
	return name
}
