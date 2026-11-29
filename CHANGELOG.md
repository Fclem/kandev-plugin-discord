# Changelog

## [Unreleased]

### Added

- Scaffold from `kdlbs/kandev-plugin-template` (public plugin SDK 0.1.0).
- Settings schema: bot token, application ID, workspace → server bindings,
  operator and viewer roles, and channel lifecycle options.
- `connection.test` admin action: checks the bot token, the application ID
  match, the Message Content intent, server membership, and required
  permissions, and returns an invite URL.
- Settings card: workspace IDs, per-binding invite links, and a connection
  test.
- Discord setup guide in the README.
- Gateway bridge (bwmarrin/discordgo): intents `GUILDS | GUILD_MESSAGES |
  MESSAGE_CONTENT`, reconnect with backoff, stop on close codes 4004 and
  4010–4014 and on a REST 401, identify budget of 900 per 24 h.
- Guild provisioning: operator and viewer roles, `Kandev Tasks` and `Kandev
  Archive` categories with permission overwrites, `#kandev-status`, and guild
  slash commands registered only when they change.
- One channel per task: naming, topic with deep link, category rollover at
  50, rename debounce, archive or delete on close, reopen, retention,
  `capacity_blocked` at Discord's 500-channel limit, recreation after a
  manual delete; reconcile on connect and every five minutes.
- Kandev → Discord: agent messages after a cursor, opt-in user messages
  (own messages suppressed through `Message.Source`) and tool summaries,
  fence-aware chunking with a five-chunk cap, session status lines, and a
  pinned task card.
- Discord → Kandev: operator messages delivered with `Messages().Send` and
  ✅/🕒/⚠️/⛔ reactions, never twice; catch-up of messages sent while offline.
- `/status`, `/stop` (turn via `CancelTurn`, task via `StopTaskRun`), `/link`,
  `/approve`, `/deny`, permission and workflow-step buttons, and
  autocomplete. Approvals act as the linked Kandev user through
  human-response receipts; unlinked users get a deep link.
