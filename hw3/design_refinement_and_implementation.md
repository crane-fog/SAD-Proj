---
toc:
    depth_to: 2
puppeteer:
    format: "A4"
    printBackground: true
    timeout: 3000
    margin:
        top: 10mm
        bottom: 10mm
        left: 14mm
        right: 14mm
---

<style>
.markdown-preview.markdown-preview {
    font-family: "Times New Roman", "宋体";
    font-size: 11pt;
}
.markdown-preview.markdown-preview svg,
.markdown-preview.markdown-preview img {
    max-width: 100% !important;
    height: auto !important;
    display: block;
    margin: 10px auto;
}
</style>

<center><h3 style="margin: 10px;">Design Refinement and Implementation<br/>A Declarative Personal SysOps Agent with Adaptive Long-Term Memory</h3><b>2450313 徐佳咏&emsp;2351428 徐之涵&emsp;2352626 马小云&emsp;2451405 刘宸瑞</b></center>

## 0. Table of contents

[TOC]

## 1. Summary

Individual developers and small teams operating small-scale Linux server fleets commonly face three recurring challenges: routine service failures and resource alerts require repetitive manual SSH troubleshooting; enterprise operations and monitoring suites incur excessive deployment and maintenance overhead; and applying general-purpose AI tools directly to a terminal lacks continuous detection, safety guardrails, and auditing. This project bridges the gap between heavyweight enterprise platforms and manual troubleshooting by building a lightweight personal operations control plane that unifies declarative periodic health checks, controlled read-only agent diagnostics, human-approved remediation execution, and reusable long-term memory into a closed loop.

In Part III, we translated the Part II system design into a working prototype. The backend is implemented in Go with the Vue 3 frontend statically embedded at compile time, persistence relies on a single local SQLite file, and managed Linux nodes only require a standard SSH service with no target-side agent installation. The prototype currently implements the core end-to-end workflow: node onboarding, YAML baseline authoring and dry runs, periodic anomaly detection, agent retrieval of historical memory and read-only diagnostics, human approval or constraint-guided rejection and replanning, controlled remediation execution with automatic post-verification, and post-resolution experience draft generation with human review before memory storage. It also supports multi-mode troubleshooting chat for scenarios without baselines and exposes a standard OpenMetrics endpoint.

Compared with the initial Part II design, implementation and real-host testing led us to simplify or refine several overly idealized or complex mechanisms: we dropped LLM-inferred backup and automatic rollback commands in favor of pre-execution checks, fail-fast execution, and persistent node quarantine when remote outcomes are uncertain; we replaced persistent SSE connections and event replay with page-scoped short-interval HTTP polling; we narrowed the per-node mutex scope to active diagnosis and execution phases to avoid lock starvation during human approval waits; we replaced an overly narrow read-only command allowlist with a Shell AST denylist paired with an independent semantic reviewer model; and we required human review before any post-incident experience draft enters long-term memory.

Our work in this phase shows that for a personal operations system carrying high operational risk, controlling architectural complexity and enforcing explicit safety boundaries matter more than accumulating mechanisms. In operations scenarios, balancing agent autonomy against operational safety is a central design trade-off. While AI-assisted coding substantially accelerates prototype development, engineers still need to establish design decisions and interface contracts upfront and perform final validation on real hosts.

## 2. Refined Design

### 2.1 Overall Architecture

To achieve lightweight deployment and zero-intrusion management of target nodes, the system's logical layering and deployment topology are structured as follows:

![Refined System Architecture](./slide/assets/arch_refined.png)

**Logical Architecture**: Following the four business domains defined earlier (Human Interaction, Long-Term Memory, Safety Control, and Infrastructure), the Go backend is organized into seven independent packages with strict unidirectional dependencies. `api` handles HTTP routing, same-origin session authentication, and hosting of embedded frontend static assets; `recon` orchestrates declarative baseline health checks, fault diagnostics, approval-gated execution, and node quarantine clearance; `memory` manages retrieval, draft distillation, review, and maintenance of historical operational experience; `security` enforces static Shell AST blocking, semantic review, output redaction, and runtime safety policies; `infra` manages authentication sessions, audit logs, node inventory, and YAML baselines; `platform` encapsulates local SQLite access, credential encryption, SSH client operations, LLM HTTP calls, and metrics export; and `openapi` holds shared data models generated from the OpenAPI contract for cross-package use.

