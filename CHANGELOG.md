# Changelog

All notable changes to sesh are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## [Unreleased]

## [0.5.0] - 2026-12-27

### Added

- `sesh init -aws BUCKET[/PREFIX]` sets up S3 storage with your own AWS
  credentials: it makes the bucket if there is none, and an IAM user whose
  policy lets it read, write and list the vault's objects alone, saves that
  user's access key in the vault's settings, and checks that it works. It
  refuses a place that holds another vault, such as one set up there from
  another computer, and says how to use that one.
- Named vaults. `sesh init NAME` sets up a vault in `~/.sesh/NAME`, and
  `SESH_VAULT=NAME` selects it. `-aws` stores it under `NAME` in the bucket.
  The first vault is `default`.
- `sesh env` prints the variables that give a cloud environment your vault.
- sesh refuses an AWS bucket that could be public: one without all four
  Block Public Access settings on, checked at `sesh init` and again when a
  command opens the store, at most an hour after the last pass. With
  `aws_account_id` (`SESH_AWS_ACCOUNT_ID`), which `sesh init -aws` sets, it
  also refuses a bucket another account owns.
- The plugin saves a session also when an API error ends a turn, or when you
  interrupt it, which needs Claude Code 2.1.335 or later. Until now it did so
  only after the next turn that ended normally. When an API error ends
  `claude -p`, Claude Code can stop the plugin first; `sesh sync` then saves
  the conversation.
- `sesh status` lists the sessions on this device whose last save failed.

### Changed

- Each vault's settings and local state are in `~/.sesh/<vault>/`; the
  shared `~/.sesh/config` and `~/.sesh/key` are gone.
- An s3 store keeps its objects directly under its prefix, no longer under
  `PREFIX/sesh/`. To keep reading a store set up before, add `/sesh` to its
  URL.
- An S3 store takes its settings from the vault's `config`, where `sesh init`
  saves them, and from sesh's own variables, which override it:
  `SESH_AWS_ACCESS_KEY_ID`, `SESH_AWS_SECRET_ACCESS_KEY`,
  `SESH_AWS_SESSION_TOKEN`, `SESH_AWS_REGION` and `SESH_AWS_ENDPOINT_URL_S3`.
  It no longer reads the `AWS_` variables or shared AWS config files, which
  other AWS tools share, so sesh's credentials and theirs can't mix.
- `sesh init -store` tries the storage, and refuses one that doesn't work,
  such as a server that isn't there or a key that may not write. It said that
  the vault was set up, and then every save failed. It also says so if
  another vault is in the same place.
- `sesh restore` and `sesh show` take a title's words without quotes, and
  commands refuse arguments that they would otherwise ignore.
- Building sesh needs Go 1.26.12 or later.

### Security

- Go 1.26.12 and github.com/andybalholm/brotli v1.2.7 fix six advisories in
  code sesh calls: GO-2026-6809, GO-2026-6859, GO-2026-6888, GO-2026-7049,
  GO-2026-7051 and GO-2026-7052. golang.org/x/crypto v0.59.0 fixes
  GO-2026-5932, in a package sesh doesn't use. govulncheck now finds none.
- The error for a storage URL that can't be parsed no longer shows the URL,
  which can hold a password.
- Secrets are also replaced in changed files that `.gitattributes` calls
  binary though they are text, in text in encodings such as Latin-1, and
  whatever git is set to: with some settings, such as `diff.noprefix`, sesh
  missed them.
- Restoring a session by its share token from someone else's sesh server no
  longer sends that server the token that gives access to your own vault.
- A sesh server no longer tells anyone who asks which vaults it has and how
  many sessions are in each. It showed neither keys nor contents.

### Fixed

- A save no longer replaces a session's last one with less than that has. When
  a cloud session goes on in a new container, Claude Code rebuilds its
  transcript only from the last compaction on, so the next turn's save dropped
  everything before that from your vault, with the uncommitted work and the
  large tool outputs. `sesh sync` did the same with an older copy of a session,
  on another computer or from a backup. What only the last save has now stays,
  uncommitted work until there are new changes or a commit here.
- What you committed in a cloud session and didn't push is saved too. sesh took
  the last commit in such a clone for a pushed one, so neither that commit nor
  the changes on top of it could be restored anywhere else.
- Uncommitted work can be restored whatever git is set to. With settings such
  as `diff.noprefix`, `diff.external` or `color.ui`, it was saved in a form
  that can't be.
- Files that Git LFS keeps are saved with their content, not only its pointer.
- If the changes come to more than 64 MB, the largest are left out, and the
  save names them. A single huge file kept the whole session from being saved
  to a sesh server. A `node_modules` that isn't ignored counts as one file.
- Work in a submodule, or in another repository inside the project, still isn't
  saved, but the save and the restore now say so.
