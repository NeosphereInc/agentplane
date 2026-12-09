// Package attributes owns the bounds for optional string span annotations.
package attributes

import (
	"strings"
	"unicode/utf8"
)

// Snapshot copies a bounded map for an invocation or asynchronous exporter.
// Built-in fields retain their original types and cannot be shadowed.
func Snapshot(values map[string]string) map[string]string {
	if len(values) == 0 || len(values) > 16 {
		return nil
	}
	total := 0
	for k, v := range values {
		total += len(k) + len(v)
		if total > 8<<10 || k == "" || !utf8.ValidString(k) || !utf8.ValidString(v) ||
			strings.ContainsRune(k, 0) || strings.ContainsRune(v, 0) {
			return nil
		}
	}
	result := make(map[string]string, len(values))
	for k, v := range values {
		switch k {
		case "trace_id", "span_id", "parent_span_id", "failed", "tokens_in", "tokens_out":
			continue
		}
		result[strings.Clone(k)] = strings.Clone(v)
	}
	return result
}