**Deployment Architecture**: The backend control plane is compiled into a single executable with the built frontend assets embedded inside. At runtime, it requires only a single process and a local data directory (holding the SQLite database file and local encryption master key), with no external database or auxiliary service dependencies. Administrators access the Web console via a browser; managed Linux nodes only need standard SSH enabled; LLM inference is performed over HTTPS against cloud or self-hosted OpenAI-compatible endpoints; and external monitoring systems (such as Prometheus) can scrape the `/metrics` endpoint on demand.

**Technology Stack**:

| Layer            | Selected Technology                          | Alternatives Considered               | Rationale                                                                                                                                 |
| :--------------- | :------------------------------------------- | :------------------------------------ | :---------------------------------------------------------------------------------------------------------------------------------------- |
| Backend Service  | Go + Gin Web framework                       | Python / FastAPI                      | Supports cross-platform compilation into a single binary with statically embedded frontend assets and no runtime environment dependencies |
| Data Storage     | Pure-Go SQLite (WAL mode) + Goose migrations | PostgreSQL / standalone database      | Zero separate deployment or maintenance overhead; single-file backup and migration; sufficient for lightweight workloads of 1–20 nodes    |
| Web Console      | Vue 3 + TypeScript + Vite                    | React / separate static hosting       | Build artifacts are served directly by the backend, eliminating CORS setup and an extra Web server                                        |
| Remote Execution | `golang.org/x/crypto/ssh`                    | Ansible / target-side agent           | No target-side daemon or temporary file residue, preserving zero-intrusion node management                                                |
| Command Parsing  | `mvdan.cc/sh/v3` (Shell AST)                 | Pure regex matching / LLM-only checks | Accurately detects obfuscated constructs such as pipes and subshells; more reliable than regex and independent of LLM stability           |

### 2.2 SysOps Agent Safety Design

Automated fault diagnosis, rejection-triggered replanning, and interactive troubleshooting chat all share the same ReAct reasoning loop. The agent is granted only three tool capabilities: historical memory retrieval, read-only command execution on managed nodes, and remediation plan submission.

Safety controls apply tiered enforcement based on command origin, following the end-to-end control flow below:

![Layered Safety Gates and Long-Term Memory Loop](./slide/assets/safety_and_memory.png)

1. **Read-Only Periodic Probes**: Generated directly by the control plane from parameterized built-in templates without involving an LLM, ensuring zero inference cost and deterministic behavior during routine health checks.
2. **Dynamic Read-Only Investigation**: Every command issued by the agent during diagnosis passes through two sequential gates. Gate 1 performs static Shell AST parsing to block destructive commands, high-risk pipe combinations, nested interpreter invocations, and unparseable syntax. Gate 2 delegates semantic read-only verification to an independent reviewer model with isolated context, following a fail-closed policy on review errors. All remote command outputs are redacted locally for sensitive credentials before entering model context or persistent storage.
3. **Remediation Execution and Memory Loop**: Each mutation step in a proposed remediation plan must pass Gate 1 static blocking, while final execution authority remains strictly with human approval. Operators may approve execution or reject the plan with natural-language constraints to drive agent replanning. Once remediation succeeds and automatic post-verification confirms recovery, the system generates an experience draft; drafts remain invisible to retrieval by default and enter long-term memory only after human review and confirmation.

### 2.3 Key Design Decisions

