package recon

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"simple-ops/internal/openapi"
	"simple-ops/internal/platform"
	"simple-ops/internal/security"
)

const (
	toolSearchMemory           = "search_memory"
	toolExecReadonlyShell      = "exec_readonly_shell"
	toolProposeRemediationPlan = "propose_remediation_plan"
)

type validatedPlanAction struct {
	SeqNo          int
	Description    string
	Command        string
	RiskLevel      string
	ReviewEvidence openapi.CommandReview
	Preconditions  map[string]string
}

type pendingPlanSubmission struct {
	ToolCallID string
	RootCause  string
	Actions    []validatedPlanAction
	Reviews    []openapi.CommandReview
}

type toolBatchResult struct {
	CleanAssistant platform.Message
	ToolReplies    []platform.Message
	StepToolCalls  []openapi.DiagnosticToolCall
	Observation    string
	AcceptedPlan   *pendingPlanSubmission
	Invalidated    bool
	AbortReason    string
}

type sessionRuntimeState struct {
	SessionID  string
	IncidentID string
	NodeID     string
	Mode       string
	IsCluster  bool
}

// diagnosisTools returns OpenAI / DeepSeek compatible tool schemas for the session mode.
func diagnosisTools(isCluster bool) []map[string]any {
	searchMemoryTool := map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        toolSearchMemory,
			"description": "按症状关键词或组件标签检索本地长期记忆库中状态为 Active 的历史故障根因与已验证修复方案。",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"keywords": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "string",
						},
						"description": "用于匹配的症状关键词或组件标签列表，例如 [\"nginx\", \"systemd\", \"port\"]。",
					},
					"count": map[string]any{
						"type":        "integer",
						"description": "最多返回的记忆条数，默认 3，范围 1 到 10。",
					},
				},
				"required": []string{"keywords"},
			},
		},
	}

	if isCluster {
		return []map[string]any{searchMemoryTool}
	}

	execReadonlyTool := map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        toolExecReadonlyShell,
			"description": "在当前会话绑定的目标 Linux 节点上执行只读诊断命令。执行前须通过静态安全门与独立审查模型双层审查，仅放行 READ_ONLY 命令，输出会自动脱敏并截断。",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node_id": map[string]any{
						"type":        "string",
						"description": "目标节点 UUID，必须与当前会话绑定的 node_id 一致。",
					},
					"command": map[string]any{
						"type":        "string",
						"description": "单条只读 Linux 诊断命令，不得修改系统状态，不得包含任何明文密码、Token 或私钥。",
					},
				},
				"required": []string{"node_id", "command"},
			},
		},
	}

	proposePlanTool := map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        toolProposeRemediationPlan,
			"description": "提交结构化中文根因结论及有序修复计划，供管理员审阅、批准或附约束驳回。所有候选命令须通过静态破坏性安全检查且禁止包含明文凭据。",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node_id": map[string]any{
						"type":        "string",
						"description": "目标节点 UUID，必须与当前会话绑定的 node_id 一致。",
					},
					"root_cause": map[string]any{
						"type":        "string",
						"description": "清晰、脱敏的中文根因分析结论。",
					},
					"actions": map[string]any{
						"type":        "array",
						"minItems":    1,
						"description": "按执行顺序排列的修复动作列表，至少包含 1 条动作。",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"description": map[string]any{
									"type":        "string",
									"description": "该修复动作的中文说明。",
								},
								"command": map[string]any{
									"type":        "string",
									"description": "在目标 Linux 节点执行的命令，严禁破坏性指令与明文凭据。",
								},
								"risk_level": map[string]any{
									"type":        "string",
									"enum":        []string{"READ_ONLY", "MUTATING"},
									"description": "命令风险等级，仅允许 READ_ONLY 或 MUTATING。",
								},
								"precondition_command": map[string]any{
									"type":        "string",
									"description": "可选的只读前置校验命令（退出码 0 表示满足执行前提），无需前置检查时留空。",
								},
							},
							"required": []string{"description", "command", "risk_level"},
						},
					},
				},
				"required": []string{"node_id", "root_cause", "actions"},
			},
		},
	}

	return []map[string]any{searchMemoryTool, execReadonlyTool, proposePlanTool}
}

