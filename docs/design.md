# Sesh design

Sesh keeps a private copy of every agent session you have, so you can continue any of them anywhere and search across all of them. It does three things:

- **Keep.** Each session's conversation and uncommitted work are saved, encrypted on your device, into storage you choose.
- **Continue.** A saved session comes back anywhere: its working copy on a new branch, its conversation either loaded into the current session or written as a session the CLI resumes with real turns.
- **Remember.** A local index answers searches across every session, for you and, over MCP, for agents.

Storage only ever holds ciphertext. Plaintext exists only on your devices and in the model context you choose to load it into.

This page explains why sesh works as it does. Commands, settings and formats are in the [reference](reference.md).

## Verified behavior

Checked on October 10 and 11, 2026, in Claude Code cloud sessions and with the Claude Code CLI 2.1.296; the last three rows on December 27, 2026, with 2.1.358.

| Finding | Evidence |
| --- | --- |
| A session can read its own transcript | `~/.claude/projects/<cwd>/<session-id>.jsonl`, plain file reads |
| Repo-level hooks fire in cloud sessions | A repo `Stop` hook ran in a cloud session; a repo `UserPromptSubmit` hook ran `sesh restore` in another |
| Writing a hosted session's transcript file changes nothing | Appended records never reached the server or the running model |
| A stopped turn costs nothing | `continue: false` from `UserPromptSubmit`: `num_turns: 0`, session cost unchanged |
| A stopped turn's `stopReason` stays in the model's context | A hosted session recalled a codeword carried only in `stopReason` |
| `stopReason` has no practical size cap | 200,000 characters stored whole; facts at start, middle and end recalled |
| `decision: "block"` does not reach the model's context | A blocked prompt's text was not recalled later |
| The app does not display `stopReason` | The restore turn showed nothing in the Claude app |
| The app displays no hook output | In the iOS app, nothing showed for a blocked `sesh status`, for a `stopReason` or the `systemMessage` beside it, or for a `systemMessage` on a prompt that went through, though each was recorded |
| A Stop hook's `stopReason` reaches the next turn whole | After a visible reply, a Stop hook appended 100 KB; the next turn recalled words from its start and its end. It is stored as a `hook_stopped_continuation` attachment, which sesh's parser skips |
| An interactive terminal prints a Stop hook's `stopReason` | The end of an appended history showed under the reply |
| What a hook prints is kept | A cloud session's event stream stores each hook's stdout (`hook_response`); a block message is also written to the transcript, which sesh archives |
| An account-level plugin reaches cloud sessions | A cloud session loaded `sesh@synced` from `~/.claude/plugins/synced/`; its `Stop` hook ran every turn, and its MCP server connected once installed |
| A skill's `!` commands put its arguments in a shell | `/sesh restore abc; touch FILE` created `FILE` in auto mode; in the default mode the permission check aborted the skill |
| A `UserPromptExpansion` hook gets a typed command's arguments as data | `command_args` held `;`, `$(…)` and quotes verbatim, nothing ran, and the hook's `additionalContext` reached the model. `command_name` is `plugin:skill` even when typed bare |
| Hook context past about 10,000 characters reaches the model only as a preview | 9,516 characters arrived whole; from 10,516 the model got a 2 KB preview and a file path |
| A failing `!` command aborts the skill; `!` commands time out after 120 seconds | The model never ran, only `Shell command failed for pattern …` was reported; `sesh watch` was moved to the background after 120 s |
| A model given a rendered tail finds the rest with sesh's tools | Asked about two decisions left out of a 30 KB render of a 2 MB session, Haiku answered both with `search_messages` and `read_messages` (7 turns) and couldn't without them; from a 150 KB render it answered in 1 turn |
| The local CLI resumes a transcript it didn't write | Hand-written session files resume; a restored session recalled a fact seen only in a tool result; signed thinking blocks resumed cleanly (same account) |
| Async hooks don't finish under `claude -p` | The same `Stop` hook saved when synchronous and never ran to completion with `async: true` |
| Plugin hooks and MCP work with `--plugin-dir` | A turn was kept automatically; typed commands ran with no model call; MCP tools `mcp__plugin_sesh_sesh__*` connected |
| Agents use the vault well with message-level tools | Asked about a past decision, a fresh session took 18 turns with session-level tools and 7 ($0.10) with `search_messages` + `read_messages`, citing the exact message |
| It works on a real history | On the author's machine: 14 sessions synced (incremental re-sync 0.03s); "RoomPlan" ranked the session holding that work first; a fresh `claude -p` with only the MCP server answered a design question from messages 3389 and 3424 of a 1,960-message session, in 6 tool calls and about 33s |
| The server never sees plaintext | After syncing 14 real sessions through `sesh serve`, its files contained none of their text |
| In a new container, Claude Code rebuilds a cloud session's transcript only from about its last compaction on | When a session went on after two months, its file, in a folder made that minute, held 567 records from before, starting seven before a compaction. They had kept their uuids, and all but nine had one, where more than half the records Claude Code writes have none |
| A record's parent comes before it in the same transcript, unless that has lost a part | Of 722 transcripts, with 36,000 records and 60 compactions, 22 named a parent that wasn't there: the one above, and 21 that tests had cut |
| Claude Code names a project's folder in `~/.claude/projects` by the real path of the folder it runs in | Links are followed. Every UTF-16 code unit but ASCII letters and digits becomes `-`, and a name is cut after 200 of them, with `-` and a hash of the path added. Nine folders, with spaces, accents, emoji and paths of up to 490 bytes, all got the name this gives. `claude --continue` looks only there |

