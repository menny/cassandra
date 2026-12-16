package core

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/menny/cassandra/core/config"
	"github.com/menny/cassandra/llm"
	"github.com/stretchr/testify/require"
)

func boolPtr(v bool) *bool { return &v }

func writeTestFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), mode))
}

func decodeSubagentReportsAny(t *testing.T, request, prompt string) []map[string]any {
	t.Helper()
	prefix := request + "\n\n<subagent_reports>\n"
	const suffix = "\n</subagent_reports>"
	require.True(t, strings.HasPrefix(prompt, prefix), "prompt missing expected prefix: %q", prompt)
	require.True(t, strings.HasSuffix(prompt, suffix))
	raw := strings.TrimSuffix(strings.TrimPrefix(prompt, prefix), suffix)
	var reports []map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &reports))
	return reports
}

func TestPipelineGlobsAndScopedDiff(t *testing.T) {
	diffGo := "diff --git a/backend/app.go b/backend/app.go\n--- a/backend/app.go\n+++ b/backend/app.go\n@@ -1 +1 @@\n-old\n+new"
	diffTS := "diff --git a/frontend/ui.ts b/frontend/ui.ts\n--- a/frontend/ui.ts\n+++ b/frontend/ui.ts\n@@ -1 +1 @@\n-a\n+b"
	fullRequest := "### Commit Messages\n- feat: change both\n\nReview the following git diff for issues:\n\n" + diffGo + "\n" + diffTS

	var mu sync.Mutex
	captured := make(map[string][]llm.Message)

	pipeline := &config.ReviewPipeline{
		MaxConcurrency: 2,
		Subagents: []config.Subagent{
			{
				Title:         "Backend Scoped",
				Description:   "Checks Go backend",
				Prompt:        "check backend",
				ReviewerInput: true,
				Globs:         []string{"backend/**/*.go"},
				// ScopedDiff omitted -> defaults to true
			},
			{
				Title:         "Backend Full",
				Description:   "Checks Go backend with full diff",
				Prompt:        "check full",
				ReviewerInput: true,
				Globs:         []string{"backend/**/*.go"},
				ScopedDiff:    boolPtr(false),
			},
			{
				Title:         "Docs Skipped Visible",
				Description:   "Checks docs",
				Prompt:        "check docs",
				Required:      true,
				ReviewerInput: true,
				Globs:         []string{"docs/**/*.md"},
			},
			{
				Title:         "Docs Skipped Hidden",
				Description:   "Checks hidden docs",
				Prompt:        "check hidden docs",
				ReviewerInput: false,
				Globs:         []string{"docs/**/*.md"},
			},
		},
	}

	r, main, _ := newPipelineReviewer(t, pipeline)
	writeTestFile(t, filepath.Join(r.RootDir, "AGENTS.md"), "root agents", 0o600)
	writeTestFile(t, filepath.Join(r.RootDir, "backend", "AGENTS.md"), "backend agents", 0o600)
	writeTestFile(t, filepath.Join(r.RootDir, "backend", "REVIEWERS.md"), "backend reviewers", 0o600)
	writeTestFile(t, filepath.Join(r.RootDir, "frontend", "AGENTS.md"), "frontend agents", 0o600)
	writeTestFile(t, filepath.Join(r.RootDir, "frontend", "REVIEWERS.md"), "frontend reviewers", 0o600)

	r.SetDiff(diffGo + "\n" + diffTS)
	r.llmFactory = func(_ context.Context, _, _, _, _ string, _ map[string]any) (llm.Model, error) {
		return &pipelineModel{
			mockLLM: &mockLLM{responses: []*llm.Response{textResponse("ok")}},
			before: func(_ context.Context, msgs []llm.Message, _ []llm.ToolDef, _ int) error {
				mu.Lock()
				defer mu.Unlock()
				// First system message is subagent prompt.
				captured[msgs[0].Text] = msgs
				return nil
			},
		}, nil
	}

	out, err := r.Run(context.Background(), []string{"backend/app.go", "frontend/ui.ts"}, fullRequest)
	require.NoError(t, err)
	require.Equal(t, "main review", out)

	// Verify Backend Scoped got only backend diff and backend+root guidelines (no frontend).
	scopedMsgs := captured["check backend"]
	require.Len(t, scopedMsgs, 3)
	require.Contains(t, scopedMsgs[1].Text, "root agents")
	require.Contains(t, scopedMsgs[1].Text, "backend agents")
	require.Contains(t, scopedMsgs[1].Text, "backend reviewers")
	require.NotContains(t, scopedMsgs[1].Text, "frontend agents")
	require.NotContains(t, scopedMsgs[1].Text, "frontend reviewers")
	require.Contains(t, scopedMsgs[2].Text, "### Commit Messages")
	require.Contains(t, scopedMsgs[2].Text, "backend/app.go")
	require.NotContains(t, scopedMsgs[2].Text, "frontend/ui.ts")

	// Verify Backend Full got full diff and full guidelines.
	fullMsgs := captured["check full"]
	require.Len(t, fullMsgs, 3)
	require.Contains(t, fullMsgs[1].Text, "backend agents")
	require.Contains(t, fullMsgs[1].Text, "frontend agents")
	require.Contains(t, fullMsgs[2].Text, "backend/app.go")
	require.Contains(t, fullMsgs[2].Text, "frontend/ui.ts")

	// Verify skipped subagents did not invoke LLM.
	require.NotContains(t, captured, "check docs")
	require.NotContains(t, captured, "check hidden docs")

	// Verify main reviewer received reports for the two ran subagents + the
	// skipped subagent with reviewer_input=true, and NOT the hidden one.
	reports := decodeSubagentReportsAny(t, fullRequest, main.calls[0][len(main.calls[0])-1].Text)
	require.Len(t, reports, 3)
	require.Equal(t, "Backend Scoped", reports[0]["title"])
	require.Equal(t, "ok", reports[0]["output"])
	require.Equal(t, "Backend Full", reports[1]["title"])
	require.Equal(t, "ok", reports[1]["output"])
	require.Equal(t, "Docs Skipped Visible", reports[2]["title"])
	require.Equal(t, true, reports[2]["skipped"])
	require.Contains(t, reports[2]["skip_reason"], "globs")
}