// executeToolBatch executes all tool calls returned in a single assistant response in exact order,
// guarantees sanitized persistence of tool arguments & replies, and prevents orphan tool calls.
func (s *Service) executeToolBatch(
	ctx context.Context,
	p security.Policy,
	state sessionRuntimeState,
	rawAssistant platform.Message,
) toolBatchResult {
	// Normalize tool call IDs and types BEFORE sanitizing so raw calls and sanitized history share exact IDs.
	normalizedRaw := rawAssistant
	if len(rawAssistant.ToolCalls) > 0 {
		normalizedRaw.ToolCalls = make([]platform.ToolCall, len(rawAssistant.ToolCalls))
		seenIDs := make(map[string]struct{}, len(rawAssistant.ToolCalls))
		for i, tc := range rawAssistant.ToolCalls {
			id := strings.TrimSpace(tc.ID)
			if id == "" {
				id = "call_" + strings.ReplaceAll(platform.ID(), "-", "")[:12]
			}
			if _, exists := seenIDs[id]; exists {
				id = fmt.Sprintf("%s_%d", id, i+1)
			}
			seenIDs[id] = struct{}{}
			typ := strings.TrimSpace(tc.Type)
			if typ == "" {
				typ = "function"
			}
			tc.ID = id
			tc.Type = typ
			tc.Function.Name = strings.TrimSpace(tc.Function.Name)
			normalizedRaw.ToolCalls[i] = tc
		}
	}

	cleanAssistant := sanitizeMessage(p, normalizedRaw)
	res := toolBatchResult{
		CleanAssistant: cleanAssistant,
		ToolReplies:    make([]platform.Message, 0, len(normalizedRaw.ToolCalls)),
		StepToolCalls:  make([]openapi.DiagnosticToolCall, 0, len(normalizedRaw.ToolCalls)),
	}
	obsParts := make([]string, 0, len(normalizedRaw.ToolCalls))

	for _, tc := range normalizedRaw.ToolCalls {
		// If an earlier tool call in the same assistant response already proposed a valid plan,
		// skip executing further calls but still emit tool replies so no tool_call_id is orphaned.
		if res.AcceptedPlan != nil {
			skipMsg := "本轮前序调用已提交待审批修复计划并挂起会话，当前后续工具调用已跳过。"
			res.ToolReplies = append(res.ToolReplies, platform.Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Content:    skipMsg,
			})
			if isKnownDiagnosticTool(tc.Function.Name) {
				res.StepToolCalls = append(res.StepToolCalls, openapi.DiagnosticToolCall{
					ToolCallId:     tc.ID,
					ToolName:       tc.Function.Name,
					RedactedOutput: ptrStr(skipMsg),
				})
			}
			obsParts = append(obsParts, fmt.Sprintf("%s: 已跳过（计划待审批）", tc.Function.Name))
			continue
		}

		switch tc.Function.Name {
		case toolSearchMemory:
			reply, diagTC, obs := s.handleSearchMemory(ctx, p, state, tc)
			res.ToolReplies = append(res.ToolReplies, platform.Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Content:    sanitizeText(p, reply),
			})
			res.StepToolCalls = append(res.StepToolCalls, diagTC)
			if obs != "" {
				obsParts = append(obsParts, obs)
			}

		case toolExecReadonlyShell:
			reply, diagTC, obs, invalidated, abortReason := s.handleExecReadonlyShell(ctx, p, state, tc)
			if invalidated {
				res.Invalidated = true
				res.AbortReason = abortReason
				return res
			}
			res.ToolReplies = append(res.ToolReplies, platform.Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Content:    sanitizeText(p, reply),
			})
			res.StepToolCalls = append(res.StepToolCalls, diagTC)
			if obs != "" {
				obsParts = append(obsParts, obs)
			}

		case toolProposeRemediationPlan:
			accepted, reply, diagTC, obs, invalidated, abortReason := s.handleProposeRemediationPlan(ctx, p, state, tc)
			if invalidated {
				res.Invalidated = true
				res.AbortReason = abortReason
				return res
			}
			if accepted != nil {
				res.AcceptedPlan = accepted
				// Do NOT append a tool reply for the accepted plan call; it remains pending in pending_tool_call_id.
				res.StepToolCalls = append(res.StepToolCalls, diagTC)
				if obs != "" {
					obsParts = append(obsParts, obs)
				}
			} else {
				res.ToolReplies = append(res.ToolReplies, platform.Message{
					Role:       "tool",
					ToolCallID: tc.ID,
					Content:    sanitizeText(p, reply),
				})
				res.StepToolCalls = append(res.StepToolCalls, diagTC)
				if obs != "" {
					obsParts = append(obsParts, obs)
				}
			}

		default:
			reply := fmt.Sprintf("不支持的工具名称 %q，请仅调用系统声明的工具。", sanitizeText(p, tc.Function.Name))
			res.ToolReplies = append(res.ToolReplies, platform.Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Content:    reply,
			})
			obsParts = append(obsParts, reply)
		}
	}

	res.Observation = sanitizeText(p, strings.Join(obsParts, "\n"))
	return res
}

