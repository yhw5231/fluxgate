# Fluxgate

Fluxgate is a lightweight, independently deployable Go gateway that reads the existing upstream SQLite configuration and provides OpenAI-compatible and Claude Messages proxy endpoints — chat, responses, messages, embeddings, images and video — with bounded server-side retries, priority-then-weight routing, per-key concurrency limits, proxy selection, and persistent circuit-breaker state. A line can also state which conversational protocol its upstream really speaks, and the gateway translates between Chat Completions, the Responses API, and Claude Messages when a caller used another one. It ships with an embedded management console that both shows the running state and edits that configuration: upstreams with their priorities, weights, keys and models, the routing the gateway derives from them, client keys, proxy profiles, and the retry, failover, and circuit-breaker policy the gateway applies while it runs.

This repository is where the standalone **UniGate** gateway (formerly `cline2api-go`)
was merged into Fluxgate. UniGate's account-facing capabilities now live in this
gateway's own architecture and console rather than beside it:

- **Client profiles** — the gateway's own build identity, 24 header presets and
  five pass-through profiles, with manual or daily release checks for 29 channels.
- **Usage accounting** — upstream-reported prompt and completion tokens accumulated
  by calendar day and channel, with daily and overall totals.
- **Account health probes** — a small arithmetic question sent through a line's own
  credential, on a startup sweep, after an idle interval, and when a line comes back
  from a cooldown.
- **Internal-provider pins** — pin one model of one upstream to the providers behind
  it, with a probe that discovers them and a per-provider validation.
- **IPv6 proxy pools** — one leased exit address per upstream account, kept stable
  across restarts.
- **A console laid out by function** — 监控, 渠道, 访问, 系统 — instead of the flat
  page lists both projects had.

`INTEGRATION.md` records the merge itself: which capability came from which project,
how the two data models map onto one SQLite file, and what is deliberately still
ahead.

## Requirements

- Go 1.23 or later
- An existing upstream SQLite database containing the required site, account, token, route, channel, downstream key, proxy profile, and settings tables
- Optional: an IPv6 proxy pool management endpoint, when upstream accounts need
  their own outbound addresses

The gateway uses the pure-Go `modernc.org/sqlite` driver, so normal builds do not require CGO.

## Build

From the repository root:

```powershell
go mod download
go build -o fluxgate.exe ./cmd/fluxgate
```

Linux and macOS:

```bash
go mod download
go build -o fluxgate ./cmd/fluxgate
```

## Start

The only environment variable normally required is the path to the existing upstream SQLite database.

PowerShell:

```powershell
$env:FLUXGATE_DATABASE_PATH = "..\data/hub.db"
$env:FLUXGATE_ADDRESS = ":8081"
go run ./cmd/fluxgate
```

Linux and macOS:

```bash
export FLUXGATE_DATABASE_PATH=../data/hub.db
export FLUXGATE_ADDRESS=:8081
go run ./cmd/fluxgate
```

The default address is `:8081`, and the default database path is `../data/hub.db` relative to the process working directory.

## Container deployment

The repository includes a multi-stage `Dockerfile`, a hardened `compose.yaml`, a `.dockerignore`, and an `.env.example` configuration template. The steps below cover the full path on a fresh machine: install the toolchain, clone the repository, place the database, configure the environment, then start and verify the service.

### Prerequisites

