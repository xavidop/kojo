package agents

// What the adapters take from documentation and not from a recording.
//
// Claude Code (recorded: 2.1.332, `--bare`, claude-haiku-5-5; testdata/claude):
//
//  1. The first recordings were made with `--bare`, because without it the
//     CLI did not take ANTHROPIC_API_KEY in a fresh CLAUDE_CONFIG_DIR ("Not
//     logged in", apiKeySource none). Cause, read from the 2.1.332 binary and
//     confirmed by a run without `--bare`: a key from the environment is used
//     only when its last 20 characters (after trim) are in
//     customApiKeyResponses.approved of <CLAUDE_CONFIG_DIR>/.claude.json.
//     Files() writes that file from Config.KeyValue (the placeholder the
//     sandbox sees), plus hasCompletedOnboarding: true. The run with the real
//     key's suffix in that file, no --bare, `--setting-sources user` and
//     `--disable-slash-commands` reported apiKeySource ANTHROPIC_API_KEY and
//     answered. Not isolated: whether hasCompletedOnboarding is needed. The
//     placeholder's own suffix working is the same code path, not a separate
//     recording. kōjō's argv has no `--bare`, which would cut the tools and
//     skip plugin sync.
//  2. The flags --permission-mode, --append-system-prompt-file, --mcp-config,
//     --strict-mcp-config, --setting-sources, --disable-slash-commands,
//     --max-turns, --max-budget-usd, --plugin-dir and --disallowedTools come
//     from `claude --help` and the CLI reference, not from a recording.
//  3. The recorded run used Bash to write the file, not Write, so a Write,
//     Edit, MultiEdit or NotebookEdit tool_use is covered by a hand-written
//     line in the tests, taken from the documented tool names.
//  4. A message's blocks come as separate `assistant` lines (thinking, text,
//     tool_use), each repeating the message's id and usage (the recording
//     shows it). Parse reports each line's usage with Event.MessageID;
//     ReadEvents zeroes the tokens of a Turn whose MessageID it has already
//     seen, so a message's tokens count once. Parse alone does not dedupe.
//  5. A refused key is an assistant text "Invalid API key", then a `result`
//     with is_error true, with exit code 1 (error.jsonl); the same Result
//     shape holds for a 401 that comes later in a run.
//  6. The mcpServers entry's "type": "stdio" is required by the MCP docs.
//  7. `bypassPermissions` is refused as root: the sandbox's agent user is not.
//  8. Install: `npm i -g @anthropic-ai/claude-code@<version>`, host
//     registry.npmjs.org.