func isKnownDiagnosticTool(name string) bool {
	return name == toolSearchMemory || name == toolExecReadonlyShell || name == toolProposeRemediationPlan
}

type searchMemoryArgs struct {
	Keywords []string `json:"keywords"`
	Count    int      `json:"count"`
}

func (s *Service) handleSearchMemory(
	ctx context.Context,
	p security.Policy,
	state sessionRuntimeState,
	tc platform.ToolCall,
) (string, openapi.DiagnosticToolCall, string) {
	diagTC := openapi.DiagnosticToolCall{
		ToolCallId: tc.ID,
		ToolName:   toolSearchMemory,
	}

	var args searchMemoryArgs
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		msg := "参数解析失败：请传入有效的 JSON 对象，包含 keywords 字符串数组。"
		diagTC.RedactedOutput = ptrStr(msg)
		return msg, diagTC, "记忆检索参数无效"
	}

	keywords := make([]string, 0, len(args.Keywords))
	seen := make(map[string]struct{}, len(args.Keywords))
	for _, kw := range args.Keywords {
		cleaned := strings.TrimSpace(sanitizeText(p, kw))
		if cleaned == "" {
			continue
		}
		lower := strings.ToLower(cleaned)
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		keywords = append(keywords, cleaned)
	}
	if len(keywords) == 0 {
		msg := "请至少提供一个非空的症状关键词以检索 Active 历史记忆。"
		diagTC.RedactedOutput = ptrStr(msg)
		return msg, diagTC, "记忆检索关键词为空"
	}

	limit := args.Count
	if limit <= 0 {
		limit = 3
	}
	if limit > 10 {
		limit = 10
	}

	if s.Memory == nil {
		msg := "当前未挂载长期记忆检索服务，未找到历史记忆，请继续排查。"
		diagTC.RedactedOutput = ptrStr(msg)
		return msg, diagTC, "记忆服务未启用"
	}

	searchCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	mems, err := s.Memory.Search(searchCtx, state.SessionID, keywords)
	cancel()
	if err != nil {
		msg := fmt.Sprintf("检索长期记忆失败：%s。请继续基于只读命令排查。", sanitizeText(p, err.Error()))
		diagTC.RedactedOutput = ptrStr(msg)
		return msg, diagTC, "记忆检索异常"
	}

	if len(mems) == 0 {
		msg := fmt.Sprintf("按关键词 [%s] 未检索到匹配的 Active 历史记忆，请尝试其他关键词或直接开展只读排查。", strings.Join(keywords, ", "))
		diagTC.RedactedOutput = ptrStr(msg)
		return msg, diagTC, "未命中历史记忆"
	}

	if len(mems) > limit {
		mems = mems[:limit]
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("检索到 %d 条匹配的 Active 历史记忆（关键词：%s）：\n", len(mems), strings.Join(keywords, ", ")))
	for idx, m := range mems {
		verified := "尚无验证时间"
		if m.LastVerifiedAt != nil {
			verified = formatMillisUTC(*m.LastVerifiedAt)
		}
		kwList := make([]string, 0, len(m.SymptomKeywords))
		for _, k := range m.SymptomKeywords {
			kwList = append(kwList, sanitizeText(p, k))
		}
		tagList := make([]string, 0, len(m.ScopeTags))
		for _, t := range m.ScopeTags {
			tagList = append(tagList, sanitizeText(p, t))
		}
		stepList := make([]string, 0, len(m.RemediationSteps))
		for _, st := range m.RemediationSteps {
			stepList = append(stepList, sanitizeText(p, st))
		}
		sb.WriteString(fmt.Sprintf("%d. memory_id=%s (v%d, 复用次数=%d, 最近验证时间=%s)\n",
			idx+1, m.MemoryId, m.Version, m.HitCount, verified))
		sb.WriteString(fmt.Sprintf("   症状关键词: %s | 适用标签: %s\n",
			strings.Join(kwList, ", "), strings.Join(tagList, ", ")))
		sb.WriteString(fmt.Sprintf("   历史根因: %s\n", sanitizeText(p, m.RootCause)))
		sb.WriteString(fmt.Sprintf("   已验证修复步骤: %s\n", strings.Join(stepList, " -> ")))
	}

	if state.Mode == "Automatic" {
		sb.WriteString("请将检索结果与当前的组件、状态、规则期望逐项核对。若已匹配且现场数据充分，下一轮直接提交最小修复动作，由系统自动预检和复检，不重复探测。否则继续只读核实。")
	}
	out := sanitizeText(p, sb.String())
	diagTC.RedactedOutput = ptrStr(out)
	return out, diagTC, fmt.Sprintf("检索历史记忆命中 %d 条", len(mems))
}

