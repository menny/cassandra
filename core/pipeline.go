package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/menny/cassandra/core/config"
	"github.com/menny/cassandra/core/prompts"
	"github.com/menny/cassandra/llm"
	"github.com/menny/cassandra/llm/factory"
	"github.com/menny/cassandra/tools"
	"github.com/menny/cassandra/util"
)

const (
	diffHeaderMarker           = "Review the following git diff for issues:\n\n"
	omittedDiffHeaderMarker    = "### Git Diff Omitted\n"
	extraUserContextMarker     = "\n\n<extra_initial_user_context_or_guidelines>\n"
	extraUserContextClosingTag = "</extra_initial_user_context_or_guidelines>"
	maxScopedFileListBytes     = 10 * 1024
	maxEnableScriptOutputBytes = 4096
)

// subagentReport is deliberately a final-response handoff, not a transcript.
// JSON quoting keeps report text from breaking the surrounding boundaries.
type subagentReport struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	Output      string `json:"output,omitempty"`
	Error       string `json:"error,omitempty"`
	Skipped     bool   `json:"skipped,omitempty"`
	SkipReason  string `json:"skip_reason,omitempty"`
}

type preparedSubagent struct {
	index      int
	subagent   config.Subagent
	skipped    bool
	skipReason string
	dynamic    string
	request    string
}

type subagentResult struct {
	index   int
	output  string
	metrics SessionMetrics
	err     error
}

func (r *Reviewer) loadPipeline() error {
	if r.Pipeline != nil || r.Config == nil || r.Config.ReviewPipelineFile == "" {
		return nil
	}
	pipeline, err := config.LoadReviewPipeline(r.Config.ReviewPipelineFile)
	if err != nil {
		return err
	}
	r.Pipeline = pipeline
	return nil
}

