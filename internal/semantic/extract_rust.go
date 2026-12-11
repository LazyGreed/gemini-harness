package semantic

import (
	"path"
	"regexp"
	"strings"
)

var (
	reRustUse    = regexp.MustCompile(`^(?:pub(?:\([^)]*\))?\s+)?use\s+([^;]+);`)
	reRustFn     = regexp.MustCompile(`^(pub(?:\([^)]*\))?\s+)?(?:default\s+)?(?:const\s+)?(?:async\s+)?(?:unsafe\s+)?(?:extern\s+"[^"]*"\s+)?fn\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	reRustStruct = regexp.MustCompile(`^(pub(?:\([^)]*\))?\s+)?struct\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	reRustEnum   = regexp.MustCompile(`^(pub(?:\([^)]*\))?\s+)?enum\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	reRustTrait  = regexp.MustCompile(`^(pub(?:\([^)]*\))?\s+)?(?:unsafe\s+)?trait\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	reRustImpl   = regexp.MustCompile(`^(?:unsafe\s+)?impl(?:<[^>]*>)?\s+(?:([A-Za-z_][A-Za-z0-9_:]*)(?:<[^>]*>)?\s+for\s+)?([A-Za-z_][A-Za-z0-9_:]*)`)
	reRustType   = regexp.MustCompile(`^(pub(?:\([^)]*\))?\s+)?type\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	reRustConst  = regexp.MustCompile(`^(pub(?:\([^)]*\))?\s+)?const\s+([A-Za-z_][A-Za-z0-9_]*)\s*:`)
	reRustStatic = regexp.MustCompile(`^(pub(?:\([^)]*\))?\s+)?static\s+(?:mut\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*:`)
	reRustMod    = regexp.MustCompile(`^(pub(?:\([^)]*\))?\s+)?mod\s+([A-Za-z_][A-Za-z0-9_]*)\s*(;|{)`)
)

var rustKeywords = map[string]bool{
	"as": true, "async": true, "await": true, "break": true, "const": true,
	"continue": true, "crate": true, "dyn": true, "else": true, "enum": true,
	"extern": true, "false": true, "fn": true, "for": true, "if": true,
	"impl": true, "in": true, "let": true, "loop": true, "match": true,
	"mod": true, "move": true, "mut": true, "pub": true, "ref": true,
	"return": true, "self": true, "Self": true, "static": true, "struct": true,
	"super": true, "trait": true, "true": true, "type": true, "unsafe": true,
	"use": true, "where": true, "while": true,
	"bool": true, "char": true, "str": true, "i8": true, "i16": true, "i32": true,
	"i64": true, "i128": true, "isize": true, "u8": true, "u16": true, "u32": true,
	"u64": true, "u128": true, "usize": true, "f32": true, "f64": true,
	"Some": true, "None": true, "Ok": true, "Err": true, "Option": true,
	"Result": true, "String": true, "Vec": true, "Box": true,
}

func extractRust(relPath string, src []byte) extractedFile {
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
	blockCommentDepth := 0
	currentBlock := ""
	blockBraceDepth := 0

	type refKey struct {
		symbol string
		line   int
		col    int
	}
	seenRefs := make(map[refKey]bool)

	for i, rawLine := range lines {
		lineNum := i + 1
		cleanLine, nextDepth := stripRustComments(rawLine, blockCommentDepth)
		blockCommentDepth = nextDepth
		trimmed := strings.TrimSpace(cleanLine)
		if trimmed == "" {
			continue
		}

		// Skip attribute lines like #[derive(Debug)] for declaration matching.
		if strings.HasPrefix(trimmed, "#[") || strings.HasPrefix(trimmed, "#![") {
			continue
		}

		indent := leadingIndent(cleanLine)
		declaredName := ""
		openedBlock := false

		if m := reRustUse.FindStringSubmatch(trimmed); m != nil {
			for _, expanded := range expandRustUse(m[1]) {
				addImport(expanded)
			}
			// Also record imported terminal identifiers as references? Skip pure use lines
			// (matching Go/JS/Python behavior so use statements don't pollute symbol refs).
			if currentBlock != "" {
				blockBraceDepth += strings.Count(cleanLine, "{") - strings.Count(cleanLine, "}")
				if blockBraceDepth <= 0 {
					currentBlock = ""
					blockBraceDepth = 0
				}
			}
			continue
		}

		switch {
		case reRustFn.MatchString(trimmed):
			m := reRustFn.FindStringSubmatch(trimmed)
			declaredName = m[2]
			kind := KindFunc
			recv := ""
			if currentBlock != "" && blockBraceDepth > 0 {
				kind = KindMethod
				recv = currentBlock
			}
			out.Symbols = append(out.Symbols, Symbol{
				Name:      declaredName,
				Kind:      kind,
				File:      relPath,
				Package:   out.Package,
				Line:      lineNum,
				Receiver:  recv,
				Signature: trimmed,
				Exported:  strings.TrimSpace(m[1]) != "",
			})
		case reRustStruct.MatchString(trimmed):
			m := reRustStruct.FindStringSubmatch(trimmed)
			declaredName = m[2]
			out.Symbols = append(out.Symbols, Symbol{
				Name:      declaredName,
				Kind:      KindStruct,
				File:      relPath,
				Package:   out.Package,
				Line:      lineNum,
				Signature: trimmed,
				Exported:  strings.TrimSpace(m[1]) != "",
			})
		case reRustEnum.MatchString(trimmed):
			m := reRustEnum.FindStringSubmatch(trimmed)
			declaredName = m[2]
			out.Symbols = append(out.Symbols, Symbol{
				Name:      declaredName,
				Kind:      KindEnum,
				File:      relPath,
				Package:   out.Package,
				Line:      lineNum,
				Signature: trimmed,
				Exported:  strings.TrimSpace(m[1]) != "",
			})
		case reRustTrait.MatchString(trimmed):
			m := reRustTrait.FindStringSubmatch(trimmed)
			declaredName = m[2]
			currentBlock = declaredName
			blockBraceDepth = strings.Count(cleanLine, "{") - strings.Count(cleanLine, "}")
			openedBlock = true
			out.Symbols = append(out.Symbols, Symbol{
				Name:      declaredName,
				Kind:      KindTrait,
				File:      relPath,
				Package:   out.Package,
				Line:      lineNum,
				Signature: trimmed,
				Exported:  strings.TrimSpace(m[1]) != "",
			})
		case reRustImpl.MatchString(trimmed):
			m := reRustImpl.FindStringSubmatch(trimmed)
			traitName := rustShortName(m[1])
			targetName := rustShortName(m[2])
			if targetName != "" {
				currentBlock = targetName
				blockBraceDepth = strings.Count(cleanLine, "{") - strings.Count(cleanLine, "}")
				openedBlock = true
				out.Symbols = append(out.Symbols, Symbol{
					Name:      targetName,
					Kind:      KindImpl,
					File:      relPath,
					Package:   out.Package,
					Line:      lineNum,
					Receiver:  traitName,
					Signature: trimmed,
					Exported:  true,
				})
			}
		case reRustType.MatchString(trimmed):
			m := reRustType.FindStringSubmatch(trimmed)
			declaredName = m[2]
			out.Symbols = append(out.Symbols, Symbol{
				Name:      declaredName,
				Kind:      KindType,
				File:      relPath,
				Package:   out.Package,
				Line:      lineNum,
				Signature: trimmed,
				Exported:  strings.TrimSpace(m[1]) != "",
			})
		case reRustConst.MatchString(trimmed):
			m := reRustConst.FindStringSubmatch(trimmed)
			if indent == 0 || strings.TrimSpace(m[1]) != "" || currentBlock != "" {
				declaredName = m[2]
				out.Symbols = append(out.Symbols, Symbol{
					Name:      declaredName,
					Kind:      KindConst,
					File:      relPath,
					Package:   out.Package,
					Line:      lineNum,
					Receiver:  currentBlock,
					Signature: trimmed,
					Exported:  strings.TrimSpace(m[1]) != "",
				})
			}
		case reRustStatic.MatchString(trimmed):
			m := reRustStatic.FindStringSubmatch(trimmed)
			if indent == 0 || strings.TrimSpace(m[1]) != "" {
				declaredName = m[2]
				out.Symbols = append(out.Symbols, Symbol{
					Name:      declaredName,
					Kind:      KindVar,
					File:      relPath,
					Package:   out.Package,
					Line:      lineNum,
					Signature: trimmed,
					Exported:  strings.TrimSpace(m[1]) != "",
				})
			}
		case reRustMod.MatchString(trimmed):
			m := reRustMod.FindStringSubmatch(trimmed)
			declaredName = m[2]
			out.Symbols = append(out.Symbols, Symbol{
				Name:      declaredName,
				Kind:      KindModule,
				File:      relPath,
				Package:   out.Package,
				Line:      lineNum,
				Signature: trimmed,
				Exported:  strings.TrimSpace(m[1]) != "",
			})
			if m[3] == ";" {
				addImport("mod::" + declaredName)
			}
		}

		if currentBlock != "" && !openedBlock {
			blockBraceDepth += strings.Count(cleanLine, "{") - strings.Count(cleanLine, "}")
			if blockBraceDepth <= 0 {
				currentBlock = ""
				blockBraceDepth = 0
			}
		}

		noStrings := stripRustStrings(cleanLine)
		declSkipped := false
		for _, loc := range reIdent.FindAllStringSubmatchIndex(noStrings, -1) {
			ident := noStrings[loc[2]:loc[3]]
			if rustKeywords[ident] || len(ident) <= 1 {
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

func rustShortName(pathExpr string) string {
	pathExpr = strings.TrimSpace(pathExpr)
	if pathExpr == "" {
		return ""
	}
	if idx := strings.LastIndex(pathExpr, "::"); idx >= 0 {
		return pathExpr[idx+2:]
	}
	return pathExpr
}

func expandRustUse(spec string) []string {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil
	}
	openIdx := strings.IndexByte(spec, '{')
	closeIdx := strings.LastIndexByte(spec, '}')
	if openIdx < 0 || closeIdx <= openIdx {
		// Strip trailing " as Alias".
		if asIdx := strings.Index(spec, " as "); asIdx >= 0 {
			spec = strings.TrimSpace(spec[:asIdx])
		}
		if spec == "" {
			return nil
		}
		return []string{spec}
	}
	prefix := strings.TrimSuffix(strings.TrimSpace(spec[:openIdx]), "::")
	inner := spec[openIdx+1 : closeIdx]
	var out []string
	for part := range strings.SplitSeq(inner, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if asIdx := strings.Index(part, " as "); asIdx >= 0 {
			part = strings.TrimSpace(part[:asIdx])
		}
		if part == "self" {
			if prefix != "" {
				out = append(out, prefix)
			}
			continue
		}
		if prefix != "" {
			out = append(out, prefix+"::"+part)
		} else {
			out = append(out, part)
		}
	}
	return out
}

func stripRustComments(line string, depth int) (string, int) {
	var b strings.Builder
	b.Grow(len(line))
	inString := false
	escaped := false
	for i := 0; i < len(line); {
		if depth > 0 {
			if i+1 < len(line) && line[i] == '/' && line[i+1] == '*' {
				depth++
				b.WriteString("  ")
				i += 2
				continue
			}
			if i+1 < len(line) && line[i] == '*' && line[i+1] == '/' {
				depth--
				b.WriteString("  ")
				i += 2
				continue
			}
			b.WriteByte(' ')
			i++
			continue
		}
		if inString {
			ch := line[i]
			b.WriteByte(ch)
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			i++
			continue
		}
		if line[i] == '"' {
			inString = true
			b.WriteByte('"')
			i++
			continue
		}
		if i+1 < len(line) && line[i] == '/' && line[i+1] == '/' {
			break
		}
		if i+1 < len(line) && line[i] == '/' && line[i+1] == '*' {
			depth++
			b.WriteString("  ")
			i += 2
			continue
		}
		b.WriteByte(line[i])
		i++
	}
	return b.String(), depth
}

func stripRustStrings(line string) string {
	var b strings.Builder
	b.Grow(len(line))
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if inDouble {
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
			if ch == '"' {
				inDouble = false
			}
			b.WriteByte(' ')
			continue
		}
		if ch == '"' {
			inDouble = true
			b.WriteByte(' ')
			continue
		}
		// Skip single-character literals like 'a' or '\n' without confusing lifetimes like 'a or 'static.
		if ch == '\'' {
			if i+2 < len(line) && line[i+1] != '\\' && line[i+2] == '\'' {
				b.WriteString("   ")
				i += 2
				continue
			}
			if i+3 < len(line) && line[i+1] == '\\' && line[i+3] == '\'' {
				b.WriteString("    ")
				i += 3
				continue
			}
		}
		b.WriteByte(ch)
	}
	return b.String()
}
