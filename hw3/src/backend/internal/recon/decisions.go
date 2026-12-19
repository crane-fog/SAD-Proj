package recon

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"simple-ops/internal/openapi"
	"simple-ops/internal/platform"
	"simple-ops/internal/security"
)

const humanProbeTTLms int64 = 5 * 60 * 1000

type humanPlanActionRow struct {
	seqNo              int64
	description        string
	command            string
	riskLevel          string
	reviewEvidenceJSON string
	preconditionsJSON  string
}

type humanStoredReviewEvidence struct {
	Command         string  `json:"command"`
	SecurityLevel   *string `json:"security_level"`
	ReviewLayer     string  `json:"review_layer"`
	Allowed         *bool   `json:"allowed"`
	RejectionReason *string `json:"rejection_reason"`
}

type humanPreconditionDoc struct {
	Command string `json:"command"`
}

type humanProbeRow struct {
	id              string
	manifestID      sql.NullString
	manifestVersion sql.NullInt64
	nodeID          string
	purpose         string
	status          string
	isConverged     sql.NullInt64
	evidenceJSON    string
	startedAt       int64
	finishedAt      sql.NullInt64
	validUntil      sql.NullInt64
}

type humanProbeObs struct {
	RuleKey string `json:"rule_key"`
	Drifted *bool  `json:"drifted"`
}

type humanResolveReceiptRecord struct {
	IncidentID    string `json:"incident_id"`
	Version       int64  `json:"version"`
	Status        string `json:"status"`
	RequestDigest string `json:"request_digest,omitempty"`
}