func TestPipelineEnableScript(t *testing.T) {
	t.Run("exit 0 overrides empty globs and passes env and repo root cwd", func(t *testing.T) {
		pipeline := &config.ReviewPipeline{
			MaxConcurrency: 1,
			Subagents: []config.Subagent{
				{
					Title:         "Script Enabled",
					Description:   "Runs via script",
					Prompt:        "script prompt",
					ReviewerInput: true,
					Globs:         []string{}, // explicit empty globs -> 0 matched files
					EnableScript:  "scripts/check.sh",
				},
			},
		}
		r, _, _ := newPipelineReviewer(t, pipeline)
		r.Config.Base = "origin/main"
		r.Config.Head = "HEAD"

		envCaptureFile := filepath.Join(r.RootDir, "captured.txt")
		scriptContent := "#!/bin/sh\nprintf '%s|%s|%s' \"$CASSANDRA_BASE\" \"$CASSANDRA_HEAD\" \"$(pwd)\" > captured.txt\nexit 0\n"
		writeTestFile(t, filepath.Join(r.RootDir, "scripts", "check.sh"), scriptContent, 0o755)
		writeTestFile(t, filepath.Join(r.RootDir, "AGENTS.md"), "root agents", 0o600)

		diffGo := "diff --git a/app.go b/app.go\n--- a/app.go\n+++ b/app.go\n@@ -1 +1 @@\n-a\n+b"
		fullRequest := "Review the following git diff for issues:\n\n" + diffGo
		r.SetDiff(diffGo)

		var subMsgs []llm.Message
		r.llmFactory = func(_ context.Context, _, _, _, _ string, _ map[string]any) (llm.Model, error) {
			return &pipelineModel{
				mockLLM: &mockLLM{responses: []*llm.Response{textResponse("ran")}},
				before: func(_ context.Context, msgs []llm.Message, _ []llm.ToolDef, _ int) error {
					subMsgs = msgs
					return nil
				},
			}, nil
		}

		_, err := r.Run(context.Background(), []string{"app.go"}, fullRequest)
		require.NoError(t, err)

		gotEnv, err := os.ReadFile(envCaptureFile)
		require.NoError(t, err)
		resolvedRoot, err := filepath.EvalSymlinks(r.RootDir)
		require.NoError(t, err)
		require.Equal(t, "origin/main|HEAD|"+resolvedRoot, string(gotEnv))

		// Empty globs + scoped_diff=true -> empty diff and empty dynamic prompt.
		require.Len(t, subMsgs, 2) // system prompt + user request (empty dynamic skipped by RunReview)
		require.Equal(t, "Review the following git diff for issues:\n\n", subMsgs[1].Text)
	})

	t.Run("exit 1 disables required subagent and records skip note when reviewer_input is true", func(t *testing.T) {
		pipeline := &config.ReviewPipeline{
			MaxConcurrency: 1,
			Subagents: []config.Subagent{
				{
					Title:         "Script Skipped",
					Description:   "Skipped by script",
					Prompt:        "never run",
					Required:      true,
					ReviewerInput: true,
					Globs:         []string{"**/*.go"},
					EnableScript:  "scripts/skip.sh",
				},
			},
		}
		r, main, _ := newPipelineReviewer(t, pipeline)
		writeTestFile(t, filepath.Join(r.RootDir, "scripts", "skip.sh"), "#!/bin/sh\nexit 1\n", 0o755)

		factoryCalled := false
		r.llmFactory = func(_ context.Context, _, _, _, _ string, _ map[string]any) (llm.Model, error) {
			factoryCalled = true
			return nil, nil
		}

		out, err := r.Run(context.Background(), []string{"app.go"}, "request")
		require.NoError(t, err)
		require.Equal(t, "main review", out)
		require.False(t, factoryCalled)

		reports := decodeSubagentReportsAny(t, "request", main.calls[0][len(main.calls[0])-1].Text)
		require.Len(t, reports, 1)
		require.Equal(t, true, reports[0]["skipped"])
		require.Contains(t, reports[0]["skip_reason"], "exit")
		require.Contains(t, reports[0]["skip_reason"], "code 1")
	})

	t.Run("exit code other than 0 or 1 fails review even when required is false", func(t *testing.T) {
		pipeline := &config.ReviewPipeline{
			MaxConcurrency: 1,
			Subagents: []config.Subagent{
				{
					Title:        "Broken Script",
					Description:  "Exits with 2",
					Prompt:       "never run",
					Required:     false,
					EnableScript: "scripts/fail.sh",
				},
			},
		}
		r, _, _ := newPipelineReviewer(t, pipeline)
		writeTestFile(t, filepath.Join(r.RootDir, "scripts", "fail.sh"), "#!/bin/sh\necho 'boom' >&2\nexit 2\n", 0o755)

		_, err := r.Run(context.Background(), []string{"app.go"}, "request")
		require.Error(t, err)
		require.Contains(t, err.Error(), "exited with code 2")
		require.Contains(t, err.Error(), "boom")
	})

	t.Run("missing or non-executable script fails review", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			create  bool
			wantErr error
		}{
			{"missing", false, os.ErrNotExist},
			{"non-executable", true, os.ErrPermission},
		} {
			t.Run(tc.name, func(t *testing.T) {
				pipeline := &config.ReviewPipeline{
					MaxConcurrency: 1,
					Subagents: []config.Subagent{
						{
							Title:        "Bad Script",
							Description:  "Cannot execute",
							Prompt:       "never run",
							Required:     false,
							EnableScript: "scripts/check.sh",
						},
					},
				}
				r, _, _ := newPipelineReviewer(t, pipeline)
				factoryCalled := false
				r.llmFactory = func(_ context.Context, _, _, _, _ string, _ map[string]any) (llm.Model, error) {
					factoryCalled = true
					return nil, nil
				}
				if tc.create {
					writeTestFile(t, filepath.Join(r.RootDir, "scripts", "check.sh"), "#!/bin/sh\nexit 0\n", 0o644)
				}
				_, err := r.Run(context.Background(), []string{"app.go"}, "request")
				require.Error(t, err)
				require.True(t, errors.Is(err, tc.wantErr), "got %v, want %v", err, tc.wantErr)
				require.Contains(t, err.Error(), "scripts/check.sh")
				require.False(t, factoryCalled)
			})
		}
	})

	t.Run("whitespace-only enable_script is treated as unset", func(t *testing.T) {
		pipeline := &config.ReviewPipeline{
			MaxConcurrency: 1,
			Subagents: []config.Subagent{
				{
					Title:        "Blank Script",
					Description:  "Whitespace enable_script",
					Prompt:       "prompt",
					Globs:        []string{"docs/**/*.md"},
					EnableScript: "   ",
				},
			},
		}
		r, _, _ := newPipelineReviewer(t, pipeline)
		factoryCalled := false
		r.llmFactory = func(_ context.Context, _, _, _, _ string, _ map[string]any) (llm.Model, error) {
			factoryCalled = true
			return nil, nil
		}
		_, err := r.Run(context.Background(), []string{"app.go"}, "request")
		require.NoError(t, err)
		require.False(t, factoryCalled)
	})

	t.Run("symlink escaping repo root is rejected", func(t *testing.T) {
		outsideDir := t.TempDir()
		outsideScript := filepath.Join(outsideDir, "outside.sh")
		writeTestFile(t, outsideScript, "#!/bin/sh\nexit 0\n", 0o755)

		pipeline := &config.ReviewPipeline{
			MaxConcurrency: 1,
			Subagents: []config.Subagent{
				{
					Title:        "Escaping Symlink",
					Description:  "Points outside repo",
					Prompt:       "never run",
					EnableScript: "scripts/link.sh",
				},
			},
		}
		r, _, _ := newPipelineReviewer(t, pipeline)
		require.NoError(t, os.MkdirAll(filepath.Join(r.RootDir, "scripts"), 0o755))
		require.NoError(t, os.Symlink(outsideScript, filepath.Join(r.RootDir, "scripts", "link.sh")))

		_, err := r.Run(context.Background(), []string{"app.go"}, "request")
		require.Error(t, err)
		require.Contains(t, err.Error(), "outside the root")
	})
}

