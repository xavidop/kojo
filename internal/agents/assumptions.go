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

// Grok Build (not installed, no xAI key: nothing below was run; the adapter is
// written from the CLI's documentation and testdata/grok/run.jsonl is composed
// by hand from the documented `streaming-json` events, not recorded):
//
//  1. `usage` is one line per model response (`messageId`, `usage` with
//     input_tokens, assumed uncached only as on the `end` line: the docs say
//     so for `end` and the result object, not for `usage` lines; output_tokens, cache_read_input_tokens,
//     cache_creation_input_tokens), so it is per call, not cumulative. Each
//     becomes a Turn with Event.MessageID. TokensIn is input_tokens plus
//     cache_creation_input_tokens (the buckets are disjoint, per the docs);
//     cache reads are TokensCached. The `end` line's own `usage` is the sum of
//     the same calls (and of subagents that finished) and is read only when no
//     `usage` line came, so tokens are not counted twice. `usage` lines of
//     subagents are not documented; the end line's total may be larger.
//     `reasoning_tokens` is not read. If `usage_is_incomplete` or
//     `cost_is_partial` is set the cost is absent, and Result.CostUSD stays 0;
//     the docs say absence is never free.
//  2. `text` chunks are joined and become the Text of the next `usage` Turn;
//     the Result's Text is the text after the last `usage`, else that Turn's.
//     Not known: whether a response's `usage` line comes after its `text`
//     chunks (the doc's example lists text before usage).
//  3. A stream that ends without `end` or `error` (a kill, a crash, a timeout)
//     yields no Result. Task 12 builds one from the exit status. Grok exits 130
//     on SIGINT and 143 on SIGTERM, 1 on error.
//  4. `end.stopReason` `refusal` and `cancelled` make the Result an error;
//     `max_turn_requests` and `max_tokens` do not (the run did end). `error`
//     lines are a Result with IsError; `max_turns_reached` is a Note. Other
//     event types (thought, plan, available_commands, auto_compact_*) are
//     ignored, as the docs call the list non-exhaustive.
//  5. Tool calls: `toolCallId`, `toolName` (else `title`), `kind`, `rawInput`.
//     Shell is `kind == "execute"`. A `tool_call_update` with status
//     `completed` or `failed` is the result (its kind comes from the call);
//     `in_progress` updates are dropped. The doc does not list the statuses;
//     ACP's are pending, in_progress, completed and failed. A `tool_call`
//     line that already has a final status also yields the result, and a
//     later final update of the same call is dropped. Changes has one source,
//     the tool's name (Changes(name), also used by the parser): true for every
//     tool not known to only read (read_file, grep, list_dir, web_search,
//     web_fetch, todo_write, memory_search, search_tool). spawn_subagent and
//     use_tool count as changes. `kind` is read only for Shell.
//  6. Narrowing. The headless page says the shell tool is `run_terminal_cmd`,
//     the getting-started page `run_terminal_command`; the config reference
//     lists `write_file` (features.write_file, on by default) beside
//     `search_replace`. noShell passes `--deny Bash` and noEdit `--deny Edit
//     --deny Write` (permission rules; "Recognized tool names: Bash, Read,
//     Edit (and Write)"; deny rules are enforced and win over --yolo), plus
//     --disallowed-tools with every ID above, and `--no-subagents`. Whether
//     --disallowed-tools refuses an unknown ID is not documented (an ID of the
//     wrong name may fail the start or deny nothing; the rules cover either).
//     Narrow is true. Left open: a tool of another class (an image or video
//     tool, a plugin's or MCP server's tool) is not covered by either; the
//     admin's plugins are trusted. MCP tools reach the model through `search_tool`
//     and `use_tool`; how their calls appear in the stream is not documented.
//  7. `-p` is not passed. The docs say `-p, --single <PROMPT>` takes the
//     prompt, and that `--prompt-file` also starts headless mode, so
//     `-p --prompt-file f` might read `--prompt-file` as the prompt.
//     `--yolo`, `--rules`, `-m`, `--max-turns`, `--no-auto-update`,
//     `--output-format streaming-json`, `--disallowed-tools` and
//     `--disable-web-search` are in the headless page.
//  8. `--trust` is named only in the permissions page ("headless startup with
//     these sources requires `--trust` or a prior grant"), not in a flag
//     table. `--plugin-dir` is in no saved page (the plugins page was not
//     saved); it is written `--plugin-dir=<dir>` so a directory that begins
//     with `-` stays a value. `plugins.paths` in config.toml is the documented
//     alternative. Whether a plugin from --plugin-dir also needs enabling is
//     unknown, so LoadPlugins runs nothing.
//  9. Environment: GROK_HOME (config directory; config.toml in it holds
//     `[mcp_servers.kojo]`), GROK_TELEMETRY_ENABLED, GROK_TELEMETRY_TRACE_UPLOAD,
//     GROK_TELEMETRY_MIXPANEL_ENABLED, GROK_FEEDBACK_ENABLED,
//     GROK_DISABLE_AUTOUPDATER, GROK_MANAGED_MCPS_ENABLED and
//     GROK_{CLAUDE,CURSOR}_{AGENTS,RULES,SKILLS,MCPS,HOOKS}_ENABLED are in the
//     configuration and config reference pages. GROK_XAI_API_BASE_URL is
//     `endpoints.xai_api_base_url`'s variable. The compat switches are left
//     out under RepoConfig. Which of `.mcp.json` and `.cursor/mcp.json`
//     Grok still loads with them off is not documented; `.mcp.json` is not one
//     of the compat switches. RepoPaths lists `.grok` (its config.toml adds
//     MCP servers, plugins and permission rules, and no switch turns that
//     off), the rules files of 12-project-rules.md and both MCP files.
// 10. Authentication: XAI_API_KEY is "fallback when no session token is
//     active" (credential order: api_key, env_key, session token, then
//     XAI_API_KEY); a fresh GROK_HOME has no session token. Sent as
//     `Authorization: Bearer`: assumed, as for OpenAI. The placeholder in
//     XAI_API_KEY is not checked for shape (an `xai-` prefix is not required
//     anywhere in the docs).
// 11. The system text travels as `--rules <text>` in argv, so it is limited like
//     Codex's (MaxSystem, 120 KiB raw bytes, one argv element; a Linux argument
//     is limited to 128 KiB) and may not hold NUL. `--rules` adds to Grok's
//     system prompt; it does not replace it.
// 12. Install: `curl -fsSL https://x.ai/cli/install.sh | bash -s <version>`
//     (getting-started page). The hosts are x.ai and storage.googleapis.com;
//     the second is not in the docs and is a guess at where the installer
//     downloads from. `grok --version` is documented; its output format is not.