- Saving no longer adds to the repository's `.git`, where every turn left a
  copy of each changed file.
- Uncommitted work in which a file and a folder swapped places can be restored,
  and a changed file whose name isn't UTF-8 no longer makes `list` and `search`
  fail for the whole vault.
- Tool outputs that Claude Code's clean-up deletes, after 30 days, stay in the
  save of a session that is still in use.
- Claude's notes on a project, which Claude Code keeps for a whole repository,
  are saved from sessions in its subfolders and worktrees too, and restored to
  where Claude Code reads them.
- In a folder with accents or a very long path, or one reached through a link,
  `claude --continue` finds a restored session.
- `sesh sync` and `sesh watch` no longer erase the uncommitted work that the
  plugin saved with a session. They save the conversation, and keep the
  working copy of the session's last save.
- Nor does a save that can't capture the working copy, such as one after the
  session moved to a folder that is no repository, or `sesh save` of an
  earlier session, which took the folder it ran in for the session's. Name a
  folder with `-dir` to capture that.
- A session that sesh first saves after such a compaction keeps its summary,
  the only record of what came before, for `show`, `search`, `restore` and the
  MCP server, and gets its title from a prompt instead of the summary.
- A session that starts with a picture gets its title from the prompt beside it
  when it has no other, as in cloud sessions. It was `(untitled)`.
- In a cloud session, `/sesh restore` of the session itself brings back its
  uncommitted work, and no longer loads its history a second time.
- After a change of storage, `sesh sync` saves every session to the new one.
  It skipped those it had saved to the old one. It also saves again what the
  storage has lost, and fails if it can't tell.
- Something else that answers for a sesh server, such as a login page or a
  redirect, no longer counts as a save.
- A save to a sesh server no longer fails after 60 seconds, which a long
  session can need on a slow connection. The plugin's save after a turn has
  five minutes; `sesh sync` saves a conversation that needs longer. A
  connection on which nothing moves for two minutes, or four in a large upload,
  is given up, also one to S3, which could hold up every other save for a
  quarter of an hour.
- When `/sesh save` takes longer than the three minutes Claude Code gives it,
  it says so. Claude was told that the plugin isn't enabled.
- A folder as storage can be a symbolic link; `list`, `search` and `restore`
  found nothing there. It can also be a disk of its own, with a `lost+found`
  that can't be read. If the folder is gone, such as when its disk isn't
  mounted, sesh says so instead of starting an empty one.
- `sesh sync` saves what was added to a session while the plugin was saving
  it. It took that for saved.
- A damaged line in a transcript, such as one cut short by a crash, no longer
  stops its session from being saved. The line is left out.
- Restoring a share token that isn't in an S3 store says so, also when the
  credentials can't list the whole bucket. S3 reports a missing object as
  access denied then, and sesh passed that on.
- A session whose archive was deleted from the store, or is damaged, no longer
  fails `list`, `search` and `show` for the whole vault. It is left out, with
  a note. Storage in a folder now writes each file to the disk before it
  replaces the old one, so that a crash doesn't cut it short.
- While the store can't be reached, the MCP server asks it at most once a
  minute. It asked on every call, which could take over a minute each time.
- The MCP server sees a session restored on this device at once. It missed
  one restored within a few milliseconds of its last read until its next
  pull, up to a minute later, because it compared the cache folder's
  modification time, which comes from a coarse clock, with its own.
- Two sesh processes that download the same sessions at once no longer fail,
  and `sesh save` takes turns with the plugin and `sesh sync`.
- When the plugin can't install sesh, `/sesh` also says why the download
  failed. It said only that Go isn't installed.
- `/sesh save` refuses an argument. It ignored the name of another session, and
  showed the share token of the one it ran in.
- `sesh restore` takes a share token with the punctuation copied around it, and
  says so if there is a mistake in one. It looked for a title like it.
- On Windows, a folder works as storage, which is what `sesh init` sets up by
  default.

## [0.4.0] - 2026-10-13

### Added

- Saves replace the secrets they find with placeholders, such as
  `[REDACTED:github-pat]`, before encrypting: API keys, tokens, private keys
  and others that gitleaks' default rules recognize, in the transcript, tool
  outputs, subagent transcripts, memory and the lines the working copy adds.
  `sesh save` says how many it replaced, and `sesh restore` names the files
  restored with placeholders. A session's first save scans all of it; later
  saves scan only what changed. `redact=off` in the config, or
  `SESH_REDACT=off`, saves secrets as they are.
- A save no longer records credentials in its repository's remote URL,
  such as a token in an HTTPS remote or its query.
- The `list_messages` MCP tool lists every message of one kind, by default
  everything the user wrote, with the total count, so an agent can answer
  questions about a whole history, such as how often something happens,
  instead of sampling search results.

