# Mattermost Bot Monitors

A Mattermost server plugin that mirrors messages sent by bots to one configured account into public team channels. Current and newly joined team members receive access automatically, and newly created bots receive their own monitor channels.

The plugin uses Mattermost's server API. It has no webapp bundle and requires no modifications to Mattermost core. Administrators choose the server URL, destination team, and source account before enabling it. There are no built in production addresses, accounts, credentials, or deployment targets.

## Features

- Creates a public channel for every active bot, including bots without a direct conversation yet.
- Automatically joins every active human member of the selected team to the monitor channels, including guests admitted to that team.
- Mirrors bot messages addressed to the selected account and synchronizes edits, files, and deletion notices.
- Preserves bot thread relationships when the thread root is also eligible for mirroring.
- Supports importing available historical messages through an explicit setting.
- Optionally reuses a specified public channel for the `github` bot.
- Persists event queues, channel mappings, message mappings, and progress in Mattermost's database.
- Recovers interrupted creates and retries failed work without advancing past unprocessed history.

## Sharing scope

Enabling this plugin deliberately makes eligible bot messages readable to the configured team. It does not redact message text. Confirm that the source account receives content suitable for all of those members, including guests.

Only bot authored messages in a direct conversation with the configured account are eligible. Human replies, group conversations, and conversations with other users are excluded. Writing in a monitor does not send a reply back to the bot.

Copied posts retain the bot author and receive new post IDs and creation timestamps. Display fields in attachments and string cards are copied. Interactive actions and private action contexts are omitted. Files use separate Mattermost file records attached to the shared copy. Empty control messages without display content are skipped, and custom post types become ordinary posts.

A source deletion replaces the copied text and attachments with a deletion notice while retaining discussion in the monitor. Previously deleted history is not recovered. If an administrator deletes a shared copy, the plugin does not recreate it.

Membership is maintained continuously. Leaving a monitor while remaining an active member of the team results in being added again. Normal Mattermost invitations still control admission to the team.

## Requirements

| Component | Requirement |
| --- | --- |
| Mattermost | Server version `12.1.1` or newer; later versions need compatibility testing |
| Deployment | One Mattermost application instance |
| Plugin target | Linux on AMD64 |
| Go | `1.27.5` or newer |
| Build tools | Python 3 and a C compiler for Go race detection |
| SDK | Mattermost public SDK `v0.6.1`, pinned in the module files |

The worker has no cluster leader election. Running it on multiple Mattermost application instances requires additional coordination. The package currently contains only a Linux AMD64 executable.

## Build

```sh
git clone https://github.com/thehalvo/mattermost-bot-monitors.git
cd mattermost-bot-monitors
python3 scripts/build.py
```

The build runs the Go tests with race detection, runs `go vet`, and compiles a static Linux executable. It produces a deterministic plugin archive and SHA256 sidecar under `dist`:

```text
dist/io.github.thehalvo.botmonitors-0.1.0.tar.gz
dist/io.github.thehalvo.botmonitors-0.1.0.tar.gz.sha256
```

The package includes its manifest, executable, and MIT license. The official Mattermost checkout and Node.js are not build requirements. Dependencies are resolved through `go.mod` and `go.sum`.

The script uses `MATTERMOST_GO` or Go from `PATH`. An explicit executable can also be supplied:

```sh
python3 scripts/build.py --go /path/to/go
```

## Install and configure

Build the archive locally, then use an authorized Mattermost system administrator account to upload it through **System Console > Plugins > Plugin Management**. Local plugin uploads must be permitted by the server's plugin policy. Keep the plugin disabled while configuring it.

Open **System Console > Plugins > Bot Monitors**, enter the settings below, and save. Then enable the plugin from Plugin Management. Enabling with missing or invalid required settings fails before the worker starts or any messages are copied. These steps use Mattermost's standard [plugin management controls](https://docs.mattermost.com/administration-guide/configure/manage-plugins).