- Docker with the Compose v2 plugin — verify with `docker compose version`:
  - Windows and macOS: install [Docker Desktop](https://docs.docker.com/desktop/).
  - Linux: install [Docker Engine](https://docs.docker.com/engine/install/) together with the `docker-compose-plugin` package.
- Git — verify with `git --version`.
- The existing upstream SQLite database file (`hub.db`) from the current management server.

### Get the code

Clone the repository and enter the project directory (the clone creates a `fluxgate` folder):

```bash
git clone https://github.com/yhw5231/fluxgate.git
cd fluxgate
```

Every command below runs from this directory. If you already have a checkout, update it instead:

```bash
git pull
```

### Prepare the database

The gateway reads an existing upstream SQLite database. Create the local data directory and place the database at `data/hub.db`:

```powershell
New-Item -ItemType Directory -Force data
Copy-Item "..\data/hub.db" "data/hub.db"
```

On Linux or macOS:

```bash
mkdir -p data
cp ../data/hub.db data/hub.db
```

If no database file exists yet, the gateway creates it together with the full configuration schema and starts healthy with an empty configuration, so a first deployment comes up before any upstream data is placed; copying the management server's `hub.db` brings the real sites, routes, and downstream keys. A database that contains only part of the schema is treated as a wrong or truncated file and refuses to start with the tables it has and the ones it lacks. A database that carries every table but predates a column the console writes — `downstream_api_keys.allowed_site_ids` on a copy taken before 限定上游 existed, or `sites.upstream_api` on one taken before 接口类型 did — is brought up to the current shape in place instead: the column is added as a nullable one, so rows written by the older application keep meaning exactly what they did.

The image fixes the data-directory ownership automatically: the container starts briefly as root with only the `CHOWN`, `SETUID`, and `SETGID` capabilities, the entrypoint hands the mounted directory (and everything inside it) to the runtime user and group ID `10001`, and the gateway then runs unprivileged. No manual `chown` is required, even when Docker created a missing host directory as root. New database files are created with mode `0600` (`umask 077`).

Manual steps are only needed in two cases:

- **SELinux** (CentOS/RHEL/Rocky): ownership is correct but the label is not. Enable labeling for the mount (`selinux: z` on the Compose bind mount, or `:Z` in `docker run`) and run `sudo chcon -Rt container_file_t data` once.
- **Explicit non-root startup** (`docker run --user 10001:10001` or a Kubernetes `securityContext`): the entrypoint skips its root phase, so the directory must already be writable by that identity.

To check the directory on the host at any time:

```bash
ls -ln data   # third and fourth columns should be 10001 10001
```

> **Keep the gateway the only writer of this file.** SQLite requires all
> processes that write one database to share the same host and locking
> primitives. A bind mount on Docker Desktop reaches the file through a VM file
> share, and two processes writing through it can corrupt the database: the
> symptom is an `integrity_check` failure such as a missing index entry or a
> duplicated primary key. Verified combinations:
>
> | Writer(s) | Result |
> | --- | --- |
> | Gateway only | clean, across restarts |
> | Host process only | clean |
> | Gateway **and** a host process at the same time | corrupt within a few rounds |
>
> Run the gateway against its own database copy, or run every writer on one side
> of the boundary, when another application also updates the same SQLite file.
> The gateway refuses to start on a damaged file unless
> `FLUXGATE_INTEGRITY_CHECK=false` is set.

### Configure the environment

Copy the example configuration:

```powershell
Copy-Item .env.example .env
```

On Linux or macOS:

```bash
cp .env.example .env
```

`FLUXGATE_ADMIN_PASSWORD` is optional: leave it empty and the gateway creates
`admin` / `admin` on first start, forcing a password change at first sign-in. Set it to
choose that initial password yourself, in which case the account is ready to use with no
forced change, because the password is one you picked rather than a published default.
Either way the variable has no effect once the account exists, so it can be removed from
`.env` afterwards.

`FLUXGATE_MANAGEMENT_TOKEN` is optional and no longer used for console sign-in. Set it
only if scripts or automation need to call the management endpoints directly. Generate
one with OpenSSL (available in Git Bash on Windows and on Linux):

```bash
openssl rand -hex 32
```

Adjust `FLUXGATE_HOST_PORT` (default `8081`) and `FLUXGATE_DATA_DIR` (default `./data`)
only if the defaults do not fit.

### Deploy with Docker Compose

Build and start the service:

```bash
docker compose up -d --build
```

Check its state and logs:

```bash
docker compose ps
docker compose logs -f gateway
```

Verify the health endpoints:

```bash
curl http://127.0.0.1:8081/healthz
curl http://127.0.0.1:8081/readyz
```

Open the management console at `http://127.0.0.1:8081/console/` and sign in. A gateway
with no administrator accepts `admin` / `admin` once and then requires a new password.

Stop the service without deleting the mounted database:

```bash
docker compose down
```

By default, Compose publishes host port `8081`, mounts `./data` at `/data`, and configures the gateway to use `/data/hub.db`. Override the host port or data location in `.env` with `FLUXGATE_HOST_PORT` and `FLUXGATE_DATA_DIR`.

The Compose service runs with a read-only root filesystem, drops all Linux capabilities except `CHOWN`, `SETUID`, and `SETGID` (used only by the startup entrypoint to repair data-directory ownership before dropping to the unprivileged gateway user), enables `no-new-privileges`, uses a temporary `/tmp`, persists the SQLite database through a bind mount, and includes an HTTP health check.

### Container networking

The service is pinned to Docker's default bridge network (`network_mode: bridge`), so Compose does not create a project network for it, and it must stay that way. A self-created bridge brings its own networking with it — an embedded DNS resolver plus its own forwarding and NAT rules — and if any part of that does not work on the host, the container has no working outbound path even though the host does. Name resolution either goes unanswered or the container's packets leave and are silently dropped, and the console then reports every upstream as unreachable — `无法连接该上游 ... context deadline exceeded` — while `curl` on the host answers the same address instantly. The default bridge reuses the host's existing network, so the container behaves the way the host does.

When an upstream is reported as unreachable, compare the two paths before changing any gateway setting:

```bash
curl -sS -m 20 -o /dev/null -w '%{http_code} %{time_total}\n' https://upstream.example.com/v1/models
docker exec fluxgate wget -T 20 -O /dev/null https://upstream.example.com/v1/models; echo "exit=$?"
```

An HTTP status in both cases means the address and the credential are worth checking instead; an exit code of `8` from `wget` is also a successful connection (the server answered an error), whereas a hang is the container's outbound path.

### Upgrade an existing deployment

Pull the latest code and rebuild the image in place. The SQLite database lives in the bind-mounted data directory, so it survives both steps:

```bash
git pull
docker compose up -d --build
docker compose ps
```

An upgrade that changes the shape of a gateway-owned table brings the database up to it
at startup: a missing column is added, and the circuit file is migrated to the identity
the release expects (see [Circuit-breaker settings](#circuit-breaker-settings)). Nothing
has to be run by hand, and a line that was held out of rotation stays held.

### Deploy with Docker directly

Build the image:

```bash
docker build -t fluxgate:local .
```

Run it with a persistent database directory:

```bash
docker run -d \
  --name fluxgate \
  --restart unless-stopped \
  --network bridge \
  --read-only \
  --tmpfs /tmp:rw,noexec,nosuid,size=16m \
  --security-opt no-new-privileges \
  --cap-drop ALL \
  --cap-add CHOWN \
  --cap-add SETUID \
  --cap-add SETGID \
  -p 8081:8081 \
  -v "$(pwd)/data:/data" \
  -e FLUXGATE_ADMIN_PASSWORD="replace-with-a-strong-password" \
  fluxgate:local
```

`--network bridge` is explicit on purpose: the container has to resolve upstream names the way the host does. Do not move it onto a network you created yourself — see [Container networking](#container-networking).

### Validate container configuration

Validate the resolved Compose model before deployment:

```bash
docker compose config
```

Build the image independently when troubleshooting the build pipeline:

```bash
docker build --pull -t fluxgate:local .
```

## Git management

This directory is an independent Git repository whose default branch is `main`. Runtime databases, local environment files, secrets, binaries, coverage output, temporary files, and editor metadata are excluded by `.gitignore`.

Review and create the initial commit after validating the project:

```bash
git status
git add .
git commit -m "chore: initialize standalone gateway project"
```

Add the project remote when it is available:

```bash
git remote add origin YOUR_REPOSITORY_URL
git push -u origin main
```

Do not commit `.env`, SQLite database files, private keys, or generated binaries. The sanitized `.env.example` file is intentionally tracked as the configuration template.

## HTTP endpoints

Operational endpoints:

- `GET /healthz`
- `GET /readyz`

Management console:

- `GET /console/`

The management console is a self-contained, embedded web UI served directly by the
gateway binary. It requires no separate build step, static file directory, or Node
runtime. Open it in a browser, sign in with the administrator account, and the
dashboard shows gateway readiness, uptime, the revision the binary was built
from, circuit-breaker state, upstream lines, routable models, and the record of
the requests it served, refreshing itself every ten seconds. It opens in the
scheme the browser prefers, light or dark, and the sun/moon button in the top bar
switches between the two at any time; that choice is remembered for the next
visit. The interface is
in Simplified Chinese; the endpoints it calls are unchanged, and the gateway's own
error codes stay stable for automation while the console renders them in Chinese.

### Managing the configuration from the console

The console is also where the configuration is edited. Its main view is 上游
(upstreams): one row per upstream service, holding everything that upstream needs
— a name, an API address, a priority, a weight, request headers, an optional
proxy, its keys, and the models it serves. Adding an upstream and picking its
models is all it takes to route them; the routes appear by themselves. Every
accepted write reloads the configuration and hands the result to the routing
engine, so an upstream added in the console serves traffic on the next request.

The console is laid out by what each page is for. A sidebar carries four groups —
监控 (概览, 用量, 探测, 请求记录), 渠道 (上游, 路由, 渠道固定), 访问 (客户端密钥, 代理,
代理池), and 系统 (设置) — and the top bar names the group and the page on screen, so a
page
is placeable without reading the whole sidebar. On a narrow screen the sidebar
becomes a wrapping row above the content, so a table keeps the width it needs.

The views are 概览 (the live dashboard), 用量 (what the served requests cost in
tokens, by model, upstream, and client key), 探测 (the lines that can be checked, each
with its model and newest result), 上游 (upstreams), 路由 (the routing table
the gateway derived), 渠道固定 (the internal providers a model is pinned to),
请求记录 (the record of served requests), 客户端密钥 (client
keys), 代理 (proxy profiles), 代理池 (IPv6 proxy pools and the leases the gateway
holds from them), and 设置. The settings view is
grouped by function and shows one group at a time: 账号 (the administrator
account), 运行策略 (the runtime policy), and 客户端指纹 (the built-in client
fingerprint presets with their evidence).

The 路由 view answers one question per model and shows the details behind it. A
collapsed row is a model and its headline: which upstreams serve it, how it is
matched, how many lines it has, and how those lines currently stand (可用 / 冷却 /
已熔断 / 已停用, with the counts). Expanding it lists the lines themselves — one per
upstream key — with the upstream, the masked key, the model name that upstream knows,
the priority, the weight, the state, and the remaining cooldown counted down to the
second. The priority column shows the line's own, and the upstream's when it is not
the default, because the gateway compares the upstream's first. A line the gateway is
holding out of rotation can be brought back from there (恢复), which clears every
circuit that can hold it. The view refreshes itself every ten seconds, like 概览,
because a line's state changes without an operator doing anything.

The 上游 view shows the same lines from the upstream's side. The priority and the
weight are both edited in place: type a number in the row, press Enter or 保存, and
the change is stored and applied for the next request. A 线路状态 column summarizes
how that upstream's lines currently stand, and expanding a row lists them. 检测
checks one upstream on the spot — one small request per key it can ask about, answered
while the operator waits, with the number of healthy lines in the notice and the full
results under 探测 — and 检测全部 starts the background sweep of every line instead.
复制 copies an upstream, keys included, under a name the operator types in the dialog
that asks for it; the copy is a separate upstream with its own lines, so it can be given
other keys, another address, or a lower priority without touching the original. The
帮助 button opens the field-by-field explanation of the upstream form, which is
deliberately not printed in the form itself: the editor is a form to fill in, and what
each field means lives one click away, in a dialog that scrolls on its own.

Each row states the upstream's conversational protocol on a second line under its name
(`/v1/responses`, `/v1/messages`, or 跟随 for the caller's own), and the address is
allowed to wrap rather than being cut short: the tail of an address is what tells two
upstreams apart. Both are width decisions as much as editorial ones — the upstream table
is the widest the console has, and a row that fits is a row whose 检测, 复制, 编辑 and
删除 stay on screen. The content column is therefore as wide as the screen allows (up to
1920px), and the sidebar folds above the content below 1660px, which is the point at
which the table would otherwise start wrapping every row into three lines.

The upstream form is built around the things that actually vary between
upstreams:

- **The address is completed, not corrected later.** A trailing slash is dropped and a
  bare host is completed to its versioned API root, so `https://api.example.com`,
  `https://api.example.com/`, `https://api.example.com/v1` and
  `https://api.example.com/v1/` are stored as one address; a full endpoint pasted from a
  provider's documentation (`…/v1/chat/completions`) is trimmed back to the version root.
  A path the operator wrote is kept as written, because an upstream may be mounted under
  one (`https://example.com/openai`), and the probe tries both the versioned and the bare
  listing path for whichever address it is given.
- **The conversational protocol can be stated.** 接口类型 names what an upstream's
  conversational endpoint really is. 跟随下游 (the default) sends the caller's own path
  through, which is how every upstream was reached before the setting existed;
  `/v1/chat/completions`, `/v1/responses`, or `/v1/messages` makes the gateway call that protocol
  even when the caller used another one. The request is translated on the way out and
  the answer on the way back, including a streamed answer event by event. All three
  conversational endpoints support two-way conversion: `/v1/chat/completions`,
  `/v1/responses`, and `/v1/messages`. The translation carries text, images, function
  calls and tool results, supported output formats, token budgets, and usage. Embeddings,
  images-generation endpoints, and videos keep their own paths and payloads.
- **Keys are pasted in one go.** One key per line, as many as needed. The stored
  keys are shown masked and are matched by position: an untouched line keeps the
  key it stands for, a changed line replaces it, an added line is stored, and a
  removed line retires that key.
- **Key selection has two modes.** 可用优先 (available first) prefers the first key
  and moves to the next one only when it fails or is cooling down; 加权随机
  (weighted random) spreads requests across every key in proportion to its weight.
- **A key can be limited to a number of requests at a time.** 密钥并发 is how many
  requests one key of that upstream may carry at once. Set to 1, every key serves one
  request at a time and the next one waits for it to finish; an empty value, which is
  the default, leaves the keys unlimited. The allowance belongs to the key rather than
  to a model, so one key serving several routes shares the one limit. A request is
  placed on a key that has room, and when every key of the model is at its limit the
  request waits for a slot instead of failing: the wait is bounded by the caller, so a
  client that hangs up leaves nothing queued. The slot is held for as long as the
  answer lasts — for a streamed answer until the stream ends — so a key of concurrency
  1 never has two upstream requests open, and a retry on the same key hands its slot
  back before the next attempt. The gateway's own probes — the account health check,
  the model listing, and the provider discovery — are not counted: they are checks
  rather than traffic, and a key that is merely full must not be reported as a broken
  one.
- **Client profiles.** In 上游, clear 客户端指纹 to keep the caller's own client
  headers. The five pass-through entries (`codex-desktop`, `codex-tui`,
  `codex-vscode`, `omp`, `grok-cli`) also preserve these headers and identify a
  release channel. Another 24 presets record a snapshot of header values and
  label their evidence 已核实 (verified), 部分核实 (partial), or 未核实 (unverified).
  `codex-desktop-win` is the verified Windows Codex Desktop snapshot, listed
  directly above Codex CLI (`codex`); it sends that desktop app's `originator`
  and `User-Agent` instead of keeping the caller's, while a recognized native
  Codex request still keeps its own version and session metadata.
  When the selected profile matches a recognized native client such as Codex or
  OpenCode, forwarding preserves the client's version and session metadata. In
  particular, the legacy OpenCode 1.x snapshot does not replace native OpenCode
  2.x metadata. Explicit upstream header rules still take precedence, and the
  gateway applies the upstream credential separately. Client recognition does
  not authenticate a caller or change upstream access restrictions.
- **Use one gateway identity.** Choose 上游 → 客户端指纹 → Fluxgate 统一版本
  (`fluxgate`) for each upstream that accepts the gateway's own identity. On
  forwards, probes, model listing and scheduled model sync, Fluxgate sets
  `User-Agent`, `Originator`, `X-Client-Name` and `X-Client-Version` after applying
  custom rules. It removes conflicting client version headers while preserving
  session and request IDs. The version identifies the running gateway build.
- **Check client releases.** In 设置 → 客户端指纹 choose 检查最新版本 for an
  on-demand check. For unattended updates, enable 自动检查客户端版本 in
  设置 → 运行策略 → 客户端版本. With no prior check, Fluxgate checks immediately.
  The next automatic check runs 24 hours after the last network check, including
  manual checks and failed attempts. SQLite preserves this schedule and the last
  successful releases across restarts. Expand a row to see the source and results.
  New releases on existing channels need no gateway rebuild or restart.
  Checks use fixed public HTTPS sources, including npm, GitHub, extension
  manifests and vendor feeds. Codex CLI and TUI share a release, Desktop tracks
  macOS for the `codex-desktop` pass-through and Windows for the
  `codex-desktop-win` snapshot, and the VS Code extension may include preview
  builds. Cursor tracks Windows stable, Trae tracks Windows x64 in China, and
  WorkBuddy tracks WinGet.
- **Send a release reference.** If an upstream supports it, select 在线参考渠道
  in the same policy section. All upstreams using `fluxgate` then send
  `X-Fluxgate-Release-Reference` as `<channel>/<version>` from the first successful
  check onward. A new result takes effect on the next request. This is separate
  from the actual gateway build and the other client presets. Checks do not install
  software or update callers. For `client_not_allowed`, check the actual client's
  version and interaction mode against the upstream's requirements.
- **Models are picked, not typed.** 获取模型 asks the upstream itself for its model
  list, so the operator selects from what it really serves; a model can also be
  typed in by hand. A listing entry names one model: the name is read from the
  entry's identifier (`id`, or `model`/`name` when that is all an entry carries), and
  a display label a platform writes beside the identifier is not offered as a second
  model — it is what that platform's own console shows, not a name it would accept.
  A picked name is filed under the model's canonical name — the part after any
  `channel/` path, after the channel group a platform writes before a colon, without a
  known `:variant` suffix, lowercased — so `cline-free/deepseek-v4.1-flash:free`,
  `DeepSeek-V4.1-Flash` and `cn:deepseek-v4.1-flash` are one model exposed once, and the
  spelling the upstream listed is carried as the name to send it: a model picked as
  `cn:deepseek-v4.1-flash` is exposed as `deepseek-v4.1-flash` and still sent to that
  upstream as `cn:deepseek-v4.1-flash`. Each selected model takes an optional upstream
  model name, prefilled with that spelling and editable, so it can be pointed somewhere
  else. The exposed model name is also editable; renaming it keeps the upstream
  name, and manually adding a model accepts both names together. Asking again matches
  entries by their upstream model names so custom exposed names and their selections
  are preserved, and rebuilds
  the list from the answer: a model the upstream now lists under a renamed channel is
  re-pointed at the name it uses now instead of keeping the one it was picked under,
  a name typed by hand is left alone, a model that has just appeared in the listing is
  left unchecked — a selection is a route, and a name that merely showed up is not the
  operator asking for it, so 全选 (select all) and 反选 (invert) are what turn a fresh
  listing into routes, over the rows the filter shows — and one the upstream no longer
  lists is kept, marked 上游未列出 and
  deselected — left selected it would be a route that cannot be reached, and dropped
  outright it would be a choice taken away before the operator saw it. A model the
  upstream keeps listing keeps the choice the operator made for it. The
  probe goes out the way a real request to that upstream would: through the proxy
  in the form, or the default proxy profile when the form leaves it open, and the
  answer names the address that served the listing. A probe that fails says which
  address it tried, which way the request left the gateway, and what the error was,
  so a wrong address and a missing proxy can be told apart.
- **自动同步模型列表是可选的。** 在上游开启「自动同步模型列表」后，网关会先用该上游的第一把密钥获取完整模型列表；新出现的模型会自动加入并启用，上游不再返回的模型会自动移除。同步失败、返回错误状态、分页不完整或无法识别的响应都不会覆盖现有列表；已有的模型映射会尽量保留，通道名称变化时更新为上游当前返回的名称。手动取消勾选的模型会在下一次同步时恢复。同步周期在「设置 → 运行策略 → 模型同步」中设置，默认每 30 分钟一次；保存上游或开启开关后会立即触发一次同步。
- **Routing is derived.** Selecting a model creates its route and one line per key;
  deselecting it removes them once no other upstream serves that model. A route the
  operator wrote by hand through the API is never pruned by a console edit.

### Pinning the internal providers of a model

Some upstream gateways serve one model from several internal providers and choose
between them per request. An operator who needs one of them — the one that actually
answers, or the one that is cheaper — pins it under 渠道固定. A pin is one row per
upstream and model, and the gateway writes it into the chat-completions body:

- **严格固定 (strict)** gives each pinned provider its own exclusive attempt, in the
  configured order: the first attempt names the first provider, a retry names the
  next one, and the request never reaches a provider outside the list. Once the list
  is exhausted the last provider keeps the request, because a further attempt on a
  provider the operator did not pin would defeat the pin.
- **固定优先 (preferred)** sends the whole ordered list as a preference order and lets
  the upstream choose inside it, which keeps the upstream's own failover.

排序 by cost, ttft, or tps asks the upstream to order the providers it may use; an
empty value leaves its own order alone. 排除 removes a provider from the list — the
upstream has no exclude field, so an exclusion is expressed by not writing that
provider at all.

The upstream's pipeline decides where the pin goes: a direct (OpenRouter-shaped)
gateway reads `provider.only` / `order` / `sort` at the top level, a planner
(Vercel-AI-gateway-shaped) one reads `providerOptions.gateway.*`. Left blank, both
shapes are written and each gateway ignores the fields it does not know; setting the
pipeline to the one the upstream speaks writes only that one. The body is merged
rather than replaced: provider fields the caller sent stay as they were, and the
model name, messages and every other field travel unchanged.

A pin applies to `POST /v1/chat/completions` only. Pins are stored in the
gateway-owned `gateway_model_pins` table and edited through the same configuration
api as everything else — `POST /management/configuration/pins`,
`PUT /management/configuration/pins/{id}`, `DELETE /management/configuration/pins/{id}`
— with `site_id`, `model`, `mode`, `providers` (a JSON array), `exclude`, `sort` and
`pipeline`. A pin that names no provider and no sort order is refused, because it
would be stored and never do anything, and deleting an upstream deletes its pins.

#### Asking the upstream which providers exist

The provider names are the upstream's own, and an operator should not have to guess
them. `POST /management/pins/probe` with `{"site_id": 3, "model": "gpt-4.1"}` asks:

- a small request, which comes back naming the provider that served it — the
  strongest single piece of evidence, recorded as `last_provider` — and the pipeline
  the gateway speaks, if its answer carries routing metadata;
- a second request pinned to a provider that does not exist on purpose. A gateway
  that cannot route it answers with the list it could have used: a planner spells
  the list out in the error text, a direct gateway lists it under
  `error.metadata.available_providers`. That list is merged with whatever the routing
  metadata mentioned.

The pipeline and the discovered providers are written back onto the pin — the
discovered list only when the operator has not written an order of their own, so a
probe can never overwrite a deliberate choice — and the configuration is reloaded,
so the discovered pipeline applies to the next request. A probe that cannot reach
the upstream answers `502 pin_probe_failed` with the upstream's own words in
`detail`, and leaves the pin untouched.

`POST /management/pins/validate` with `{"site_id": 3, "model": "gpt-4.1",
"providers": ["alibaba", "baseten"]}` asks each named provider, one at a time and
exclusively, whether it answers now — with the same random arithmetic question the
account probe asks, so a relay that hands back a hello is not called healthy — and
answers with one classified result per provider (`ok`, `wrong_answer`,
`rate_limited`, `auth_rejected`, `upstream_error`, `bad_status`, `unreachable`).
Validation is a snapshot and is not stored: it costs the account's quota, which is
why neither action runs on a schedule.

Both actions are console actions too: the 渠道固定 table carries 探测 and 验证 per
row, and the notice says what was found (the pipeline, the provider that actually
served, how many providers were named) or how many answered.

### IPv6 proxy pools

An upstream that rate-limits by address sees every account behind one gateway as
one client. An IPv6 proxy pool buys the thing the gateway cannot make for itself: a
different outbound address per account, each reachable over SOCKS5. The gateway
keeps one lease per upstream account and remembers it, so the address an upstream
sees does not change with the gateway's uptime.

A pool is configured under 代理池: its management address (`admin_url`), the token
that authorizes those calls, the SOCKS5 host (empty means the same machine), the
SOCKS5 layout (`auto`, `per_ipv6`, or `multiplex`), and whether it is enabled.
测试 reads the pool's own status, which is what tells a wrong address or a wrong
token apart from an empty pool.

An upstream names one pool (代理池 in the upstream form). Every account of that
upstream — each key is an account — is given its own lease from it:

- **Two accounts of one upstream never share a lease.** That is the whole point: a
  pool exists so two keys of the same upstream do not look like one client.
- **Accounts of different upstreams may share one.** Each upstream only ever sees
  one address per account, so one lease can carry as many upstreams as it likes;
  the manager packs a new upstream onto the most loaded lease that does not already
  carry that upstream.
- **The lease id is stable**, derived from the pool and the account, so asking again
  returns the lease the account already had. The assignment is written to
  `gateway_pool_assignments`, which is why a restart does not reshuffle addresses.

The first request through an account acquires its lease. If the pool cannot answer,
that request fails: leaving through the gateway's own address instead would send the
account out from the address the pool exists to avoid, and hide the failure.

The SOCKS5 address is derived from what the pool reports. In `per_ipv6` mode each
lease has its own port (`socks5h://host:port`); in `multiplex` mode every lease
shares the pool's port and the lease id is the username
(`socks5h://user:<lease>:x@host:port`). `auto` decides from the pool's own status.
A lease's address takes precedence after an account's own configured proxy and
before the upstream's: a per-account decision is more specific than a site-wide one.

The leases are managed from the 代理池 page, which lists which account holds which
address (an account is shown as 令牌 #id or 账号 #id, never as a credential), and
through the management api:

| Endpoint | Meaning |
| --- | --- |
| `GET /management/pools/leases` | Every lease the gateway holds, with its address and the pools it came from. |
| `POST /management/pools/rotate` | `{"pool_id": 1, "owner_key": "t12"}` asks the pool for a new address on that lease. |
| `POST /management/pools/release` | Gives one account's lease back to the pool; the account acquires a new one on its next request. |
| `POST /management/pools/test` | `{"pool_id": 1}` reads the pool's status. |

Rotation is an operator's decision (换 IP on the leases table, or the endpoint
above). The gateway does not rotate on its own yet: doing so automatically on a
network failure or a 5xx needs the request path to feed failures back to the pool,
which is a later step.

An upstream added from the console is created enabled, so its lines serve traffic
as soon as it is saved. Client keys are created enabled too, and their restrictions —
排除模型 (denied models), 限定路由 (allowed routes), 限定上游 (allowed upstreams), and
排除上游 (excluded upstreams) — are picked from the routes, upstreams, and models the
gateway already holds rather than typed as JSON; a value stored by hand that is no
longer in those lists stays selected, so editing a key cannot drop a restriction by
accident. 限定上游 and 排除上游 are the two halves of one question: the allow list
narrows a key to the upstreams it names, and the exclusion list then removes from
what the allow list left, so a key with nothing in 限定上游 reaches every upstream.

Each editable table has an 添加 button, and every row has 编辑 and 删除 actions;
client keys additionally have 轮换, which mints a new value and invalidates the old
one immediately. A line that is cooling down, or disabled by a `disable` circuit, is
brought back from 概览 (where every recorded circuit is listed and can be cleared one
by one or all at once with 全部恢复) or from the line itself on the 路由 and 上游 views
(恢复), so it returns to service before its cooldown would have expired.

The circuit table on 概览 names the lines each circuit holds. A circuit filed under a
credential names every line presenting it; one that outlived its line — a key that was
replaced, an upstream whose models were all deselected, an upstream that was deleted —
cannot be filed under a line any more, and is shown against the upstream it belonged to
with （历史线路） beside it rather than as an empty cell, which would read as a
rendering fault. 恢复 on such a row clears that upstream's recorded circuits, so the
history does not accumulate, and 全部恢复 clears all of them.

A few rules the console enforces, all of them on the server rather than in the
browser:

- **Secrets are write-only.** An upstream key or client key is stored as written
  but returned as a mask showing its last four characters. The form for an existing
  row starts with the mask and leaves the stored value alone unless a new value is
  typed, so a mask can never be saved back over a credential. A client key is shown
  in full exactly once, when it is created or rotated.
- **Credential fields refuse to be filled in.** A credential input stays read-only
  until it is focused and anything that appears in it without a keystroke is cleared,
  because a browser or password manager would otherwise fill it with the console's own
  saved login and that value would be stored as a key.
- **References are checked.** A channel must name a route and an account, ids have
  to exist, and a delete is refused while other rows still point at what it would
  remove — the refusal says how many and of which kind. Deleting an upstream does
  take its credentials, its lines, and the routes that only existed for it, and the
  console reports how many went.
- **Values are typed and bounded.** Model mappings, custom headers, exclusion
  lists, and weight multipliers are validated as JSON of the expected shape; a URL
  has to be one the transport can actually use; text has a byte bound. A rejected
  field is answered with `400 invalid_configuration` carrying the field name, a
  stable `reason` code, and its parameters, which the console renders in Chinese
  and highlights on the form.
- **A write is same-origin.** The console authenticates with a cookie, so a
  state-changing request — including an upstream probe — is only accepted from the
  gateway's own origin. The management token remains accepted, because a script
  carries it in a header a page cannot set.

Every write is logged as `console_configuration_created`, `…_updated`, `…_deleted`,
`…_key_rotated`, `console_policy_updated`, or `console_breakers_reset` with the
resource, the row id, and the client address. Values are never logged, because a
write carries credentials.

The console page itself is unauthenticated so it can render the sign-in form; every
data request it makes — reads and writes alike — goes to the authenticated management
endpoints below. Sign-in issues an HTTP-only session cookie, so no credential is kept
in JavaScript-accessible storage, and the panel is served with a strict
Content-Security-Policy, `nosniff`, and framing protection. The cookie is persistent
and the session has no server-side expiry, so a sign-in survives a browser restart
until you sign out or reset the credential.

### Sign in and the default password

A gateway that has no administrator creates one on first start with the username
`admin` and the password `admin`. Sign in with those credentials and the console
immediately asks for a new password. Until that password is changed the account can
reach nothing: every data endpoint answers `403 password_change_required`, so the
well-known default is only ever good for setting a real password. The startup log
records `default_admin_account_created` when this happens.

There is no minimum length and no complexity rule. The only rejected values are an
empty password (sign-in requires one, so it could never be used again) and input
longer than 4096 bytes (a bound that keeps hashing cheap under abuse). Passwords
longer than 72 bytes work correctly: bcrypt stops at 72, so the gateway hashes a
SHA-256 of the password first and the full value stays significant.

### Change or recover the password

Change it from 设置 → 账号 in the top bar. The form requires the current password,
so a stolen session cookie alone cannot lock the operator out, and it disables
autofill so a password manager cannot silently rotate the stored credential.
Sessions survive the change, so you stay signed in.

To set the password without the console — before first use, or to recover a lost one —
use the CLI on the host that holds the database:

```bash
docker compose exec gateway /app/fluxgate admin reset
```

Or for a binary deployment:

```bash
./fluxgate admin reset --database ./data/hub.db
```

The password is read from a terminal prompt with echo disabled, so it never appears in
the process list or your shell history. `reset` clears the change-required flag and
revokes every session, because an operator running it has already chosen the password
deliberately. Related commands:

```bash
./fluxgate admin status   # report whether an account exists
./fluxgate admin create   # create the account explicitly instead of at startup
```

Set `FLUXGATE_ADMIN_PASSWORD` to supply the password non-interactively. The container
entrypoint uses it with `admin create` on first start, which is the convenient path for
Compose; the account needs no forced change because the password came from you rather
than from the published default. Remove the variable from `.env` once the account
exists.

Sign-in is rate limited per client address: after 5 failed attempts further attempts
are refused with `429` for 15 minutes, including attempts with the correct password.
Every attempt is logged as `console_login_succeeded`, `console_login_failed`, or
`console_login_locked`, and password changes as `console_password_changed` or
`console_password_change_failed`; passwords and session tokens are never logged.

Management endpoints:

- `GET /management/status`
- `GET /management/snapshot`
- `GET /management/configuration`
- `GET /management/client-profiles/versions`
- `POST /management/client-profiles/versions`
- `POST /management/configuration/{resource}`
- `PUT /management/configuration/{resource}/{id}`
- `DELETE /management/configuration/{resource}/{id}`
- `POST /management/configuration/keys/{id}/rotate`
- `POST /management/configuration/keys/{id}/reveal`
- `POST /management/configuration/upstreams/{id}/duplicate`
- `PUT /management/policy`
- `POST /management/upstreams/models`
- `POST /management/breakers/reset`
- `GET /management/requests`
- `DELETE /management/requests`
- `GET /management/usage`
- `DELETE /management/usage`
- `GET /management/traffic`
- `GET /management/probes`
- `POST /management/probes/run`
- `DELETE /management/probes`
- `POST /management/pins/probe`
- `POST /management/pins/validate`
- `GET /management/pools/leases`
- `POST /management/pools/rotate`
- `POST /management/pools/release`
- `POST /management/pools/test`
- `GET /management/session`
- `POST /management/login`
- `POST /management/logout`
- `POST /management/password`

`{resource}` is one of `upstreams`, `pins`, `pools`, `sites`, `accounts`, `tokens`,
`routes`, `channels`, `keys`, or `proxies`. `GET /management/configuration` returns every row of
each resource with secrets masked, the writable field list of each resource, the models
the gateway currently routes, the runtime policy with its field list, and the built-in
client fingerprint presets (`client_profiles`, each with its name, confidence, headers,
and evidence) and cached releases (`client_versions`, keyed by profile ID).

`GET /management/client-profiles/versions` reads the cached `client_profiles` and
`client_versions`. When automatic checks are enabled, the visible profile panel
uses this read to display updates. `POST` to the same endpoint with `{}` requests
a check and returns the same fields. Both require management credentials.
Each release entry includes `source` and, when available, `version`, `checked_at`,
`fetched_at` and `error`.
A failed check retains the last successful version and its `fetched_at` time.
Manual checks reuse successful results for 15 minutes and can retry failures
after one minute. Cache hits leave the daily schedule unchanged. Concurrent checks
share the same work. Configuration reads and forwarded requests never contact
release registries.
Release requests use the gateway process's `HTTPS_PROXY` and `NO_PROXY` settings
where applicable.

`PUT /management/policy` accepts `gateway.client_releases.automatic` (default
`false`) and `gateway.client_releases.reference` (default `none`, or a channel
ID from `client_versions`). The two settings are independent. You can schedule
checks for the console alone or send a reference from a manual check. The
reference header is omitted when disabled or until a valid result is available.

A successful configuration write answers with the stored
row and the reloaded payload, so the console repaints from a single round trip; when a
key value was minted it is returned once as `generated.key`. A create needs the fields
the resource marks as required and takes the schema default for the rest; an update
applies only the fields the request carries, so a partial update from automation never
clears what it did not mention.

A client key stays readable after it was created: `POST
/management/configuration/keys/{id}/reveal` answers with the stored value, which is how
the console's 显示 and 复制 actions work for the operator who lost one. The listing is
never unmasked — a listing is fetched on every refresh and kept in the browser, while
this answers one request for one key and is recorded in the audit log as
`console_key_revealed` with the row id and the client address, never with the value. The
gate is the one writes use: a console credential, a configured write store, and the
gateway's own origin. Upstream keys cannot be read this way; those belong to the
upstream, and the gateway is the only party that needs them.

An upstream is copied by the gateway rather than from a console form, for the same
reason: `POST /management/configuration/upstreams/{id}/duplicate` with `{"name": "…"}`
reads the stored address, keys, models, priority, weights, limits and header settings,
and creates a second upstream from them, lines included, so both are routable at once.
A copy the console assembled would carry the mask it was shown instead of the key, which
is why the name is the only thing the request has to supply. The copy is recorded in the
audit log as `console_configuration_duplicated` under its own row id.

`GET /management/snapshot` reports the running state: the routable models, the recorded
circuits, and one entry per line with its effective `enabled` flag alongside a `state`
block saying what the gateway would do with it right now — `ready`, `cooling` (with the
`blocked_until` deadline and the `cooldown_level` it reached), `disabled` (a `disable`
circuit, which only an operator clears), or `inactive` (the configuration itself holds
the line out of rotation). A circuit is filed by the credential the line presents and,
for a credential-scoped one, by the upstream that credential belongs to — one key string
used by two upstreams is two accounts, and they cool down and recover apart — so the
state is resolved per line by the gateway and the `scope` it names is where the circuit
lives; the credential itself is never part of a line's entry. Each circuit in the
`breakers` list names the lines it holds, and a credential-scoped one carries its
`site_id`, which is what a console action addresses it by. A circuit whose credential
no current line presents any more has no `lines` to name: it carries the `site_name`
of the upstream it belonged to instead, so the console can still show which upstream
the record is about without ever receiving the credential. `site_name` is a label for
display, not a claim that a line still presents the credential.

`upstreams` is the composite resource the console's upstream form writes, and the only
one whose fields are assembled from several tables. Alongside the columns of `sites` it
carries these synthetic fields: `keys` (a JSON array of strings, one per key, matched by
position), `key_mode` (`available_first` or `round_robin`), `key_cd_mode`
(`key_cooldown` or `key_model_cooldown`, how a failing key leaves rotation),
`key_concurrency` (how many requests one key may carry at once, `0` meaning unlimited),
`channel_concurrency` (how many requests one model-and-key line may carry at once, `0`
meaning unlimited), `max_conversation_turns` (the preflight cap on user turns for that
upstream, `0` meaning disabled),
`models` (the exposed model
names the upstream serves), `model_mapping` (a JSON object of exposed name to the
name that upstream knows), and `priority` (the whole number selection compares first).
Writing `keys` or `models` creates the account, the token
rows, the routes, and the channels behind them; the route ids the console created are
recorded in the settings table under `gateway.managed_routes`, so an edit prunes only
what it owns. A selected model is exposed under its canonical name — the part after any
`channel/` path, after the channel group before a colon, without a known `:variant`
suffix, lowercased — while the spelling it was picked by becomes the name that upstream
receives, so two upstreams that call one model different things meet on one route, and
one model a platform serves from two channel groups is one route with a line per group.
`priority` is stored in the settings table under
`gateway.upstream_priorities` as a JSON object of upstream id to whole number, because
it is not a `sites` column; an upstream the object does not mention has priority `0`.
`key_cd_mode`, `key_concurrency`, and `channel_concurrency` are stored under
`gateway.upstream_cd_modes`, `gateway.upstream_key_concurrency`, and
`gateway.upstream_channel_concurrency`; `max_conversation_turns` is stored per upstream
under `gateway.upstream_max_conversation_turns`. The per-key limit is shared by all model
lines presenting that upstream credential; the per-channel limit is counted
independently for each model-and-key line. Both limits can be active at once, in
which case a request must fit under both. A value of `0`, or an empty value, removes
the corresponding entry and leaves that scope unlimited. When a line reaches either
limit, the selector prefers another eligible line with capacity; if every eligible
line is full, the request waits for a slot.
The conversation-turn cap is checked after selecting a line and before contacting its
upstream. If exceeded, the gateway returns a 400 response with the observed count,
configured limit, and a compression instruction telling the client to compact its context
and retry. The gateway does not rewrite the conversation itself. Clients must explicitly
handle the action or X-Fluxgate-Action hint; an arbitrary OpenAI-compatible client is not
guaranteed to compact automatically.

For native Responses requests, the gateway records the user-turn count behind each
successful response ID, including IDs found in streamed response.created events. A
request using previous_response_id inherits that count, is pinned to the channel that
created the ID, and adds any user input in the new request. If the ID is unknown to
this gateway process, it fails before forwarding with conversation_history_unavailable
and tells the client to compact the complete history, then retry with a fresh input
and no previous_response_id. This also covers IDs created before a restart or outside
this gateway. The count index is in memory and
expires after 24 hours, so clients should be prepared to compact when a chain is unknown.

The gateway also proxies POST /v1/responses/compact to a Responses-speaking upstream
without applying the turn cap to that compaction request. The client must send the full
input history, including the pending input, to the compact endpoint. It then starts a new
/v1/responses request from the returned compacted input without previous_response_id.
If the client does not retain the history, or the upstream does not implement the compact
endpoint, the client must compact locally and send the compacted input itself. The
gateway retains only response IDs and turn counts, not conversation content. Neither
the error hint nor endpoint makes an unmodified client compact automatically; the client
must implement that retry behavior.
The tables themselves remain addressable one by one for a detail the form
does not show, such as a forced endpoint or a per-key proxy.

`PUT /management/policy` stores runtime policy overrides. `POST
/management/breakers/reset` clears recorded circuits using these scopes:

- `all` clears every recorded circuit. An empty JSON object retains the same behavior.
- `circuit` with the opaque `circuit_id` from the snapshot clears exactly one record,
  including a historical record, without exposing its credential. The console uses
  this for individual recovery and deduplicates shared circuits in a batch.
- `channel` with a `channel_id` clears the circuit for that line's current breaker
  mode. In `key_model_cooldown` mode it clears only the actual upstream model's
  circuit; an optional `model` can name that model or its routed alias. A pattern
  line without a model clears only recorded models that it serves.
- `site` with a `site_id` clears all circuits belonging to that upstream, including
  historical credentials. Legacy credential circuits without a site are left alone.
- `key` and `key_model` remain available for automation: they name the credential
  itself, optionally narrowed to an upstream by `site_id`. `key_model` also requires
  the actual upstream `model` and leaves sibling models untouched.

A targeted reset that matches nothing never becomes a global reset. A stale
`circuit_id` returns `unknown_circuit` so the client can refresh its snapshot.
`POST /management/upstreams/models` asks an upstream for its model
list: the body carries the `url`, one `key`, the `proxy_url`, and any `headers` from the
form before it is saved, or an `id` and a masked key so the gateway probes with the key
it already stores. An empty `proxy_url` probes through the default proxy profile, which
is how the gateway would reach that upstream anyway. The key is used for that one
outbound request and is never part of a response. The answer names the `endpoint` that
served the listing; a failure answers with a stable `reason` and its `params`, including
the `endpoint` that was tried, the `proxy_source` (`direct`, `system`, or `default` with
`proxy_url`) the request left through, and the underlying error.

The write endpoints refuse a request that changes nothing valid: `400` with
`invalid_configuration` for a bad value (the body names the `field` and a stable
`reason`), `404 unknown_resource` or `configuration_not_found`, `409
configuration_referenced` when a delete would orphan other rows, `409
configuration_conflict` for a duplicate value such as a client key, and `403
cross_origin_rejected` for a state-changing request from another origin.

### Request records

Every proxied request leaves a record. A client only ever sees a status code and a
gateway error code; the upstream's own message — `insufficient balance`, `invalid api
key`, `model not found` — is what names the cause of a failure, and the record is where
it is kept. The console shows it under 请求记录, and `GET /management/requests` returns
it as JSON.

The console reads 20 records per page. 首页 and 末页 jump to the first and last
page of the current filtered log.

`GET /management/requests` accepts:

| Query | Meaning |
| --- | --- |
| `limit` | How many records to return, newest first. Default `20`, at most `2000`. |
| `offset` | Skip this many matching records to read another page. |
| `since` | Return only records newer than this row id, which is how a caller polls. |
| `failed=1` | Requests with a status other than `200`, or a recorded error code. |
| `model` | Only the requests for one model, compared without case. |

Each record carries the request id, the time, the path and client address, the client key
by name (never by secret), the requested model, whether it streamed, the final status,
the gateway error code and message, the duration, and one entry per upstream attempt:
the line by name, the model that was sent, the upstream's status, the duration, whether
the attempt was retried, and as much of the upstream's own response body as explains the
failure (512 bytes, whitespace collapsed, with the credential the attempt presented
redacted if the upstream echoed it). No upstream credential appears anywhere in a
record: the line an attempt ran on identifies the key, and the gateway is the only party
that ever holds the secret. An attempt that never left the gateway — an address that
cannot be parsed, a proxy that cannot be resolved — is recorded on its line as well,
with the reason it stopped there, so a failed request always says which upstream it was
about instead of showing a blank where the line belongs.

The `reasoning_effort` field records the level explicitly requested by the caller:
Chat Completions reads `reasoning_effort`, Responses reads `reasoning.effort`, and
Claude Messages reads `output_config.effort`. The console shows it in the 推理等级
column, expanded details, and copied details. An omitted level or an older record
returns an empty string and displays 未指定; model defaults and thinking token
budgets are not inferred. This is the caller's setting before upstream body rules
or protocol conversion, so it does not claim which level the upstream executed.
The gateway adds the storage column automatically at startup and preserves old records.

An upstream error the gateway relays unchanged — a 400 or a 5xx that reaches the client as
itself — is recorded with its reason too, not only its status: `upstream_rejected` for a
4xx and `upstream_error` for a 5xx, with the upstream's own words in the message and on the
attempt. The console shows a record expanded with that text in full, so it can be read
without a tooltip, and both the whole record and a single attempt's upstream response can
be copied in one click.

`source` names what made each request: `proxy` for a client, `probe` for the gateway's own
account probe. A probe is a request the gateway made on its own behalf, so it is logged
here beside the traffic it stands in for — a failing check is looked up in the same list as
the requests that failed on the same line. A probe record has no client key, carries the
reason it failed (`bad_status`, `upstream_error`, `rate_limited`, …) and the attempt that
went out. An upstream error returned inside HTTP 200 is still a failure and appears
under `failed=1`; an ordinary answer with different arithmetic is healthy.

The answer also carries `retention` — whether records are being kept and how many — so a
view can say how far back the log reaches rather than implying it holds everything ever
served. `DELETE /management/requests` empties the log.

A streamed answer is recorded by how it ended, not by the status it started with, because
a response that has begun cannot change its status: `499 client_canceled` when the caller
hung up mid-answer, `504 upstream_silent` when the upstream stopped sending, and
`502 upstream_stream_interrupted` when the upstream cut the stream off some other way. Each
is a request that looks complete on the wire and was not, which is exactly what the record
is for.

A proxied response carries `X-Fluxgate-Request-Id`, and a failed one carries the same id
inside its error body:

```json
{
  "error": {
    "code": "upstream_unavailable",
    "message": "relay (line 7) failed after attempt 2 with status 429: {\"error\":{\"message\":\"insufficient balance\"}}",
    "type": "gateway_error",
    "request_id": "9f2c1a7b4e8d0356",
    "attempts": 2,
    "upstream": "relay",
    "channel_id": "7",
    "upstream_status": 429,
    "upstream_message": "{\"error\":{\"message\":\"insufficient balance\"}}"
  }
}
```

The message opens with the line the failure happened on — the upstream, and the line
itself — because a caller of a gateway holding several upstreams can do nothing with
an anonymous URL. `upstream` and `channel_id` repeat it in the structured fields.

The upstream's answer travels to the client as well as to the log, because an opaque
`502 upstream_unavailable` costs an operator a trip through the gateway's console for
something the upstream had already spelled out. Quote the `request_id` to find the full
record, including the lines that were tried before the one that failed. A client of the
gateway is an authenticated caller of the operator's own deployment, which is why its own
upstream's error text is shared with it; the credential that attempt presented is redacted
from that text.

The record is on by default and keeps the newest 1000 requests; see
`FLUXGATE_REQUEST_LOG_ENABLED` and `FLUXGATE_REQUEST_LOG_KEEP`, or the 请求记录 section
of 设置 → 运行策略 in the console.

### Daily usage statistics

The gateway reads `prompt_tokens` and `completion_tokens` from the upstream answer,
including the final usage event of a streamed answer. It immediately adds those
counts to one persistent row for that calendar day and channel. Each row holds
request, success, failure, measured-request, input-token and output-token counters;
the day's total is the sum of its channels. No per-request usage details, model
names, client keys, addresses or response bodies are retained in this table.
Storage therefore grows with days and channels rather than request volume.
Keep the server timezone stable: existing calendar-day buckets retain the dates
assigned when they were written.

The counts are the upstream's own. A provider that answers without a usage object
leaves a request counted but uncosted, and the answer says how many requests were
measured (`reported`), so the difference from `requests` is unknown cost rather than
zero. Nothing is estimated. An answer cut off before its usage event still increments
the request counter, but its unstated token cost stays unknown.

`GET /management/usage` accepts:

| Query | Meaning |
| --- | --- |
| `window` | `today`, `yesterday`, `7d` (the default), `30d`, or `all`, using the server's local calendar days. The 7- and 30-day windows include today. |
| `channel` | Only one upstream, matched by its name or by its line id. |

The answer carries window totals (`requests`, `succeeded`, `failed`, `prompt_tokens`,
`completion_tokens`, `total_tokens`, `reported`), channel totals in `channels`, and
each day's totals and channels in `daily`. Its `retention` block reports whether
accumulation is enabled, the counted requests (`count`), calendar days (`days`),
aggregate rows (`rows`), and first/last request times. The legacy `keep` field is
always zero because aggregates are not pruned by request count. The console
shows the same daily and channel summaries under 用量.

The old `24h` window is accepted as an alias for `today`; rolling-hour precision
cannot be recovered from daily counters. Model and client-key filters are no
longer supported and return a validation error.

`DELETE /management/usage` clears all daily aggregates, returning the number of
requests they represented. The request log and routing state have their own storage.

Usage accounting is on by default. History remains until explicitly cleared and
stays readable and clearable when accounting is disabled. Use
`FLUXGATE_USAGE_LOG_ENABLED` or the 用量统计 section of 设置 → 运行策略 in the console.
The obsolete `FLUXGATE_USAGE_LOG_KEEP` environment variable and
`gateway.usage.keep` stored setting are ignored for upgrade compatibility.

At startup, an older `gateway_usage_events` table is automatically aggregated
into `gateway_usage_daily` and removed in the same transaction. Repeating startup
does not count migrated data twice. Only the old rows still present can be
migrated; records already removed by the former retention limit cannot be recovered.

### Traffic statistics

The console's 监控 → 流量 page reports natural-day, Monday-to-Sunday week, and calendar-month
totals, with the current period and the preceding 13 periods. `GET /management/traffic`
accepts `period=day|week|month`, `date=YYYY-MM-DD` (the period containing that date),
and `count=1..366` (the number of periods to return; defaults to 14). The response
includes inbound, outbound, and combined bytes, plus the client-side and upstream-side
read/write breakdowns and the statistics timezone.

Traffic counts bytes actually read from and written to the gateway's TCP connections,
including HTTP headers, TLS and proxy negotiation, retries, rejected requests, probes,
health checks, and streamed or media responses. Inbound is bytes received from clients
plus bytes returned by upstreams; outbound is bytes sent to clients plus bytes sent to
upstreams. This counts the gateway's two connection legs, so forwarded content usually
appears once on each leg. IP/TCP headers and retransmissions are not included.

`FLUXGATE_TRAFFIC_TIMEZONE` sets the calendar used to group totals. It defaults to
`Asia/Shanghai`; weeks begin on Monday. The selected timezone is stored with the traffic
history and must remain the same while that history is kept, so changing it on an existing
database requires preserving the recorded value. Totals are written every five seconds
and flushed on normal shutdown; an abrupt stop may lose bytes not yet flushed. History
starts when this feature is first enabled and is retained independently of request and
token usage logs. The gateway stores it in `gateway_traffic_daily` with its timezone and
start time in `gateway_traffic_metadata`.

Monthly traffic limits are configured in 设置 → 运行策略 → 流量限制. Each value is a
byte count; `0` disables that limit. When the current natural month's inbound, outbound,
or combined total exceeds its configured limit, new public `/v1` proxy requests
(including video job follow-ups and model listing) receive HTTP 503 with
`traffic_limit_exceeded`. Management APIs, the console, health endpoints, and traffic
history remain available so an operator can raise or clear the limit. The current month
is measured in `FLUXGATE_TRAFFIC_TIMEZONE` and resets automatically at the next month.
Requests already in progress when the limit is crossed may finish.

### Account probes

A key can stop working between two requests: a quota expires, an account is
suspended, a subscription lapses. Until the next request hits that line, nothing
tells the gateway — which is exactly too late for the caller. The account probe
answers the question on its own schedule, by using the line the way a client would.

A probe sends one small conversation request through the same credential, client
fingerprint, configured headers, body rules, proxy and timeout the gateway itself
would use, and asks a random multi-digit arithmetic question: two operands and one
of `+ - * /`, with a division that comes out exact. A successful HTTP response that
completes without an upstream or protocol error marks the line healthy. The model's
answer is recorded for diagnosis; arithmetic accuracy and assistant-text extraction
do not determine account health.

Probes use the upstream's configured API and client profile independently. They
never infer an API from the client profile or switch protocols after a failure.
When the API is unset (follow downstream without conversion), the probe's own
Chat Completions request is used. Client profiles apply their configured header
behavior: pass-through profiles have no incoming client headers to preserve on a
gateway-generated probe.

Chat probes carry the model, question and `stream: false`; Responses probes use
`stream: true` and `store: false`, and Messages probes include the required token
budget. Optional sampling and output-limit parameters are left out of Chat and
Responses requests to avoid rejecting a working model over parameter support. The
line's body rules are applied after these defaults, as they are for dispatch.

The model it asks about is the one a real request would carry: the channel's own
spelling when it names one, else the route's mapping target. A route that exposes an
alias is therefore not probed with a name its upstream has never heard of.

The checker reads assistant text from Chat, Responses and Messages JSON or SSE.
Stream deltas are assembled for display; event IDs, usage and reasoning do not
count as assistant text. Error objects, interrupted streams and unreadable bodies
fail explicitly. Failure details include
the actual upstream URL without query or user information, selected API, client
profile, stream flag and HTTP status so a gateway management path cannot be mistaken
for the upstream endpoint.

Both the probe log and its request-log entry retain the question, reference answer,
extracted assistant text, final request URL/headers/body, response status/headers/
trailers/body and full error details. Credential headers and URL credentials are
redacted. Responses are retained in full by default, including JSON and SSE; a
read failure retains the bytes already received and its error. Explicit body limits
are marked as incomplete. Expand a record in either console view to inspect and
copy its data. Existing databases are upgraded automatically; older records cannot
recover data that was never recorded.

Three things trigger a probe:

| Trigger | When | Why |
| --- | --- | --- |
| 启动 (startup) | Once, shortly after the gateway starts | A restart is exactly when nobody knows which credentials still work. |
| 空闲 (idle) | A line has carried no traffic for `gateway.probe.idle_seconds` | A credential that quietly stopped working is usually one nobody has used lately. |
| 冷却恢复 (recovery) | A line that was held out of rotation is no longer held | It answers whether the cooldown was long enough. |

A line that is cooling down or disabled is not probed for idleness: it is out for a
reason, and probing it would spend the account's quota to learn what the circuit
already says. It is probed once when it comes back, provided automatic probing is
enabled. Set `gateway.probe.enabled` to `false` to stop all automatic probes,
including startup, idle and recovery checks, and cancel queued and running
automatic requests immediately. Requests already received by the upstream cannot
be recalled; their canceled results remain in the log. Manual checks remain
available. For existing configurations, setting `gateway.probe.startup` to `false`
and `gateway.probe.idle_seconds` to `0` also keeps every automatic trigger off.

**A probe never changes a circuit.** It records evidence, not a decision: bringing
a line back into service is 恢复 (the console's manual clear) or its cooldown
expiring. A probe that found the account healthy and silently cleared the circuit
would hide the failure that caused it.

The console's 探测 page opens with the lines a probe could ask **right now** — the live
configuration, not the history: each line, the model the probe would send to it, whether it
is held out of rotation (still askable by hand), and the newest result recorded for it, or
"还没有探测" when it has never been asked. One line can be probed again from that list at
any time. Every finished probe is also written to the request log (`source: "probe"`), so
the same check is readable beside the traffic it stands in for.

Results are kept in `gateway_probe_runs`, bounded to the newest records, and shown
under 探测. `GET /management/probes` answers the record plus the schedule in force:

| Query | Meaning |
| --- | --- |
| `limit` | How many results to return, newest first. Default `100`, at most `1000`. |

The answer carries `probes` (the recorded results), `targets` (the lines a probe could ask,
each with its model and its newest result), `retention`, and `policy`.

`POST /management/probes/run` asks for a check now. With `{"channel_id": "12"}` it
probes that line and answers with the results; with `{"site_id": 3}` it probes every
configured model/key line of that upstream in one batch and answers the same way.
This is what the 检测 button on 上游 sends — the upstream is named rather than its lines, so the
browser does not have to know which channel ids belong to the row it shows. An
upstream with no probeable line answers `404 unknown_site`, which the console words as
"no line to check" rather than as a failed check. Expand an upstream and click
检测模型 beside a model/key line to check that specific model using that key.
Manual checks include disabled routes, upstreams, keys and lines, as well as cooling
or tripped circuits; they require a credential and a concrete upstream model name
and never change routing or circuit state. Automatic probes still use enabled lines
and check one model per credential. With no body it starts a sweep of every
configured model/key line in the background — a sweep can take long enough that
holding the request open would look like a hang — and answers `202 accepted`. A sweep
already running is refused with `409 probe_in_progress` rather than queued, so a
second click does not spend the operator's quota twice. `DELETE /management/probes`
empties the record.

The schedule is on by default: a startup sweep, an idle check after 2 hours, at most
4 probes in flight, keeping the newest 2000 results. See `FLUXGATE_PROBE_STARTUP`,
`FLUXGATE_PROBE_IDLE`, `FLUXGATE_PROBE_CONCURRENCY`, `FLUXGATE_PROBE_KEEP` and
`FLUXGATE_PROBE_TIMEOUT`, or the 账号探测 section of 设置 → 运行策略 in the console.
A probe spends a real (if small) amount of the account's quota, which is why the
concurrency bound exists: a startup sweep over many lines would otherwise hit every
account at the same moment.

`/management/session`, `/management/login`, and `/management/logout` manage the console
session itself and are therefore not themselves protected by one. `/management/password`
requires a session but works while a password change is pending, which is the only way
out of that state. Every other management endpoint accepts either a console session
cookie or the configured management token, so existing automation keeps
working. Send the token as either `Authorization: Bearer YOUR_MANAGEMENT_TOKEN` or
`X-Management-Token: YOUR_MANAGEMENT_TOKEN`.

When exposing the console through a reverse proxy, forward `/console/` alongside the
management endpoints. The console is optional: gateways that only need the API surface
can block the path entirely without affecting any other route.

Any `GET` the gateway does not otherwise serve redirects to the console, so a bare domain
(`https://gateway.example/`) and an unknown path such as `/admin` both open the console
instead of returning a bare `404`. Requests under the API namespaces (`/v1/`,
`/management/`, `/console/`) keep their `404`, because a mistyped endpoint is a client
mistake rather than a browser navigation.

The console is built to survive a proxy that mounts it under a path prefix and strips
that prefix before forwarding: the redirect target is relative, and the console loads
its assets and calls `/management/*` relative to the URL the page was served from. With
this nginx configuration:

```nginx
location /gateway/ {
    proxy_pass http://127.0.0.1:8081/;   # trailing slash strips the /gateway prefix
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;
    # Needed so https://host/gateway (no trailing slash) keeps the prefix.
    proxy_set_header X-Forwarded-Prefix /gateway;
}
```

`https://host/gateway/` redirects to `/gateway/console/`, which then loads
`/gateway/console/styles.css`, `/gateway/console/theme.js`, `/gateway/console/app.js`,
and `/gateway/management/*`.
Because the redirect is resolved by the browser against the public URL, no
`proxy_redirect` rewriting is needed, and the `/v1/...` and `/management/...` routes stay
reachable as long as the proxy forwards them to the gateway.

`X-Forwarded-Prefix` matters for the slash-less form. When a visitor opens `https://host/gateway`
without the trailing slash, the browser treats `gateway` as a file name and resolves a
relative redirect against the parent directory, which would drop the prefix and land on
`/console/`. The proxy is the only party that still knows the public prefix, so it
reports it in `X-Forwarded-Prefix` and the gateway uses it. A value that is not a plain
absolute path (an absolute URL, a `..` segment, a backslash, or a CR/LF) is ignored and
the relative form is used instead, so a forged header cannot redirect off-origin or
inject a response header.

Streaming responses (server-sent events) require proxy buffering to be off. Add
`proxy_buffering off;` to the locations serving `/v1/chat/completions`,
`/v1/responses`, or `/v1/messages` when clients send `stream: true`. Keep
`proxy_read_timeout` longer than `FLUXGATE_STREAM_KEEPALIVE` (default `15s`).
The gateway flushes an SSE comment (`: keep-alive`) while waiting for upstream
headers, including during retries, and between complete events. Heartbeats
keep idle connections open. They cannot extend an absolute client deadline or
any upstream timeout.

For native `/v1/responses` event streams, the gateway holds up to 64 KiB of
opening events while checking for a retryable upstream error or an early
disconnect. Dispatch heartbeats continue during this check. The normal retry
and failover limits apply until the first output, tool call, unrecognized
event, or the buffer limit. After that point the gateway never replays the
request. The request log retains the original upstream HTTP status alongside
any stream failure. Only `response.completed` or `response.incomplete` marks
an orderly end for the circuit breaker.

The 64 KiB limit applies to the retry buffer alone. Larger events and answers
are forwarded in full. Uploads have a separate limit, `FLUXGATE_MAX_BODY_BYTES`
(default 48 MiB), which counts the entire request body including Base64-encoded
images. Oversized uploads return `413 request_too_large` before dispatch.

If the gateway accepts a response before the first heartbeat, the client
receives the original HTTP status, including for JSON errors. A heartbeat sent
first opens an HTTP 200 event stream. A later dispatch failure or rejection
then arrives as an SSE error with a status and request ID. The request log
records the actual failure. A successful non-SSE answer at this point produces
`502 upstream_invalid_stream` to keep the stream well formed.

### How a slow answer is bounded

A request is not held to one clock, because the two ways it can take long are not
the same failure:

- **A streamed answer is bounded by silence, not by duration.** The upstream has
  `FLUXGATE_REQUEST_TIMEOUT` (default `120s`) to start answering, and after that may
  take as long as the answer needs, provided it never goes quiet for longer than
  `FLUXGATE_STREAM_IDLE_TIMEOUT` (default `2m`). Cutting a stream at a fixed
  duration would end a healthy long answer halfway through — and the upstream
  records that as a request the gateway canceled.
- **A request answered as one body is bounded end to end** by
  `FLUXGATE_REQUEST_TIMEOUT`, and a generation by `FLUXGATE_MEDIA_REQUEST_TIMEOUT`
  instead.
- **A caller that hangs up is named as the cause.** The upstream request is
  canceled with the caller's, so the upstream sees a canceled request; the
  gateway's own record says `499 client_canceled` rather than reporting an upstream
  that failed, which is what keeps a client-side timeout from sending an operator
  after a fault that is not there.

Authenticated model and proxy endpoints:

- `GET /v1/models`
- `POST /v1/chat/completions`
- `POST /v1/responses`
- `POST /v1/messages`
- `POST /v1/embeddings`
- `POST /v1/images/generations`
- `POST /v1/images/edits`
- `POST /v1/images/variations`
- `POST /v1/videos`, `GET /v1/videos/{id}`, `GET /v1/videos/{id}/content`, `DELETE /v1/videos/{id}`

Each of the two conversational endpoints answers in the protocol the caller used, even
when the line that serves the request speaks the other one. When the selected line's
接口类型 differs from the caller's protocol, the gateway translates the request on the
way out and the answer on the way back, including a streamed answer event by event: a
chat client can reach a Responses-only upstream, and a Responses client a chat-only one.
The conversation, its tool calls, the output format, the token budget, and the usage
travel across; an answer that cannot be translated is forwarded as it arrived rather
than replaced by an error.

Authenticated endpoints expect an enabled, unexpired downstream API key:

```http
Authorization: Bearer YOUR_DOWNSTREAM_API_KEY
```

Proxy errors use the OpenAI error envelope with a `code` field:

- `401 invalid_api_key`: missing, unknown, expired, or exhausted key.
- `403 model_not_allowed`: the key's `supported_models` denies the model.
- `400 missing_model`, `400 invalid_json`, `400 invalid_body`, `413 request_too_large`.
- `400 request_not_convertible`: the selected line's 接口类型 could not express the
  request — for example, a Responses request continued with `previous_response_id`
  reaching a chat-completions line, which cannot continue it. No upstream request
  was made.
- `404 video_not_found`: the identifier names no video this gateway created for
  this key.
- `500 media_jobs_unreadable`, `503 media_jobs_unavailable`: the record video jobs
  are found by could not be read, or was never configured.
- `503 no_available_channel`: no enabled route matches the model, or no channel
  can serve it. No upstream request is attempted.
- `502 upstream_unavailable`: every attempt against the selected channels
  failed. The response carries the last upstream status.
- `504 upstream_timeout`: a bound of the gateway's own expired before the upstream
  answered — `FLUXGATE_REQUEST_TIMEOUT` for a whole attempt, including waiting
  for response headers, or the media timeout for a generation. The message names
  the bound that expired, so a timeout is not read as an upstream fault.
- `504 upstream_silent`: a streamed answer went quiet for longer than
  `FLUXGATE_STREAM_IDLE_TIMEOUT`, or the upstream never started answering it.
- `499 client_canceled`: the caller closed the connection while the upstream was
  still working, and the upstream request was canceled with it. The caller is not
  there to read this; it is recorded so the console shows what actually happened.

Every failure that happened on a line names that line — the upstream and the line
it was reached on — in its message, and carries `upstream` and `channel_id` beside
`upstream_status` in its details. A failed request can therefore be reported with
the upstream it was about instead of being quoted as an anonymous URL.

Example model request:

```powershell
Invoke-RestMethod `
  -Uri "http://127.0.0.1:8081/v1/models" `
  -Headers @{ Authorization = "Bearer YOUR_DOWNSTREAM_API_KEY" }
```

Example chat request:

```powershell
$body = @{
  model = "gpt-5"
  messages = @(
    @{ role = "user"; content = "Hello" }
  )
} | ConvertTo-Json -Depth 10

Invoke-RestMethod `
  -Method Post `
  -Uri "http://127.0.0.1:8081/v1/chat/completions" `
  -ContentType "application/json" `
  -Headers @{ Authorization = "Bearer YOUR_DOWNSTREAM_API_KEY" } `
  -Body $body
```

### Embeddings, images, and video

Embeddings, image generation and video generation are proxied the same way a chat
completion is: the request names a model, the route decides which upstreams may
answer for it, the model name is rewritten to the one that upstream knows, and the
answer — or the upstream's own error — comes back unchanged. The same key
restrictions, retries, failover and circuit-breaker rules apply, and every request
is recorded in the console's request view like any other.

An embedding is an ordinary request in every respect: `POST /v1/embeddings` with
`{"model": "...", "input": ...}` reaches the upstream's own `/v1/embeddings`.

Two things are different for a generation, and both are about time:

- **It is bounded by `FLUXGATE_MEDIA_REQUEST_TIMEOUT` (default `10m`), not by
  `FLUXGATE_REQUEST_TIMEOUT`.** An image or video upstream answers only once it has
  produced the artifact, which routinely outlives the few minutes a chat completion
  is given. Like an ordinary attempt, it is not held to a separate response-header
  bound, so a slow image is not cut off as if the upstream had gone silent. This
  covers `POST /v1/images/*`, `POST /v1/videos`, and the follow-up requests below —
  including the artifact download, which is a multi-megabyte transfer.
- **A video is created asynchronously.** `POST /v1/videos` answers with the job the
  upstream has started, and the client polls `GET /v1/videos/{id}` until it is
  done, then downloads `GET /v1/videos/{id}/content`.

An image edit and a variation upload the image they work from as a
`multipart/form-data` form, with the model as one field beside it. The gateway
reads the model out of the form, rebuilds the form for the channel it has chosen —
the model field carries the name that upstream knows, and the form gets a new
boundary — and forwards it with the uploaded parts byte-for-byte. A form is the one
body shape the gateway rebuilds rather than passes along; the console's per-upstream
body mutations (`delete`/`override` JSON paths) are JSON-pointer paths and so are
not applied to a form. The `model` field is required, as it is for a JSON request:
without one the gateway cannot tell which route the request belongs to and answers
`400 missing_model`. The upload is bounded by `FLUXGATE_MAX_BODY_BYTES` (default
48 MiB) like every other request body, and `413 request_too_large` is the answer when
it is exceeded.

#### Following up on a video job

A request about a video that already exists names no model — only an identifier —
so the routing table cannot say where it belongs, and no upstream other than the one
that accepted the job can answer for it. The gateway is the one party that knows
both, so when a creation answers with an identifier it records which line the job
was created on, and every later request for that identifier is pinned to that same
line: it is never load-balanced or failed over to an upstream that has never heard
of the job. The routing table is not consulted, but the line's own settings —
credential, proxy, timeout, circuit state — still apply.

Consequences worth knowing:

- **A video is the property of the key that created it.** Another downstream key
  asking for the same identifier is answered `404 video_not_found`, the same answer
  it gets for an identifier that does not exist, so one client's job is never
  revealed to another. This matches the OpenAI behavior of scoping a video to the
  project that created it.
- **The record is bounded to the newest 2000 jobs** and lives in the gateway's own
  `gateway_media_jobs` table, in the same database as everything else, so it
  survives a restart. A job that has aged out — or one created before the gateway
  was last pointed at a different database — is answered `404 video_not_found`
  rather than being sent somewhere at random.
- **`DELETE /v1/videos/{id}` forgets the job only once the upstream has confirmed
  the deletion.** A deletion the upstream refused leaves the record in place, so the
  next request finds the job and shows the upstream's own reason instead of losing
  the trail.
- The identifier is read from the creation answer's `id`, `task_id`, `video_id` or
  `job_id`, at the top level or under `data`, `result` or `output`, because
  providers that speak this shape disagree about what to call it.
- There is no `GET /v1/videos` listing and no `/v1/videos/{id}/remix`. Neither can
  be routed: a listing names no model and no job, so there is no upstream it
  belongs to, and the gateway does not poll every upstream on a client's behalf.

#### Upstream paths

A generation reaches the upstream at the path the client called. The base address
supplies the version segment and any sub-path it names, so an upstream mounted at
the API root receives `/v1/images/generations`, and one stored as
`https://host/v1` receives `/images/generations`. A provider whose video endpoint is
not reachable at `/v1/videos` — one that serves, say, `/v1/video_generation` — cannot
be reached through these routes, because the gateway does not rewrite the upstream
path; put such a provider behind a small adapter, or use the base address's own
sub-path if its layout allows one.

## Model routing

A request is served only by channels belonging to a route that actually covers
the requested model. Routes and patterns are read from `token_routes`.

Route resolution order, highest precedence first:

1. An `explicit_group` route matched by its `display_name`.
2. A route whose `model_pattern` is an exact model name.
3. A non-group route matched by its `display_name`.
4. A non-group route matched by a glob or `re:` pattern.

Patterns are case-insensitive. A glob supports `*` (any run, including empty)
and `?` (exactly one character); every other character is literal. A pattern
starting with `re:` is a regular expression. When no route matches, the request
is answered with `503` and the error code `no_available_channel`; no upstream is
contacted. The same applies when a route matches but every channel is blocked,
excluded, or in cooldown.

### Upstream addresses

A channel's base address is the upstream's API root — the value an OpenAI client would be
configured with, such as `https://api.example.com/v1`, or
`https://example.com/openai/v1` for an upstream mounted under a sub-path. The gateway's
own routes already carry the version segment, so it is not repeated: a request for
`/v1/chat/completions` reaches `<base>/chat/completions`. A base address with a path is
honored in full, so an upstream mounted under `/openai` is called under `/openai` and not
at its host root; a bare host keeps the request path as it arrived, because the upstream
schema stores a site as a bare host and the version segment is then the only thing naming
the API.

`sites.forced_upstream_endpoint` overrides that address for upstream requests when it is
set, which is how a deployment whose stored address is not the one requests have to go to
says so. It is not on the console's upstream form; it is written through
`PUT /management/configuration/sites/{id}`. The console's model probe asks the address in
the form, not the forced endpoint, so a probe before saving answers for what was typed.

`sites.upstream_api` names the conversational protocol the upstream serves: `responses`
for an upstream that only has `/v1/responses`, `chat_completions` for one that only has
`/v1/chat/completions`, `claude` for Anthropic's `/v1/messages`, and an empty value (跟随下游) to send the caller's own path
through. When it is set, a conversational request is sent to that protocol's path and
translated as needed, so the path in the server log is the protocol the upstream speaks
rather than the one the caller used. The setting says nothing about embeddings, images,
or videos; those are always forwarded on their own path.

For a Claude upstream, choose **`/v1/messages`** under 接口类型,
enter its API root (for example, `https://api.anthropic.com`), credential, and model
identifiers. Both Claude clients and OpenAI clients can then use their normal endpoints.
Claude requests use the selected upstream key in `x-api-key`, with
`anthropic-version: 2023-06-01` unless a caller or upstream header rule supplies
another version. Conversion to an OpenAI upstream uses its bearer credential instead.
The model-list discovery and account health probe also support Claude.

When converting an OpenAI request without an output budget to Claude, the gateway
supplies `max_tokens: 4096`, because Messages requires it. A caller's explicit
`max_tokens`, `max_completion_tokens`, or `max_output_tokens` takes precedence;
upstream body rules can override the converted budget. Native Messages requests keep
their original body, including thinking settings, signed blocks, and provider extensions.
Cross-protocol conversion supports portable text, URL/base64 images, custom function
tools, tool results, and JSON-schema output. Claude server-side tools and unsupported
content blocks cannot be converted; the gateway skips that line and may try another
eligible line, or returns `400 request_not_convertible` if none can express the request.
Signed thinking history is omitted when converting to an OpenAI conversation; Claude
thinking output is exposed as `reasoning_content` to Chat Completions clients.
Cache-read and cache-creation tokens are included in prompt usage accounting.

### Reasoning effort and Ultra

Chat Completions callers set `reasoning_effort`; Responses callers set
`reasoning.effort`, for example `{"reasoning":{"effort":"xhigh"}}`. The gateway
preserves the value on native OpenAI requests and translates it in both directions
between those endpoints. It does not restrict effort names to a fixed list or
downgrade them; the selected upstream model decides which values it accepts.
OpenAI documents `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, and `max`, with
support varying by model. An upstream body rule can explicitly replace the value.

OpenAI describes **Ultra** in ChatGPT and Codex as splitting work among agents,
rather than an API reasoning-effort value. Fluxgate forwards API requests and does
not coordinate that agent work. A client that coordinates agents can send its
individual API requests through the gateway. If a third-party upstream accepts
the literal effort `ultra`, the gateway also preserves that string, but passing it
through does not make an OpenAI model support it or enable Ultra orchestration.
There is no automatic reasoning-setting mapping between OpenAI and Claude during
cross-protocol conversion; native Claude thinking settings remain intact.

References: [OpenAI reasoning guide](https://developers.openai.com/api/docs/guides/reasoning)
and [Choosing a model in ChatGPT](https://help.openai.com/en/articles/20001354-choosing-a-model-in-chatgpt).

### Model names

One model is routinely spelled several ways, so a request is matched by model
identity rather than as a string. Case, the channel path before the last `/`, a
known variant suffix after the last `:` (`:free`, `:nitro`, `:thinking`, `:online`,
`:extended`, `:floor`, `:beta`, `:self-moderated`), and a trailing `-free` are naming
rather than a
different model, so `DeepSeek-V4.1-Flash`, `cline-free/deepseek-v4.1-flash`,
`cline-free/deepseek-v4.1-flash:free` and `cn:deepseek-v4.1-flash` all reach the route
that exposes `deepseek-v4.1-flash`, and that name is what the gateway exposes and lists.
Route
patterns, group display names, `source_model` checks, `model_mapping` keys, and a
downstream key's deny list are all compared this way, so a restriction written for
the plain name covers every decorated spelling of it. A `re:` pattern is the
exception: it is matched against the name as sent, because it is written against
what the client spells out.

A colon that is left writes the channel group a platform serves a model from —
`cn:deepseek-v4.1-flash`, `global:gpt-5.5` — and there the name after the colon is the
model itself. The group names the line that serves the model rather than the model, so
the identity is what follows the first colon: `cn:deepseek-v4.1-flash` is exposed as
`deepseek-v4.1-flash`, and one exposed model reaches every group that serves it, so two
platforms listing `cn:deepseek-v4.1-flash` and `global:deepseek-v4.1-flash` meet on one
route with a line each. The group is not lost: the spelling an upstream listed travels
as the channel's `source_model`, and that is the name it receives. A suffix the gateway
does not know is kept rather than dropped on a guess, so a name is never reduced to
something no upstream ever wrote. To expose another name for one, map it
(`model_mapping`) or give the route a display name.

The upstream still receives the spelling it knows: a channel's `source_model` (or
the name the console stored when the model was picked) is written into the request
body, so one exposed model can reach several upstreams that each call it something
different.

Candidate channels are then filtered by:

- `route_channels.source_model`: when set, the channel only serves models that
  equal it, are the same model under another spelling (case, channel path, channel
  group, known variant suffix, `-free`), or match it as a pattern. A channel on an
  exact-pattern route inherits that pattern as its source model when the column is
  empty. A channel
  that names its own model on an exact-pattern route is a candidate for that
  route regardless, which is what lets one exposed model reach several upstreams
  that each spell it differently.
- The downstream key exclusions described below.
- The circuit breaker and channels already tried by the retry loop.

The model written into the upstream request body is resolved in this order:

1. If the request named the route's `display_name` and the channel has a
   `source_model`, that source model is used.
2. Otherwise, if the channel names its own model on an exact-pattern route, that
   is the name its upstream receives.
3. Otherwise, if `model_mapping` did not rewrite the name and the route pattern
   is an exact match, the channel `source_model` is used, falling back to the
   route pattern.
4. Otherwise the mapped model is used, defaulting to the requested name.

`model_mapping` entries are evaluated in declaration order: an exact key first,
then the first matching pattern. Order is preserved rather than relying on map
iteration, so overlapping patterns resolve deterministically.

### Channel selection

Selection is by priority first and by weight second, which is what lets an
operator say "use this upstream first" and "spread what is left":

1. The highest **upstream priority** with a usable line wins. Priority travels
   with the upstream (`priority` on the `upstreams` resource), not with a line,
   so every line of a preferred upstream is tried before any line of a
   lower-priority one.
2. Inside that, the highest **line priority** (`route_channels.priority`) wins.
   This is the key mode: 可用优先 gives an upstream's keys descending priorities,
   which orders them within their upstream rather than across upstreams.
3. Among the lines that tie on both, one is drawn **at random**, each line's
   chance proportional to its effective weight: `route_channels.weight ×
   sites.global_weight × site_weight_multipliers[site]`, with a line weight of
   `0` treated as `10` and a site weight of `0` as `1`. A priority tier is
   therefore not a share of traffic — a lower tier is reached only when every
   line above it is unusable — while weight divides the traffic of one tier.

A line that is disabled, blocked by a circuit, outside the downstream key's scope
— a site its `allowed_site_ids` does not name, or one its `excluded_site_ids` does
— or already tried by the retry loop is filtered out before the tiers are computed,
so a request falls to the next tier instead of failing while a preferred line cools
down. An upstream that has never been given a priority has `0`, which is what
every upstream had before priorities existed.

A line whose key is at its 密钥并发 limit is filtered out the same way, so a request
is placed on a key that has room and two keys of one upstream serve two requests at
once. When *every* line of the model is at its limit, that is a throttle rather than
a refusal: the request waits for a slot and asks again, instead of being answered
with `503 no_available_channel`. The wait is bounded by the caller's own connection,
so a client that hangs up leaves nothing queued, and the listing in `/v1/models`
keeps advertising a model whose keys are merely busy.

### Downstream key restrictions

- `supported_models` is an **exclusion** list. A requested model matching any
  entry (exact, glob, or `re:`) is rejected with `403` and hidden from
  `GET /v1/models`. An empty or absent value excludes nothing.
- `allowed_route_ids` limits the key to the listed routes, which are addressed
  by their public name (`display_name` when set, otherwise `model_pattern`). A
  route with an exact `model_pattern` stays visible regardless of this list.
- `allowed_site_ids` limits the key to the listed upstreams: a channel on any
  other site is not a candidate, and a model that only those sites serve is
  hidden from `GET /v1/models` and answers `503 no_available_channel`. An empty
  or absent value allows every upstream, so a key that never selected one keeps
  the whole gateway reachable.
- `excluded_site_ids` removes every channel on those sites. It is applied on top
  of `allowed_site_ids`, so a site named by both is still out of reach.
- `excluded_credential_refs` removes the channel identified by an
  `{"kind":"account_token","siteId":…,"accountId":…,"tokenId":…}` entry; all
  three identifiers must match, and a channel without a token is never matched.
  Malformed entries are ignored.
- `site_weight_multipliers` scales the selection weight of the named sites.
  Weight is `route_channels.weight × sites.global_weight × multiplier`, with a
  multiplier of `1` when a site has no entry, and it decides the draw among lines
  of one priority tier.

`GET /v1/models` lists the public model names of enabled routes, minus denied
models and minus models with no channel the key may use.

## Configuration

### Core settings

- `FLUXGATE_ADDRESS`: HTTP listen address. Default: `:8081`.
- `FLUXGATE_DATABASE_PATH`: Existing upstream SQLite database path. Default: `../data/hub.db`.
- `FLUXGATE_TRAFFIC_TIMEZONE`: IANA timezone for traffic calendar buckets. Default: `Asia/Shanghai`. The timezone is recorded with traffic history and cannot be changed without changing the meaning of existing totals.
- `FLUXGATE_MANAGEMENT_TOKEN`: Optional bearer token accepted by the management endpoints alongside a console session. Empty by default; console sign-in does not use it.
- `FLUXGATE_ADMIN_PASSWORD`: Initial password for the console administrator account. Empty by default, which makes the gateway create `admin` / `admin` and require a change at first sign-in. The container entrypoint passes it to `admin create` on first start. Ignored once the account exists.
- `FLUXGATE_ADMIN_USERNAME`: Username for the console administrator account. Default: `admin`.
- `FLUXGATE_MAX_BODY_BYTES`: Maximum proxy request body size in bytes, including multipart uploads. Defaults to 48 MiB (50331648 bytes).
- `FLUXGATE_SECRET_SHIELD`: Replace credential-like client values (`username`, `password`, `api_key`, `token`, `secret`, explicit `Bearer` values, and recognized provider-key formats) with a fresh request-scoped random placeholder before sending the request upstream, then restore known placeholders in response headers and textual/JSON/SSE bodies. The gateway's own configured upstream authentication key is injected after this step and is never replaced. Default: `true`; set it to `false` for a compatibility fallback.
- `FLUXGATE_SECRET_SHIELD_GUIDANCE`: Add a short system-level instruction in Chat Completions, Responses, or Messages requests with protected values, asking the model to preserve placeholder spelling exactly. Default: `true`. This is a best-effort instruction, not an enforcement mechanism.
- `FLUXGATE_INTEGRITY_CHECK`: Run `PRAGMA quick_check` against the configuration database at startup and refuse to start when it fails. Default: `true`. Disable it only if start-up time on a very large database matters more than detecting a damaged file.

The secret shield is reversible tokenization, not encryption at rest. Request mappings exist only in memory; a bounded process-local session vault keeps copies for native Responses continuations and video-job polling (up to 24 hours of inactivity), but they are lost on process restart and are never persisted. With the shield enabled, a Responses `previous_response_id` is accepted only when its in-memory origin and vault entry are still available; external or post-restart IDs fail closed. Disable `FLUXGATE_SECRET_SHIELD` when intentionally using an external conversation state without protected values. It intentionally protects named account/key fields and conservative explicit credential patterns rather than guessing arbitrary high-entropy prose. Binary or compressed response bodies are not rewritten. The prompt guidance asks a model to keep placeholders stable but cannot guarantee it will; exact restoration works only when the upstream returns the token unchanged. HTTPS and normal upstream authentication are still required.

### Retry settings

- `FLUXGATE_MAX_ATTEMPTS`: Maximum total upstream attempts for one downstream request. Default: `8`.
- `FLUXGATE_MAX_ATTEMPTS_PER_CHANNEL`: Maximum attempts against one channel. Default: `2`.
- `FLUXGATE_RETRY_BASE_BACKOFF`: Initial retry backoff duration. Default: `50ms`.
- `FLUXGATE_RETRY_MAX_BACKOFF`: Maximum retry backoff duration. Default: `1s`.
- `FLUXGATE_FAILOVER_ENABLED`: Whether a failed request may move to another channel at all. Default: `true`. With it off, the request keeps retrying the channel it started on, which is what makes one upstream's behavior observable.
- `FLUXGATE_FAILOVER_CROSS_UPSTREAM`: Whether failover may reach another upstream, or only another key of the same one. Default: `true`.

Retryable status codes are `408`, `409`, `425`, `429`, `500`, `502`, `503`, and `504`. Network failures may also be retried within the configured limits. Once a streaming response has been committed to the downstream client, the gateway does not switch channels.

### Circuit-breaker settings

- `FLUXGATE_BREAKER_MODE`: Default breaker mode. Supported values: `cooldown`, `disable`, `key_cooldown`, and `key_model_cooldown`. Default: `cooldown`.
- `FLUXGATE_BREAKER_THRESHOLD`: Consecutive failure threshold. Default: `3`.
- `FLUXGATE_BREAKER_BASE_COOLDOWN`: Initial cooldown duration. Default: `30s`.
- `FLUXGATE_BREAKER_MAX_COOLDOWN`: Maximum exponential cooldown duration. Default: `15m`.
- `FLUXGATE_BREAKER_COOLDOWN_MULTIPLIER`: Factor the cooldown of a repeatedly failing circuit grows by, until the maximum. Default: `2`.

The threshold counts **failed requests**, not failed attempts: a request that is retried
eight times against one line counts once against that line's circuit. The retry budget is
how hard the gateway tries to serve one request; the threshold is how much evidence an
operator wants before a line is taken out of rotation, and a single request that never
succeeded is one piece of evidence. Without that rule one `429` would walk a threshold of
three up three cooldown levels and hold the line for minutes.

Channel-specific breaker modes loaded from the existing configuration can override the default mode. Breaker state is persisted in the Go-owned `gateway_breaker_states` table and restored after restart. A `disable` circuit does not return to service by itself; it is cleared from the console (恢复) or through `POST /management/breakers/reset`.

A circuit's identity follows its mode: a `cooldown` or `disable` circuit belongs to one
line, a `key_cooldown` one to one key of one upstream, and a `key_model_cooldown` one to
that key for one model. The upstream is part of a key-scoped circuit's identity because a
key is an account of one upstream: two upstreams configured with the same key string are
two accounts, with their own failures, their own cooldown, and their own recovery, and
deleting an upstream takes its accounts' circuits with it. A database written by a
release that filed a key's circuit under the credential alone is migrated at startup: each
recorded circuit is filed under the upstreams whose accounts hold that credential, with
the state it was recorded with — a disabled circuit stays disabled — and a credential the
configuration no longer holds leaves nothing behind. The migration is logged as
`breaker_scopes_migrated` with how many circuits it filed and how many it dropped.

### Request-log settings

- `FLUXGATE_REQUEST_LOG_ENABLED`: Whether the gateway records the requests it serves. Default: `true`. With it off, nothing new is recorded; existing records stay readable and can be cleared from the console.
- `FLUXGATE_REQUEST_LOG_KEEP`: How many records the log holds. Default: `1000`. The newest records are kept and the rest are dropped as new ones are written, so a long-running gateway cannot grow the shared database without limit.

The log is a gateway-owned table (`gateway_request_log`), created at startup beside
`gateway_breaker_states`. It is written once per proxied request, after the response, and
a write that fails is reported in the process log as `request_log_write_failed` — it never
changes what the client was told.

### Usage-accounting settings

- `FLUXGATE_USAGE_LOG_ENABLED`: Whether the gateway accumulates upstream-reported
  tokens into daily channel counters. Default: `true`. With it off, no new usage
  is counted; existing summaries stay readable and can be cleared from the console.

There is no request-count retention setting for usage. Older deployments may
leave `FLUXGATE_USAGE_LOG_KEEP` set; it is ignored.

The gateway-owned `gateway_usage_daily` table stores one row per local calendar
day and channel. After each served answer, an atomic database increment updates
that row's counters, which survive restarts. There is no in-memory flush interval.
`GET /management/usage` reads the aggregates; a
write that fails is reported as `usage_write_failed` and never changes what the client
was told. The counts travel from the upstream's answer through a tee that adds no
buffering to the response: an answer larger than 2 MiB is not scanned, and its usage is
reported as unknown rather than as zero.

### Probe settings

- `FLUXGATE_PROBE_ENABLED`: Master switch for all automatic probes. Default: `true`.
  Set it to `false` to disable startup, idle and cooldown recovery probes. The
  console setting `gateway.probe.enabled` takes effect immediately and cancels
  queued and running automatic requests. Manual checks remain available.
- `FLUXGATE_PROBE_STARTUP`: Whether the account probe sweeps every eligible line once
  after the gateway starts. Default: `true`. Changing it in the console takes effect
  at the next restart when enabling it, because the sweep is a startup event.
  Disabling it cancels queued and running startup checks. The master switch must
  also be enabled for the startup sweep to run.
- `FLUXGATE_PROBE_IDLE`: How long a line may carry no traffic before it is probed,
  in seconds. Default: `7200` (two hours). `0` switches idle probing off. With
  startup probing also disabled, all automatic probes stop, including recovery
  checks. Disabling a trigger cancels its queued and running requests; re-enabling
  does not resume canceled work.
- `FLUXGATE_PROBE_CONCURRENCY`: How many probes may be in flight at once. Default:
  `4`. A probe spends a small amount of the account's quota, and a startup sweep over
  many lines would otherwise hit every account at the same moment.
- `FLUXGATE_PROBE_KEEP`: How many probe records the log holds. Default: `2000`.
- `FLUXGATE_PROBE_TIMEOUT`: How long one probe request may take. Default: `45s`. A
  probe is a small question: a line that cannot answer it promptly is reported as
  broken rather than waited on for the request timeout.

The record is a gateway-owned table (`gateway_probe_runs`), created at startup and
indexed on its time. Every probe leaves one row — the line, the model, the HTTP
status, the latency, and a stable reason (`ok`, `unreachable`, `invalid_proxy`,
`auth_rejected`, `rate_limited`, `upstream_error`, `bad_status`) — whether it
succeeded or not. Older records may carry `wrong_answer`; new account probes do not
classify arithmetic differences as failures. A write that fails is reported as
`probe_record_failed`.

### Runtime policy

The retry, failover, and circuit-breaker settings above can be changed while the
gateway runs, from 设置 → 运行策略 in the console. A change is stored in the configuration
database's `settings` table under a `gateway.`-prefixed key, is additive to whatever
else that shared table holds, and takes effect for the next request rather than at the
next restart. Clearing a value removes its row, which puts the environment's value
back; restoring a section's defaults does that for every value in it.

| Setting | Meaning |
| --- | --- |
| `gateway.failover.enabled` | Whether a failed request may move to another line at all. With it off, the request stays on the line it started with. |
| `gateway.failover.cross_upstream` | Whether it may move to another upstream, or only to another key of the same one. |
| `gateway.retry.max_attempts` | Total upstream attempts for one request. |
| `gateway.retry.max_attempts_per_channel` | Attempts against one line before it is given up. |
| `gateway.retry.statuses` | JSON array of status codes that are retried. |
| `gateway.retry.base_backoff_ms` | Initial wait before a retry, in milliseconds. |
| `gateway.retry.max_backoff_ms` | Upper bound of that wait, in milliseconds. |
| `gateway.breaker.mode` | `cooldown`, `disable`, `key_cooldown`, or `key_model_cooldown`. |
| `gateway.breaker.threshold` | Consecutive failures before a line is held out. |
| `gateway.breaker.base_cooldown_seconds` | First cooldown, in seconds. |
| `gateway.breaker.max_cooldown_seconds` | Upper bound of the cooldown, in seconds. |
| `gateway.breaker.cooldown_multiplier` | Growth factor applied per consecutive trip. |
| `gateway.request_log.enabled` | Whether the gateway records the requests it serves. |
| `gateway.request_log.keep` | How many records the log holds, newest kept. |
| `gateway.usage.enabled` | Whether the gateway accumulates upstream-reported tokens by calendar day and channel. |
| `gateway.traffic_limit.monthly_inbound_bytes` | Monthly inbound byte limit; `0` disables it. |
| `gateway.traffic_limit.monthly_outbound_bytes` | Monthly outbound byte limit; `0` disables it. |
| `gateway.traffic_limit.monthly_total_bytes` | Monthly combined byte limit; `0` disables it. |
| `gateway.probe.enabled` | Master switch for startup, idle and cooldown recovery probes; disabling cancels queued and running automatic requests. |
| `gateway.probe.startup` | Whether the account probe sweeps every line once after a restart, when automatic probing is enabled. |
| `gateway.probe.idle_seconds` | How long a line may carry no traffic before it is probed; `0` switches idle probing off. |
| `gateway.probe.concurrency` | How many probes may be in flight at once. |
| `gateway.probe.keep` | How many probe records the log holds, newest kept. |

A policy value is validated twice: on its own against the field's range or choice list,
and as a whole against the rules that tie two values together — a per-line attempt
budget may not exceed the total one, a cooldown ceiling may not sit below its floor. A
request that breaks one is answered with `400 invalid_configuration` naming the field to
change, and nothing is stored. The same parser reads the table at startup, so a row that
was edited by hand and cannot be read is reported once in the log as
`policy_setting_ignored` and the value it tried to set keeps its environment default.

Two settings the console writes are worth knowing about: it records the routes it
created in `gateway.managed_routes`, and the priority of each upstream in
`gateway.upstream_priorities`. Both are the console's bookkeeping rather than gateway
configuration, and the console is the only thing that prunes or clears them.
`gateway.upstream_priorities` is a JSON object of upstream id to whole number; an
upstream it does not mention has priority `0`, and setting an upstream back to `0`
removes its entry rather than storing one.

### Network timeout settings

- `FLUXGATE_REQUEST_TIMEOUT`: End-to-end bound on one upstream attempt for a request
  that is answered as a single body, and the time an upstream is given to *start*
  answering a streamed one. Default: `120s`. Change it live in 设置 → 运行策略 →
  上游请求, or set `FLUXGATE_REQUEST_TIMEOUT` for the process default. A streamed
  answer that has started is bounded by silence instead; image and video generation
  uses `FLUXGATE_MEDIA_REQUEST_TIMEOUT`.
- `FLUXGATE_STREAM_IDLE_TIMEOUT`: How long a streamed answer may go without a byte
  from the upstream before the attempt is given up. Default: `2m`. A stream is
  bounded by silence, not by duration: it is not held to the request timeout above,
  because a long answer would be cut off as if it had failed, while an upstream that
  has stopped sending is never going to resume. Must be positive.
- `FLUXGATE_STREAM_KEEPALIVE` sets the downstream SSE heartbeat interval while
  waiting for a conversational stream to start and between events. The default
  is `15s`. Use `0s` to disable heartbeats. Choose an interval shorter than both
  `FLUXGATE_STREAM_IDLE_TIMEOUT` and the downstream idle read timeout.
- `FLUXGATE_MEDIA_REQUEST_TIMEOUT`: Request timeout for a generation endpoint — an
  image or a video — which takes the place of the per-channel timeout above,
  because an upstream that produces an artifact answers far later than one that
  answers a chat completion. Default: `10m`. Must be greater than
  `FLUXGATE_REQUEST_TIMEOUT`.
- `FLUXGATE_CONNECT_TIMEOUT`: TCP connection timeout. Default: `10s`.
- `FLUXGATE_TLS_HANDSHAKE_TIMEOUT`: TLS handshake timeout. Default: `10s`.
- `FLUXGATE_RESPONSE_HEADER_TIMEOUT`: Retired compatibility setting. The
  per-attempt `FLUXGATE_REQUEST_TIMEOUT` — or the runtime value changed live in
  the console — is the only bound on how long an upstream may take to start
  answering, including waiting for response headers. An older deployment
  environment that still carries the former `30s` default no longer cuts a slow
  model off at thirty seconds: the value is ignored by the upstream transports,
  and a value shorter than `FLUXGATE_REQUEST_TIMEOUT` is logged at startup as
  `response_header_timeout_below_request_timeout` so it can be removed. Keeping
  `FLUXGATE_RESPONSE_HEADER_TIMEOUT=0s` in new environments remains harmless.
- `FLUXGATE_IDLE_CONN_TIMEOUT`: Upstream idle connection timeout. Default: `90s`.
- `FLUXGATE_READ_HEADER_TIMEOUT`: Downstream request-header timeout. Default: `10s`.
- `FLUXGATE_READ_TIMEOUT`: Downstream request read timeout. Default: `30s`.
- `FLUXGATE_WRITE_TIMEOUT`: Downstream response write timeout. Default: `0`, which permits long-lived streaming responses.
- `FLUXGATE_IDLE_TIMEOUT`: Downstream keep-alive idle timeout. Default: `120s`.
- `FLUXGATE_SHUTDOWN_TIMEOUT`: Graceful shutdown timeout. Default: `15s`.

Durations use Go duration syntax, such as `250ms`, `30s`, `2m`, or `1h`.

## Proxy precedence

The gateway resolves upstream proxy configuration in this order:

1. Token or key-specific proxy
2. Site-specific proxy
3. Enabled default proxy profile
4. System proxy environment
5. Direct connection

HTTP, HTTPS, SOCKS5, and SOCKS5H proxy URLs are supported. Distinct proxy decisions use isolated HTTP transports and connection pools.

## Validation

Run the complete Go validation suite from `go-gateway`:

```powershell
gofmt -l .
go test -count=1 ./...
go vet ./...
go build ./...
```

A successful `gofmt -l .` command prints no file names.

The race detector requires CGO in the current Windows toolchain. If CGO is available, run:

```powershell
$env:CGO_ENABLED = "1"
go test -race ./...
```

## Security notes

- Do not place downstream or upstream API keys in URLs, command histories, logs, or screenshots.
- The gateway does not return upstream API keys or authenticated proxy URLs through its operational endpoints. The console's configuration listing masks every stored secret to its last four characters, and a client key is returned in full only in the response that created or rotated it, or in the response to a deliberate `…/keys/{id}/reveal` read, which is audited by row and never by value. A recorded circuit names the lines it holds out of rotation rather than the credential it is filed under, so the snapshot never carries an upstream key either.
- A request record names the client key by its row and the upstream by the line an attempt ran on; it holds no credential. It does hold the beginning of an upstream's error response, which is the point of the log, so treat `GET /management/requests` (and the database file) with the same care as the rest of the configuration.
- The console HTML shell is served without authentication but contains no gateway data; channel names, priorities, and breaker state are only returned by the authenticated management endpoints.
- Configuration writes are authenticated like any other management request, validated field by field against the tables they touch, and refused from a foreign origin. Because the console authenticates with a cookie, `SameSite=Lax` and the origin check are what keep a cross-site page from driving a write; a request that carries the management token in a header sends no `Origin` and is accepted, which is the automation path.
- Writes are audited by event with the resource, the row id, and the client address, and never with the values, because a request body carries credentials.
- The administrator password is stored as a bcrypt hash and never in plaintext; session tokens are stored only as SHA-256 hashes, so a leaked database cannot be replayed as a live session. Console sign-in is rate limited per client address and every attempt is logged.
- A gateway with no administrator starts with `admin` / `admin`. That credential cannot read anything until it is changed, because the data endpoints answer `403 password_change_required` to an account holding it. Someone who finds the console before you sign in can therefore still claim the account by setting its password, so on a publicly reachable deployment sign in and change it promptly, or set `FLUXGATE_ADMIN_PASSWORD` to a value only you know before the first start.
- There is no password strength requirement by design: the gateway will accept a one-character password. Strength is the operator's decision, and the rate limiter plus the audit log are the compensating controls.
- Console sessions do not expire: a session stays valid until it is revoked by `admin reset` or by signing out. The sign-in cookie is persistent, so it survives a browser restart; browsers cap a persistent cookie at 400 days, which is therefore the longest a sign-in lasts before you sign in again. Set `FLUXGATE_MANAGEMENT_TOKEN` only when automation needs to call the management endpoints; leaving it unset means a console session is the only way in.
- Use a reverse proxy with TLS when exposing the gateway outside a trusted network. Forward `X-Forwarded-Proto` so the session cookie is marked `Secure` behind TLS termination.
- The gateway trusts `X-Forwarded-For`, `X-Forwarded-Proto`, and `X-Forwarded-Prefix` from its peer. Only place it behind a proxy that overwrites those headers, or the login rate limiter can be evaded by spoofing `X-Forwarded-For`. A forged `X-Forwarded-Prefix` cannot escape the origin — unsafe values are rejected — but an accepted one steers where the console redirect lands.
- Restrict filesystem access to the SQLite database because it contains sensitive account and credential configuration.
- Keep operational health endpoints separate from authenticated AI proxy endpoints when applying external access-control rules.

## Current integration boundary

The Go gateway is an independent service that can run alongside the existing React
and TypeScript application during gradual migration. It reads the same SQLite
configuration and owns four additional tables of its own: `gateway_breaker_states`
for circuit-breaker persistence, `gateway_request_log` for the record of served
requests, `gateway_media_jobs` for the line each generation job was created on, and
the `gateway_admin_*` tables for the console
credential and its sessions.

The console can also edit that configuration, which makes the gateway a writer of
the shared file. SQLite requires every writer of one database to share the same host
and locking primitives, so when both applications are in use, run each against its
own database copy or retire one of them as a writer; the warning in
[Prepare the database](#prepare-the-database) explains the corruption this prevents.
A write replaces only the columns the request names, so a column the other
application owns is left as it is.
