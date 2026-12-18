# 整合重构说明：UniGate + Fluxgate → Fluxgate

本文件记录 `D:\NET\ai\unigate`（UniGate，原 cline2api-go）与 `D:\NET\ai\fluxgate`（Fluxgate）
两个 Go 网关项目的整合方案、功能归属与落地进度。整合后以 **fluxgate** 为主工程，仓库与
发布都落在 `https://github.com/yhw5231/fluxgate`。

## 1. 整合原则

1. **以 Fluxgate 的工程骨架为准**：`cmd/fluxgate` + `internal/*` 分层、SQLite 配置库
   （`hub.db` 的 sites/accounts/account_tokens/token_routes/route_channels 等表）、
   通用资源 CRUD 管理 API、内嵌管理台（`internal/console/static`）。UniGate 的单包
   平铺结构与 `gateway.json` 配置文件**不再保留**。
2. **吸收 UniGate 的独有能力**，按 Fluxgate 的分层重写为独立包：
   客户端指纹预设、用量统计、账号探测、内部渠道固定、IPv6 代理池、错误/请求日志保留策略等。
3. **数据面统一到一条 SQLite 文件**：Fluxgate 的 `gateway_*` 前缀表（breaker、请求日志、
   media jobs，以及后续的用量/探测/固定渠道）与上游配置表同库但互不冲突；UniGate 的
   `gateway.json` / `cooldowns.json` / `lease-assignments.json` 一律改为库表，消除
   「配置一半在 JSON、一半在 SQLite」的旧结构。
4. **前端按功能重新组织页面**：不再沿用任一项目的平铺标签页，按「监控 / 渠道 / 访问 /
   系统」四条主线布局（详见第 5 节）。

## 2. 架构映射（UniGate → Fluxgate）

| UniGate | Fluxgate | 说明 |
| --- | --- | --- |
| `Channel`（渠道） | `sites` + `upstreams` 复合资源 | 一个上游 = 站点 + 账号 + 若干 token + 由模型派生的 route/channel |
| `Key`（渠道 key） | `account_tokens` 行（线路） | 每个 key 一条线路，独立代理、独立冷却 |
| `GWKey`（通用密钥） | `downstream_api_keys` | 新增的限定路由/上游/排除项沿用 Fluxgate 既有实现 |
| `Pool`（代理池） | 新增 `proxy_pools` 资源 | key/线路只引用池，连接信息集中管理 |
| `gateway.json` | SQLite 表 | 配置写库，重启不丢、可事务化 |
| `cooldowns.json` | `gateway_breaker_states` | Fluxgate 已实现熔断/冷却持久化 |
| `usage.db` | 同库 `gateway_usage_daily` | 每个自然日、渠道一行累计；用量与请求日志共用一条连接，减少多写者 |

## 3. 功能对照表

