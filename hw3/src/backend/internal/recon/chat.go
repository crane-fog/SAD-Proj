package recon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"simple-ops/internal/openapi"
	"simple-ops/internal/platform"
	"simple-ops/internal/security"
)

// SendChat handles POST /api/v1/chat/messages across all chat modes:
// 1. Follow-up on an existing Interactive session (session_id provided, binding immutable).
// 2. Cluster-wide read-only query (neither node_id nor incident_id provided).
// 3. Node-scoped proactive troubleshooting (only node_id provided; creates Interactive incident).
// 4. Incident-scoped troubleshooting (incident_id provided; optional node_id must match).
func (s *Service) SendChat(ctx context.Context, actor string, r openapi.MessageRequest) (any, error) {
	rawMsg := strings.TrimSpace(r.Message)
	if rawMsg == "" {
		return nil, platform.Bad("提问内容不能为空")
	}

	sessionID := trimPtr(r.SessionId)
	incidentID := trimPtr(r.IncidentId)
	nodeID := trimPtr(r.NodeId)

	policy, _ := s.Policy(ctx)
	cleanMsg := sanitizeText(policy, rawMsg)
	if strings.TrimSpace(cleanMsg) == "" {
		return nil, platform.Bad("提问内容不能为空")
	}

	if sessionID != "" {
		return s.sendChatFollowUp(ctx, actor, policy, sessionID, incidentID, nodeID, cleanMsg)
	}
	return s.startNewChatSession(ctx, actor, policy, incidentID, nodeID, cleanMsg)
}

