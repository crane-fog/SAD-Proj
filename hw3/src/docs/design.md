# 设计与实现说明

[运行入口](../README.md) · [设计变更](./SAD_design_changes.md) · [基线规范](baseline.md)

**交付边界**　个人管理员在本机运行一个控制面，通过 SSH 管理获授权的 Linux 节点。模型可以提出候选修复，人决定是否执行。系统持久化每次下发意向并复检目标状态；经验也要经过人审方可再次使用。

## 1　以一次停服为例

```text
浏览器 Vue 3  ── 同源 REST、轮询 ──▶  Go 单进程（Gin，内嵌 SPA）
                                      ├─ SQLite  状态、任务、证据、审计
                                      ├─ SSH     探针、只读取证、已审批动作
                                      └─ HTTPS   诊断、独立审查、经验蒸馏
```

1. **声明**　草稿声明 `simple-ops-demo.service` 应为 `active`。用户试运行并确认报告，再携带内容版本、修订号、`probe_id` 和 `request_id` 激活。调度就绪后才周期采集。界面读取期望值与实际值，模型不负责判断确定性的服务状态。
2. **发现**　同节点、同基线、同规则的未关闭漂移只有一个事件。首次观测留下快照并安排诊断，后续偏差刷新计数。诊断会话按需检索已审核记忆、申请只读命令或提出修复。轨迹记录工具调用、审查结论和脱敏结果。
3. **决策**　例如首版计划包含多余动作，操作者可附约束驳回。新计划有新的版本，原计划失效。审批事务绑定所见的计划与版本，生成执行记录和后台任务。同一请求键重试取回原回执，其他请求不能再次执行已批准的计划。
4. **执行**　进入只读预检，已恢复则跳过。否则逐步验证前提，先在本地提交 `DispatchIntent`，再发起 SSH。若结果明确失败就停止余步，尽可能补采现场。若结果未知则持久隔离，等待核查。所有步骤成功后仍要验证目标规则。
5. **学习**　复检收敛后按条件入队蒸馏，草案对检索不可见。操作者选择新增、复用、替换或丢弃。历史会话引用的是当时命中内容的快照，后续编辑不会改写旧证据。

### 三个容易混淆的判定

| 观察 | 可以得出的结论 | 下一步 |
| --- | --- | --- |
| 审批接口返回执行 ID | 请求已受理 | 轮询执行详情，检查预检、步骤与验证 |
| SSH 返回退出码 0 | 这一步命令报告成功 | 有基线时按事件规则复检，仍偏离则转人工；无基线须人工确认 |
| 超时核查关闭了执行 | 原任务不再继续，核查满足解除隔离条件 | 继续看事件状态。仅当关联基线证据收敛才可据此结案 |

## 2　从 Part II 到 Part III 的关键调整

### 放弃推断式自动回滚

通用 Shell 动作可能已经产生不可逆副作用，断连也可能发生在远端成功、本地尚未收到结果的间隙。自动生成逆命令会引入第二次未经核实的修改。因此取消 `backup_cmd`、`rollback_cmd` 与远程备份目录。代价是部分失败需要人工处理，收益是每次下发都有可复查的意向和明确的停止边界。

- **明确失败**　Fail-Fast，保留已完成的步骤，跳过余步，事件转 `Escalated`。现场快照用于判断当前状态，不承诺还原。
- **结果未知**　`TimeoutUncertain → ManualReview`。重启若见已提交意向而结果未知，也不得重发。`node_runtime.isolated_execution_id` 绑定隔离来源，禁止新的冲突操作。
- **核查**　管理员提交脱敏依据，确认远端已结束或从未启动。有基线时还要引用同节点、同基线当前版本、在最后下发意向之后采集的最新有效成功快照。证据不全则继续隔离。通过时执行转 `UncertainClosed`。快照仍有漂移则事件保持人工处置；无基线需另行人工结案。

### 轮询、版本与请求键各管一件事

省去 SSE、事件补发和全局同步游标，前端按领域读取已持久化的最新状态。代价是多一次轮询等待，列表扩大后请求与渲染成本也会上升。`version` 标识内容版本。基线另用 `revision` 检测暂停后又恢复等内容未变的状态变化。激活、暂停、恢复、删除、批准、驳回、核查和人工结案使用 `request_id` 处理重复提交。若网络中断，重试同一操作应复用原键与原参数。改变意图后须先刷新状态。轮询单独不能保证写入幂等。

### 基线修改与旧任务

