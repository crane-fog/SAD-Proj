package recon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"simple-ops/internal/openapi"
	"simple-ops/internal/platform"
	"simple-ops/internal/security"
)

type sessionCheckKind int

const (
	sessionCheckOK sessionCheckKind = iota
	sessionCheckCancelled
	sessionCheckNodeBlocked
)

// Diagnose runs the full ReAct diagnosis / cluster Q&A / replan loop for a claimed session.
// Scheduler owns outbox & node_runtime locks; Diagnose performs no lock manipulation and
// handles every terminal transition (Completed, WaitingApproval, Cancelled, Failed + Escalated).
func (s *Service) Diagnose(ctx context.Context, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}

	policy, policyErr := s.Policy(ctx)

	// Load initial session snapshot to inspect mode, bindings, and terminal status.
	var (
		incidentID        sql.NullString
		nodeID            sql.NullString
		mode              string
		status            string
		pendingToolCallID sql.NullString
		maxTurns          int
	)
	err := s.DB.QueryRowContext(ctx, `
		SELECT incident_id, node_id, mode, status, pending_tool_call_id, max_turns
		FROM diagnosis_sessions
		WHERE id = ?
	`, sessionID).Scan(&incidentID, &nodeID, &mode, &status, &pendingToolCallID, &maxTurns)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	// Already terminal or suspended waiting for approval.
	if status != string(openapi.ChatQueued) && status != string(openapi.ChatRunning) {
		return nil
	}

	if maxTurns <= 0 {
		maxTurns = effectiveMaxTurns(policy)
	}

	isCluster := !incidentID.Valid && !nodeID.Valid
	state := sessionRuntimeState{
		SessionID:  sessionID,
		IncidentID: incidentID.String,
		NodeID:     nodeID.String,
		Mode:       mode,
		IsCluster:  isCluster,
	}

	// If LLM policy is unconfigured or incomplete, escalate incident (or fail cluster query) immediately.
	if policyErr != nil ||
		strings.TrimSpace(policy.Endpoint) == "" ||
		strings.TrimSpace(policy.Key) == "" ||
		strings.TrimSpace(policy.Diagnosis) == "" {
		reason := "外部大模型接口未配置或不可用，无法执行自动诊断，已自动转交人工处理。"
		if isCluster {
			reason = "外部大模型接口未配置或不可用，请管理员前往设置页面配置大模型接口后重试。"
		}
		return s.failOrCancelUnstarted(ctx, policy, state, pendingToolCallID.Valid && strings.TrimSpace(pendingToolCallID.String) != "", reason)
	}

	// Atomically validate incident/node state, transition session to Running (incident to Diagnosing),
	// and consume any Replan rejection constraint into context_json + diagnostic_steps trace.
	messages, turnCount, proceed, err := s.beginDiagnosisTx(ctx, policy, state)
	if err != nil {
		return err
	}
	if !proceed {
		return nil
	}

	// Assemble grounded, sanitized system prompt (including actual YAML/evidence or cluster snapshot with observation times).
	var systemPrompt string
	if state.IsCluster {
		systemPrompt, err = s.buildClusterSystemPrompt(ctx, policy)
	} else {
		systemPrompt, err = s.buildIncidentSystemPrompt(ctx, policy, state.Mode, maxTurns, state.NodeID, state.IncidentID)
	}
	if err != nil {
		cleanErr := sanitizeText(policy, err.Error())
		return s.failSession(ctx, policy, state, fmt.Sprintf("组装诊断上下文失败（%s），已中止并转交人工处理。", cleanErr), messages, turnCount)
	}

	tools := diagnosisTools(state.IsCluster)
	autoNudged := false

	for {
		if ctx.Err() != nil {
			return s.failSession(ctx, policy, state, "诊断任务超时或被取消，已中止并转交人工处理。", messages, turnCount)
		}

		checkKind, checkReason := s.inspectSessionState(ctx, state)
		switch checkKind {
		case sessionCheckCancelled:
			return s.cancelSessionIfRunning(ctx, policy, state, checkReason)
		case sessionCheckNodeBlocked:
			return s.failSession(ctx, policy, state, checkReason, messages, turnCount)
		}

		if turnCount >= maxTurns {
			msg := fmt.Sprintf("诊断已达到最大推理轮数上限（%d 轮）仍未收敛，已自动转交人工处理。", maxTurns)
			if state.IsCluster {
				msg = fmt.Sprintf("问答推理已达到最大轮数上限（%d 轮），请精简问题后重试。", maxTurns)
			}
			return s.failSession(ctx, policy, state, msg, messages, turnCount)
		}

		llmMessages := buildLLMMessages(systemPrompt, state, messages)

		llmTimeout := time.Duration(effectiveTimeoutSec(policy)*2) * time.Second
		if llmTimeout < 90*time.Second {
			llmTimeout = 90 * time.Second
		}
		if llmTimeout > 180*time.Second {
			llmTimeout = 180 * time.Second
		}
		llmCtx, llmCancel := context.WithTimeout(ctx, llmTimeout)
		rawResp, llmErr := s.Complete(llmCtx, policy.Endpoint, policy.Key, policy.Diagnosis, llmMessages, tools, false)
		llmCancel()

		turnCount++

		if llmErr != nil {
			cleanErr := sanitizeText(policy, llmErr.Error())
			reason := fmt.Sprintf("调用外部大模型接口失败（%s），诊断已中止并自动升级交人工处理。", cleanErr)
			if state.IsCluster {
				reason = fmt.Sprintf("调用外部大模型接口失败（%s），请稍后重试或联系管理员检查模型配置。", cleanErr)
			}
			return s.failSession(ctx, policy, state, reason, messages, turnCount)
		}

		rawResp.Role = "assistant"

		// Case 1: Model returned pure text (no tool calls).
		if len(rawResp.ToolCalls) == 0 {
			visibleText := sanitizeVisibleContent(policy, rawResp.Content)
			if visibleText == "" {
				if state.Mode == "Automatic" && !autoNudged && turnCount < maxTurns {
					autoNudged = true
					if ok, err := s.recordIntermediateStepTx(ctx, policy, state, "模型本轮未输出有效文本或工具调用，提示继续收敛。", nil, "", messages, turnCount); err != nil {
						return err
					} else if !ok {
						return nil
					}
					messages = append(messages, platform.Message{
						Role:    "user",
						Content: "上一轮未输出有效内容。请结合已有上下文继续只读排查，或调用 propose_remediation_plan 提交修复计划；如无法自动修复，请用中文说明原因并提示人工介入。",
					})
					continue
				}
				reason := "大模型未返回有效诊断结论，已中止并转交人工处理。"
				if state.IsCluster {
					reason = "大模型未返回有效回复内容，请稍后重试。"
				}
				return s.failSession(ctx, policy, state, reason, messages, turnCount)
			}

			messages = append(messages, platform.Message{
				Role:    "assistant",
				Content: visibleText,
			})

			if state.IsCluster {
				return s.completeClusterSessionTx(ctx, policy, state, visibleText, messages, turnCount)
			}

			if state.Mode == "Automatic" && !autoNudged && turnCount < maxTurns && !strings.Contains(visibleText, "需人工介入") {
				autoNudged = true
				if ok, err := s.recordIntermediateStepTx(ctx, policy, state, visibleText, nil, "", messages, turnCount); err != nil {
					return err
				} else if !ok {
					return nil
				}
				messages = append(messages, platform.Message{
					Role:    "user",
					Content: "如果你已定位根因且需要修复节点状态，请立即调用 propose_remediation_plan 工具提交结构化修复计划；如果无需变更或无法安全自动修复，请回复“需人工介入：”并给出中文说明与建议。",
				})
				continue
			}

			return s.completeWithoutPlanTx(ctx, policy, state, visibleText, messages, turnCount)
		}

		// Case 2: Model returned one or more tool calls.
		batch := s.executeToolBatch(ctx, policy, state, rawResp)
		if batch.Invalidated {
			checkKind, checkReason := s.inspectSessionState(ctx, state)
			if checkKind == sessionCheckNodeBlocked {
				return s.failSession(ctx, policy, state, checkReason, messages, turnCount)
			}
			reason := batch.AbortReason
			if reason == "" {
				reason = checkReason
			}
			return s.cancelSessionIfRunning(ctx, policy, state, reason)
		}

		messages = append(messages, batch.CleanAssistant)
		messages = append(messages, batch.ToolReplies...)

		// If a valid remediation plan passed all safety & secret checks, persist atomically and suspend.
		if batch.AcceptedPlan != nil {
			return s.commitPendingPlanTx(ctx, policy, state, batch, messages, turnCount)
		}

		// Otherwise record this ReAct step incrementally and continue to the next turn.
		ok, err := s.recordIntermediateStepTx(ctx, policy, state, batch.CleanAssistant.Content, batch.StepToolCalls, batch.Observation, messages, turnCount)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
	}
}