type execReadonlyArgs struct {
	NodeID  string `json:"node_id"`
	Command string `json:"command"`
}

func (s *Service) handleExecReadonlyShell(
	ctx context.Context,
	p security.Policy,
	state sessionRuntimeState,
	tc platform.ToolCall,
) (string, openapi.DiagnosticToolCall, string, bool, string) {
	diagTC := openapi.DiagnosticToolCall{
		ToolCallId: tc.ID,
		ToolName:   toolExecReadonlyShell,
	}

	if state.IsCluster {
		msg := "全集群只读问答模式未绑定具体节点，禁止执行 SSH 命令。如需实时排查，请选定节点或故障事件另开会话。"
		diagTC.RedactedOutput = ptrStr(msg)
		return msg, diagTC, "集群问答模式拒绝执行 SSH", false, ""
	}

	var args execReadonlyArgs
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		msg := "参数解析失败：请传入包含 node_id 与 command 的合法 JSON 对象。"
		diagTC.RedactedOutput = ptrStr(msg)
		return msg, diagTC, "只读命令参数无效", false, ""
	}

	reqNodeID := strings.TrimSpace(args.NodeID)
	if reqNodeID != "" && reqNodeID != state.NodeID {
		msg := fmt.Sprintf("禁止跨节点执行命令：当前会话固定绑定节点 %s，请勿指定其他节点。", state.NodeID)
		diagTC.RedactedOutput = ptrStr(msg)
		return msg, diagTC, "拒绝跨节点命令", false, ""
	}

	cmd := strings.TrimSpace(args.Command)
	if cmd == "" {
		msg := "命令内容不能为空，请提供具体的只读诊断命令。"
		diagTC.RedactedOutput = ptrStr(msg)
		return msg, diagTC, "只读命令为空", false, ""
	}

	// Reject commands containing secrets BEFORE security review, persistence, or SSH execution.
	if containsSecret(p, cmd) {
		reason := "命令包含明文凭据、密钥或命中脱敏规则，已被安全策略拒绝，禁止在命令中内嵌敏感凭据。"
		rev := openapi.CommandReview{
			Command:         sanitizeText(p, cmd),
			ReviewLayer:     "Static",
			Allowed:         false,
			RejectionReason: ptrStr(reason),
		}
		s.auditCommandReview(ctx, state, "CommandReview", rev, "Denied")
		diagTC.CommandReviews = []openapi.CommandReview{rev}
		diagTC.RedactedOutput = ptrStr(reason)
		return reason, diagTC, "安全门拦截：命令包含明文凭据", false, ""
	}

	// Dual-layer command security review (Layer 1 AST Static + Layer 2 Independent Reviewer LLM).
	revTimeout := time.Duration(effectiveTimeoutSec(p)) * time.Second
	if revTimeout < 30*time.Second {
		revTimeout = 30 * time.Second
	}
	revCtx, revCancel := context.WithTimeout(ctx, revTimeout)
	rev := s.Review(revCtx, p, cmd)
	revCancel()

	rev = normalizeAndSanitizeReview(p, cmd, rev)

	// Fail-Closed: only READ_ONLY is allowed for automated diagnostic execution.
	allowed := rev.Allowed && rev.ReviewLayer == "LLM" && rev.GetSecurityLevel() == "READ_ONLY"
	if !allowed {
		rev.Allowed = false
		if rev.RejectionReason == nil || strings.TrimSpace(*rev.RejectionReason) == "" {
			if rev.SecurityLevel != nil && *rev.SecurityLevel == "MUTATING" {
				rev.RejectionReason = ptrStr("诊断阶段仅放行只读命令，状态变更命令请写入修复计划提交审批。")
			} else if rev.SecurityLevel != nil && *rev.SecurityLevel == "DESTRUCTIVE" {
				rev.RejectionReason = ptrStr("命令命中破坏性安全拦截策略，严禁执行。")
			} else {
				rev.RejectionReason = ptrStr("命令未能通过只读安全审查（Fail-Closed），已拒绝执行。")
			}
		}
		s.auditCommandReview(ctx, state, "CommandReview", rev, "Denied")
		diagTC.CommandReviews = []openapi.CommandReview{rev}
		feedback := formatCommandDenialFeedback(rev)
		diagTC.RedactedOutput = ptrStr(feedback)
		return feedback, diagTC, fmt.Sprintf("命令被安全门拦截（%s）", rev.ReviewLayer), false, ""
	}

	s.auditCommandReview(ctx, state, "CommandReview", rev, "Allowed")
	diagTC.CommandReviews = []openapi.CommandReview{rev}

	// Recheck session & incident state BEFORE issuing SSH.
	if ok, reason := s.checkSessionActive(ctx, state); !ok {
		return "", diagTC, "", true, reason
	}

	sshTimeout := time.Duration(effectiveTimeoutSec(p)) * time.Second
	sshCtx, sshCancel := context.WithTimeout(ctx, sshTimeout)
	sshRes, sshErr := s.RunSSH(sshCtx, state.NodeID, cmd, effectiveMaxBytes(p))
	sshCancel()

	cleanOut := sanitizeText(p, sshRes.Output)
	var out string
	if sshErr != nil {
		cleanErr := sanitizeText(p, sshErr.Error())
		if cleanOut != "" {
			out = fmt.Sprintf("只读命令执行异常：%s\n已捕获部分输出（已脱敏）：\n%s", cleanErr, cleanOut)
		} else {
			out = fmt.Sprintf("只读命令执行异常（节点可能不可达、指纹阻断或超时）：%s", cleanErr)
		}
		out = sanitizeText(p, out)
		diagTC.RedactedOutput = ptrStr(out)
		return out, diagTC, fmt.Sprintf("只读命令执行异常：%s", truncateForSummary(cleanErr, 120)), false, ""
	}

	if strings.TrimSpace(cleanOut) == "" {
		out = fmt.Sprintf("命令执行完成，退出码: %d，输出为空。", sshRes.ExitCode)
	} else {
		out = fmt.Sprintf("退出码: %d\n输出:\n%s", sshRes.ExitCode, cleanOut)
	}
	out = sanitizeText(p, out)
	diagTC.RedactedOutput = ptrStr(out)
	return out, diagTC, fmt.Sprintf("只读命令退出码 %d", sshRes.ExitCode), false, ""
}