1. **Single-Executable Delivery and Embedded SQLite Database**
    - **Choice**: Implement the backend in Go with all business logic running in a single process; embed the built Vue 3 frontend directly into the binary via `go:embed` for single-executable delivery; store all data in a single local SQLite database file.
    - **Rejected Alternatives**: Microservices decomposition, separate frontend/backend deployment, and standalone databases such as PostgreSQL. While advantageous under high concurrency, they introduce significant operational complexity beyond the scale and deployment goals of this project.
    - **Rationale**: Targeting individual developers and small lab teams, the system aims for out-of-the-box deployment within 10 minutes. A single binary with an embedded database removes the need for Nginx, standalone database services, or container orchestration; deployment requires only copying one file, backups involve only the database file and SQLite WAL files, and performance is ample for several to a few dozen nodes.
    - **Drawbacks**: The monolith shares a single process's resources, and SQLite allows only one writer at a time. The system must bound concurrent diagnostic jobs and keep database transactions narrow to avoid contention.

2. **Plain-Text Keyword Memory Retrieval**
    - **Choice**: Store summarized, human-verified historical incident experiences as structured plain text in the existing SQLite database, and retrieve them during diagnosis via plain-text keyword matching in SQLite.
    - **Rejected Alternatives**: Semantic retrieval backed by a dedicated vector database and an external text-embedding model.
    - **Rationale**: A vector database requires separate deployment and maintenance alongside an extra embedding API, undermining single-file lightweight deployment while adding inference cost and failure points. Moreover, server failures depend heavily on exact component names, error snippets, and status codes; plain-text keyword matching is direct, interpretable, and well suited to personal or small-team memory repositories of at most hundreds to a few thousand entries.
    - **Drawbacks**: Plain-text matching offers lower recall than semantic vector search when symptoms are phrased differently with similar meaning. The system mitigates this by extracting standardized symptom keywords and scope tags during experience distillation and allowing the LLM to issue multiple queries with different keyword combinations during diagnosis.

3. **Pre-Checks, Fail-Fast Execution, and Quarantine Clearance**
    - **Choice**: Remove remote backups and automatic rollback; run read-only pre-checks before remediation, record execution intent locally prior to each remote step, stop immediately and collect diagnostic context upon explicit failure, and persistently quarantine the node when timeout or disconnect leaves remote state uncertain until an operator inspects the host and submits clearance evidence.
    - **Rejected Alternatives**: The Part II design of remote temporary backup directories paired with LLM-inferred backup and reverse-order automatic rollback commands.
    - **Rationale**: General Linux shell mutations frequently have irreversible side effects, and LLM-inferred rollback commands lack transactional guarantees; a failed rollback can worsen system corruption while leaving backup cleanup burdens on target hosts. The refined approach establishes clear operational boundaries and maintains zero file residue on managed hosts.
    - **Drawbacks**: Partial failures or network interruptions that leave remote state unknown cannot recover automatically and require manual inspection and remediation, increasing operator effort on failure paths.

4. **Short-Interval Frontend HTTP Polling**
    - **Choice**: Poll standard REST endpoints periodically on a per-page basis from the frontend, relying on server-side resource version checks and request deduplication keys to prevent stale approvals and ensure write idempotency.
    - **Rejected Alternatives**: The Part II design combining REST with per-tab persistent SSE connections, a persistent event outbox table, and disconnect replay with snapshot reset.
    - **Rationale**: For a personal, low-concurrency deployment of 1–20 nodes, maintaining SSE reverse-proxy buffering controls, event window pruning, and reconnection synchronization is over-engineered. Short-interval polling markedly reduces frontend and backend complexity while improving state consistency.
    - **Drawbacks**: UI state updates incur roughly 1–2 seconds of polling latency compared to server push, and periodic polling introduces some client/server request and rendering overhead as list sizes grow.

