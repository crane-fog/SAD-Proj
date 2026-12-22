---
marp: true
theme: default
paginate: true
size: 16:9
style: |
    section {
      font-family: 'Calibri', '华文中宋', 'Microsoft YaHei', sans-serif;
      background-color: #ffffff;
      padding: 68px 50px 36px 50px;
      font-size: 25px;
      line-height: 1.5;
      color: #1e293b;
      justify-content: flex-start;
    }
    section::after {
      position: absolute;
      right: 40px;
      bottom: 16px;
      font-size: 0.78em;
      color: #9e9e9e;
      font-family: 'Calibri', '等线', sans-serif;
    }
    section header {
      position: absolute;
      top: 0;
      left: 0;
      right: 0;
      margin: 0;
      padding: 8px 50px;
      background: #3949ab;
      color: white;
      font-family: 'Calibri', '等线', sans-serif;
      font-size: 0.8em;
      font-weight: bold;
      line-height: 1.75;
    }
    h1, h2 {
      font-family: 'Calibri', '等线', 'Microsoft YaHei', sans-serif;
      color: #3949ab;
      margin-top: 0.05em;
      margin-bottom: 0.42em;
    }
    h2 {
      font-size: 1.32em;
      border-bottom: 2px solid #e8eaf6;
      padding-bottom: 4px;
    }
    h3 {
      color: #3949ab;
      font-size: 0.96em;
      font-weight: bold;
      margin: 0.25em 0 0.25em 0;
    }
    ul, ol {
      margin: 0.2em 0;
      padding-left: 1.15em;
    }
    li {
      margin-bottom: 0.34em;
    }
    table {
      font-size: 0.78em;
      width: 100%;
      border-collapse: collapse;
      margin: 0.3em 0;
    }
    th {
      background-color: #e8eaf6;
      color: #283593;
    }
    td, th {
      padding: 8px 10px;
    }
    section.lead {
      text-align: center;
      background: #f5f7fa;
      padding-top: 0;
      justify-content: center;
    }
    section.lead header {
      display: none !important;
    }
    section.lead h1 {
      color: #3949ab;
      font-size: 1.95em;
      margin-top: 0;
    }
    section.lead h2 {
      color: #5c6bc0;
      border: none;
      font-size: 1.02em;
      font-weight: normal;
    }
    section.cover {
      text-align: left;
      padding: 80px 96px;
      background: #f5f7fa;
      justify-content: center;
    }
    section.cover header {
      display: none !important;
    }
    section.cover h1 {
      position: static;
      background: none;
      color: #3949ab;
      font-size: 2.05em;
      margin-bottom: 0.25em;
      padding: 0;
      line-height: 1.25;
      border: none;
    }
    section.cover h2 {
      color: #000000;
      font-family: 'Calibri', '霞鹜文楷', 'Microsoft YaHei', sans-serif;
      font-weight: normal;
      font-size: 1.18em;
      border: none;
      margin-bottom: 1.1em;
    }
    .diagram {
      display: block;
      margin: 0.3em auto 0;
      max-width: 98%;
      width: auto;
      height: auto;
      object-fit: contain;
      border: 1px solid #e2e8f0;
      border-radius: 6px;
    }
    .shot {
      display: block;
      margin: 0.2em auto;
      max-width: 100%;
      max-height: 185px;
      object-fit: contain;
      border: 1px solid #cbd5e1;
      border-radius: 6px;
    }
    .shot-placeholder {
      display: flex;
      flex-direction: column;
      align-items: center;
      justify-content: center;
      text-align: center;
      border: 2px dashed #9fa8da;
      background: #f5f7fa;
      color: #5c6bc0;
      border-radius: 6px;
      padding: 14px 12px;
      min-height: 148px;
      font-size: 0.78em;
      line-height: 1.5;
      margin-top: 0.2em;
      margin-bottom: 0.4em;
    }
    .shot-placeholder strong {
      color: #3949ab;
      font-size: 1.05em;
      margin-bottom: 4px;
    }
    code {
      font-size: 0.84em;
      background: #f1f5f9;
      padding: 1px 4px;
      border-radius: 3px;
    }
    .blue {
      color: #3949ab;
      font-weight: bold;
    }
    .columns {
      display: grid;
      grid-template-columns: 1fr 1fr;
      gap: 1.0em;
      align-items: start;
    }
    .columns-64 {
      display: grid;
      grid-template-columns: 1.2fr 0.8fr;
      gap: 1.0em;
      align-items: start;
    }
    .card {
      background: #f8fafc;
      border-left: 4px solid #3949ab;
      padding: 14px 18px;
      border-radius: 4px;
      margin-bottom: 0.45em;
      font-size: 0.92em;
    }
    .card h3 {
      margin-top: 0;
      margin-bottom: 0.35em;
    }
    .compact {
      font-size: 0.9em;
    }
    .flow-bar {
      display: grid;
      grid-template-columns: repeat(5, 1fr);
      gap: 0.6em;
      margin: 0.35em 0 0.75em;
    }
    .flow-step {
      background: #f5f7fa;
      border-top: 3px solid #3949ab;
      border-radius: 4px;
      padding: 10px 12px;
      font-size: 0.78em;
      line-height: 1.45;
    }
    .flow-step strong {
      display: block;
      color: #3949ab;
      font-size: 1.08em;
      margin-bottom: 4px;
    }