func (s *Service) Approve(ctx context.Context, actor string, r openapi.ApprovePlanRequest) (any, error) {
	planID := strings.TrimSpace(r.PlanId)
	reqID := strings.TrimSpace(r.RequestId)
	if planID == "" || reqID == "" || r.Version < 1 {
		return nil, platform.Bad("批准请求缺少有效的计划标识、版本号或请求标识")
	}

	var receipt openapi.ApprovalReceipt
	err := s.Tx(ctx, func(tx *sql.Tx) error {
		if err := humanRequireRole(ctx, tx, actor, "仅管理员可批准修复计划", "Admin"); err != nil {
			return err
		}

		// Idempotent acceptance check first (after auth).
		var existingExecID, existingPlanID string
		var existingVersion int64
		err := tx.QueryRowContext(ctx, `
			SELECT e.id, e.plan_id, p.version
			FROM executions e
			JOIN plans p ON p.id = e.plan_id
			WHERE e.approval_request_id = ?
		`, reqID).Scan(&existingExecID, &existingPlanID, &existingVersion)
		if err == nil {
			if existingPlanID != planID || existingVersion != r.Version {
				return platform.Bad("重复的 request_id 不能用于不同的计划或版本")
			}
			receipt = openapi.ApprovalReceipt{
				PlanId:         existingPlanID,
				Version:        existingVersion,
				ExecutionId:    existingExecID,
				Status:         string(openapi.PlanApproved),
				Phase:          string(openapi.QUEUED),
				IncidentStatus: string(openapi.EXECUTING),
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		var (
			incidentID      string
			sessionID       string
			planVersion     int64
			planStatus      string
			nodeID          string
			incidentStatus  string
			incidentVersion int64
			sessIncidentID  sql.NullString
			sessNodeID      sql.NullString
			nodeRemovedAt   sql.NullInt64
			hostKeyMismatch int64
			isolatedExecID  sql.NullString
		)
		err = tx.QueryRowContext(ctx, `
			SELECT p.incident_id, p.session_id, p.version, p.status,
			       i.node_id, i.status, i.version,
			       ds.incident_id, ds.node_id,
			       n.removed_at, n.host_key_mismatch,
			       nr.isolated_execution_id
			FROM plans p
			JOIN incidents i ON i.id = p.incident_id
			JOIN diagnosis_sessions ds ON ds.id = p.session_id
			JOIN nodes n ON n.id = i.node_id
			LEFT JOIN node_runtime nr ON nr.node_id = i.node_id
			WHERE p.id = ?
		`, planID).Scan(
			&incidentID, &sessionID, &planVersion, &planStatus,
			&nodeID, &incidentStatus, &incidentVersion,
			&sessIncidentID, &sessNodeID,
			&nodeRemovedAt, &hostKeyMismatch,
			&isolatedExecID,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return platform.NotFound("修复计划不存在")
		}
		if err != nil {
			return err
		}

		if !sessIncidentID.Valid || sessIncidentID.String != incidentID || !sessNodeID.Valid || sessNodeID.String != nodeID {
			return platform.Bad("修复计划与来源诊断会话归属不一致")
		}
		if planVersion != r.Version || planStatus != string(openapi.PlanPending) {
			return platform.Bad("计划状态已过时，请刷新查看最新状态")
		}
		if incidentStatus != string(openapi.PENDING_APPROVAL) {
			return platform.Bad("故障事件当前未处于待审批状态，无法批准")
		}
		if nodeRemovedAt.Valid {
			return platform.Bad("目标节点已移除，无法批准执行")
		}
		if hostKeyMismatch != 0 {
			return platform.Bad("目标节点 SSH 主机指纹异常，已阻断远程操作")
		}
		if isolatedExecID.Valid && isolatedExecID.String != "" {
			return platform.Bad("目标节点当前处于隔离状态，请先完成隔离核查")
		}

		// A paused manifest cannot authorize a mutation. After resume wait for
		// fresh evidence for this rule, including when the content version is unchanged.
		var blocked bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM incidents i JOIN manifests m ON m.id=i.manifest_id
 WHERE i.id=? AND (m.status<>'Active' OR m.schedule_status<>'Ready' OR NOT EXISTS(
   SELECT 1 FROM probe_runs pr, json_each(pr.evidence_json,'$.observations') obs
   WHERE pr.id=i.latest_probe_id AND pr.manifest_id=m.id AND pr.manifest_version=m.current_version
   AND pr.manifest_revision=m.revision AND pr.status='Succeeded'
   AND json_extract(obs.value,'$.rule_key')=i.rule_key AND json_extract(obs.value,'$.drifted')=1)))`, incidentID).Scan(&blocked); err != nil {
			return err
		}
		if blocked {
			return platform.Bad("关联基线未运行或缺少本次启用后的漂移证据，请恢复基线并等待巡检")
		}
		actions, err := humanLoadPlanActions(ctx, tx, planID)
		if err != nil {
			return err
		}
		if err := humanValidatePlanActions(actions); err != nil {
			return err
		}

		now := platform.Now()
		execID := platform.ID()
		deadline := now + 120000

		res, err := tx.ExecContext(ctx, `
			UPDATE plans
			SET status = 'Approved', reviewed_by = ?, reviewed_at = ?
			WHERE id = ? AND version = ? AND status = 'Pending'
		`, actor, now, planID, r.Version)
		if err != nil {
			return err
		}
		if affected, err := res.RowsAffected(); err != nil {
			return err
		} else if affected != 1 {
			return platform.Bad("计划状态已变更，请刷新查看最新状态")
		}

		res, err = tx.ExecContext(ctx, `
			UPDATE incidents
			SET status = 'Executing', version = version + 1
			WHERE id = ? AND version = ? AND status = 'PendingApproval'
		`, incidentID, incidentVersion)
		if err != nil {
			return err
		}
		if affected, err := res.RowsAffected(); err != nil {
			return err
		} else if affected != 1 {
			return platform.Bad("故障事件状态已变更，请刷新查看最新状态")
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE diagnosis_sessions
			SET status = 'Completed',
			    pending_tool_call_id = NULL,
			    finished_at = COALESCE(finished_at, ?)
			WHERE id = ?
		`, now, sessionID); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO executions (
				id, plan_id, approval_request_id, phase, queue_deadline, created_at
			) VALUES (?, ?, ?, 'Queued', ?, ?)
		`, execID, planID, reqID, deadline, now); err != nil {
			return err
		}

		if err := platform.Enqueue(tx, "Execute", "execute:"+execID, map[string]any{
			"execution_id": execID,
		}); err != nil {
			return err
		}

		if err := platform.Audit(tx, actor, reqID, "Approve", "plan", planID, "Succeeded", map[string]any{
			"plan_id":          planID,
			"plan_version":     r.Version,
			"incident_id":      incidentID,
			"incident_version": incidentVersion + 1,
			"session_id":       sessionID,
			"execution_id":     execID,
			"node_id":          nodeID,
		}); err != nil {
			return err
		}

		receipt = openapi.ApprovalReceipt{
			PlanId:         planID,
			Version:        r.Version,
			ExecutionId:    execID,
			Status:         string(openapi.PlanApproved),
			Phase:          string(openapi.QUEUED),
			IncidentStatus: string(openapi.EXECUTING),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return receipt, nil
}

func (s *Service) Reject(ctx context.Context, actor string, r openapi.RejectPlanRequest) (any, error) {
	planID := strings.TrimSpace(r.PlanId)
	reqID := strings.TrimSpace(r.RequestId)
	rawConstraint := strings.TrimSpace(r.Constraint)
	if planID == "" || reqID == "" || r.Version < 1 || rawConstraint == "" {
		return nil, platform.Bad("驳回请求参数不完整或约束说明为空")
	}

	// Load redaction policy outside transaction.
	pol, _ := s.Policy(ctx)
	cleanConstraint := strings.TrimSpace(pol.Clean(rawConstraint))
	if cleanConstraint == "" {
		return nil, platform.Bad("驳回约束说明不能为空")
	}

	digest := sha256.Sum256([]byte(rawConstraint))
	constraintHash := hex.EncodeToString(digest[:])
	var receipt openapi.RejectionReceipt
	err := s.Tx(ctx, func(tx *sql.Tx) error {
		if err := humanRequireRole(ctx, tx, actor, "当前角色无权驳回修复计划", "Admin", "Operator"); err != nil {
			return err
		}

		// Idempotent acceptance check first (after auth).
		var (
			existingPlanID     string
			existingIncidentID string
			existingVersion    int64
			existingConstraint sql.NullString
		)
		err := tx.QueryRowContext(ctx, `
			SELECT id, incident_id, version, reject_constraint
			FROM plans
			WHERE reject_request_id = ?
		`, reqID).Scan(&existingPlanID, &existingIncidentID, &existingVersion, &existingConstraint)
		if err == nil {
			var stored sql.NullString
			e := tx.QueryRowContext(ctx, "SELECT json_extract(detail_json,'$.constraint_hash') FROM audit_logs WHERE request_id=? AND action_type='Reject' AND target_id=? LIMIT 1", reqID, planID).Scan(&stored)
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			same := existingConstraint.Valid && existingConstraint.String == cleanConstraint
			if stored.Valid {
				same = stored.String == constraintHash
			}
			if existingPlanID != planID || existingVersion != r.Version || !same {
				return platform.Bad("重复的 request_id 不能用于不同的驳回参数")
			}
			receipt = openapi.RejectionReceipt{
				PlanId:     existingPlanID,
				Version:    existingVersion,
				IncidentId: existingIncidentID,
				Status:     string(openapi.PlanRejected),
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		var (
			incidentID     string
			sessionID      string
			planVersion    int64
			planStatus     string
			nodeID         string
			incidentStatus string
			sessIncidentID sql.NullString
			sessNodeID     sql.NullString
			sessStatus     string
		)
		err = tx.QueryRowContext(ctx, `
			SELECT p.incident_id, p.session_id, p.version, p.status,
			       i.node_id, i.status,
			       ds.incident_id, ds.node_id, ds.status
			FROM plans p
			JOIN incidents i ON i.id = p.incident_id
			JOIN diagnosis_sessions ds ON ds.id = p.session_id
			WHERE p.id = ?
		`, planID).Scan(
			&incidentID, &sessionID, &planVersion, &planStatus,
			&nodeID, &incidentStatus,
			&sessIncidentID, &sessNodeID, &sessStatus,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return platform.NotFound("修复计划不存在")
		}
		if err != nil {
			return err
		}

		if !sessIncidentID.Valid || sessIncidentID.String != incidentID || !sessNodeID.Valid || sessNodeID.String != nodeID {
			return platform.Bad("修复计划与来源诊断会话归属不一致")
		}
		if planVersion != r.Version || planStatus != string(openapi.PlanPending) {
			return platform.Bad("计划状态已过时，请刷新查看最新状态")
		}
		if incidentStatus != string(openapi.PENDING_APPROVAL) {
			return platform.Bad("故障事件当前状态不允许驳回计划")
		}
		if sessStatus != "WaitingApproval" {
			return platform.Bad("关联诊断会话未处于等待审批状态，无法重新规划")
		}

		now := platform.Now()

		res, err := tx.ExecContext(ctx, `
			UPDATE plans
			SET status = 'Rejected',
			    reviewed_by = ?,
			    reviewed_at = ?,
			    reject_request_id = ?,
			    reject_constraint = ?
			WHERE id = ? AND version = ? AND status = 'Pending'
		`, actor, now, reqID, cleanConstraint, planID, r.Version)
		if err != nil {
			return err
		}
		if affected, err := res.RowsAffected(); err != nil {
			return err
		} else if affected != 1 {
			return platform.Bad("计划状态已变更，请刷新查看最新状态")
		}

		// Preserve context_json and pending_tool_call_id while waking session to Queued and resetting turn_count.
		res, err = tx.ExecContext(ctx, `
			UPDATE diagnosis_sessions
			SET status = 'Queued',
			    constraints_text = ?,
			    turn_count = 0,
			    finished_at = NULL
			WHERE id = ? AND status = 'WaitingApproval'
		`, cleanConstraint, sessionID)
		if err != nil {
			return err
		}
		if affected, err := res.RowsAffected(); err != nil {
			return err
		} else if affected != 1 {
			return platform.Bad("关联诊断会话状态已变更，无法重新规划")
		}

		if err := platform.Enqueue(tx, "Replan", "replan:"+planID, map[string]any{
			"session_id": sessionID,
		}); err != nil {
			return err
		}

		if err := platform.Audit(tx, actor, reqID, "Reject", "plan", planID, "Succeeded", map[string]any{
			"plan_id":         planID,
			"plan_version":    r.Version,
			"incident_id":     incidentID,
			"session_id":      sessionID,
			"constraint":      cleanConstraint,
			"constraint_hash": constraintHash,
		}); err != nil {
			return err
		}

		receipt = openapi.RejectionReceipt{
			PlanId:     planID,
			Version:    r.Version,
			IncidentId: incidentID,
			Status:     string(openapi.PlanRejected),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return receipt, nil
}

func (s *Service) Resolve(ctx context.Context, actor string, r openapi.ResolveIncidentRequest) (any, error) {
	incidentID := strings.TrimSpace(r.IncidentId)
	reqID := strings.TrimSpace(r.RequestId)
	rawEvidence := strings.TrimSpace(r.Evidence)
	if incidentID == "" || reqID == "" || r.Version < 1 || rawEvidence == "" {
		return nil, platform.Bad("人工结案请求缺少必要参数或核查结论为空")
	}

	rawSteps, err := humanNormalizeSteps(r.RepairSteps)
	if err != nil {
		return nil, err
	}
	clientProbeID := humanDerefTrim(r.ProbeId)

	// Load redaction policy outside transaction.
	pol, _ := s.Policy(ctx)
	cleanEvidence := strings.TrimSpace(pol.Clean(rawEvidence))
	if cleanEvidence == "" {
		return nil, platform.Bad("人工核查结论不能为空")
	}
	cleanSteps, err := humanCleanSteps(pol, rawSteps)
	if err != nil {
		return nil, err
	}
	reqDigest := humanResolveDigest(incidentID, r.Version, rawEvidence, rawSteps, clientProbeID)

	var (
		receipt              openapi.ResolutionReceipt
		resolvedDone         bool
		needLiveProbe        bool
		probeManifestID      string
		probeManifestVersion int64
	)

	err = s.Tx(ctx, func(tx *sql.Tx) error {
		if err := humanRequireRole(ctx, tx, actor, "当前角色无权人工结案", "Admin", "Operator"); err != nil {
			return err
		}

		if existing, ok, err := humanCheckResolveIdempotency(ctx, tx, reqID, incidentID, r.Version, reqDigest, cleanEvidence, cleanSteps, clientProbeID); err != nil {
			return err
		} else if ok {
			receipt = existing
			resolvedDone = true
			return nil
		}

		inc, err := humanLoadResolveIncident(ctx, tx, incidentID, r.Version)
		if err != nil {
			return err
		}

		if inc.manifestID.Valid && inc.manifestID.String != "" && clientProbeID == "" {
			if inc.nodeRemovedAt.Valid {
				return platform.Bad("目标节点已移除，无法执行即时只读复检")
			}
			if inc.hostKeyMismatch != 0 {
				return platform.Bad("目标节点 SSH 主机指纹异常，无法执行即时只读复检")
			}
			if !inc.manifestVersion.Valid || inc.manifestVersion.Int64 < 1 {
				return platform.Bad("关联基线版本不可用，无法执行即时只读复检")
			}
			needLiveProbe = true
			probeManifestID = inc.manifestID.String
			probeManifestVersion = inc.manifestVersion.Int64
			return nil
		}

		resReceipt, err := humanCommitResolveTx(ctx, tx, actor, reqID, inc, r.Version, reqDigest, cleanEvidence, cleanSteps, clientProbeID)
		if err != nil {
			return err
		}
		receipt = resReceipt
		resolvedDone = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if resolvedDone || !needLiveProbe {
		return receipt, nil
	}

	// Execute live read-only probe strictly outside any DB transaction.
	report, err := s.Probe(ctx, probeManifestID, probeManifestVersion, "Manual")
	if err != nil {
		return nil, err
	}
	liveProbeID := strings.TrimSpace(report.ProbeId)
	if report.Status != "Succeeded" || liveProbeID == "" {
		return nil, platform.Bad("即时只读复检采集失败，无法确认恢复")
	}

	err = s.Tx(ctx, func(tx *sql.Tx) error {
		if err := humanRequireRole(ctx, tx, actor, "当前角色无权人工结案", "Admin", "Operator"); err != nil {
			return err
		}

		if existing, ok, err := humanCheckResolveIdempotency(ctx, tx, reqID, incidentID, r.Version, reqDigest, cleanEvidence, cleanSteps, clientProbeID); err != nil {
			return err
		} else if ok {
			receipt = existing
			return nil
		}

		inc, err := humanLoadResolveIncident(ctx, tx, incidentID, r.Version)
		if err != nil {
			return err
		}

		resReceipt, err := humanCommitResolveTx(ctx, tx, actor, reqID, inc, r.Version, reqDigest, cleanEvidence, cleanSteps, liveProbeID)
		if err != nil {
			return err
		}
		receipt = resReceipt
		return nil
	})
	if err != nil {
		return nil, err
	}
	return receipt, nil
}

type humanResolveIncidentInfo struct {
	id              string
	nodeID          string
	manifestID      sql.NullString
	ruleKey         sql.NullString
	status          string
	version         int64
	openedAt        int64
	lastSeenAt      sql.NullInt64
	nodeRemovedAt   sql.NullInt64
	hostKeyMismatch int64
	manifestVersion sql.NullInt64
}

func humanLoadResolveIncident(ctx context.Context, tx *sql.Tx, incidentID string, expectedVersion int64) (humanResolveIncidentInfo, error) {
	var (
		info           humanResolveIncidentInfo
		isolatedExecID sql.NullString
	)
	info.id = incidentID
	err := tx.QueryRowContext(ctx, `
		SELECT i.node_id, i.manifest_id, i.rule_key, i.status, i.version,
		       i.opened_at, i.last_seen_at,
		       n.removed_at, n.host_key_mismatch,
		       nr.isolated_execution_id,
		       m.current_version
		FROM incidents i
		JOIN nodes n ON n.id = i.node_id
		LEFT JOIN node_runtime nr ON nr.node_id = i.node_id
		LEFT JOIN manifests m ON m.id = i.manifest_id
		WHERE i.id = ?
	`, incidentID).Scan(
		&info.nodeID, &info.manifestID, &info.ruleKey, &info.status, &info.version,
		&info.openedAt, &info.lastSeenAt,
		&info.nodeRemovedAt, &info.hostKeyMismatch,
		&isolatedExecID,
		&info.manifestVersion,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return info, platform.NotFound("故障事件不存在")
	}
	if err != nil {
		return info, err
	}
	if info.version != expectedVersion {
		return info, platform.Bad("故障事件版本已过时，请刷新后重试")
	}
	if info.status != string(openapi.ESCALATED) {
		return info, platform.Bad("仅处于人工升级状态的故障事件支持人工结案")
	}
	if isolatedExecID.Valid && isolatedExecID.String != "" {
		return info, platform.Bad("目标节点仍处于隔离状态，请先由管理员完成隔离核查")
	}

	var blockingExecs int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(1)
		FROM executions e
		JOIN plans p ON p.id = e.plan_id
		WHERE p.incident_id = ?
		  AND e.phase IN ('Queued','PreChecking','Running','Verifying','TimeoutUncertain','ManualReview')
	`, incidentID).Scan(&blockingExecs); err != nil {
		return info, err
	}
	if blockingExecs > 0 {
		return info, platform.Bad("故障事件存在执行中或待隔离核查任务，拒绝人工结案")
	}
	return info, nil
}

func humanCommitResolveTx(
	ctx context.Context,
	tx *sql.Tx,
	actor string,
	reqID string,
	inc humanResolveIncidentInfo,
	reqVersion int64,
	reqDigest string,
	cleanEvidence string,
	cleanSteps []string,
	effectiveProbeID string,
) (openapi.ResolutionReceipt, error) {
	now := platform.Now()

	var adoptedProbeID sql.NullString
	if inc.manifestID.Valid && inc.manifestID.String != "" {
		if effectiveProbeID == "" {
			return openapi.ResolutionReceipt{}, platform.Bad("缺少有效的基线恢复快照，无法人工结案")
		}
		probe, err := humanLoadProbe(ctx, tx, effectiveProbeID)
		if err != nil {
			return openapi.ResolutionReceipt{}, err
		}
		if probe.nodeID != inc.nodeID || !probe.manifestID.Valid || probe.manifestID.String != inc.manifestID.String {
			return openapi.ResolutionReceipt{}, platform.Bad("探测快照与当前故障所属节点或基线不匹配")
		}
		if !probe.manifestVersion.Valid || !inc.manifestVersion.Valid || probe.manifestVersion.Int64 != inc.manifestVersion.Int64 {
			return openapi.ResolutionReceipt{}, platform.Bad("探测快照与当前基线版本不匹配")
		}
		if probe.status != "Succeeded" || !probe.isConverged.Valid {
			return openapi.ResolutionReceipt{}, platform.Bad("探测快照未完整成功，无法确认恢复")
		}
		if !humanProbeNotExpired(probe, now) {
			return openapi.ResolutionReceipt{}, platform.Bad("探测快照已过期，请重新探测后再结案")
		}
		probeObservedAt := probe.startedAt
		if probe.finishedAt.Valid {
			probeObservedAt = probe.finishedAt.Int64
		}
		if probeObservedAt < inc.openedAt || (inc.lastSeenAt.Valid && probeObservedAt < inc.lastSeenAt.Int64) {
			return openapi.ResolutionReceipt{}, platform.Bad("探测快照早于故障最近观测时间，无法确认已恢复")
		}
		if !humanProbeConverged(probe, inc.ruleKey.String) {
			return openapi.ResolutionReceipt{}, platform.Bad("探测快照显示目标尚未恢复期望状态，无法人工结案")
		}
		adoptedProbeID = sql.NullString{String: probe.id, Valid: true}
	} else if effectiveProbeID != "" {
		probe, err := humanLoadProbe(ctx, tx, effectiveProbeID)
		if err != nil {
			return openapi.ResolutionReceipt{}, err
		}
		if probe.nodeID != inc.nodeID || probe.status != "Succeeded" || !humanProbeNotExpired(probe, now) {
			return openapi.ResolutionReceipt{}, platform.Bad("指定的探测快照无效、已过期或与当前节点不匹配")
		}
		adoptedProbeID = sql.NullString{String: probe.id, Valid: true}
	}

	reviewID := platform.ID()
	newVersion := inc.version + 1

	var latestProbeParam any
	if adoptedProbeID.Valid {
		latestProbeParam = adoptedProbeID.String
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE incidents
		SET status = 'Resolved',
		    version = version + 1,
		    resolved_at = ?,
		    close_reason = 'ManualResolved',
		    latest_probe_id = COALESCE(?, latest_probe_id)
		WHERE id = ? AND version = ? AND status = 'Escalated'
	`, now, latestProbeParam, inc.id, inc.version)
	if err != nil {
		return openapi.ResolutionReceipt{}, err
	}
	if affected, err := res.RowsAffected(); err != nil {
		return openapi.ResolutionReceipt{}, err
	} else if affected != 1 {
		return openapi.ResolutionReceipt{}, platform.Bad("故障事件状态已变更，请刷新后重试")
	}

	receiptRec := humanResolveReceiptRecord{
		IncidentID:    inc.id,
		Version:       newVersion,
		Status:        string(openapi.RESOLVED),
		RequestDigest: reqDigest,
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO manual_reviews (
			id, incident_id, execution_id, request_id, request_incident_version,
			receipt_json, reviewer_id, remote_ended, probe_id, evidence, repair_steps_json, created_at
		) VALUES (?, ?, NULL, ?, ?, ?, ?, NULL, ?, ?, ?, ?)
	`,
		reviewID,
		inc.id,
		reqID,
		reqVersion,
		platform.JSON(receiptRec),
		actor,
		humanNullStringVal(adoptedProbeID),
		cleanEvidence,
		platform.JSON(cleanSteps),
		now,
	); err != nil {
		return openapi.ResolutionReceipt{}, err
	}

	if len(cleanSteps) > 0 {
		if err := platform.Enqueue(tx, "Distill", "manual:"+reviewID, map[string]any{
			"incident_id": inc.id,
			"steps":       cleanSteps,
		}); err != nil {
			return openapi.ResolutionReceipt{}, err
		}
	}

	detail := map[string]any{
		"incident_id":      inc.id,
		"previous_version": inc.version,
		"version":          newVersion,
		"review_id":        reviewID,
		"distill_enqueued": len(cleanSteps) > 0,
	}
	if adoptedProbeID.Valid {
		detail["probe_id"] = adoptedProbeID.String
	}
	if err := platform.Audit(tx, actor, reqID, "Resolve", "incident", inc.id, "Succeeded", detail); err != nil {
		return openapi.ResolutionReceipt{}, err
	}

	return openapi.ResolutionReceipt{
		IncidentId: inc.id,
		Version:    newVersion,
		Status:     string(openapi.RESOLVED),
	}, nil
}

func humanCheckResolveIdempotency(
	ctx context.Context,
	tx *sql.Tx,
	reqID string,
	incidentID string,
	reqVersion int64,
	reqDigest string,
	cleanEvidence string,
	cleanSteps []string,
	clientProbeID string,
) (openapi.ResolutionReceipt, bool, error) {
	var (
		existingIncidentID string
		existingExecID     sql.NullString
		existingReqVersion int64
		existingReceiptRaw string
		existingProbeID    sql.NullString
		existingEvidence   string
		existingStepsRaw   string
	)
	err := tx.QueryRowContext(ctx, `
		SELECT incident_id, execution_id, request_incident_version,
		       receipt_json, probe_id, evidence, repair_steps_json
		FROM manual_reviews
		WHERE request_id = ?
	`, reqID).Scan(
		&existingIncidentID, &existingExecID, &existingReqVersion,
		&existingReceiptRaw, &existingProbeID, &existingEvidence, &existingStepsRaw,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return openapi.ResolutionReceipt{}, false, nil
	}
	if err != nil {
		return openapi.ResolutionReceipt{}, false, err
	}

	if existingExecID.Valid {
		return openapi.ResolutionReceipt{}, false, platform.Bad("重复的 request_id 已被用于其他业务操作")
	}
	if existingIncidentID != incidentID || existingReqVersion != reqVersion {
		return openapi.ResolutionReceipt{}, false, platform.Bad("重复的 request_id 不能用于不同的故障或版本")
	}

	var stored humanResolveReceiptRecord
	_ = json.Unmarshal([]byte(existingReceiptRaw), &stored)

	if stored.RequestDigest != "" {
		if stored.RequestDigest != reqDigest {
			return openapi.ResolutionReceipt{}, false, platform.Bad("重复的 request_id 不能用于不同的结案参数")
		}
	} else {
		storedSteps := humanParseStringArray(existingStepsRaw)
		if existingEvidence != cleanEvidence || !humanStepsEqual(storedSteps, cleanSteps) || existingProbeID.String != clientProbeID {
			return openapi.ResolutionReceipt{}, false, platform.Bad("重复的 request_id 不能用于不同的结案参数")
		}
	}

	receipt := openapi.ResolutionReceipt{
		IncidentId: stored.IncidentID,
		Version:    stored.Version,
		Status:     stored.Status,
	}
	if receipt.IncidentId == "" {
		receipt.IncidentId = existingIncidentID
	}
	if receipt.Version < 1 {
		receipt.Version = existingReqVersion + 1
	}
	if receipt.Status == "" {
		receipt.Status = string(openapi.RESOLVED)
	}
	return receipt, true, nil
}

func humanRequireRole(ctx context.Context, tx *sql.Tx, actor string, deniedMsg string, allowedRoles ...string) error {
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return platform.Forbidden("未认证的操作人")
	}
	var role, status string
	err := tx.QueryRowContext(ctx, `SELECT role, status FROM users WHERE id = ?`, actor).Scan(&role, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return platform.Forbidden("操作人不存在或无权访问")
	}
	if err != nil {
		return err
	}
	if status != "Active" {
		return platform.Forbidden("当前账号已停用，无权执行操作")
	}
	for _, allowed := range allowedRoles {
		if role == allowed {
			return nil
		}
	}
	return platform.Forbidden(deniedMsg)
}