5. **Releasing the Node Mutex During Approval Wait**
    - **Choice**: Introduce a reliable local asynchronous queue and hold the per-node mutex only during active diagnosis, replanning, and remediation execution, releasing it immediately once an incident enters pending human approval.
    - **Rejected Alternatives**: The Part II design holding a single-node lease lock across the entire lifecycle from detection and diagnosis through approval and remediation completion.
    - **Rationale**: Human approval latency is highly unpredictable; holding the lock throughout blocks routine health checks and other incident handling on the same node (lock starvation). Releasing the lock while awaiting approval restores monitoring visibility and enables automatic invalidation of stale plans if the issue resolves externally.
    - **Drawbacks**: Target node state may continue changing during approval wait, forcing the system to re-verify baseline versions, incident status, and plan validity before approval and execution; this increases state-validation complexity, and pending plans may become invalid and require refresh or replanning.

### 2.4 Change Log from Part II to Part III

| Decision Area               | Part II Design                                                                 | Part III Refined Design                                                                                           | Primary Motivation                                                                                          |
| :-------------------------- | :----------------------------------------------------------------------------- | :---------------------------------------------------------------------------------------------------------------- | :---------------------------------------------------------------------------------------------------------- |
| Remediation Fault Tolerance | Remote backup directory + inferred reverse-order rollback                      | Pre-checks + fail-fast + persistent quarantine clearance on uncertain outcome                                     | Avoid compounding irreversible mutations with flawed rollbacks; keep managed hosts free of residue          |
| Node Concurrency Control    | Single-node lease lock spanning diagnosis, approval, and execution             | Local async queue; lock held only during diagnosis and execution, released while awaiting approval                | Eliminate node lock starvation caused by slow human approval                                                |
| Client-Server Communication | REST + persistent SSE with disconnect event replay                             | Plain short-interval HTTP polling + version checks and request deduplication                                      | Eliminate over-engineering for personal low-concurrency workloads                                           |
| Command Safety              | Narrow read-only allowlist + AST + independent reviewer                        | Parameterized templates for built-in probes; AST denylist + independent semantic review for dynamic investigation | Reduce false-positive blocking of legitimate read-only troubleshooting commands                             |
| Long-Term Memory            | FTS5 full-text index + three-branch auto-activation/overwrite after validation | Plain-text keyword and tag matching + mandatory human review for all experience drafts                            | Prevent misdiagnoses or environment-specific fixes from polluting memory automatically                      |
| Approval Interaction        | Approve, reject, or freely edit commands in the UI                             | Remove free-form command editing; restrict to "approve execution" or "reject with constraints for replanning"     | Avoid secondary re-verification complexity from arbitrary UI edits and clarify human-agent responsibilities |
| Node Host Trust             | Manual out-of-band SSH fingerprint entry                                       | Trust-on-first-use fingerprint pinning (auto-block on mismatch)                                                   | Lower node onboarding friction while preserving MITM protection                                             |

## 3. Prototype and PoC

### 3.1 Run Instructions

_(A prebuilt Windows x64 executable is included in the submission package at `src/bin/simple-ops.exe`.)_

**Repository**:

<https://github.com/crane-fog/SAD-Proj> (prototype source code is located in `hw3/src`).

**Build**:

Requires `pnpm` and `Go`.

- Build Windows executable on Windows: `./scripts/build_win.ps1`
- Cross-build Linux x64 executable on Windows: `./scripts/build_linux.ps1`

Build artifacts are written to `./bin`.

**CLI Flags**:

- `-data`: Data directory path (defaults to `data` next to the executable)
- `-listen`: HTTP listen address (defaults to `127.0.0.1:8989`)

### 3.2 Implementation Coverage

**Implemented**:

- System settings (LLM provider configuration, independent reviewer model configuration, reasoning round and concurrency limits, redaction rules)
- Managed node onboarding and SSH connectivity testing
- YAML baseline editing, five built-in probe types (Systemd service, Docker container, TCP port, TLS certificate expiry, disk and memory resources), mandatory dry run prior to activation, pause/resume, edit-while-paused, and probe/version history queries
- Periodic health checks, per-rule anomaly deduplication, read-only agent diagnosis, two-layer command safety gates, and sensitive output redaction
- Human approval of remediation drafts, constraint-guided rejection and replanning, pre-execution and inter-step validation, automatic post-verification, fail-fast execution, and manual clearance for timeout-quarantined nodes
- Three-mode troubleshooting chat (cluster-wide read-only Q&A, ad-hoc node troubleshooting without a baseline, and follow-up within an existing incident context)
- Long-term memory draft distillation, human review (create, reuse, replace, discard), version editing, archiving, and on-demand retrieval
- Standard OpenMetrics `/metrics` endpoint export

