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
//
// Codex (recorded: codex-cli 0.174.0, gpt-6.2-astra, an API key in
// CODEX_API_KEY; testdata/codex):
//
//  1. `turn.completed.usage` comes once per `codex exec` run and is the sum of
//     all its model calls: patch.jsonl, five model calls, has one usage line
//     with 63,809 input tokens; a run of two calls reported 31,707. A run that
//     is cut off (timeout, kill) reports no tokens at all, so kōjō's per-turn
//     limit check sees nothing until the run ends, and a per-run limit has to
//     come from the wall clock or `--max-turns`-like bounds of the core, not
//     from tokens. `input_tokens` includes `cached_input_tokens`: the adapter
//     reports input minus cached as TokensIn and cached as TokensCached.
//     `cache_write_input_tokens` and `reasoning_output_tokens` are not read.
//     Codex prints no cost.
//  2. `item.started` is ignored: `item.completed` has the whole call and its
//     result (command_execution with `aggregated_output` and `exit_code`;
//     file_change with `changes` of path and kind; mcp_tool_call with `server`,
//     `tool`, `arguments`, `result` and `error`). The adapter names the tools
//     `shell`, `apply_patch` and `mcp__<server>__<tool>`; shell and
//     apply_patch count as changing files. A run killed mid-call leaves only
//     its `item.started`, which is not reported.
//  3. Web search stays on under `--dangerously-bypass-approvals-and-sandbox`
//     even with `-c tools.web_search=false` (both are accepted by
//     `--strict-config`): asked to list its tools, the model still named
//     `web__run`. `-c web_search="disabled"` removed it, so that is what the
//     adapter passes. Without either, the tool is there.
//  4. A refused key is not one error: Codex first tries a WebSocket to
//     wss://api.openai.com/v1/responses, retries five times, falls back to
//     HTTPS and retries five more times (each a `{"type":"error"}` line, "item
//     error" for the fallback), then writes `turn.failed` and exits 1. The
//     adapter reports the retries as notes and only `turn.failed` as the
//     Result, so a failed run has one Result. A run that cannot reach the API
//     for another reason is assumed to end the same way, not recorded. The
//     WebSocket attempt means kojo-proxy sees a CONNECT and an upgrade first;
//     not checked through the proxy.
//  5. The final message is the last `agent_message`. A stream has no line for
//     "the run is over" other than `turn.completed`, so the Result comes with
//     it, from a parser that remembers the last message (`Streamer`).
//     `Result.Turns` is the number of tool items plus one; Codex does not
//     report model calls.
//  6. The prompt goes on stdin with `-` (the recording of the bad key used it;
//     the good ones read stdin when none is attached and printed "Reading
//     additional input from stdin"). The system text is
//     `-c developer_instructions="<TOML basic string>"`, checked with a
//     multi-line text holding quotes and a backslash. `openai_base_url` is
//     quoted the same way. It is not isolated whether `developer_instructions`
//     is added to or replaces Codex's own instructions; the doc says
//     "developer instructions".
//  7. `CODEX_HOME` is the config directory: its config.toml was read for
//     `[mcp_servers.kojo]` (`codex mcp list` shows it, enabled) and a
//     recorded run called the server's tool. A fresh CODEX_HOME has no
//     auth.json; CODEX_API_KEY alone authenticated. The adapter does not set
//     CODEX_CA_CERTIFICATE (it would be the sandbox's SSL_CERT_FILE, which
//     only the run can read: the run adds it; Codex falls back to
//     SSL_CERT_FILE by itself, per its auth documentation, not tested).
//  8. Plugins: `codex plugin marketplace add <dir>` and `codex plugin add
//     <name>` exist in `codex plugin --help`; they were not run. `plugin add`
//     takes `PLUGIN@MARKETPLACE` or `-m`; a marketplace is named by its own
//     manifest, which is not known here, so the plain name is used.
//  9. `Narrow` is false when the skill lacks the shell or the edit tools:
//     Codex has no switch for either (a `--sandbox read-only` would stop
//     writes but is not combined with the bypass flag).
// 10. Install: `npm i -g @openai/codex@<version>`, host registry.npmjs.org.