func humanLoadPlanActions(ctx context.Context, tx *sql.Tx, planID string) ([]humanPlanActionRow, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT seq_no, description, command, risk_level, review_evidence_json, preconditions_json
		FROM plan_actions
		WHERE plan_id = ?
		ORDER BY seq_no ASC
	`, planID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	actions := make([]humanPlanActionRow, 0)
	for rows.Next() {
		var row humanPlanActionRow
		if err := rows.Scan(
			&row.seqNo,
			&row.description,
			&row.command,
			&row.riskLevel,
			&row.reviewEvidenceJSON,
			&row.preconditionsJSON,
		); err != nil {
			return nil, err
		}
		actions = append(actions, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return actions, nil
}

func humanValidatePlanActions(actions []humanPlanActionRow) error {
	if len(actions) == 0 {
		return platform.Bad("修复计划缺少可执行动作")
	}
	for idx, a := range actions {
		if a.seqNo != int64(idx+1) {
			return platform.Bad("修复计划动作序号不完整")
		}
		if strings.TrimSpace(a.description) == "" || strings.TrimSpace(a.command) == "" {
			return platform.Bad("修复计划包含空动作描述或空命令")
		}
		if a.riskLevel != "READ_ONLY" && a.riskLevel != "MUTATING" {
			return platform.Bad("修复计划包含无效的风险等级")
		}

		var ev humanStoredReviewEvidence
		if err := json.Unmarshal([]byte(a.reviewEvidenceJSON), &ev); err != nil {
			return platform.Bad("修复计划缺少合法的安全审查证据")
		}
		if ev.Allowed == nil || !*ev.Allowed || ev.ReviewLayer != "Static" || ev.Command != a.command {
			return platform.Bad("修复计划包含未通过安全审查的命令")
		}
		if ev.SecurityLevel != nil && *ev.SecurityLevel == "DESTRUCTIVE" {
			return platform.Bad("修复计划包含破坏性命令，禁止批准")
		}

		staticVerdict := security.Static(a.command)
		if !staticVerdict.Allowed {
			return platform.Bad("修复计划命令未通过静态安全审查，禁止批准")
		}

		var pre humanPreconditionDoc
		if err := json.Unmarshal([]byte(a.preconditionsJSON), &pre); err != nil {
			return platform.Bad("修复计划前提条件格式非法")
		}
		if preCmd := strings.TrimSpace(pre.Command); preCmd != "" {
			if !security.Static(preCmd).Allowed {
				return platform.Bad("修复计划前置检查命令未通过静态安全审查")
			}
		}
	}
	return nil
}

func humanLoadProbe(ctx context.Context, tx *sql.Tx, probeID string) (humanProbeRow, error) {
	var p humanProbeRow
	err := tx.QueryRowContext(ctx, `
		SELECT id, manifest_id, manifest_version, node_id, purpose,
		       status, is_converged, evidence_json, started_at, finished_at, valid_until
		FROM probe_runs
		WHERE id = ?
	`, probeID).Scan(
		&p.id, &p.manifestID, &p.manifestVersion, &p.nodeID, &p.purpose,
		&p.status, &p.isConverged, &p.evidenceJSON, &p.startedAt, &p.finishedAt, &p.validUntil,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return p, platform.Bad("指定的探测快照不存在")
	}
	return p, err
}

func humanProbeNotExpired(p humanProbeRow, now int64) bool {
	if p.validUntil.Valid {
		return p.validUntil.Int64 >= now
	}
	base := p.startedAt
	if p.finishedAt.Valid {
		base = p.finishedAt.Int64
	}
	return base+humanProbeTTLms >= now
}

func humanProbeConverged(p humanProbeRow, ruleKey string) bool {
	if p.status != "Succeeded" || !p.isConverged.Valid {
		return false
	}

	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(p.evidenceJSON), &doc); err != nil || doc == nil {
		return false
	}

	rawObs, hasObs := doc["observations"]
	if !hasObs {
		return false
	}

	var obs []humanProbeObs
	if err := json.Unmarshal(rawObs, &obs); err != nil || len(obs) == 0 {
		return false
	}

	ruleKey = strings.TrimSpace(ruleKey)
	if ruleKey != "" {

		for _, item := range obs {
			if item.RuleKey == ruleKey {
				return item.Drifted != nil && !*item.Drifted
			}
		}
		return false
	}

	if p.isConverged.Int64 != 1 {
		return false
	}
	for _, item := range obs {
		if item.Drifted == nil || *item.Drifted {
			return false
		}
	}
	return true
}

func humanNormalizeSteps(steps []string) ([]string, error) {
	normalized := make([]string, 0, len(steps))
	for _, step := range steps {
		trimmed := strings.TrimSpace(step)
		if trimmed == "" {
			return nil, platform.Bad("修复步骤不能包含空白项")
		}
		normalized = append(normalized, trimmed)
	}
	return normalized, nil
}

func humanCleanSteps(pol security.Policy, rawSteps []string) ([]string, error) {
	cleaned := make([]string, 0, len(rawSteps))
	for _, step := range rawSteps {
		s := strings.TrimSpace(pol.Clean(step))
		if s == "" {
			return nil, platform.Bad("修复步骤脱敏后不能为空")
		}
		cleaned = append(cleaned, s)
	}
	return cleaned, nil
}

func humanParseStringArray(raw string) []string {
	var parsed []string
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil || parsed == nil {
		return []string{}
	}
	return parsed
}

func humanStepsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func humanDerefTrim(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func humanNullStringVal(ns sql.NullString) any {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	return ns.String
}

func humanResolveDigest(incidentID string, version int64, rawEvidence string, rawSteps []string, clientProbeID string) string {
	payload := struct {
		Op          string   `json:"op"`
		IncidentID  string   `json:"incident_id"`
		Version     int64    `json:"version"`
		Evidence    string   `json:"evidence"`
		RepairSteps []string `json:"repair_steps"`
		ProbeID     string   `json:"probe_id"`
	}{
		Op:          "resolve",
		IncidentID:  incidentID,
		Version:     version,
		Evidence:    rawEvidence,
		RepairSteps: rawSteps,
		ProbeID:     clientProbeID,
	}
	sum := sha256.Sum256([]byte(platform.JSON(payload)))
	return hex.EncodeToString(sum[:])
}