**Left Out**:

- Multi-user account management and role-based access control (user tables and auth extension points are reserved at the data layer, while the UI and runtime currently expose a single administrator)
- External alert notifications (email, webhook, or Alertmanager integration with deep-link redirects)
- Graphical YAML rule form builder
- Inline manual editing of individual remediation commands in the approval UI
- User-defined custom probe extensions
- Zero-downtime online dual-version baseline switching

## 4. PoC Evaluation

During prototyping and design refinement, the team conducted proofs of concept around three core assumptions directly governing the feasibility of the solution.

### 4.1 Evaluated PoCs

1. **Command Safety and Redaction**
    - **Question & Assumption**: Without a target-side sandbox, can control-plane static parsing combined with semantic review reliably block obfuscated high-risk commands while permitting legitimate read-only troubleshooting and redacting sensitive output?
    - **Evaluation Method**: Constructed test cases covering destructive commands obfuscated with pipes, subshells, and nested interpreters, standard Linux read-only diagnostic commands, and simulated outputs containing private keys and tokens, then exercised the full safety gate and redaction pipeline.
    - **Results**: Shell AST parsing accurately detected and blocked obfuscated high-risk constructs and unparseable statements; routine read-only diagnostic commands passed independent semantic review cleanly; common credential patterns were reliably masked before storage or insertion into model context.

2. **End-to-End Real-Host Troubleshooting**
    - **Question & Assumption**: Can an agentless, single-binary control plane reliably execute all five probe types, automated anomaly diagnosis, human-approved remediation, and automatic post-verification on a real Linux host?
    - **Evaluation Method**: Deployed monitored services and Docker containers on a standalone Linux test node and executed the complete flow: node onboarding, baseline dry run and activation, injected service outage, automated diagnosis, human-approved execution, and post-verification closure.
    - **Results**: All five built-in probes collected metrics over a single SSH connection and accurately detected anomalous states; after manually stopping a service, the system automatically triggered diagnosis, produced a valid remediation draft, restored the service upon approval, and closed the incident after verification.

3. **Plain-Text Memory Recall**
    - **Question & Assumption**: Without introducing a vector database, can plain-text keyword matching combined with scope tags effectively recall historical experience when a similar incident recurs?
    - **Evaluation Method**: Triggered and resolved a container outage on a first node, approved the generated experience draft into memory, and then reproduced a similar outage on a second node to observe the agent's retrieval tool calls and diagnostic trace.
    - **Results**: During diagnosis of the recurring incident, the agent proactively invoked the memory retrieval tool, matched the stored entry via keywords, and leveraged the recorded root cause and resolution steps to assist localization.

### 4.2 Implications for the Final Design

1. **Refining the Read-Only Command Safety Policy**: Real-host troubleshooting showed that the narrow read-only command allowlist envisioned in Part II frequently blocked legitimate log-filtering and system-inspection commands, preventing the agent from gathering sufficient evidence within its turn budget. Consequently, we replaced the narrow allowlist with a Shell AST static denylist for destructive and obfuscated syntax paired with an independent reviewer model for semantic read-only verification, maintaining strong safety boundaries without sacrificing diagnostic usability.
2. **Adding a Mandatory Dry-Run Gate Before Baseline Activation**: Testing revealed that static YAML syntax checks alone cannot catch misspelled service names, nonexistent containers, or misconfigured ports; activating such baselines directly leads to continuous false alarms under periodic scheduling. We therefore added a live-host dry-run step between saving a draft and activating it, requiring a valid dry-run report within a bounded time window before scheduling can begin.

## 5. Progress toward the Production System

