# Sesh

Sesh keeps a private copy of every AI agent session you have, so you can pick any of them up anywhere and search across all of them.

- **Keep.** Every Claude Code session is saved as you work: the conversation, and the uncommitted changes in your repo. Everything is encrypted on your device; storage only ever holds ciphertext.
- **Continue.** Carry on any session somewhere else: another account, another machine, a cloud session. It comes back with its full history and its unfinished work.
- **Remember.** Search across all your sessions, and let any session pull context from the others ("what did we decide about the token format?").

## Install

In Claude Code on your computer:

```
/plugin install sesh --marketplace bfulton/sesh
```

The plugin saves each session as you work, adds the `/sesh` command, and lets Claude search your sessions. It runs on macOS, Linux and WSL, with git 2.25 or later. On first use it downloads the `sesh` binary for your system from the release it pins, and checks it against the release's checksums; if that fails, it builds sesh with Go 1.26.12 or later. To make it use a binary you installed or built yourself, set `SESH_BIN` to its path: it doesn't look on your `PATH`, since other tools share the name.

Setting up needs the `sesh` command in your terminal, which the plugin doesn't install. Build it with Go:

```
go install github.com/bfulton/sesh/cmd/sesh@latest
```

That puts `sesh` in `~/go/bin`. Add that folder to your `PATH`, or use the full path.

Or download the binary for your system from [the releases](https://github.com/bfulton/sesh/releases), here for a Mac with Apple silicon, and move it to a folder on your `PATH`:

```
curl -fLo sesh https://github.com/bfulton/sesh/releases/latest/download/sesh_darwin_arm64
chmod +x sesh
```

On Windows without WSL the plugin doesn't run, but the `sesh` command does.

## Set up

1. Create your vault and its storage in S3, with the AWS credentials you already use, such as an `AWS_PROFILE`:

   ```
   sesh init -aws my-bucket
   ```

   This makes the bucket if there is none, and an IAM user that can read and write the vault's prefix, `s3://my-bucket/default`, and nothing else. Its access key goes in `~/.sesh/default/config`. For another S3-compatible store, a sesh server or a folder instead, see [the storage reference](docs/reference.md#storage).

   The command prints your **vault key**, a 26-character string that is the only way to read your sessions. Keep it like a password.

2. On each other computer, install sesh and copy the folder `~/.sesh/default` to the same place. If that computer has a vault there already, move its folder away first: its key is the only way to read what that vault saved.

3. For Claude Code on the web:

   1. Add the plugin to your claude.ai account: at [claude.ai/customize/plugins](https://claude.ai/customize/plugins), choose **Add > Add marketplace**, enter `bfulton/sesh`, then add sesh from it.
   2. Run `sesh env` in your terminal, and set the variables it prints in [your cloud environment's settings](https://code.claude.com/docs/en/cloud-environments#set-environment-variables). Anyone who uses that environment can read them.
   3. If your storage isn't AWS or R2, add its host to the environment's allowed domains. For another S3-compatible store that is `BUCKET.HOST`, or `HOST` alone with path-style addressing.

   Sessions you start after that are saved. `/sesh status` in one shows whether its last save worked.

4. Optional: on a computer without the plugin, let Claude Code search your sessions:

   ```
   claude mcp add -s user sesh -- ~/go/bin/sesh mcp
   ```

To keep separate vaults, such as one for work, name them: `sesh init -aws my-bucket work` sets up `~/.sesh/work` and `s3://my-bucket/work`. To use that vault, set `SESH_VAULT=work` where you run sesh or start Claude Code. `sesh env work` prints its variables for a cloud environment.

## Use sesh

With the plugin, each session is saved after every turn, with the changes in its repo that aren't committed or pushed. To save the conversations it missed, such as those from before you installed it, run `sesh sync`; on a computer without the plugin, `sesh watch` keeps syncing. Both save every session on the computer, whichever project it's from, to one vault.

To continue a session in a terminal:

1. In the folder to continue it in, run:

   ```
   sesh restore SESSION
   ```

   `SESSION` is a session id, a phrase from its title, or a share token. Sesh restores the work that you hadn't committed or pushed, on a new branch, and prints a `claude --resume` command. The work comes back only in a clone of its repository that has, or can fetch, the pushed commit it is based on, so push a new project at least once.

2. Run the printed command. The session continues with its real turns.

Inside a Claude Code session, run `/sesh restore SESSION` instead. In a cloud session the conversation loads into the current session, and Claude says where it stopped. A cloud session that goes on in a new container starts from a fresh clone; restore the session itself there to bring back its uncommitted work. `/sesh` also runs `status`, `list`, `search` and `save`; see [the reference](docs/reference.md#the-sesh-command).

To find something from a past session, run `sesh search WORDS`, or ask an agent that has the sesh MCP server.

For every command, see [the reference](docs/reference.md#commands).

## Share a session

Every session has a **share token**. In the session, `/sesh save` prints it; for an earlier session on this computer, `sesh save -session ID` does, with the whole id, which `sesh show` prints. Anyone with the token and access to your storage can restore that session, but no other. With a sesh server, they need no access of their own, only its address: `SESH_STORE=https://HOST sesh restore TOKEN`.

Treat the token like a password for that session. It opens the conversation, the changes that weren't committed or pushed, and the notes Claude keeps on the project in its memory folder, which other sessions wrote too. It goes on opening the session as you continue it, and you can't take it back.

Before saving, sesh replaces the secrets it recognizes, such as API keys, tokens and private keys, with placeholders; see [Secrets](docs/reference.md#secrets). It can't recognize every secret.

## Run a sesh server

If you don't have a bucket, `sesh serve` provides storage that only ever sees ciphertext. Run it behind TLS, and set up your vault with `sesh init -store https://HOST`. Anyone who can reach it can store objects on it, so limit who can, or watch its disk. For its access rules, see [the reference](docs/reference.md#server-access).

## Develop

Build and test:

```
go build ./...
go test ./...
```

CI also checks formatting, runs `go vet` and the race detector on Linux and macOS, builds for Linux, macOS and Windows, and runs `shellcheck` on the plugin launcher; see [the workflow](.github/workflows/ci.yml).

To try a change in Claude Code, build sesh and point the plugin at it with `SESH_BIN`, or load the plugin from your checkout with `claude --plugin-dir plugin`.

## Learn more

- [Reference](docs/reference.md): commands, settings and formats.
- [Design](docs/design.md): how sesh works and why.
- [Contributing](CONTRIBUTING.md), [changelog](CHANGELOG.md) and [security policy](SECURITY.md).

## License

MIT
