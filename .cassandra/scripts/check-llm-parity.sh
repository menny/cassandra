#!/bin/sh
# Enables the LLM provider parity subagent (exit 0) when a diff touches
# llm/llm.go or modifies a proper subset of the provider directories
# (llm/anthropic, llm/google, llm/openai). Exits 1 otherwise.
set -eu

base="${CASSANDRA_BASE:-}"
head_ref="${CASSANDRA_HEAD:-}"

if [ -n "${FILES_LIST_FILE:-}" ] && [ -r "$FILES_LIST_FILE" ]; then
	files="$(cat "$FILES_LIST_FILE")"
elif [ -n "$base" ] && [ -n "$head_ref" ]; then
	if ! files="$(git diff --name-only "$base...$head_ref" 2>/dev/null)"; then
		files="$(git diff --name-only "$base" "$head_ref")"
	fi
elif [ -n "$base" ]; then
	files="$(git diff --name-only "$base")"
else
	files="$(git diff --name-only HEAD)"
fi

if printf '%s\n' "$files" | grep -qx 'llm/llm\.go'; then
	exit 0
fi

providers_touched=0
for dir in llm/anthropic llm/google llm/openai; do
	if printf '%s\n' "$files" | grep -q "^${dir}/"; then
		providers_touched=$((providers_touched + 1))
	fi
done

if [ "$providers_touched" -ge 1 ] && [ "$providers_touched" -lt 3 ]; then
	exit 0
fi

exit 1