func (s *Service) failOrCancelUnstarted(
	ctx context.Context,
	policy security.Policy,
	state sessionRuntimeState,
	isReplan bool,
	reason string,
) error {
	cleanReason := sanitizeText(policy, reason)
	now := platform.Now()
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	return s.Tx(cleanCtx, func(tx *sql.Tx) error {
		var curStatus string
		err := tx.QueryRowContext(cleanCtx, `SELECT status FROM diagnosis_sessions WHERE id = ?`, state.SessionID).Scan(&curStatus)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if curStatus != string(openapi.ChatQueued) && curStatus != string(openapi.ChatRunning) {
			return nil
		}

		if !state.IsCluster {
			var incStatus string
			var incVersion int64
			err := tx.QueryRowContext(cleanCtx, `SELECT status, version FROM incidents WHERE id = ?`, state.IncidentID).Scan(&incStatus, &incVersion)
			if errors.Is(err, sql.ErrNoRows) {
				_, err = tx.ExecContext(cleanCtx, `
					UPDATE diagnosis_sessions
					SET status = 'Cancelled', pending_tool_call_id = NULL, constraints_text = ?, finished_at = ?
					WHERE id = ?
				`, "关联故障事件不存在，诊断已取消", now, state.SessionID)
				return err
			}
			if err != nil {
				return err
			}

			canEscalate := incStatus == string(openapi.OPEN) || incStatus == string(openapi.DIAGNOSING)
			if !canEscalate && isReplan && incStatus == string(openapi.PENDING_APPROVAL) {
				var pendingPlans int
				if pErr := tx.QueryRowContext(cleanCtx, `
					SELECT COUNT(1) FROM plans WHERE incident_id = ? AND status = 'Pending'
				`, state.IncidentID).Scan(&pendingPlans); pErr == nil && pendingPlans == 0 {
					canEscalate = true
				}
			}

			if !canEscalate {
				_, err = tx.ExecContext(cleanCtx, `
					UPDATE diagnosis_sessions
					SET status = 'Cancelled', pending_tool_call_id = NULL, constraints_text = ?, finished_at = ?
					WHERE id = ?
				`, "关联故障事件状态已变更，诊断自动取消", now, state.SessionID)
				return err
			}

			res, err := tx.ExecContext(cleanCtx, `
				UPDATE incidents SET status = 'Escalated', version = version + 1
				WHERE id = ? AND version = ?
			`, state.IncidentID, incVersion)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return nil
			}
		}

		_, err = tx.ExecContext(cleanCtx, `
			UPDATE diagnosis_sessions
			SET status = 'Failed', pending_tool_call_id = NULL, constraints_text = ?, finished_at = ?
			WHERE id = ?
		`, cleanReason, now, state.SessionID)
		if err != nil {
			return err
		}

		return platform.Audit(tx, "", "", "DiagnoseFailed", "diagnosis_session", state.SessionID, "Failed", map[string]any{
			"incident_id": state.IncidentID,
			"node_id":     state.NodeID,
			"reason":      cleanReason,
		})
	})
}