func (s *Service) sendChatFollowUp(
	ctx context.Context,
	actor string,
	policy security.Policy,
	sessionID, incidentID, nodeID, cleanMsg string,
) (any, error) {
	now := platform.Now()

	err := s.Tx(ctx, func(tx *sql.Tx) error {
		var (
			sessIncidentID sql.NullString
			sessNodeID     sql.NullString
			mode           string
			initiatedBy    sql.NullString
			status         string
			contextJSON    string
		)
		err := tx.QueryRowContext(ctx, `
			SELECT incident_id, node_id, mode, initiated_by, status, context_json
			FROM diagnosis_sessions
			WHERE id = ?
		`, sessionID).Scan(&sessIncidentID, &sessNodeID, &mode, &initiatedBy, &status, &contextJSON)
		if errors.Is(err, sql.ErrNoRows) {
			return platform.NotFound("排障会话不存在")
		}
		if err != nil {
			return err
		}

		if mode != "Interactive" {
			return platform.Bad("仅支持对交互式排障会话发起追问")
		}

		if initiatedBy.Valid && initiatedBy.String != "" && actor != "" && initiatedBy.String != actor {
			var callerRole string
			roleErr := tx.QueryRowContext(ctx, `SELECT role FROM users WHERE id = ?`, actor).Scan(&callerRole)
			if roleErr != nil || callerRole != "Admin" {
				return platform.Forbidden("无权向其他成员发起的排障会话继续追问")
			}
		}

		boundNodeID := ""
		if sessNodeID.Valid {
			boundNodeID = sessNodeID.String
		}
		boundIncidentID := ""
		if sessIncidentID.Valid {
			boundIncidentID = sessIncidentID.String
		}

		if nodeID != "" && nodeID != boundNodeID {
			if boundNodeID == "" {
				return platform.Bad("集群只读问答会话不可改绑到具体节点，请另开新会话")
			}
			return platform.Bad("追问提供的节点标识与原会话绑定节点不一致，会话归属不可更改")
		}
		if incidentID != "" && incidentID != boundIncidentID {
			if boundIncidentID == "" {
				return platform.Bad("集群只读问答会话不可改绑到故障事件，请另开新会话")
			}
			return platform.Bad("追问提供的故障事件标识与原会话不一致，会话归属不可更改")
		}

		switch status {
		case string(openapi.ChatWaitingApproval):
			return platform.Bad("当前会话存在待审批修复计划，暂不可继续追问，请先审批或驳回计划")
		case string(openapi.ChatQueued), string(openapi.ChatRunning):
			return platform.Bad("当前会话正在处理中，请等待本轮回复完成后再继续追问")
		case string(openapi.ChatCancelled):
			return platform.Bad("当前排障会话已取消，无法继续追问，请另开新会话")
		case string(openapi.ChatCompleted), string(openapi.ChatFailed):
			// Allowed if no active/approved plan closed it and incident is still open/escalated.
		default:
			return platform.Bad("当前会话状态不允许继续追问")
		}

		if boundIncidentID != "" {
			var planStatus string
			planErr := tx.QueryRowContext(ctx, `
				SELECT status FROM plans
				WHERE session_id = ? AND status IN ('Pending', 'Approved')
				ORDER BY version DESC LIMIT 1
			`, sessionID).Scan(&planStatus)
			if planErr == nil {
				if planStatus == string(openapi.PlanPending) {
					return platform.Bad("当前会话存在待审批修复计划，暂不可继续追问")
				}
				return platform.Bad("原会话已随修复计划批准而结束，请针对该故障或节点另开新会话")
			}
			if !errors.Is(planErr, sql.ErrNoRows) {
				return planErr
			}

			var incStatus string
			var incVersion int64
			err = tx.QueryRowContext(ctx, `
				SELECT status, version FROM incidents WHERE id = ?
			`, boundIncidentID).Scan(&incStatus, &incVersion)
			if errors.Is(err, sql.ErrNoRows) {
				return platform.NotFound("关联故障事件不存在")
			}
			if err != nil {
				return err
			}

			switch incStatus {
			case string(openapi.RESOLVED):
				return platform.Bad("关联故障事件已解决，无法在原会话中继续追问")
			case string(openapi.EXECUTING):
				return platform.Bad("关联故障事件正在执行修复计划，暂不可继续追问")
			case string(openapi.PENDING_APPROVAL):
				return platform.Bad("关联故障事件存在待审批修复计划，请先处理当前计划")
			case string(openapi.DIAGNOSING):
				return platform.Bad("关联故障事件正在诊断中，请稍后再试")
			case string(openapi.OPEN), string(openapi.ESCALATED):
				// Valid to resume troubleshooting.
			default:
				return platform.Bad("关联故障事件当前状态不允许继续追问")
			}

			if err := ensureNodeAvailableForDiagnosisTx(ctx, tx, boundNodeID); err != nil {
				return err
			}

			var otherActive int
			err = tx.QueryRowContext(ctx, `
				SELECT COUNT(1) FROM diagnosis_sessions
				WHERE incident_id = ? AND id <> ? AND status IN ('Queued', 'Running', 'WaitingApproval')
			`, boundIncidentID, sessionID).Scan(&otherActive)
			if err != nil {
				return err
			}
			if otherActive > 0 {
				return platform.Bad("关联故障事件已有其他活跃诊断会话，请等待其结束后再试")
			}

			if incStatus == string(openapi.ESCALATED) {
				res, err := tx.ExecContext(ctx, `
					UPDATE incidents SET status = 'Open', version = version + 1
					WHERE id = ? AND version = ? AND status = 'Escalated'
				`, boundIncidentID, incVersion)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n != 1 {
					return platform.Bad("故障事件状态已发生变化，请刷新后重试")
				}
			}
		}

		var msgs []platform.Message
		if err := json.Unmarshal([]byte(contextJSON), &msgs); err != nil {
			msgs = []platform.Message{}
		}
		msgs = sanitizeMessages(policy, repairToolCallHistory(msgs))
		msgs = append(msgs, platform.Message{
			Role:    "user",
			Content: cleanMsg,
		})

		_, err = tx.ExecContext(ctx, `
			UPDATE diagnosis_sessions
			SET status = 'Queued',
			    context_json = ?,
			    pending_tool_call_id = NULL,
			    constraints_text = NULL,
			    turn_count = 0,
			    finished_at = NULL
			WHERE id = ?
		`, platform.JSON(msgs), sessionID)
		if err != nil {
			return err
		}

		if err := platform.Enqueue(tx, "Diagnose", "diag:"+platform.ID(), map[string]any{
			"session_id": sessionID,
		}); err != nil {
			return err
		}

		detail := map[string]any{
			"mode":         "Interactive",
			"follow_up":    true,
			"cluster_only": boundIncidentID == "",
			"timestamp":    now,
		}
		if boundIncidentID != "" {
			detail["incident_id"] = boundIncidentID
		}
		if boundNodeID != "" {
			detail["node_id"] = boundNodeID
		}
		return platform.Audit(tx, actor, "", "SendChat", "diagnosis_session", sessionID, "Succeeded", detail)
	})
	if err != nil {
		return nil, err
	}

	return openapi.ChatAccepted{
		SessionId: sessionID,
		Status:    openapi.ChatQueued,
	}, nil
}