// runPipeline schedules at most MaxConcurrency independent ReAct flights. Only
// this coordinator publishes final reports and mutates aggregate review state.
func (r *Reviewer) runPipeline(ctx context.Context, changedFiles []string, dynamic, request string, maxIterations int) (string, error) {
	if len(r.Pipeline.Subagents) > 0 && r.Pipeline.MaxConcurrency <= 0 {
		return "", errors.New("review pipeline max_concurrency must be positive")
	}

	prepared, err := r.prepareSubagents(ctx, changedFiles, dynamic, request)
	if err != nil {
		return "", err
	}

	var enabled []preparedSubagent
	for _, p := range prepared {
		if !p.skipped {
			enabled = append(enabled, p)
		}
	}

	pipelineCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	completed := make([]subagentResult, len(r.Pipeline.Subagents))
	finished := make([]bool, len(completed))
	var reportMu sync.Mutex
	var requiredErr error

	if len(enabled) > 0 {
		results := make(chan subagentResult, min(r.Pipeline.MaxConcurrency, len(enabled)))
		next, running := 0, 0

		launch := func() {
			for requiredErr == nil && pipelineCtx.Err() == nil && running < r.Pipeline.MaxConcurrency && next < len(enabled) {
				item := enabled[next]
				next++
				running++
				reporter := &subagentReporter{
					Reporter: r.Agent.reporter,
					mu:       &reportMu,
					prefix:   fmt.Sprintf("subagent_%d_", item.index),
					stage:    "Subagent: " + item.subagent.Title,
				}
				go func() {
					results <- r.runSubagent(pipelineCtx, item.index, item.subagent, reporter, item.dynamic, item.request, maxIterations)
				}()
			}
		}

		launch()
		for running > 0 {
			result := <-results
			running--
			completed[result.index] = result
			finished[result.index] = true
			subagent := r.Pipeline.Subagents[result.index]
			if result.err != nil && subagent.Required && requiredErr == nil {
				requiredErr = fmt.Errorf("required subagent %q failed: %w", subagent.Title, result.err)
				cancel()
			}

			// All callbacks, including final output, share the lock so console
			// writers and reporters that were designed for one loop remain safe.
			reportMu.Lock()
			if result.err != nil {
				failure := fmt.Sprintf("Subagent %q failed: %v", subagent.Title, result.err)
				r.Agent.reporter.ReportWarning(failure, nil)
				if err := r.Agent.reporter.ReportStageReview(subagent.Title, failure); err != nil {
					r.Agent.reporter.ReportWarning("Failed to display subagent failure", err)
				}
			} else if subagent.UserVisible {
				if err := r.Agent.reporter.ReportStageReview(subagent.Title, result.output); err != nil {
					r.Agent.reporter.ReportWarning("Failed to display subagent report", err)
				}
			}
			reportMu.Unlock()
			launch()
		}
	}

	var reports []subagentReport
	for i, item := range prepared {
		subagent := item.subagent
		if item.skipped {
			if subagent.ReviewerInput {
				reports = append(reports, subagentReport{
					Title:       subagent.Title,
					Description: subagent.Description,
					Skipped:     true,
					SkipReason:  item.skipReason,
				})
			}
			continue
		}
		if !finished[i] {
			continue
		}
		result := completed[i]
		r.appendSubagentMetrics(PhaseMetrics{
			Phase: "subagent", Title: subagent.Title, Metrics: result.metrics,
		})
		if !subagent.ReviewerInput && result.err == nil {
			continue
		}
		report := subagentReport{Title: subagent.Title, Description: subagent.Description, Output: result.output}
		if result.err != nil {
			report.Error = result.err.Error()
		}
		reports = append(reports, report)
	}
	if requiredErr != nil {
		return "", requiredErr
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(reports) == 0 {
		return request, nil
	}
	data, err := json.MarshalIndent(reports, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encoding subagent reports: %w", err)
	}
	return request + "\n\n<subagent_reports>\n" + string(data) + "\n</subagent_reports>", nil
}

func (r *Reviewer) prepareSubagents(ctx context.Context, changedFiles []string, dynamic, request string) ([]preparedSubagent, error) {
	prepared := make([]preparedSubagent, len(r.Pipeline.Subagents))
	for i, subagent := range r.Pipeline.Subagents {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		item := preparedSubagent{
			index:    i,
			subagent: subagent,
			dynamic:  dynamic,
			request:  request,
		}

		matchedFiles := changedFiles
		if subagent.Globs != nil {
			var err error
			matchedFiles, err = util.FilterMatchingPaths(changedFiles, subagent.Globs)
			if err != nil {
				return nil, fmt.Errorf("subagent %q: %w", subagent.Title, err)
			}
		}

		if strings.TrimSpace(subagent.EnableScript) != "" {
			enabled, err := r.runEnableScript(ctx, subagent)
			if err != nil {
				return nil, err
			}
			if !enabled {
				item.skipped = true
				item.skipReason = fmt.Sprintf("Subagent %q was skipped because enable_script %q exited with code 1", subagent.Title, subagent.EnableScript)
			}
		} else if subagent.Globs != nil && len(matchedFiles) == 0 {
			item.skipped = true
			item.skipReason = fmt.Sprintf("Subagent %q was skipped because no changed files matched its globs", subagent.Title)
		}

		if !item.skipped && subagent.UseScopedDiff() && subagent.Globs != nil {
			item.dynamic, _ = prompts.BuildDynamicPrompt(r.RootDir, matchedFiles)
			item.request = r.scopeSubagentRequest(request, matchedFiles)
		}

		prepared[i] = item
	}
	return prepared, nil
}

func (r *Reviewer) runEnableScript(ctx context.Context, subagent config.Subagent) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	script := strings.TrimSpace(subagent.EnableScript)
	if filepath.IsAbs(script) || strings.HasPrefix(script, "/") || strings.HasPrefix(script, `\`) {
		return false, fmt.Errorf("subagent %q: enable_script %q must be a relative path within the repository root", subagent.Title, subagent.EnableScript)
	}
	rootDir := r.RootDir
	if rootDir == "" {
		rootDir = "."
	}
	resolvedPath, err := util.ValidatePathInRoot(rootDir, script)
	if err != nil {
		return false, fmt.Errorf("subagent %q: invalid enable_script %q: %w", subagent.Title, subagent.EnableScript, err)
	}

	cmd := exec.CommandContext(ctx, resolvedPath)
	cmd.Dir = rootDir
	var base, head string
	if r.Config != nil {
		base = r.Config.Base
		head = r.Config.Head
	}
	cmd.Env = append(
		os.Environ(),
		"CASSANDRA_BASE="+base,
		"CASSANDRA_HEAD="+head,
	)

	var out boundedBuffer
	out.limit = maxEnableScriptOutputBytes
	// Sharing one writer for Stdout and Stderr lets os/exec reuse a single pipe.
	cmd.Stdout = &out
	cmd.Stderr = &out

	err = cmd.Run()
	if err == nil {
		return true, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if exitErr.ExitCode() == 1 {
			return false, nil
		}
		detail := strings.TrimSpace(out.buf.String())
		if detail != "" {
			return false, fmt.Errorf("subagent %q: enable_script %q exited with code %d: %s", subagent.Title, subagent.EnableScript, exitErr.ExitCode(), util.TruncateString(detail, 512))
		}
		return false, fmt.Errorf("subagent %q: enable_script %q exited with code %d", subagent.Title, subagent.EnableScript, exitErr.ExitCode())
	}
	return false, fmt.Errorf("subagent %q: enable_script %q failed: %w", subagent.Title, subagent.EnableScript, err)
}

// boundedBuffer caps captured script output in memory while discarding excess bytes.
type boundedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	if remaining := b.limit - b.buf.Len(); remaining > 0 {
		if len(p) > remaining {
			p = p[:remaining]
		}
		b.buf.Write(p)
	}
	return origLen, nil
}

func findSectionMarker(text, marker string) int {
	if strings.HasPrefix(text, marker) {
		return 0
	}
	if idx := strings.Index(text, "\n\n"+marker); idx >= 0 {
		return idx + 2
	}
	return -1
}

func (r *Reviewer) scopeSubagentRequest(request string, matchedFiles []string) string {
	mainPart, suffix := request, ""
	if strings.HasSuffix(request, extraUserContextClosingTag) {
		if idx := strings.LastIndex(request, extraUserContextMarker); idx >= 0 {
			mainPart = request[:idx]
			suffix = request[idx:]
		}
	}

	markerIdx := -1
	isDiffHeader := false
	if idx := findSectionMarker(mainPart, diffHeaderMarker); idx >= 0 {
		markerIdx = idx
		isDiffHeader = true
	}
	if idx := findSectionMarker(mainPart, omittedDiffHeaderMarker); idx >= 0 && (markerIdx < 0 || idx < markerIdx) {
		markerIdx = idx
		isDiffHeader = false
	}

	diffMap := r.diffMap
	if len(diffMap) == 0 {
		if markerIdx >= 0 && isDiffHeader {
			diffMap = util.SplitUnifiedDiff(mainPart[markerIdx+len(diffHeaderMarker):])
		} else if markerIdx < 0 && strings.Contains(mainPart, "diff --git ") {
			diffMap = util.SplitUnifiedDiff(mainPart)
		}
	}

	scopedDiff, scopedSizes := buildScopedDiff(matchedFiles, diffMap)

	if markerIdx < 0 {
		if len(matchedFiles) == 0 {
			return suffix
		}
		if len(diffMap) > 0 {
			return scopedDiff + suffix
		}
		return request
	}

	prefix := mainPart[:markerIdx]
	if len(matchedFiles) == 0 {
		return prefix + diffHeaderMarker + suffix
	}

	maxDiffBytes := 0
	if r.Config != nil {
		maxDiffBytes = r.Config.MaxDiffBytes
	}
	if maxDiffBytes > 0 && len(scopedDiff) > maxDiffBytes {
		reason := fmt.Sprintf("The git diff was omitted because its total size (%d bytes) exceeds the configured limit of %d bytes.", len(scopedDiff), maxDiffBytes)
		return prefix + util.FormatOmittedDiffNotice(reason, matchedFiles, scopedSizes, maxScopedFileListBytes) + suffix
	}
	if strings.TrimSpace(scopedDiff) == "" {
		reason := "The git diff was omitted because it was not provided or exceeded diff limits."
		return prefix + util.FormatOmittedDiffNotice(reason, matchedFiles, scopedSizes, maxScopedFileListBytes) + suffix
	}
	return prefix + diffHeaderMarker + scopedDiff + suffix
}

func buildScopedDiff(matchedFiles []string, diffMap map[string]string) (string, map[string]int) {
	if len(matchedFiles) == 0 || len(diffMap) == 0 {
		return "", nil
	}
	var chunks []string
	sizes := make(map[string]int, len(matchedFiles))
	for _, f := range matchedFiles {
		chunk, ok := diffMap[f]
		if !ok {
			continue
		}
		chunks = append(chunks, chunk)
		sizes[f] = len(chunk)
	}
	return strings.Join(chunks, "\n"), sizes
}

func (r *Reviewer) runSubagent(ctx context.Context, index int, subagent config.Subagent, reporter Reporter, dynamic, request string, maxIterations int) subagentResult {
	result := subagentResult{index: index}
	ctx = tools.WithSubagent(ctx, subagent.Title)
	if err := ctx.Err(); err != nil {
		result.err = err
		return result
	}
	registry, ok := r.Agent.registry.(subagentDispatcherProvider)
	if !ok {
		result.err = errors.New("tool dispatcher does not support subagent access policies")
		return result
	}
	resolved := subagent.ResolveLLM(r.Config)
	newModel := r.llmFactory
	if newModel == nil {
		newModel = factory.New
	}
	model, err := newModel(ctx, resolved.Provider, resolved.Model, resolved.ProviderAPIKey, resolved.ProviderURL, resolved.ProviderOptions)
	if err != nil {
		result.err = fmt.Errorf("initializing LLM: %w", err)
		return result
	}
	// Never share mutable model, conversation, metrics, or session persistence
	// with the main agent. Share only the policy-scoped tool environment.
	dispatcher := registry.ForSubagent(subagent.AllowMCPs)
	agent := NewAgent(model, dispatcher, WithReporter(reporter))
	agent.Stage = subagent.Title
	result.output, result.err = agent.RunReview(ctx, subagent.Prompt, dynamic, request, maxIterations, resolved.MaxTokens)
	result.metrics = agent.GetMetrics()
	return result
}

// subagentReporter serializes loop callbacks across subagents. Tool IDs are
// namespaced only for reporting; provider-facing correlation IDs stay intact.
type subagentReporter struct {
	Reporter
	mu     *sync.Mutex
	prefix string
	stage  string
	iter   int
}

func (r *subagentReporter) scopedCallID(id string) string {
	return fmt.Sprintf("%siter_%d_%s", r.prefix, r.iter, id)
}

func (r *subagentReporter) ReportStageIteration(stage string, iter int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stage = "Subagent: " + stage
	r.iter = iter
	r.Reporter.ReportStageIteration(r.stage, iter)
}

func (r *subagentReporter) ReportStageFinalReview(stage string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Reporter.ReportStageFinalReview("Subagent: " + stage)
}

func (r *subagentReporter) ReportToolCalls(calls []llm.ToolCall) {
	r.mu.Lock()
	defer r.mu.Unlock()
	scoped := append([]llm.ToolCall(nil), calls...)
	for i := range scoped {
		scoped[i].ID = r.scopedCallID(scoped[i].ID)
	}
	if staged, ok := r.Reporter.(interface {
		ReportStageToolCalls(stage string, iter int, calls []llm.ToolCall)
	}); ok {
		staged.ReportStageToolCalls(r.stage, r.iter, scoped)
	} else {
		r.Reporter.ReportToolCalls(scoped)
	}
}

func (r *subagentReporter) ReportToolStatus(call llm.ToolCall, status string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	call.ID = r.scopedCallID(call.ID)
	r.Reporter.ReportToolStatus(call, status, err)
}

func (r *subagentReporter) ReportUsage(usage llm.Usage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if staged, ok := r.Reporter.(interface {
		ReportStageUsage(string, llm.Usage)
	}); ok {
		staged.ReportStageUsage(r.stage, usage)
	} else {
		r.Reporter.ReportUsage(usage)
	}
}

func (r *subagentReporter) ReportUsageSummary(usage llm.Usage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if staged, ok := r.Reporter.(interface {
		ReportStageUsageSummary(string, llm.Usage)
	}); ok {
		staged.ReportStageUsageSummary(r.stage, usage)
	} else {
		r.Reporter.ReportUsageSummary(usage)
	}
}

func (r *subagentReporter) ReportCapReached(cap int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if staged, ok := r.Reporter.(interface {
		ReportStageCapReached(string, int)
	}); ok {
		staged.ReportStageCapReached(r.stage, cap)
	} else {
		r.Reporter.ReportCapReached(cap)
	}
}

func (r *subagentReporter) ReportTruncated(tokens int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if staged, ok := r.Reporter.(interface {
		ReportStageTruncated(string, int)
	}); ok {
		staged.ReportStageTruncated(r.stage, tokens)
	} else {
		r.Reporter.ReportTruncated(tokens)
	}
}

func (r *subagentReporter) ReportEmptyResponseRetry(attempt int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if staged, ok := r.Reporter.(interface {
		ReportStageEmptyResponseRetry(string, int, int)
	}); ok {
		staged.ReportStageEmptyResponseRetry(r.stage, r.iter, attempt)
	} else {
		r.Reporter.ReportWarning(fmt.Sprintf("[%s] Retrying empty response (attempt %d)", r.stage, attempt), nil)
	}
}

func (r *subagentReporter) ReportWarning(msg string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if staged, ok := r.Reporter.(interface {
		ReportStageWarning(string, string, error)
	}); ok {
		staged.ReportStageWarning(r.stage, msg, err)
	} else {
		r.Reporter.ReportWarning(fmt.Sprintf("[%s] %s", r.stage, msg), err)
	}
}