已激活基线先暂停再修改。暂停会产生巡检空窗，换来一个明确的当前版本和统一的试运行门槛。编辑期间可直接取消编辑并恢复原配置。保存后生成新草稿，原内容仅供查阅。在线编辑需要同时管理生效版本和待发布版本，留待有持续监控需求时设计。

调度注册任务、周期巡检结果及审批检查都使用基线修订号。旧巡检即便在恢复后才完成，也只能留作历史记录，不能新建或关闭事件。保留未结事件时可暂停和恢复，但修改或删除前必须结案。执行中和待核查的修复需要继续复检，暂停会被拒绝。

### 让等待审批的节点释放执行权

业务写入与 `outbox_tasks` 同事务提交。五类任务为 `RegisterSchedule`、`Diagnose`、`Replan`、`Execute`、`Distill`。领取时跳过忙节点，优先处理执行任务。绑定节点的诊断、重规划和执行领取 `node_runtime` 的所有权，任务结束即释放。等待人的审批期间不长期占用节点。全局诊断默认上限为 3。

每次新所有者取得单调递增的 `fencing_token`，租约为 30 秒，心跳每 8 秒尝试续约。更新须匹配持有者与令牌，过期任务不能以旧身份覆盖新状态。数据库令牌无法撤销已经离开本机的 SSH 请求，因此仍需意向记录与隔离核查。恢复逻辑按任务和执行阶段分别处理，不承诺跨网络的严格恰好一次执行。

### 分开判断采集、取证和修复

| 来源 | 放行条件 |
| --- | --- |
| 内置五类探针 | 严格校验规则参数，运行受控采集模板，无需模型裁决 |
| 模型动态取证、可选命令前提 | 敏感信息检查、Shell AST 静态检查、独立 Reviewer 的 `READ_ONLY` 结论。审查异常拒绝 |
| 修复动作 | 候选计划逐条通过 AST 静态检查，风险标签限 `READ_ONLY` 或 `MUTATING`，仍需人工核对目标、命令与版本后批准 |

计划详情显示步骤序号、说明、动作命令和风险等级。可选命令前提由服务端校验，当前计划详情没有单独的前提字段。若未来要求操作者逐项审阅前提，应同步扩展契约和界面。

静态层使用 `mvdan.cc/sh/v3` 解析结构，拒绝破坏性、不可解析及高风险混淆输入，保留常规只读命令的表达能力。第二层使用独立上下文，演示时与诊断使用相同模型名，可能出现相关误判。静态规则、模型判断和脱敏都有漏判风险。临时 root 演示环境不能推导出生产系统也可授予相同权限。

### 把记忆写入交给操作者

误诊一旦自动沉淀，会在后续同类事件中重复出现。因此即使复检通过，蒸馏结果也一律进入 `PendingReview`。模型检索按关键词和作用域标签评分，最多返回 5 条，命中内容保存在会话快照中。`Create` 产生可用条目，初始复用数为 0。`Reuse` 只增加目标的确认复用次数并丢弃草案。`Replace` 建立新旧版本的替代关系。`Discard` 终止草案。编辑和归档采用版本检查。代价是需要审核时间，也要处理重复草案。

## 3　26 项统一裁决追踪

编号沿用统一 MVP 设计规范第 2 节。下表代码位置相对源码根目录，Go 内部包名相对 `backend/internal/`。