func (s *Service) beginDiagnosisTx(
	ctx context.Context,
	policy security.Policy,
	state sessionRuntimeState,
) ([]platform.Message, int, bool, error) {
	now := platform.Now()
	var (
		messages  []platform.Message
		turnCount int
		proceed   bool
	)

	err := s.Tx(ctx, func(tx *sql.Tx) error {
		var (
			status            string
			contextJSON       string
			pendingToolCallID sql.NullString
			constraintsText   sql.NullString
			curTurnCount      int
		)
		err := tx.QueryRowContext(ctx, `
			SELECT status, context_json, pending_tool_call_id, constraints_text, turn_count
			FROM diagnosis_sessions
			WHERE id = ?
		`, state.SessionID).Scan(&status, &contextJSON, &pendingToolCallID, &constraintsText, &curTurnCount)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if status != string(openapi.ChatQueued) && status != string(openapi.ChatRunning) {
			return nil
		}

		isReplan := pendingToolCallID.Valid && strings.TrimSpace(pendingToolCallID.String) != ""
		pendingCallID := strings.TrimSpace(pendingToolCallID.String)

		if !state.IsCluster {
			var incStatus string
			var incVersion int64
			err := tx.QueryRowContext(ctx, `
				SELECT status, version FROM incidents WHERE id = ?
			`, state.IncidentID).Scan(&incStatus, &incVersion)
			if errors.Is(err, sql.ErrNoRows) {
				_, err = tx.ExecContext(ctx, `
					UPDATE diagnosis_sessions
					SET status = 'Cancelled', pending_tool_call_id = NULL, constraints_text = ?, finished_at = ?
					WHERE id = ?
				`, "关联故障事件不存在，诊断已取消", now, state.SessionID)
				return err
			}
			if err != nil {
				return err
			}

			validIncident := incStatus == string(openapi.OPEN) || incStatus == string(openapi.DIAGNOSING)
			if !validIncident && isReplan && incStatus == string(openapi.PENDING_APPROVAL) {
				var pendingPlans int
				if pErr := tx.QueryRowContext(ctx, `
					SELECT COUNT(1) FROM plans WHERE incident_id = ? AND status = 'Pending'
				`, state.IncidentID).Scan(&pendingPlans); pErr != nil {
					return pErr
				}
				if pendingPlans == 0 {
					validIncident = true
				}
			}
			if !validIncident {
				cancelMsg := "关联故障事件已解决、已转人工或处于非诊断态，诊断会话已取消。"
				_, err = tx.ExecContext(ctx, `
					UPDATE diagnosis_sessions
					SET status = 'Cancelled', pending_tool_call_id = NULL, constraints_text = ?, finished_at = ?
					WHERE id = ?
				`, cancelMsg, now, state.SessionID)
				return err
			}

			// Verify node is not removed, host-key-blocked, or isolated.
			if nodeErr := ensureNodeAvailableForDiagnosisTx(ctx, tx, state.NodeID); nodeErr != nil {
				reason := sanitizeText(policy, fmt.Sprintf("目标节点当前不可诊断（%s），已自动升级交人工处理。", nodeErr.Error()))
				_, err = tx.ExecContext(ctx, `
					UPDATE diagnosis_sessions
					SET status = 'Failed', pending_tool_call_id = NULL, constraints_text = ?, finished_at = ?
					WHERE id = ?
				`, reason, now, state.SessionID)
				if err != nil {
					return err
				}
				if incStatus != string(openapi.ESCALATED) {
					_, err = tx.ExecContext(ctx, `
						UPDATE incidents SET status = 'Escalated', version = version + 1
						WHERE id = ? AND version = ?
					`, state.IncidentID, incVersion)
					if err != nil {
						return err
					}
				}
				return platform.Audit(tx, "", "", "DiagnoseFailed", "diagnosis_session", state.SessionID, "Failed", map[string]any{
					"incident_id": state.IncidentID,
					"node_id":     state.NodeID,
					"reason":      reason,
				})
			}

			if incStatus != string(openapi.DIAGNOSING) {
				res, err := tx.ExecContext(ctx, `
					UPDATE incidents SET status = 'Diagnosing', version = version + 1
					WHERE id = ? AND version = ?
				`, state.IncidentID, incVersion)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n != 1 {
					return nil
				}
			}
		}

		if err := json.Unmarshal([]byte(contextJSON), &messages); err != nil {
			messages = []platform.Message{}
		}

		if isReplan {
			constraint := sanitizeText(policy, strings.TrimSpace(constraintsText.String))
			if constraint == "" {
				constraint = "人工已驳回原修复计划，请重新规划更安全合规的修复方案。"
			}
			toolReply := sanitizeText(policy, fmt.Sprintf(
				"原修复计划已被人工驳回，重新规划时必须严格遵守以下约束：%s。请结合已有诊断上下文（必要时执行只读核查），提交修订后的修复计划。",
				constraint,
			))

			hasAssistantCall := hasAssistantToolCall(messages, pendingCallID)
			hasToolReply := hasToolReplyForCall(messages, pendingCallID)
			if hasAssistantCall && !hasToolReply {
				messages = append(messages, platform.Message{
					Role:       "tool",
					ToolCallID: pendingCallID,
					Content:    toolReply,
				})
			} else if !hasAssistantCall {
				messages = append(messages, platform.Message{
					Role:    "user",
					Content: toolReply,
				})
			}

			if err := updateReplanTraceStepTx(ctx, tx, state.SessionID, pendingCallID, constraint); err != nil {
				return err
			}
			turnCount = 0
		} else if status == string(openapi.ChatQueued) {
			turnCount = 0
		} else {
			turnCount = curTurnCount
		}

		messages = sanitizeMessages(policy, repairToolCallHistory(messages))

		_, err = tx.ExecContext(ctx, `
			UPDATE diagnosis_sessions
			SET status = 'Running',
			    context_json = ?,
			    pending_tool_call_id = NULL,
			    constraints_text = NULL,
			    turn_count = ?,
			    finished_at = NULL
			WHERE id = ?
		`, platform.JSON(messages), turnCount, state.SessionID)
		if err != nil {
			return err
		}

		proceed = true
		return nil
	})
	return messages, turnCount, proceed, err
}