type proposePlanActionArg struct {
	Description         string `json:"description"`
	Command             string `json:"command"`
	RiskLevel           string `json:"risk_level"`
	PreconditionCommand string `json:"precondition_command"`
	Preconditions       *struct {
		Command string `json:"command"`
	} `json:"preconditions,omitempty"`
}

type proposePlanArgs struct {
	NodeID    string                 `json:"node_id"`
	RootCause string                 `json:"root_cause"`
	Actions   []proposePlanActionArg `json:"actions"`
}

func (s *Service) handleProposeRemediationPlan(
	ctx context.Context,
	p security.Policy,
	state sessionRuntimeState,
	tc platform.ToolCall,
) (*pendingPlanSubmission, string, openapi.DiagnosticToolCall, string, bool, string) {
	diagTC := openapi.DiagnosticToolCall{
		ToolCallId: tc.ID,
		ToolName:   toolProposeRemediationPlan,
	}

	if state.IsCluster {
		msg := "全集群只读问答模式禁止提交修复计划，请针对目标节点或故障事件另开排障会话。"
		diagTC.RedactedOutput = ptrStr(msg)
		return nil, msg, diagTC, "集群问答模式拒绝提交修复计划", false, ""
	}

	var args proposePlanArgs
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		msg := "修复计划参数解析失败：请传入合法 JSON，包含 node_id、root_cause 和非空 actions 数组。"
		diagTC.RedactedOutput = ptrStr(msg)
		return nil, msg, diagTC, "修复计划参数格式无效", false, ""
	}

	reqNodeID := strings.TrimSpace(args.NodeID)
	if reqNodeID != "" && reqNodeID != state.NodeID {
		msg := fmt.Sprintf("修复计划目标节点错误：必须与当前会话绑定节点 %s 一致。", state.NodeID)
		diagTC.RedactedOutput = ptrStr(msg)
		return nil, msg, diagTC, "修复计划目标节点不匹配", false, ""
	}

	rootCause := sanitizeVisibleContent(p, args.RootCause)
	if rootCause == "" {
		msg := "修复计划缺少有效的根因结论（root_cause），请补充清晰的中文根因分析后重新提交。"
		diagTC.RedactedOutput = ptrStr(msg)
		return nil, msg, diagTC, "修复计划缺少根因结论", false, ""
	}

	if len(args.Actions) == 0 {
		msg := "修复计划至少需要包含 1 条可执行动作（actions 不能为空）。"
		diagTC.RedactedOutput = ptrStr(msg)
		return nil, msg, diagTC, "修复计划动作列表为空", false, ""
	}

	// Structural validation of all actions first.
	commands := make([]string, len(args.Actions))
	preCmds := make([]string, len(args.Actions))
	descriptions := make([]string, len(args.Actions))
	riskLevels := make([]string, len(args.Actions))
	var structuralErrs []string

	for i, act := range args.Actions {
		seq := i + 1
		desc := sanitizeVisibleContent(p, act.Description)
		cmd := strings.TrimSpace(act.Command)
		risk := strings.ToUpper(strings.TrimSpace(act.RiskLevel))
		preCmd := strings.TrimSpace(act.PreconditionCommand)
		if preCmd == "" && act.Preconditions != nil {
			preCmd = strings.TrimSpace(act.Preconditions.Command)
		}

		if desc == "" {
			structuralErrs = append(structuralErrs, fmt.Sprintf("动作 #%d 缺少中文说明（description）", seq))
		}
		if cmd == "" {
			structuralErrs = append(structuralErrs, fmt.Sprintf("动作 #%d 的命令（command）不能为空", seq))
		}
		if risk != "READ_ONLY" && risk != "MUTATING" {
			structuralErrs = append(structuralErrs, fmt.Sprintf("动作 #%d 的风险等级（risk_level=%q）无效，仅允许 READ_ONLY 或 MUTATING", seq, sanitizeText(p, act.RiskLevel)))
		}

		descriptions[i] = desc
		commands[i] = cmd
		riskLevels[i] = risk
		preCmds[i] = preCmd
	}

	if len(structuralErrs) > 0 {
		msg := "修复计划校验未通过：\n- " + strings.Join(structuralErrs, "\n- ") + "\n请修正后重新调用 propose_remediation_plan。"
		diagTC.RedactedOutput = ptrStr(msg)
		return nil, msg, diagTC, "修复计划结构校验未通过", false, ""
	}

	// Run Layer 1 static AST safety review across ALL candidate commands.
	rawReviews := security.EvaluatePlanStaticSafety(commands)
	reviews := make([]openapi.CommandReview, len(commands))
	for i, cmd := range commands {
		var rev openapi.CommandReview
		if i < len(rawReviews) {
			rev = rawReviews[i]
		} else {
			rev = security.Static(cmd)
		}
		rev = normalizeAndSanitizeReview(p, cmd, rev)
		if rev.ReviewLayer == "" {
			rev.ReviewLayer = "Static"
		}
		reviews[i] = rev
	}

	var denialDetails []string
	anyDenied := false

	for i, cmd := range commands {
		seq := i + 1

		// Reject commands embedding secrets BEFORE persistence.
		if containsSecret(p, cmd) {
			reason := "命令包含明文凭据、密钥或命中脱敏规则，修复计划严禁内嵌明文凭据。"
			reviews[i] = openapi.CommandReview{
				Command:         sanitizeText(p, cmd),
				ReviewLayer:     "Static",
				Allowed:         false,
				RejectionReason: ptrStr(reason),
			}
			anyDenied = true
			denialDetails = append(denialDetails, fmt.Sprintf("动作 #%d（%s）：%s", seq, reviews[i].Command, reason))
			continue
		}

		if !reviews[i].Allowed || (reviews[i].SecurityLevel != nil && *reviews[i].SecurityLevel == "DESTRUCTIVE") {
			reviews[i].Allowed = false
			reason := "命中静态破坏性安全拦截策略"
			if reviews[i].RejectionReason != nil && strings.TrimSpace(*reviews[i].RejectionReason) != "" {
				reason = *reviews[i].RejectionReason
			} else {
				reviews[i].RejectionReason = ptrStr(reason)
			}
			anyDenied = true
			denialDetails = append(denialDetails, fmt.Sprintf("动作 #%d（%s）：%s", seq, reviews[i].Command, reason))
			continue
		}

		// Validate optional read-only precondition command (secret check + static check + read-only review).
		if preCmds[i] != "" {
			if containsSecret(p, preCmds[i]) {
				reason := "前置校验命令包含明文凭据或敏感秘密，已拒绝。"
				anyDenied = true
				denialDetails = append(denialDetails, fmt.Sprintf("动作 #%d 前置条件：%s", seq, reason))
				continue
			}
			preStatic := security.Static(preCmds[i])
			preStatic = normalizeAndSanitizeReview(p, preCmds[i], preStatic)
			if !preStatic.Allowed {
				reason := "前置校验命令未通过静态安全检查"
				if preStatic.RejectionReason != nil && *preStatic.RejectionReason != "" {
					reason = *preStatic.RejectionReason
				}
				anyDenied = true
				denialDetails = append(denialDetails, fmt.Sprintf("动作 #%d 前置条件（%s）：%s", seq, preStatic.Command, reason))
				continue
			}
			revTimeout := time.Duration(effectiveTimeoutSec(p)) * time.Second
			if revTimeout < 30*time.Second {
				revTimeout = 30 * time.Second
			}
			revCtx, revCancel := context.WithTimeout(ctx, revTimeout)
			preRev := s.Review(revCtx, p, preCmds[i])
			revCancel()
			preRev = normalizeAndSanitizeReview(p, preCmds[i], preRev)
			preAllowed := preRev.Allowed && preRev.ReviewLayer == "LLM" && preRev.GetSecurityLevel() == "READ_ONLY"
			if !preAllowed {
				reason := "前置校验命令必须是只读命令（READ_ONLY），请改为只读检查或省略前置条件"
				if preRev.RejectionReason != nil && *preRev.RejectionReason != "" {
					reason = fmt.Sprintf("前置校验命令未通过只读审查：%s", *preRev.RejectionReason)
				}
				s.auditCommandReview(ctx, state, "PreconditionReview", preRev, "Denied")
				anyDenied = true
				denialDetails = append(denialDetails, fmt.Sprintf("动作 #%d 前置条件（%s）：%s", seq, preRev.Command, reason))
				continue
			}
			s.auditCommandReview(ctx, state, "PreconditionReview", preRev, "Allowed")
		}
	}

	// Audit the full static safety evaluation of the proposed plan.
	outcome := "Allowed"
	if anyDenied {
		outcome = "Denied"
	}
	s.auditPlanStaticReview(ctx, state, reviews, outcome)

	diagTC.CommandReviews = reviews

	if anyDenied {
		msg := "修复计划未通过安全校验，以下动作被拦截：\n- " +
			strings.Join(denialDetails, "\n- ") +
			"\n请移除高危破坏性指令、非只读前置条件或明文凭据，改用安全合规的修复命令后重新提交。"
		msg = sanitizeText(p, msg)
		diagTC.RedactedOutput = ptrStr(msg)
		return nil, msg, diagTC, fmt.Sprintf("修复计划被安全门拦截（%d 项不合规）", len(denialDetails)), false, ""
	}

	// Recheck session/incident active state before accepting plan submission.
	if ok, reason := s.checkSessionActive(ctx, state); !ok {
		return nil, "", diagTC, "", true, reason
	}

	actions := make([]validatedPlanAction, len(args.Actions))
	for i := range args.Actions {
		pre := map[string]string{}
		if preCmds[i] != "" {
			pre["command"] = preCmds[i]
		}
		actions[i] = validatedPlanAction{
			SeqNo:          i + 1,
			Description:    descriptions[i],
			Command:        commands[i],
			RiskLevel:      riskLevels[i],
			ReviewEvidence: reviews[i],
			Preconditions:  pre,
		}
	}

	// Per api/incidents.yaml: RedactedOutput is omitted while plan is pending approval.
	diagTC.RedactedOutput = nil
	submission := &pendingPlanSubmission{
		ToolCallID: tc.ID,
		RootCause:  rootCause,
		Actions:    actions,
		Reviews:    reviews,
	}
	return submission, "", diagTC, fmt.Sprintf("提交待审批修复计划（共 %d 个动作）", len(actions)), false, ""
}