| 能力 | UniGate | Fluxgate（整合前） | 整合决定 |
| --- | --- | --- | --- |
| OpenAI 兼容代理（chat/responses/embeddings/images/videos） | 部分 | 完整（含 multipart、视频任务固定线路） | 保留 Fluxgate |
| 模型名归一化（渠道前缀/分组/变体后缀） | 有 | 有（`pattern` + `domain` 身份比较） | 保留 Fluxgate |
| 优先级 + 权重选路、key 模式（可用优先/加权随机） | 有 | 有 | 保留 Fluxgate |
| 熔断/冷却（按 key、按 key+模型、禁用） | 有 | 有（持久化） | 保留 Fluxgate |
| 请求日志（逐次尝试、上游原文） | 有（另一张表） | 有（单表 + 尝试轨迹） | 保留 Fluxgate，补充保留天数 |
| 错误日志独立保留 | 有 | 记录内含失败原因 | 合并为请求日志的失败视图 + 保留策略 |
| **客户端指纹（网关自身、24 个请求头预设、5 个透传项）** | 有 | 无 | **已移植**：`internal/clientprofile` |
| **用量统计（token 记账、窗口聚合）** | 有 | 无 | 已移植：`gateway_usage_daily` + `GET /management/usage` |
| **账号自动探测（四则运算题）** | 有 | 无 | 待移植：`internal/probe` + 调度器 |
| **内部渠道固定（model pin + 探测/验证）** | 有 | 无 | 待移植：上游/模型级固定 + 注入 `provider.only/order` |
| **IPv6 代理池（租约、换 IP、一号一 IP）** | 有 | 无 | 待移植：`internal/proxypool` + `proxy_pools` 资源 |
| 登录/会话 | token（localStorage） | HttpOnly Cookie 会话 + 防爆破 | 保留 Fluxgate |
| 管理 API 鉴权 | 管理员 token | 会话 Cookie 或 management token，写操作同源校验 | 保留 Fluxgate |
| 管理台 | 10 个平铺标签页 | 6 视图（概览/上游/路由/请求记录/客户端密钥/设置） | **重做为按功能分组的四区布局** |
| 部署 | Docker/Compose + 环境变量 | Docker/Compose + 环境变量（更严格的安全基线） | 保留 Fluxgate，补充 UniGate 的运维脚本要点 |

## 4. 分阶段落地

- [x] **阶段 1：客户端指纹预设**（`internal/clientprofile`）
  - 24 个请求头预设支持别名归一化与动态头（UUID/时间戳/随机/同值引用），只含非鉴权头。
    `codex-desktop-win` 是 Codex Desktop Windows 版的已核实静态快照（内置 core 与桌面应用两个版本），
    排在 Codex CLI（`codex`）上方；在线版本查 Windows 商店更新清单 `windows-store-update.json` 的 `releaseVersion`。
  - Codex Desktop、TUI、VS Code、omp、Grok CLI 作为透传项保留原始客户端信息。
    已选预设与原生 Codex、OpenCode 等客户端匹配时，保留实际版本与会话信息。
  - `sites.client_profile` 列（旧库启动时就地补列），经上游复合资源读写。
  - 普通预设按「调用方头 → 预设 → 上游自定义头」顺序合并。上游自定义头留空可去掉预设头。
  - 选择「Fluxgate 统一版本」后，转发、探测、手动获取模型和定时同步均使用网关自身的构建版本。
    网关覆盖下游和自定义头中的客户端标识，移除冲突的客户端版本头，保留会话和请求 ID。
  - 获取模型探测同样带指纹；管理 API 返回预设目录（含证据与可信度）供管理台渲染。
- [x] **阶段 2：用量统计**（token 记账 + 概览/用量页）
  - 新增 `internal/usage`：跟随响应读取上游自报的 usage（JSON 体 / SSE 末帧 / Responses 与
    embeddings 形状），不缓冲、不延迟转发；超过 2 MiB 不扫描，记为「未知」而非 0。
  - 使用 `gateway_usage_daily`，按服务端时区的自然日、渠道累计请求数和 token 数，
    每次请求只更新累计值，不保留逐请求用量明细；每天总量由各渠道累计得出。
    历史汇总长期保留，数量只随天数和渠道数增长；旧用量明细启动时在事务内汇总迁移并删除，
    以前已被条数限制删除的数据无法恢复。
    `GET /management/usage`（窗口 today/yesterday/7d/30d/all + 渠道筛选）、
    `DELETE /management/usage`。
  - 运行策略 `gateway.usage.enabled`、环境变量 `FLUXGATE_USAGE_LOG_ENABLED` 控制是否累计；
    关闭后已有汇总仍可查看和清空。旧 `gateway.usage.keep`、`FLUXGATE_USAGE_LOG_KEEP` 忽略。
  - 管理台「用量」页：自然日窗口选择、四项汇总、每天总量、渠道总量和每天渠道用量。