func hasAssistantToolCall(msgs []platform.Message, callID string) bool {
	for _, m := range msgs {
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				if tc.ID == callID {
					return true
				}
			}
		}
	}
	return false
}

func hasToolReplyForCall(msgs []platform.Message, callID string) bool {
	for _, m := range msgs {
		if m.Role == "tool" && m.ToolCallID == callID {
			return true
		}
	}
	return false
}

// updateReplanTraceStepTx locates the suspended propose_remediation_plan tool call in diagnostic_steps
// and populates its redacted_output with the sanitized rejection constraint.
func updateReplanTraceStepTx(ctx context.Context, tx *sql.Tx, sessionID, pendingCallID, constraint string) error {
	type stepRow struct {
		id            string
		toolCallsJSON string
	}
	var steps []stepRow
	rows, err := tx.QueryContext(ctx, `
		SELECT id, tool_calls_json FROM diagnostic_steps
		WHERE session_id = ?
		ORDER BY step_no DESC
	`, sessionID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var sr stepRow
		if err := rows.Scan(&sr.id, &sr.toolCallsJSON); err != nil {
			rows.Close()
			return err
		}
		steps = append(steps, sr)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	display := fmt.Sprintf("计划已被驳回，重规划约束：%s", constraint)
	for _, sr := range steps {
		var calls []openapi.DiagnosticToolCall
		if err := json.Unmarshal([]byte(sr.toolCallsJSON), &calls); err != nil {
			continue
		}
		matched := false
		for i := range calls {
			if calls[i].ToolCallId == pendingCallID {
				calls[i].RedactedOutput = ptrStr(display)
				matched = true
			}
		}
		if matched {
			_, err := tx.ExecContext(ctx, `
				UPDATE diagnostic_steps
				SET tool_calls_json = ?, redacted_observation = ?
				WHERE id = ?
			`, platform.JSON(calls), display, sr.id)
			return err
		}
	}
	return nil
}

func buildLLMMessages(systemPrompt string, state sessionRuntimeState, history []platform.Message) []platform.Message {
	repaired := repairToolCallHistory(history)
	out := make([]platform.Message, 0, len(repaired)+2)
	out = append(out, platform.Message{
		Role:    "system",
		Content: systemPrompt,
	})
	if state.Mode == "Automatic" {
		out = append(out, platform.Message{
			Role:    "user",
			Content: "请根据上述声明式基线 YAML、运维意图与最新漂移探测证据，开展只读根因诊断并提交安全合规的修复计划。",
		})
	} else if len(repaired) == 0 {
		out = append(out, platform.Message{
			Role:    "user",
			Content: "请结合上述上下文给出清晰的中文运维分析。",
		})
	}
	out = append(out, repaired...)
	return out
}

func (s *Service) checkSessionActive(ctx context.Context, state sessionRuntimeState) (bool, string) {
	kind, reason := s.inspectSessionState(ctx, state)
	return kind == sessionCheckOK, reason
}

func (s *Service) inspectSessionState(ctx context.Context, state sessionRuntimeState) (sessionCheckKind, string) {
	if ctx.Err() != nil {
		return sessionCheckCancelled, "诊断任务上下文已取消。"
	}

	var sessStatus string
	err := s.DB.QueryRowContext(ctx, `SELECT status FROM diagnosis_sessions WHERE id = ?`, state.SessionID).Scan(&sessStatus)
	if err != nil {
		return sessionCheckCancelled, "诊断会话已不存在或不可读取。"
	}
	if sessStatus != string(openapi.ChatRunning) {
		return sessionCheckCancelled, "诊断会话状态已变更，终止当前执行。"
	}

	if state.IsCluster {
		return sessionCheckOK, ""
	}

	var incStatus string
	err = s.DB.QueryRowContext(ctx, `SELECT status FROM incidents WHERE id = ?`, state.IncidentID).Scan(&incStatus)
	if err != nil {
		return sessionCheckCancelled, "关联故障事件不存在，诊断已终止。"
	}
	if incStatus != string(openapi.DIAGNOSING) {
		return sessionCheckCancelled, fmt.Sprintf("关联故障事件状态已变为 %s（可能已人工接手或自愈收敛），诊断自动停止。", incStatus)
	}

	var hostKeyMismatch int
	var removedAt sql.NullInt64
	err = s.DB.QueryRowContext(ctx, `SELECT host_key_mismatch, removed_at FROM nodes WHERE id = ?`, state.NodeID).Scan(&hostKeyMismatch, &removedAt)
	if err != nil {
		return sessionCheckNodeBlocked, "目标节点信息读取失败，已转交人工处理。"
	}
	if removedAt.Valid {
		return sessionCheckNodeBlocked, "目标节点已被移除，诊断已中止并转交人工处理。"
	}
	if hostKeyMismatch != 0 {
		return sessionCheckNodeBlocked, "目标节点 SSH 主机指纹发生变化，远程操作已阻断，诊断中止并转交人工处理。"
	}

	var isolatedExecID sql.NullString
	err = s.DB.QueryRowContext(ctx, `SELECT isolated_execution_id FROM node_runtime WHERE node_id = ?`, state.NodeID).Scan(&isolatedExecID)
	if err == nil && isolatedExecID.Valid && isolatedExecID.String != "" {
		return sessionCheckNodeBlocked, "目标节点进入执行异常隔离状态，诊断已中止并转交人工处理。"
	}

	return sessionCheckOK, ""
}

func (s *Service) recordIntermediateStepTx(
	ctx context.Context,
	policy security.Policy,
	state sessionRuntimeState,
	completion string,
	toolCalls []openapi.DiagnosticToolCall,
	observation string,
	messages []platform.Message,
	turnCount int,
) (bool, error) {
	now := platform.Now()
	cleanMsgs := sanitizeMessages(policy, messages)
	cleanComp := sanitizeVisibleContent(policy, completion)
	cleanObs := sanitizeText(policy, observation)
	if toolCalls == nil {
		toolCalls = []openapi.DiagnosticToolCall{}
	}

	var saved bool
	err := s.Tx(ctx, func(tx *sql.Tx) error {
		var sessStatus string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM diagnosis_sessions WHERE id = ?`, state.SessionID).Scan(&sessStatus); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if sessStatus != string(openapi.ChatRunning) {
			return nil
		}

		if !state.IsCluster {
			var incStatus string
			if err := tx.QueryRowContext(ctx, `SELECT status FROM incidents WHERE id = ?`, state.IncidentID).Scan(&incStatus); err != nil {
				return err
			}
			if incStatus != string(openapi.DIAGNOSING) {
				_, err := tx.ExecContext(ctx, `
					UPDATE diagnosis_sessions
					SET status = 'Cancelled', pending_tool_call_id = NULL, constraints_text = ?, finished_at = ?
					WHERE id = ? AND status = 'Running'
				`, "关联故障事件状态已变更，诊断自动停止。", now, state.SessionID)
				return err
			}
		}

		var maxStep int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(step_no), 0) FROM diagnostic_steps WHERE session_id = ?`, state.SessionID).Scan(&maxStep); err != nil {
			return err
		}

		_, err := tx.ExecContext(ctx, `
			INSERT INTO diagnostic_steps (
				id, session_id, step_no, thought, completion, tool_calls_json, redacted_observation, created_at
			) VALUES (?, ?, ?, NULL, ?, ?, ?, ?)
		`, platform.ID(), state.SessionID, maxStep+1, nullStr(cleanComp), platform.JSON(toolCalls), nullStr(cleanObs), now)
		if err != nil {
			return err
		}

		_, err = tx.ExecContext(ctx, `
			UPDATE diagnosis_sessions
			SET context_json = ?, turn_count = ?
			WHERE id = ? AND status = 'Running'
		`, platform.JSON(cleanMsgs), turnCount, state.SessionID)
		if err != nil {
			return err
		}

		saved = true
		return nil
	})
	return saved, err
}