func normalizeAndSanitizeReview(p security.Policy, rawCmd string, rev openapi.CommandReview) openapi.CommandReview {
	if strings.TrimSpace(rev.Command) == "" {
		rev.Command = sanitizeText(p, rawCmd)
	} else {
		rev.Command = sanitizeText(p, rev.Command)
	}
	if strings.TrimSpace(rev.ReviewLayer) == "" {
		rev.ReviewLayer = "Static"
	}
	if rev.SecurityLevel != nil {
		lvl := strings.ToUpper(strings.TrimSpace(*rev.SecurityLevel))
		if lvl == "READ_ONLY" || lvl == "MUTATING" || lvl == "DESTRUCTIVE" {
			rev.SecurityLevel = &lvl
		} else {
			rev.SecurityLevel = nil
		}
	}
	if rev.RejectionReason != nil {
		cleaned := strings.TrimSpace(sanitizeText(p, *rev.RejectionReason))
		if cleaned == "" {
			rev.RejectionReason = nil
		} else {
			rev.RejectionReason = &cleaned
		}
	}
	return rev
}

func formatCommandDenialFeedback(rev openapi.CommandReview) string {
	layerDesc := "静态安全策略"
	if rev.ReviewLayer == "LLM" {
		layerDesc = "独立语义安全审查"
	}
	levelPart := ""
	if rev.SecurityLevel != nil && *rev.SecurityLevel != "" {
		levelPart = fmt.Sprintf("，分级=%s", *rev.SecurityLevel)
	}
	reason := "未通过只读安全检查"
	if rev.RejectionReason != nil && *rev.RejectionReason != "" {
		reason = *rev.RejectionReason
	}
	hint := "请改用明确的只读诊断命令继续排查。"
	if rev.SecurityLevel != nil && *rev.SecurityLevel == "MUTATING" {
		hint = "诊断阶段严禁修改系统状态，请改用只读命令排查，或将状态变更操作写入 propose_remediation_plan 提交人工审批。"
	} else if rev.SecurityLevel != nil && *rev.SecurityLevel == "DESTRUCTIVE" {
		hint = "破坏性命令被无条件禁止，请更换安全替代方案。"
	}
	return fmt.Sprintf("命令被%s拒绝（%s%s）：%s。%s", layerDesc, rev.Command, levelPart, reason, hint)
}

