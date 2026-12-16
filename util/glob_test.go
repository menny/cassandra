package util

import (
	"reflect"
	"testing"
)

func TestValidateGlob(t *testing.T) {
	valid := []string{
		"**",
		"*.go",
		"**/*.go",
		"core/**/*.go",
		"docs/**",
		"a/**/b/**/c?.md",
		"src/[ab]/*.ts",
	}
	for _, pattern := range valid {
		if err := ValidateGlob(pattern); err != nil {
			t.Errorf("ValidateGlob(%q) unexpected error: %v", pattern, err)
		}
	}

	invalid := []string{
		"",
		"   ",
		"/",
		"./",
		"///",
		"[unclosed",
		"core/[bad/*.go",
	}
	for _, pattern := range invalid {
		if err := ValidateGlob(pattern); err == nil {
			t.Errorf("ValidateGlob(%q) = nil, want error", pattern)
		}
	}
}

func TestMatchGlob(t *testing.T) {
	tests := []struct {
		pattern string
		name    string
		want    bool
	}{
		{"**", "main.go", true},
		{"**", "a/b/c/main.go", true},
		{"**/*.go", "main.go", true},
		{"**/*.go", "core/pipeline.go", true},
		{"**/*.go", "a/b/c/pipeline.go", true},
		{"**/*.go", "core/pipeline.md", false},
		{"*.go", "main.go", true},
		{"*.go", "core/main.go", false},
		{"core/**/*.go", "core/pipeline.go", true},
		{"core/**/*.go", "core/config/pipeline.go", true},
		{"core/**/*.go", "cmd/main.go", false},
		{"docs/**", "docs/README.md", true},
		{"docs/**", "docs/sub/guide.md", true},
		{"docs/**", "other/docs/README.md", false},
		{"a/**/b/**/c.go", "a/b/c.go", true},
		{"a/**/b/**/c.go", "a/x/y/b/z/c.go", true},
		{"a/**/b/**/c.go", "a/x/c.go", false},
		{"./core/*.go", "core/agent.go", true},
		{"core/*.go", "./core/agent.go", true},
		{"core/*.go", "  core/agent.go  ", true},
		{"src/file?.go", "src/file1.go", true},
		{"src/file?.go", "src/file10.go", false},
		{"src/[ab].go", "src/a.go", true},
		{"src/[ab].go", "src/c.go", false},
		{"**", "", false},
	}

	for _, tt := range tests {
		got, err := MatchGlob(tt.pattern, tt.name)
		if err != nil {
			t.Errorf("MatchGlob(%q, %q) unexpected error: %v", tt.pattern, tt.name, err)
			continue
		}
		if got != tt.want {
			t.Errorf("MatchGlob(%q, %q) = %v, want %v", tt.pattern, tt.name, got, tt.want)
		}
	}
}

func TestFilterMatchingPaths(t *testing.T) {
	files := []string{"README.md", "core/pipeline.go", "core/config/pipeline.go", "cmd/main.go"}

	got, err := FilterMatchingPaths(files, []string{"core/**/*.go", "*.md"})
	if err != nil {
		t.Fatalf("FilterMatchingPaths() unexpected error: %v", err)
	}
	want := []string{"README.md", "core/pipeline.go", "core/config/pipeline.go"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("FilterMatchingPaths() = %v, want %v", got, want)
	}

	empty, err := FilterMatchingPaths(files, []string{})
	if err != nil {
		t.Fatalf("FilterMatchingPaths(empty) unexpected error: %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("FilterMatchingPaths(empty) = %v, want empty", empty)
	}
}
