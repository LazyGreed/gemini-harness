package semantic

import (
	"path"
	"regexp"
	"strings"
)

var (
	rePyImport     = regexp.MustCompile(`^\s*import\s+([A-Za-z0-9_.,\s]+)`)
	rePyFromImport = regexp.MustCompile(`^\s*from\s+(\.+[A-Za-z0-9_.]*|[A-Za-z0-9_.]+)\s+import\s+`)
	rePyClass      = regexp.MustCompile(`^(\s*)class\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	rePyDef        = regexp.MustCompile(`^(\s*)(?:async\s+)?def\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(`)
	rePyAssign     = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*(?::[^=]+)?=\s*`)
)

var pyKeywords = map[string]bool{
	"False": true, "None": true, "True": true, "and": true, "as": true,
	"assert": true, "async": true, "await": true, "break": true, "class": true,
	"continue": true, "def": true, "del": true, "elif": true, "else": true,
	"except": true, "finally": true, "for": true, "from": true, "global": true,
	"if": true, "import": true, "in": true, "is": true, "lambda": true,
	"nonlocal": true, "not": true, "or": true, "pass": true, "raise": true,
	"return": true, "self": true, "cls": true, "try": true, "while": true,
	"with": true, "yield": true, "int": true, "str": true, "float": true,
	"bool": true, "list": true, "dict": true, "set": true, "tuple": true,
}

func extractPython(relPath string, src []byte) extractedFile {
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

	lines := strings.Split(string(src), "\n")
	currentClass := ""
	classIndent := -1
	inTripleQuote := ""

	type refKey struct {
		symbol string
		line   int
		col    int
	}
	seenRefs := make(map[refKey]bool)

	for i, rawLine := range lines {
		lineNum := i + 1
		cleanLine, nextTriple := stripPythonDocstringsAndComments(rawLine, inTripleQuote)
		inTripleQuote = nextTriple
		trimmed := strings.TrimSpace(cleanLine)
		if trimmed == "" {
			continue
		}

		indent := leadingIndent(cleanLine)
		if currentClass != "" && indent <= classIndent {
			currentClass = ""
			classIndent = -1
		}

		if m := rePyFromImport.FindStringSubmatch(cleanLine); m != nil {
			addImport(m[1])
			continue
		}
		if m := rePyImport.FindStringSubmatch(cleanLine); m != nil {
			for part := range strings.SplitSeq(m[1], ",") {
				fields := strings.Fields(part)
				if len(fields) > 0 {
					addImport(fields[0])
				}
			}
			continue
		}

		declaredName := ""
		switch {
		case rePyClass.MatchString(cleanLine):
			m := rePyClass.FindStringSubmatch(cleanLine)
			declaredName = m[2]
			currentClass = declaredName
			classIndent = len(m[1])
			out.Symbols = append(out.Symbols, Symbol{
				Name:     declaredName,
				Kind:     KindClass,
				File:     relPath,
				Package:  out.Package,
				Line:     lineNum,
				Exported: !strings.HasPrefix(declaredName, "_"),
			})
		case rePyDef.MatchString(cleanLine):
			m := rePyDef.FindStringSubmatch(cleanLine)
			declaredName = m[2]
			kind := KindFunc
			recv := ""
			if currentClass != "" && len(m[1]) > classIndent {
				kind = KindMethod
				recv = currentClass
			}
			out.Symbols = append(out.Symbols, Symbol{
				Name:      declaredName,
				Kind:      kind,
				File:      relPath,
				Package:   out.Package,
				Line:      lineNum,
				Receiver:  recv,
				Signature: trimmed,
				Exported:  !strings.HasPrefix(declaredName, "_"),
			})
		case indent == 0 && rePyAssign.MatchString(cleanLine):
			m := rePyAssign.FindStringSubmatch(cleanLine)
			declaredName = m[1]
			kind := KindVar
			if isAllCaps(declaredName) {
				kind = KindConst
			}
			out.Symbols = append(out.Symbols, Symbol{
				Name:     declaredName,
				Kind:     kind,
				File:     relPath,
				Package:  out.Package,
				Line:     lineNum,
				Exported: !strings.HasPrefix(declaredName, "_"),
			})
		}

		noStrings := stripQuotedLiterals(cleanLine)
		declSkipped := false
		for _, loc := range reIdent.FindAllStringSubmatchIndex(noStrings, -1) {
			ident := noStrings[loc[2]:loc[3]]
			if pyKeywords[ident] || len(ident) <= 1 {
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

// stripPythonDocstringsAndComments removes triple-quoted string spans (across lines)
// and trailing `#` comments outside strings, preserving leading indentation and column offsets.
func stripPythonDocstringsAndComments(line, tripleQuote string) (string, string) {
	var b strings.Builder
	b.Grow(len(line))
	var quote byte
	escaped := false

	for i := 0; i < len(line); {
		if tripleQuote != "" {
			if escaped {
				escaped = false
				b.WriteByte(' ')
				i++
				continue
			}
			if line[i] == '\\' {
				escaped = true
				b.WriteByte(' ')
				i++
				continue
			}
			if strings.HasPrefix(line[i:], tripleQuote) {
				tripleQuote = ""
				b.WriteString("   ")
				i += 3
				continue
			}
			b.WriteByte(' ')
			i++
			continue
		}

		ch := line[i]
		if quote != 0 {
			b.WriteByte(ch)
			if escaped {
				escaped = false
				i++
				continue
			}
			if ch == '\\' {
				escaped = true
				i++
				continue
			}
			if ch == quote {
				quote = 0
			}
			i++
			continue
		}

		if strings.HasPrefix(line[i:], `"""`) || strings.HasPrefix(line[i:], `'''`) {
			tripleQuote = line[i : i+3]
			b.WriteString("   ")
			i += 3
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			b.WriteByte(ch)
			i++
			continue
		}
		if ch == '#' {
			break
		}
		b.WriteByte(ch)
		i++
	}
	return b.String(), tripleQuote
}

func leadingIndent(line string) int {
	n := 0
	for i := 0; i < len(line); i++ {
		if line[i] == ' ' {
			n++
		} else if line[i] == '\t' {
			n += 4
		} else {
			break
		}
	}
	return n
}

func isAllCaps(s string) bool {
	hasLetter := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch >= 'a' && ch <= 'z' {
			return false
		}
		if ch >= 'A' && ch <= 'Z' {
			hasLetter = true
		}
	}
	return hasLetter
}
