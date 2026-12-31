# tally

The estate cost meter: what each workload, host, agent, and job costs, in
money and in capacity, as metrics and one board. Read `README.md` first.

This repository is public and estate-neutral. Every name in a test, an
example, or a doc comes from the fixture world:
https://github.com/orchard-suite/hedge/blob/main/docs/fixtures.md.

## Shape

- `cmd/tally` is the one binary. `tally serve` (the default) runs every
  configured collector and the board; `tally check|login|logout` are the
  subscriptions collector's commands, as usage-probe had them.
- `internal/collect` is the frame: the service name, the one meter, the
  `Collector` interface, the runner that
  counts `tally.collector.run` by collector and outcome, and the budget
  counter `tally.upstream.requests` for every paid or rate-limited upstream.
  `collect.Every` runs a round on an interval as a root span, and tries a
  failed round again sooner (`collect.Retry`). Every collector names its
  `Interval`, exported as `tally.collector.interval`.
- `internal/collect/<name>` is one collector each. Every one turns on from
  its own environment variables and is off without them. Each keeps its
  last snapshot and exports it as `tally.<name>.*` observable gauges:
  `kubernetes` (Prometheus), `runners` (CI job pods and their pool, in
  Prometheus), `actions` (GitHub's Actions bill),
  `machines` (servers' vitals in Prometheus),
  `power` (Home Assistant), `azure` (Cost Management), `advisor` (Azure
  Advisor through Resource Graph), `aispend` (prices and usage APIs),
  `billed` (the bill as
  the billing pipeline pushes it into Orrery, read with an access token),
  `vantage` (a Vantage hub's change feed: which item each agent run
  claimed, each item's scope, and the scope tree, kept in the agent store),
  `gateway` (an AI gateway's token metrics in Log Analytics, by day, key,
  product, and model), and `subscriptions`. When `billed` has a month,
  `estate` takes it as the truth for cloud and AI; collected agent work
  stays beside it.
- `internal/collect/subscriptions` is usage-probe, moved here whole. Its
  metric names (`llm_*`), labels, `USAGE_PROBE_*` settings, OTLP push under
  the service name `usage-probe`, the rotation, and its Kubernetes reads and
  writes are a contract with the dashboards and alerts an estate builds on
  them. Its
  rules in short: ask the provider's CLI, never its API; never log, push, or
  print a token; a failed read is `llm_quota_probe_success = 0`, never a
  zero percent; parsing is pure and tested on fixtures captured from the
  real CLI; CLI versions are pinned in the `Dockerfile`; no dependencies
  beyond the standard library in that package.
- `internal/agents` is agent work: the batch a shipper posts
  (`wire.go`, an upsert contract: a bucket and a turn carry a whole
  minute), the
  SQLite store at `AGENTS_DB` that only tally opens, the price table, the
  pure day report, and the `agents` collector, which also answers
  `POST /v1/usage` on the API port by bearer token (`SHIP_TOKENS`, hashes
  only). Cost is a conversation's own and never split; model names are
  bare (`agents.Model`) before they are priced, grouped, or exported.
  The price table (`agents.Table`) is the estate's dated versions
  (`PRICES_FILE`) over the public table, and every token is priced at its
  own day's version: a sum that crosses days is grouped by day first, never
  priced at today's rate (ORC-4010). A run is a Vantage run id
  (`agents.RunOf`: a conversation's id without its agent prefix or
  subagent tail); `spend.go` rolls runs up through the items they claimed,
  each minute whole to one item, and `GET /v1/runs/{run}` prices one run
  for the machine that posted it, in the shape a Vantage run record holds.
  `efficiency.go` is the score: list-price dollars per active hour over a
  rolling week, in quarter-hour blocks with running sums, with its three
  causes, origins, and models; `setup.go` turns sessions' setups into
  changes; `quota.go` keeps quota readings from Prometheus and pools them;
  `views.go` serves them to a view token (`VIEW_TOKENS`), each answer
  reused for a minute.
  `orchestration.go` is each person's days of agent work: an agent works
  from a turn to its last reply before the next, a lead waits on its person
  from its last reply to their next prompt, and a person's hours run from
  their first prompt that started work to their last; a person is a
  machine's owner, so it is the detail tier's.
- `usage` is the batch a machine sends (the records and their limits),
  standard library only; `internal/agents` names its types. `reader` is
  the agent-work reader Tender carries: `internal/ship`'s rounds, kept on
  the machine, spooled until Tally names the part it took.
  `internal/tender` is Tally's side, behind platformkit's device door
  (ORC-3009). `internal/client` is the commands that ask Tally
  (`tally burn`, `tally ship cost`).
- `internal/burn` is what a job takes of each Claude plan's limit
  windows (`GET /v1/burn`, `GET /v1/machine/burn`, `tally burn`), pure. `Fit` rates each plan's
  window in points per list-price dollar, from each account's readings and
  the tokens that account spent between them (Claude Code's own metrics by
  `user_account_uuid`, matched to `llm_account_info`); a span counts only
  after the first token known by account and only when its window did not
  reset. `Estimate` prices a job against the rates; a window kept for one
  model counts only that model's part. `internal/server/burn.go` reads
  Prometheus and the store for it, and reuses a fit for a quarter hour.
- `internal/estate/reconcile.go` lines AI up through three lenses, each
  the truth for one thing: the bill for what was paid, the gateway for
  what was used, the shippers for what it was for. Nothing below the bill
  changes a billed figure, nothing below the gateway sets a token total,
  and a gap or a shipper over the gateway is shown, never spread or
  corrected. A gateway key names a person or an app: it is never a metric
  label, and `GET /v1/gateway/keys` is the detail tier's.
- `internal/ship` is `tally ship`, the shipper that runs on a machine:
  it reads Claude Code's transcripts (`claude.go`), Ion's conversations,
  bindings, and tab titles (`ion.go`), and T3 Code's state database
  (read-only, `t3.go`), counts each reply once, places every conversation
  in its work (`resolve.go`), and posts whole minutes. It also counts what a
  Claude Code conversation used (`agents.Use`): a tool call once by its id,
  a skill a `Skill` call loads, and a slash command a person typed once by
  its line, under the model of the conversation's newest reply. It counts
  the tokens of the replies each skill drove (`agents.SkillTokens`), by
  the skill Claude Code marks a reply with (`attributionSkill`), posted
  where the replies go and nowhere else; and
  the turns that started a conversation's work (`agents.Turn`), each once by
  its line's id: a prompt, from the person or the lead agent, or a notice,
  from a system or a program (`promptSource` system, an `sdk-cli` session,
  an Ion line Ion wrote). A tool's result, a meta line, and a compaction's
  summary are no turn. A turn goes where its conversation's replies go. It reads a
  tool call's name and nothing of its input but the skill a `Skill` call
  names. A use goes where its replies go on a route. What each format
  promises, and why a rule exists, is in the comments of its reader. It
  never sends a prompt, a reply, or a file's content. Parsing is pure and
  tested on `testdata/`. With `SHIP_ROUTE` (`route.go`) it posts only the
  replies an AI gateway served, and a conversation and its work only once
  one of their replies did; everything else never leaves the machine, but
  for two things a catalog counts and neither says what the work was: a
  plugin's use (`Use.Plugin`), posted bare under a digest of its
  conversation's id (`agents.Bare`) with no conversation or work beside it,
  and the plugins the machine has installed (`plugins.go`, read from Claude
  Code's own record: name, marketplace, version, and from the newest
  install's folder each skill and command it lists, with its listing's
  tokens at three characters a token), said whole whenever the list
  changes. A use of no plugin stays with its replies. A place kept
  under earlier rules is read again (`stateVersion`, `reread`): every
  transcript, kept or archived, so a change to what is posted fills in
  the machine's whole history. `archive.go` keeps a gzipped copy of each
  transcript quiet for an hour, its size in the gzip header, and the
  shipper reads the copy once Claude Code deletes the transcript.
  `setup.go` reads what a main session loaded before its first request
  (`api-request-shape`) into one `agents.Setup`, sent once like its
  turns. Claude Code's
  replies are placed one by one by their sign-in: Claude Code writes each
  request (`api-request`) before its reply, and asks for its OAuth beta
  only on a subscription, so a conversation takes its newest request's
  sign-in (`Conv.Sub`), and every key it counts under keeps it. A reply on
  a subscription is never the gateway's; any other is when Claude Code
  sends its requests there (`ClaudeEndpoint`: a base URL or Foundry's, read
  each round from the files `ClaudeSettings` names, managed first, then
  the shipper's environment); a test passes its own paths, never the
  machine's. `SHIP_EXCEPT` turns the route around: every reply the gateway
  did not serve, and no bare use or installed list, which are the
  gateway's estate's. Two shippers on one machine, one each way, post
  every reply once between them; one shipper that may post both halves of
  a minute posts their sum, since tally takes a minute whole.
  `tally ship reset` withdraws all the machine posted (`DELETE /v1/usage`)
  and starts over.
- `internal/ledger` is the cost ledger (ORC-4015): cloud cost as daily
  rows in FOCUS columns (`Row`), in tally's own Postgres
  (`COST_DATABASE_URL`, the only Postgres store; the agent store is still
  SQLite). A cloud is a `Source` adapter, and no provider's field name
  reaches the package; `internal/collect/azure/details.go` is Azure's. A
  month is swapped whole per read and is final only when the provider
  closes it; turning final saves `cost.period_closed` in the same
  transaction (`cost_outbox`), and `internal/collect/cost` hands it to the
  broker (platformkit `events`). Only the copy holding the ledger's lead
  (`Store.Lead`) reads clouds or sends events. `Answers` is what the API
  and the MCP tools ask (`Days`, `Diff`), resolving a scope through
  `Within`; `Diff` is pure, works at the meter, and rolls up. `Project`
(`forecast.go`) is the month-end forecast (ORC-1015), pure: fixed charges
as billed, usage at its last week's run rate, with a range. A budget is
read from the catalog (`Catalog.Budget`) beside a forecast and never kept
or judged. Tests that
  touch Postgres use `ledgertest`, which starts a throwaway server from
  the Postgres binaries on PATH or uses `TALLY_TEST_DATABASE_URL`.
- `internal/explain` says why each moved cost line moved (ORC-1014):
  the changes Annals holds for its thing, group, and account (read by the
  entities they touched, with a reader token), the commitments that started
  or ended, the logs that read its thing's writes (the catalog's
  `writeLogs`), and the open advice on it. `Judge` is pure and gives one
  state: committed, priced, matched, unexplained, or blind. A line is
  unexplained only when its own thing is watched; blind is never shown as
  unexplained. It names evidence and judges nothing.
- `internal/costmcp` is the cost MCP server, on the API port at `/mcp`
  behind a cost token (`COST_TOKENS`); every tool answers what a route
  answers, from `ledger.Answers`.
- `internal/collect/intune` enrolls a managed fleet: it reads the run
  states of the Intune scripts `SHIP_INTUNE` names through Graph, takes the
  `tally-ship=<sha256>` line each machine's run printed, and hands the
  agents collector the machines by hash (`Collector.Enroll`). A failed read
  keeps the last machines; a hash two machines report is neither's.
  `SHIP_TOKENS` wins for a hash it names. The release's `ship` job
  publishes the shipper binaries this is for (`ship-<version>`).
- `internal/pool` adds the subscriptions collector's limits into one pool
  per provider and scope and projects it; pure, read from Prometheus.
  `capacity.go` is the same limits by day: points offered, spent, and left
  unspent at a reset (a reset is a reset time that moved on after it came,
  so a second's jitter is none), and each provider's hours exhausted.
- `internal/estate` adds the collectors up: cost per month by category, each
  namespace's share of the cluster hosts' power (half by requested CPU, half
  by requested memory), right-sizing (the workloads by verdict and what
  each change frees or adds against the cluster's room, by the same
  split; then servers and Advisor's VMs), and the CI view
  (`ci.go`): each repository's share of the self-hosted runners' pool, by the
  same split, beside what hosted runners bill. The self-hosted share is
  already in `power` or `cloud`; only the hosted bill is the `ci`
  category. A request is what `kubernetes.Resources` reads, sidecars
  included; every query of requests or limits goes through it.
- `internal/catalog` writes each namespace's `cost_per_month` and
  `cost_updated` onto its `k8s_namespace` entity in Orrery, through
  platformkit's `orrery` client, when `ORRERY_URL`, `ORRERY_TOKEN`, and `ORRERY_CLUSTER` are
  set. It runs as the collector `catalog`. Every write is enrich mode
  (`EnrichOnly`): tally never creates, owns, or keeps alive a namespace. A
  round whose inputs are stale (`Stale`) writes nothing. `uses.go` is the
  second writer, `uses`: each plugin's and plugin skill's use and cost
  (`agents.SkillCosts`: the replies it drove and its listing in every
  request of a machine that has the plugin) over 30 days
  onto the entities `ORRERY_USES` names, listed with the read token and
  written in enrich mode, beside `installed_computers`: on how many
  machines that still ship the plugin is installed, a skill taking its
  plugin's. It writes every entity of a template's shape, a
  zero for one nothing used, and never one of another shape. A plugin and a
  skill are found from a use's name alone (`Use.Plugin`).
- `orrery.yaml` at the root says what this repository builds: the service,
  its pillars, the APIs it provides and calls, and its logo, `logo.svg`.
  The forge reader reads it from the repository and writes it into the
  catalog; the app never writes it itself.
- `internal/server` answers on two ports, each the kit's `guard.Port`: a
  route is shut to a stranger until its pattern is on the port's public list
  with a reason, and `shut_test.go` walks every route. The session port (8080) is the
  board, `GET /v1/costs`, `GET /v1/agents`, `GET /v1/agents/days`,
  `GET /v1/agents/spend`, `GET /v1/agents/orchestration`, `GET /v1/pools`, `GET /v1/burn`,
  `GET /v1/gateway/keys`, and the
  browser telemetry relay; it trusts the front door's `X-Forwarded-Email`
  and `X-Forwarded-Groups`, so only Traefik may reach it. The API port
  (8081) is `/healthz`, `POST /v1/usage`, `DELETE /v1/usage`, by
  which a shipper withdraws all its machine posted, and
  `GET /v1/cost/days`, `GET /v1/cost/forecast`, `GET /v1/cost/diff`,
  `GET /v1/cost/explain`, and `GET /v1/cost/months`
  and the MCP tools at `/mcp` to a cost token, `GET /v1/gateway/keys` to
  a gateway reader's token (`GATEWAY_TOKENS`, a detail reader),
  `GET /v1/runs/{run}` to a run reader's token (`RUN_TOKENS`, such as a
  Vantage hub's), which prices any machine's run,
  `GET /v1/machine/burn`, what a job takes of each Claude limit window,
  or one of the machine's runs (a person asks `GET /v1/burn` on the
  session port, and names no run),
  `GET /v1/machine/headroom`, what an app on a machine can draw on
  (`pool.Machine`: the rotation, the pools that apply to its models, and
  one number for how close it is to nothing), and `GET /v1/runs/{run}`,
  what one of the machine's runs cost, which `tally ship cost` prints;
  all of them trust a shipper's bearer token.
  `GET /v1/views/{view}` trusts only a view token, and sees only the
  machines it names. What of agent work a person sees is
  `Report.Limit`: spend by user needs `DETAIL_ROLE`, the work and its
  conversations need `ADMIN_ROLE`, and everyone else gets totals and
  models. Spend by item, scope, and agent names no person, so every tier
  sees it; an agent's host is a machine, so only the detail tier sees it,
  as it alone sees who used a pool (`pool.Unnamed`)
  (`SpendReport.Limit`). A new view of agent data decides which tier it belongs to.
- `internal/server/static` is the board, plain scripts with no build:
  `app.js` is the core (formatting, the router, the rail's index, the
  shared pool chart, telemetry), `estate.js` the Statement view, and
  `agents.js` the Agent work view; each view registers itself on
  `window.tally`. The board keeps one ledger rule: a list's bars are
  shares of its section's total, a money column takes one precision
  (whole dollars once any line reaches $100), and a time keeps its parts
  on one line.
- `openapi.yaml` at the root defines every `/v1` route, and `orrery.yaml`
  names it as the `spec` of both the costs and the usage APIs. Tests in
  `internal/server` fail while it and the routes `server.go` registers
  differ, or while `orrery.yaml` names another spec or a missing logo;
  change them together.
- platformkit (`github.com/orchard-suite/platformkit`) is the shared plumbing:
  `door` gates every session route on `REQUIRED_ROLE`, the bare role
  (`Viewer`); `telemetry` is JSON logs with `trace_id`, OTLP,
  `tally.build_info`, the process metrics, and the instrumented ports;
  `faro` is the browser relay and `tally.browser.batches`. tally keeps no
  copy of any of them. Metric names are a contract with the dashboards and
  alerts an estate builds on them; a rename is a breaking change.
- `deploy/macos/tally-ship.plist` is the shipper's launch agent, written by
  `make install-ship`.

## Rules

- A collector exports low-cardinality labels only: a namespace, a workload,
  a host, a provider, an account, a resource group, a service. Never a pod,
  a path with an id, or a timestamp.
- A collector that cannot read its source fails its round and keeps its
  last snapshot; it never exports a zero as a reading.
- Right-sizing judges what a person sizes and what runs now: a pod's
  owner folded up to its template (a CronJob, a runner set), never a pod
  or a single run. Memory is sized to its peak and CPU to its p95 of the
  pods that ran `SteadyLife` (every pod where none did); trouble (kills
  under the limit in force now, a limit's grip) outranks every size. A
  shrink never goes under the lookback's use. Advice is a size a manifest
  can hold: floored, rounded, and never a request over its limit.
- A pod is counted as the scheduler counts it (`Workload.PodSize`,
  `kubernetes.PodRequests`): the larger of its largest startup container
  alone and its other containers, sidecars with them, together. Room is
  by node pool (`pools.go`): nodes by their keep-off taints, what every
  pod there asks, and the pools each workload may land in.
- A window query about workloads' pods (or Jobs) belongs in
  `kubernetes.Parted`, where every selector of a pod's series takes the
  scope and the part (`Part.On`): the scope (`ScopeOf`) is the pods of
  the workloads that run now, each by namespace and the exact names its
  kind's controller gives its pods (`podPattern`), so a CI job's pod, a
  one-off Job's, or a namesake's (`app-worker`'s beside `app`'s) never
  reaches its window query. The owner map takes the part's pods and also
  their owners (`Part.Owners`), so a pod joins only to its own workload,
  in one part. Never match a workload, a plugin, or a path by the start of
  its name alone. A query a Prometheus refuses for its cost or cannot answer in
  time (`promapi.TooLarge`) is asked in parts (`kubernetes.Ask`): by
  workloads, then by the end of one workload's pod names. Parts merge
  only by max and sum; a question about now stays in
  `kubernetes.Queries`. A part refused at the depth cap skips its
  workloads (`Ask`'s skipped parts): they are left unsized
  (`Workload.Unsized`, sizes kept, no use or verdict), the round goes on,
  and the plan keeps their root part. A last size (`kubernetes.Last`) is
  asked only for workloads with no pod running now, newest slice first
  (`Slices`, doubling), and only in the slice `Seen` found them in. The
  runners collector reads every pod question in six-hour slices instead.
- A new upstream that is paid or rate-limited counts every request through
  `Instruments.Upstream` with `ok`, `refused`, or `failed`.
- Every shaping function is pure and tested on a fixture under `testdata/`.
  No real names or emails in fixtures.
- Never let a header set identity on the API port, never add a session
  route that skips the person check.
- Logs are JSON lines on stdout. Log both branches of a decision about who
  is let in.
- No continuously repainting CSS animations. No em dashes or en dashes in
  prose.
- `VERSION` is the version of record; never edit it, the manifest, or
  `CHANGELOG.md` by hand.
- The top third of a page shows what the page is for (Orchard decision
  4030): a title, a line of facts, and a line of controls at most sit
  above it, and an alert is one line. `internal/server/page-tops.json` lists every
  page, what it is for, and where that starts, and `TestPageTops` fails
  when a change adds to a page's top or draws a page that is not listed.
  Put the addition below, in a menu, or on a line already there. A new
  page gets its `path`, `for`, and `at`, then
  `PAGE_TOPS=write go test ./internal/server -run TestPageTops`. Never raise a
  count by hand. A page over the limit names what will fix it in `owed`.

## Delivery

Agents push to main.

Commit on `main` and land with `make land` (`make land BRANCH=<branch>` from
a worktree). It runs `release-damnit land`, which runs the config's check
(`make check`) on exactly what lands and signs a landing proof that the
release verifies. CI runs the
same check on every push and pull request (`test.yml`); the release calls
it first, then versions every `feat` and `fix`, tags it, and builds
`ghcr.io/orchard-suite/tally:<version>` for `linux/amd64` and the shipper
artifact `ghcr.io/orchard-suite/tally:ship-<version>`.

A Mac runs the shipper as a launch agent (`make install-ship`, label
`SHIP_LABEL`, default `tally.ship`). After a change to `internal/ship`,
`internal/agents/wire.go`, or `cmd/tally`, run `make install-ship` once the
release that carries it is live, so the Mac posts with the new build. Its
log is `~/Library/Logs/tally-ship.log`.

Last, the release moves the branch `released` to its commit, fast-forward
only, once everything it publishes is signed (`released.yml`). An estate
deploys the version `VERSION` names at that branch.

## Checks

```bash
make check
```

Run it before every commit; `make land` runs it again on what lands, and
CI runs it on every push. It needs Go (see `go.mod`).