math: mathjax
---

<!-- _class: cover -->

# 具备长期记忆的声明式个人运维 Agent

## 系统分析与设计

2450313 徐佳咏&emsp;2351428 徐之涵&emsp;2352626 马小云&emsp;2451405 刘宸瑞

<!--
[刘宸瑞]

老师好，我们汇报的项目是 具备长期记忆的声明式个人运维 Agent，下面介绍我们对设计的优化与实现。
-->

---

<!-- _header: '' -->

# 目录

1. **项目背景与架构**
2. **设计演进**
3. **PoC 评估**
4. **系统演示**
5. **智能体实践**
6. **局限与后续方向**

<!--
汇报有这样六部分。
-->

---

<!-- _class: lead -->

# 一、项目背景与架构

<!--
先看项目背景与架构。
-->

---

<!-- header: 一、项目背景与架构 -->

## 项目背景

<div class="columns compact">
<div>

### 面向场景

- **目标用户**：个人开发者及小型团队

<br/>

### 需求

- **排障重复**：常见服务宕机、磁盘告警反复手工 SSH 排查
- **平台过重**：企业级运维与监控体系部署维护成本过高
- **安全顾虑**：直接让通用 Agent 操作终端缺少防误操作与审计能力

</div>

<div>

### 方案定位

| 现有方案               | 既有局限             | 本项目定位                           |
| :--------------------- | :------------------- | :----------------------------------- |
| **传统脚本 / Ansible** | 静态规则，无推理     | 确定性巡检 + Agentic 诊断            |
| **企业运维平台**       | 繁重，上手成本高     | 单二进制轻量部署                     |
| **通用 AI 工具**       | 缺持续监测与审计能力 | 周期性检测 + 命令安全审查 + 长期记忆 |

<div class="card" style="margin-top: 0.55em;">

弥合重型企业运维平台与手工 SSH 排障之间的断层

</div>

</div>
</div>

<!--
我们的项目主要面向个人开发者和小团队。日常维护几台服务器时有三个主要的痛点：常见故障需要反复手工排查；企业运维平台部署和维护太重；直接使用通用 AI 又缺少持续检测能力。

相比传统脚本的静态规则、企业平台过重、通用 AI 缺持续监测，我们的定位是做一款轻量级个人运维控制面，把持续监测、安全可控的 Agentic 诊断和可靠的长期记忆结合起来，以此弥合重型企业级运维平台和个人手工排障之间的断层。
-->

---

## 系统总体架构

<img class="diagram" src="assets/arch_refined.png" style="max-height: 340px;" alt="优化后系统总体架构图">

<div>

**单二进制交付**：Go 后端服务的可执行文件与构建后的前端静态文件打包为单文件，并使用 SQLite 数据库
**无目标端代理**：受管 Linux 节点仅需启用 SSH 服务，不需要安装额外的服务
**后端模块解耦**：基于前期分析的四个业务域设计，Go 后端分模块撰写单向依赖的多个独立包