func (s *Service) commitPendingPlanTx(
	ctx context.Context,
	policy security.Policy,
	state sessionRuntimeState,
	batch toolBatchResult,
	messages []platform.Message,
	turnCount int,
) error {
	now := platform.Now()
	plan := batch.AcceptedPlan
	cleanMsgs := sanitizeMessages(policy, messages)
	toolCalls := batch.StepToolCalls
	if toolCalls == nil {
		toolCalls = []openapi.DiagnosticToolCall{}
	}

	return s.Tx(ctx, func(tx *sql.Tx) error {
		var sessStatus string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM diagnosis_sessions WHERE id = ?`, state.SessionID).Scan(&sessStatus); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if sessStatus != string(openapi.ChatRunning) {
			return nil
		}

		var incStatus string
		var incVersion int64
		if err := tx.QueryRowContext(ctx, `SELECT status, version FROM incidents WHERE id = ?`, state.IncidentID).Scan(&incStatus, &incVersion); err != nil {
			return err
		}
		if incStatus != string(openapi.DIAGNOSING) {
			_, err := tx.ExecContext(ctx, `
				UPDATE diagnosis_sessions
				SET status = 'Cancelled', pending_tool_call_id = NULL, constraints_text = ?, finished_at = ?
				WHERE id = ? AND status = 'Running'
			`, "关联故障事件状态已变更，修复计划未提交。", now, state.SessionID)
			return err
		}

		if nodeErr := ensureNodeAvailableForDiagnosisTx(ctx, tx, state.NodeID); nodeErr != nil {
			reason := sanitizeText(policy, fmt.Sprintf("提交计划前复核目标节点状态异常（%s），已自动转交人工处理。", nodeErr.Error()))
			_, err := tx.ExecContext(ctx, `
				UPDATE diagnosis_sessions
				SET status = 'Failed', context_json = ?, pending_tool_call_id = NULL, constraints_text = ?, turn_count = ?, finished_at = ?
				WHERE id = ? AND status = 'Running'
			`, platform.JSON(cleanMsgs), reason, turnCount, now, state.SessionID)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `
				UPDATE incidents SET status = 'Escalated', version = version + 1
				WHERE id = ? AND version = ? AND status = 'Diagnosing'
			`, state.IncidentID, incVersion)
			return err
		}

		var existingPending int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(1) FROM plans WHERE incident_id = ? AND status = 'Pending'
		`, state.IncidentID).Scan(&existingPending); err != nil {
			return err
		}
		if existingPending > 0 {
			_, err := tx.ExecContext(ctx, `
				UPDATE diagnosis_sessions
				SET status = 'Cancelled', pending_tool_call_id = NULL, constraints_text = ?, finished_at = ?
				WHERE id = ? AND status = 'Running'
			`, "关联故障事件已存在待审批计划，当前会话已取消。", now, state.SessionID)
			return err
		}

		var maxVer int64
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(version), 0) FROM plans WHERE incident_id = ?
		`, state.IncidentID).Scan(&maxVer); err != nil {
			return err
		}
		nextVer := maxVer + 1
		planID := platform.ID()

		_, err := tx.ExecContext(ctx, `
			INSERT INTO plans (
				id, incident_id, session_id, version, status, root_cause, is_modified,
				replaced_by, reviewed_by, reviewed_at, reject_request_id, reject_constraint, created_at
			) VALUES (?, ?, ?, ?, 'Pending', ?, 0, NULL, NULL, NULL, NULL, NULL, ?)
		`, planID, state.IncidentID, state.SessionID, nextVer, plan.RootCause, now)
		if err != nil {
			return err
		}

		for _, act := range plan.Actions {
			preJSON := "{}"
			if len(act.Preconditions) > 0 {
				preJSON = platform.JSON(act.Preconditions)
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO plan_actions (
					plan_id, seq_no, description, command, risk_level, review_evidence_json, preconditions_json
				) VALUES (?, ?, ?, ?, ?, ?, ?)
			`, planID, act.SeqNo, act.Description, act.Command, act.RiskLevel, platform.JSON(act.ReviewEvidence), preJSON)
			if err != nil {
				return err
			}
		}

		var maxStep int
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(step_no), 0) FROM diagnostic_steps WHERE session_id = ?
		`, state.SessionID).Scan(&maxStep); err != nil {
			return err
		}

		compText := sanitizeVisibleContent(policy, batch.CleanAssistant.Content)
		if compText == "" {
			compText = fmt.Sprintf("已定位故障根因并提交修复计划 v%d（共 %d 个动作），等待管理员审批。", nextVer, len(plan.Actions))
		}
		obsText := fmt.Sprintf("已生成待审批修复计划 v%d（plan_id=%s，共 %d 个动作）", nextVer, planID, len(plan.Actions))

		_, err = tx.ExecContext(ctx, `
			INSERT INTO diagnostic_steps (
				id, session_id, step_no, thought, completion, tool_calls_json, redacted_observation, created_at
			) VALUES (?, ?, ?, NULL, ?, ?, ?, ?)
		`, platform.ID(), state.SessionID, maxStep+1, compText, platform.JSON(toolCalls), obsText, now)
		if err != nil {
			return err
		}

		_, err = tx.ExecContext(ctx, `
			UPDATE diagnosis_sessions
			SET status = 'WaitingApproval',
			    context_json = ?,
			    pending_tool_call_id = ?,
			    constraints_text = NULL,
			    root_cause = ?,
			    turn_count = ?,
			    finished_at = NULL
			WHERE id = ? AND status = 'Running'
		`, platform.JSON(cleanMsgs), plan.ToolCallID, plan.RootCause, turnCount, state.SessionID)
		if err != nil {
			return err
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE incidents SET status = 'PendingApproval', version = version + 1
			WHERE id = ? AND version = ? AND status = 'Diagnosing'
		`, state.IncidentID, incVersion)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errors.New("故障事件状态发生并发变更，回滚计划提交")
		}

		return platform.Audit(tx, "", "", "ProposePlan", "plan", planID, "Succeeded", map[string]any{
			"incident_id":  state.IncidentID,
			"session_id":   state.SessionID,
			"node_id":      state.NodeID,
			"version":      nextVer,
			"action_count": len(plan.Actions),
		})
	})
}