## Keys and tokens

Everything in a vault derives from its one **vault key** ([derivations](reference.md#keys-and-tokens)). It is written in lowercase Crockford base32: letters and digits only, so a phone double-tap selects the whole thing, and none of the characters that are easy to misread.

Because share tokens are derived, every device with the vault key saves a session under the same token with no local state. That's what makes keeping cloud sessions work: their containers keep nothing between runs. Without a vault, `sesh save` falls back to a random token kept on the device.

## Storage

Storage holds two kinds of object ([layout](reference.md#storage)): one archive per session, sealed under the session's share token, and one catalog entry per session, sealed under a key derived from the vault key. A catalog entry's object name is bound into its encryption, so an entry copied to another name doesn't decrypt. The catalog is written after the archive, so an entry never points at a missing archive.

A session is identified by its session id alone; its folder is metadata on the entry. Claude Code moves a session's transcript to another project folder when the session changes folder (`relocateSessionTranscript`, which stamps a `relocated` record), so the folder isn't stable over a session's life. A session's catalog entry is named from its id, so each save replaces the last. The two transcripts that can share an id at once (one mid-move, or a nested `claude` that inherited its parent's id through the environment) resolve to the most recently modified.

A person can keep several **vaults**, such as one for work and one for personal projects, each with its own key, storage and folder `~/.sesh/<vault>`. The first is named `default`, so setting up needs no decision. Its key and settings are in its folder, so copying the folder sets up another device, if the vault's storage is one that both can reach. What a device notes of its own saves is outside, in `~/.sesh/state`: in the copy, those notes would claim saves that the other device never made, and it would replace them. The `SESH_` variables, which override the folder's settings, set up a cloud environment.

Setting up S3 took more steps than anything else: a bucket, an IAM policy, a user and an access key, and then the settings. `sesh init -aws` does them with the AWS credentials the person already has, which can make users; the store itself never uses those, only the vault's own key. The vault's prefix ends in its name, so `s3://bucket/vault01` and `~/.sesh/vault01` correspond.

Each vault gets its own IAM user, whose policy covers that vault's objects alone, so the access key that a cloud environment holds can't reach other vaults or other data in the bucket. It can't delete, but it can overwrite, so only S3 Versioning protects what is saved from someone who gets that key. sesh doesn't turn versioning on: every save uploads the whole session, and each version would be kept.

Running `sesh init -aws` on a second computer is a natural mistake. It would make another key, and so another vault, in the same place, and neither computer would see the other's sessions. So sesh refuses a place where another vault is, which the names of the objects there show. When it checks a new vault's credentials, it leaves an empty object named after the vault, so that a vault with no sessions yet shows too. With `-store` it only says so, since a folder or bucket that several vaults share can be meant.

`sesh init` tries new storage before the vault uses it, because later nobody may be looking: the hook that saves a session shows no errors. On AWS that check takes a while and can fail late, after the access key is made, which AWS shows only once. So the new settings wait in `config.new`: the vault goes on with the storage it has, and the next run finds the key.

sesh also refuses a bucket that could be public, when it is set up and again on use, at most an hour after its last pass, since a bucket's settings can change later. Encryption hides what a session says, not that it exists, and a public bucket would let anyone add or overwrite objects.

Claude Code keeps a folder beside each transcript, `<session id>/`. When a tool's output is too large for the context, it is written to `tool-results/` and the transcript says where, by absolute path; subagent transcripts are in `subagents/`. Saves carry those two parts, smallest files first. The rest of the folder, such as a cloud session's `ccr-tip.json` event pointer, belongs to the live original and stays behind.

## Keep

- **After each turn,** a hook of the plugin saves the live session with its working copy. It hands the save to a detached process and returns at once; saves take turns with a lock, so the newest is written last, and one whose connection stands still for two minutes is given up, since the others wait for it. Once it has sent more than 1 MB that takes four, because the system and a proxy on the same computer take in megabytes at once, and can need minutes to pass them on. Detaching replaced `async: true`, which `claude -p` cuts short.
- **However the turn ends.** `Stop` runs only after a turn that ends normally, so `StopFailure` covers one that an API error ends, and `Interrupt` one that the user stops. For those two, Claude Code writes the turn's last records up to 0.1 s after it starts the hook (measured with 2.1.358), so the detached save waits a second first. It ignores their output, so a restored history that waits for the end of a turn goes on waiting for a `Stop`. Closing the terminal in the middle of a turn runs none of them; `sesh sync` saves that conversation.
- **`sesh sync` and `sesh watch`.** Save every local transcript whose size or modification time changed since its last save to the current storage, whichever command or hook made it, and those that the storage no longer has, for which `sesh watch` looks only when it starts. They save the conversation only, since by then the folder can hold other work, and keep the working copy that the session's last save has. If two project folders hold the same session id, the most recently modified stands for the session.
- **`sesh save`.** Saves on demand and shows the share token. For a session named on the command line, it keeps the working copy of the last save too, like `sesh sync`.
- **Never less than the last save.** A save replaces the session's last one, and the copy of the session at hand can lack part of that. A cloud session's new container has the transcript from the last compaction on, no large tool outputs and a fresh clone; another computer or a backup can have an older copy, and go on from there. So a device notes when it saved a session, and the hash of its transcript. If the vault's last save is that one, and the transcript still begins with the same bytes, everything in it is here: that is every turn of an ordinary session, and costs one small read. Otherwise the new save starts from the last archive. The two transcripts are merged by their records' uuids, which copies share: between two records both have come those of the last save, then the new ones. Tool outputs and memory files that only the last save has are added, within the usual limits. That is also so on one device when a tool output is gone, since Claude Code's clean-up deletes those older than 30 days, even of a session in use.
- **Uncommitted work stays until there is other work.** A fresh clone has none, which would replace what the old container hadn't committed. So another device's working copy stays in the save until there are changes here that it doesn't have, committed or not, or a commit pushed from here. A pull or a checkout is neither, nor is a change that the save has too, such as one that the project's set-up makes in every container. After a restore, the work goes on here. This device's own is replaced each time, except where it can't be captured, such as after the session moved to a folder that is no repository. A save holds one working copy: new changes in a new container replace the old one's, so restore those first. The set-up's change counts as new if the old container had pushed it, or changed the file further.

### Secrets

A save is redacted before it's encrypted (see [the reference](reference.md#secrets)), with gitleaks as a library. It's MIT licensed, has a validated rule set, and reports each secret with its location. TruffleHog, the other mature Go scanner, is AGPL-3.0, which sesh's MIT binaries can't link. Python and Node scanners would mean a second runtime.

- **Strings, not raw JSON.** In a raw transcript line, a secret at the start of an output line follows the `n` of an escaped `\n`, so rules that need a word boundary before it, such as `aws-access-token`, miss it; a test shows the miss. Each JSON string, keys included, is scanned decoded, a value prefixed with its key, which rules such as `generic-api-key` need as context. Lines are parsed token by token into ordered members, so a repeated key's earlier value is scanned too, which decoding into a map would drop. A line with a secret is encoded again, members in their order; every other line stays byte for byte. A line that doesn't parse, such as the end of a subagent transcript still being written, is left out rather than scanned raw.
- **Small windows.** gitleaks' regular expressions slow down more than linearly with input size: the same 667 KB transcript took 1.4 s line by line and 12 s in 1 MB pieces, at the default decoding depth of 5. Text is scanned in 16 KB chunks, each window starting up to 8 KB earlier. The `private-key` rule has no length limit, and a PGP key with subkeys can outrun the overlap, so a chunk that holds the start of a PEM block grows to its end, up to 1 MB. gitleaks decodes each window's base64 and hex runs separately, so a chunk that ends inside such a run grows to the run's end, up to 256 KB: scanning one run costs 0.1 s for 64 KB, 0.7 s for 256 KB and 6 s for 1 MB. Base64 image and PDF data in transcripts is compressed binary and isn't scanned; other base64 sources are.
- **Locations.** A secret found as is is replaced wherever it occurs. One found by decoding has no literal text, so its encoded span is replaced, from gitleaks' line and column, which count from the newline on every line but the first.
- **Placeholders keep line breaks,** so a multi-line secret leaves its patch's line count and hunk headers valid.
- **Patches: added lines only.** The rest is the base commit's, and must match it for `git apply`.
- **Scan cache.** Saves happen every turn and re-read the whole session. `~/.sesh/<vault>/scanned/<session hash>` holds 16-byte SHA-256 prefixes of transcript lines and text windows found clean, under a fingerprint of the rules and settings. A line, text file or patch that held a secret is kept as its hash, its placeholder count and a redacted copy in `<session hash>.d/`, so it isn't scanned again on every save either. The copies hold placeholders, never secrets. A complete save keeps only the hashes and copies it used.
- **Time limit.** The hook's save runs detached with five minutes. Scanning stops at three, records what it covered, and fails the save, so a long session's first scan progresses over several turns instead of starting over. A save out of time uploads nothing: a partially redacted archive could carry secrets.

### Working copy

Capture:
1. Base is the newest commit that a branch of the remote has too, as far as this clone knows, so the target can fetch it. After a merge there can be one on each side; base is then the one that fewer files changed from, so that what others pushed doesn't travel. Commits made since travel as file content. This needs neither an upstream nor `origin/HEAD`, which a cloud container's clone doesn't have. If the remote has none of the commits, base is `HEAD`, and only a clone that has it can restore the work.
2. Copy the index to a temporary folder, keeping its modification time, then `git add -A` into it. The git and LFS objects that this makes go to the same folder, so a save changes nothing in the repository: neither what is staged, nor `.git`, which would grow with every version of every changed file. The preserved time matters: git compares stat data at one-second resolution and re-reads an entry only while it's "racy" (not older than the index file). A fresh copy loses that, and an edit made in the same second as staging, at the same size, is staged stale. A test reproduces this and fails if the time isn't preserved; it checks the patch's post-image blob id, because git reads the working-tree file for the patch body when stat data matches, hiding the stale blob.
3. Two things are left out, and named in the save: repositories inside this one, such as submodules, for which git would record only a commit id, and, if the changes come to more than 64 MB, the largest of them. An edited file counts as its patch is long, so a line changed in a large file is saved; past 128 MB it counts whole, since comparing it takes git six times its size in memory. So that what was written beside them stays, a new `node_modules` or `site-packages` that isn't ignored counts as one file. Another new folder goes as one if more than 100 files have to go, from ten or more of its subfolders.
4. Files that Git LFS keeps are added with their content, not its pointer: until it is pushed, only this clone has it.
5. `git diff-index --cached --binary --full-index` makes a patch against base for each changed path. `git diff` would follow the settings for how a person likes to see changes, such as `diff.noprefix` or `diff.external`, and make patches that don't apply. A text file that `.gitattributes` calls binary gets a text patch all the same, so that its secrets are found. Deletions are listed, not patched.

Restore: fetch base if needed, check it out on a new branch, remove deleted paths, apply the patches. Deletions go first, since a folder can have taken the place of a file. A dirty working copy is refused.

## Continue

Real turns reach only a session started from a session file: a running CLI never re-reads its transcript, and a hosted session's transcript lives on the provider's server. So restore picks the form from where it runs:

| Where `sesh restore` runs | Result |
| --- | --- |
| A shell | A native session file for the target directory; prints `claude --resume <id>` |
| `/sesh restore` in a local CLI session | The same: a native session file, and the `claude --resume` command |
| `/sesh restore` in a hosted session (`CLAUDE_CODE_REMOTE=true`) | The end of the rendered history in that turn, then the whole of it from the Stop hook |
| `sesh restore` in a hosted session | The rendered history, printed |

Either way the restored session joins this device's library, even when it came from someone else's share token, so sesh's search tools can read what the rendered history trimmed or left out. That lets the history stay small: 100 KB by default, about 45,000 tokens. It keeps every user and assistant message it can, since that is where decisions are, and shrinks tool calls and results to one-line stubs before leaving any message out.

The **native file** is the transcript with each record's `sessionId` and `cwd` rewritten; content, uuids and the `parentUuid` chain are unchanged. It goes in the folder where Claude Code looks for the sessions of the target directory. The project's memory goes in that of the repository's top directory, which Claude Code uses for sessions in its subfolders and linked worktrees too, never overwriting existing files. The session folder's files go in the copy's own folder, subagent transcripts rewritten the same way, and references to the original folder are pointed at the copy's, so a resumed agent can reread a large tool output.

A copy is a fork, so it leaves out what binds the original to live state. Claude Code applies these metadata records to whatever session id they carry, and its own fork clears the same state: `bridge-session` (the Remote Control bridge; a copy that kept it took over the original's bridge, which then dropped off with close 4090, issue #2), `worktree-state`, `relocated`, `dev-mods`, `artifact-comment-monitor` and `artifact-autoreact-ledger`, plus `bridge_status` system messages, which link to the original's bridge, and `prompt_snapshot` attachments, which hold the original's system prompt and in it the path of its memory folder. A message left out is unlinked from the chain: its children take its parent. Tested with Claude Code 2.1.296: before the fix, a resumed copy wrote the original's bridge id back out under its own id and tried to enter the original's worktree; after it, neither appears.

`claude --resume` loads a session by following `parentUuid` back from its latest message. A compaction writes a `compact_boundary` record with no parent, so a compacted session resumes from its last compaction: the summary, the prompt of the turn the compaction interrupted (the summary names it in `summarizedTurnPromptUuids`), and what came after. Earlier turns stay in the file, unread; this is how Claude Code treats any compacted session, not something the copy changes. Tested here: a copy of this session, compacted mid-turn at 785k tokens, resumed in a terminal showing 1 of its 60 prompts. Relinking the boundary would load the full history and force another compaction, so restore leaves it alone and says how many prompts the resume brings back; `sesh show` prints the whole conversation. Compaction summaries are left out of the rendered history and the search index, since the turns they summarize are there in full. Where they aren't, because sesh first saved a cloud session after its transcript was rebuilt, a record names a parent that isn't there; the next summary then stays, marked as one.

The **rendered history** is a quoted record of past turns, framed as history rather than instructions. User and assistant text is kept whole; tool calls and results are trimmed, keeping their start and end; thinking and harness records are dropped. It fits a budget (100 KB by default, about 45,000 tokens): tool output is trimmed harder first, down to a one-line stub per call and result, and only then are the oldest turns dropped, with a marker. A 2 MB design session renders to 100 KB keeping 31 of its 34 prompts; the search tools reach the rest.

## Remember

The **library** is the device's decrypted copy of the vault: one file per session with its catalog entry and conversation (tool text capped at 4 KB). Opening it pulls sessions that are new or saved since they were cached, eight at a time.

The **index** is in-memory BM25 (k1 = 1.2, b = 0.75) over every message, plus each title, built on open. Terms are lowercase letters and digits; identifiers split at case changes and underscores; simple plurals fold. All query terms must match unless no message has them all, in which case messages with the most terms rank. User messages weigh 1.3, assistant messages and summaries 1.0, tool calls 0.6 and tool results 0.5, so conversation outranks tool output. Searches over this machine's sessions take about 40 ms including the pull.

**MCP** (`sesh mcp`, stdio, JSON-RPC 2.0) offers message-level and session-level [tools](reference.md#mcp-tools). Its instructions tell agents to search messages and then read around them, which the verified behavior above shows works best. If the store can't be reached, it answers from the device's copy and says so.

## Server

`sesh serve` is storage for people without a bucket. It never sees plaintext: archives are readable by name, which is unguessable, and their content is sealed under tokens the server never sees; a vault's catalog is visible only to that vault's owner ([access rules](reference.md#server-access)). The empty object that `sesh init` writes to try storage makes the vault its owner's there, so sessions copied into the server's folder show before the first save. Someone who learned a vault id before its owner's first write could claim it and block the owner; vault ids are derived from the key and never published, so this needs a leak.

## Plugin

`plugin/` is a Claude Code plugin, and the repository is also its marketplace ([files](reference.md#plugin-files)). Its hooks run after every turn, so the launcher must never break a session: if sesh can't be installed, they do nothing, and `/sesh` says why.

The launcher downloads a prebuilt binary rather than compiling one. Building sesh with `go install` takes minutes on a fresh machine, mostly compiling the AWS SDK, and a cloud session's MCP server timed out at 30 seconds waiting for it; the binary is a 15 MB download. Each `v*` tag's release carries a binary per OS and CPU and a `SHA256SUMS` file, built by `.github/workflows/release.yml` with `scripts/release-build`. The launcher pins one release, checks the binary against that release's checksums, and falls back to `go install` of the same version. The checksums catch a damaged or substituted download; they come from the same release, so they protect against nothing GitHub itself would serve.

Commands are the `/sesh` skill, not prompts a hook intercepts: the app shows nothing a hook prints for a blocked prompt, while a skill's output reaches the user through the model's reply. The skill itself runs nothing. Its arguments reach sesh through a `UserPromptExpansion` hook, as data: a skill's `!` command would put them in a shell, where a pasted "share token" could run commands. `sesh hook` runs only `status`, `list`, `search`, `save` and `restore`, takes everything after the command word as its argument, never as flags, and hands the model what sesh printed, errors included. That costs one model turn per command; for a restore, the turn orients the user. Only the user can run it.

Restoring into a cloud session takes two steps, because no single channel both shows and carries enough. Hook context reaches the model whole only up to about 10,000 characters, so the restore turn gets the end of the history, 8 KB, and the model says where the session stopped. A Stop hook's `stopReason` reaches the model whole at any size but shows nothing in the app, so the history waits in `~/.sesh/pending/<session id>` until the Stop hook that ends the turn appends all of it. After restoring a 2 MB session this way, the next turn answered a question about an early decision without tools; anything past the budget is in the library for sesh's search tools. A terminal would print the appended history, but only cloud sessions take this path, and a local `/sesh restore` writes a session for `claude --resume` instead.

Whatever sesh prints inside a session is kept: in the transcript, which sesh itself archives, and, in a cloud session, in the provider's event stream. So inside Claude Code, sesh never prints the vault key.

## Out of scope

- Writing into a hosted session's transcript, or its internal ingress endpoint.
- Other agents. Codex's hooks and rollout format are unverified; session-migrate's format research is the reference if sesh adds them.

## Related work

None of these restore into a hosted session, carry the working copy, keep sessions continuously, or move them through remote storage.

- **[session-migrate](https://github.com/xhluca/session-migrate)** converts sessions among 18 local agents into each target's native, resumable format, keeping tool calls and results where both formats support them. It deliberately drops signed thinking, since a provider's signature can't be recreated. Sesh takes no dependency on it.
- **[transplant](https://github.com/compoundingtech/transplant)** moves a Claude Code or Codex session to another directory or machine: a tar of `manifest.json` and the opaque transcript, plus the project memory folder and `~/.claude.json` project entry. Sesh's native restore follows the same design.
- **[ctxmv](https://github.com/Ryu0118/ctxmv)** (v0.7.0) moves sessions between local agents by writing the target's native session file. It works on one machine only, carries no working copy, and keeps only user and assistant text. On one real session that kept 96,000 characters and dropped 147 tool calls and 146 results (about 338,000 characters).
- **[Unified Agent Session Specification](https://github.github.com/gh-aw/specs/unified-agent-session-specification/)** (GitHub Agentic Workflows, draft v1.7.0) defines neutral session events for logging and analysis. It has no working copy and no resume semantics.

## Known limitations

- A restored session paired with Remote Control shows only its last 200 messages (after the latest compaction) on phone and web: Claude Code hard-codes that back-fill cap, so the full history stays available through `sesh show` and the transcript, not Remote Control.

## Open questions

- Whether a prompt can be submitted at all once an account's quota is exhausted.
- Whether signed thinking blocks in a native session resume under a different account. If not, restore should drop them, as session-migrate does.
- How large a rendered history can be before the target model's context suffers, and how small before it misses what matters. The 100 KB default rests on one long session and one small model.