- `connection.status` admin action and the bridge state in the settings card.
- Design docs mirrored from kdlbs/kandev and re-planned for the merged Host
  contract (kdlbs/kandev#5438).
- Unit tests for the Discord REST client (against an `httptest` server),
  the Kandev SDK facade, the store, channels, prompts, commands, authz, the
  bridge, and the plugin actions, plus rendered settings card tests.
- `make coverage`: race-checked Go tests with cross-package coverage, an HTML
  report, a per-package summary, and UI coverage (lcov); it fails below
  `COVERAGE_MIN` (91%) total Go statement coverage.
- `Test` workflow: runs `make coverage` and the packaging script tests on
  pull requests and pushes to `main`, writes the coverage table to the job
  summary, and uploads the reports as an artifact. The `CI` workflow no
  longer runs the tests.

### Changed

- Builds against pluginsdk and `@kdlbs/plugin-sdk` 0.5.0 and requires Kandev
  0.104.0 (`min_kandev_version`); `.kandev-tooling-ref` points at the
  Kandev 0.104.0 commit.

### Fixed (adversarial review round 1)

- Rebinding a workspace to another server moves its tasks to new channels;
  the old server receives nothing more.
- Changing the operator role takes access away from the former role.
- A stale step-approval button can no longer approve a later step.
- Discord messages are delivered in order, after any missed ones.
- Recovery: provisioning before READY, channels deleted while offline,
  lost Host writes during channel creation, transient role-lookup errors,
  partly posted long messages, and failed card pins.
- Gateway: fatal close codes after READY stop the bridge; every IDENTIFY
  counts against the budget; a REST 401 stops the gateway at once.
- Interaction acknowledgements never wait behind bot traffic, and error
  messages never contain interaction tokens.
- A message with a very long code-fence opener can no longer hang a task.

### Fixed (adversarial review round 2)

- No task output reaches a channel before its permissions reflect the
  current operator and viewer roles.
- A closing channel waits until its final answer posted.
- An Approve button only approves the exact transition and prompt it shows.
- A message that failed live delivery is retried, in order, before later
  ones; a catch-up interrupted at reconnect finishes on the next pass.
- Deleted task categories are recreated; provisioning re-runs every pass
  and no longer races category rollover.
- A channel created before a lost save is reused even after a rename, and
  never one belonging to another task.
- A long message interrupted by a crash or a lost reply is not posted twice,
  and a replacement channel receives it whole.
- Approval prompts keep their buttons recorded until Discord confirms the
  edit.
- An invalid-session re-identify can no longer exceed the identify budget.
- `/status` and other command replies stay within Discord's 2000
  characters.
- The settings card rejects the same bindings the backend rejects.
- `#kandev-status` announces connection, outages, and provisioning failures.
- Messages from the first second of a new channel's backlog are mirrored.

### Fixed (adversarial review round 3)

- A channel adopted after a lost save, or a guild whose re-provisioning
  failed after a role change, never shows output to the former role.
- A live message whose route could not be read is retried from history
  before later messages.
- Long messages carry an enforced nonce per part, and creations are never
  resent blindly by the Discord library, so a retry cannot duplicate a
  message, channel, or role nor mistake an earlier identical line for it.
- A closing channel waits for running sessions to finish their answer (up
  to 30 minutes).
- An Approve button refreshes when the approval state changes, so an old
  button cannot approve a later visit to the same step.
- A task closed while its channel creation was unrecorded archives that
  channel; archived channels lose their prompt buttons even after a failed
  edit.
- `#kandev-status` no longer announces a reconnect while the gateway is
  still down.
- Messages split at a code fence never exceed 2000 characters.

### Fixed (adversarial review round 4)

- A post that starts after a role change is published can no longer reach
  the former role.
- The gateway never resumes a session Discord invalidated; a stalled
  handshake times out and a token halt interrupts it; an IDENTIFY is only
  sent with budget reserved (an unwritable counter refuses).
- Channels created for tasks that were archived or deleted before the
  creation was recorded are closed reliably.
- A lost channel-index write is repaired and its messages caught up.
- Buttons and commands in an archived channel change nothing.
- An answer still being written when a turn starts or ends mid-sync is not
  posted early; a first live message is not mistaken for missed history.
- The close of a task with a stuck session waits at most 30 minutes from
  the first attempt, whatever else changes on the task.
- Approving one visit of a step never clears the next visit's prompt.
- Cards and prompts are not duplicated by a retry after a lost reply.
- `#kandev-status` keeps gateway outages and provisioning failures apart.
- Code blocks are never split across their delimiter line.

### Fixed (adversarial review round 5)

- A deleted task's channel is closed even when its index write failed.
- A gateway handshake that discordgo wedges (op 7 before READY), or that
  is aborted during gateway discovery, no longer blocks reconnecting.
- A reset bot token detected during gateway discovery stops the gateway
  with the token-rejected state instead of retrying forever.
- A card or status line retried after a lost reply is neither stale nor
  duplicated.

### Fixed (adversarial review round 6)

- A partly posted batch of status lines is not reposted on retry.
- A failed channel creation of a deleted task stops being retried.

### Fixed (adversarial review round 7)

- A message posted while provisioning is pending is caught up afterwards.
- A status line is not reposted when another session's line joins its retry.
- A channel the bot lost access to is marked failed and reported once in
  `#kandev-status`, instead of being retried every minute.

### Fixed (adversarial review round 8)

- A channel the bot lost access to is retried at every reconcile once the
  server is reachable again (for example after re-inviting the bot), and
  is archived if its task closed meanwhile; the recovery is announced.
- Losing Read Message History marks the channel failed instead of retrying
  every minute.
- Installing the gateway log observer no longer races a handshake that is
  still finishing in the background (found while verifying this round).

### Fixed (adversarial review round 9)

- Messages posted in a channel while the bot had no access are delivered
  once access returns, before later ones.
- Losing access in the middle of a catch-up no longer delivers messages
  twice.
- A recreated channel is not announced as recovered, and its own outages
  are announced.

### Fixed (adversarial review round 10)

- Access recovered while an agent is working is announced, so a later
  outage is announced too.
- Pending prompts get live buttons again when a channel is reopened soon
  after being archived.

### Fixed (adversarial review round 11)

- An invalid session (op 9) no longer makes the bridge re-identify in a
  tight loop that spends the whole daily identify budget: it reconnects
  with growing backoff, at most one IDENTIFY per 6 s.
- Settings that cannot be read at startup are retried, and the settings
  card says so instead of showing the previous process's state.
- A non-operator's message found by catch-up after the delivery window
  gets ⛔, not an invitation to send it again.

### Fixed (adversarial review round 13)

- Changing `archive_retention_days` applies to channels archived before the
  change: `0` keeps them, and a lower value deletes old archives sooner.
- A channel the plugin deleted by policy is recreated without a note
  claiming it was deleted in Discord.

### Fixed (adversarial review round 14)

- `archive_retention_days` above 36500 (and
  `inbound_catchup_max_age_minutes` above 525600) are rejected as invalid
  settings: a huge "keep forever" value overflowed the deletion date into
  the past and deleted every archived channel.
- A subtask channel's topic is left alone when its parent task cannot be
  read, instead of being rewritten without "subtask of".

### Fixed (adversarial review round 16)

- A Discord message already queued when a workspace's provisioning failed
  is delivered once provisioning succeeds, instead of being skipped.
- A "Kandev Tasks 2" (or archive) category whose record could not be
  saved is adopted by name instead of being forgotten and created twice;
  only categories the plugin created (they carry the bot's overwrite) are
  adopted, never an admin's own "Kandev Archive 2025".
- When posting succeeded but saving the record of the post failed, the
  task is re-synced within a minute, so the card or prompt is not posted
  twice.

### Fixed (adversarial review round 18)

- A resolved prompt keeps its request text when Discord could not be read
  (the resolution is retried instead), and a retried resolution no longer
  appends a second outcome line.

### Fixed (adversarial review round 19)

- Agent or step text containing a zero-width space can no longer leave a
  prompt with live buttons after it was answered.
- A step prompt that was already resolved is replaced by a new prompt when
  the same step awaits approval again, instead of getting its button back.

### Fixed (adversarial review round 20)

- A step that awaits approval again a few minutes after its prompt was
  resolved gets a new prompt with a live Approve button, instead of the
  resolved one Discord returned for the repeated post.

### Fixed (adversarial review round 22)

- Viewers can no longer write in threads of task channels, and nobody can
  write in threads of archived channels or `#kandev-status`; thread creation
  is denied in task channels too, since thread messages never reach Kandev.
  The bot now needs Create Public Threads, Create Private Threads, and Send
  Messages in Threads (to deny them); the invite link includes them, and
  existing task channels rewrite their permissions.
- The settings page and README say that extra operator user IDs grant
  authority in every bound server but no channel access.
- The release workflow no longer leaves a push-capable token on disk while
  dependencies, tests, and packaging tools run; only the push uses it.

### Fixed (adversarial review round 23)

- The release workflow runs builds, tests, and packaging tools only in jobs
  with a read-only token. Two separate jobs hold write access and run no
  repository or third-party code: one commits and tags a checked metadata
  snapshot, the other uploads the verified package.

### Fixed (adversarial review round 24)

- The release push job writes the version bump and changelog itself, from
  the validated commit, with `scripts/release-metadata.sh` (also used by the
  checks); nothing a build or test produced is committed any more.
- `main` and the release tag are pushed atomically, so a failed tag push
  can no longer leave an untagged release commit.

### Fixed (adversarial review round 25)

- The release push job checks out `main` and refuses to run unless it is
  the commit the checks validated, instead of checking out a commit named
  by the job that ran third-party code.

### Fixed (adversarial review round 26)

- The release publish job names the release and its files from the pushed
  tag, never from the verification job's outputs, and never replaces the
  files of an existing release.
- The release push job computes the next version itself
  (`scripts/next-version.sh`, also used by the checks) and only accepts the
  validation job's version when it matches.

### Fixed (adversarial review round 27)

- Channel names are lowercase even for titles with characters such as ™,
  so a channel whose creation reply was lost is adopted instead of
  duplicated.

### Fixed (adversarial review round 29)

- After the bot is removed from a server and invited back, its slash
  commands are registered again and messages posted meanwhile are caught
  up. The settings card keeps saying the bot is not in the server (with an
  invite link) until it is back.
- A task whose channel could not be created (missing permissions, bot not
  in the server) gets its channel once provisioning works again, without a
  restart, and `#kandev-status` says why it failed.
- Messages in a task channel posted while the bot could not see it are
  caught up when the channel's permissions change.
- A message to a task that was never started says to start it in Kandev,
  not that the task no longer exists.

### Fixed (adversarial review round 30)

- A task channel the bot can no longer see (its view was removed) is
  treated as lost access instead of deleted: no duplicate channel, no false
  "deleted in Discord" note, and the channel resumes and catches up when
  the view returns. Discord now omits such channels from the server's
  channel list; a hidden `#kandev-status` or category is kept too.
- A removal from the server during a provisioning pass keeps the
  workspace paused, and the messages posted meanwhile are caught up after
  the re-invite.

### Fixed (adversarial review round 31)

- When Discord refuses a channel because its category is full (it counts
  channels the bot cannot see), the plugin uses the next category or opens
  a new one instead of retrying the full category forever.

### Fixed (adversarial review round 32)

- A category Discord refused as full is skipped by later channels for an
  hour (or until it lists fewer channels), and any number of full
  categories still leaves room to open a new one.
- At Discord's 500-channel server limit, a closed task's channel is made
  read-only where it is, with a note, instead of staying writable; a
  reopen that cannot find room says so once.

### Fixed (adversarial review round 33)

- A channel archived in place at the server limit moves to the archive
  category once there is room.
- Archiving or reopening a channel that already sits in the right kind of
  category only changes its permissions, so it works even at the server
  limit.

### Fixed (adversarial review round 34)

- The "archived in place" mark is dropped with its channel, so a task
  that is deleted, reopened, and closed again at the server limit still
  gets its new channel made read-only.

### Fixed (adversarial review round 35)

- If saving the record after an archive or reopen fails and the task flips
  back before the next sync, the channel is put back where and how the
  task's state requires (it no longer stays read-only for an open task or
  writable for a closed one).
- Each reopen or creation blocked at the server limit is noted, even after
  an earlier blocked attempt for the same task.

### Fixed (adversarial review round 36)

- A role change reaches channels held where they are at the server limit
  (archived in place, or a reopen that cannot find room).
- `#kandev-status` again announces when the bot regains access to a
  channel.
- A channel that cannot be moved at the server limit, or that the bot can
  no longer see, no longer triggers a category request every minute.

### Fixed (adversarial review round 37)

- Reopening a task whose archived channel the bot can no longer reach is
  handled as lost access: one note, and the reopen is retried every five
  minutes instead of on every task event.

### Fixed (adversarial review round 38)

- After a reopen blocked by lost access, the recovery is announced, a
  channel reached again while the task was closed reopens right away, and
  a second outage gets its own note.
- Messages posted in an archived channel (by administrators, or racing the
  close) are no longer delivered to the task when it reopens, nor answered
  as missed while the bridge was offline.

### Fixed (adversarial review round 39)

- After a reopen, messages are no longer skipped when the Kandev host's
  clock runs ahead of Discord's, or when a reopen is retried after a failed
  save.

### Fixed (adversarial review round 40)

- A reopen refused by Discord (lost access or missing permissions) no
  longer makes the later successful reopen deliver messages posted while
  the channel was archived.

### Fixed (adversarial review round 41)

- A close retried after an uncertain archive, whose save is then lost, no
  longer leaves the reopened task's channel read-only in the archive.
- Messages posted after a reopen that went unrecorded are no longer
  skipped when a later retry is refused.

### Fixed (adversarial review round 42)

- A task reopened while its close was held up after a lost archive save no
  longer keeps its channel in the archive category.
