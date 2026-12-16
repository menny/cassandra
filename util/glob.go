package util

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

// ValidateGlob checks that pattern is a non-empty, syntactically valid positive
// glob pattern supporting "**" recursive directory matching.
func ValidateGlob(pattern string) error {
	trimmed := strings.TrimSpace(pattern)
	if trimmed == "" {
		return errors.New("glob pattern must not be empty")
	}
	normalized := normalizeGlobPath(trimmed)
	for _, seg := range strings.Split(normalized, "/") {
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, ""); err != nil {
			return fmt.Errorf("invalid glob pattern %q: %w", pattern, err)
		}
	}
	return nil
}

// MatchGlob reports whether name matches a positive glob pattern relative to
// the repository root. "**" matches zero or more path segments; all other
// segments use path.Match semantics ("*", "?", "[...]").
func MatchGlob(pattern, name string) (bool, error) {
	if err := ValidateGlob(pattern); err != nil {
		return false, err
	}
	pat := normalizeGlobPath(strings.TrimSpace(pattern))
	target := normalizeGlobPath(name)
	if target == "" {
		return false, nil
	}

	patSegs := strings.Split(pat, "/")
	nameSegs := strings.Split(target, "/")

	// Dynamic programming over (patIdx, nameIdx) avoids exponential blowup on
	// patterns with repeated "**" segments.
	m, n := len(patSegs), len(nameSegs)
	dp := make([][]bool, m+1)
	for i := range dp {
		dp[i] = make([]bool, n+1)
	}
	dp[0][0] = true

	for i := 1; i <= m; i++ {
		if patSegs[i-1] == "**" {
			dp[i][0] = dp[i-1][0]
		}
	}

	for i := 1; i <= m; i++ {
		seg := patSegs[i-1]
		for j := 1; j <= n; j++ {
			if seg == "**" {
				dp[i][j] = dp[i-1][j] || dp[i][j-1]
				continue
			}
			if !dp[i-1][j-1] {
				continue
			}
			matched, err := path.Match(seg, nameSegs[j-1])
			if err != nil {
				return false, fmt.Errorf("invalid glob pattern %q: %w", pattern, err)
			}
			dp[i][j] = matched
		}
	}

	return dp[m][n], nil
}

// MatchAnyGlob reports whether name matches at least one pattern in patterns.
func MatchAnyGlob(patterns []string, name string) (bool, error) {
	for _, pattern := range patterns {
		matched, err := MatchGlob(pattern, name)
		if err != nil {
			return false, err
		}
		if matched {
			return true, nil
		}
	}
	return false, nil
}

// FilterMatchingPaths returns the subset of paths (preserving order) that match
// at least one pattern in patterns.
func FilterMatchingPaths(paths, patterns []string) ([]string, error) {
	if len(patterns) == 0 {
		return nil, nil
	}
	var matched []string
	for _, p := range paths {
		ok, err := MatchAnyGlob(patterns, p)
		if err != nil {
			return nil, err
		}
		if ok {
			matched = append(matched, p)
		}
	}
	return matched, nil
}

func normalizeGlobPath(p string) string {
	p = filepath.ToSlash(p)
	for strings.HasPrefix(p, "./") {
		p = strings.TrimPrefix(p, "./")
	}
	p = strings.TrimPrefix(p, "/")
	return p
}
