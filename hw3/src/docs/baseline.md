# 声明式基线与探针规范

基线由节点、名称、探测间隔（正整数秒）、可选运维意图、YAML 正文组成。YAML 顶层仅允许 `rules`。正文是单文档，允许 1 到 256 条规则。每条必须包含 `type` 和文档内唯一的 `key`，后者由 1 到 64 个英文字母、数字、下划线、点或短横线组成。探测报告和故障使用 `type:key` 标识同一条规则。拒绝未知字段、重复键和多文档输入。不要在正文或意图中放置凭据、命令或自定义脚本。

```yaml
rules:
  - type: systemd
    key: web
    unit: simple-ops-demo.service
    expected_state: active
  - type: resource
    key: root
    disk_mount: /
    max_disk_percent: 90
    max_mem_percent: 95
```

可直接复制[完整五类示例](./example.yaml)。其中 `port:ssh` 仅检查受管机本地的 TCP 22。演示 HTTP 服务使用另一个端口 18080，停掉它时只触发一个服务事件，便于观察去重和复检。需要检查 HTTP 端口时，可单独把端口规则改为 18080。

| 规则 | 字段和允许值 | 采集和判定 |
| --- | --- | --- |
| `systemd` | `unit` 为受限字符的单元名。`expected_state` 为 `active`、`inactive`、`failed`、`activating`、`deactivating`、`reloading` 或 `maintenance` | 读取 `systemctl show`，比较 `ActiveState` |
| `docker` | `container` 为合法容器名或 ID。`expected_status` 为 `created`、`restarting`、`running`、`removing`、`paused`、`exited` 或 `dead` | `docker inspect` 返回运行状态。`require_healthy: true` 额外要求健康检查通过，默认关闭 |
| `port` | `port` 取 1–65535，`host` 默认 `127.0.0.1`，`protocol` 仅支持 `tcp` | 从受管主机发起受控连接。优先使用 Python 3，其次用 nc 或 Bash 与 timeout。仅针对获授权的目标 |
| `cert` | `target` 为证书绝对路径或 `host:port`，`min_days_remaining` 为非负整数 | 读取 OpenSSL 证书到期时间，剩余整天数不低于阈值。此项只检查到期时间 |
| `resource` | `disk_mount` 和 `max_disk_percent` 成对提供。可单独或同时提供 `max_mem_percent`。百分比大于 0 且不超过 100 | 读取 `df -P` 和内存统计，实际占用率不得超过对应阈值。最近有效值用于总览 |

## 版本、探测与恢复

1. 保存新草稿得到稳定的 `manifest_id`、内容版本 `version=1` 和修订号 `revision=1`。编辑时同时提交 `manifest_id`、`version` 和 `revision`，每次成功保存追加内容版本。保存、激活、暂停、恢复和删除均递增修订号。更换目标节点需另建基线。
2. 内置探针再次校验参数，经单个 SSH 连接批量采集，不发送给模型审查。报告包含按规则排序的 `expected`、`actual` 和 `drifted`。连不上、工具异常或缺少结果时不当作期望状态已满足。
3. 试运行结果 5 分钟有效。成功采集到漂移也可激活。激活须绑定同节点、同基线、当前版本的有效报告，首次请求写入调度任务；同一请求标识重试不会重复调度。
4. 调度为 `Ready` 后才周期巡检。实测持续不符时只更新同一未关闭事件。若外部恢复，终止相关诊断并作废待审批计划。执行中或待隔离核查时不会因一次新采样提前结案。
5. 执行后按事件对应的规则复检。失败、未知、未收敛、无基线等情形分别保留证据并转人工。未实际完成修复的自然恢复不蒸馏记忆。

## 操作已有基线

| 目的 | 在「基线管理」中的操作 | 结果 |
| --- | --- | --- |
| 暂停或恢复巡检 | 选中基线，点击「暂停基线」。未修改时可点「恢复巡检」 | 暂停保留事件，恢复后等待调度就绪和新一轮巡检 |
| 修改配置 | 暂停后点「编辑基线」，修改名称、间隔、运维意图或 YAML，然后「保存并试运行」 | 同一 ID 下生成新草稿，确认报告后再点「激活基线」。保存前可取消编辑 |
| 查看探测 | 打开「探测历史」，按类型、结果或版本筛选，点击记录 | 查看耗时、错误、逐规则期望与实测值。失败与超时都不能证明基线正常 |
| 复用试运行 | 在当前草稿的历史中打开有效的成功试运行，点击「载入试运行报告」 | 只载入报告，激活仍需单独确认。未保存编辑、旧版或已过期报告不可用 |
| 查看版本 | 打开「版本历史」，选择版本号 | 查看保存时的 YAML、间隔、名称及运维意图 |
| 删除基线 | 选中草稿或已暂停的基线，点击「删除基线」并确认 | 从列表隐藏，保留历史和审计，控制台暂不提供恢复删除 |

暂停仅停止未来的周期巡检。已发出的只读采集可能稍后出现在历史中，但不能影响后续修订的事件。执行中或等待隔离核查时不能暂停。存在未结事件时不能修改和删除，可先恢复巡检或按现有流程处置故障。暂停期间禁止批准关联修复，恢复后须等本次启用的证据确认该规则仍有漂移。

可对照 [rules.go](../backend/internal/infra/rules.go)、[probe.go](../backend/internal/recon/probe.go) 和 [manifests.yaml](../api/manifests.yaml) 复核。
