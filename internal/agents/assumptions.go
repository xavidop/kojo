package agents

// What the adapters take from documentation and not from a recording.
//
// Claude Code (recorded: 2.1.332, `--bare`, claude-haiku-5-5; testdata/claude):
//
//  1. The recording was made with `--bare`, because without it the CLI did not
//     take ANTHROPIC_API_KEY from the environment in a fresh CLAUDE_CONFIG_DIR
//     ("Not logged in"). kōjō's argv has no `--bare`; it only lets the key
//     work (apiKeySource ANTHROPIC_API_KEY). Whether the key is honoured
//     without `--bare` in a sandbox is to be seen on the first real run.
//  2. The flags --permission-mode, --append-system-prompt-file, --mcp-config,
//     --strict-mcp-config, --setting-sources, --disable-slash-commands,
//     --max-turns, --max-budget-usd, --plugin-dir and --disallowedTools come
//     from `claude --help` and the CLI reference, not from a recording.
//  3. The recorded run used Bash to write the file, not Write, so a Write,
//     Edit, MultiEdit or NotebookEdit tool_use is covered by a hand-written
//     line in the tests, taken from the documented tool names.
//  4. A message's blocks come as separate `assistant` lines (thinking, text,
//     tool_use). Each line is a Turn carrying the message's usage as that line
//     reports it, and Parse is stateless, so a message split over lines may
//     have its tokens counted more than once. The cost is the Result's
//     total_cost_usd, which is not affected.
//  5. A refused key is an assistant text "Invalid API key", then a `result`
//     with is_error true, with exit code 1 (error.jsonl); the same Result
//     shape holds for a 401 that comes later in a run.
//  6. The mcpServers entry's "type": "stdio" is required by the MCP docs.
//  7. `bypassPermissions` is refused as root: the sandbox's agent user is not.
//  8. Install: `npm i -g @anthropic-ai/claude-code@<version>`, host
//     registry.npmjs.org.
