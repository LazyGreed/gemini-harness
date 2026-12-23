package semantic

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"strconv"
	"strings"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

type extractedFile struct {
	Package    string
	Imports    []string
	Symbols    []Symbol
	References []Reference
}

var goBuiltinSkip = map[string]bool{
	"_": true, "true": true, "false": true, "iota": true, "nil": true,
	"bool": true, "byte": true, "complex64": true, "complex128": true,
	"error": true, "float32": true, "float64": true, "int": true,
	"int8": true, "int16": true, "int32": true, "int64": true,
	"rune": true, "string": true, "uint": true, "uint8": true,
	"uint16": true, "uint32": true, "uint64": true, "uintptr": true,
	"any": true, "comparable": true,
	"append": true, "cap": true, "clear": true, "close": true,
	"complex": true, "copy": true, "delete": true, "imag": true,
	"len": true, "make": true, "max": true, "min": true,
	"new": true, "panic": true, "print": true, "println": true,
	"real": true, "recover": true,
}

func extractGo(relPath string, src []byte) (extractedFile, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, relPath, src, parser.SkipObjectResolution)
	if err != nil && file == nil {
		return extractedFile{}, fmt.Errorf("parse go %s: %w", relPath, err)
	}

	out := extractedFile{}
	if file.Name != nil {
		out.Package = file.Name.Name
	}

	seenImports := make(map[string]bool, len(file.Imports))
	for _, imp := range file.Imports {
		if imp == nil || imp.Path == nil {
			continue
		}
		unquoted, unqErr := strconv.Unquote(imp.Path.Value)
		if unqErr != nil || unquoted == "" || seenImports[unquoted] {
			continue
		}
		seenImports[unquoted] = true
		out.Imports = append(out.Imports, unquoted)
	}

	declPositions := make(map[token.Pos]bool)
	if file.Name != nil {
		declPositions[file.Name.Pos()] = true
	}

	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name == nil {
				continue
			}
			declPositions[d.Name.Pos()] = true
			name := d.Name.Name
			if name == "_" {
				continue
			}
			kind := KindFunc
			recv := ""
			if d.Recv != nil && len(d.Recv.List) > 0 {
				kind = KindMethod
				recv = formatExpr(fset, d.Recv.List[0].Type)
			}
			pos := fset.Position(d.Pos())
			endPos := fset.Position(d.End())
			out.Symbols = append(out.Symbols, Symbol{
				Name:      name,
				Kind:      kind,
				File:      relPath,
				Package:   out.Package,
				Line:      pos.Line,
				EndLine:   endPos.Line,
				Receiver:  recv,
				Signature: formatFuncSignature(fset, d),
				Exported:  ast.IsExported(name),
			})
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if s.Name == nil {
						continue
					}
					declPositions[s.Name.Pos()] = true
					name := s.Name.Name
					if name == "_" {
						continue
					}
					kind := KindType
					switch s.Type.(type) {
					case *ast.StructType:
						kind = KindStruct
					case *ast.InterfaceType:
						kind = KindInterface
					}
					pos := fset.Position(s.Pos())
					endPos := fset.Position(s.End())
					out.Symbols = append(out.Symbols, Symbol{
						Name:     name,
						Kind:     kind,
						File:     relPath,
						Package:  out.Package,
						Line:     pos.Line,
						EndLine:  endPos.Line,
						Exported: ast.IsExported(name),
					})
				case *ast.ValueSpec:
					kind := KindVar
					if d.Tok == token.CONST {
						kind = KindConst
					}
					for _, ident := range s.Names {
						if ident == nil {
							continue
						}
						declPositions[ident.Pos()] = true
						if ident.Name == "_" {
							continue
						}
						pos := fset.Position(ident.Pos())
						endPos := fset.Position(s.End())
						out.Symbols = append(out.Symbols, Symbol{
							Name:     ident.Name,
							Kind:     kind,
							File:     relPath,
							Package:  out.Package,
							Line:     pos.Line,
							EndLine:  endPos.Line,
							Exported: ast.IsExported(ident.Name),
						})
					}
				}
			}
		}
	}

	lines := strings.Split(string(src), "\n")
	type refKey struct {
		symbol string
		line   int
		col    int
	}
	seenRefs := make(map[refKey]bool)

	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.ImportSpec:
			return false
		case *ast.Ident:
			if declPositions[node.Pos()] {
				return true
			}
			if goBuiltinSkip[node.Name] || len(node.Name) == 0 {
				return true
			}
			pos := fset.Position(node.Pos())
			if pos.Line <= 0 {
				return true
			}
			key := refKey{symbol: node.Name, line: pos.Line, col: pos.Column}
			if seenRefs[key] {
				return true
			}
			seenRefs[key] = true
			out.References = append(out.References, Reference{
				Symbol:  node.Name,
				File:    relPath,
				Line:    pos.Line,
				Column:  pos.Column,
				Context: sourceLine(lines, pos.Line),
			})
		}
		return true
	})

	return out, nil
}

func formatExpr(fset *token.FileSet, expr ast.Expr) string {
	if expr == nil {
		return ""
	}
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, fset, expr); err != nil {
		return ""
	}
	return buf.String()
}

func formatFuncSignature(fset *token.FileSet, d *ast.FuncDecl) string {
	if d == nil || d.Type == nil {
		return ""
	}
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, fset, d.Type); err != nil {
		return ""
	}
	return buf.String()
}

func sourceLine(lines []string, line int) string {
	if line < 1 || line > len(lines) {
		return ""
	}
	return safefs.TruncateUTF8(strings.TrimSpace(lines[line-1]), 160)
}
