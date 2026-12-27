# Sesh reference

Commands, settings and formats. For how to set up and use sesh, see the [README](../README.md); for why it works this way, see [the design](design.md).

## Commands

| Command | Does |
| --- | --- |
| `sesh init [-store URL \| -aws BUCKET[/PREFIX] [-region REGION]] [-key KEY] [VAULT]` | Creates a [vault](#vaults), or changes the storage of one that exists. Inside Claude Code it doesn't print the key; in a cloud session it refuses |
| `sesh env [VAULT]` | Prints the variables that give a cloud environment the vault: `SESH_KEY`, `SESH_STORE`, its other settings, and `SESH_VAULT` for one that isn't `default`. Refuses inside Claude Code, and for storage in a folder |
| `sesh key [VAULT]` | Prints the vault key. Refuses inside Claude Code, whose transcript would keep it |
| `sesh status [VAULT]` | Shows the vault, the storage URL with any credentials hidden, whether redaction is on, the last hook run, and the sessions on this device whose last save failed |
| `sesh version` | Prints the release this binary was built for; for another build, the version Go recorded, or `dev` |
| `sesh save [-transcript FILE] [-session ID] [-dir DIR]` | Saves a session and its working copy, and prints its share token. Inside Claude Code, the current session is the default. A session you name keeps the working copy of its last save, unless `-dir` names a folder to capture |
| `sesh sync [-q]` | Saves the conversation of every Claude Code session on this device that changed since it was last saved to this storage, or that the storage no longer has. The working copy that the plugin or `sesh save` saved with a session stays as it was |
| `sesh watch [-every 1m]` | Runs `sesh sync` repeatedly |
| `sesh restore [-dir DIR] [-budget BYTES] [-o FILE] TARGET` | Restores a session's working copy on a new branch and writes its conversation as a new Claude Code session, with the project's memory files that aren't there yet; prints the `claude --resume` command. In a cloud session it prints the rendered history instead. Either way the session joins this device's library |
| `sesh list [-n 20] [-offline]` | Lists sessions, most recently active first |
| `sesh search [-n 10] [-offline] WORDS` | Searches every session's messages and titles |
| `sesh show [-budget BYTES] [-offline] TARGET` | Prints a session's conversation |
| `sesh mcp` | Runs the MCP server on stdin and stdout |
| `sesh serve [-addr :8080] [-dir DIR]` | Runs a sesh server |
| `sesh hook` | Handles a Claude Code hook event on stdin: `Stop`, `StopFailure` and `Interrupt` save the session, and `UserPromptExpansion` runs a `/sesh` command. The plugin runs it |

`TARGET` is a session id, a unique prefix of one, or a phrase from the session's title; for `sesh restore`, also a share token. `-offline` uses this device's copy of the vault without checking the store.

A save replaces the session's last one, except that what only that one has stays: turns, tool outputs and memory files that the copy of the session here lacks, such as in a cloud session's new container, on another computer or in a backup. Its working copy stays too if none can be captured here, or if another device saved it and there are no new changes or commits here yet. For why, see [the design](design.md#keep).

## The /sesh command

With the plugin installed, `/sesh COMMAND` runs a sesh command in any Claude Code session, and Claude shows what it printed, errors included. Each use is one model turn. Claude never runs it on its own, and nothing typed after `/sesh` reaches a shell. Claude Code gives a command three minutes. The plugin's save after the turn, which comes also if `/sesh save` ran out of them, has five. `sesh sync` takes as long as it needs, but saves only the conversation.

| Command | Does |
| --- | --- |
| `/sesh status` | Shows whether sesh is set up here |
| `/sesh list` | Lists your sessions |
| `/sesh search WORDS` | Shows matching sessions |
| `/sesh save` | Saves now and shows the share token |
| `/sesh restore TARGET` | Restores the working copy on a new branch. In a terminal session, prints a `claude --resume` command for the real turns; in a cloud session, Claude says where the session stopped from the end of its history, and the whole history (`SESH_BUDGET`, 100 KB by default) joins this session when that turn ends. Of the session itself it restores only the working copy, which a cloud session's new container doesn't have |

`/sesh` alone shows the status. `TARGET` and `WORDS` are everything after the command word; the other commands take nothing there.

## MCP tools

| Tool | Does |
| --- | --- |
| `search_messages` | Finds individual messages across all sessions, with each one's session id and message number |
| `read_messages` | Reads consecutive messages of one session in full; tool output is trimmed |
| `list_messages` | Lists every message of one kind, by default the user's, across all sessions or those chosen by session or start date, with the total count, a page at a time |
| `search_sessions` | Finds sessions, with a snippet of the best-matching message |
| `list_sessions` | Lists the most recently active sessions with their titles |
| `get_session` | Reads a session's conversation, with tool calls and results trimmed to fit |

## Vaults

A vault is a key, its storage and its settings, in a folder `~/.sesh/VAULT`. sesh uses the vault that `SESH_VAULT` names, else `default`; `sesh init`, `env`, `key` and `status` also take a name. A name has up to 32 lowercase letters, digits, `-` and `_`, and can't be `pending`, `plugin`, `server` or `state`, folders sesh uses for other things.

`sesh init` gives a vault its key and its storage:

| Part | What `sesh init` does |
| --- | --- |
| Key | Makes a new one, or takes `KEY` or `SESH_KEY`, the key of the same vault on another device. A vault that has a key keeps it |
| Storage | With `-aws`, sets up an S3 bucket [as below](#aws). With `-store`, takes a [URL](#storage), and for an `s3://` URL saves the S3 settings of the `SESH_` variables with the vault. With neither, a new vault gets the folder `~/.sesh/VAULT/store`, which only this device can reach |

It tries the storage before the vault uses it, and refuses any that doesn't work, and a [public bucket](#public-buckets). To try it, it writes and reads an empty object there, `v1/check/<vault id>`; in a folder or bucket it also lists these.

Several vaults can share a store, for example a folder that you and a colleague use, so with `-store` it only says that another vault is there; a sesh server doesn't tell. If that one is yours, from another computer, copy its folder here instead, or neither computer sees the other's sessions.

Giving a vault other storage moves nothing. To keep everything, including working copies and sessions from other devices, copy what is in the old storage's `v1` folder into that of the new one right after `sesh init`, before anything is saved there, since the copy replaces newer saves. From the folder that a vault has by default, for example:

| To | Command |
| --- | --- |
| Another folder | `cp -R ~/.sesh/default/store/v1/. /mnt/disk/sesh/v1/` |
| S3 | `aws s3 cp --recursive ~/.sesh/default/store/v1 s3://my-bucket/default/v1` |
| A sesh server, on its machine | `cp -R ~/.sesh/default/store/v1/. DIR/objects/v1/`, where `DIR` is its `-dir` |

Then run `sesh sync`. It saves every conversation on this device to the new storage, and keeps what the copied saves have besides.

A vault is renamed with its folder: after `~/.sesh/default` is moved to `~/.sesh/old`, it is the vault `old`. If its storage was in that folder, tell it the new path with `sesh init -store file://$HOME/.sesh/old/store old`.

## Configuration

Everything is in `~/.sesh/`, or `$SESH_HOME`:

| File | Holds |
| --- | --- |
| `VAULT/config` | `key=value` settings: `store`, `redact`, and the S3 settings `aws_access_key_id`, `aws_secret_access_key`, `aws_session_token`, `aws_region`, `aws_account_id`, `aws_endpoint_url_s3` and `s3_path_style`. Each variable below overrides its setting |
| `VAULT/config.new` | What `sesh init -aws` set up and couldn't check yet; it goes on from there when you run it again |
| `VAULT/key` | The vault key |
| `VAULT/store/` | The vault's storage, if `sesh init` got neither `-aws` nor `-store` |
| `VAULT/cache/` | For each storage, this device's decrypted copy of the vault |
| `VAULT/scanned/` | For each session, named by a hash of its id, hashes of the content already scanned for secrets, and redacted copies of what held secrets; never a secret |
| `VAULT/tokens/` | Share tokens for sessions saved without a vault |
| `VAULT/bucket-checked.json` | When an AWS bucket last passed the [public access check](#public-buckets) |
| `state/` | For each vault's storage, what this device last saved of each session: when, the transcript's size, modification time and SHA-256, the names of its other files, a hash of its working copy, and whether that save has more than there is here; or why it failed |
| `hook-status.json` | The result of the last hook run |
| `pending/` | The history of a session restored in a cloud session, until the turn ends |
| `save.lock` | A lock: the saves of the plugin, `sesh save` and `sesh sync` take turns |
| `plugin/` | The plugin's sesh binary, if Claude Code gives the plugin no folder of its own |
| `server/` | What `sesh serve` stores without `-dir`: the objects, and hashes of the tokens they belong to |

| Environment variable | Effect |
| --- | --- |
| `SESH_VAULT` | The vault to use (default `default`) |
| `SESH_STORE` | Storage URL; overrides `store` |
| `SESH_KEY` | Vault key; overrides the vault's |
| `SESH_HOME` | Replaces `~/.sesh` |
| `SESH_BUDGET` | Size of a rendered history, in bytes (default 100000) |
| `SESH_REDACT` | `off` saves secrets as they are; overrides `redact` |
| `SESH_BIN` | The plugin uses this sesh binary |
| `SESH_VERSION` | The version the plugin installs: a release tag, downloaded, or any tag, branch or commit, built with `go install` (default: the plugin's release) |
| `SESH_RELEASES` | Where the plugin downloads releases from (default `https://github.com/bfulton/sesh/releases/download`) |
| `SESH_AWS_ACCESS_KEY_ID`, `SESH_AWS_SECRET_ACCESS_KEY` | S3 credentials; required for an `s3://` store |
| `SESH_AWS_SESSION_TOKEN` | Session token, for temporary S3 credentials |
| `SESH_AWS_REGION` | S3 region; required for AWS (default `auto` for a store with an endpoint) |
| `SESH_AWS_ACCOUNT_ID` | The AWS account that must own the bucket; sesh refuses a bucket of any other |
| `SESH_AWS_ENDPOINT_URL_S3` | S3 endpoint, for stores other than AWS such as R2 or MinIO |
| `SESH_S3_PATH_STYLE` | Any value turns on path-style S3 addressing, for stores that need it |

An `s3://` store uses these settings only, never the `AWS_` variables or the shared AWS config files that other AWS tools read, so the two can't mix. Only `sesh init -aws` uses those, to set the store up.

### AWS

`sesh init -aws BUCKET[/PREFIX] [VAULT]` sets up a vault's storage at `s3://BUCKET/PREFIX/VAULT`, with the AWS credentials and region other AWS tools use, such as `AWS_PROFILE` or `~/.aws/credentials`. It also takes that whole URL, as `sesh status` shows it: the name isn't added to a prefix that ends in it, or where the vault is already. The credentials need to create buckets and IAM users, and are used for nothing else. If the profile needs an MFA code, sesh asks for it.

1. If there is no bucket `BUCKET`, it creates one in `-region`, else the configured region, else `us-east-1`, and turns on all four of its Block Public Access settings. An existing bucket keeps its region. It must belong to the credentials' account, and must already block public access [as below](#public-buckets).
2. It refuses a place that already holds a vault with another key, such as the one you set up on another computer, and says how to use that vault here. The same goes for a vault right at `BUCKET/PREFIX`, whose name you may have left out.
3. It creates the IAM user `sesh-VAULT-HASH`, with a hash of the bucket and prefix, under the path `/sesh/`, unless it exists.
4. It gives the user one inline policy, `sesh`: `s3:GetObject` and `s3:PutObject` on `BUCKET/PREFIX/VAULT/v1/*`, `s3:ListBucket` on the bucket for keys under that prefix, and `s3:GetBucketPublicAccessBlock` on the bucket. sesh never deletes, so the user can't either.
5. It creates an access key for the user, unless the vault has one for this storage that is still active in IAM, and writes it to `config.new` with the storage, region and account.
6. It checks that the new key can list the vault's objects, write and read one, and read the bucket's Block Public Access settings, and waits up to 90 seconds for that, since IAM takes a few seconds to make a new key work. Then `config.new` becomes `config`. Until then the vault keeps the storage it has, also if the check fails or you stop it; run it again to go on with the same access key. The object, `v1/check/<vault id>`, is empty and stays: it also shows step 2 a vault that has no sessions yet.

Running it again resets the policy and keeps the access key. Each vault has its own user, so its access key can't reach the objects of another vault.

AWS allows a user two access keys, so set up more devices by copying the vault's folder; with `-aws` and `-key`, each device makes a key of its own.

In a bucket that is encrypted with a KMS key of your own, the key's policy must let the vault's user use `kms:GenerateDataKey` and `kms:Decrypt`. If it doesn't, `sesh init` says so and names the user.

The vault's user can overwrite objects, so someone with its access key could destroy what is saved, though not read it. S3 Versioning protects against that. Add a lifecycle rule that expires old versions: every save uploads the whole session again.

### Public buckets

sesh refuses an AWS bucket that could be public, at `sesh init` and again when a command opens the store, so a bucket made public later is caught. A pass is trusted for an hour (`VAULT/bucket-checked.json`), so the hook, which opens the store every turn, asks about once an hour; a refusal isn't remembered, so a fixed bucket passes at once. The bucket must have all four Block Public Access settings on (`BlockPublicAcls`, `IgnorePublicAcls`, `BlockPublicPolicy`, `RestrictPublicBuckets`), which together keep ACLs and bucket policies from granting public access; the refusal prints the `aws` command that turns them on. Objects are encrypted, but in a public bucket their names, sizes and times would show, and anyone could add or overwrite them. Credentials that can't read the settings are refused too, since the bucket can't be shown to be private.

With `aws_account_id` set, which `sesh init -aws` does, every request also names the account that must own the bucket, so sesh never reads or writes a bucket of the same name in another account.

These checks are for AWS. For a store with `aws_endpoint_url_s3`, such as R2 or MinIO, which has no Block Public Access, keeping the bucket private is up to you.

## Secrets

Before a save is encrypted, sesh replaces each secret it finds with a placeholder that names the rule that found it, such as `[REDACTED:github-pat]`. It finds secrets with the 222 default rules of [gitleaks](https://github.com/gitleaks/gitleaks) v8.30.1, which cover cloud, source-control, payment and AI provider keys, private keys, JWTs and generic `key = value` assignments, including inside base64, hex and percent encoding.

| Part of a save | Scanned |
| --- | --- |
| Transcript and subagent transcripts | Every JSON string, decoded: object keys, and values after their key. Base64 image and PDF data, which is compressed binary, is skipped. A line that isn't JSON, such as the end of a file still being written, is left out |
| Large tool outputs and memory files | As text, in UTF-8 or another encoding that extends ASCII, such as Latin-1. Binary files are skipped |
| Working copy | Lines the patches add. Lines a patch keeps or removes are in the base commit, which a restore needs anyway, and changing them would stop the patch from applying. Binary files are skipped, but not text that `.gitattributes` calls binary |

Text in UTF-16 or UTF-32, which some Windows programs write, isn't searched: a secret in such a file, or in what a command printed of it, is saved as it is.

The manifest records how many placeholders each file got. `sesh save` and the hook say how many; `sesh restore` names the working-copy files that hold placeholders, since those files are restored with the placeholders instead of the secrets.

A save also never keeps credentials in the remote URL it records: its user information, such as a token in `https://x-access-token:TOKEN@github.com/…`, and its query, whatever the setting.

Rules can match text that isn't a secret, such as a test fixture with a private key. To save everything as it is, set `redact=off` in `config` or `SESH_REDACT=off`.

The first save of a session scans all of it, at roughly 1 MB a second. `~/.sesh/VAULT/scanned/` remembers what was clean, and keeps redacted copies of what held secrets, so later saves scan only what changed. The plugin's save after a turn spends at most 3 minutes scanning, and `/sesh save` 2 minutes; a save out of time uploads nothing, keeps what it scanned, and the next save carries on.

## Storage

| URL | Store |
| --- | --- |
| `file:///path` | A folder, by its full path, with `%23` for a `#` and `%3F` for a `?`; on Windows, `file:///C:/path`. If this device saved there and it is now gone or empty, such as a disk that isn't mounted, sesh stops instead of starting again there, except in the vault's own folder |
| `s3://bucket/prefix` | An S3-compatible bucket |
| `https://host` | A sesh server. The vault key gives access, so it needs no other setting. sesh follows no redirects: give the address where the server itself answers |

`sesh init -aws` sets up a bucket on AWS. To use one you made yourself, or another S3-compatible store such as R2 or MinIO:

1. Set `SESH_AWS_ACCESS_KEY_ID` and `SESH_AWS_SECRET_ACCESS_KEY` to credentials that can read, write and list the objects under the prefix.
2. For AWS, set `SESH_AWS_REGION`. The credentials also need `s3:GetBucketPublicAccessBlock` on the bucket. For another store, set `SESH_AWS_ENDPOINT_URL_S3`, such as `https://ACCOUNT_ID.r2.cloudflarestorage.com`, and if it needs path-style addressing, as MinIO does by default, `SESH_S3_PATH_STYLE=1`.
3. Run `sesh init -store s3://BUCKET/PREFIX`. It saves these settings with the vault, so the variables are needed only once.

Objects are named, under an s3 store's prefix:

```
v1/s/<archive id>               one session's archive, sealed under its share token
v1/c/<vault id>/<entry id>      one catalog entry, sealed under the catalog key
v1/check/<vault id>             empty, written by sesh init to try the storage
```

A **catalog entry** is JSON: session id, source, title, working directory, repo, branch, start, last activity, save time, message count, transcript size, share token and host. It is sealed with AES-256-GCM, with its object name as associated data.

An **archive** is a 12-byte random nonce followed by the AES-256-GCM ciphertext of a gzipped tar:

```
manifest.json                   format version, source, session id, repo, branch, base commit,
                                save time, changed, deleted and left out paths, memory
                                files, the session folder's original path and files
transcript.jsonl                the native transcript, with secrets replaced and lines
                                that aren't JSON left out
worktree/patches/<path>.patch   one diff per changed path, against base, for up to 64 MB
                                of changes
memory/<path>                   the session's Claude Code project memory folder, if any
session/<path>                  the session folder's tool-results/ and subagents/, up to 64 MB
```

## Keys and tokens

The vault key is 128 random bits, written as 26 characters of lowercase Crockford base32 (`0-9a-z` without `i l o u`). Decoding ignores case and maps `i` and `l` to `1`, and `o` to `0`.

HKDF-SHA256 over the vault key derives:

| Output | Info string | Use |
| --- | --- | --- |
| Share token for a session | `sesh session v1:<session id>` | Opens that session's archive |
| Vault id (16 bytes, hex) | `sesh vault id v1` | Names the vault's catalog |
| Catalog key (32 bytes) | `sesh catalog key v1` | Seals catalog entries |
| Entry id (16 bytes, hex) | `sesh entry v1:<session id>` | Names a session's catalog entry |
| Server token (32 bytes, hex) | `sesh server access v1` | Bearer token for a sesh server |

HKDF over a share token derives its archive's encryption key (`sesh key v1`) and archive id (`sesh id v1`).

## Server access

| Name | Read | Write | List |
| --- | --- | --- | --- |
| `v1/s/<id>` | Anyone | The bearer that first wrote it | No one |
| `v1/c/<vault>/…` | The vault's owner; others get 404 | The vault's owner | The vault's owner, one vault at a time; others get an empty list |
| `v1/check/<vault>` | The vault's owner; others get 404 | The vault's owner | No one |

A vault's owner is the first bearer to write in it, which is when `sesh init` writes the last of these. Bearers are stored as SHA-256 hashes. sesh sends its token with every request but that for an archive, since a shared one can be on somebody else's server. Any client that can reach the server can store new objects, of up to 256 MB each.

## Plugin files

| File | Contents |
| --- | --- |
| `plugin/hooks/hooks.json` | The hooks that save the session after each turn, `Stop`, or `StopFailure` and `Interrupt` for a turn that an API error or you ended, and the `/sesh` command's `UserPromptExpansion` hook. All run `scripts/sesh hook`. Claude Code has the `Interrupt` hook since 2.1.335; before that, an interrupted turn is saved with the next one. When an API error ends `claude -p`, Claude Code can stop the hook before it has saved; `sesh sync` then saves the conversation |
| `plugin/skills/sesh/SKILL.md` | The `/sesh` command |
| `plugin/.mcp.json` | The MCP server |
| `plugin/scripts/sesh` | Runs `$SESH_BIN`, else the copy it installed, else installs one, once per `SESH_VERSION`: it downloads the release binary for this OS and CPU and checks it against the release's `SHA256SUMS`, and falls back to `go install`. It never runs a `sesh` from `PATH` |
| `.claude-plugin/marketplace.json` | Makes the repository a plugin marketplace |