| Setting | Default | Purpose |
| --- | --- | --- |
| `SiteURL` | Empty, required | Must exactly match the Mattermost server URL after trimming whitespace and trailing slashes |
| `TeamName` | Empty, required | URL name of the team whose members receive monitor access |
| `TargetUsername` | Empty, required | Username of the account receiving the bot messages to share |
| `GitHubChannel` | Empty, optional | Public channel name to reuse for the `github` bot |
| `IncludeHistory` | `false` | Enable before first activation to import available past messages |

For example, a test server might use `https://chat.example.com`, team `workspace`, and source account `recipient`. The source account must be an active human member of that team. The server URL must use HTTP or HTTPS and cannot contain credentials, a query, or a fragment.

With `IncludeHistory` disabled, only source messages created at or after first activation are eligible. Enabling it on a fresh installation sets the starting point to all available history. The selected scope and starting point are persisted on first activation and cannot be changed by editing settings later. A different source account, team, or historical starting point requires a deliberate migration.

With `GitHubChannel` empty, the `github` bot receives a normal new monitor. When supplied, the named public channel is reused or created if absent. Other unrelated existing channels are never adopted merely because their name matches.

The plugin ID is `io.github.thehalvo.botmonitors`. Installed configuration and persistent data belong to this ID. Renaming it creates a separate plugin namespace and can lead to a second set of channels and copies if both plugins are enabled for the same scope.

## Architecture

### Reconciliation

A single worker runs inside the plugin. User creation, login, team joining, and message hooks wake it. A 300 millisecond delay coalesces events, and a timer also wakes it every 15 seconds. That interval is a retry and discovery interval, not a delivery deadline during a large import or an error.

Each pass discovers bots, resolves their destination channels, adds missing team members, processes queued changes, and polls source conversations for missed changes. New channels normally use `bot-{username}-monitor`; names are normalized and truncated. If an unrelated channel already uses a name, the plugin adds a bot ID suffix. Deactivated bots keep an existing monitor, but do not receive a new one.

### Message delivery

1. Hooks verify the bot author and direct conversation, then save a pending event.
2. The worker reads the current source post and creates or updates the shared copy.
3. Content fingerprints avoid unnecessary writes. Source properties on shared posts prevent mirror loops.
4. Event completion compares the saved event with the one processed, retaining a newer edit that arrived concurrently.
5. Per conversation cursors poll changes with a one second overlap. Reaching the API's 1,000 row change limit triggers a paginated history audit before the cursor advances.

Creation intent is persisted before creating a channel or shared post. If creation succeeds but saving the resulting mapping fails, the next pass can recover the existing object. Keep that state with the Mattermost database when backing up or upgrading.

### Persistent state

The plugin uses Mattermost's plugin key value store. No separate database or queue service is required.

| Key | Contents |
| --- | --- |
| `binding` | Site settings, team ID, source account ID, and history cutoff |
| `bot_{botID}` | Destination channel ID |
| `createbot_{botID}` | Channel creation intent |
| `cursor_{channelID}` | Successfully processed source change window |
| `pending_{postID}` | Pending event and unique nonce |
| `post_{postID}` | Source and copy IDs, file mappings, creation intent, and fingerprint |

Copied posts carry `bot_monitor_source` and `bot_monitor_revision` properties. The administrator status response provides the authoritative bot to channel mapping. Channel properties are not used as durable ownership metadata.

## Development and tests

```sh
go test -race ./...
go vet ./...
python3 scripts/build.py
```

Tests use an in memory Mattermost API and do not log into a server, read credentials, create remote accounts, or open a browser. They cover configuration validation, missing settings, sharing scope, optional channel reuse, memberships, history, attachments, threads, deletions, duplicate recovery, queued edit races, pagination overflow, failed cursors, administrator status access, and RPC serialization.

