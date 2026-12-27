# Built-in chat agent

How to let people ask questions about the data in Slack or Telegram, with
`curral serve --agent agent.yaml`: what the agent is, how to configure it, how
people are mapped to identities, how to set up each chat service, and how to
run it.

## Enable with curral.yaml

Generate the [standalone profile](settings.md#first-local-query) and edit
the existing `addons` block. Enable documents if the agent should search
your semantic layer. Each file is relative to `curral.yaml`.

```yaml
addons:
  documents:
    enabled: true
    config: addons/documents.yaml
  agent:
    enabled: true
    config: addons/agent.yaml
```

Use the [agent template](../examples/init/standalone/addons/agent.yaml)
and [agent schema](../schemas/agent.schema.json). Keep model, channel and
session settings in `addons/agent.yaml`. The agent file retains its existing
snake_case field names and resolves its own relative paths. It has no
service version or mode header. The [documents file](documents.md) controls
the semantic store, scope and validation.

1. Use the agent image or a binary built with `-tags agent`. Install Pi
   and provide its model credentials as described under [requirements](#requirements).
2. Replace the example channel IDs, supply channel tokens through the
   environment and map each person to a subject. Grant the subject a role
   under `identities` in `users.yaml`. An existing Basic login with the
   same display name does not grant a role to a chat subject.
3. Keep `docs_write: false` until you have tested author permissions,
   human approval and the document write policy. Put `session_dir` on
   private durable storage and set a retention period.
4. Run `curral doctor --config curral.yaml` as the service identity. Look
   for missing roles, unavailable chart files and provider warnings.
   This cannot verify external credentials or deliver a chat message.
5. Start `curral serve --config curral.yaml`. Send a harmless question
   from a mapped test account and confirm the identity in the audit log.

A disabled agent reference leaves the file unread. Remove any legacy
`--agent` or `CURRAL_AGENT` override when turning it off. Restart to change
the reference or switch. See [reload behavior](#reload-and-restart) for
changes inside the agent file. The [gateway agent workload](sql-workloads.md)
is a reservation for SQL clients authenticated at the gateway. Enabling
it does not launch this built-in chat service.

## What it is

The built-in agent is a data analyst that answers in a chat. A person writes
to the bot in a direct message, or mentions it in a shared channel or group;
the agent reads the semantic documents, inspects the schema, runs SQL and
answers in the same conversation, with a chart when a picture helps. Every
query runs **as that person**: their policy decisions, row filters, masks,
limits and audit trail, exactly as if they had queried curral themselves.

Use it when the people asking questions should not need a client, an account
setup or an AI tool of their own: they already have Slack or Telegram, and
the operator maps them to identities in one file. Use
[your own agent](agents.md) (Claude Code, Codex, an MCP client) when the
person already works with one, needs files or tools beyond curral, or should
hold their own credential.

The agent is off unless `--agent` (or `CURRAL_AGENT`) names a file.

**The agent is a build-time option.** The default binary, the default image
(`lucasapassos/curral:vX.Y.Z`, `latest`) and the release downloads do not
contain it: none of its code, nor the WebSocket library Slack needs, is
linked, so they pay nothing for it. There, `curral serve --agent ...` and
`curral check --agent ...` (or `CURRAL_AGENT`) stop at startup with
`--agent: this build of curral does not include the built-in chat agent; use
the -agent image ... or a binary built with -tags agent`, and an agent token
is just an invalid credential. `curral version` tells the two apart: it ends
in `agent true)` or `agent false)`. To get the agent, use the
[`-agent` image](#container-image) or build curral with the `agent` tag:

```sh
CGO_ENABLED=1 go build -tags "duckdb_arrow agent" -o bin/curral ./cmd/curral
```

## How it works

```
Slack (Socket Mode) ─┐                         ┌─ pi --mode rpc   (one per conversation)
Telegram (polling) ──┴─ curral: session manager ┤        │ MCP + chart tool
                        (mapping, proposals)    └────────▼
                                               127.0.0.1:<random port>
                                               conversation token → the person, actor "agent", read-only
```

- **Only outgoing connections.** Slack is reached over Socket Mode and
  Telegram by long polling `getUpdates`; neither needs a public URL, a
  webhook or an inbound port.
- **One [Pi](https://pi.dev) process per conversation**, started on the first
  message (`pi --mode rpc`) and stopped after `idle_timeout`. Pi runs with
  its built-in tools, discovered extensions, skills, prompt templates and
  context files turned off: its only tools are curral's MCP tools and, when
  configured, the chart tool. Every Pi process runs in `/` as its working
  directory, with the conversation's directory under `session_dir` passed
  as `--session-dir`: Pi writes its working directory into the system
  prompt it sends the model provider, which thus sees `/` and no path of
  the server.
- **A loopback listener.** With `--agent`, curral opens a second listener on
  `127.0.0.1` at a random port. It serves the usual API (`POST /mcp` whether
  or not `--mcp` is set, `/v1/query`, `/v1/schema`, `/v1/docs`, ...) and
  `POST /agent/chart`, and accepts **only** conversation tokens. The public
  listener refuses those tokens.
- **An ephemeral token per conversation.** 256 random bits, kept in memory
  only (as a SHA-256), revoked when the conversation's process stops and
  void after a restart. Pi receives it in its environment
  (`CURRAL_AGENT_TOKEN`), not in a file.
- **A delegated identity.** A request with the token runs as the person's
  subject, with the roles the users file's `identities:` give that subject,
  the actor `agent` and the execution context
  `{"subject": ..., "kind": "user", "channel": "slack" | "telegram", "direct": true | false}`,
  where `direct` is true in a Slack direct message or a Telegram private
  chat and false in a shared channel or group. Being delegated, it is
  read-only (`SELECT`) whatever the policy says.

## Requirements

- **curral built with the agent**: the `-agent` [image](#container-image), or
  a binary built with `-tags agent` (see [above](#what-it-is)).
- **Pi.** curral's use of Pi's RPC mode was checked against Pi 1.10.0
  (`@earendil-works/pi-coding-agent` on npm). The version is pinned in
  [`agent/pi/package.json`](../agent/pi/package.json) and its whole
  dependency tree, with integrity hashes, in `agent/pi/package-lock.json`;
  the `-agent` image installs exactly that. Pi runs on Node; the image uses
  Node 24.24.0 (`NODE_VERSION` in the `Dockerfile`). Outside the image,
  install the same locked tree from a checkout of the repository and put its
  `pi` on `PATH` (or set `pi_bin` to it):

  ```sh
  cd agent/pi && npm ci --omit=dev --ignore-scripts
  export PATH="$PWD/node_modules/.bin:$PATH"
  pi --version
  ```

  Dependabot opens weekly pull requests for Pi (`agent/pi`) and for the
  chart extension's dependencies (`agent/extension`).

- **The chart extension** (optional), from [`agent/extension`](../agent/extension):

  ```sh
  cd agent/extension && npm ci --omit=dev --ignore-scripts
  ```

  and `chart_extension: <path>/agent/extension/index.ts` in the agent file.
  Without it, the agent works without charts and logs a warning.
- **A model provider key** in curral's environment, in the variable Pi reads
  for the configured provider (`ANTHROPIC_API_KEY` for `anthropic`,
  `OPENAI_API_KEY` for `openai`, `GEMINI_API_KEY` for `google`,
  `OPENROUTER_API_KEY` for `openrouter`, the `AWS_*` variables for
  `amazon-bedrock`, ...). The provider is `provider` when set, else the part
  of `model` before the first `/`. curral passes **only that provider's**
  credential and setting variables to the Pi processes: the keys of other
  providers, and the `AWS_*` variables (of a lake catalog, say) when the
  provider is not `amazon-bedrock`, stay out unless listed in
  [`env`](#the-agent-file). At startup, on reload and in `curral check`,
  curral warns (`agent: warning: ...` in `check`) when the provider cannot
  be told from `model` and `provider`, when it is not one curral knows the
  variables of (list them in `env` then), or when none of its key variables
  is set.
- **`--docs-dir`** (strongly recommended). Without semantic documents the
  agent has nothing to read before writing SQL, and no documents to improve;
  curral logs a warning.

`curral check --agent agent.yaml ...` loads the file, finds `pi_bin`, and
warns about subjects without a role, a missing chart extension, a missing
`--docs-dir` or a provider credential it cannot find:

```
agent: channels [slack, telegram], model anthropic/claude-sonnet-4-5, pi /usr/local/bin/pi, 2 subject(s), max_sessions 8, docs_write true, chart tool on
```

## The agent file

YAML; unknown keys are an error. Token values may reference the environment
as `${VAR}` or `${VAR:-default}`, as in the catalog file, and a missing
variable without a default is an error. Only `slack.app_token`,
`slack.bot_token` and `telegram.bot_token` are expanded. Relative paths
(`session_dir`, `prompt_file`, `chart_extension`, and `pi_bin` when it
contains a slash) are resolved against the file's directory.

| Key | Type | Default | |
|---|---|---|---|
| `model` | string | (required) | Pi model, `provider/id` (e.g. `anthropic/claude-sonnet-4-5`) or an id Pi resolves; no spaces |
| `provider` | string | (none) | narrows the model lookup, as `pi --provider` does; also picks whose credential variables reach Pi (unset, the prefix of `model` does) |
| `pi_bin` | string | `pi` | the Pi executable: a path, or a name looked up in `PATH` |
| `session_dir` | path | (required) | where conversations are kept between messages and restarts; created with mode 0700 |
| `idle_timeout` | duration | `30m` | a conversation's process stops after this long without a message (at least `10s`); the conversation resumes from disk on the next one |
| `turn_timeout` | duration | `10m` | longest time to answer one message before the run is aborted (at least `5s`) |
| `max_sessions` | integer | `8` | conversations with a live Pi process at once (1 to 1000) |
| `max_sessions_per_user` | integer | `3` | live conversations per mapped subject across Slack and Telegram (0 disables the per-user limit) |
| `session_retention` | duration | `0` | deletes a conversation's stored history once nothing in it has changed for this long, and older set-aside histories under `discarded/`; never a conversation in use. `0` keeps everything forever; otherwise at least `1h` (e.g. `720h` for 30 days) |
| `docs_write` | bool | `false` | lets the agent propose semantic document changes for a person to [approve](#semantic-documents); off, proposals are refused |
| `prompt_file` | path | (none) | text appended to the built-in system prompt under "About this server": what the operator knows about the data and its people |
| `chart_extension` | path | (none) | entry file of the chart extension (`agent/extension/index.ts`); unset or missing, no chart tool |
| `env` | list of names | `[]` | extra environment variables passed to the Pi processes (`ALL_PROXY`, a custom provider's key, a cloud profile). Anything a Pi process needs beyond the configured provider's variables and the settings listed below must be here. `HOME`, `PATH`, names starting with `CURRAL_` or `PI_`, and variables this file uses for a chat token are refused |
| `slack.app_token` | string | | app-level token, `xapp-...`, with `connections:write` |
| `slack.bot_token` | string | | bot token, `xoxb-...` |
| `slack.users` | map | | Slack user id (`U0123ABCD`, or `W...`) to curral subject |
| `telegram.bot_token` | string | | bot token from @BotFather, `123456789:AA...` |
| `telegram.users` | map | | numeric Telegram user id to curral subject |

At least one of `slack` and `telegram` is required, and each needs a
non-empty `users` map. Beyond the configured provider's variables and
`env`, a Pi process receives `PATH`, a few process settings when set (`TZ`,
`LANG`, `LC_ALL`, `HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY` in either case,
`SSL_CERT_FILE`, `SSL_CERT_DIR`, `NODE_EXTRA_CA_CERTS`), a private `HOME`
and `TMPDIR`, `PI_OFFLINE=1`, `PI_SKIP_VERSION_CHECK=1`, and
`CURRAL_AGENT_URL` and `CURRAL_AGENT_TOKEN`. `ALL_PROXY` is passed only when
`env` lists it. When any of `HTTP_PROXY`, `HTTPS_PROXY` or `ALL_PROXY`
(either case) reaches a Pi process, curral sets both `NO_PROXY` and
`no_proxy` to the hosts passed in either plus `127.0.0.1,localhost,::1`, so
the conversation token and query results never go through the proxy.

Curral filters chat tokens out of the environment it passes to Pi and
unsets their variables after startup. On Linux, the values passed at
process startup may still appear in `/proc/<pid>/environ`. Use a protected
agent YAML with literal tokens to keep them out of the initial environment.
A `SIGHUP` reload keeps the tokens already held for those variables.
Changing a token still needs a restart. See [Reload and restart](#reload-and-restart).

A complete example (a commented version, set up for the example databases,
is in [`examples/agent.yaml`](../examples/agent.yaml)):

```yaml
model: anthropic/claude-sonnet-4-5      # key in ANTHROPIC_API_KEY
session_dir: /var/lib/curral/agent
idle_timeout: 30m
turn_timeout: 10m
max_sessions: 8
max_sessions_per_user: 3
session_retention: 720h                 # delete conversations idle for 30 days
docs_write: true
prompt_file: agent-prompt.md
chart_extension: /opt/curral/agent/extension/index.ts

slack:
  app_token: ${SLACK_APP_TOKEN}
  bot_token: ${SLACK_BOT_TOKEN}
  users:
    U0123ABCD: ana@example.com
    U0456EFGH: bob@example.com

telegram:
  bot_token: ${TELEGRAM_BOT_TOKEN}
  users:
    "123456789": ana@example.com
```

## Identities

A person reaches the data in three steps, and is refused if any is missing:

1. **Channel user id → subject**, in the agent file (`slack.users`,
   `telegram.users`). The key is the chat service's stable user id, never a
   display name or a handle.
2. **Subject → roles**, through the users file's `identities:`, the same
   entries that give roles to OIDC users and delegated identities (an exact
   value or a whole `*@domain`). Only these count: the roles of a local user
   (`users:`) or an API key with the same name do not.
3. **Roles → what the policy allows**, row filters and masks, as for anyone.

```yaml
# users.yaml
identities:
  - match: "*@example.com"
    roles: [analyst]
  - match: bob@example.com
    roles: [poet]          # may also approve semantic document changes
```

A person not in the agent file, or whose subject gets no role, receives one
reply ("Sorry, I can't help you here...") and is ignored afterwards; the
operational log records each refused message with the channel, the user id
and the reason (`not mapped in the agent file` or `subject has no role in the
users file`). That log line is also the easiest way to learn someone's id:
ask them to write to the bot, copy the id into the agent file and send
`SIGHUP`. At startup and on reload curral warns about each mapped subject
that gets no role.

Two Slack or Telegram accounts mapped to the same subject act as the same
person for the policy; their conversations stay separate, and the audit log
tells them apart by `caller.chat_user_id` (see [Audit](#audit)).

A conversation's history belongs to the conversation **and** the subject:
when a person is mapped to another subject, their next message starts a
fresh history instead of resuming one that holds what was fetched under the
old subject.

### Writing the policy for agent requests

An agent request reaches the policy (and the docs decision) with:

| Input | Value |
|---|---|
| `input.user` | the subject, e.g. `ana@example.com` |
| `input.roles` | the roles `identities:` maps to the subject |
| `input.actor` | `{"name": "agent", "auth_method": "agent", "attributes": {}}` |
| `input.identity` | `{"subject": "ana@example.com", "kind": "user", "channel": "slack", "direct": true}`: `channel` is `"slack"` or `"telegram"`; `direct` is true in a direct message or private chat, false in a shared channel or group |

Rules that do not look at `input.actor` apply to agent requests like to any
other request of that subject. To treat the agent differently, match on the
actor:

```rego
package curral
import rego.v1

default allow := false

# Through the chat agent, people read only the analytics database.
allow if {
	input.actor.name == "agent"
	input.identity.kind == "user"
	"analyst" in input.roles
	input.resolved
	input.statement_type == "SELECT"
	every t in input.tables { startswith(t, "analytics.") }
}
```

Row filters in the `--row-filters` file match the subject by `users:` (exact
or `*@domain`) and see it as `getvariable('curral_user')`; policy row filters
can use `input.identity`.

An answer posted in a shared channel or group is read by everyone there,
although it was computed with the asker's permissions. `input.identity.direct`
lets the policy keep sensitive tables to direct chats. In the rule above,
adding `not shared_salaries` keeps `analytics.main.salaries` out of shared
channels:

```rego
allow if {
	input.actor.name == "agent"
	input.identity.kind == "user"
	"analyst" in input.roles
	input.resolved
	input.statement_type == "SELECT"
	every t in input.tables { startswith(t, "analytics.") }
	not shared_salaries
}

# Salaries only in a direct chat, never where others read the answer.
shared_salaries if {
	input.identity.direct == false
	"analytics.main.salaries" in input.tables
}
```

## Slack setup

1. **Create the app** at <https://api.slack.com/apps>: *Create New App*, *From
   scratch*, in your workspace.
2. **Socket Mode**: turn it on. Slack asks for an app-level token with the
   `connections:write` scope; it starts with `xapp-` and is
   `slack.app_token`. (It can also be created under *Basic Information*, *App-Level
   Tokens*.)
3. **OAuth & Permissions**, *Bot Token Scopes*: add `app_mentions:read`,
   `chat:write`, `im:history` and `files:write` (charts are uploaded as
   files).
4. **Event Subscriptions**: turn them on and subscribe to the bot events
   `message.im` and `app_mention`. With Socket Mode no request URL is needed.
5. **Interactivity & Shortcuts**: turn it on (again without a request URL).
   The Approve and Reject buttons of document proposals need it.
6. **App Home**: enable the *Messages Tab* and *Allow users to send Slash
   commands and messages from the messages tab*, or people cannot write to
   the bot directly.
7. **Install** the app to the workspace (reinstall after changing scopes).
   The *Bot User OAuth Token* starts with `xoxb-` and is `slack.bot_token`.
8. **Invite** the bot to the channels where people will mention it:
   `/invite @your-app`.

User ids: in Slack, a person's profile, *More* (⋮), *Copy member ID*; or the
refusal line in curral's log.

Each envelope is acknowledged as soon as it arrives. The connection
reconnects on its own, with backoff, and whenever Slack asks. A token Slack
refuses (`invalid_auth`, `missing_scope`, `token_revoked`, ...) stops the
Slack channel with an error in the log; curral keeps serving everything
else, and the channel comes back only after a restart.

## Telegram setup

1. **Create the bot**: talk to [@BotFather](https://t.me/BotFather), send
   `/newbot`, choose a name and a username. The token it returns
   (`123456789:AA...`) is `telegram.bot_token`.
2. **Privacy mode**: leave it on (the default). In groups, a bot in privacy
   mode receives only messages that mention it, commands addressed to it and
   replies to its own messages, which is exactly what curral answers. With
   privacy mode off the bot receives every group message, and curral still
   ignores those not addressed to it. Telegram applies a change of this
   setting to a group only after the bot is removed and added again.
3. **Add the bot to groups** where people will ask it questions. Forum
   topics work: answers go to the topic of the question.
4. **User ids** are numbers (`123456789`). Ask the person to write to the
   bot and copy the id from curral's refusal log line, or have them ask a
   user-info bot.

curral long-polls `getUpdates`, so no webhook can be set for the bot at the
same time: if one is, curral deletes it once, with a warning (another service
relying on it stops receiving updates), and stops if it comes back. Only one
process may poll a bot: a second curral with the same token is logged as an
error on every attempt. A token Telegram refuses (401 or 404) stops the
Telegram channel until a restart.

In a private chat, mapped users with a role can get a short greeting for
`/start` and "Sorry, I only understand text messages" for non-text messages.
The bot skips these notices if their send queue is full.

## Conversations

| Where | What reaches the agent | Where the answer goes | One conversation per |
|---|---|---|---|
| Slack direct message | every message | the conversation, or the thread the person wrote in | direct message |
| Slack channel | messages mentioning the bot (`@app`) | a thread under the question | thread and person |
| Telegram private chat | every text message | the chat | chat |
| Telegram group | messages mentioning the bot (`@bot`), commands addressed to it (`/cmd@bot`), replies to the bot's messages | replies attached to the question | question chain and person |

- **Shared channels.** In a Slack channel each mention outside a thread
  starts a new conversation; a mention inside the thread continues it (only
  mentions are delivered from channels, so a follow-up there must mention the
  bot again). In a Telegram group a reply to one of the bot's answers
  continues the conversation without a mention; the chain is remembered in
  memory, so after a restart a reply starts a new one. Two people in the same
  thread each have their own conversation, process and token: one person's
  results never feed an answer to the other.
- **One run at a time.** Messages written while the agent works are passed
  to the same run as follow-ups.
- **The person's words are never commands.** Each message reaches the model
  after a line reading `The person wrote:`, so text starting with `/` is
  never run as a Pi command (an extension's, a skill's or a prompt
  template's). Should Pi still not start a run for a prompt, the turn ends
  with "I finished without an answer to show. Could you rephrase the
  question?" rather than holding the conversation busy.
- **Progress.** After two seconds, or once a tool is used, a status message
  shows the step in progress ("Running a query…", "Searching the
  documentation…"), edited at most once a second; at the end it becomes a
  summary such as "Done: ran 2 queries, read the documentation."
- **Answers.** The model's Markdown is rendered in the chat's own markup;
  tables become monospaced blocks of at most 30 rows, cells cut to 32
  characters. Long answers are split into several messages; one answer is
  cut at 64 KiB with the note "(The rest of this answer was too long to
  show.)".
- **Idle conversations** stop their process after `idle_timeout`; the next
  message starts a new process that resumes the conversation from
  `session_dir`, also after a restart, when the subject, effective roles,
  policy and applicable row filters match. After upgrading to this history
  format, the first message starts a fresh history. Previous histories stay
  on disk under the usual retention rules. If permissions change while a
  conversation is live, curral sets that transcript aside when Pi exits.
  A conversation started again while
  its previous process is still exiting (stopped for being idle, evicted, or
  its person remapped) waits for that process to exit first, so two
  processes never write one history.
- **Limits.** When `max_sessions` processes are live, a new conversation
  stops the one idle the longest; if every one is busy, the person is asked
  to try again in a minute. At `max_sessions_per_user`, a new conversation
  instead replaces the longest-idle conversation belonging to the same
  mapped subject. If all of that subject's conversations are busy, they can
  continue any of them and must wait before opening another. Values above
  `max_sessions` have no extra effect. Each conversation can hold up to 20
  waiting messages, including follow-ups queued in Pi. Capacity notices of
  each kind are limited to one per mapped subject per minute.
  A run longer than `turn_timeout` is aborted and
  the person is told to narrow the question. Answer delivery uses the same
  deadline, and rendered answers are limited to 64 KiB. A line of Pi output longer
  than 8 MiB stops the process: the person is told the agent produced more
  output than curral can handle, and the history is set aside as for a
  crash.
- **Failures.** If the model cannot be reached the person is told so. If the
  Pi process dies during a run, or does not accept a command written to it
  within 10 seconds (it stopped reading), the person is told to ask again,
  and the conversation's history is moved aside
  (`<session_dir>/<conversation>/discarded/`) so the next message starts
  afresh. Set-aside histories are kept, like everything in `session_dir`,
  until `session_retention` deletes them.
- **Retention.** With `session_retention` set, curral checks `session_dir`
  every minute and deletes each conversation in which nothing has changed
  for that long, and each set-aside history under `discarded/` that old.
  A conversation in use (with a live process, or being started or stopped)
  is never touched; a message arriving after its history was deleted starts
  afresh. Each deletion is logged.

## Semantic documents

The agent searches and reads [semantic documents](api.md#semantic-documents-v1docs)
before writing SQL, and is instructed to propose recording what it learns:
a metric the person confirmed, a join path, a caveat, a sample query that
worked. **It never writes them itself.**

1. The agent calls `curral_save_doc` or `curral_delete_doc`. On the loopback
   listener checks the ID, body, `--docs-scope`, `If-Match` and
   `--docs-validate-names`, and merges a `PATCH` with the stored document.
   It then holds the proposal, responds `202` with `"status": "pending_approval"`
   and audits it
   as `doc_propose_create`, `doc_propose_update` or `doc_propose_delete`.
   In strict SQL validation mode, the proposal reports binding errors only
   for examples the proposer's query policy permits. Approval validates
   all the examples before saving.
   The docs policy is not asked at this point.
2. The proposal appears in the conversation with **Approve** / **Reject**
   buttons and the change in full, never cut:
   - a **create** shows the complete document: every non-empty field the
     write sets (the author and timestamps, which the server sets, are
     left out);
   - an **update** shows a line diff over every field that will be
     written: removed lines marked `- ` (now), added lines `+ ` (proposed),
     two unchanged lines around each change, and each run of unchanged
     lines left out as `@@ N unchanged lines @@` (naming the field when it
     falls inside a multi-line value or a list);
   - a **delete** shows what identifies the document: title, description
     (cut short), tables, schemas, author and last update.

   Long review lines wrap with a `| (continued)` marker. Titles containing
   formatting characters are displayed as preformatted text.

   Characters that would not show, or would show as something else
   (control characters, bidirectional overrides, zero-width and other
   format characters, spaces other than the plain space, whitespace at the
   end of a line, a line break inside a one-line value), are written as
   escapes such as `\u{202E}` or `\n`. Look-alike letters (a Cyrillic `а`
   for a Latin `a`) are not escaped.

   A change whose rendering is too long to review in the chat is refused
   before anything is shown: the model gets a `413` telling it to propose a
   smaller document or change, and the request is audited as
   `doc_propose_*` with `decision: deny`, `decided_by: agent`. The budget
   is three of the channel's messages: 11,400 bytes on Slack (3 × 3,800,
   shown in one message) and 12,288 bytes on Telegram (3 × 4,096; a long
   proposal is sent as several messages, about three at most, with the
   buttons under the last).
3. Whoever presses **Approve** or **Reject** must be mapped in the agent
   file with a role. An approval runs the write **as that person**: their
   subject, the actor `agent`, their channel (and `direct` as where the
   proposal was posted), under `--policy-docs-query`, which decides; the
   document's `author` or `updated_by` is that person. A document changed
   since the proposal is not overwritten. Any mapped person who sees the
   proposal may approve it, not only the one who asked: in a shared
   channel, anyone mapped there, and the docs decision then decides for
   them.

   A rejection is open to two people only: the person who asked for the
   change (the chat user id and subject of the conversation that proposed
   it), and anyone the docs decision would allow to make the change
   themselves. For anyone else curral asks the docs decision, with the
   input the write would get (and `--docs-scope` as for the write), without
   writing anything; that check is audited as `doc_check_*`. Anyone else's
   press keeps the buttons, as for an approval the docs decision refuses.
   A rejection is recorded in the audit log (`doc_reject_*`) before it
   takes effect; while the audit log cannot record it, the proposal stays
   open.
4. A rejection, an applied change, or an outcome no one could get past (the
   document changed or was deleted meanwhile, the write is invalid,
   `docs_write` was turned off, the proposal expired) closes the proposal:
   the outcome replaces the buttons, and the agent is told with the next
   message. Telegram checks that the button belongs to the proposal on the
   pressed message. A press that decides nothing keeps the buttons and is answered
   to the presser alone (a Slack ephemeral message, a Telegram alert). That
   is the case for someone who may not decide, for an approver the docs
   decision refuses, and for a rejection by someone who neither asked for
   the change nor may make it: the proposal stays open for someone who is
   allowed.

Requirements: `--docs-dir` (without it the document tools do not exist),
`docs_write: true` in the agent file, and a docs decision that allows the
approver. With `docs_write` off, the request is refused with a `403` the
model is told to stop on, and nothing is shown. Proposals are kept in
memory for one hour and are lost on restart. At most five may wait for a
decision per conversation and subject; a sixth is refused with a `429`
telling the model to wait for the person to decide.

The docs decision receives `input.actor` and `input.identity` as in the
[table above](#writing-the-policy-for-agent-requests). The example policy
lets admins and poets write, so they can also approve. To let poets approve
agent proposals only from Slack while still writing directly, replace its
`docs_allow if "poet" in input.roles` with:

```rego
docs_allow if {
	input.actor.name == "agent"
	input.identity.channel == "slack"
	"poet" in input.roles
}

docs_allow if {
	not input.actor
	"poet" in input.roles
}
```

## Charts

With `chart_extension` set, the agent has a `chart` tool. The model gives a
SQL query, a title, an optional caption and a declarative
[Observable Plot](https://observablehq.com/plot/) specification: marks (bars,
lines, areas, dots, cells, rules, text), the columns for each channel,
facets, scales and colors. The specification is JSON data, validated against
a closed schema; functions and expressions are refused.

The extension runs the query on the loopback listener with the
conversation's token (same policy, row filters, masks, limits and audit as
`curral_query`, at most 5000 rows and 32 MiB of response data), renders a 1920x1200 PNG with bundled
fonts, and sends it to `POST /agent/chart`; curral posts it in the
conversation (`sendPhoto` on Telegram, a file upload on Slack) and audits an
`agent_chart` event. The rows go to the renderer and not to the model, which
receives a short summary: the row count, the columns, and the minimum,
maximum and total of the value column or the top five categories. Limits:
24 series, colors or facets; 200 bars or cells along an axis; 8 marks; 5 MiB
per image; 20 s to render. On Slack the caption is posted as an ordinary
message, with link previews off like every message curral posts or edits,
right before the chart file is shared in the same conversation or thread;
it is not the file's own comment, which cannot turn previews off.

See [`agent/extension/README.md`](../agent/extension/README.md) for the full
specification reference.

## Operations

### Audit

With `--audit-log`, agent requests produce the usual events, with
`auth_method` and `actor` set to `agent`, the execution context in
`identity`, and the person's chat user id in the audit-only `caller`:

```json
{"ts":"...","event":"query","request_id":"...","actor":"agent",
 "identity":{"channel":"slack","direct":true,"kind":"user","subject":"ana@example.com"},
 "caller":{"chat_user_id":"U0123ABCD"},
 "user":"ana@example.com","auth_method":"agent","roles":["analyst"],
 "remote_addr":"127.0.0.1","statement_type":"SELECT","tables":["analytics.main.customers"],
 "decision":"allow","decided_by":"policy","status":200,"rows":12, ...}
```

A proposal's event adds its id to `caller`, and the write an approval makes
names the approver's chat user id, the proposal and who proposed it, so the
two events can be joined on `caller.proposal_id`:

```json
{"event":"doc_propose_create","user":"ana@example.com",
 "caller":{"chat_user_id":"U0123ABCD","proposal_id":"3f9c0a1b2d4e5f60718293a4"},
 "decision":"propose","decided_by":"agent","status":202, ...}
{"event":"doc_create","user":"bob@example.com",
 "caller":{"chat_user_id":"U0456EFGH","proposal_id":"3f9c0a1b2d4e5f60718293a4",
           "proposed_by":"ana@example.com","proposed_by_chat_user_id":"U0123ABCD"},
 "decision":"allow","decided_by":"policy","status":201, ...}
```

A rejection names the person who rejected it as `user`, with the same
`caller` fields as an approved write, and `decided_by` says why they could:
`proposer` (they asked for the change) or `policy` (the docs decision allows
them the change, which the `doc_check_*` event just before it records):

```json
{"event":"doc_check_create","user":"bob@example.com",
 "caller":{"chat_user_id":"U0456EFGH","proposal_id":"3f9c0a1b2d4e5f60718293a4",
           "proposed_by":"ana@example.com","proposed_by_chat_user_id":"U0123ABCD"},
 "decision":"allow","decided_by":"policy","status":200, ...}
{"event":"doc_reject_create","user":"bob@example.com",
 "caller":{"chat_user_id":"U0456EFGH","proposal_id":"3f9c0a1b2d4e5f60718293a4",
           "proposed_by":"ana@example.com","proposed_by_chat_user_id":"U0123ABCD"},
 "decision":"reject","decided_by":"policy","status":200, ...}
```

`caller` is for the audit log only: the policy and the docs decision never
see it, and `input.identity` does not carry the chat user id.

| Event | When |
|---|---|
| `query`, `schema`, `docs_scope`, ... | every tool call, as for any client |
| `doc_propose_create`, `doc_propose_update`, `doc_propose_delete` | the agent proposed a change: `decision: propose`, `decided_by: agent`, status 202, the proposing person's subject, `caller.proposal_id`. A proposal refused before it was shown has `decision: deny`, `decided_by: agent` and status 413 (too large to review in the chat) or 429 (too many waiting) |
| `doc_create`, `doc_update`, `doc_delete` | an approved proposal was applied (or refused by the docs decision), with the **approver** as `user` and `caller` naming the proposal and its proposer |
| `doc_check_create`, `doc_check_update`, `doc_check_delete` | someone other than the proposer pressed Reject, and curral asked the docs decision whether they could make the change, writing nothing: one event per press, `decision: allow` (status 200) or `deny` (403, by the policy; 404, out of their `--docs-scope`), or `error`; `caller` as for the write |
| `doc_reject_create`, `doc_reject_update`, `doc_reject_delete` | a proposal was rejected: the person who rejected it as `user`, `decision: reject`, `decided_by: proposer` or `policy`, `caller` naming the proposal and its proposer |
| `agent_chart` | a chart was posted (or refused), with its size in `bytes` |
| `auth_failure` with `auth_method: agent` | a request on the loopback listener without a live token |

Failures on the loopback listener count in
`curral_auth_failures_total{method="agent"}` but towards no lockout.

### Logs

The operational log has `agent:` lines for startup (`agent enabled`, with the
channels, the model, the loopback address), conversations started and
stopped, refused messages, proposals made, rejected and applied, model
errors, Pi processes that failed (with the end of their stderr) and
conversations deleted by `session_retention`. Among them:

| Line | Meaning |
|---|---|
| `agent: model "..." names no provider ...`, `agent: provider "..." is not one curral knows the credential variables of ...`, `agent: none of the credential variables of provider "..." is set ...` | the credential warning, at startup and on reload (in `curral check`, after `agent: warning:`): no provider credential reaches Pi, or none is set |
| `agent: pi did not start a run for the prompt` | Pi took the prompt without running it (with its `disposition`); the person was told to rephrase |
| `agent: pi wrote an output record over the size limit` | a Pi output line passed 8 MiB; the process was stopped and the history set aside |
| `agent: document change refused: too large to review in the chat` | a proposal did not fit the channel's budget and was refused (413 to the model) |

Lines carry the channel, the person's channel user id and an opaque
conversation id; message text is not logged. Whatever Pi wrote that reaches
the log (its stderr, notices, the model provider's error messages) has the
conversation token replaced by `[agent token]`, and credentials replaced by
`[redacted]`: the values of the credential variables Pi was given (whole, or
any run of 10 of their characters) and whatever looks like a key or a token,
masked or not (`sk-proj-****abcd`, `Bearer ...`, `api_key=...`, long
hexadecimal or base64 runs). The status, the error type and the provider's
explanation are kept, so `agent: model error` still says, for example,
`401 ... Incorrect API key provided: [redacted] ... "type":"invalid_request_error"`.
The person in the chat is only told that the model could not be reached.

### Reload and restart

`SIGHUP` re-reads the agent file after the users file and the policy. A file
that fails to load keeps the configuration in effect, logs the error and
records a `config_reload` audit event with `decision: error`.

| Setting | Takes effect |
|---|---|
| `slack.users`, `telegram.users` | at once; conversations of people whose subject changed are stopped (their next message starts a fresh history), and refused people may write again |
| roles (`identities:` in the users file), policy (including masks), row filters | conversations whose authorization fingerprint changed are stopped and use a history for the new permissions |
| `max_sessions`, `idle_timeout`, `turn_timeout`, `session_retention` | at once |
| `max_sessions_per_user` | at once. Excess idle conversations stop, and excess running conversations finish their work before being stopped |
| `docs_write` | at once: turned off, new proposals are refused and pending ones can no longer be approved |
| `model`, `provider`, `prompt_file`, `chart_extension`, `env` | for conversations whose process starts after the reload |
| Slack or Telegram tokens, adding or removing a channel, `pi_bin`, `session_dir` | after a restart (the reload logs a warning naming them) |

The token variables are no longer in curral's environment at a reload; the
tokens read at startup stay in use as long as the file still references the
same variables.

On shutdown curral stops the channels, then the loopback listener, then
every Pi process. Pending proposals are dropped; conversations stay in
`session_dir`.

### Container image

The `-agent` image (`lucasapassos/curral:vX.Y.Z-agent`, `latest-agent`) is
curral built with `-tags agent` (the same source and DuckDB extensions as
the default image) plus Node, Pi and the chart extension. It is not
distroless. Build it with `docker build --target agent .`; a plain
`docker build .` builds the default image, without the agent.

| Path | |
|---|---|
| `pi` | on `PATH` as `/usr/local/bin/pi` (`pi_bin: pi`), a link into `/opt/curral/agent/pi`, where Pi is installed from `agent/pi/package-lock.json` |
| `/opt/curral/agent/extension/index.ts` | the chart extension (`chart_extension`) |
| `/var/lib/curral/agent` | writable by the `node` user, for `session_dir` |

```sh
docker run --rm -p 127.0.0.1:8080:8080 \
  -v "$PWD/config:/etc/curral:ro" -v curral-data:/var/lib/curral \
  -e CURRAL_DATA=/var/lib/curral \
  -e ANTHROPIC_API_KEY -e SLACK_APP_TOKEN -e SLACK_BOT_TOKEN \
  lucasapassos/curral:latest-agent serve \
    --catalog /etc/curral/catalog.yaml --users /etc/curral/users.yaml \
    --policy /etc/curral/policy.rego --policy /etc/curral/roles.json \
    --docs-dir /var/lib/curral/docs --audit-log /var/log/curral/audit.jsonl \
    --agent /etc/curral/agent.yaml
```

with `session_dir: /var/lib/curral/agent` and
`chart_extension: /opt/curral/agent/extension/index.ts` in
`config/agent.yaml`. The container needs outgoing HTTPS to the model
provider and to Slack or Telegram; no port is published for the agent.

### Troubleshooting

| Symptom | Cause |
|---|---|
| startup fails with `--agent: this build of curral does not include the built-in chat agent` | the default binary or image; use the `-agent` image or build with `-tags agent` |
| startup fails with `agent: pi_bin "pi": exec: "pi": executable file not found in $PATH` | Pi is not installed or not on `PATH`; install it or set `pi_bin` |
| `agent: running without the chart tool` | `chart_extension` is unset or the path does not exist |
| `mapped subject gets no role from the users file's identities` | add an `identities:` entry for the subject; until then the person is refused |
| the person gets "Sorry, I can't help you here" | see the `agent: refused a message` log line: not mapped, or no role |
| `agent: none of the credential variables of provider ... is set` | set the provider's key in curral's environment |
| `agent: model ... names no provider` or `provider ... is not one curral knows` | write `model` as `provider/id` or set `provider`; for a provider curral does not know, list its variables in `env` |
| "I couldn't reach the language model" | `agent: model error` in the log (credentials in it show as `[redacted]`): the provider key variable (only the configured provider's reach Pi; a key or `AWS_*` variable of another provider must be listed in `env`), the `model` name, a proxy that needs `ALL_PROXY` in `env`, or the provider itself |
| "Sorry, I couldn't start working on that" | `agent: starting pi` or `pi refused the prompt` in the log |
| "I finished without an answer to show" right away | `agent: pi did not start a run for the prompt` in the log |
| "something went wrong on my side" | `agent: pi failed during a turn`, with Pi's stderr (also when Pi stopped reading its input for 10 s) |
| "the agent produced more output than I can handle" | `agent: pi wrote an output record over the size limit`: a Pi output line over 8 MiB |
| the agent says a document change is too large to review in the chat | the proposal does not fit the channel's budget; ask for a smaller change, or edit the document directly |
| the agent says too many proposals are waiting | five are pending in the conversation; approve or reject them first |
| `agent: chat channel stopped` | Slack or Telegram refused a token or a scope; fix it and restart |
| Slack: direct messages get no answer | the `message.im` event or the App Home messages tab is missing |
| Slack: mentions get no answer | the `app_mention` event is missing, or the bot is not in the channel |
| Slack: the buttons do nothing | Interactivity is off |
| Telegram: `another process is polling updates for this bot` | a second process uses the same token |
| Telegram: no answer in a group | the message neither mentions the bot nor replies to it |
| the agent says document changes are disabled | `docs_write` is off; set it to `true` and send `SIGHUP` |
| "Not applied: ... The proposal stays open" | the docs decision does not allow this approver (or the server could not apply it now); someone allowed may still approve |
| "Approved, but it could not be applied: ..." | no approver could apply it: the document changed or was deleted since the proposal, the write is invalid, or `docs_write` is off; the proposal is closed |
| "Only people who can use the agent can decide on this proposal." | the presser is not mapped in the agent file, or their subject has no role |
| "Only the person who asked for this change, or someone allowed to make it, can reject it." | the presser did not ask for the change and the docs decision does not allow them to make it (`doc_check_*` with `decision: deny`); the proposer or someone allowed may still reject it |
| "Your rejection could not be checked right now" | the docs decision could not be evaluated, or the audit log or catalog was unavailable (`doc_check_*` with `decision: error`, `agent: could not check whether this person may reject` in the log) |
| "Your rejection could not be recorded right now" | the audit log could not take the `doc_reject_*` event; try again |
| "This proposal can no longer be applied: ..." | Reject was pressed on a proposal no one could apply any more (the document changed or was deleted, `docs_write` is off); it is closed and nothing changed |
| "This proposal is no longer available" | already decided, older than an hour, or curral restarted |

See also: [AI agents](agents.md) · [Security](security.md#the-built-in-chat-agent) · [Delegation](delegation.md) · [Authorization](authorization.md) · [Configuration](configuration.md)