- [x] **阶段 3：账号自动探测**（启动/冷却恢复/空闲三类触发）
  - 新增 `internal/probe`：随机多位数四则运算题（两个操作数 + `+ - * /`，除法整除，
    答案不出现在题干里）+ 答案校验（chat / responses / data 信封 / 纯文本），按上游状态
    与回答分类为稳定 reason（ok / unreachable / invalid_proxy / auth_rejected /
    rate_limited / upstream_error / bad_status / wrong_answer）。
  - 请求体只带 model / messages / stream:false：不写 `max_tokens` 与 `temperature`，
    免得新模型按自己的拼法拒绝（上游回 400 会被误判成账号坏），线路自己的 JSON 改写规则
    照转发链路原样套用。
  - 探测用的模型名与真实请求一致：经 `router.ActualModel` 解析出渠道自身拼写或路由映射
    目标，不把路由对外的名字直接发给上游，避免「模型不存在」被当成账号异常。
  - 触发调度：启动后全量核对、线路空闲超过间隔、线路从熔断中放出；探测走线路自己的
    密钥、客户端指纹、自定义头、代理与超时；**只记录事实，不改熔断状态**。
  - 新表 `gateway_probe_runs`（按条数裁剪），`GET /management/probes`、
    `POST /management/probes/run`（单条同步 / 全量后台）、`DELETE /management/probes`。
  - `GET /management/probes` 增加 `targets`：**当前能探测的线路**（线路 + 探测用的模型 +
    最近一次结果 + 是否冷却/停用中），来自实时配置而不是历史记录；每条可单独再探测。
  - 每次探测同时写进**请求记录**（`source: "probe"`，`method: "PROBE"`，
    `path: "/management/probes/<触发>"`），与客户端请求同一个列表、同一份详情，所以
    排查某个账号时不用在两页之间对照。
  - 运行策略新增 4 项 `gateway.probe.*`，环境变量 5 个；管理台新增「探测」页
    （可探测线路表、调度说明、结果表、单条「再探测」、全量探测、清空记录）。
- [x] **阶段 6：管理台按功能重做**（四区侧栏 + 客户端指纹目录）
  - 顶部导航改为按功能分组的侧栏：监控（概览/用量/探测/请求记录）、渠道（上游/路由）、
    访问（客户端密钥/代理）、系统（设置）；顶栏显示「分组 / 页面」当前位置，窄屏时
    侧栏折成上方可换行的横排。
  - 「代理」从设置子页提升为独立页面（它属于「访问」，不是进程自身）；设置子页改为
    账号 / 运行策略 / 客户端指纹。
  - 「设置 → 客户端指纹」列出 30 个条目，包括网关自身和 29 个外部发布渠道。点击「检查最新版本」
    调用 `POST /management/client-profiles/versions`，同时返回 `client_profiles` 和 `client_versions`。
    开启自动检查后，客户端指纹页通过同一路径的 `GET` 读取缓存，离开页面时停止轮询。
    「设置 → 运行策略 → 客户端版本」可开启自动检查（`gateway.client_releases.automatic`，默认关闭）。
    没有检查记录时立即检查，此后距上次联网检查满 24 小时再自动检查。手动联网检查和失败的尝试也计入。
    SQLite 保存最近一次检查和上次成功的版本，重启或重新启用后沿用原计划。手动检查复用 15 分钟内的成功结果，失败 1 分钟后可手动重试。
    查询使用网关进程的代理环境变量。读取配置和转发不触发外网查询，已有渠道发布新版无需重新编译或重启。
  - 「在线参考渠道」（`gateway.client_releases.reference`，默认 `none`）对所有选择「Fluxgate 统一版本」
    的上游生效。获取成功后用 `X-Fluxgate-Release-Reference` 发送 `渠道ID/版本号`，未成功时省略。
    在线查询不改写网关构建号或第三方预设，也不安装软件。访问权限仍由上游决定。
  - 空表隐藏表头、窄屏换行布局、内容列宽度与密集表格列距随新布局调整，并用 Chrome
    DevTools Protocol 对全部页面截图核对。
