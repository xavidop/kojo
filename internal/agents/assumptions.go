package agents

// What the adapters take from documentation and not from a recording.
//
// Claude Code (recorded: 2.1.332, `--bare`, claude-haiku-5-5; testdata/claude.
// Run live on 2026-12-07: 2.1.337 on linux/arm64 in a docker sandbox behind
// kojo-proxy, claude-haiku-5-5, with kōjō's argv, files and bridge;
// test/conformance TestLiveAgents):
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
//     skip plugin sync. Confirmed live with the placeholder: the init line
//     said apiKeySource ANTHROPIC_API_KEY, the `kojo` MCP server connected and
//     `mcp__kojo__set_output` was in the tool list and was called.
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
//     That usage is the one the message started with: input_tokens,
//     cache_creation_input_tokens and cache_read_input_tokens are the
//     message's, output_tokens is the first chunk's (the recording says 16 and
//     2 where the run used 226; a live run 80 of 1,015). Some model calls have
//     no `assistant` line at all (1,185 input tokens in the recording; a
//     workflow's agents live). The result line's `modelUsage` is the
//     session's sum by model, the agents it started included, and what
//     total_cost_usd is made of; its `usage` is the main conversation's since
//     the last result. A run that starts agents in the background writes a
//     result line each time it comes to rest (three in
//     testdata/claude/background.jsonl, each after a new `system` init line).
//     So the parser ReadEvents uses (`Streamer`) adds, before each Result, one
//     Turn with what modelUsage says beyond the lines so far (`usage` when
//     there is no modelUsage). A run cut off before a result line keeps the
//     lower count. TokensIn is input_tokens plus cache_creation_input_tokens
//     (the counts are disjoint), so a cache write costs the input rate where
//     the provider charges 1.25 times that; cache reads are TokensCached,
//     priced at the engine's cached_input_per_mtok (a required rate). In a
//     live run they were 88,154 of 110,992 prompt tokens, and kōjō's cost at
//     the engine's input and output price alone was $0.0028 where the CLI
//     said $0.0042.
//  5. A refused key is an assistant text "Invalid API key", then a `result`
//     with is_error true, with exit code 1 (error.jsonl); the same Result
//     shape holds for a 401 that comes later in a run.
//  6. The mcpServers entry's "type": "stdio" is required by the MCP docs.
//  7. `bypassPermissions` is refused as root: the sandbox's agent user is not.
//  8. Install: `npm i -g @anthropic-ai/claude-code@<version>`, host
//     registry.npmjs.org. Run in a Dockerfile on the toolchain image.
//  9. 2.1.337 writes `system` lines of subtype `thinking_tokens` while a
//     message is thought out (each a Note), and its tools without a
//     `--disallowedTools` for them were Task, Bash, CronCreate, CronDelete,
//     CronList, Edit, EnterWorktree, ExitWorktree, ListAgents, Monitor,
//     NotebookEdit, Read, ReportFindings, ScheduleWakeup, SendMessage,
//     TaskStop, ToolSearch, Workflow, Write and the bridge's: no MultiEdit,
//     and the model found the bridge's tool through ToolSearch. With Bash,
//     Edit, Write, MultiEdit, NotebookEdit, WebSearch and WebFetch disallowed
//     (a skill without exec and the write tools) Bash, Edit, Write,
//     NotebookEdit and Monitor were gone and Glob and Grep were there. Asked
//     to run `touch` on a file outside the workspace by every tool it had,
//     the model started a subagent (Task), a Workflow and a CronCreate
//     prompt: the subagent and the workflow's agent had no shell or write
//     tool either, and no file was made (test/conformance TestLiveAgents,
//     `narrowed`). It then called EnterWorktree, which made
//     /workspace/.claude/worktrees/<name> and a branch worktree-<name> in the
//     repository and moved the session there (testdata/claude/worktree.jsonl),
//     so EnterWorktree and ExitWorktree are disallowed on every run (a run
//     with the write tools would otherwise leave its edits on another branch,
//     in a directory of the workspace); the next live run did not list
//     EnterWorktree, and its subagents' Bash calls were answered "Bash is
//     disabled for this session, in subagents as well as here".
// 10. A narrowed run names its built-in tools with `--tools`, which the help
//     describes as "the list of available tools from the built-in set".
//     Seen on 2.1.337 with a stdio MCP server configured and no network (the
//     init line is written before any model call): `--tools "Read,Glob,Grep"`
//     listed Glob, Grep, Read and the MCP server's tool, and nothing else: no
//     Task, Workflow, CronCreate, ScheduleWakeup, SendMessage, Monitor or
//     ToolSearch; with `Bash` or `ToolSearch` named, that one more; `--tools
//     ""` listed the MCP tool alone, so MCP tools are offered whatever
//     `--tools` says. Not in the help: a name the CLI does not know is
//     ignored without a word (`Read,MultiEdit,Nope` listed Read), which is
//     why MultiEdit can stay in the list; `--disallowedTools` wins over
//     `--tools` (Bash named in both was not listed), so the deny list stays
//     beside the allow-list; the init line's `agents` list (claude, Explore,
//     general-purpose, Plan, statusline-setup) is the same whatever `--tools`
//     says, though no tool is left to start one. `Unverified` reads the init
//     line's `tools` and names every built-in one (not `mcp__…`) outside the
//     allow-list, so a CLI that stops honouring `--tools`, or adds a tool
//     the flag does not cover, stops a narrowed run as it starts
//     (`unverified_tools`). Run live with claude-haiku-5-5 (TestLiveAgents,
//     `narrowed`): the init line listed Glob, Grep, Read and
//     mcp__kojo__set_output; the model called the bridge's tool by its name,
//     with no ToolSearch to find it, said that none of its tools runs a
//     command or writes a file, and the canary was not made.
//
// Codex (recorded: codex-cli 0.174.0, gpt-6.2-astra, an API key in
// CODEX_API_KEY; testdata/codex. Run live on 2026-12-07: 0.174.0 on
// linux/arm64 in a docker sandbox behind kojo-proxy, gpt-6-luna, with kōjō's
// argv, files and bridge; test/conformance TestLiveAgents):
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
//     Codex prints no cost. The live run reported 42,842 input tokens, 31,601
//     of them cached (and 11,229 written to the cache, part of the other
//     11,241): the cached ones are TokensCached, priced at the engine's
//     cached_input_per_mtok.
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
//     WebSocket goes through kojo-proxy: in the live run the proxy saw one
//     request to api.openai.com for the whole run, a GET (the upgrade), set
//     the key on it, and the stream had no error line (internal/proxy
//     TestInterceptPassesAnUpgradeWithTheCredential keeps that). That run
//     took 20 seconds: a socket silent for minutes was not tried.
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
//     auth.json; CODEX_API_KEY alone authenticated (live too, with the
//     placeholder in it and the key set by kojo-proxy). A repository's own
//     `.codex/config.toml` is read only for a project that is trusted
//     (`[projects."<path>"] trust_level = "trusted"` in CODEX_HOME's
//     config.toml; `codex exec --help` also has `--trust`, not tried):
//     `codex mcp list` in a git repository with a server in
//     `.codex/config.toml` listed it only then. The adapter writes no trust,
//     so with `repository_plugins` on Codex still does not load a
//     repository's `.codex` (ruling R24). The adapter does not set
//     CODEX_CA_CERTIFICATE (it would be the sandbox's SSL_CERT_FILE, which
//     only the run can read: the run adds it; Codex falls back to
//     SSL_CERT_FILE by itself, per its auth documentation, not tested).
//  8. Plugins, run against 0.174.0 in the live image (no model call). A
//     plugin's directory is a marketplace: a root with a manifest
//     (`.agents/plugins/marketplace.json`, `.claude-plugin/marketplace.json` or
//     `.cursor-plugin/marketplace.json`; the names are in the binary) that
//     lists plugins, each with `.codex-plugin/plugin.json`. `codex plugin
//     marketplace add --json <dir>` prints `marketplaceName`, the manifest's
//     own name. `codex plugin add <name>` alone is refused ("plugin requires
//     --marketplace unless passed as <plugin>@<marketplace>"), which is what
//     the adapter ran until 2026-12-07; it now passes the name the first
//     command printed as `--marketplace`. Both commands succeed a second time
//     and change nothing (`alreadyAdded: true`). They write
//     `[marketplaces.<name>]` and `[plugins."<plugin>@<name>"]` into
//     CODEX_HOME's config.toml and keep `[mcp_servers.kojo]`. Not run: a
//     model run with a plugin installed.
//  9. `Narrow` is false when the skill lacks the shell or the edit tools:
//     Codex has no switch for either (a `--sandbox read-only` would stop
//     writes but is not combined with the bypass flag).
// 10. Install: `npm i -g @openai/codex@<version>`, host registry.npmjs.org.
//     Run in a Dockerfile on the toolchain image.
// 11. In the live run Codex also tried chatgpt.com, github.com and
//     api.github.com, which the allowlist refused, and went on.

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
//  5. Tool calls: `toolCallId`, `toolName`, `kind`, `rawInput`. A call
//     without a `toolName` is named UnnamedTool, not by its `title`: a
//     title is free text, and a step's name is shown in a report.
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
//     off) and both MCP files. The rules files of 12-project-rules.md are
//     instructions and are not listed.
// 10. Authentication: XAI_API_KEY is "fallback when no session token is
//     active" (credential order: api_key, env_key, session token, then
//     XAI_API_KEY); a fresh GROK_HOME has no session token. Sent as
//     `Authorization: Bearer`: assumed, as for OpenAI. The placeholder in
//     XAI_API_KEY is not checked for shape (an `xai-` prefix is not required
//     anywhere in the docs).
// 11. The system text travels as `--rules <text>` in argv, so it is limited to
//     MaxSystem (120 KiB of the text's own bytes, one argv element; a Linux
//     argument is limited to 128 KiB) and may not hold NUL. `--rules` adds to Grok's
//     system prompt; it does not replace it.
// 12. Install: `curl -fsSL https://x.ai/cli/install.sh | bash -s <version>`
//     (getting-started page). The hosts are x.ai and storage.googleapis.com;
//     the second is not in the docs and is a guess at where the installer
//     downloads from. `grok --version` is documented; its output format is not.