func (s *Service) completeClusterSessionTx(
	ctx context.Context,
	policy security.Policy,
	state sessionRuntimeState,
	replyText string,
	messages []platform.Message,
	turnCount int,
) error {
	now := platform.Now()
	cleanMsgs := sanitizeMessages(policy, repairToolCallHistory(messages))
	cleanReply := sanitizeVisibleContent(policy, replyText)

	return s.Tx(ctx, func(tx *sql.Tx) error {
		var sessStatus string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM diagnosis_sessions WHERE id = ?`, state.SessionID).Scan(&sessStatus); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if sessStatus != string(openapi.ChatRunning) {
			return nil
		}

		var maxStep int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(step_no), 0) FROM diagnostic_steps WHERE session_id = ?`, state.SessionID).Scan(&maxStep); err != nil {
			return err
		}

		_, err := tx.ExecContext(ctx, `
			INSERT INTO diagnostic_steps (
				id, session_id, step_no, thought, completion, tool_calls_json, redacted_observation, created_at
			) VALUES (?, ?, ?, NULL, ?, '[]', NULL, ?)
		`, platform.ID(), state.SessionID, maxStep+1, cleanReply, now)
		if err != nil {
			return err
		}

		_, err = tx.ExecContext(ctx, `
			UPDATE diagnosis_sessions
			SET status = 'Completed',
			    context_json = ?,
			    pending_tool_call_id = NULL,
			    constraints_text = NULL,
			    turn_count = ?,
			    finished_at = ?
			WHERE id = ? AND status = 'Running'
		`, platform.JSON(cleanMsgs), turnCount, now, state.SessionID)
		if err != nil {
			return err
		}

		return platform.Audit(tx, "", "", "ClusterQueryCompleted", "diagnosis_session", state.SessionID, "Succeeded", map[string]any{
			"turns": turnCount,
		})
	})
}