- [x] **阶段 4：内部渠道固定（注入与配置）**
  - 新表 `gateway_model_pins`（每上游+模型一条，唯一索引），随上游删除级联清理；
    以通用资源 `pins` 暴露，配置 API 与其它表一致（POST/PUT/DELETE）。
  - 注入：`transform.ApplyModelPin` 按 strict/preferred 写入 `provider.only/order/sort`
    或 `providerOptions.gateway.*`，管线未知时两种都写、已知时只写一种，合并而非覆盖
    调用方已有的 provider 字段。
  - 代理链路按**每次尝试**注入：严格固定下第 n 次尝试钉第 n 个内部渠道，列表用完
    后停在最后一个（不会落到列表之外的渠道）。
  - 管理台新增「渠道固定」页：上游/模型/固定方式/内部渠道顺序（排除项划掉）/排序/
    管线/最近探测，支持添加、编辑、删除。
- [x] **阶段 4b：内部渠道探测与逐渠道验证**
  - `POST /management/pins/probe`：正常小请求读 `provider_metadata.gateway.routing`
    （planner）或顶层 `provider`（direct），再发一次钉到 `__probe__` 的请求收割可用
    内部渠道清单（planner 错误文本 / direct 错误 JSON）；合并后写回 `pipeline`、
    `providers`（仅在操作员没有自己写顺序时）、`last_provider`、`probed_at`，并重载配置。
  - `POST /management/pins/validate`：逐个内部渠道独占发一次请求（同一道四则运算题，
    连答案一起核对），分类为 ok / wrong_answer / rate_limited / auth_rejected /
    upstream_error / bad_status / unreachable。
  - 管理台「渠道固定」行内新增「探测」「验证」按钮：探测结果显示管线、实际渠道与发现
    的渠道数；验证结果汇总可用/限流/鉴权失败/不可用，并把失败明细放在提示条里。
- [x] **阶段 5：IPv6 代理池**
  - 新增 `internal/proxypool`：池子管理端客户端（status / 申请 / 换 IP / 释放）、
    租约管理器（每账号一个租约；同一上游的账号永不共用，不同上游按「最满载且不含该
    上游」的规则装填）、SOCKS5 地址渲染（per_ipv6 独立端口 / multiplex 复用端口 +
    租约名作用户名）。
  - 新表 `gateway_proxy_pools`（通用资源 `pools`，令牌只写不读）与
    `gateway_pool_assignments`（分配持久化，重启地址不变）；`sites.pool_id`
    让上游引用一个池，旧库就地补列。
  - 代理优先级：账号自身代理 → 池租约 → 上游代理 → 默认代理 → 系统 → 直连；池子
    不可用时请求失败，而不是悄悄走直连。
  - 管理台「代理池」页：池子 CRUD + 测试、租约列表（池子/上游/账号/出口/代理地址）
    + 换 IP / 释放。
  - `GET /management/pools/leases`、`POST /management/pools/{rotate,release,test}`。
- [ ] **阶段 5b：按失败自动换 IP**（网络错误 / 指定状态码 / 间隔 / 次数触发）
- [x] **阶段 7：文档与部署**
  - README 补上整合说明（本仓库 = UniGate 并入 Fluxgate 的结果）、新增能力的完整
    章节（客户端指纹、用量、账号探测、渠道固定及探测/验证、IPv6 代理池）、端点表、
    运行策略与环境变量表。
  - INTEGRATION.md 记录功能映射、数据归属与剩余事项（阶段 5b：按失败自动换 IP）。
  - 干净数据库端到端验收：健康检查、控制台全部页面、全部管理端点、一条真实转发请求。
- [ ] **阶段 5b：按失败自动换 IP**（网络错误 / 指定状态码 / 间隔 / 次数触发；已
      文档化为后续增强，当前为手动「换 IP」+ API）

## 7. 验收记录

