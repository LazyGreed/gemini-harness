package hostpath

import (
	"path/filepath"
	"strconv"
	"strings"
)

// DiffHeader represents a parsed unified-diff file header line ("--- " or "+++ ").
type DiffHeader struct {
	Marker    string // "--- " or "+++ "
	Path      string // unquoted path with literal "a/" or "b/" stripped (or "/dev/null")
	HasPrefix bool   // true if the path carried a literal "a/" (for "--- ") or "b/" (for "+++ ") prefix
	Quoted    bool   // true if the raw path token was C/git-quoted
	Suffix    string // trailing "\t<timestamp>" and/or "\r", preserved verbatim
}

// ParseDiffHeader parses a unified-diff file header line ("--- " or "+++ ").
// It splits any trailing "\t<timestamp>", unquotes C/git-quoted paths, preserves
// "/dev/null", and strips a single literal "a/" (for "--- ") or "b/" (for "+++ ")
// prefix following standard patch -p1 semantics.
func ParseDiffHeader(line string) (DiffHeader, bool) {
	var marker, stripPrefix string
	switch {
	case strings.HasPrefix(line, "--- "):
		marker = "--- "
		stripPrefix = "a/"
	case strings.HasPrefix(line, "+++ "):
		marker = "+++ "
		stripPrefix = "b/"
	default:
		return DiffHeader{}, false
	}

	rawPath, suffix := splitDiffHeaderSuffix(line[len(marker):])
	rawPath = strings.TrimSpace(rawPath)

	quoted := false
	path := rawPath
	if len(path) >= 2 && path[0] == '"' && path[len(path)-1] == '"' {
		if unquoted, err := strconv.Unquote(path); err == nil {
			path = unquoted
			quoted = true
		}
	}

	hasPrefix := false
	if path != "/dev/null" && strings.HasPrefix(path, stripPrefix) {
		path = strings.TrimPrefix(path, stripPrefix)
		hasPrefix = true
	}

	return DiffHeader{
		Marker:    marker,
		Path:      path,
		HasPrefix: hasPrefix,
		Quoted:    quoted,
		Suffix:    suffix,
	}, true
}

// FormatDiffHeader formats a unified-diff file header line for marker ("--- " or "+++ ")
// and path. Absolute paths are emitted bare (without "a/" or "b/"); relative paths
// carry the standard "a/" or "b/" prefix. When quoted is true or the formatted path
// contains characters that would break header parsing, the path is C/git-quoted.
func FormatDiffHeader(marker, path string, quoted bool, suffix string) string {
	if path == "/dev/null" {
		return marker + path + suffix
	}
	formatted := path
	if !filepath.IsAbs(path) && !strings.HasPrefix(path, "/") {
		switch marker {
		case "--- ":
			formatted = "a/" + path
		case "+++ ":
			formatted = "b/" + path
		}
	}
	if quoted || needsDiffQuoting(formatted) {
		formatted = strconv.Quote(formatted)
	}
	return marker + formatted + suffix
}

func splitDiffHeaderSuffix(rest string) (rawPath, suffix string) {
	trimmedLeft := strings.TrimLeft(rest, " ")
	if strings.HasPrefix(trimmedLeft, `"`) {
		start := len(rest) - len(trimmedLeft)
		for i := start + 1; i < len(rest); i++ {
			if rest[i] == '\\' {
				i++
				continue
			}
			if rest[i] == '"' {
				tail := rest[i+1:]
				if tab := strings.IndexByte(tail, '\t'); tab >= 0 {
					cut := i + 1 + tab
					return rest[:cut], rest[cut:]
				}
				if strings.HasSuffix(rest, "\r") {
					return strings.TrimSuffix(rest, "\r"), "\r"
				}
				return rest, ""
			}
		}
	}
	if tab := strings.IndexByte(rest, '\t'); tab >= 0 {
		return rest[:tab], rest[tab:]
	}
	if strings.HasSuffix(rest, "\r") {
		return strings.TrimSuffix(rest, "\r"), "\r"
	}
	return rest, ""
}

func needsDiffQuoting(p string) bool {
	return strings.ContainsAny(p, "\t\r\n\"\\")
}