func (s *Service) auditCommandReview(ctx context.Context, state sessionRuntimeState, action string, rev openapi.CommandReview, outcome string) {
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	detail := map[string]any{
		"session_id":   state.SessionID,
		"incident_id":  state.IncidentID,
		"command":      rev.Command,
		"review_layer": rev.ReviewLayer,
		"allowed":      rev.Allowed,
	}
	if rev.SecurityLevel != nil {
		detail["security_level"] = *rev.SecurityLevel
	}
	if rev.RejectionReason != nil {
		detail["rejection_reason"] = *rev.RejectionReason
	}
	_ = s.Tx(auditCtx, func(tx *sql.Tx) error {
		return platform.Audit(tx, "", "", action, "node", state.NodeID, outcome, detail)
	})
}

func (s *Service) auditPlanStaticReview(ctx context.Context, state sessionRuntimeState, reviews []openapi.CommandReview, outcome string) {
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	detail := map[string]any{
		"session_id":  state.SessionID,
		"incident_id": state.IncidentID,
		"node_id":     state.NodeID,
		"reviews":     reviews,
	}
	_ = s.Tx(auditCtx, func(tx *sql.Tx) error {
		return platform.Audit(tx, "", "", "PlanStaticReview", "incident", state.IncidentID, outcome, detail)
	})
}
