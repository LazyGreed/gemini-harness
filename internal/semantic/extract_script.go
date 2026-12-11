package semantic

import (
	"path"
	"regexp"
	"strings"
)

var (
	reScriptImportFrom = regexp.MustCompile(`(?m)^\s*(?:import|export)\s+(?:[^;]*?\s+from\s+)?["']([^"']+)["']`)
	reScriptRequire    = regexp.MustCompile(`\brequire\(\s*["']([^"']+)["']\s*\)`)
	reScriptDynImport  = regexp.MustCompile(`\bimport\(\s*["']([^"']+)["']\s*\)`)

	reScriptFunc      = regexp.MustCompile(`^(export\s+)?(default\s+)?(async\s+)?function\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*\(`)
	reScriptClass     = regexp.MustCompile(`^(export\s+)?(default\s+)?(abstract\s+)?class\s+([A-Za-z_$][A-Za-z0-9_$]*)\b`)
	reScriptInterface = regexp.MustCompile(`^(export\s+)?interface\s+([A-Za-z_$][A-Za-z0-9_$]*)\b`)
	reScriptType      = regexp.MustCompile(`^(export\s+)?type\s+([A-Za-z_$][A-Za-z0-9_$]*)\b`)
	reScriptConst     = regexp.MustCompile(`^(export\s+)?const\s+([A-Za-z_$][A-Za-z0-9_$]*)\b`)
	reScriptVar       = regexp.MustCompile(`^(export\s+)?(?:let|var)\s+([A-Za-z_$][A-Za-z0-9_$]*)\b`)
	reScriptMethod    = regexp.MustCompile(`^\s+(?:public\s+|private\s+|protected\s+|static\s+|readonly\s+|async\s+)*([A-Za-z_$][A-Za-z0-9_$]*)\s*\([^)]*\)\s*(?::\s*[^{]+)?\{`)
	reIdent           = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*)\b`)
)

var scriptKeywords = map[string]bool{
	"abstract": true, "any": true, "as": true, "async": true, "await": true,
	"boolean": true, "break": true, "case": true, "catch": true, "class": true,
	"const": true, "constructor": true, "continue": true, "debugger": true,
	"declare": true, "default": true, "delete": true, "do": true, "else": true,
	"enum": true, "export": true, "extends": true, "false": true, "finally": true,
	"for": true, "from": true, "function": true, "get": true, "if": true,
	"implements": true, "import": true, "in": true, "instanceof": true,
	"interface": true, "let": true, "module": true, "new": true, "null": true,
	"number": true, "object": true, "of": true, "package": true, "private": true,
	"protected": true, "public": true, "readonly": true, "require": true,
	"return": true, "set": true, "static": true, "string": true, "super": true,
	"switch": true, "symbol": true, "this": true, "throw": true, "true": true,
	"try": true, "type": true, "typeof": true, "undefined": true, "unknown": true,
	"var": true, "void": true, "while": true, "with": true, "yield": true,
}

func extractScript(relPath string, src []byte) extractedFile {
	text := string(src)
	out := extractedFile{
		Package: path.Dir(relPath),
	}

	seenImports := make(map[string]bool)
	addImport := func(spec string) {
		spec = strings.TrimSpace(spec)
		if spec == "" || seenImports[spec] {
			return
		}
		seenImports[spec] = true
		out.Imports = append(out.Imports, spec)
	}

	for _, m := range reScriptImportFrom.FindAllStringSubmatch(text, -1) {
		addImport(m[1])
	}
	for _, m := range reScriptRequire.FindAllStringSubmatch(text, -1) {
		addImport(m[1])
	}
	for _, m := range reScriptDynImport.FindAllStringSubmatch(text, -1) {
		addImport(m[1])
	}

	lines := strings.Split(text, "\n")
	inBlockComment := false
	currentClass := ""
	classBraceDepth := 0

	type refKey struct {
		symbol string
		line   int
		col    int
	}
	seenRefs := make(map[refKey]bool)

	for i, rawLine := range lines {
		lineNum := i + 1
		cleanLine, stillInBlock := stripScriptComments(rawLine, inBlockComment)
		inBlockComment = stillInBlock
		trimmed := strings.TrimSpace(cleanLine)
		if trimmed == "" {
			continue
		}

		indent := leadingIndent(cleanLine)
		declaredName := ""
		openedClass := false

		switch {
		case reScriptFunc.MatchString(trimmed):
			m := reScriptFunc.FindStringSubmatch(trimmed)
			declaredName = m[4]
			out.Symbols = append(out.Symbols, Symbol{
				Name:      declaredName,
				Kind:      KindFunc,
				File:      relPath,
				Package:   out.Package,
				Line:      lineNum,
				Signature: trimmed,
				Exported:  strings.TrimSpace(m[1]) != "",
			})
		case reScriptClass.MatchString(trimmed):
			m := reScriptClass.FindStringSubmatch(trimmed)
			declaredName = m[4]
			currentClass = declaredName
			classBraceDepth = strings.Count(cleanLine, "{") - strings.Count(cleanLine, "}")
			openedClass = true
			out.Symbols = append(out.Symbols, Symbol{
				Name:     declaredName,
				Kind:     KindClass,
				File:     relPath,
				Package:  out.Package,
				Line:     lineNum,
				Exported: strings.TrimSpace(m[1]) != "",
			})
		case reScriptInterface.MatchString(trimmed):
			m := reScriptInterface.FindStringSubmatch(trimmed)
			declaredName = m[2]
			out.Symbols = append(out.Symbols, Symbol{
				Name:     declaredName,
				Kind:     KindInterface,
				File:     relPath,
				Package:  out.Package,
				Line:     lineNum,
				Exported: strings.TrimSpace(m[1]) != "",
			})
		case reScriptType.MatchString(trimmed):
			m := reScriptType.FindStringSubmatch(trimmed)
			declaredName = m[2]
			out.Symbols = append(out.Symbols, Symbol{
				Name:     declaredName,
				Kind:     KindType,
				File:     relPath,
				Package:  out.Package,
				Line:     lineNum,
				Exported: strings.TrimSpace(m[1]) != "",
			})
		case reScriptConst.MatchString(trimmed):
			m := reScriptConst.FindStringSubmatch(trimmed)
			exported := strings.TrimSpace(m[1]) != ""
			if indent == 0 || exported {
				declaredName = m[2]
				out.Symbols = append(out.Symbols, Symbol{
					Name:     declaredName,
					Kind:     KindConst,
					File:     relPath,
					Package:  out.Package,
					Line:     lineNum,
					Exported: exported,
				})
			}
		case reScriptVar.MatchString(trimmed):
			m := reScriptVar.FindStringSubmatch(trimmed)
			exported := strings.TrimSpace(m[1]) != ""
			if indent == 0 || exported {
				declaredName = m[2]
				out.Symbols = append(out.Symbols, Symbol{
					Name:     declaredName,
					Kind:     KindVar,
					File:     relPath,
					Package:  out.Package,
					Line:     lineNum,
					Exported: exported,
				})
			}
		default:
			if currentClass != "" && reScriptMethod.MatchString(cleanLine) {
				m := reScriptMethod.FindStringSubmatch(cleanLine)
				name := m[1]
				if !scriptKeywords[name] {
					declaredName = name
					out.Symbols = append(out.Symbols, Symbol{
						Name:      declaredName,
						Kind:      KindMethod,
						File:      relPath,
						Package:   out.Package,
						Line:      lineNum,
						Receiver:  currentClass,
						Signature: trimmed,
						Exported:  !strings.HasPrefix(declaredName, "_") && !strings.HasPrefix(trimmed, "private "),
					})
				}
			}
		}

		if currentClass != "" && !openedClass {
			classBraceDepth += strings.Count(cleanLine, "{") - strings.Count(cleanLine, "}")
			if classBraceDepth <= 0 {
				currentClass = ""
				classBraceDepth = 0
			}
		}

		// Skip pure import lines for identifier references so imports don't pollute refs.
		if strings.HasPrefix(trimmed, "import ") {
			continue
		}
		noStrings := stripQuotedLiterals(cleanLine)
		declSkipped := false
		for _, loc := range reIdent.FindAllStringSubmatchIndex(noStrings, -1) {
			ident := noStrings[loc[2]:loc[3]]
			if scriptKeywords[ident] || len(ident) <= 1 {
				continue
			}
			if !declSkipped && declaredName != "" && ident == declaredName {
				declSkipped = true
				continue
			}
			col := loc[2] + 1
			key := refKey{symbol: ident, line: lineNum, col: col}
			if seenRefs[key] {
				continue
			}
			seenRefs[key] = true
			out.References = append(out.References, Reference{
				Symbol:  ident,
				File:    relPath,
				Line:    lineNum,
				Column:  col,
				Context: sourceLine(lines, lineNum),
			})
		}
	}

	return out
}

func stripScriptComments(line string, inBlock bool) (string, bool) {
	var b strings.Builder
	i := 0
	for i < len(line) {
		if inBlock {
			if i+1 < len(line) && line[i] == '*' && line[i+1] == '/' {
				inBlock = false
				i += 2
				continue
			}
			i++
			continue
		}
		if i+1 < len(line) && line[i] == '/' && line[i+1] == '/' {
			break
		}
		if i+1 < len(line) && line[i] == '/' && line[i+1] == '*' {
			inBlock = true
			i += 2
			continue
		}
		b.WriteByte(line[i])
		i++
	}
	return b.String(), inBlock
}

func stripQuotedLiterals(line string) string {
	var b strings.Builder
	var quote byte
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if quote != 0 {
			if escaped {
				escaped = false
				b.WriteByte(' ')
				continue
			}
			if ch == '\\' {
				escaped = true
				b.WriteByte(' ')
				continue
			}
			if ch == quote {
				quote = 0
			}
			b.WriteByte(' ')
			continue
		}
		if ch == '"' || ch == '\'' || ch == '`' {
			quote = ch
			b.WriteByte(' ')
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}