func TestScopeSubagentRequest_OmittedDiffAndExtraContext(t *testing.T) {
	smallDiff := "diff --git a/docs/a.md b/docs/a.md\n--- a/docs/a.md\n+++ b/docs/a.md\n@@ -1 +1 @@\n-old\n+new"
	largeDiff := "diff --git a/big.go b/big.go\n" + strings.Repeat("+line\n", 50)

	r := &Reviewer{
		Config: &config.Config{MaxDiffBytes: 200},
	}
	r.SetDiff(smallDiff + "\n" + largeDiff)

	omittedRequest := "### PR Metadata\nTitle: Big PR\n\n### Git Diff Omitted\nToo large\n\n### Changed Files (2 files)\n- docs/a.md\n- big.go\n\n<extra_initial_user_context_or_guidelines>\nfocus on docs\n</extra_initial_user_context_or_guidelines>"

	// Scoped to docs/a.md fits under MaxDiffBytes -> receives inline scoped diff,
	// preserving PR metadata prefix and extra user context suffix.
	scopedSmall := r.scopeSubagentRequest(omittedRequest, []string{"docs/a.md"})
	require.Contains(t, scopedSmall, "### PR Metadata")
	require.Contains(t, scopedSmall, "Review the following git diff for issues:\n\n"+smallDiff)
	require.NotContains(t, scopedSmall, "big.go")
	require.Contains(t, scopedSmall, "<extra_initial_user_context_or_guidelines>\nfocus on docs\n</extra_initial_user_context_or_guidelines>")

	// Scoped to big.go still exceeds MaxDiffBytes -> receives scoped omitted diff notice listing only big.go.
	scopedLarge := r.scopeSubagentRequest(omittedRequest, []string{"big.go"})
	require.Contains(t, scopedLarge, "### Git Diff Omitted")
	require.Contains(t, scopedLarge, "- big.go")
	require.NotContains(t, scopedLarge, "docs/a.md")
	require.Contains(t, scopedLarge, "<extra_initial_user_context_or_guidelines>")

	// Matched file without a diff hunk (e.g. binary/mode-only) still appears in omitted diff notice.
	scopedBinary := r.scopeSubagentRequest(omittedRequest, []string{"assets/logo.png"})
	require.Contains(t, scopedBinary, "### Git Diff Omitted")
	require.Contains(t, scopedBinary, "- assets/logo.png")
	require.NotContains(t, scopedBinary, "big.go")

	// Opening extra-context tag inside diff without closing suffix does not false-split.
	trickyDiff := "diff --git a/core/reviewer.go b/core/reviewer.go\n+\n\n<extra_initial_user_context_or_guidelines>\n+example"
	rTricky := &Reviewer{}
	rTricky.SetDiff(trickyDiff)
	trickyReq := "Review the following git diff for issues:\n\n" + trickyDiff
	scopedTricky := rTricky.scopeSubagentRequest(trickyReq, []string{"core/reviewer.go"})
	require.Equal(t, trickyReq, scopedTricky)
}