### Changed

- Building sesh needs Go 1.26.9 or later, the newest patch of the oldest Go
  release that still gets fixes. The fixed versions of golang.org/x/crypto,
  x/text and x/sys, which gitleaks brings in, need Go 1.26. CI and the
  Release workflow build with the version go.mod names.

### Security

- Every dependency is at its newest version, including golang.org/x/crypto
  v0.58.0, x/text v0.43.0, x/sys v0.49.0, github.com/ulikunitz/xz v0.5.17,
  github.com/klauspost/compress v1.20.3 and github.com/nwaples/rardecode
  v2.4.4, which fix the advisories Dependabot reported. govulncheck finds no
  vulnerability in code sesh calls or packages it imports; one advisory in
  x/crypto, GO-2026-5932, has no fixed version yet.

### Fixed

- The Release workflow adds the binaries to a release created on GitHub's
  release page, instead of failing because the release exists. It can also be
  run by hand for a tag.

## [0.3.0] - 2026-10-12

The first release.

### Added

- Release binaries for Linux, macOS and Windows on amd64 and arm64, built
  for each `v*` tag with a `SHA256SUMS` file. The plugin downloads the one
  for its system and checks it, instead of compiling sesh with Go, which took
  minutes and timed out a cloud session's MCP server; it falls back to
  `go install`.
- `sesh version`.
- Keep every Claude Code session automatically, through the plugin's `Stop`
  hook, or with `sesh sync` and `sesh watch`. Sessions are encrypted on the
  device into a folder, an S3-compatible bucket, or a sesh server. (#1)
- Continue a session with `sesh restore`: its working copy on a new branch and
  its conversation as a session that `claude --resume` continues. (#1)
- Search sessions with `sesh search`, `sesh list` and `sesh show`, and from any
  agent through the MCP server. (#1)
- `sesh serve`, storage that only sees ciphertext. (#1)
- Saves carry the session's large tool outputs and subagent transcripts, and
  restores point the conversation at the restored copies. (#3)
- `sesh restore` says how much of a compacted session `claude --resume` loads.
  (#3)
- CI: formatting, `go vet` and race-detector tests on Linux and macOS, builds
  for Linux, macOS and Windows, and `shellcheck` on the plugin launcher. (#4)
- Contributing guide, security policy, changelog, and a reference page. (#5)
- A restored session joins this device's library, so sesh's search tools can
  read what its rendered history left out, even for a session restored from
  someone else's share token. The MCP server sees it at once.
- `sesh status` on the command line: the vault, the storage and the last hook
  run.
- `/sesh status`, `list`, `search`, `save` and `restore` in any Claude Code
  session with the plugin. Claude shows what sesh printed, errors included;
  after a restore in a cloud session, it says where the session stopped, and
  the whole history joins the session when that turn ends. Arguments reach
  sesh as data, never through a shell.

### Changed

- Sessions are identified by session id alone, and share tokens derive from
  it. Vaults created before this change are unsupported: a session can be
  listed twice, and its old share token stops following new saves. Create a
  new vault. (#4)
- A session's catalog entry shows its latest folder and branch. (#4)
- A rendered history keeps the conversation over tool output: tool calls and
  results shrink to one-line stubs before any message is left out. Its
  default size is 100 KB, about 45,000 tokens, down from 300 KB.
- Inside a Claude Code session, `sesh key` refuses and `sesh init` doesn't
  print the vault key: the session's transcript would keep it. In a cloud
  session, `sesh init` refuses, since the vault would be lost with the
  session; set `SESH_KEY` and `SESH_STORE` in the environment instead.
- In a cloud session, `sesh restore` prints the history for the model to
  read, since a session for `claude --resume` would never be read there.

### Removed

- `sesh save`, `sesh restore`, `sesh search` and `sesh status` typed as
  prompts, and the `UserPromptSubmit` hook that caught them. Their replies
  never showed in the Claude app; use `/sesh` instead.

### Fixed

- A restored session no longer takes over the original's Remote Control
  bridge, worktree or artifact comment monitors. (#3, #2)
- `sesh save -transcript FILE` saves under the file's session id, not the
  running session's. (#3)
- Compaction summaries no longer appear as messages in search and rendered
  history. (#3)
- Sync no longer alternates between two transcripts that share a session id.
  (#4)
- The plugin no longer runs a `sesh` it finds on `PATH` or in `~/go/bin`,
  which could be another tool of the same name or a different version. It
  runs `SESH_BIN`, or the copy it installed.

[Unreleased]: https://github.com/bfulton/sesh/compare/v0.5.0...HEAD
[0.5.0]: https://github.com/bfulton/sesh/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/bfulton/sesh/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/bfulton/sesh/releases/tag/v0.3.0
