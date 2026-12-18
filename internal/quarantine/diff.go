package quarantine

import (
	"fmt"
	"sort"
	"strings"
)

func computeContractDiff(pin ContractPin) ContractDiff {
	var approved ContractSnapshot
	if pin.ApprovedSnapshot != nil {
		approved = *pin.ApprovedSnapshot
	}
	current := pin.CurrentSnapshot

	diff := ContractDiff{
		Kind:         pin.Kind,
		Key:          pin.Key,
		State:        pin.State,
		ApprovedHash: pin.ApprovedHash,
		CurrentHash:  pin.CurrentHash,
	}

	appendIfChanged(&diff.FieldChanges, "source",
		normalizeLineEndings(approved.Source),
		normalizeLineEndings(current.Source),
	)
	appendIfChanged(&diff.FieldChanges, "name",
		normalizeLineEndings(approved.Name),
		normalizeLineEndings(current.Name),
	)
	appendIfChanged(&diff.FieldChanges, "description",
		normalizeLineEndings(approved.Description),
		normalizeLineEndings(current.Description),
	)
	appendIfChanged(&diff.FieldChanges, "schema_json",
		formatSchemaForDiff(approved.SchemaJSON),
		formatSchemaForDiff(current.SchemaJSON),
	)
	appendIfChanged(&diff.FieldChanges, "content",
		normalizeLineEndings(approved.Content),
		normalizeLineEndings(current.Content),
	)
	appendIfChanged(&diff.FieldChanges, "files",
		formatFilesForDiff(approved.Files),
		formatFilesForDiff(current.Files),
	)

	return diff
}

func appendIfChanged(changes *[]FieldChange, field, before, after string) {
	if before == after {
		return
	}
	*changes = append(*changes, FieldChange{
		Field:  field,
		Before: before,
		After:  after,
		Diff:   unifiedLineDiff(before, after),
	})
}

func formatSchemaForDiff(raw string) string {
	pretty, err := canonicalizeJSON(raw, true)
	if err != nil {
		return normalizeLineEndings(strings.TrimSpace(raw))
	}
	return pretty
}

func formatFilesForDiff(files map[string]string) string {
	if len(files) == 0 {
		return ""
	}
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%s: %s", normalizeLineEndings(k), normalizeLineEndings(files[k]))
	}
	return b.String()
}

type diffOpKind byte

const (
	opEqual  diffOpKind = ' '
	opDelete diffOpKind = '-'
	opInsert diffOpKind = '+'
)

type diffOp struct {
	kind diffOpKind
	line string
}

// unifiedLineDiff produces a deterministic line-based diff using LCS.
func unifiedLineDiff(before, after string) string {
	a := splitLines(before)
	b := splitLines(after)

	n, m := len(a), len(b)
	// Bound LCS table size for very large inputs to avoid quadratic memory spikes.
	const maxMatrixCells = 250_000
	var ops []diffOp
	if n*m <= maxMatrixCells {
		ops = lcsDiff(a, b)
	} else {
		ops = fallbackDiff(a, b)
	}

	var out strings.Builder
	for i, op := range ops {
		if i > 0 {
			out.WriteByte('\n')
		}
		out.WriteByte(byte(op.kind))
		out.WriteString(op.line)
	}
	return out.String()
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func lcsDiff(a, b []string) []diffOp {
	n, m := len(a), len(b)
	dp := make([][]int, n+1)
	for i := range dp {
		dp[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}

	ops := make([]diffOp, 0, n+m)
	i, j := 0, 0
	for i < n && j < m {
		if a[i] == b[j] {
			ops = append(ops, diffOp{kind: opEqual, line: a[i]})
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			ops = append(ops, diffOp{kind: opDelete, line: a[i]})
			i++
		} else {
			ops = append(ops, diffOp{kind: opInsert, line: b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, diffOp{kind: opDelete, line: a[i]})
	}
	for ; j < m; j++ {
		ops = append(ops, diffOp{kind: opInsert, line: b[j]})
	}
	return ops
}

func fallbackDiff(a, b []string) []diffOp {
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(a)-prefix && suffix < len(b)-prefix && a[len(a)-1-suffix] == b[len(b)-1-suffix] {
		suffix++
	}
	ops := make([]diffOp, 0, len(a)+len(b))
	for _, line := range a[:prefix] {
		ops = append(ops, diffOp{kind: opEqual, line: line})
	}
	for _, line := range a[prefix : len(a)-suffix] {
		ops = append(ops, diffOp{kind: opDelete, line: line})
	}
	for _, line := range b[prefix : len(b)-suffix] {
		ops = append(ops, diffOp{kind: opInsert, line: line})
	}
	for _, line := range a[len(a)-suffix:] {
		ops = append(ops, diffOp{kind: opEqual, line: line})
	}
	return ops
}