| 编号 | 本阶段裁决与实现 | 复核入口 |
| ---: | --- | --- |
| 1 | 单用户个人版，保留 users 与鉴权中间件，仅开放 Admin 登录 | [`infra/auth.go`](../backend/internal/infra/auth.go)、[`api/router.go`](../backend/internal/api/router.go) |
| 2 | 应用首次建号，环境变量或一次性随机密码，SQL 不含初始口令 | [`backend/main.go`](../backend/main.go)、[`infra/auth.go`](../backend/internal/infra/auth.go) |
| 3 | 会话 POST、GET、DELETE，内存有效期 12 小时，重启需重新登录。Cookie 为 HttpOnly、SameSite=Lax、Path=/api/v1，无专用 CSRF 请求头 | [`api/router.go`](../backend/internal/api/router.go)、[`infra/auth.go`](../backend/internal/infra/auth.go) |
| 4 | openapi、platform、infra、security、recon、memory、api 七包。OpenAPI Generator 生成 DTO，Goose 迁移，纯 Go SQLite。GORM 用于登录查询，主要业务使用参数化 SQL。前端 Vue 3 + TS | [`scripts/generate.ps1`](../scripts/generate.ps1)、[`platform/store.go`](../backend/internal/platform/store.go)、[`frontend/src`](../frontend/src) |
| 5 | 真实 Linux，开放 OpenMetrics，外部告警联动延期 | [`platform/metrics.go`](../backend/internal/platform/metrics.go)、[`api/monitoring.yaml`](../api/monitoring.yaml) |
| 6 | REST 定时轮询，无 SSE、通用同步接口或事件出站表 | [`frontend/src/views`](../frontend/src/views)、[`api/router.go`](../backend/internal/api/router.go) |
| 7 | 业务响应 HTTP 200，信封含 code 与 data，业务码区分 200、400、403、404、500。指标采用文本格式 | [`api/router.go`](../backend/internal/api/router.go)、[`frontend/src/api/client.ts`](../frontend/src/api/client.ts) |
| 8 | 固定路径，读用查询参数，写主要用 POST。设置更新用 PUT，注销用 DELETE。UUID、UTC Unix 毫秒、探测和版本历史采用游标分页，其他列表维持原行为 | [`api/openapi.yaml`](../api/openapi.yaml)、[`api/common.yaml`](../api/common.yaml) |
| 9 | 乐观版本和领域回执。四种基线操作共用 manifest_operations 请求键。核查与人工结案共用 manual_reviews 请求键约束 | [`recon/decisions.go`](../backend/internal/recon/decisions.go)、[`recon/reviews.go`](../backend/internal/recon/reviews.go)、[`infra/manifests.go`](../backend/internal/infra/manifests.go) |
| 10 | SSH 首次信任，指纹改变后离线并持久阻断。核实后移除、重建新节点。同步测试连通性 | [`infra/nodes.go`](../backend/internal/infra/nodes.go)、[`platform/ssh.go`](../backend/internal/platform/ssh.go) |
| 11 | 分开记录健康、指纹异常、失败计数、退避和软删除。SSH 与模型凭据进入独立表，AES-256-GCM 加密并记录密钥版本 | [`platform/store.go`](../backend/internal/platform/store.go)、[`infra/nodes.go`](../backend/internal/infra/nodes.go) |
| 12 | 基线状态 Draft、Active、Suspended、Deleted，调度状态 Pending、Ready、Failed、Stopped。支持试运行、激活、暂停、恢复、暂停后编辑、软删除和历史查询。试运行报告有效 5 分钟 | [`infra/rules.go`](../backend/internal/infra/rules.go)、[`recon/manifests.go`](../backend/internal/recon/manifests.go) |
| 13 | 执行前只读预检、步间前提、失败即停并补采，不自动回滚 | [`recon/execute.go`](../backend/internal/recon/execute.go)、[`recon/execute_state.go`](../backend/internal/recon/execute_state.go) |
| 14 | 远端无需代理、运行标记或备份目录。下发意向先写本地 action_results | [`recon/execute_state.go`](../backend/internal/recon/execute_state.go)、[`recon/recovery.go`](../backend/internal/recon/recovery.go) |
| 15 | 审阅可批准或附约束驳回；不提供自由改命令或参数微调 | [`recon/decisions.go`](../backend/internal/recon/decisions.go)、[`frontend/src/views/IncidentPlanPanel.vue`](../frontend/src/views/IncidentPlanPanel.vue) |
| 16 | 超时隔离持久化，GET/POST 核查历史与证据，禁止未知动作自动重试 | [`recon/reviews.go`](../backend/internal/recon/reviews.go)、[`recon/execute_state.go`](../backend/internal/recon/execute_state.go) |
| 17 | 五类 Outbox 任务、节点租约和递增令牌、全局诊断上限 | [`recon/outbox.go`](../backend/internal/recon/outbox.go) |
| 18 | 故障六态 Open、Diagnosing、PendingApproval、Executing、Escalated、Resolved。来源为 Drift 或 Interactive，支持外部恢复、接手、重诊与结案 | [`recon/service.go`](../backend/internal/recon/service.go)、[`recon/recovery.go`](../backend/internal/recon/recovery.go) |
| 19 | 集群只读、指定节点主动排障、已有故障追问共用诊断会话与步骤。集群问答不创建修复事件 | [`recon/chat.go`](../backend/internal/recon/chat.go)、[`api/router.go`](../backend/internal/api/router.go) |
| 20 | AST 静态检查与独立语义审查，候选动作逐条静态检查 | [`security/gate.go`](../backend/internal/security/gate.go)、[`recon/diagnosis_tools.go`](../backend/internal/recon/diagnosis_tools.go) |
| 21 | 单端点、单凭据、独立诊断与审查模型字段。可设轮数、并发、超时、输出上限和脱敏规则。切换端点需新凭据 | [`security/policy.go`](../backend/internal/security/policy.go)、[`security/redact.go`](../backend/internal/security/redact.go) |
| 22 | SQLite 活跃记录的关键词与标签匹配，模型按需调用 search_memory。保留会话快照与引用，无 FTS5 | [`memory/search.go`](../backend/internal/memory/search.go)、[`memory/store.go`](../backend/internal/memory/store.go) |
| 23 | 所有草案待审，支持新增、复用、替换、丢弃。是否改过计划不构成自动批准依据 | [`memory/distill.go`](../backend/internal/memory/distill.go)、[`memory/manage.go`](../backend/internal/memory/manage.go) |
| 24 | 日常检索和详情仅展示 Active，原地编辑修复步骤递增版本，归档无需理由 | [`memory/manage.go`](../backend/internal/memory/manage.go) |
| 25 | 保留 21 张原表并新增 manifest_operations，共 22 张业务表。WAL、外键、递归触发器、5 秒忙等待、立即写事务，审计表禁止常规更新删除 | [数据库迁移](../backend/database/migrations/)、[`platform/store.go`](../backend/internal/platform/store.go) |
| 26 | 浅色侧栏，登录、节点管理、基线管理、故障与审批、排障对话、记忆管理、系统设置七页 | [`frontend/src/router/index.ts`](../frontend/src/router/index.ts)、[`frontend/src/App.vue`](../frontend/src/App.vue) |