</div>

<!--
这是我们优化后实现的总体架构，我们为了部署轻量化的目标，选择以单个二进制文件的形式交付，构建好的前端网页在编译时内嵌在后端可执行文件里。用户通过浏览器来访问、交互这个控制面；同时它通过 SSH 来连接受管节点，使用本地 SQLite 文件作为数据库，这样在部署它时，用户不需要去安装任何形式的客户端，也不需要额外部署数据库。

然后看后端代码内部，它按我们之前分析的四个业务域设计，切成了七个独立模块，保持模块间的单向依赖，每个模块都负责各自的具体任务；同时各个模块也按需使用由 OpenAPI 接口文档生成的共享数据模型。

[*这里不用讲，仅防老师提问“四个业务域是什么”的说明：1.人工交互：对应 recon 包；2.长期记忆：对应 memory 包；3.安全管控：对应 security 包；4.基础设施：对应 infra、platform 包]
-->

---

## 运行流程与实现能力

<div class="flow-bar">
  <div class="flow-step"><strong>1. YAML 状态声明</strong>用户通过 YAML 定义期望的节点状态</div>
  <div class="flow-step"><strong>2. 周期检测</strong>依据 YAML 声明，周期性地用相应的预置探针命令检测节点状态</div>
  <div class="flow-step"><strong>3. 故障只读诊断</strong>Agent 自主查询记忆、只读命令诊断</div>
  <div class="flow-step"><strong>4. 审批执行</strong>人工审批修复草案，执行并复查</div>
  <div class="flow-step"><strong>5. 长期记忆</strong>故障事件结束后生成记忆草稿，人工审核入库</div>
</div>

<div>

- **节点**：节点接入、五类内置监控探针命令、周期巡检
- **监控观测**：提供 OpenMetrics `/metrics` 监控指标接口
- **多模式对话**：支持集群只读问答、指定节点排障与故障追问
- **安全审批**：双层命令安全审查、驳回重规划
- **长期记忆**：排障后经验经人工审核入库、检索复用与版本维护

</div>

<!--
系统的整个运行流程是这样的，首先用户通过撰写 yaml 来定义期望的节点状态；系统会根据这份声明，周期性地去检测节点实际状态；如果发现异常，调起 Agent 去查记忆并执行只读诊断；诊断结果会生成修复草案，交由人工审批，审批通过后执行修复，并自动复查；最后故障结案后生成记忆草稿，交由人工审核入库。
-->

---

## 运维 Agent 设计

<img class="diagram" src="assets/safety_and_memory.png" style="max-height: 245px;" alt="分层安全门及记忆闭环流程图">

<div class="columns compact" style="margin-top: 0.4em;">
<div class="card">

### 运行边界

- **会话**：自动诊断、重规划、三模式对话共用 ReAct 循环
- **工具**：记忆检索、只读命令、方案提案三项工具
- **执行约束**：最大轮次、全局并发、命令超时、输出截断
- **长期记忆**：通过记忆检索工具按需检索历史经验，新经验经人工审核后生效

</div>
<div class="card">

### 安全护栏

- **分层审查**：AST 解析黑名单拦截破坏性命令 + 独立模型判断命令语义
- **脱敏**：远端输出先脱敏再入上下文
- **审批执行**：人工审批修复草案，执行并复查

</div>
</div>

<!--
这是项目里的运维 Agent 设计。

我们给模型提供记忆检索、只读命令和方案提案三项工具，在出现故障事件的时候，系统会把事件上下文交给大模型，大模型主动调用记忆检索和只读命令工具，参考历史经验地去在目标节点上排查故障，然后通过提案工具去将修复草案交由人工审批，人工审批时可以给出解释地驳回，让模型重新思考方案。同时我们也支持人在无故障事件时主动去发起提问。
-->

---

<!-- _class: lead -->

# 二、设计演进

<!--
第二部分，设计演进与决策依据。
-->

---

<!-- header: 二、设计演进 -->

## 变更总览