func (s *Service) startNewChatSession(
	ctx context.Context,
	actor string,
	policy security.Policy,
	incidentID, nodeID, cleanMsg string,
) (any, error) {
	now := platform.Now()
	maxTurns := effectiveMaxTurns(policy)
	sessionID := platform.ID()
	initialMsgs := []platform.Message{
		{
			Role:    "user",
			Content: cleanMsg,
		},
	}
	contextJSON := platform.JSON(initialMsgs)

	err := s.Tx(ctx, func(tx *sql.Tx) error {
		var targetIncidentID string
		var targetNodeID string

		switch {
		case incidentID == "" && nodeID == "":
			// Mode 1: Cluster-wide read-only query. No incident, no node lock.
		case incidentID == "" && nodeID != "":
			// Mode 2: Node-scoped proactive troubleshooting. Create Interactive incident.
			if err := ensureNodeAvailableForDiagnosisTx(ctx, tx, nodeID); err != nil {
				return err
			}
			targetNodeID = nodeID
			targetIncidentID = platform.ID()
			_, err := tx.ExecContext(ctx, `
				INSERT INTO incidents (
					id, node_id, source, manifest_id, rule_key, initial_message,
					status, version, drift_count, latest_probe_id, opened_at, last_seen_at, resolved_at, close_reason
				) VALUES (?, ?, 'Interactive', NULL, NULL, ?, 'Open', 1, 0, NULL, ?, NULL, NULL, NULL)
			`, targetIncidentID, targetNodeID, cleanMsg, now)
			if err != nil {
				return err
			}
		default:
			// Mode 3: Existing incident-scoped troubleshooting.
			var incNodeID string
			var incStatus string
			var incVersion int64
			err := tx.QueryRowContext(ctx, `
				SELECT node_id, status, version FROM incidents WHERE id = ?
			`, incidentID).Scan(&incNodeID, &incStatus, &incVersion)
			if errors.Is(err, sql.ErrNoRows) {
				return platform.NotFound("关联故障事件不存在")
			}
			if err != nil {
				return err
			}

			if nodeID != "" && nodeID != incNodeID {
				return platform.Bad("指定的节点标识与关联故障事件所属节点不一致")
			}

			switch incStatus {
			case string(openapi.RESOLVED):
				return platform.Bad("关联故障事件已解决，无法发起新的排障会话")
			case string(openapi.EXECUTING):
				return platform.Bad("关联故障事件正在执行修复计划，暂不可发起排障会话")
			case string(openapi.PENDING_APPROVAL):
				return platform.Bad("关联故障事件已有待审批修复计划，请先审批或驳回当前计划")
			case string(openapi.DIAGNOSING):
				return platform.Bad("关联故障事件正在诊断中，请等待当前诊断完成")
			case string(openapi.OPEN), string(openapi.ESCALATED):
				// Valid to attach a new interactive session.
			default:
				return platform.Bad("关联故障事件当前状态不允许发起排障会话")
			}

			if err := ensureNodeAvailableForDiagnosisTx(ctx, tx, incNodeID); err != nil {
				return err
			}

			var activeSessions int
			err = tx.QueryRowContext(ctx, `
				SELECT COUNT(1) FROM diagnosis_sessions
				WHERE incident_id = ? AND status IN ('Queued', 'Running', 'WaitingApproval')
			`, incidentID).Scan(&activeSessions)
			if err != nil {
				return err
			}
			if activeSessions > 0 {
				return platform.Bad("关联故障事件已有排队、运行中或待审批的诊断会话，请稍后再试")
			}

			if incStatus == string(openapi.ESCALATED) {
				res, err := tx.ExecContext(ctx, `
					UPDATE incidents SET status = 'Open', version = version + 1
					WHERE id = ? AND version = ? AND status = 'Escalated'
				`, incidentID, incVersion)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n != 1 {
					return platform.Bad("故障事件状态已发生变化，请刷新后重试")
				}
			}

			targetIncidentID = incidentID
			targetNodeID = incNodeID
		}

		_, err := tx.ExecContext(ctx, `
			INSERT INTO diagnosis_sessions (
				id, incident_id, node_id, mode, initiated_by, status,
				context_json, pending_tool_call_id, constraints_text, root_cause,
				turn_count, max_turns, created_at, finished_at
			) VALUES (?, ?, ?, 'Interactive', ?, 'Queued', ?, NULL, NULL, NULL, 0, ?, ?, NULL)
		`, sessionID, nullStr(targetIncidentID), nullStr(targetNodeID), nullStr(actor), contextJSON, maxTurns, now)
		if err != nil {
			return err
		}

		if err := platform.Enqueue(tx, "Diagnose", "diag:"+platform.ID(), map[string]any{
			"session_id": sessionID,
		}); err != nil {
			return err
		}

		detail := map[string]any{
			"mode":         "Interactive",
			"follow_up":    false,
			"cluster_only": targetIncidentID == "",
		}
		if targetIncidentID != "" {
			detail["incident_id"] = targetIncidentID
		}
		if targetNodeID != "" {
			detail["node_id"] = targetNodeID
		}
		return platform.Audit(tx, actor, "", "SendChat", "diagnosis_session", sessionID, "Succeeded", detail)
	})
	if err != nil {
		return nil, err
	}

	return openapi.ChatAccepted{
		SessionId: sessionID,
		Status:    openapi.ChatQueued,
	}, nil
}

