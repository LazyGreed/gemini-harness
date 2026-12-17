package semantic

import "time"

// SymbolKind classifies a semantic symbol extracted from source code.
type SymbolKind string

const (
	KindFunc      SymbolKind = "func"
	KindMethod    SymbolKind = "method"
	KindType      SymbolKind = "type"
	KindInterface SymbolKind = "interface"
	KindStruct    SymbolKind = "struct"
	KindConst     SymbolKind = "const"
	KindVar       SymbolKind = "var"
	KindClass     SymbolKind = "class"
	KindEnum      SymbolKind = "enum"
	KindTrait     SymbolKind = "trait"
	KindImpl      SymbolKind = "impl"
	KindModule    SymbolKind = "mod"
)

// Valid reports whether k is a recognized SymbolKind.
func (k SymbolKind) Valid() bool {
	switch k {
	case KindFunc, KindMethod, KindType, KindInterface, KindStruct, KindConst, KindVar, KindClass, KindEnum, KindTrait, KindImpl, KindModule:
		return true
	default:
		return false
	}
}

// Language identifies the source language of an indexed file.
type Language string

const (
	LangGo         Language = "go"
	LangTypeScript Language = "typescript"
	LangJavaScript Language = "javascript"
	LangPython     Language = "python"
	LangRust       Language = "rust"
)

// Symbol represents a top-level or member declaration extracted from a source file.
type Symbol struct {
	Name      string     `json:"name"`
	Kind      SymbolKind `json:"kind"`
	File      string     `json:"file"`
	Package   string     `json:"package,omitempty"`
	Line      int        `json:"line"`
	EndLine   int        `json:"end_line,omitempty"`
	Receiver  string     `json:"receiver,omitempty"`
	Signature string     `json:"signature,omitempty"`
	Exported  bool       `json:"exported"`
}

// Reference records a usage site of an identifier in a source file.
type Reference struct {
	Symbol  string `json:"symbol"`
	File    string `json:"file"`
	Line    int    `json:"line"`
	Column  int    `json:"column,omitempty"`
	Context string `json:"context,omitempty"`
}

// FileNode stores the incremental metadata, symbols, imports, and references for one file.
type FileNode struct {
	Path            string      `json:"path"`
	Language        Language    `json:"language"`
	Package         string      `json:"package,omitempty"`
	ModTimeUnixNano int64       `json:"mod_time_unix_nano"`
	Size            int64       `json:"size"`
	SHA256          string      `json:"sha256"`
	Imports         []string    `json:"imports,omitempty"`
	Symbols         []Symbol    `json:"symbols,omitempty"`
	References      []Reference `json:"references,omitempty"`
}

// DependencyGraph holds forward (imports/dependencies) and reverse (dependents) edges
// for both files and Go packages.
type DependencyGraph struct {
	Forward map[string][]string `json:"forward"`
	Reverse map[string][]string `json:"reverse"`
}

// AffectedResult summarizes direct and transitive impact of a set of changed file paths.
type AffectedResult struct {
	Changed              []string `json:"changed"`
	DirectDependents     []string `json:"direct_dependents"`
	TransitiveDependents []string `json:"transitive_dependents"`
	AffectedFiles        []string `json:"affected_files"`
	AffectedPackages     []string `json:"affected_packages,omitempty"`
}

// IndexStats reports counts from a single Index.Refresh pass.
type IndexStats struct {
	TotalFiles      int           `json:"total_files"`
	IndexedFiles    int           `json:"indexed_files"`
	SkippedFiles    int           `json:"skipped_files"`
	RemovedFiles    int           `json:"removed_files"`
	TotalSymbols    int           `json:"total_symbols"`
	TotalReferences int           `json:"total_references"`
	Duration        time.Duration `json:"duration"`
}

// IndexOptions configures a semantic repository Index.
type IndexOptions struct {
	Root         string
	StatePath    string
	ExcludeDirs  []string
	MaxFileBytes int64
	SaveDebounce time.Duration
	Logf         func(format string, args ...any)
}