| 决策主题     | Part II 原设计      | Part III 优化设计                     | 主要动机             |
| :----------- | :------------------ | :------------------------------------ | :------------------- |
| **修复容错** | 远端备份 + 自动回滚 | 预检 + 出错即停止                     | 避免混合态，无误操作 |
| **并发控制** | 全周期单节点锁      | 异步队列，待审批释锁                  | 消除慢审批锁饥饿     |
| **实时通信** | REST + SSE 重放     | 纯 HTTP 轮询                          | 去除过度工程化       |
| **安全边界** | 窄白名单 + AST      | AST 黑名单 + 语义审查                 | 减少误杀             |
| **长期记忆** | FTS5 + 自动覆盖     | 简单文本关键词检索 + 人工选择记录策略 | 防污染知识库         |

<!--
对比第二部分的设计，我们主要做了五项调整，这些大部分是我们在实际尝试实现的时候遇到的问题：包括 Agent 提出的修复草案的执行细节、节点并发控制、前后端通信、命令安全管控和长期记忆上的问题。
-->

---

## 变更决策

<div class="columns compact">
<div class="card">

### 放弃自动回滚

- **原因**：Shell 变更常不可逆，前期设计时的“附失败回滚命令”过于理想化
- **决策**：明确运行失败即停止，隔离节点由人工核查
- **权衡**：部分失败交人工善后，换取无误操作

</div>
<div class="card">

### 使用前端轮询而非 SSE

- **原因**：个人轻量场景下，维护 SSE 断线重放、代理防缓冲等功能属于过度工程化
- **决策**：改为按页面由前端执行短周期 HTTP 轮询
- **权衡**：略增秒级延迟，在个人无并发场景下完全可接受

</div>
</div>

<!--
这里详细讲一下两项变更取舍。

第一是放弃自动回滚。我们一开始设计的时候，原本设想要求 Agent 给每步变更命令都搭配备份及回滚命令，但这显然是一个过于理想化的操作，我们不能保证所谓“回滚”的完整性，失败反而造成更糟的混合态。出于简化流程的考虑，我们现在改为出现失败立刻停止，隔离节点交人工核查。代价是部分失败需人工善后。

第二是用前端轮询替代 SSE。在我们的项目面向的个人轻量场景下，去设计维护 SSE 断线重放这类功能过于工程化了。我们改让前端去做轮询，会有几秒的延迟，但在个人无并发场景下完全可接受，能大幅降低整体设计开发的复杂度。
-->

---

## 设计决策

<div class="columns compact">
<div class="card">

### 单可执行文件交付

- **原因**：面向个人、小团队，追求开箱即用，放弃微服务、独立数据库等重型部署
- **决策**：Go 单进程内嵌构建后前端资源，数据全部存入本地单文件 SQLite
- **权衡**：SQLite 单时刻仅支持单写操作，因而需限制并发诊断数、缩小事务范围

</div>
<div class="card">

### 纯文本关键词记忆检索

- **原因**：对向量库和外部向量化接口的维护工作会破坏轻量定位，且运维排障场景高度依赖具体组件名、报错片段
- **决策**：基于 SQLite 做纯文本关键词匹配，不引入向量数据库
- **权衡**：语义泛化弱于向量检索，通过规范提取关键词、支持模型多轮组合检索弥补

</div>
</div>

<!--
再看两项我们没有改变的设计决策。

一是单可执行文件交付。为了开箱即用，放弃微服务和独立数据库，采用 Go 单文件内嵌前端加单文件 SQLite。针对 SQLite 单写约束，我们通过限制并发诊断数、缩小事务范围来化解。

二是纯文本关键词记忆检索。引入外部向量库会破坏项目的轻量定位并增加维护成本，而运维排障高度依赖具体组件名和报错片段，字面匹配直观且易于人工理解。在语义检索上的不足，可以通过规范提取关键词和模型多轮组合检索来弥补。
-->

---

<!-- _class: lead -->

# 三、PoC 评估

<!--
第三部分，PoC 评估。
-->

---

<!-- header: 三、PoC 评估 -->