The current deliverable completes the core functional closed loop for a single administrator managing a small server fleet. Packaged as a standalone executable for Windows or Linux, it supports node health checks, controlled agent troubleshooting, and human-reviewed memory management.

However, significant gaps remain relative to a production system capable of long-term unattended operation and small-team collaboration—particularly in access control, alerting, extensibility, and scale stability. Our practical roadmap proceeds in three phases:

1. **Phase 1: Alerting Integration and Usability Improvements**
    - Pair the existing `/metrics` endpoint with standard Prometheus and Alertmanager configuration templates as well as short deep links to incident details.
    - Complete a graphical YAML rule editor ensuring bidirectional consistency between form and text representations.
    - Add retention policies and periodic archival/cleanup for probe history and audit logs to bound local database growth.

2. **Phase 2: Team Collaboration and Probe Extensibility**
    - Enable multi-user accounts and basic role-based access control (Administrator, Operator, Read-Only Viewer).
    - Strengthen conflict detection and safeguards for concurrent multi-user and multi-tab operations.
    - Expand built-in probe types (such as HTTP health checks and process liveness checks) and design a controlled extension mechanism for custom declarative probes.

3. **Phase 3: Scale Stress Testing and Security Hardening**
    - Conduct sustained stress tests with 20 nodes and short check intervals to evaluate SQLite write contention, background queue latency, LLM rate limiting, and recovery after unexpected control-plane restarts.
    - Perform production security hardening, including separating the encryption master key from the database file, defining least-privilege SSH account guidelines for managed nodes, securing access to `/metrics`, and establishing explicit redaction policies for outbound model context.

## 6. Agentic Development Reflection

Prototype development in Part III heavily adopted AI coding and multi-agent collaboration, structured around a four-stage workflow: upfront decision confirmation, contract-constrained development, lead-worker implementation and integration, and manual validation on real hosts.

### 6.1 Development Workflow

1. **Upfront Design Decision Confirmation**: Before writing code, we briefed the agent thoroughly on project background, constraints, and open issues from Part II, had it enumerate pending design decisions systematically, and reviewed and confirmed each item manually to minimize directional rework later.
2. **Contract-Constrained Parallel Development**: Once the design stabilized, we generated the complete OpenAPI contract and SQLite schema migration scripts first, then auto-generated shared frontend/backend data transfer models from them. These contracts served as the single source of truth for parallel module implementation, preventing frontend-backend and cross-package interface mismatches.
3. **Lead-Worker Division of Labor**: With documentation and contracts in place, GPT acted as the lead orchestrator—maintaining interface contracts, decomposing module tasks, and dispatching Gemini to implement frontend views and backend business packages inside isolated working copies. Each round's output was returned to the lead agent for integration, compilation checks, and end-to-end verification.
4. **Manual End-to-End Host Testing**: After baseline integration passed, team members verified every end-to-end workflow on real test hosts, refined interaction details, and rewrote frontend prompts that were cluttered with internal engineering jargon so they read naturally for end users.

### 6.2 Code Review, Verification Methods, and Iterative Fixes

The team never treated AI-generated code as final output; instead, we cross-verified it using static type and syntax checks, real SQLite integration tests, and end-to-end tests on live Linux hosts.

Typical issues identified and resolved during AI-assisted development iterations (proactively surfaced by the lead orchestrator agent during development) include:

- **Mismatch Between Generated Code and Contract**: An early TypeScript generator omitted certain composed properties; after investigation, we switched generators and enforced strict type checking alongside live API response validation.
- **Cross-Package Implementation Discrepancies**: Parallel drafting across modules introduced mismatched SQL parameter placeholder counts as well as duplicated status names and struct definitions; these were reconciled against the database migration scripts and generated contract models as the authoritative baseline.
- **Sensitive Data Redaction Gaps**: Initial redaction regular expressions had compatibility flaws and incompletely masked credentials inside nested JSON payloads; we closed these gaps by constructing realistic redaction fixtures and inspecting persisted database records.
- **False Positives in Acceptance Scripts and Quota Interruptions**: Automated acceptance scripts initially produced false positives due to an extra read-only post-check and metrics query ordering after node removal. Furthermore, when agent sessions were interrupted by quota limits, unverified code could easily be skipped in subsequent handoff sessions; we mitigated this by categorizing acceptance logs by stage and requiring item-by-item manual re-verification.