<a id="deferred"></a>

## 4　增量计划与风险

OpenAPI 1.3.0 声明 48 条路径、54 个操作。路由实际挂载 43 条路径、48 个操作，含 `/metrics`。以下五条路径尚未挂载，生成模型存在不代表接口可调用。

| 延期路径 | 下阶段验收重点 |
| --- | --- |
| `GET/POST /api/v1/members` | 成员管理和三角色可见范围 |
| `POST /api/v1/members/role` | 角色变更、服务端授权与越权拒绝 |
| `POST /api/v1/members/disable` | 禁用后的访问和会话失效 |
| `POST /api/v1/plans/revise` | 仅允许白名单参数变化，生成新版本、重新审查，拒绝旧审批 |
| `GET /i` | 告警短链与鉴权跳转，配合 Prometheus 和 Alertmanager 验证告警送达 |

还需补图形化 YAML 表单，验证表单与文本往返一致。按 20 节点、60 秒周期、持续 30 分钟测试队列等待、探测尾延迟、SQLite 写争用、模型限流和故障恢复。扩展部署前还应隔离主密钥与数据库、落实节点最小权限、保护免登录指标、评估上下文外发和审计保留策略。SQLite 触发器约束正常写入，无法防止拥有本机文件权限的人替换数据库。

## 5　智能体协作与纠错

Antigravity 在隔离副本中根据接口、SQL 与任务说明起草大部分前端及业务代码，后来补充记忆与恢复测试。Codex 负责契约生成、数据库与加密、会话和模型连接、路由、调度恢复、集成、真实环境部署及验收。隔离副本仅用于提出改动，集成后的源码和测试结果决定交付版本。

| 迭代中观察到的问题 | 调整与验证 |
| --- | --- |
| 一种 TypeScript 生成方式遗漏 allOf 组合属性 | 改用 typescript-fetch，保留原字段命名，生成后做严格类型检查与真实响应 Schema 校验 |
| 分包起草出现 SQL 占位符数量、枚举与重复类型不一致 | 对照迁移与生成 DTO 合并，运行真实 SQLite 集成测试、Go 编译与竞态测试 |
| 正则兼容性及嵌套 JSON 脱敏不完整 | 修订规则，加入脱敏样本并检查持久化数据，模型端点切换要求新凭据 |
| 验收脚本曾因多一条只读后检、移除节点后仍要求节点指标而误报 | 限定可选后检为固定服务状态查询，指标检查移到移除前。补充报告落盘回归测试，失败只记录阶段和异常类型 |
| 代理额度中断，部分输出未自检，后续副本可能缩短测试 | 逐项复核集成内容，按真实链路与局部可控试验分别保留验收记录 |

工具擅长并行起草与补充测试，但对跨包约定、真实运行环境和失败语义的推断可能不完整。人工仍须决定哪些动作获准执行、哪些经验适合保留，以及哪些结果足以支持对外结论。此处只记录工具分工，不代填团队成员贡献或课堂反馈。