（在 README「Merged from UniGate」一节给出能力全表；本文件保留设计取舍。）

- 构建与测试：`go build ./...`、`go vet ./...`、`go test ./...` 全绿。
- 端点：`/healthz`、`/readyz`、`/console/`、`/management/*`（含
  status / snapshot / configuration / policy / requests / usage / probes /
  pins probe+validate / pools leases+rotate+release+test）、`/v1/models` 与
  `/v1/chat/completions` 均在真实进程上验证。
- 前端：Chrome DevTools Protocol 对全部 11 个视图、窄屏布局、上游/固定/池子编辑框
  截图核对。
- 远程：每一步都推送到 `https://github.com/yhw5231/fluxgate`（`main`）。

## 5. 管理台信息架构（按功能重做）

顶栏保留：品牌、版本、运行时长、健康状态、主题切换、立即刷新、退出登录。

侧栏按「谁在用、要解决什么问题」分成四组，每组下是可切换的页面：

| 分组 | 页面 | 职责 |
| --- | --- | --- |
| **监控** | 概览 | 健康、可路由模型数、线路状态汇总、熔断清单、用量概览 |
| | 用量统计 | token 记账的趋势与按模型/上游/密钥聚合（窗口：今日/24h/7d/30d/全部） |
| | 请求记录 | 逐请求结果、每次尝试、上游原文；客户端请求与网关探测同列；只看失败、按模型筛选、分页；展开可读全文、一键复制详情或单条上游返回 |
| **渠道** | 上游 | 上游一条配置：地址、优先级/权重、指纹、请求头、代理、密钥、模型 |
| | 路由 | 模型 → 上游 → 线路逐级展开，冷却倒计时与逐级解除 |
| | 内部渠道固定 | 按上游+模型固定上游内部 provider（探测/验证/排除） |
| | 探测 | 可探测线路（线路 + 探测模型 + 最近结果 + 是否冷却中）、探测记录与调度状态（启动/冷却恢复/空闲） |
| **访问** | 客户端密钥 | 下游密钥、限定/排除模型/路由/上游、轮换与显示 |
| | 代理 | 代理档案（HTTP/SOCKS5）与 IPv6 代理池、租约一览 |
| **系统** | 设置 | 账号、运行策略（重试/熔断/日志/默认指纹）、探测策略、关于 |

设计约束（沿用 Fluxgate 的既有安全基线，重做不改）：

- 数据一律 `textContent`/DOM API 渲染，配置值不会被当作标记解析。
- 密钥只写不读：列表只显示掩码，客户端密钥的「显示」单独鉴权并记审计日志。
- 写操作同源校验；页面可在反代前缀下挂载（`X-Forwarded-Prefix`）。
- 每个可编辑表格都带字段级错误、危险操作二次确认、悬浮提示（不推挤页面）。
- 明暗两套配色、时间统一显示北京时间、10 秒自动刷新的页面只读且展开状态不被折叠。

## 6. 兼容与迁移

- **旧 Fluxgate 数据库**：`sites.client_profile` 等新增列在启动时由
  `EnsureUpstreamSchema` 就地补齐，旧行读作「无预设」，语义不变。
- **网关自有表的新列**：`gateway_request_log.source`（区分客户端请求与网关探测）在
  `EnsureRequestLogSchema` 里按需 `ALTER TABLE ADD COLUMN`，旧记录读作客户端请求；
  表可能还不存在，所以补列放在建表之后。
- **旧 UniGate 数据**：`gateway.json` 不自动导入。迁移按「站点 = 上游、key = 线路、
  通用密钥 = 下游密钥」人工/脚本映射（后续在 `cmd/fluxgate` 增加 `import` 子命令）。
- **行为差异**：UniGate 的 `priority` 越大越先已被 Fluxgate 采用；UniGate 的
  `cooldowns.json` 状态不迁移（重启后重新累积），避免把旧进程的瞬时状态当成事实。