Before a release, also test the package on an isolated Mattermost server with synthetic data. Configure the source account and team, create a bot, and verify message delivery, ordinary member visibility, attachment access, edits, deletion notices, and behavior after a plugin restart. Verify that human replies and unrelated direct conversations remain outside the sharing scope. This repository does not include production deployment scripts or account deletion helpers.

| File | Responsibility |
| --- | --- |
| [plugin.json](plugin.json) | Identity, version, target executable, and settings schema |
| [server/plugin.go](server/plugin.go) | Configuration validation, activation, hooks, worker lifecycle, and health |
| [server/engine.go](server/engine.go) | Scope binding, bot discovery, channels, membership, and history |
| [server/queue.go](server/queue.go) | Persistent events and conditional completion |
| [server/mirror.go](server/mirror.go) | Content filtering, files, threads, edits, deletion notices, and recovery |
| [server/engine_test.go](server/engine_test.go) | Behavior and recovery tests |
| [server/configuration_test.go](server/configuration_test.go) | Explicit configuration and channel reuse tests |
| [scripts/build.py](scripts/build.py) | Validation, compilation, archive generation, and checksums |

Preserve the immutable scope, source filters, and durable mappings when modifying the plugin. Property values crossing plugin RPC must use supported types such as `[]any` and `map[string]any`. Attachment edits must call `UpdatePostWithOptions` with the original bot as `FileCreatorID`, then verify the returned file IDs before marking the revision complete.

## Health and troubleshooting

An authenticated Mattermost system administrator with permission to manage the system can request:

```text
GET /plugins/io.github.thehalvo.botmonitors/status
```

The endpoint returns `403` to other callers, `503` before the first success or after a reconciliation error, and `503` when the last success is more than two minutes old. Otherwise it returns `200`.

The JSON response contains `version`, `ready`, `phase`, `last_success`, `error` when present, `bot_count`, `member_count`, `channel_ids`, `monitors`, and `history_cutoff`. Timestamps use milliseconds since the Unix epoch. Counts describe the last completed successful pass; the phase can describe work in progress.

| Symptom | Check |
| --- | --- |
| Activation fails | Confirm required settings, matching server URL, source account activity, and source team membership |
| A new member has no monitors | Confirm active membership in the configured team and inspect the next reconciliation result |
| A message is missing | Check bot authorship, direct conversation participants, the history cutoff, and the current health error |
| Attachment updates fail | Check file access and preserve the explicit file owner in `UpdatePostWithOptions` |
| A channel is archived or private | Restore its active public state or disable the plugin before retiring that monitor |
| Configuration changes are rejected | Restore the original scope; do not erase mappings to bypass the binding |

Mattermost service logs identify this plugin by `io.github.thehalvo.botmonitors`. API error diagnostics use operation names and error identifiers instead of copying source message bodies. Remove credentials and private content from any diagnostic material before sharing it.

## Updates, recovery, and removal

For a plugin update, bump `version` in `plugin.json`, run the build checks, and upload the resulting package using the existing plugin ID. Review the settings and health result after enabling it. Back up the Mattermost database, uploaded files, configuration, and installed plugin together; the executable alone cannot restore channel and message mappings.

Disable the plugin through Plugin Management to stop automation. Disabling retains its existing channels, copied posts, and database state. It does not reverse sharing that already occurred. A later activation with the same configuration resumes from the saved state.

Core package updates do not overwrite this source repository. The manifest specifies a minimum Mattermost version, not an exact runtime version guard. Test candidate core releases in isolation, especially hooks, post and file APIs, membership APIs, and plugin state persistence, before relying on continued compatibility.

## Contributing

Open an issue with the plugin version, Mattermost version, relevant settings with private values removed, a minimal reproduction using synthetic data, and redacted diagnostics. Keep changes focused and include regression coverage for behavior changes. Run the tests, vet, and build before submitting a pull request.

## License

The repository's source is available under the [MIT License](LICENSE). Dependencies retain their own licenses. Review their notices when redistributing compiled binaries.
