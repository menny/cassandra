# Tools and GitHub Action Security Audit

Audit changes to local tools, filesystem helpers, and GitHub Action/workflow files. Use `read_file` and `grep_files` to verify callers and tests before flagging an issue.

## Check these (must fix)
- **Path traversal and symlink escapes**: Any tool accepting a file or directory path must validate it with `util.ValidatePathInRoot` (lexical `filepath.Clean` alone is not sufficient). New local tools must include security negative tests covering directory traversal (`../`), valid symlinks, broken symlinks, and trampoline symlinks.
- **Unbounded reads and hangs**: Streaming reads must enforce bounds with `io.LimitReader` (not `os.Stat().Size()`). Loops (`WalkDir`, line/stream readers) must check `ctx.Err()` and handle missing delimiters. External command execution must use `exec.CommandContext(ctx, ...)`.
- **GitHub Action input injection**: User-controlled inputs (`${{ inputs.* }}`) and unsafe GitHub context fields (`${{ github.event.pull_request.title }}`, body, head ref, etc.) must not be interpolated directly into `run:` shell scripts. Map them via `env:` and quote the shell variable.
- **Tool registration and MCP hygiene**: New local tools must be registered in `tools/registry.go`. New MCP servers must include a `VERIFICATION MANDATE` in tool descriptions and noise-suppression flags in `mcp.json`.

## Output
Group findings under one **"Security audit"** heading. For each finding, cite the file path, line number, violated invariant, and concrete fix. If no issues are found, state that clearly in one sentence.