func (s *Service) completeWithoutPlanTx(
	ctx context.Context,
	policy security.Policy,
	state sessionRuntimeState,
	replyText string,
	messages []platform.Message,
	turnCount int,
) error {
	now := platform.Now()
	cleanMsgs := sanitizeMessages(policy, repairToolCallHistory(messages))
	cleanReply := sanitizeVisibleContent(policy, replyText)
	rootCauseSummary := truncateForSummary(cleanReply, 500)

	return s.Tx(ctx, func(tx *sql.Tx) error {
		var sessStatus string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM diagnosis_sessions WHERE id = ?`, state.SessionID).Scan(&sessStatus); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if sessStatus != string(openapi.ChatRunning) {
			return nil
		}

		var incStatus string
		var incVersion int64
		if err := tx.QueryRowContext(ctx, `SELECT status, version FROM incidents WHERE id = ?`, state.IncidentID).Scan(&incStatus, &incVersion); err != nil {
			return err
		}
		if incStatus != string(openapi.DIAGNOSING) {
			_, err := tx.ExecContext(ctx, `
				UPDATE diagnosis_sessions
				SET status = 'Cancelled', pending_tool_call_id = NULL, constraints_text = ?, finished_at = ?
				WHERE id = ? AND status = 'Running'
			`, "关联故障事件状态已变更，会话已取消。", now, state.SessionID)
			return err
		}

		var maxStep int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(step_no), 0) FROM diagnostic_steps WHERE session_id = ?`, state.SessionID).Scan(&maxStep); err != nil {
			return err
		}

		_, err := tx.ExecContext(ctx, `
			INSERT INTO diagnostic_steps (
				id, session_id, step_no, thought, completion, tool_calls_json, redacted_observation, created_at
			) VALUES (?, ?, ?, NULL, ?, '[]', NULL, ?)
		`, platform.ID(), state.SessionID, maxStep+1, cleanReply, now)
		if err != nil {
			return err
		}

		_, err = tx.ExecContext(ctx, `
			UPDATE diagnosis_sessions
			SET status = 'Completed',
			    context_json = ?,
			    pending_tool_call_id = NULL,
			    constraints_text = NULL,
			    root_cause = COALESCE(NULLIF(root_cause, ''), ?),
			    turn_count = ?,
			    finished_at = ?
			WHERE id = ? AND status = 'Running'
		`, platform.JSON(cleanMsgs), rootCauseSummary, turnCount, now, state.SessionID)
		if err != nil {
			return err
		}

		// Transition incident from Diagnosing -> Escalated so it is never stranded in Diagnosing,
		// and remains eligible for human resolve, rediagnose, or Interactive follow-up chat.
		_, err = tx.ExecContext(ctx, `
			UPDATE incidents SET status = 'Escalated', version = version + 1
			WHERE id = ? AND version = ? AND status = 'Diagnosing'
		`, state.IncidentID, incVersion)
		if err != nil {
			return err
		}

		return platform.Audit(tx, "", "", "CompleteDiagnosis", "diagnosis_session", state.SessionID, "Succeeded", map[string]any{
			"incident_id": state.IncidentID,
			"node_id":     state.NodeID,
			"mode":        state.Mode,
			"plan_issued": false,
			"turns":       turnCount,
		})
	})
}

