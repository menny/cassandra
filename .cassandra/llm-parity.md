# LLM Provider Parity Audit

Audit changes under `llm/` for cross-provider behavioral parity across `llm/anthropic`, `llm/google`, and `llm/openai`. Use `read_file` and `grep_files` to inspect sibling provider implementations and `llm/` test doubles before flagging an issue.

## Check these (must fix)
- **Undocumented provider divergence**: If behavior changes in one provider (for example `llm/google` or `llm/anthropic`), verify whether sibling providers need the same change. If a sibling provider intentionally differs or degrades gracefully, require a clear code comment or PR description explaining why.
- **Interface and test double parity**: If `llm.Model` or shared `llm/` types change, verify that every provider implementation, wrapper (`RetryingModel`), and test double under `llm/` is updated consistently.
- **Paired edits**: Check `llm/REVIEWERS.md` paired-edit rules (`DefaultMaxTokens`, `submitReviewToolName`, `factory.providers`, `README.md` supported models).

## Do NOT flag
- Intentional shared rules documented in `llm/REVIEWERS.md` under "Do not flag" (`RetryingModel` retrying 4xx, `llm.UnknownUsage()` sentinels, `clampInt32`, `llm/internal/util`).

## Output
Group findings under one **"LLM provider parity"** heading. Cite affected providers, files, and required follow-up or rationale. If parity is satisfied, state that clearly in one sentence.