| 验证维度       | 关注问题                                     | 验证结果                                               |
| :------------- | :------------------------------------------- | :----------------------------------------------------- |
| **命令安全**   | 混淆高危指令拦截、只读命令放行、敏感凭据脱敏 | AST 拦截管道/子 Shell 混淆；常规只读放行，凭据有效脱敏 |
| **真机全链路** | 在真实设备跑通五类探针、诊断修复             | 独立 Linux 测试机完成五类探针、停服排障全流程实机验证  |
| **纯文本记忆** | 不引入向量库，关键词能否召回同类故障历史经验 | 复发故障通过关键词命中记忆来辅助定位                   |

<div class="card compact" style="margin-top: 0.45em;">

### 验证带来的设计调整

- **放宽只读安全白名单**：早期窄白名单易误杀合法排查，改为黑名单拦截 + 独立大模型语义审查
- **激活前强制试运行**：错误 YAML 直接进入周期检测会持续报错，增设试运行机制

</div>

<!--
我们重点验证了三块：命令安全上，构造管道、子 Shell 混淆高危命令和敏感输出样本，确认 AST 能有效拦截混淆语法，常规只读正常放行，凭据有效脱敏；我们也验证了整个系统真实全流程运行；同时也确认复发故障能通过关键词命中历史经验辅助定位。

这些验证也带来了两项调整：早期窄白名单在真机排障中频繁误杀合法命令，改为 AST 黑名单加独立语义审查；以及如果提供了错误的 YAML，在周期检测会持续出现不必要的报错，因此在激活前强制加入试运行。
-->

---

<!-- _class: lead -->

# 四、系统演示

<!--
[徐佳咏]

接下来是系统演示。
-->

---

<!-- _class: lead -->

# 五、AI 编程实践

<!--
[徐之涵]

第五部分，AI 编程。
-->

---

<!-- header: 五、AI 编程实践 -->

**契约约束**：以 OpenAPI 接口文档、SQL Schema 作为契约，约束并行开发

**工具分工**：Gemini 沟通各类设计决策、完成业务代码实现；
&emsp;&emsp;&emsp;&emsp;&emsp;GPT 负责契约生成、指派 Gemini 进行模块实现、集成验收

**验证**：人工完成全流程测试，确认符合设计预期；做细节微调

<!--
开发过程中，我们先在充分解释项目设定的情况下，让 Agent 识别需要做出的设计决策，逐个人工确认；然后让它设计好 API 接口文档和 SQL 数据表结构，以此约束开发；在完成前期各类文档工作和设计决策确认之后，使用 GPT 作为主 Agent，让它自主指派 Gemini 去分工实现各个模块，并做集成验收；最后由人工完成全流程测试并做一些细节的微调。
-->

---

<!-- _class: lead -->

# 六、局限与后续方向

<!--
[马小云]

最后是第六部分，局限与后续方向。
-->

---

<!-- header: 六、局限与后续方向 -->

<div class="columns compact">
<div class="card">

## 当前局限

**未考虑多用户**：仅设计了单用户场景，无权限系统、未严格考虑前端并发操作

**告警**：仅前端显示故障，未提供出现故障、需人工审批等情况时的告警推送能力

**检测类型**：目前仅预设了五类探针命令，缺少自定义扩展能力

</div>
<div class="card">

## 演进方向

**多用户**：提供简单的多用户角色权限设计，以支持小型团队使用

**外部集成**：结合已有的 /metrics 指标接口，考虑为用户提供 Alertmanager 这类外部告警系统的参考配置

**扩展探针**：补充预置的监测探针类型，并提供自定义扩展能力，允许用户自行添加新的声明式检测类型

</div>
</div>

<!--
当前版本有三处主要局限，对应后续演进方向：

一是目前我们的项目仅面向单用户，无权限体系，也没有严格考虑前端并发，后续会补充轻量级的多用户角色权限，从而支持小团队使用。

第二，故障和待审批条目目前仅在前端展示，后续会结合已有的 metrics 接口，提供对接 Alertmanager 等外部告警系统的参考配置。

第三，目前仅预设了五类探针命令，后续会补充更多内置类型，并开放自定义扩展能力。
-->

---

<!-- _class: lead -->

# 谢谢

<!--
以上就是我们的汇报，谢谢老师。
-->