// ensureNodeAvailableForDiagnosisTx verifies that the target node exists, is active (not removed),
// has no SSH host key mismatch block, and is not currently isolated pending manual review.
func ensureNodeAvailableForDiagnosisTx(ctx context.Context, tx *sql.Tx, nodeID string) error {
	var (
		hostKeyMismatch int
		removedAt       sql.NullInt64
	)
	err := tx.QueryRowContext(ctx, `
		SELECT host_key_mismatch, removed_at FROM nodes WHERE id = ?
	`, nodeID).Scan(&hostKeyMismatch, &removedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return platform.NotFound("目标节点不存在")
	}
	if err != nil {
		return err
	}
	if removedAt.Valid {
		return platform.Bad("目标节点已移除，无法发起排障会话")
	}
	if hostKeyMismatch != 0 {
		return platform.Bad("目标节点 SSH 主机指纹发生变化，远程操作已阻断，请联系管理员核实后重新添加节点")
	}

	var isolatedExecID sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT isolated_execution_id FROM node_runtime WHERE node_id = ?
	`, nodeID).Scan(&isolatedExecID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if isolatedExecID.Valid && isolatedExecID.String != "" {
		return platform.Bad("目标节点当前处于执行异常隔离状态，请先由管理员完成人工核查并解除隔离")
	}
	return nil
}

// ChatDetail handles GET /api/v1/chat/detail.
func (s *Service) ChatDetail(ctx context.Context, sessionID string) (any, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, platform.Bad("会话标识不能为空")
	}

	policy, _ := s.Policy(ctx)

	var (
		id              string
		incidentID      sql.NullString
		nodeID          sql.NullString
		status          string
		contextJSON     string
		constraintsText sql.NullString
		createdAt       int64
	)
	err := s.DB.QueryRowContext(ctx, `
		SELECT id, incident_id, node_id, status, context_json, constraints_text, created_at
		FROM diagnosis_sessions
		WHERE id = ?
	`, sessionID).Scan(&id, &incidentID, &nodeID, &status, &contextJSON, &constraintsText, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, platform.NotFound("排障会话不存在")
	}
	if err != nil {
		return nil, err
	}

	// Collect assistant step timestamps for published replies.
	type stepMeta struct {
		completion string
		createdAt  int64
	}
	var stepMetas []stepMeta
	rows, err := s.DB.QueryContext(ctx, `
		SELECT COALESCE(completion, ''), created_at
		FROM diagnostic_steps
		WHERE session_id = ?
		ORDER BY step_no ASC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var comp string
		var ts int64
		if scanErr := rows.Scan(&comp, &ts); scanErr != nil {
			rows.Close()
			return nil, scanErr
		}
		if strings.TrimSpace(comp) != "" {
			stepMetas = append(stepMetas, stepMeta{completion: comp, createdAt: ts})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	var rawMsgs []platform.Message
	if err := json.Unmarshal([]byte(contextJSON), &rawMsgs); err != nil {
		rawMsgs = []platform.Message{}
	}

	messages := make([]openapi.ChatMessage, 0, len(rawMsgs))
	userIndex := 0
	stepCursor := 0
	for _, m := range rawMsgs {
		switch m.Role {
		case "user":
			text := sanitizeText(policy, strings.TrimSpace(m.Content))
			if text == "" {
				continue
			}
			cm := openapi.ChatMessage{
				Role: "user",
				Text: text,
			}
			if userIndex == 0 {
				cm.CreatedAt = ptrInt64(createdAt)
			}
			userIndex++
			messages = append(messages, cm)
		case "assistant":
			text := sanitizeVisibleContent(policy, m.Content)
			if text == "" {
				continue
			}
			cm := openapi.ChatMessage{
				Role: "assistant",
				Text: text,
			}
			if stepCursor < len(stepMetas) {
				cm.CreatedAt = ptrInt64(stepMetas[stepCursor].createdAt)
				stepCursor++
			}
			messages = append(messages, cm)
		}
	}

	// Resolve associated plan_id:
	// - WaitingApproval: always point to the latest Pending plan (tracks revisions too).
	// - Completed: point to the Approved plan if this session ended via plan approval.
	var planIDPtr *string
	switch status {
	case string(openapi.ChatWaitingApproval):
		var pid string
		pErr := s.DB.QueryRowContext(ctx, `
			SELECT id FROM plans
			WHERE session_id = ? AND status = 'Pending'
			ORDER BY version DESC LIMIT 1
		`, sessionID).Scan(&pid)
		if errors.Is(pErr, sql.ErrNoRows) && incidentID.Valid && incidentID.String != "" {
			pErr = s.DB.QueryRowContext(ctx, `
				SELECT id FROM plans
				WHERE incident_id = ? AND status = 'Pending'
				ORDER BY version DESC LIMIT 1
			`, incidentID.String).Scan(&pid)
		}
		if pErr == nil && pid != "" {
			planIDPtr = ptrStr(pid)
		}
	case string(openapi.ChatCompleted):
		var pid string
		pErr := s.DB.QueryRowContext(ctx, `
			SELECT id FROM plans
			WHERE session_id = ? AND status = 'Approved'
			ORDER BY version DESC LIMIT 1
		`, sessionID).Scan(&pid)
		if pErr == nil && pid != "" {
			planIDPtr = ptrStr(pid)
		}
	}

	// If session is waiting approval and the assistant submitted the plan with empty text,
	// provide a concise sanitized display note so the chat UI always shows a meaningful assistant turn.
	if status == string(openapi.ChatWaitingApproval) && planIDPtr != nil {
		if len(messages) == 0 || messages[len(messages)-1].Role != "assistant" {
			cm := openapi.ChatMessage{
				Role: "assistant",
				Text: "已完成初步只读排查并提交修复计划，当前会话已挂起，请前往修复计划详情审阅、批准或附约束驳回。",
			}
			if len(stepMetas) > 0 {
				cm.CreatedAt = ptrInt64(stepMetas[len(stepMetas)-1].createdAt)
			}
			messages = append(messages, cm)
		}
	}

	// Resolve error_summary when session Failed (or Cancelled with reason).
	var errorSummaryPtr *string
	if status == string(openapi.ChatFailed) {
		summary := ""
		if constraintsText.Valid && strings.TrimSpace(constraintsText.String) != "" {
			summary = sanitizeText(policy, strings.TrimSpace(constraintsText.String))
		}
		if summary == "" {
			var lastErr sql.NullString
			oErr := s.DB.QueryRowContext(ctx, `
				SELECT last_error FROM outbox_tasks
				WHERE kind IN ('Diagnose', 'Replan')
				  AND json_extract(payload_json, '$.session_id') = ?
				  AND last_error IS NOT NULL AND last_error <> ''
				ORDER BY updated_at DESC LIMIT 1
			`, sessionID).Scan(&lastErr)
			if oErr == nil && lastErr.Valid && strings.TrimSpace(lastErr.String) != "" {
				summary = sanitizeText(policy, strings.TrimSpace(lastErr.String))
			}
		}
		if summary == "" {
			summary = "诊断或问答执行失败，请稍后重试或联系管理员核查模型与节点配置。"
		}
		errorSummaryPtr = ptrStr(summary)
	} else if status == string(openapi.ChatCancelled) {
		if constraintsText.Valid && strings.TrimSpace(constraintsText.String) != "" {
			errorSummaryPtr = ptrStr(sanitizeText(policy, strings.TrimSpace(constraintsText.String)))
		}
	}

	detail := openapi.ChatDetail{
		SessionId:    id,
		Status:       openapi.ChatStatus(status),
		Messages:     messages,
		PlanId:       planIDPtr,
		ErrorSummary: errorSummaryPtr,
	}
	if incidentID.Valid && incidentID.String != "" {
		detail.IncidentId = ptrStr(incidentID.String)
	}
	if nodeID.Valid && nodeID.String != "" {
		detail.NodeId = ptrStr(nodeID.String)
	}
	return detail, nil
}