### 6.3 Takeaways

**What Worked Well**: Manually finalizing design decisions and locking down OpenAPI and SQL contracts before writing business code effectively curbed agent improvisation. Splitting subtasks along clear unidirectional dependency boundaries and developing in isolated copies substantially reduced merge conflicts and rework.

**Limitations and Lessons Learned**: Agents tend to produce neatly structured yet generic implementations with poor usability; developers must define clear constraints upfront and verify behavior thoroughly in real environments.

## 7. Open Issues and Risks

- **Single-User Architecture and Concurrent Operation Limits**: The current prototype supports only a single administrator without multi-user RBAC, and lacks strict safeguards against concurrent edits or conflicting approvals across terminals, making it unsuitable for multi-operator team workflows at present.
- **Lack of Proactive Alert Push Channels**: Incidents and pending approvals are currently surfaced only inside the Web console, without email, webhook, or external alerting push notifications, creating response latency risks during unattended operation.
- **Fixed Set of Monitoring Probes**: Only five built-in probe types are currently supported; HTTP endpoint checks, database connectivity checks, and user-defined checks are not yet covered, limiting scenario applicability.
- **Privilege and Safety Boundary Risks**: Shell AST rules, independent semantic reviewer models, and regex-based redaction all carry theoretical false-negative risks, and reusing the same underlying model for both diagnosis and review introduces correlated failure risks. Additionally, demo environments often use high-privilege SSH accounts on managed nodes; migrating to production without enforcing least-privilege SSH policies would amplify the blast radius of an approval oversight.
- **Long-Term Storage and Concurrency Bottlenecks**: As node counts grow or check intervals shrink, SQLite's single-writer model may introduce write-lock contention. Probe records, diagnostic traces, and audit logs currently lack automated retention cleanup, risking unbounded local disk usage over time. Moreover, database triggers only govern normal application writes and cannot prevent users with host filesystem access from replacing the database file directly.

## 8. AI Tools Reflection

Development in this phase combined two primary AI toolchains with distinct responsibilities:

- **GPT 6.3 Astra & Codex**:
    - **Project Contributions**: Designed the OpenAPI contract and SQL schemas, decomposed and dispatched module tasks, implemented infrastructure, routing, and scheduler-recovery modules, and led code integration and acceptance verification.
    - **Strengths**: Strong engineering structure awareness and solid control over contract consistency, state boundaries, and system integration, making it well suited for lead orchestration and holistic code review.
    - **Limitations**: Tends to introduce excessive technical jargon and over-engineered defensive mechanisms that can deviate from the project's lightweight positioning, requiring timely manual intervention and pruning.

- **Gemini 4 Neon & Antigravity**:
    - **Project Contributions**: Facilitated upfront design decision discussions and trade-off exploration, implemented frontend views and most backend business modules in parallel, drafted project documentation, and refined user-facing UI copy.
    - **Strengths**: Strong language comprehension and divergent thinking, well suited for design brainstorming, bulk generation of UI and business-module code, and organizing technical documentation and interface copy under clear specifications.
    - **Limitations**: Slightly lower rigor in code generation; alignment between documentation and actual implementation requires strict verification by the lead agent or human developers.

## 9. Team Member Contributions

- **2450313 徐佳咏**: Led overall system architecture design, full end-to-end testing, and demo delivery.
- **2351428 徐之涵**: Implemented the SysOps agent reasoning loop orchestration and refined the plain-text long-term memory design.
- **2352626 马小云**: Implemented the Vue 3 Web console, refined user-facing interaction copy, and designed the OpenAPI interface contract.
- **2451405 刘宸瑞**: Implemented command safety gates and sensitive log redaction, and served as the primary presenter for the defense.