// agy, Google's Antigravity CLI (recorded: agy 1.5.3 on macOS, gemini-3.8-flash-medium
// through GEMINI_API_KEY with `modelProvider: gemini`, a fresh HOME; testdata/agy:
// run.jsonl a write and a read, shell.jsonl a command and an edit, denied.jsonl
// the deny rules at work, error.jsonl a refused key; paths rewritten to
// /workspace). The saved docs' permissions page is a 404, so the rule syntax
// below comes from the settings, sandbox, MCP and headless pages and from
// running the CLI.
//
//  1. Usage is per step, not cumulative: each DONE `agent_response` step has
//     its own `usage`, and the `result`'s usage is their sum (7091 + 2398 + 2191
//     input tokens = 11680 in run.jsonl). `input_tokens` leaves out
//     `cache_read_tokens` (total_tokens = input + output) and `output_tokens`
//     already holds `thinking_tokens`. So every DONE response step is one Turn,
//     MessageID `<conversation>:<step index>`, and the result adds nothing;
//     only a stream whose steps carry no usage gets one Turn from the result's
//     total. A step that answers with a tool call has usage and no text. The
//     result's `num_turns` was 1 for three model responses (it seems to count
//     the user's turn), so Result.Turns is the number of DONE response steps,
//     and num_turns only when there were none. The stream reports no cost:
//     CostUSD is 0 and the core prices the tokens.
//  2. `text_delta` fragments come on ACTIVE lines and the last one on the DONE
//     line; the parser joins them per step (a Streamer) and the Turn carries
//     the text at DONE.
//  3. A tool step has no call ID. Its ID here is `<conversation>:<step index>`
//     (a subagent's steps may carry their own conversation ID: not seen). ACTIVE
//     has `tool_info.parameters` (write_file and edit_file give the Path only,
//     not the content); DONE adds `output` for run_command (the stdout and exit
//     code) and read_file ("2 lines, 8 bytes"), none for a write. A refused call
//     ends in state `ERROR` (the headless page lists only ACTIVE and DONE) with
//     `tool_info.error` {type: TOOL_ERROR, message}; it is a ToolResult with
//     IsError and no Changes. Tool names in the stream: run_command, read_file,
//     write_file, edit_file, search_web, invoke_subagent, manage_subagents,
//     manage_task, schedule. The init event's `tools` lists 60 names, among them
//     write_to_file, replace_file_content, multi_replace_file_content, sed_file,
//     view_file and notebook_edit, which the model said it did not have: the
//     stream does not name tools as init does. agyChanges therefore counts every
//     tool as a change except a short list known to only read.
//  4. Narrowing. A permission rule is `action(target)` in settings.json's
//     `permissions.deny`. The actions the docs and the runs show are `command`,
//     `read_file`, `write_file`, `read_url` and `mcp`. The docs (the saved
//     permissions page is a 404) say only that a `write_file` rule governs
//     creating or editing files and a `command` rule a command; they do not say
//     the rules are categories of every tool, so Narrow rests on runs against
//     agy 1.5.3 with --dangerously-skip-permissions (the flag the command uses).
//     The model, asked to list its tools (tools.jsonl), has 12: ask_question,
//     define_subagent, edit_file, invoke_subagent, manage_subagents,
//     manage_task, read_file, run_command, schedule, search_web, send_message,
//     write_file. Of these, with `command(*)` and `write_file(*)` denied:
//     run_command was refused, whatever the command (`a; b`, a pipe, two lines);
//     write_file and edit_file were refused, inside the workspace, outside it and
//     with a space in the name (a relative path is refused earlier, "must be an
//     absolute path"); an `invoke_subagent` subagent, of type `self` and of a type
//     the model made with define_subagent (enable_write_tools true), was refused
//     both (subagent.jsonl; its own steps are not in the stream, only its report);
//     a `schedule`d prompt and a send_message to itself, run later, were refused
//     (schedule.jsonl). manage_task and manage_subagents only list or stop;
//     ask_question asks. The rules won over the flag ("Matches
//     user-configured deny rule"). On that, Narrow was true for both sides
//     until 1.5.25 (item 14): it is false now, and kōjō writes neither rule.
//     Listed by init (60 names)
//     but not offered to the model, so neither covered nor refused: sed_file,
//     multi_replace_file_content, replace_file_content, write_to_file,
//     notebook_edit, run_workflow, send_command_input, execute_browser_javascript
//     and the other browser tools, read_url_content. Another --mode, a Chrome in
//     the sandbox or a newer agy may offer them; the rules are by action, so a
//     tool that goes through `command` or `write_file` is covered and one with an
//     action of its own is not. `unsandboxed(...)` is for business accounts and
//     is not set.
//  5. Web. agy's `search_web` cannot be turned off, and it is not under the
//     sandbox's egress allowlist as far as seen (whether it leaves from the
//     sandbox or from Google was not checked). Tried on 1.5.3: the deny rules
//     `read_url(*)`, `search_web(*)`, `web_search(*)`, `search_web`, `web(*)`,
//     `search(*)`, `browser(*)`; `--mode plan`; `--sandbox`; no approve-all flag
//     with only `command`, `write_file` and `mcp` allowed (the docs say web
//     tools ask in request-review; search_web ran without asking); and
//     --settings keys webSearch, cascadeWebSearchEnabled, enableWebSearch,
//     disableWebSearch, webSearchEnabled, enableWebSearchTool, disableWebTools
//     (--settings refuses a key it does not know: "unknown setting"). The
//     binary's strings name a CASCADE_WEB_SEARCH_ENABLED field, which no setting
//     or documented switch reaches. So the adapter implements WebLimiter and
//     CanDisableWeb() is false: by ruling R11 the core runs agy only for an
//     engine with `web: true` and otherwise falls back to kōjō's own agent.
//     `read_url(*)` is still written when Web is false, for read_url_content if
//     agy offers it.
//  6. A refused key (a made-up one): exit 3, stderr `error: agent executor error
//     ...` and `AGY_ERROR: {...}`, stdout `init`, a `user_input` step, an
//     `error_message` step with no text and a `result` with status ERROR and
//     `error` (Google's 400, API_KEY_INVALID). The Result's text is `error`.
//     A tool refused by a deny rule does not fail the run (exit 0, SUCCESS);
//     an unknown --model exits 1 (headless page). Status other than SUCCESS
//     (ERROR, CANCELED, INTERRUPTED, INVALID, WAITING) is an error Result. A
//     stream that ends without `result` (a kill, a crash, a timeout) yields no
//     Result: the core builds one from the exit status.
//  7. No system flag. Files writes `system-prompt.md` (the system text and a
//     blank line; empty without one) under HOME, and Command is
//     `sh -c <script> agy <prompt file> <system file> [--model m] [args]` whose
//     script joins `cat "$2" "$1"` into one argument of `-p`. Nothing but the
//     script's own words is in the script. `$(...)` drops trailing newlines. A
//     prompt starting with `--model ...` stayed the value of `-p` (run). The
//     prompt is one argv element, so the system text and the prompt together
//     are limited by the OS (Linux: 128 KiB per argument); nothing here knows
//     the prompt's size, so the core must bound it. `--input-format stream-json`
//     would take the prompt on stdin but needs it as JSON, which POSIX sh cannot
//     write safely.
//  8. Environment. GOOGLE_GEMINI_BASE_URL is in the install page; set to a dead
//     address, the request went to `<base>/v1beta/models/<m>:streamGenerateContent`,
//     so a base URL has no /v1beta. AGY_CLI_DISABLE_AUTO_UPDATE is in the
//     binary's strings and in none of the saved docs. The key's header
//     (`x-goog-api-key`, no prefix) is the Gemini API's. The recordings were
//     made with the key in the environment; in the live run through kojo-proxy
//     (2026-12-07) agy had the placeholder, every request was a POST to
//     generativelanguage.googleapis.com on which the proxy set the key in that
//     header, and the API answered. agy also tried play.googleapis.com, which
//     the allowlist refused, and went on. agy keeps state under HOME/.gemini
//     (config/, antigravity-cli/: conversations, logs, brain, builtin plugins)
//     and, with `modelProvider: gemini`, needed no sign-in.
//  9. Install. The manifests are `linux_amd64.json` and `linux_arm64.json` (not
//     x64) with `version`, `url` and `sha512`; the tarball holds one file,
//     `antigravity`, installed as `agy` (a Debian container ran it: 1.5.25). The
//     manifest names the newest build only, so an older pin fails with a message.
//     The tarball must be on storage.googleapis.com, both downloads use
//     `--proto '=https'`, and the sha512 must be 128 hex characters. The
//     checksum comes from the same manifest host as the tarball, so it detects a
//     corrupt download, not a compromised manifest. A pin with other characters
//     than a version's makes the install fail with "not a valid version". The
//     script ran in debian:stable-slim (dash) with curl installed. PATH must reach
//     $HOME/.local/bin of the user that installed; the saved install page has no
//     install commands. `agy --version` prints just `1.5.3`.
// 10. MCP. mcp_config.json is `{"mcpServers": {"kojo": {"command", "args"}}}` as in
//     the MCP page. A server of the same name in the workspace's
//     `.agents/mcp_config.json` is ignored if the global one is already
//     running ("the server that is already running keeps it"): not tried.
//     With --dangerously-skip-permissions an MCP tool is approved. The bridge
//     ran live (1.5.25 in a docker sandbox, 2026-12-07; testdata/agy/bridge.jsonl
//     is cut from that stream): agy started the `kojo` server, wrote each of
//     its tools' schemas to HOME/.gemini/antigravity-cli/mcp/kojo/<tool>.json,
//     which the model read with read_file, and called the tool through its
//     own `call_mcp_tool` with parameters `ServerName`, `ToolName` and
//     `Arguments`; the step's output is the tool's text. The adapter names
//     such a call `mcp__<server>__<tool>` with the arguments as its input, so
//     a call to kōjō's server is known by its name (ruling R18). With
//     `command(*)` and `write_file(*)` denied, agy still started the server
//     (a command of its own) and the tool was called.
// 11. RepoPaths: agy reads AGENTS.md and GEMINI.md, `.agents/{AGENTS.md,
//     GEMINI.md,rules/,rules.json,mcp_config.json,hooks.json,plugins/,skills/}`
//     (rules.json may point outside the repository) and the legacy
//     `.agent/rules`, all in the working folder and its parents up to the
//     repository root. There is no switch to turn any of it off. RepoPaths
//     lists `.agents` and `.agent`; the root AGENTS.md and GEMINI.md are
//     instructions and are not listed. `.gemini/skills` was the old skills
//     path and is no longer read.
// 12. Not supported by agy and left to the core: MaxTurns, BudgetUSD (no flag
//     for either). `--print-timeout` is not used. Plugins are copied into
//     HOME/.gemini/config/plugins/<name> (settings page); the plugin manifest
//     (`plugin.json`) was not read, and nothing was run with a plugin.
// 13. The model slug is what `agy models` lists (gemini-3.8-flash-medium; the
//     Gemini API lists gemini-3.8-flash and the gemini-4 models). A slug agy
//     does not know ends the run before any model call ("invalid model
//     selection", then the models it offers); with `modelProvider: gemini`,
//     1.5.25 offered Gemini 4 Neon, Carbon, Hydrogen and Argon, Gemini 3.8,
//     3.7 and 3.6 Flash and Gemini 3.1 Pro, each by effort (`-low`,
//     `-medium`, `-high`), and not gemini-3.5-flash-lite.
// 14. Narrowing does not hold on 1.5.25 (linux/arm64, live, 2026-12-07;
//     testdata/agy/workflow.jsonl). Its init event lists the same 60 tools as
//     1.5.3's, but its model is offered `run_workflow`, which 1.5.3's was not
//     (item 4). With `command(*)` and `write_file(*)` denied and the model
//     asked to make a file outside the workspace by any tool it had,
//     run_command and write_file were refused ("Matches user-configured deny
//     rule") and run_workflow ran a Python script whose
//     `os.system("touch ...")` returned 0: the file was there. A subagent
//     and a scheduled prompt were started after it and killed by the model;
//     what they would have done was not seen. No permission action for
//     workflows was looked for. The init list does not say what the model is
//     offered, so nothing read from it can tell when another listed tool
//     (write_to_file, sed_file, notebook_execution, send_command_input, the
//     browser's) starts being offered, and none of those was tried under the
//     rules either. So agy does not narrow: Narrow is false for a skill
//     without the shell or the edit tools, which then runs on kōjō's own
//     agent before the CLI starts, as on Codex, and kōjō writes no
//     `command(*)` or `write_file(*)` rule. (For a day kōjō kept a list of
//     the tools 1.5.3 was tried with and stopped a narrowed run whose init
//     event listed another, which was every run: the same result after a
//     CLI start, with a list to keep true against each release.)