func (s *Service) failSession(
	ctx context.Context,
	policy security.Policy,
	state sessionRuntimeState,
	errSummary string,
	messages []platform.Message,
	turnCount int,
) error {
	now := platform.Now()
	cleanErr := sanitizeText(policy, strings.TrimSpace(errSummary))
	if cleanErr == "" {
		cleanErr = "诊断过程发生异常，已自动转交人工处理。"
	}
	cleanMsgs := sanitizeMessages(policy, repairToolCallHistory(messages))

	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	return s.Tx(cleanCtx, func(tx *sql.Tx) error {
		var sessStatus string
		if err := tx.QueryRowContext(cleanCtx, `SELECT status FROM diagnosis_sessions WHERE id = ?`, state.SessionID).Scan(&sessStatus); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if sessStatus != string(openapi.ChatQueued) && sessStatus != string(openapi.ChatRunning) {
			return nil
		}

		_, err := tx.ExecContext(cleanCtx, `
			UPDATE diagnosis_sessions
			SET status = 'Failed',
			    context_json = ?,
			    pending_tool_call_id = NULL,
			    constraints_text = ?,
			    turn_count = ?,
			    finished_at = ?
			WHERE id = ?
		`, platform.JSON(cleanMsgs), cleanErr, turnCount, now, state.SessionID)
		if err != nil {
			return err
		}

		if !state.IsCluster {
			var incStatus string
			var incVersion int64
			if qErr := tx.QueryRowContext(cleanCtx, `SELECT status, version FROM incidents WHERE id = ?`, state.IncidentID).Scan(&incStatus, &incVersion); qErr == nil {
				if incStatus == string(openapi.OPEN) || incStatus == string(openapi.DIAGNOSING) {
					_, err = tx.ExecContext(cleanCtx, `
						UPDATE incidents SET status = 'Escalated', version = version + 1
						WHERE id = ? AND version = ?
					`, state.IncidentID, incVersion)
					if err != nil {
						return err
					}
				}
			}
		}

		return platform.Audit(tx, "", "", "DiagnoseFailed", "diagnosis_session", state.SessionID, "Failed", map[string]any{
			"incident_id": state.IncidentID,
			"node_id":     state.NodeID,
			"turns":       turnCount,
			"reason":      cleanErr,
		})
	})
}

func (s *Service) cancelSessionIfRunning(
	ctx context.Context,
	policy security.Policy,
	state sessionRuntimeState,
	reason string,
) error {
	now := platform.Now()
	cleanReason := sanitizeText(policy, strings.TrimSpace(reason))
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	return s.Tx(cleanCtx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(cleanCtx, `
			UPDATE diagnosis_sessions
			SET status = 'Cancelled',
			    pending_tool_call_id = NULL,
			    constraints_text = COALESCE(NULLIF(?, ''), constraints_text),
			    finished_at = ?
			WHERE id = ? AND status IN ('Queued', 'Running')
		`, cleanReason, now, state.SessionID)
		return err
	})
}
