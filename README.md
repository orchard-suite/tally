# tally

Cost as a visible signal for a mixed estate: bare metal and VMs, a
Kubernetes cluster, cloud accounts, AI subscriptions. tally says what each
workload, host, agent, and job costs, in money and in capacity, prints the
right-sizing instead of leaving it as a chore, exports everything as metrics
(OTLP to Prometheus), and serves one board. Every collector is optional and
turns on from configuration, so it fits any organization.

## Collectors

| Collector | Turns on with | Reads | Exports |
| --- | --- | --- | --- |
| `kubernetes` | `PROMETHEUS_URL` | Per workload that runs now and container, from the Kubernetes recording rules (kube-prometheus-stack's, or Managed Prometheus's defaults): CPU and memory requested and limited, used at p95 and at peak over `K8S_WINDOW` (7d) in its busiest pod, out-of-memory kills, and CPU throttling | `tally.k8s.cpu.request_cores`, `tally.k8s.cpu.p95_cores`, `tally.k8s.cpu.limit_cores`, `tally.k8s.memory.request_bytes`, `tally.k8s.memory.p95_bytes`, `tally.k8s.memory.peak_bytes`, `tally.k8s.memory.limit_bytes` by `namespace`, `workload`, `container`; `tally.k8s.recommendation` (1, with `kind` risk, under, unset, or over, and `resource`); `tally.k8s.unsized` (1 by `namespace`, `workload`, for a workload the Prometheus refused to read) |
| `power` | `PROMETHEUS_URL` with `POWER_PROMETHEUS_QUERY` (a query whose series carry a `host` label, in watts, such as `ipmi_dcmi_power_consumption_watts{job="ipmi"}` from a host's own IPMI meter), or `HASS_URL`, `HASS_TOKEN`, `HASS_POWER_ENTITIES` (`entity_id=host,...`), or both | Each host's watts from its meter in Prometheus or its Home Assistant sensor (W or kW), priced at `ELECTRICITY_PRICE_PER_KWH` | `tally.power.watts`, `tally.power.cost_per_hour` by `host` |
| `azure` | `AZURE_COST=on` and the Azure identity's environment (`AZURE_CLIENT_ID`, `AZURE_TENANT_ID`, `AZURE_FEDERATED_TOKEN_FILE`), with `AZURE_SUBSCRIPTIONS` to narrow it | Cost Management, by resource group and service, for the last 30 days (the run rate the board leads with), this month so far, and last month, for every subscription the identity can see. Workload identity only; no client secret. | `tally.cloud.cost` by `provider`, `account`, `group`, `service`, `currency`, `period` (trailing, current, or previous) |
| `machines` | `PROMETHEUS_URL` with `MACHINES=on`, and `MACHINES_SKIP` (`host,...`) to leave out physical hosts and people's own machines | Each server's memory total, its memory used at p95 and at peak, and its CPU used at p95 over `MACHINES_WINDOW` (7d), from the device vitals (`device_*{role="server"}`), with the core count node-exporter gives where it runs; for a Kubernetes node, what its pods ask for and what it holds back | `tally.machines.recommendation` (1, with `kind` over or under) by `host`, `resource` |
| `advisor` | `ADVISOR=on` and the Azure identity's environment; the identity needs Reader where the VMs are | Azure Advisor's open advice to resize or shut down underused virtual machines, through Resource Graph, for every subscription the identity can see: the size now, the size advised, the kind of change, CPU and memory at p95, and the saving a year | `tally.advisor.recommendations`, `tally.advisor.savings` by `change` and `counted` |
| `ai` | `PLAN_PRICES` (`provider:plan=price,...`, applied to every account the `subscriptions` collector sees on that plan, such as `claude:max=200`), `SUBSCRIPTION_PRICES` (`provider:account=price,...`, a price by name, which wins), `OPENAI_ADMIN_KEY`, `ANTHROPIC_ADMIN_KEY` | Each subscription's monthly price, and month-to-date tokens from a provider's organization usage API where there is one. An account on a plan with no price is listed unpriced. | `tally.ai.cost_per_month` by `provider`, `account`; `tally.ai.tokens` by `provider`, `account`, `direction` |
| `agents` | `AGENTS_DB` (the store's path), with `SHIP_TOKENS` (`machine=<sha256 of its token>,...`) | What every machine's shipper posts to `POST /v1/usage`: each agent conversation's tokens by model and minute, and the work it belongs to. Prices from the estate's own dated table (`PRICES_FILE`), and LiteLLM's public table (`PRICES_URL`, read once a day) for any model or day it does not price | `tally.agents.cost` (this month at API prices) by `machine`, `model`, `role`; `tally.agents.tokens` by those and `kind`; `tally.agents.last_post` by `machine`; `tally.agents.batches` by `outcome` |
| `billed` | `ORRERY_URL` with `ORRERY_READ_TOKEN`, an Orrery access token that reads | The bill month by month, as the estate's billing pipeline pushes it into Orrery: each `finops_billing_period`'s AI, the part of it billed for model use (`ai_models_cents`, when the pipeline writes it), and whole usage, and each `finops_program_portfolio_cost`'s AI by program. A month appears once the pipeline has run it, after the month closes | `tally.billed.ai`, `tally.billed.usage` for the newest billed month |
| `gateway` | `GATEWAY_WORKSPACE`, the id of the Log Analytics workspace an AI gateway's token metrics land in, read with the Azure identity | What the gateway measured: every key's tokens and requests by day, product tier, and model, from its `llm-emit-token-metric` and `ai-request` metrics in `AppMetrics`, over this month and the `GATEWAY_MONTHS` (6) before it. A Claude model's prompt tokens leave out the cache and every other model's include it; both become input, cache reads, and cache writes as agent work counts them | `tally.gateway.tokens` (this month) by `model` and `kind`; `tally.gateway.requests` by `model`. A key is never a label |
| `vantage` | `VANTAGE_URL` with `VANTAGE_TOKEN`, a hub token whose person sees every item the estate's agents work, and the `agents` collector on | A Vantage hub's change feed (`GET /api/v1/changes`) from where it left off: each claim a run made, with its run id, item, and agent; then each claimed item's scope (read again a day later, or when the item is scoped again) and the scope tree. Kept in the agent store | Feeds spend by item, program, and department below |
| `subscriptions` | `USAGE_PROBE_ACCOUNTS` | The usage limits of every signed-in AI subscription account, through the provider's CLI, and the Claude build-account rotation. This is usage-probe, moved whole; see below. | `llm_quota_*`, `llm_rotation_*`, and `llm_account_info`, pushed under the service name `usage-probe` |
| `runners` | `PROMETHEUS_URL` with `RUNNERS_NAMESPACE` (where the job pods run) and `RUNNERS_FORGE` (`github` for Actions Runner Controller, `gitlab` for GitLab's Kubernetes executor); `RUNNERS_NODES` (a pattern naming the pool's own nodes, such as `aks-ci-.*`) with `RUNNERS_NODE_PRICE` (one node an hour) when the pool has its own nodes; `GITLAB_URL` and `GITLAB_TOKEN` (`read_api`) to name GitLab projects | Over `RUNNERS_WINDOW` (7d): each repository's job pods, how long they ran and what CPU and memory they requested (sidecars included), the repository named from the runner set's listener gauges or the GitLab project; and the pool: its own nodes' hours, or its namespace's average share of the cluster's requests; every question that reads pods comes in six-hour slices of the window | Feeds the CI view below |
| `cost` | `COST_DATABASE_URL` (a Postgres database of tally's own) and at least one cloud: `COST_AZURE=on` with the Azure identity's environment | Each account's cost as daily rows down to the meter, in FOCUS columns, kept for 13 months or more; see The cost ledger | `tally.cost.rows` by `mapped`, `tally.cost.events.waiting` |
| `actions` | `GITHUB_BILLING` (`user:<name>,org:<name>,...`) with `GITHUB_BILLING_TOKEN`, a token that reads those accounts' billing | GitHub's billing usage for Actions, by day, repository, and SKU, this month and last, every `GITHUB_BILLING_INTERVAL` (2h): minutes, list price, and what is owed after included minutes | Feeds the CI view below |

From those, `tally.estate.cost_per_month` by `category` (`power`, `cloud`,
`ai`, and `ci`, the hosted runners' bill) and `tally.estate.namespace_cost_per_month` by `namespace`: the
cluster hosts' power cost (`CLUSTER_HOSTS`, or every powered host) shared
out half by requested CPU and half by requested memory.

### Builds

With `runners` or `actions` on, the Statement's Hosted CI section and `ci` in
`GET /v1/costs` show each repository's builds over the runners' window,
held for a month:

- **On self-hosted runners.** The pool's cost a month is its own nodes'
  hours at `RUNNERS_NODE_PRICE`, or, for a pool that shares the cluster,
  its namespace's share of the cluster hosts' power, half by requested CPU
  and half by requested memory, as namespaces share it. Each repository
  takes its part of the pool the same way, by what its job pods requested
  for as long as they ran. Without the hosts' power a shared pool is
  unpriced, and its minutes still show. This money is already in `power` or
  `cloud`; the view splits it, never adds it.
- **On hosted runners.** What GitHub bills over the window's whole days,
  net of included minutes, with the list price beside it. This money is
  in no other category, so it is the `ci` category: the last 30 whole
  days, this month so far, and last month, in UTC as GitHub bills.

`tally.ci.cost_per_month` and `tally.ci.minutes` by `forge`, `repository`,
and `runner` (`self-hosted` or `hosted`), and `tally.ci.pool_cost_per_month` by
`namespace`, carry the same numbers. A pool with no price, and a bill not
yet read, export nothing rather than a zero.

### Agent work, from the machines

`tally ship` runs on each machine where agents work. It reads Claude Code's
transcripts (`~/.claude/projects`), Ion's conversations
(`~/.ion/conversations`, with its session bindings and tab titles), and T3
Code's thread tree (`~/.t3/userdata/statev2.sqlite`, read-only) and posts,
every minute, what changed: each conversation's tokens by model and minute, which work it
belongs to, whether it is the lead or a child, and what it used: each skill
an agent loaded, each slash command a person typed, and each tool an agent
called, by name and count; the tokens of the replies each skill drove, as
Claude Code marks each reply with the skill loaded when it was made; the
skills and commands each installed plugin lists to the agent, with the
tokens each listing takes; and each minute's turns, the lines that started
an agent's work: prompts, from the person or the lead agent that started
it, and notices, from a system or a program (a background task done,
another session's message, a `claude -p` script); and each Claude Code
session's setup, what it loaded before its first answer: the harness's
version, its system text, each tool it sent in full (a tool server's tools
as one), each skill it listed, each instruction file, each hook that ran,
and each tool server's instructions, each as a digest and a size in tokens. It sends ids, titles,
names, digests, and counts, never a prompt, a reply, a file, or what a tool
was asked.

- **Work.** A T3 thread a person started, with every thread it delegated
  and every subagent inside them, is one work. T3 runs Claude Code by its
  session id and Ion through an ACP session that Ion's bindings name. An
  agent Ion dispatches is a child of its work, and a Claude Code session an
  Ion conversation ran itself shares its place. Anything else is a work of
  its own.
- **Counted once.** A reply is counted once by its message and request ids.
  Claude Code writes a reply once per content block, a moved project leaves
  a copy of every transcript behind, and a forked subagent repeats its
  parent's replies; each still counts once, for the conversation that ran it.
  Ion rewrites a conversation file whole, so a changed file is read again
  and its replies counted by entry id. A conversation cut from or forked off
  another counts only its own replies. From 2026-09-05 Ion copies the usage
  of a run it handed to Claude Code onto its own replies; Claude Code's
  transcript has that run, so an Ion reply from then on counts only with the
  stop reason Ion's own API runs stamp.
- **Whole minutes.** Every post carries a minute's full totals and replaces
  what tally had, so a post sent twice stores once. The shipper saves its
  place (`SHIP_STATE`, default `~/Library/Application Support/tally/ship.json`
  on a Mac) only after tally took everything; a failed post is sent again.
- **Nothing is lost to cleanup.** Claude Code deletes a transcript a month
  after its last line. The shipper keeps a gzipped copy of every transcript
  quiet for an hour (`SHIP_ARCHIVE`, default `~/.local/share/tally/archive`,
  shared by every shipper on the machine, at most 200 a round) and reads
  the copy once the transcript is gone, so a new shipper, a reset, or a new
  rule posts the machine's whole history.
- **It follows its own program.** When another build is put in its place,
  the shipper ends its round and goes on as the new build, on a Mac or
  Linux. On Windows the installer starts it again.
- **The machine is the token's.** `SHIP_TOKENS` holds each machine's token
  as a sha256, so the list can live in git. The token itself stays on the
  machine (`TALLY_TOKEN_FILE`).
- **Only the gateway's work, on a route.** With `SHIP_ROUTE` set to an AI
  gateway's host, the shipper posts only replies that gateway served: an
  Ion reply whose model names a provider (`provider/model`) whose base URL
  in Ion's `engine.json` is that host, and a Claude Code reply (a bare
  model) when Claude Code sends its requests to that host:
  `ANTHROPIC_BASE_URL`, or with `CLAUDE_CODE_USE_FOUNDRY` on,
  `ANTHROPIC_FOUNDRY_BASE_URL` or `ANTHROPIC_FOUNDRY_RESOURCE`, each from
  the `env` of its managed settings (the macOS preference profile, or
  `managed-settings.json`), then the person's own `settings.local.json` and
  `settings.json`, then the shipper's own environment. Each Claude Code
  reply is placed by its own sign-in, so one machine can run Claude Code
  both ways: a reply whose request went out on a subscription (Claude
  Code asks for its OAuth beta then) ran on that subscription and stays,
  whatever the settings say. A bare model Ion handed to a signed-in CLI
  stays too, titles included.
  Two things leave whatever the route, since a catalog counts them and
  neither says what the work was: how often a plugin's skills, commands,
  and tools were used, under a digest in place of the conversation, and the
  plugins the machine has installed (name, marketplace, version). A use of
  no plugin stays with its replies.
  A conversation and its work are posted only once one of their replies
  went through the gateway. A tally that meters an employer's gateway takes
  only the employer's work this way.
- **Everything else, around a route.** With `SHIP_EXCEPT` set to the same
  host instead, the shipper posts every reply the gateway did not serve,
  and neither the bare plugin uses nor the installed list, which belong to
  the gateway's tally. A machine that runs both shippers, one to the
  employer's tally on the route and one to the person's own around it,
  posts every reply to exactly one of them.
- **Starting over.** `tally ship reset` (with the shipper stopped) asks
  tally to delete everything the machine ever posted (`DELETE /v1/usage`)
  and forgets the shipper's place, so the next round posts again from the
  start under the rules it holds now.

The cost is at API list prices. Under `AGENTS_BILLING=subscription` (the
default) it is what the work would have cost, not what was paid; the plans'
prices are the `ai` category. Under `AGENTS_BILLING=api` the work is billed
by the token, so it is spend: the last 30 days of it join the `ai`
category.

The board's Agent work view opens on a sentence: this month's work at API
prices, its multiple of the plans, last month, and where this month ends at
its pace. Then the last 13 weeks: a square a day, shaded by the day's cost
in four even groups of the active days, the busiest day marked, beside each
month's total (this month with its pace) and a sentence of agent hours and
active days. Picking a square opens that day below. `GET /v1/agents/days?from=2026-08-09&to=2026-11-04&tz=America/Chicago`
is the same as JSON, at most 400 days.

Who sees what:

| Who | Sees |
| --- | --- |
| Everyone the board admits | The totals, the 13 weeks, and cost by model |
| `DETAIL_ROLE` | Also spend by user: each machine's cost, tokens, agent hours, and works, named by its owner from `MACHINE_OWNERS`; and how each person kept agents busy |
| `ADMIN_ROLE` | Also the work itself: each work and conversation, its title, project, timeline, and child agents |

The day view shows one day in the viewer's zone: the estimate, agent run
time (agents working at once each count), the token mix, each work on a
timeline of lead and child activity zoomed to the hours with work, and the
cost by user and by model.
`GET /v1/agents?day=2026-11-04&tz=America/Chicago` is the same as JSON.

### Keeping agents busy

For the detail tier, the view then shows the last two weeks of how each
person (a machine's owner, or the machine) kept agents working, beside what
the subscriptions offered over the same days.

- **Working.** An agent works from the turn that starts it to its last
  reply before the next turn, so a long tool call counts; a turn no reply
  follows is no work. A conversation with no turns posted works the minutes
  it replied, bridged as the timeline bridges them.
- **Ran and width.** How much of each day at least one agent worked, every
  agent's working time added up, how many worked at once on average while
  any did, and the most in one minute.
- **Your hours and waiting.** A person's hours run from their first prompt
  of the day that started work to their last. A lead waits on its person
  from its last reply to their next prompt; the board shows how many leads
  waited at once, on average, inside those hours, and the median minutes to
  answer. Agents' work outside those hours is shown apart.
- **Subscriptions.** From the `subscriptions` collector's metrics, each
  weekly and monthly window's points (each account 100 a window): offered,
  spread evenly over the window, spent (every rise in an account's used
  percent), and left unspent at a reset, which are gone for good; and each
  rotating provider's hours with no account left to run.

`GET /v1/agents/orchestration?from=2026-11-15&to=2026-11-28&tz=America/Chicago`
is the same as JSON, at most 31 days. T3 Code relays a person's message and
its own scheduled tasks the same way, so a scheduled task's prompt counts
as the person's.

Last, each provider's subscription pool: every account's weekly (or
monthly) limit added up, each account 100%, recorded from the
`subscriptions` collector's metrics in Prometheus and projected seven days
ahead at the last three hours' burn, with each account refilling at its
reset. Under the Claude pool's weekly limit, the board lists who used it
over the last seven days: every machine and app whose Claude Code sends its
own token metrics (`CLAUDE_CODE_ENABLE_TELEMETRY` and OTLP, with
`host.name` naming the consumer) to the Prometheus tally reads, each with
its cost at API prices, its tokens, and the part subagents spent. This
counts consumers no shipper runs on, such as a pod. `GET /v1/pools` is the
same as JSON. An app on a machine asks the API
port `GET /v1/machine/headroom?model=opus` with the machine's shipping
token: whether a build account can run now, every limit that applies to
the models it runs, and one number for how close it is to nothing.

#### What a job burns

`GET /v1/burn` answers what a job takes of each Claude plan's limit
windows: the session, the week, and a week kept for one model. A limit
weighs tokens the way list price does, by model and by kind, so tally
fits each plan's window from four weeks of its accounts' readings and the
list price of the tokens each account spent between them. A token counts
only against the account that spent it: the subscriptions collector
exports each account's own id (`llm_account_info`), and Claude Code's
token metrics carry the same id as `user_account_uuid`, which the
estate's collector must keep. Cache writes are priced by the estate's own
share of hour-long writes, from the shippers' buckets. Each window's rate
comes with a range: the middle half of its days' own rates, or a point of
rounding either way with fewer than three days. List price is only the
scale, never a bill.

Ask with a model and its tokens, split by kind or as a total (spread by
the estate's own split for the model over the last week), times any
number of runs. A person asks `GET /v1/burn` on the board; a machine asks
`GET /v1/machine/burn` with its shipping token, and can name one of its
own runs instead:

```bash
tally burn --model claude-sonnet-5-5 --tokens 7800 --runs 4973
tally burn --model claude-opus-5-5 --input 20000 --cache-read 900000 --output 15000 --json
tally burn --run <run> --runs 10
```

```bash
make install-ship TALLY_URL=https://tally.example.com   # this Mac: build into ~/.local/bin, (re)start the launch agent tally.ship (SHIP_LABEL)
make install-ship TALLY_URL=https://tally.example.com SHIP_ROUTE=ai.example.com SHIP_CLAUDE_URL=https://ai.example.com   # an employer's tally: only its gateway's work
make install-ship TALLY_URL=https://tally.home.example SHIP_EXCEPT=ai.example.com SHIP_CLAUDE_URL=https://ai.example.com \
  SHIP_LABEL=tally.ship.own SHIP_TOKEN_FILE=$HOME/.config/tally/own-token SHIP_STATE=$HOME/.config/tally/own.json \
  SHIP_LOG=$HOME/Library/Logs/tally-ship-own.log   # beside it, the person's own tally: everything else
tally ship once     # one round by hand (TALLY_URL, TALLY_TOKEN_FILE)
tally ship reset    # withdraw this machine's posts and start over (stop the launch agent first)
```

To add a machine: make a token (`openssl rand -base64 32`), put it in
`~/.config/tally/ship-token` there, add `name=<its sha256>` to
`SHIP_TOKENS`, and install the shipper.

### Prices

The estate sets its own prices in a file (`PRICES_FILE`, such as a
ConfigMap): for each model, dated versions of the price of input, output,
cache read, and cache write, in dollars per million tokens. A token is
priced at the version in force on its day (UTC), so a new price is a new
version and the months before it keep theirs. A model the file does not
list, or a day before its first version, takes LiteLLM's public table. The
file is read at the start, where a wrong one stops tally, and every round
after, where a wrong one fails the round and keeps the versions it had.

```yaml
models:
  claude-opus-5-5:
    - from: 2026-11-01
      input: 5
      output: 25
      cache_read: 0.5
      cache_write: 6.25     # the five-minute write
      cache_write_1h: 10    # left out, it is cache_write
```

### Runs, items, and programs

A run is one working session of an agent, by the id the agent sends to
Vantage in `X-Vantage-Run`. On a laptop Vantage's bridge sends the agent
runtime's own session id, which is the id the shipper posts the
conversation under, so a run is `claude:<run>` and every subagent
conversation in it. The `vantage` collector reads which item each run
claimed. Each minute of a run goes whole to the item it claimed most
recently, or to its first item for minutes before any claim; a run that
claimed nothing is unlinked.

`GET /v1/agents/spend?from=2026-11-01&to=2026-11-30&tz=America/Chicago`
answers the span's agent work by item; by program, the item's scope; by
department, every scope above it with what lies under it; and by agent, as
Vantage names it. It names no person, so everyone the board admits sees it,
but an agent's host is a machine, so only `DETAIL_ROLE` sees an agent with
its host. Spend by person stays in the day view's By user.

A run's cost and its working time go back to Vantage on the run's own
record, where Vantage's program read, its sizes, and its spend detector add
them up. A Vantage hub asks for them itself when a run finishes there: it
asks the API port `GET /v1/runs/{run}?since=<time>` with a run reader's
token (`RUN_TOKENS`), which prices any machine's run, and gives as `since`
when the run's work on the item began.

`busy_seconds` is how long the run worked: each minute in which it or a
subagent used tokens, counted once, from `since` when given. A test suite
running or a person awaited uses no tokens, so it is not counted. The cost
is always the whole run's.

A machine may ask the same for one of its own runs, with its shipping
token, and a person on it with:

```bash
tally ship cost <run> [since]   # {"amount":1.25,"currency":"USD","tokens":4200,"seconds":900}
```

It reads `~/.config/tally/ship-url` (which `make install-ship` writes) and
`ship-token` when `TALLY_URL` and `TALLY_TOKEN_FILE` are not set. The
minute the shipper has not posted yet stays out of the answer.

### Efficiency

One number says whether the same work is getting dearer: list-price
dollars per active hour, over the seven days up to each point. An active
hour is four quarter hours in which a person prompted a lead conversation,
so a background agent, a bigger context, or a dearer model raises it, and
more work does not. It splits exactly into three causes:

```text
dollars per active hour = requests per active hour
                        × context tokens per request
                        × dollars per million context tokens
```

Context tokens are what a request reads (input, cache writes, cache
reads); dollars count output too. The score also splits by origin (the
lead conversation, its subagents, the conversations it delegated to) and
by model. When it moves, the setup changes say why: each session's setup
is compared with the machine's sessions before it. A part is added when a
session loads it for the first time, unless the machine loaded the same
text under another name (a new worktree's copy of a file); changed when a
session loads a version the machine never loaded (for the system text and
hooks, a size a tenth away from any before); and gone (a tool, skill, hook,
or tool server) once the machine worked three days without it. A change is
notable when it moves at least 1% of what a session loads.

A dashboard reads them on the API port with a view token, which sees only
the machines it names (`VIEW_TOKENS`):

| View | Rows |
| --- | --- |
| `GET /v1/views/efficiency` | Each point's score, its three causes, its dollars by origin, and what the step spent on its own: its dollars per active hour and its tokens by kind |
| `GET /v1/views/models` | Each model's dollars per active hour |
| `GET /v1/views/changes` | Each setup change, its share of the setup, and a line that says it; `notable=true` keeps the notable ones |
| `GET /v1/views/drawdown` | Each subscription quota pool's used percent, naming no account |

Each takes `from` and `to` (RFC 3339 or Unix milliseconds, as Grafana's
`${__from}` and `${__to}` give) and `step` (`day` or `hour`). Points fall
on each step's boundary in the board's zone, and at `to`. Quota readings
are kept in the store every 15 minutes, read from `PROMETHEUS_URL` from
30 days back on the first round, so drawdown outlives the metric store.

### Through Tender

Tender, the suite's device agent, carries Tally's reader
(`github.com/orchard-suite/tally/reader`) and posts what it reads to
`/tender/v1/readers/tally` on the API port, behind platformkit's device
door (ORC-0018, ORC-3009). It reads what `tally ship` reads, as the person,
on macOS and Windows, with no token: the device certificate names the
machine and its person.

- **The whole history, then what grows.** The reader keeps its place on
  the machine (the user configuration folder, `tally/reader`). Its first
  read takes every transcript still there, and every kept copy, and cuts
  it into parts of at most 5,000 records, kept in a spool beside its place.
- **Nothing is lost on the way.** Tally's answer names the last part it
  took (`look.took`); a part leaves the spool only then, so a post that
  never arrived is sent again. Every record is an upsert, so a part sent
  twice is stored once.
- **A minute while behind.** A device with parts waiting is asked again in
  a minute; a caught-up one every `TENDER_EVERY_MINUTES`.
- **The machine's name.** A device is kept under the host name it reports,
  in lower case, the first time, unless other work is already under that
  name: then it is the host and the start of the device's id. A machine that
  posted with a token keeps its history when `MACHINE_OWNERS` names its
  person as the certificate does, before the device first reports. From then
  on its token writes nothing.
- **The machine's person.** Its person is its certificate's. A computer
  handed to somebody else is a machine of its own from then on, and what the
  first person did stays theirs.
- **The reader's settings** in Tender's `tender.yaml`: `route` or `except`
  (an AI gateway's host, as `SHIP_ROUTE` and `SHIP_EXCEPT`), and
  `claude_url`, where Claude Code sends its requests when its settings do
  not say.

Each person's agent work in a month, day by day at API prices, with the
machines it came from, is `GET /v1/agents/people?month=2026-12` on the API
port, for a gateway reader's token (`GATEWAY_TOKENS`). A person is a
device's certificate's, else the machine's `MACHINE_OWNERS` name.
`GET /v1/agents/people/uses?days=30` is what each of them used there: every
plugin, skill, and MCP server, how often, and the last day. A person no
machine reported for is not listed, so a tool that is missing was not used
and a person who is missing is not known.

### A managed fleet

A machine with Tender reports through it, above; this is the way for one
without it.


A fleet installs the shipper silently and enrolls itself; nobody signs in
and nobody keeps a list. Each release publishes the shipper for macOS and
Windows as one signed artifact, `ghcr.io/orchard-suite/tally:ship-<version>`
(`tally-darwin-arm64`, `tally-darwin-amd64`, `tally-windows-amd64.exe`, and
`SHA256SUMS`), signed by this repository's release workflow, so an estate's
forge can verify it and serve it. A script the fleet's management runs on
each machine installs it, makes the machine's token there (kept on the
machine, readable by its user alone), starts the shipper, and prints one
line, `tally-ship=<sha256 of the token>`. With `SHIP_INTUNE` set to those
scripts (`mac:<shell script id>`, `windows:<remediation id>`), the `intune`
collector reads each machine's last run of them through Microsoft Graph,
every `SHIP_INTUNE_INTERVAL` (15m), and takes posts from every machine they
name, by its Intune device name in lowercase. The Azure identity needs
Graph's `DeviceManagementScripts.Read.All` and
`DeviceManagementManagedDevices.Read.All`. A machine Intune stops managing
stops posting; a token two machines report is neither's; `SHIP_TOKENS`
wins over Intune for a hash it names.

### Billed, measured, and seen

Three lenses on AI, each the truth for one thing.

- **Billed** is the bill, from the `billed` collector: the truth for what
  was paid, a month at a time, after the month closes. When the bill is
  read, cloud is the bill's usage less its AI, AI is the bill's AI, and the
  header shows the newest billed months. Nothing below it changes a billed
  figure.
- **Measured** is the AI gateway, from the `gateway` collector: the truth
  for what was used, because every call through it is counted, by every
  key. Its tokens are priced at the same API prices as agent work.
- **Seen** is what the machines' shippers posted: detail on top of the
  gateway (which conversation, which work), never a total. Fewer shipped
  tokens than the gateway measured is work no shipper saw. More is a
  finding, shown and never corrected.

The gateway is compared with the bill's model part when the pipeline
writes one, since the rest of AI (an assistant product billed apart, for example) makes no gateway call,
else with all of AI. The difference is the gap, shown, never spread.
Tokens with no model, or no price for it, are counted and never priced.

The Statement's AI section shows each month's three lenses, then the
newest billed month taken apart (billed, measured, the gap, and how much
the machines saw), its models, and its AI by program. Without the gateway
it shows each billed month beside what the machines collected.
`GET /v1/costs` carries it as `reconciliation`.

What each gateway key used in a month, day by day, and its share of the
bill's basis in proportion to what its calls cost at API prices, is
`GET /v1/gateway/keys?month=2026-10`. A key names a person or an app, so
only `DETAIL_ROLE` sees it on the board, and only a gateway reader's token
(`GATEWAY_TOKENS`, such as a Vantage hub's) on the API port. A key is a
person's by the estate's rule (`GATEWAY_PERSON`, `GATEWAY_PERSON_DOMAIN`),
which names the person by email; a key it does not match is an app's.

### The cost ledger

The `cost` collector keeps each cloud account's cost as rows (Orchard
decision 4015): one row per day, account, resource, service, and meter,
with the billed cost, the effective (amortized) cost, the quantity, and
the unit prices, in the columns of FOCUS, the FinOps Foundation's open
billing specification. Names FOCUS does not define carry its `x_` prefix
(`x_group_id`, the container between account and resource, such as an
Azure resource group; `x_entity`, the catalog entity the row bills). The
rows live in tally's own Postgres database (`COST_DATABASE_URL`), kept for
`COST_KEEP_MONTHS` (13) whole months before this one.

Each cloud is an adapter (`ledger.Source`) that maps its own export to the
rows; no provider's field name reaches `internal/ledger`. Azure is the
first: it asks Cost Management for each subscription's cost details
report, actual and amortized, and reads billed cost, quantity, and prices
from the actual one and effective cost from the amortized one. The
identity needs Cost Management Reader on each subscription. A month is
final once it has ended and every line names the invoice that billed it,
which Azure writes once the invoice is issued; until then it is read again
every round.

Each round (`COST_INTERVAL`, 6h), on the one copy that holds the ledger's
lead in Postgres, it reads this month and last month until each is final,
and up to three older months, so a first fill spreads over a few rounds.
A month is swapped whole for each read. When a month turns final, the
event `cost.period_closed` (a CloudEvents envelope, subject the account's
id, data its month, provider, entity, row count, and billed and effective totals) is saved with the
month in the same transaction and handed to the estate's broker
(`COST_BROKER=servicebus`, `COST_BROKER_NAMESPACE`, `COST_BROKER_TOPIC`,
signed in as the Azure identity) every half minute until the broker takes
it. A review starts from that event, never from a date on a calendar.
Without a broker the events wait in the ledger, counted by
`tally.cost.events.waiting`.

With `ORRERY_URL`, `ORRERY_READ_TOKEN`, and `COST_CATALOG_BLUEPRINTS` (the
blueprints whose entities hold a provider id in `COST_CATALOG_FIELD`,
`resource_id`, such as `azure_subscription,azure_resource_group,azure_resource`),
each row names the entity it bills, and a row the catalog does not hold is
counted as unmapped. With `ORRERY_TOKEN` too, each account's entity gets
`cost_last_month_cents`, `cost_month_to_date_cents`, and
`cost_monthly_average_cents` (the whole months of the last year), by
effective cost, this month's forecast beside them
(`cost_forecast_cents`, `cost_forecast_low_cents`,
`cost_forecast_high_cents`), and `cost_updated`, written in enrich mode in
the scope `tally-cost`.

`COST_CATALOG_WRITE` names which of those groups tally writes, so an
estate with another source of truth for one of them keeps it: `actuals`
(last month, this month so far, and the monthly average), `forecast` (the
three forecast fields), comma-separated. Unset writes both, as before. An
estate whose billing system writes the actuals sets
`COST_CATALOG_WRITE=forecast`. Empty or `none` writes no cost field. Either
way the rows still map to their entities, and `ORRERY_TOKEN` still writes
the other collectors' fields. `cost_updated` goes with whatever is written
and says when; an account with nothing to write (no forecast yet, when
only the forecast is written) is left alone. The blueprint is offered only
the fields tally writes.

An explanation (Orchard decision 1014) is a difference with each new,
gone, or moved line set beside its evidence: the changes the change
record holds for the line's thing, the group that holds it, and its
account, in either period, read from Annals (`ANNALS_URL`, `ANNALS_TOKEN`,
a reader token, so a person is a ref) by the entities they touched; the
commitments that started or ended on it; the activity logs the catalog
says read the writes to its thing; and the open right-sizing advice on
its resource. A stated `costs` effect is set beside its subject's cost
over the whole month before the change against the first whole month
after it. Each line takes one state, in this order: committed, priced
(its price moved and its quantity held), matched, unexplained (its thing
is watched and nothing touched it), or blind (nobody reads the writes to
its thing, the catalog does not hold it, or Tally reads no change
record). Blind is never unexplained. Tally names the evidence and judges
nothing.

A forecast (Orchard decision 1015) is a scope's effective cost to the end
of a month, from its daily rows: what is charged so far, the recurring
charges billed last month and not yet this month, and usage at its run
rate over the week before the last day the ledger holds. That last day is
read as at least the run rate, since a provider is still adding to it. The
range spreads the run rate by its daily deviation over every day to come,
and stays wide while fewer than seven days are known. A month that is over
forecasts its actual. When the catalog holds a budget on the scope's
entity, in the field `COST_BUDGET_FIELD` names (`budget_month_cents`, a
whole count of cents), the answer sets it beside the forecast. Tally keeps
no budget and judges none: the catalog draws the light.

The ledger answers three questions, on the board's session port to a
person and on the API port to a cost token (`COST_TOKENS`,
`name=<sha256 hex of its token>,...`), as JSON routes and as MCP tools at
`/mcp`:

| Question | Route | MCP tool |
| --- | --- | --- |
| A scope's cost each day of a month, by service, group, resource, or meter | `GET /v1/cost/days?scope=&month=&by=` | `cost_days` |
| A scope's cost forecast to the month's end, with its range, each line's part, and the catalog's budget beside it | `GET /v1/cost/forecast?scope=&month=&by=` | `cost_forecast` |
| What moved between two periods, each line split into price and quantity and marked new, gone, moved, or held | `GET /v1/cost/diff?scope=&before=&after=&by=&cost=` | `cost_diff` |
| Why each moved line moved, with the changes to its thing and one state | `GET /v1/cost/explain?scope=&before=&after=&by=&cost=&limit=` | `cost_explain` |
| Which months are final | `GET /v1/cost/months?account=` | `cost_months` |

A scope is an account, a group, or a resource by the provider's id
(`/subscriptions/<id>`, `/subscriptions/<id>/resourceGroups/<name>`), a
catalog entity (`blueprint:key`), or `program:<key>`, every entity on the
cost blueprints that relates to the program. A month is `YYYY-MM`,
`current`, or `last`; a period is a month or `YYYY-MM-DD..YYYY-MM-DD`. A
difference compares last month with the month before unless it names
periods. A meter used in both periods splits as (new unit price - old
unit price) x new quantity, and the rest is quantity; a meter in one
period alone moved by quantity; a charge with no quantity moved by price;
a coarser line sums its meters' parts. The board's Cloud section shows
each account's forecast, and its last month against the month before, by
service, each line with its state.

### Cost on the catalog

With `ORRERY_URL`, `ORRERY_TOKEN` (an Orrery source token), and `ORRERY_CLUSTER` set, and the
`kubernetes` and `power` collectors on, the `catalog` writer builds the
estate every `CATALOG_INTERVAL` (15m) and writes each namespace's
`cost_per_month` (a number, USD) and `cost_updated` (a datetime) onto its
`k8s_namespace` entity, keyed `<ORRERY_CLUSTER>/<namespace>`. It first offers the
two fields on the `k8s_namespace` blueprint; the hub adds only the fields
the blueprint lacks. Every write is an incremental run of the scope `tally`
in enrich mode, so tally adds fields to namespaces the hub already has and
never creates one or keeps one alive. The source the token belongs to must
be registered for `k8s_namespace`.

A round whose inputs are stale writes nothing and fails: when `kubernetes`
or `power` has not finished a round, or its last round failed, or no
cluster host's power was read. A failed read is never written as a zero.

### Use on the catalog

With `ORRERY_USES`, `ORRERY_URL`, `ORRERY_TOKEN` (a source token, to
write), and `ORRERY_READ_TOKEN` (to list), and the `agents` collector on,
the `uses` writer writes, every `CATALOG_INTERVAL`, how much each plugin and
each plugin skill was used over the last 30 days onto its entity:
`uses_30d` (times used), `computers_30d` (on how many shipping machines),
`installed_computers` (on how many machines that still ship it is
installed), `usage_updated`, and what it cost: `cost_30d`, in cents, is
`driven_cost_30d` (the replies agents made while the skill was loaded) and
`listing_cost_30d` (its name and description, which ride in every request
on a machine that has the plugin, used or not, priced as cache reads), and
`listing_tokens` is what the listing takes in one request. A plugin's cost
is its skills' together. Every day is priced at its own rates. `ORRERY_USES` names the blueprints and how each keys
an entity, such as
`agent_plugin=claude-code/{plugin},agent_skill=claude-code/{plugin}/{skill}`.
A plugin's use is every use of its skills, commands, and MCP tools; a
skill's is the times an agent loaded it and a person typed it. It offers its
fields on each blueprint first, then writes every entity of the
template's shape the hub has, in enrich mode as the scope `tally-uses`: one
nothing used reads zero, and an entity of another shape is left alone.
`GET /v1/agents/uses?days=30` lists every skill, command, and tool used,
with each skill's and each plugin's cost, and
`tally.agents.uses` counts this month's by kind, plugin, and name.
Each hub request is counted in `tally.upstream.requests` with
`upstream="orrery"`, and each round in `tally.collector.run` with
`collector="catalog"`. Without the settings the writer is off and says so
once in the log.

Every collector runs on its own interval (`K8S_INTERVAL` 15m,
`POWER_INTERVAL` 1m, `AZURE_INTERVAL` 6h, `MACHINES_INTERVAL` 15m,
`ADVISOR_INTERVAL` 6h, `AI_INTERVAL` 1h,
`USAGE_PROBE_EVERY` 3m, `AGENTS_INTERVAL` 5m) and counts every round in `tally.collector.run` by
`collector` and `outcome`, with `tally.collector.last_success` in unix
seconds and `tally.collector.interval`, its interval in seconds, both by
`collector`, so an alert can say "no good round in two intervals". A failed
round is tried again sooner than its interval: after 15 minutes or a quarter
of the interval, whichever is shorter, doubling on each failure in a row up
to half the interval, and back to the interval after a round that works.
Each retry is logged as `collector retry scheduled` with its wait. Every paid or rate-limited upstream is counted in
`tally.upstream.requests` by `upstream` and `outcome` (`ok`, `refused`,
`failed`).

### The right-sizing rule

A workload is one a person sizes: a deployment, statefulset, daemonset, a
CronJob with its Jobs folded in, an Actions Runner Controller runner set
with its runners folded in, or a static pod. Only workloads that run now
are judged; a CronJob between runs counts while it exists, a runner set
while it ran in the window. Sizes are one pod's, per container, as the
manifest says them, and use is the container's busiest pod's.

CPU is sized to its p95: a busy moment past it only slows the container.
Memory is sized to its peak: past its limit the container is killed. The
request that fits is that use plus `K8S_HEADROOM` (0.3), never under 10m
or 32 MiB, rounded up to 5m or 16 MiB. Each container resource gets one
verdict, the most urgent first:

- `risk`: in trouble now. Memory was killed for running out under the
  limit in force now, or peaked at 90% of its limit; or a CPU limit held
  it back in a quarter of its periods. The advice raises the limit to 1.5x
  the larger of the limit and the use, and never shrinks the request. A
  kill in a pod whose memory limit was smaller than the one now was
  answered when the limit was raised: it is noted, not a risk.
- `under`: the request is under 0.8x the use.
- `unset`: it uses the resource with no request.
- `over`: the request is over 2x the use and the size that fits is smaller.

CPU's p95 is read from the pods that ran an hour or more. A workload
released many times a day has pods that live minutes, and their p95 is
only their startup. Tally counts how many samples the CPU rule keeps in an
hour, from the pods in `kube-system`, and keeps the pods with that many.
A workload with no such pod, such as a CronJob whose runs are short, is
judged on every pod.

A shrink is checked against the lookback, `K8S_LOOKBACK` (28d), so a
quiet week never shrinks what a busy one needs. The workloads the window
alone would shrink are read again over the lookback: a request that fits
the lookback's use is no `over`, and a shrink is sized to the larger use.
A Prometheus that keeps less than the lookback answers from what it has.

Startup containers, the init containers that run to their end before the
others start, are sized like the rest, and a pod is counted as the
scheduler counts it: the larger of its largest startup container alone,
and its other containers, sidecars with them, together. Which sidecars
start before a startup container is not in the metrics, so each is
weighed alone.

An advised request over its limit raises the limit with it. A workload's
change is one pod's size so counted, before the advice less after, times
its pods now, and its share is that part of the cluster's allocatable
room, half by CPU and half by memory, the split that prices namespaces.
Workloads in a `K8S_MANAGED` namespace (`kube-system,aks-*`) and static
pods are judged but kept apart: the platform sizes them.

The room is by node pool: the schedulable nodes that share one set of
`NoSchedule` and `NoExecute` taints. Each pool's asks are every running
or pending pod on its nodes, the platform's own and every other
workload's included. A workload lands in the pools its pods are on now,
finished ones included, and, when kube-state-metrics exports
`kube_pod_tolerations`, in each pool whose taints its pods tolerate,
unless it has a node selector (`kube_pod_nodeselectors`, which
kube-state-metrics exports only on opt-in): node labels are not in the
metrics, so such a workload keeps the pools its pods are on. One with
neither lands in the untainted pool. Required node affinity is not in
the metrics. A change counts in the pools its pods run in, by its pods in
each, and each pool says whether its changes still fit.

An autoscaler whose target is a percent of a request adds pods at less
use once the request shrinks. Tally reads each autoscaler's utilization
targets (`kube_horizontalpodautoscaler_spec_target_metric`) and says the
target that keeps it adding pods at the same use: the target times the
request it reads now over the advised one, the whole pod's running
containers or its one container. The change on the board carries it. An
autoscaler whose target is an amount of use per pod is not moved by a
request and is not listed.

A size is the one a workload's running pods have now. A workload with
none running, such as a CronJob between runs, takes the largest last size
its pods had in the window; the two are separate queries, so they never
mix.

The window questions read only the pods of the workloads that run now:
those of each workload with a running pod, each CronJob, and each runner
set that ran in the window. Tally picks them by namespace and by the start
of their names, which a pod takes from its owner, so a pod no controller
owns, such as a CI job's own pod, and a one-off Job's pods are never read.
A cluster that starts a pod for every CI job can see tens of thousands of
them in a week, and a store that prices a query by the series it reads,
such as an Azure Monitor workspace, prices only the workloads'.

A query the Prometheus still refuses for its cost, or cannot answer in
time (a gateway's 504 or a query timeout), is asked again in parts: four
shares of the workloads, then four of each share, until one workload is
left; then four shares of its pods by the last character of their names,
down to five characters. A workload stays in its share from round to
round, and each pod sits whole in one part, so its p95 and peak still
cover the whole window, and the parts' answers fold together by the same
max and sum that fold a workload's pods. Tally keeps each query's parts
for the next round, logs `query asked in parts` when they grow and `query
part refused` for each refusal, with the workloads the part holds, and
counts each as `refused` in `tally.upstream.requests`.

A workload refused even in its smallest part is left unsized, and the rest
are sized without it: tally logs `workload not sized` with its name and
the question, stops asking its other parts, and tries it whole again next
round. An unsized workload keeps its requests and limits, gets no use and
no verdict, is listed under `unsized` in the rightsizing answer and "Not
sized" on the board, and exports `tally.k8s.unsized` (1, by `namespace`
and `workload`) in place of its use gauges.

A workload with a pod running now takes its requests and limits from
those pods. One with none, such as a CronJob or a runner set between
runs, takes its last size from the newest stretch of the window its pods
were seen in: tally asks which of them ran in the last hour, then the two
before, then four, doubling back to the window's start, and asks the sizes
only of those it finds, in the stretch it found them. A size comes from
the pod template, so the newest pods hold the size the workload has now,
and a workload whose pods come and go fast is found in the first hour,
where its pods are few.

The list holds more than workloads:

- `machines`: a server's own size. CPU is judged at p95 and memory at its
  peak. It is `over` when the size is more than 2x its use and the size
  that fits (the use plus `K8S_HEADROOM`, whole cores for CPU) is
  smaller; `under` when the use reaches 90% of the size. A Kubernetes
  node's size that fits never drops under what its pods ask for and what
  it holds back from them. A server with no core count is judged in
  percent and names no size.
- `advisor`: Azure Advisor decides. Each row shows the size now, CPU and
  memory at p95, the size it advises or a shutdown, and the saving a
  year. Only open advice is listed: advice Advisor has closed, or a person
  dismissed, postponed, or suppressed in Advisor, is left out, so saying
  no to one VM happens in Advisor. Tally names the kind of change by the
  sizes' families: `shrink` (a smaller size in the same family),
  `burstable` (a step down to the B family), `family` (another family,
  such as D to E), or `shutdown`. `ADVISOR_COUNT` names the kinds whose
  savings count; the rest show as waiting on a decision, with their
  savings beside the total, not in it.

## The board

One page at the session port, phone-first, light and dark, behind the
front door, with two views. On a desktop a rail holds the view
switch and an index of the open view's sections with each one's figure; on
a phone the rail is a top bar with a sections menu.

**Statement** (`#estate`) reads the month like a statement. A sentence
gives the figure the server heads with (the rate a month, this month so far
and last month, or the newest billed months), the biggest category's share,
and what the agents did on the AI money last month; a second line says
whether the run rate moved over the trend's days, what is not counted, and
the work's multiple of its cost. A red line names a pool that runs dry in
the next two days and the workloads in trouble now. One proportional bar
splits the month by category, each key with its share, its change, and its
trend line. Coming up lists the next seven days: accounts and pools that
run out, limits that reset, and what is in trouble now. Then a section
per category, biggest first, with Capacity right after the first: each
section a sentence and line items whose bars are shares of the section's
total, long tails folded behind their sum. AI plans adds what the plans
bought (agent work a month at API prices against the plans' cost, this
month's pace as a ghost bar) and the runway, each pool's limit a day back
and seven days ahead. Hosted CI sets the 30-day bill beside the last
window's pace, split by repository. Capacity sets what the cluster asks now
against what it would ask after both changes and the room, then the
workloads by verdict, each opening to a bar per container resource (use
from p95 to peak, the request, the limit, and the size advised, on one
scale per resource) and the manifest's resources block to copy; then the
servers. Azure Advisor's VMs sit beside Cloud when Cloud shows. Collectors
close the page. `GET /v1/costs` is the same as JSON.

**Agent work** (`#agents`) is described above. A section shows only where
the collector it needs runs, and a category with no source is left out, so
a deployment never shows what it does not collect. The
page's telemetry goes through `POST /api/telemetry` as the Faro app
`tally-web`. The front-door gate, the browser relay, the JSON logs, OTLP,
`tally.build_info`, and the process metrics come from platformkit
(`github.com/orchard-suite/platformkit`).

### Who gets in

Every route on both ports is shut to whoever does not say who they are,
before the route runs, but the short lists of public doors in `Session` and
`API`, each with its reason. A change another site sends is refused, and only
the board's own pages may frame it. Whoever keeps trying tokens nobody was
given, or doors nobody opens, is logged and counted in
`tally.abuse.suspected`; `tally.auth` counts who was let in and who was not.

## Settings

| Variable | Default | What |
| --- | --- | --- |
| `PROMETHEUS_URL` | off | The Prometheus the `kubernetes`, `machines`, and `power` collectors and the board's trend read. An Azure Monitor workspace's query endpoint (`https://<name>.<region>.prometheus.monitor.azure.com`) is read as the Azure identity, which needs Monitoring Data Reader on the workspace |
| `SESSION_ADDR`, `API_ADDR` | `:8080`, `:8081` | The board; and the health check and the shippers' posts |
| `CLIENT_ADDRESS_HEADER` | off | The header the proxy in front writes a caller's address to, such as `Cf-Connecting-Ip`, so each caller is counted apart. Name it only where the proxy replaces what a caller sent |
| `REQUIRED_ROLE` | empty | The bare front-door role a person needs (`Viewer` for the app role `tally.Viewer`); empty admits anyone the door signed in. A role with the app's part still on it stops tally at startup |
| `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_SERVICE_NAME` | off, `tally` | Spans and metrics |
| `FARO_URL`, `FARO_API_KEY` | off | Where browser telemetry is relayed; without them batches are accepted and dropped |
| `TIMEZONE` | `UTC` | The IANA zone tally's days and months begin in, such as `America/Chicago`: the estate's calendar months, and the board's days and months, wherever the viewer is |
| `CLUSTER_HOSTS` | every powered host | The hosts whose power the namespaces share |
| `AZURE_COST` | off | `on` reads Cost Management with the Azure identity |
| `COST_DATABASE_URL`, `COST_DATABASE_AUTH` | off, `password` | The cost ledger's Postgres database; `azure` signs in as the Azure identity, with no password |
| `COST_AZURE` | off | `on` reads each subscription's cost details into the ledger |
| `COST_INTERVAL`, `COST_KEEP_MONTHS` | `6h`, `13` | How often the ledger reads its clouds; how many whole months before this one it keeps, 13 or more |
| `COST_BROKER`, `COST_BROKER_NAMESPACE`, `COST_BROKER_TOPIC` | off | `servicebus` sends `cost.period_closed` to that Service Bus topic as the Azure identity |
| `COST_CATALOG_BLUEPRINTS`, `COST_CATALOG_FIELD` | off, `resource_id` | The catalog blueprints whose entities hold a provider id, and the field it is in |
| `COST_CATALOG_WRITE` | `actuals,forecast` | The cost fields written onto each account's entity: `actuals`, `forecast`, both, or `none`; the mapping stays either way |
| `ANNALS_URL`, `ANNALS_TOKEN` | off | The change record an explanation reads, with a reader token |
| `COST_BUDGET_FIELD` | `budget_month_cents` | The catalog field that holds an entity's monthly budget, in cents, read beside a forecast |
| `COST_TOKENS` | empty | `name=<sha256 hex of its token>,...`: who may read the cost ledger on the API port and its MCP tools |
| `K8S_WINDOW`, `K8S_HEADROOM`, `K8S_INTERVAL` | `7d`, `0.3`, `15m` | The window workloads' use is read over, in whole days or hours; the headroom above use a size keeps (servers too); how often the workloads are read |
| `K8S_LOOKBACK` | `28d` | The longer stretch a shrink is checked against, in whole days or hours; no longer than `K8S_WINDOW` turns the check off |
| `K8S_MANAGED` | `kube-system,aks-*` | Namespace patterns the platform sizes, comma-separated: judged, but kept apart and out of the totals |
| `MACHINES`, `MACHINES_SKIP`, `MACHINES_WINDOW` | off, empty, `7d` | `on` right-sizes servers from Prometheus; the hosts to leave out; the window their use is over |
| `ADVISOR` | off | `on` reads Azure Advisor's VM right-sizing with the Azure identity |
| `ADVISOR_COUNT` | `shrink` | The kinds of change whose savings count: any of `shrink`, `burstable`, `family`, `shutdown`, comma-separated |
| `ORRERY_URL`, `ORRERY_TOKEN` | off | The Orrery hub's machine surface and a source token, for cost on the catalog |
| `ORRERY_READ_TOKEN` | off | An Orrery access token whose role holds no permission; with `ORRERY_URL`, the `billed` collector reads the bill |
| `BILLED_INTERVAL` | `1h` | How often the bill is read |
| `GATEWAY_WORKSPACE` | off | The Log Analytics workspace id an AI gateway's token metrics land in; the `gateway` collector reads it with the Azure identity (any role that may query it, such as Reader) |
| `GATEWAY_PERSON`, `GATEWAY_PERSON_DOMAIN` | off | Whose a key is: a pattern whose first group is the person's account in the key, such as `^(?:dev\|rnd)--([^-]+)--`, and the domain of their email. A key it does not match is an app's |
| `GATEWAY_TOKENS` | empty | `name=<sha256 hex of its token>,...`: who may read what each gateway key used, and each person's agent work, on the API port, such as a Vantage hub |
| `RUN_TOKENS` | empty | `name=<sha256 hex of its token>,...`: who may price any machine's run, and how long it worked, on the API port, such as a Vantage hub timing the runs that finish on it |
| `GATEWAY_MONTHS`, `GATEWAY_INTERVAL` | `6`, `1h` | How many whole months before this one the gateway is read over, and how often |
| `ORRERY_CLUSTER` | off | The cluster name the catalog keys namespaces under (`<cluster>/<namespace>`, as Orrery's Kubernetes pusher writes them), such as `cluster-a`; the writer is off without it |
| `CATALOG_INTERVAL` | `15m` | How often the namespace costs and the uses are written to the catalog |
| `ORRERY_USES` | off | `blueprint=template,...`: where the `uses` writer counts plugins and skills, each template naming `{plugin}`, and a skill's also `{skill}` |
| `AGENTS_DB` | off | The agent store, one SQLite file; the `agents` collector and `POST /v1/usage` are off without it |
| `SHIP_TOKENS` | empty | `machine=<sha256 hex of its token>,...`: who may post agent usage, and as which machine |
| `DEVICE_CA_FILE` | off | The estate's device authority, as PEM; with `AGENTS_DB`, machines report agent work through Tender. Off without it |
| `PUBLIC_URL` | | The origin devices reach tally at, such as `https://tally.example.com`, which each device's assertion names; needed with `DEVICE_CA_FILE` |
| `DEVICE_ID_FROM`, `DEVICE_PERSON_FROM` | `cn`, `email,upn` | Where the device certificate names the device and its person (platformkit's `device` package) |
| `TENDER_EVERY_MINUTES` | `15` | How often a caught-up device reports through Tender |
| `VIEW_TOKENS` | empty | `machine+machine=<sha256 hex of its token>,...`: who may read the views, and which machines each sees |
| `DETAIL_ROLE` | empty | The bare front-door role a person needs to see agent spend by user, and who used a pool. Empty shows it to everyone the board admits. This role alone also opens the board |
| `ADMIN_ROLE` | empty | The bare front-door role a person needs to see the work itself: each work and conversation, with titles, projects, timelines, and child agents. An admin sees spend by user too. Empty shows it to everyone who sees spend by user. This role alone also opens the board |
| `AGENTS_BILLING` | `subscription` | How agent work is paid for. `subscription`: a plan pays, and its cost at API prices is what it would have cost. `api`: it is billed by the token, so the last 30 days of it join the `ai` category as spend, with this month and last month beside it |
| `MACHINE_OWNERS` | empty | `machine=owner,...`: who each machine belongs to, as the board's By user names them |
| `AGENTS_INTERVAL` | `5m` | How often the month's agent totals are exported |
| `PRICES_URL` | LiteLLM's table | Where public model prices are read, once a day |
| `PRICES_FILE` | off | The estate's own dated prices (see Prices); they win over the public table |
| `VANTAGE_URL`, `VANTAGE_TOKEN` | off | A Vantage hub and a token that reads every item the estate's agents work; the `vantage` collector ties runs to items, programs, and departments |
| `VANTAGE_INTERVAL` | `5m` | How often the hub's change feed is read |
| `TALLY_URL`, `TALLY_TOKEN` or `TALLY_TOKEN_FILE` | | `tally ship`: where to post, and this machine's token |
| `CLAUDE_PROJECTS`, `ION_DIR`, `T3_STATE`, `SHIP_STATE`, `SHIP_EVERY` | `~/.claude/projects`, `~/.ion`, `~/.t3/userdata/statev2.sqlite`, the user config folder, `1m` | `tally ship`: what it reads, where it keeps its place, and how often |
| `SHIP_ARCHIVE` | `~/.local/share/tally/archive` | `tally ship`: where quiet transcripts are kept after Claude Code deletes them; `off` keeps none |
| `SHIP_ROUTE` | empty | `tally ship`: an AI gateway's host, such as `ai.example.com`. Only replies that gateway served are posted; empty posts every reply |
| `SHIP_EXCEPT` | empty | `tally ship`: an AI gateway's host. Every reply that gateway did not serve is posted, for the person's own tally beside the gateway's; not with `SHIP_ROUTE` |
| `SHIP_INTUNE` | off | `mac:<id>,windows:<id>`: the Intune scripts whose output names each fleet machine's token hash; the `intune` collector enrolls them |
| `SHIP_INTUNE_INTERVAL` | `15m` | How often the Intune scripts' runs are read |
| `ANTHROPIC_BASE_URL`, `CLAUDE_CODE_USE_FOUNDRY`, `ANTHROPIC_FOUNDRY_BASE_URL`, `ANTHROPIC_FOUNDRY_RESOURCE` | empty | `tally ship`: where Claude Code sends its requests, for a machine that sets it only in the shell or a launcher; Claude Code's settings win over each |

Plus each collector's variables above, and usage-probe's `USAGE_PROBE_*`
(`ACCOUNTS`, `ENDPOINT`, `EVERY`, `ROTATION`, `ROTATE_AT`, `PREFER`,
`ACTIVE_SECRET`, `PIN`), unchanged.

## The subscriptions collector, from usage-probe

`internal/collect/subscriptions` is usage-probe, moved whole:
every metric name and label, every setting, the rotation, its
reads and writes of the `claude-active` secret and the `claude-pin` config
map, its tests, and its commands.

```bash
tally check                    # read every account once and print the limits; push nothing
tally login claude <email>     # sign an account in (claude, codex, or grok)
tally logout codex <email>     # forget an account
CLAUDE_ROTATION_VAULT=kv-example ./claude-rotation list   # the build accounts in Key Vault, the active one, and the pin
./claude-rotation pin ada@example.com   # use this account until it hits a limit
./claude-rotation unpin                 # let tally pick again
```

`pin` writes the account to the `claude-pin` config map, the same one an
estate's own page may write. The collector checks it every 15 seconds,
switches to it while it is usable, and empties it when the account hits a
limit. `pin` returns once Key Vault hands the account out. Every command, `list`
too, then runs `CLAUDE_ROTATION_AFTER`, so a computer that copies the active
account on a schedule takes it at once. `make install-rotation` puts the command in `~/.local/bin`; it reads
its settings (`CLAUDE_ROTATION_*`, listed at the top of the script) from
the environment or from `~/.config/tally/rotation.env`.

The image also answers to `usage-probe`, so
`kubectl exec ... usage-probe login` lines written for it keep working. The CLIs it asks are
pinned in the `Dockerfile`.

## Run it here

```bash
make check                     # gofmt, vet, every test
kubectl -n monitoring port-forward svc/prometheus 19090:9090 &
make run                       # the board on :8080 against that Prometheus
curl -H 'X-Forwarded-Email: you@example.com' localhost:8080/v1/costs
```

## Deploy

An estate deploys the image `ghcr.io/orchard-suite/tally:<version>`,
`linux/amd64`, built and signed by the Release workflow on every `feat` or
`fix` on `main`, with its own manifests, alerts, and dashboards. Verify it
with cosign against the identity
`^https://github.com/orchard-suite/tally/`.
