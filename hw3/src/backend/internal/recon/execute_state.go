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

const (
	defaultExecSSHTimeoutSec = 30
	defaultExecMaxBytes      = 65536
	execPersistTimeout       = 15 * time.Second
)

var (
	errExecFencingLost = errors.New("execution fencing lost")
	errExecEarlyDone   = errors.New("execution completed early")
)

type execSnapshot struct {
	ExecutionID       string
	PlanID            string
	ApprovalRequestID string
	IncidentID        string
	NodeID            string
	IncidentSource    string
	ManifestID        string
	ManifestVersion   int64
	RuleKey           string
	QueueDeadline     int64
	Actions           []execPlanAction
}

type execPlanAction struct {
	SeqNo             int64
	Description       string
	Command           string
	RiskLevel         string
	PreconditionsJSON string
}

type execPreconditionAudit struct {
	Command         string
	ReviewLayer     string
	SecurityLevel   string
	RejectionReason string
	Allowed         bool
}

func normalizeExecPolicy(p security.Policy) security.Policy {
	if p.TimeoutSec <= 0 {
		p.TimeoutSec = defaultExecSSHTimeoutSec
	}
	if p.MaxBytes <= 0 {
		p.MaxBytes = defaultExecMaxBytes
	}
	return p
}

func freshBackgroundCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), execPersistTimeout)
}

func nullableString(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func nullableInt64Positive(v int64) sql.NullInt64 {
	if v <= 0 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: v, Valid: true}
}

func cleanText(pol security.Policy, text string) string {
	if text == "" {
		return ""
	}
	return pol.Clean(text)
}

func combineSSHOutputAndErr(pol security.Policy, output string, err error) string {
	out := strings.TrimSpace(output)
	var errMsg string
	if err != nil {
		errMsg = strings.TrimSpace(err.Error())
	}
	switch {
	case out != "" && errMsg != "":
		return cleanText(pol, out+"\n[error] "+errMsg)
	case out != "":
		return cleanText(pol, out)
	case errMsg != "":
		return cleanText(pol, errMsg)
	default:
		return ""
	}
}

// parseStepPrecondition extracts an optional read-only precondition command from plan_actions.preconditions_json.
// Returns (command, hasPrecondition, error). Non-string command values or invalid JSON fail closed.
func parseStepPrecondition(raw string) (string, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return "", false, nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return "", false, fmt.Errorf("步骤前置条件 JSON 无效: %w", err)
	}
	if obj == nil {
		return "", false, nil
	}
	val, ok := obj["command"]
	if !ok || val == nil {
		return "", false, nil
	}
	cmd, ok := val.(string)
	if !ok {
		return "", false, errors.New("步骤前置条件 command 字段必须为字符串")
	}
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return "", false, nil
	}
	return cmd, true, nil
}

// evaluateSnapshotForRule validates that a probe report is a complete, valid snapshot for the target
// manifest version and node, and evaluates convergence specifically for the incident's associated rule.
func evaluateSnapshotForRule(
	report openapi.DryRunReport,
	manifestID string,
	manifestVersion int64,
	nodeID string,
	ruleKey string,
	now int64,
) (valid bool, found bool, converged bool) {
	if report.ProbeId == "" || report.Status != "Succeeded" {
		return false, false, false
	}
	if report.ManifestId != manifestID || report.Version != manifestVersion || report.NodeId != nodeID {
		return false, false, false
	}
	if report.IsConverged == nil {
		return false, false, false
	}
	if report.ValidUntil != nil && *report.ValidUntil < now {
		return false, false, false
	}
	if len(report.Observations) == 0 {
		return false, false, false
	}

	if ruleKey != "" {
		for _, obs := range report.Observations {
			if obs.RuleKey == ruleKey {
				return true, true, !obs.Drifted
			}
		}
		return true, false, false
	}

	allConverged := *report.IsConverged
	for _, obs := range report.Observations {
		if obs.Drifted {
			allConverged = false
			break
		}
	}
	return true, true, allConverged
}

func buildVerifiedSteps(actions []execPlanAction, pol security.Policy) []string {
	steps := make([]string, 0, len(actions))
	for _, act := range actions {
		desc := strings.TrimSpace(cleanText(pol, act.Description))
		cmd := strings.TrimSpace(cleanText(pol, act.Command))
		switch {
		case desc != "" && cmd != "":
			steps = append(steps, fmt.Sprintf("%s: %s", desc, cmd))
		case cmd != "":
			steps = append(steps, cmd)
		case desc != "":
			steps = append(steps, desc)
		}
	}
	return steps
}

func probeExistsTx(tx *sql.Tx, probeID string) bool {
	if probeID == "" {
		return false
	}
	var exists int
	err := tx.QueryRow(`SELECT 1 FROM probe_runs WHERE id = ?`, probeID).Scan(&exists)
	return err == nil && exists == 1
}

func loadPlanActionsTx(tx *sql.Tx, planID string) ([]execPlanAction, error) {
	rows, err := tx.Query(`
		SELECT seq_no, description, command, risk_level, preconditions_json
		FROM plan_actions
		WHERE plan_id = ?
		ORDER BY seq_no ASC`, planID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var actions []execPlanAction
	for rows.Next() {
		var a execPlanAction
		if err := rows.Scan(&a.SeqNo, &a.Description, &a.Command, &a.RiskLevel, &a.PreconditionsJSON); err != nil {
			return nil, err
		}
		actions = append(actions, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return actions, nil
}

func verifyNodeRuntimeFencingTx(
	tx *sql.Tx,
	nodeID string,
	taskID string,
	token int64,
	requireNotIsolated bool,
) (isolatedExecID string, ok bool, err error) {
	var (
		rtToken    int64
		ownerTask  sql.NullString
		isolatedID sql.NullString
	)
	err = tx.QueryRow(`
		SELECT fencing_token, owner_task_id, isolated_execution_id
		FROM node_runtime
		WHERE node_id = ? AND lease_until > ?`, nodeID, platform.Now()).Scan(&rtToken, &ownerTask, &isolatedID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false, err
	}
	if isolatedID.Valid {
		isolatedExecID = isolatedID.String
	}
	if rtToken != token || !ownerTask.Valid || ownerTask.String != taskID {
		return isolatedExecID, false, nil
	}
	if requireNotIsolated && isolatedExecID != "" {
		return isolatedExecID, false, nil
	}
	return isolatedExecID, true, nil
}

func insertSkippedStepsTx(tx *sql.Tx, executionID, planID string, actions []execPlanAction, now int64) error {
	for _, act := range actions {
		if _, err := tx.Exec(`
			INSERT INTO action_results (execution_id, plan_id, seq_no, status, exit_code, redacted_output, intent_at, finished_at)
			VALUES (?, ?, ?, 'Skipped', NULL, NULL, NULL, ?)
			ON CONFLICT(execution_id, seq_no) DO NOTHING`,
			executionID, planID, act.SeqNo, now,
		); err != nil {
			return err
		}
	}
	return nil
}

func escalateIncidentTx(tx *sql.Tx, incidentID string, latestProbeID string) error {
	if latestProbeID != "" && probeExistsTx(tx, latestProbeID) {
		_, err := tx.Exec(`
			UPDATE incidents
			SET status = ?, version = version + 1, latest_probe_id = ?, resolved_at = NULL
			WHERE id = ? AND status = ?`,
			string(openapi.ESCALATED), latestProbeID, incidentID, string(openapi.EXECUTING),
		)
		return err
	}
	_, err := tx.Exec(`
		UPDATE incidents
		SET status = ?, version = version + 1, resolved_at = NULL
		WHERE id = ? AND status = ?`,
		string(openapi.ESCALATED), incidentID, string(openapi.EXECUTING),
	)
	return err
}

func auditPreconditionReviewTx(
	tx *sql.Tx,
	snap execSnapshot,
	token int64,
	seqNo int64,
	rev execPreconditionAudit,
	outcome string,
	extra map[string]any,
) error {
	detail := map[string]any{
		"incident_id":   snap.IncidentID,
		"plan_id":       snap.PlanID,
		"node_id":       snap.NodeID,
		"seq_no":        seqNo,
		"command":       rev.Command,
		"review_layer":  rev.ReviewLayer,
		"allowed":       rev.Allowed,
		"fencing_token": token,
	}
	if rev.SecurityLevel != "" {
		detail["security_level"] = rev.SecurityLevel
	}
	if rev.RejectionReason != "" {
		detail["rejection_reason"] = rev.RejectionReason
	}
	for k, v := range extra {
		detail[k] = v
	}
	return platform.Audit(tx, "", snap.ApprovalRequestID, "StepPreconditionReview", "execution", snap.ExecutionID, outcome, detail)
}

// beginExecutionTx validates fencing, idempotency, queue deadline, node/manifest state, and static
// command safety, then atomically transitions execution from Queued to PreChecking (or PreCheckAborted).
func (s *Service) beginExecutionTx(
	ctx context.Context,
	taskID string,
	executionID string,
	token int64,
	pol security.Policy,
) (execSnapshot, bool, error) {
	var (
		snap    execSnapshot
		proceed bool
	)

	pctx, cancel := freshBackgroundCtx()
	defer cancel()

	err := s.Tx(pctx, func(tx *sql.Tx) error {
		now := platform.Now()

		var (
			planID        string
			approvalReqID string
			phase         string
			execToken     sql.NullInt64
			queueDeadline int64
		)
		err := tx.QueryRow(`
			SELECT plan_id, approval_request_id, phase, fencing_token, queue_deadline
			FROM executions
			WHERE id = ?`, executionID).Scan(&planID, &approvalReqID, &phase, &execToken, &queueDeadline)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return platform.NotFound("执行记录不存在")
			}
			return err
		}

		// Never replay non-Queued executions or mismatched fencing tokens.
		if phase != string(openapi.QUEUED) {
			return errExecEarlyDone
		}
		if !execToken.Valid || execToken.Int64 != token {
			return errExecFencingLost
		}

		var (
			incidentID string
			planStatus string
		)
		if err := tx.QueryRow(`
			SELECT incident_id, status
			FROM plans
			WHERE id = ?`, planID).Scan(&incidentID, &planStatus); err != nil {
			return err
		}

		var (
			nodeID         string
			incidentSource string
			manifestID     sql.NullString
			ruleKey        sql.NullString
			incidentStatus string
		)
		if err := tx.QueryRow(`
			SELECT node_id, source, manifest_id, rule_key, status
			FROM incidents
			WHERE id = ?`, incidentID).Scan(&nodeID, &incidentSource, &manifestID, &ruleKey, &incidentStatus); err != nil {
			return err
		}

		snap = execSnapshot{
			ExecutionID:       executionID,
			PlanID:            planID,
			ApprovalRequestID: approvalReqID,
			IncidentID:        incidentID,
			NodeID:            nodeID,
			IncidentSource:    incidentSource,
			ManifestID:        manifestID.String,
			RuleKey:           ruleKey.String,
			QueueDeadline:     queueDeadline,
		}

		// Verify node_runtime fencing ownership first (before checking isolation).
		isolatedExecID, owned, err := verifyNodeRuntimeFencingTx(tx, nodeID, taskID, token, false)
		if err != nil {
			return err
		}
		if !owned {
			return errExecFencingLost
		}

		abortQueued := func(reason string, escalateIncident bool, detail map[string]any) error {
			res, err := tx.Exec(`
				UPDATE executions
				SET phase = ?, abort_reason = ?, finished_at = ?
				WHERE id = ? AND phase = ? AND fencing_token = ?`,
				string(openapi.PRE_CHECK_ABORTED), cleanText(pol, reason), now,
				executionID, string(openapi.QUEUED), token,
			)
			if err != nil {
				return err
			}
			affected, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if affected != 1 {
				return errExecFencingLost
			}
			if escalateIncident {
				if err := escalateIncidentTx(tx, incidentID, ""); err != nil {
					return err
				}
			}
			auditDetail := map[string]any{
				"incident_id":   incidentID,
				"plan_id":       planID,
				"node_id":       nodeID,
				"phase":         string(openapi.PRE_CHECK_ABORTED),
				"abort_reason":  cleanText(pol, reason),
				"fencing_token": token,
			}
			for k, v := range detail {
				auditDetail[k] = v
			}
			if err := platform.Audit(tx, "", approvalReqID, "PreCheckAborted", "execution", executionID, "Aborted", auditDetail); err != nil {
				return err
			}
			return nil
		}

		if isolatedExecID != "" {
			if isolatedExecID == executionID {
				return errExecEarlyDone
			}
			return abortQueued("NodeIsolated", incidentStatus == string(openapi.EXECUTING), map[string]any{
				"isolated_execution_id": isolatedExecID,
			})
		}

		// Refuse to replay if any action_results rows already exist for this execution.
		var existingResults int
		if err := tx.QueryRow(`SELECT COUNT(1) FROM action_results WHERE execution_id = ?`, executionID).Scan(&existingResults); err != nil {
			return err
		}
		if existingResults > 0 {
			return abortQueued("DuplicateExecutionBlocked", incidentStatus == string(openapi.EXECUTING), map[string]any{
				"existing_results": existingResults,
			})
		}

		if incidentStatus != string(openapi.EXECUTING) {
			return abortQueued("IncidentNotExecuting", false, map[string]any{
				"incident_status": incidentStatus,
			})
		}

		if planStatus != string(openapi.PlanApproved) {
			return abortQueued("PlanNotApproved", true, map[string]any{
				"plan_status": planStatus,
			})
		}

		if ctx.Err() != nil {
			reason := "ContextCanceled"
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				reason = "ContextDeadlineExceeded"
			}
			return abortQueued(reason, true, map[string]any{
				"error": cleanText(pol, ctx.Err().Error()),
			})
		}

		if now > queueDeadline {
			return abortQueued("QueueExpired", true, map[string]any{
				"queue_deadline": queueDeadline,
				"now":            now,
			})
		}

		var (
			removedAt       sql.NullInt64
			hostKeyMismatch int
		)
		if err := tx.QueryRow(`
			SELECT removed_at, host_key_mismatch
			FROM nodes
			WHERE id = ?`, nodeID).Scan(&removedAt, &hostKeyMismatch); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return abortQueued("NodeNotFound", true, nil)
			}
			return err
		}
		if removedAt.Valid {
			return abortQueued("NodeRemoved", true, nil)
		}
		if hostKeyMismatch != 0 {
			return abortQueued("HostKeyMismatch", true, nil)
		}

		if snap.ManifestID != "" {
			var (
				mNodeID  string
				mStatus  string
				mVersion int64
			)
			err := tx.QueryRow(`
				SELECT node_id, status, current_version
				FROM manifests
				WHERE id = ?`, snap.ManifestID).Scan(&mNodeID, &mStatus, &mVersion)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return abortQueued("ManifestNotFound", true, map[string]any{"manifest_id": snap.ManifestID})
				}
				return err
			}
			if mNodeID != nodeID || mStatus != "Active" {
				return abortQueued("ManifestNotActive", true, map[string]any{
					"manifest_id":     snap.ManifestID,
					"manifest_status": mStatus,
				})
			}
			snap.ManifestVersion = mVersion
		}

		actions, err := loadPlanActionsTx(tx, planID)
		if err != nil {
			return err
		}
		if len(actions) == 0 {
			return abortQueued("EmptyPlan", true, nil)
		}

		// Defense-in-depth: static safety gate on every plan command before any remote action.
		for _, act := range actions {
			if strings.TrimSpace(act.Command) == "" {
				return abortQueued("EmptyActionCommand", true, map[string]any{"seq_no": act.SeqNo})
			}
			if act.RiskLevel != "READ_ONLY" && act.RiskLevel != "MUTATING" {
				return abortQueued("InvalidActionRiskLevel", true, map[string]any{
					"seq_no":     act.SeqNo,
					"risk_level": act.RiskLevel,
				})
			}
			rev := security.Static(act.Command)
			if !rev.Allowed {
				return abortQueued("StaticSafetyBlocked", true, map[string]any{
					"seq_no":           act.SeqNo,
					"command":          cleanText(pol, act.Command),
					"review_layer":     rev.ReviewLayer,
					"security_level":   rev.GetSecurityLevel(),
					"rejection_reason": cleanText(pol, rev.GetRejectionReason()),
				})
			}
		}

		snap.Actions = actions

		res, err := tx.Exec(`
			UPDATE executions
			SET phase = ?
			WHERE id = ? AND phase = ? AND fencing_token = ?`,
			string(openapi.PRE_CHECKING), executionID, string(openapi.QUEUED), token,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return errExecFencingLost
		}

		if err := platform.Audit(tx, "", approvalReqID, "ExecutionStarted", "execution", executionID, "PreChecking", map[string]any{
			"incident_id":   incidentID,
			"plan_id":       planID,
			"node_id":       nodeID,
			"manifest_id":   snap.ManifestID,
			"rule_key":      snap.RuleKey,
			"steps_count":   len(actions),
			"fencing_token": token,
		}); err != nil {
			return err
		}

		proceed = true
		return nil
	})
	if err != nil {
		if errors.Is(err, errExecEarlyDone) || errors.Is(err, errExecFencingLost) {
			return snap, false, nil
		}
		return snap, false, err
	}
	return snap, proceed, nil
}

func (s *Service) abortPrecheckTx(
	taskID string,
	snap execSnapshot,
	token int64,
	pol security.Policy,
	probeID string,
	updateLatestProbe bool,
	reason string,
	extra map[string]any,
) error {
	pctx, cancel := freshBackgroundCtx()
	defer cancel()

	err := s.Tx(pctx, func(tx *sql.Tx) error {
		now := platform.Now()
		_, owned, err := verifyNodeRuntimeFencingTx(tx, snap.NodeID, taskID, token, false)
		if err != nil {
			return err
		}
		if !owned {
			return errExecFencingLost
		}

		var validProbeID string
		if probeID != "" && probeExistsTx(tx, probeID) {
			validProbeID = probeID
		}

		res, err := tx.Exec(`
			UPDATE executions
			SET phase = ?, precheck_probe_id = COALESCE(?, precheck_probe_id), abort_reason = ?, finished_at = ?
			WHERE id = ? AND phase = ? AND fencing_token = ?`,
			string(openapi.PRE_CHECK_ABORTED), nullableString(validProbeID), cleanText(pol, reason), now,
			snap.ExecutionID, string(openapi.PRE_CHECKING), token,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return errExecFencingLost
		}
		if err := insertSkippedStepsTx(tx, snap.ExecutionID, snap.PlanID, snap.Actions, now); err != nil {
			return err
		}

		latest := ""
		if updateLatestProbe {
			latest = validProbeID
		}
		if err := escalateIncidentTx(tx, snap.IncidentID, latest); err != nil {
			return err
		}

		detail := map[string]any{
			"incident_id":   snap.IncidentID,
			"plan_id":       snap.PlanID,
			"node_id":       snap.NodeID,
			"phase":         string(openapi.PRE_CHECK_ABORTED),
			"abort_reason":  cleanText(pol, reason),
			"fencing_token": token,
		}
		if validProbeID != "" {
			detail["probe_id"] = validProbeID
		}
		for k, v := range extra {
			detail[k] = v
		}
		return platform.Audit(tx, "", snap.ApprovalRequestID, "PreCheckAborted", "execution", snap.ExecutionID, "Aborted", detail)
	})
	if errors.Is(err, errExecFencingLost) {
		return nil
	}
	return err
}

func (s *Service) completePrecheckSelfHealedTx(
	taskID string,
	snap execSnapshot,
	token int64,
	probeID string,
) error {
	pctx, cancel := freshBackgroundCtx()
	defer cancel()

	err := s.Tx(pctx, func(tx *sql.Tx) error {
		now := platform.Now()
		_, owned, err := verifyNodeRuntimeFencingTx(tx, snap.NodeID, taskID, token, true)
		if err != nil {
			return err
		}
		if !owned {
			return errExecFencingLost
		}

		if !probeExistsTx(tx, probeID) {
			return errors.New("预检探测快照不存在")
		}

		res, err := tx.Exec(`
			UPDATE executions
			SET phase = ?, precheck_probe_id = ?, abort_reason = 'SelfHealed', finished_at = ?
			WHERE id = ? AND phase = ? AND fencing_token = ?`,
			string(openapi.PRE_CHECK_ABORTED), probeID, now,
			snap.ExecutionID, string(openapi.PRE_CHECKING), token,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return errExecFencingLost
		}
		if err := insertSkippedStepsTx(tx, snap.ExecutionID, snap.PlanID, snap.Actions, now); err != nil {
			return err
		}

		// Close incident as Resolved without distillation (self-healed prior to remediation).
		if _, err := tx.Exec(`
			UPDATE incidents
			SET status = ?, version = version + 1, latest_probe_id = ?, resolved_at = ?, close_reason = ?
			WHERE id = ? AND status = ?`,
			string(openapi.RESOLVED), probeID, now, "执行前预检确认目标状态已自行恢复",
			snap.IncidentID, string(openapi.EXECUTING),
		); err != nil {
			return err
		}

		return platform.Audit(tx, "", snap.ApprovalRequestID, "PreCheckSelfHealed", "execution", snap.ExecutionID, "Resolved", map[string]any{
			"incident_id":   snap.IncidentID,
			"plan_id":       snap.PlanID,
			"node_id":       snap.NodeID,
			"probe_id":      probeID,
			"rule_key":      snap.RuleKey,
			"abort_reason":  "SelfHealed",
			"fencing_token": token,
		})
	})
	if errors.Is(err, errExecFencingLost) {
		return nil
	}
	return err
}

func (s *Service) transitionPrecheckToRunningTx(
	ctx context.Context,
	taskID string,
	snap execSnapshot,
	token int64,
	pol security.Policy,
	precheckProbeID string,
) (bool, error) {
	var entered bool

	err := s.Tx(ctx, func(tx *sql.Tx) error {
		now := platform.Now()

		_, owned, err := verifyNodeRuntimeFencingTx(tx, snap.NodeID, taskID, token, true)
		if err != nil {
			return err
		}
		if !owned {
			return errExecFencingLost
		}

		var (
			removedAt       sql.NullInt64
			hostKeyMismatch int
		)
		if err := tx.QueryRow(`SELECT removed_at, host_key_mismatch FROM nodes WHERE id = ?`, snap.NodeID).Scan(&removedAt, &hostKeyMismatch); err != nil {
			return err
		}

		var incidentStatus string
		if err := tx.QueryRow(`SELECT status FROM incidents WHERE id = ?`, snap.IncidentID).Scan(&incidentStatus); err != nil {
			return err
		}

		var validProbeID string
		if precheckProbeID != "" && probeExistsTx(tx, precheckProbeID) {
			validProbeID = precheckProbeID
		}

		if removedAt.Valid || hostKeyMismatch != 0 || incidentStatus != string(openapi.EXECUTING) {
			reason := "IncidentNotExecuting"
			escalate := false
			if removedAt.Valid {
				reason = "NodeRemoved"
				escalate = incidentStatus == string(openapi.EXECUTING)
			} else if hostKeyMismatch != 0 {
				reason = "HostKeyMismatch"
				escalate = incidentStatus == string(openapi.EXECUTING)
			}
			res, err := tx.Exec(`
				UPDATE executions
				SET phase = ?, precheck_probe_id = COALESCE(?, precheck_probe_id), abort_reason = ?, finished_at = ?
				WHERE id = ? AND phase = ? AND fencing_token = ?`,
				string(openapi.PRE_CHECK_ABORTED), nullableString(validProbeID), cleanText(pol, reason), now,
				snap.ExecutionID, string(openapi.PRE_CHECKING), token,
			)
			if err != nil {
				return err
			}
			if affected, err := res.RowsAffected(); err != nil || affected != 1 {
				if err != nil {
					return err
				}
				return errExecFencingLost
			}
			if escalate {
				if err := escalateIncidentTx(tx, snap.IncidentID, validProbeID); err != nil {
					return err
				}
			}
			return platform.Audit(tx, "", snap.ApprovalRequestID, "PreCheckAborted", "execution", snap.ExecutionID, "Aborted", map[string]any{
				"incident_id":   snap.IncidentID,
				"plan_id":       snap.PlanID,
				"node_id":       snap.NodeID,
				"abort_reason":  reason,
				"fencing_token": token,
			})
		}

		res, err := tx.Exec(`
			UPDATE executions
			SET phase = ?, precheck_probe_id = COALESCE(?, precheck_probe_id)
			WHERE id = ? AND phase = ? AND fencing_token = ?`,
			string(openapi.RUNNING), nullableString(validProbeID),
			snap.ExecutionID, string(openapi.PRE_CHECKING), token,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return errExecFencingLost
		}

		if validProbeID != "" {
			if _, err := tx.Exec(`
				UPDATE incidents
				SET latest_probe_id = ?
				WHERE id = ? AND status = ?`,
				validProbeID, snap.IncidentID, string(openapi.EXECUTING),
			); err != nil {
				return err
			}
		}

		if err := platform.Audit(tx, "", snap.ApprovalRequestID, "ExecutionRunning", "execution", snap.ExecutionID, "Running", map[string]any{
			"incident_id":       snap.IncidentID,
			"plan_id":           snap.PlanID,
			"node_id":           snap.NodeID,
			"precheck_probe_id": validProbeID,
			"fencing_token":     token,
		}); err != nil {
			return err
		}

		entered = true
		return nil
	})
	if err != nil {
		if errors.Is(err, errExecFencingLost) {
			return false, nil
		}
		return false, err
	}
	return entered, nil
}

func (s *Service) abortRunningBeforeDispatchTx(
	taskID string,
	snap execSnapshot,
	token int64,
	pol security.Policy,
	stepIndex int,
	reason string,
	stepOutput string,
	preAudit *execPreconditionAudit,
	extra map[string]any,
) error {
	pctx, cancel := freshBackgroundCtx()
	defer cancel()

	err := s.Tx(pctx, func(tx *sql.Tx) error {
		now := platform.Now()
		_, owned, err := verifyNodeRuntimeFencingTx(tx, snap.NodeID, taskID, token, false)
		if err != nil {
			return err
		}
		if !owned {
			return errExecFencingLost
		}

		var seqNo int64
		if stepIndex >= 0 && stepIndex < len(snap.Actions) {
			seqNo = snap.Actions[stepIndex].SeqNo
		}

		res, err := tx.Exec(`
			UPDATE executions
			SET phase = ?, current_seq_no = COALESCE(?, current_seq_no), abort_reason = ?, finished_at = ?
			WHERE id = ? AND phase = ? AND fencing_token = ?`,
			string(openapi.EXECUTION_ABORTED), nullableInt64Positive(seqNo), cleanText(pol, reason), now,
			snap.ExecutionID, string(openapi.RUNNING), token,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return errExecFencingLost
		}

		if stepIndex >= 0 && stepIndex < len(snap.Actions) {
			act := snap.Actions[stepIndex]
			cleanedOut := cleanText(pol, stepOutput)
			if _, err := tx.Exec(`
				INSERT INTO action_results (execution_id, plan_id, seq_no, status, exit_code, redacted_output, intent_at, finished_at)
				VALUES (?, ?, ?, 'Skipped', NULL, ?, NULL, ?)
				ON CONFLICT(execution_id, seq_no) DO UPDATE SET
					status = 'Skipped',
					exit_code = NULL,
					redacted_output = COALESCE(excluded.redacted_output, action_results.redacted_output),
					finished_at = excluded.finished_at
				WHERE action_results.status = 'DispatchIntent'`,
				snap.ExecutionID, snap.PlanID, act.SeqNo, nullableString(cleanedOut), now,
			); err != nil {
				return err
			}
			if stepIndex+1 < len(snap.Actions) {
				if err := insertSkippedStepsTx(tx, snap.ExecutionID, snap.PlanID, snap.Actions[stepIndex+1:], now); err != nil {
					return err
				}
			}
		}

		if err := escalateIncidentTx(tx, snap.IncidentID, ""); err != nil {
			return err
		}

		if preAudit != nil {
			outcome := "Denied"
			if preAudit.Allowed {
				outcome = "Allowed"
			}
			if err := auditPreconditionReviewTx(tx, snap, token, seqNo, *preAudit, outcome, nil); err != nil {
				return err
			}
		}

		detail := map[string]any{
			"incident_id":   snap.IncidentID,
			"plan_id":       snap.PlanID,
			"node_id":       snap.NodeID,
			"phase":         string(openapi.EXECUTION_ABORTED),
			"abort_reason":  cleanText(pol, reason),
			"fencing_token": token,
		}
		if seqNo > 0 {
			detail["seq_no"] = seqNo
		}
		for k, v := range extra {
			detail[k] = v
		}
		return platform.Audit(tx, "", snap.ApprovalRequestID, "ExecutionAborted", "execution", snap.ExecutionID, "Aborted", detail)
	})
	if errors.Is(err, errExecFencingLost) {
		return nil
	}
	return err
}

func (s *Service) commitDispatchIntentTx(
	ctx context.Context,
	taskID string,
	snap execSnapshot,
	token int64,
	pol security.Policy,
	stepIndex int,
	preAudit *execPreconditionAudit,
) (dispatched bool, aborted bool, err error) {
	act := snap.Actions[stepIndex]

	err = s.Tx(ctx, func(tx *sql.Tx) error {
		now := platform.Now()

		_, owned, err := verifyNodeRuntimeFencingTx(tx, snap.NodeID, taskID, token, true)
		if err != nil {
			return err
		}
		if !owned {
			return errExecFencingLost
		}

		var (
			removedAt       sql.NullInt64
			hostKeyMismatch int
		)
		if err := tx.QueryRow(`SELECT removed_at, host_key_mismatch FROM nodes WHERE id = ?`, snap.NodeID).Scan(&removedAt, &hostKeyMismatch); err != nil {
			return err
		}

		var incidentStatus string
		if err := tx.QueryRow(`SELECT status FROM incidents WHERE id = ?`, snap.IncidentID).Scan(&incidentStatus); err != nil {
			return err
		}

		if removedAt.Valid || hostKeyMismatch != 0 || incidentStatus != string(openapi.EXECUTING) {
			reason := "IncidentNotExecuting"
			escalate := false
			if removedAt.Valid {
				reason = "NodeRemoved"
				escalate = incidentStatus == string(openapi.EXECUTING)
			} else if hostKeyMismatch != 0 {
				reason = "HostKeyMismatch"
				escalate = incidentStatus == string(openapi.EXECUTING)
			}
			res, err := tx.Exec(`
				UPDATE executions
				SET phase = ?, current_seq_no = ?, abort_reason = ?, finished_at = ?
				WHERE id = ? AND phase = ? AND fencing_token = ?`,
				string(openapi.EXECUTION_ABORTED), act.SeqNo, reason, now,
				snap.ExecutionID, string(openapi.RUNNING), token,
			)
			if err != nil {
				return err
			}
			if affected, err := res.RowsAffected(); err != nil || affected != 1 {
				if err != nil {
					return err
				}
				return errExecFencingLost
			}
			if err := insertSkippedStepsTx(tx, snap.ExecutionID, snap.PlanID, snap.Actions[stepIndex:], now); err != nil {
				return err
			}
			if escalate {
				if err := escalateIncidentTx(tx, snap.IncidentID, ""); err != nil {
					return err
				}
			}
			if err := platform.Audit(tx, "", snap.ApprovalRequestID, "ExecutionAborted", "execution", snap.ExecutionID, "Aborted", map[string]any{
				"incident_id":   snap.IncidentID,
				"plan_id":       snap.PlanID,
				"node_id":       snap.NodeID,
				"seq_no":        act.SeqNo,
				"abort_reason":  reason,
				"fencing_token": token,
			}); err != nil {
				return err
			}
			aborted = true
			return nil
		}

		res, err := tx.Exec(`
			UPDATE executions
			SET current_seq_no = ?
			WHERE id = ? AND phase = ? AND fencing_token = ?`,
			act.SeqNo, snap.ExecutionID, string(openapi.RUNNING), token,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return errExecFencingLost
		}

		// Commit DispatchIntent before issuing SSH.
		if _, err := tx.Exec(`
			INSERT INTO action_results (execution_id, plan_id, seq_no, status, exit_code, redacted_output, intent_at, finished_at)
			VALUES (?, ?, ?, 'DispatchIntent', NULL, NULL, ?, NULL)`,
			snap.ExecutionID, snap.PlanID, act.SeqNo, now,
		); err != nil {
			return err
		}

		if preAudit != nil {
			if err := auditPreconditionReviewTx(tx, snap, token, act.SeqNo, *preAudit, "Allowed", map[string]any{
				"precondition_passed": true,
			}); err != nil {
				return err
			}
		}

		if err := platform.Audit(tx, "", snap.ApprovalRequestID, "ActionDispatchIntent", "execution", snap.ExecutionID, "Dispatched", map[string]any{
			"incident_id":   snap.IncidentID,
			"plan_id":       snap.PlanID,
			"node_id":       snap.NodeID,
			"seq_no":        act.SeqNo,
			"command":       cleanText(pol, act.Command),
			"risk_level":    act.RiskLevel,
			"fencing_token": token,
		}); err != nil {
			return err
		}

		dispatched = true
		return nil
	})
	return dispatched, aborted, err
}

// recordUncertainTx transitions an execution with a dispatched, unconfirmed step into
// TimeoutUncertain -> ManualReview and persists node isolation using a fresh background context.
func (s *Service) recordUncertainTx(
	taskID string,
	snap execSnapshot,
	token int64,
	pol security.Policy,
	stepIndex int,
	abortReason string,
	isolationReason string,
	redactedOutput string,
	auditAction string,
	fencingLost bool,
	extra map[string]any,
) error {
	pctx, cancel := freshBackgroundCtx()
	defer cancel()

	act := snap.Actions[stepIndex]
	cleanedAbort := cleanText(pol, abortReason)
	cleanedIsolation := cleanText(pol, isolationReason)
	cleanedOut := cleanText(pol, redactedOutput)

	return s.Tx(pctx, func(tx *sql.Tx) error {
		now := platform.Now()

		var (
			phase     string
			execToken sql.NullInt64
		)
		if err := tx.QueryRow(`
			SELECT phase, fencing_token
			FROM executions
			WHERE id = ?`, snap.ExecutionID).Scan(&phase, &execToken); err != nil {
			return err
		}
		if phase != string(openapi.RUNNING) || !execToken.Valid || execToken.Int64 != token {
			// Already transitioned (e.g., by recovery or manual review); do not overwrite.
			return nil
		}

		if !fencingLost {
			_, owned, err := verifyNodeRuntimeFencingTx(tx, snap.NodeID, taskID, token, false)
			if err != nil {
				return err
			}
			if !owned {
				fencingLost = true
				auditAction = "ExecutionFencingLost"
				cleanedAbort = "FencingLost"
				cleanedIsolation = cleanText(pol, fmt.Sprintf("步骤 %d 已下发后节点执行权丢失，远端命令结果未知，需管理员人工核查", act.SeqNo))
			}
		}

		res, err := tx.Exec(`
			UPDATE executions
			SET phase = ?, current_seq_no = ?, abort_reason = ?, finished_at = NULL
			WHERE id = ? AND phase = ? AND fencing_token = ?`,
			string(openapi.TIMEOUT_UNCERTAIN), act.SeqNo, cleanedAbort,
			snap.ExecutionID, string(openapi.RUNNING), token,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return nil
		}

		if _, err := tx.Exec(`
			UPDATE executions
			SET phase = ?
			WHERE id = ? AND phase = ? AND fencing_token = ?`,
			string(openapi.MANUAL_REVIEW), snap.ExecutionID, string(openapi.TIMEOUT_UNCERTAIN), token,
		); err != nil {
			return err
		}

		if _, err := tx.Exec(`
			UPDATE action_results
			SET status = 'Uncertain', exit_code = NULL, redacted_output = ?, finished_at = NULL
			WHERE execution_id = ? AND seq_no = ? AND status = 'DispatchIntent'`,
			nullableString(cleanedOut), snap.ExecutionID, act.SeqNo,
		); err != nil {
			return err
		}

		if stepIndex+1 < len(snap.Actions) {
			if err := insertSkippedStepsTx(tx, snap.ExecutionID, snap.PlanID, snap.Actions[stepIndex+1:], now); err != nil {
				return err
			}
		}

		// Persist durable node isolation without clobbering another execution's active isolation.
		if _, err := tx.Exec(`
			UPDATE node_runtime
			SET isolated_execution_id = ?, isolation_reason = ?, updated_at = ?
			WHERE node_id = ? AND (isolated_execution_id IS NULL OR isolated_execution_id = ?)`,
			snap.ExecutionID, cleanedIsolation, now, snap.NodeID, snap.ExecutionID,
		); err != nil {
			return err
		}

		if err := escalateIncidentTx(tx, snap.IncidentID, ""); err != nil {
			return err
		}

		detail := map[string]any{
			"incident_id":      snap.IncidentID,
			"plan_id":          snap.PlanID,
			"node_id":          snap.NodeID,
			"seq_no":           act.SeqNo,
			"command":          cleanText(pol, act.Command),
			"phase":            string(openapi.MANUAL_REVIEW),
			"abort_reason":     cleanedAbort,
			"isolation_reason": cleanedIsolation,
			"fencing_lost":     fencingLost,
			"fencing_token":    token,
		}
		for k, v := range extra {
			detail[k] = v
		}
		if err := platform.Audit(tx, "", snap.ApprovalRequestID, auditAction, "execution", snap.ExecutionID, "Uncertain", detail); err != nil {
			return err
		}

		return platform.Audit(tx, "", snap.ApprovalRequestID, "NodeIsolated", "node", snap.NodeID, "Isolated", map[string]any{
			"execution_id":     snap.ExecutionID,
			"incident_id":      snap.IncidentID,
			"plan_id":          snap.PlanID,
			"seq_no":           act.SeqNo,
			"phase":            string(openapi.MANUAL_REVIEW),
			"isolation_reason": cleanedIsolation,
			"fencing_token":    token,
		})
	})
}

func (s *Service) recordActionSucceededTx(
	taskID string,
	snap execSnapshot,
	token int64,
	pol security.Policy,
	stepIndex int,
	output string,
) (fencingHeld bool, err error) {
	pctx, cancel := freshBackgroundCtx()
	defer cancel()

	act := snap.Actions[stepIndex]
	cleanedOut := cleanText(pol, output)

	err = s.Tx(pctx, func(tx *sql.Tx) error {
		now := platform.Now()

		_, owned, err := verifyNodeRuntimeFencingTx(tx, snap.NodeID, taskID, token, true)
		if err != nil {
			return err
		}
		if !owned {
			return errExecFencingLost
		}

		var phase string
		var execToken sql.NullInt64
		if err := tx.QueryRow(`SELECT phase, fencing_token FROM executions WHERE id = ?`, snap.ExecutionID).Scan(&phase, &execToken); err != nil {
			return err
		}
		if phase != string(openapi.RUNNING) || !execToken.Valid || execToken.Int64 != token {
			return errExecFencingLost
		}

		res, err := tx.Exec(`
			UPDATE action_results
			SET status = 'Succeeded', exit_code = 0, redacted_output = ?, finished_at = ?
			WHERE execution_id = ? AND seq_no = ? AND status = 'DispatchIntent'`,
			cleanedOut, now, snap.ExecutionID, act.SeqNo,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return errExecFencingLost
		}

		if err := platform.Audit(tx, "", snap.ApprovalRequestID, "ActionSucceeded", "execution", snap.ExecutionID, "Succeeded", map[string]any{
			"incident_id":   snap.IncidentID,
			"plan_id":       snap.PlanID,
			"node_id":       snap.NodeID,
			"seq_no":        act.SeqNo,
			"exit_code":     0,
			"fencing_token": token,
		}); err != nil {
			return err
		}

		fencingHeld = true
		return nil
	})
	if errors.Is(err, errExecFencingLost) {
		return false, nil
	}
	return fencingHeld, err
}

func (s *Service) recordPartialFailedTx(
	taskID string,
	snap execSnapshot,
	token int64,
	pol security.Policy,
	stepIndex int,
	exitCode int,
	output string,
) (fencingHeld bool, err error) {
	pctx, cancel := freshBackgroundCtx()
	defer cancel()

	act := snap.Actions[stepIndex]
	cleanedOut := cleanText(pol, output)
	abortReason := fmt.Sprintf("StepFailed:seq=%d,exit=%d", act.SeqNo, exitCode)

	err = s.Tx(pctx, func(tx *sql.Tx) error {
		now := platform.Now()

		_, owned, err := verifyNodeRuntimeFencingTx(tx, snap.NodeID, taskID, token, true)
		if err != nil {
			return err
		}
		if !owned {
			return errExecFencingLost
		}

		res, err := tx.Exec(`
			UPDATE executions
			SET phase = ?, current_seq_no = ?, abort_reason = ?, finished_at = ?
			WHERE id = ? AND phase = ? AND fencing_token = ?`,
			string(openapi.PARTIAL_FAILED), act.SeqNo, abortReason, now,
			snap.ExecutionID, string(openapi.RUNNING), token,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return errExecFencingLost
		}

		if _, err := tx.Exec(`
			UPDATE action_results
			SET status = 'Failed', exit_code = ?, redacted_output = ?, finished_at = ?
			WHERE execution_id = ? AND seq_no = ? AND status = 'DispatchIntent'`,
			exitCode, cleanedOut, now, snap.ExecutionID, act.SeqNo,
		); err != nil {
			return err
		}

		if stepIndex+1 < len(snap.Actions) {
			if err := insertSkippedStepsTx(tx, snap.ExecutionID, snap.PlanID, snap.Actions[stepIndex+1:], now); err != nil {
				return err
			}
		}

		if err := escalateIncidentTx(tx, snap.IncidentID, ""); err != nil {
			return err
		}

		if err := platform.Audit(tx, "", snap.ApprovalRequestID, "ExecutionPartialFailed", "execution", snap.ExecutionID, "Failed", map[string]any{
			"incident_id":   snap.IncidentID,
			"plan_id":       snap.PlanID,
			"node_id":       snap.NodeID,
			"seq_no":        act.SeqNo,
			"exit_code":     exitCode,
			"command":       cleanText(pol, act.Command),
			"skipped_count": len(snap.Actions) - stepIndex - 1,
			"phase":         string(openapi.PARTIAL_FAILED),
			"fencing_token": token,
		}); err != nil {
			return err
		}

		fencingHeld = true
		return nil
	})
	if errors.Is(err, errExecFencingLost) {
		return false, nil
	}
	return fencingHeld, err
}

func (s *Service) recordPreDispatchAbortTx(
	taskID string,
	snap execSnapshot,
	token int64,
	pol security.Policy,
	stepIndex int,
	abortReason string,
	sshErr error,
) (fencingHeld bool, err error) {
	pctx, cancel := freshBackgroundCtx()
	defer cancel()

	act := snap.Actions[stepIndex]
	cleanedReason := cleanText(pol, abortReason)
	cleanedErr := ""
	if sshErr != nil {
		cleanedErr = cleanText(pol, sshErr.Error())
	}

	err = s.Tx(pctx, func(tx *sql.Tx) error {
		now := platform.Now()

		_, owned, err := verifyNodeRuntimeFencingTx(tx, snap.NodeID, taskID, token, true)
		if err != nil {
			return err
		}
		if !owned {
			return errExecFencingLost
		}

		res, err := tx.Exec(`
			UPDATE executions
			SET phase = ?, current_seq_no = ?, abort_reason = ?, finished_at = ?
			WHERE id = ? AND phase = ? AND fencing_token = ?`,
			string(openapi.EXECUTION_ABORTED), act.SeqNo, cleanedReason, now,
			snap.ExecutionID, string(openapi.RUNNING), token,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return errExecFencingLost
		}

		if _, err := tx.Exec(`
			UPDATE action_results
			SET status = 'Skipped', exit_code = NULL, redacted_output = ?, finished_at = ?
			WHERE execution_id = ? AND seq_no = ? AND status = 'DispatchIntent'`,
			nullableString(cleanedErr), now, snap.ExecutionID, act.SeqNo,
		); err != nil {
			return err
		}

		if stepIndex+1 < len(snap.Actions) {
			if err := insertSkippedStepsTx(tx, snap.ExecutionID, snap.PlanID, snap.Actions[stepIndex+1:], now); err != nil {
				return err
			}
		}

		if err := escalateIncidentTx(tx, snap.IncidentID, ""); err != nil {
			return err
		}

		if err := platform.Audit(tx, "", snap.ApprovalRequestID, "ExecutionAborted", "execution", snap.ExecutionID, "Aborted", map[string]any{
			"incident_id":   snap.IncidentID,
			"plan_id":       snap.PlanID,
			"node_id":       snap.NodeID,
			"seq_no":        act.SeqNo,
			"command":       cleanText(pol, act.Command),
			"started":       false,
			"abort_reason":  cleanedReason,
			"error":         cleanedErr,
			"phase":         string(openapi.EXECUTION_ABORTED),
			"fencing_token": token,
		}); err != nil {
			return err
		}

		fencingHeld = true
		return nil
	})
	if errors.Is(err, errExecFencingLost) {
		return false, nil
	}
	return fencingHeld, err
}

func (s *Service) completeNoBaselineTx(
	taskID string,
	snap execSnapshot,
	token int64,
) error {
	pctx, cancel := freshBackgroundCtx()
	defer cancel()

	err := s.Tx(pctx, func(tx *sql.Tx) error {
		now := platform.Now()

		_, owned, err := verifyNodeRuntimeFencingTx(tx, snap.NodeID, taskID, token, true)
		if err != nil {
			return err
		}
		if !owned {
			return errExecFencingLost
		}

		res, err := tx.Exec(`
			UPDATE executions
			SET phase = ?, verify_probe_id = NULL, finished_at = ?
			WHERE id = ? AND phase = ? AND fencing_token = ?`,
			string(openapi.COMPLETED), now,
			snap.ExecutionID, string(openapi.RUNNING), token,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return errExecFencingLost
		}

		// Without a baseline manifest, do not close as Resolved or distill; escalate for manual resolution.
		if err := escalateIncidentTx(tx, snap.IncidentID, ""); err != nil {
			return err
		}

		return platform.Audit(tx, "", snap.ApprovalRequestID, "ExecutionCompletedNoBaseline", "execution", snap.ExecutionID, "Completed", map[string]any{
			"incident_id":     snap.IncidentID,
			"plan_id":         snap.PlanID,
			"node_id":         snap.NodeID,
			"steps_count":     len(snap.Actions),
			"phase":           string(openapi.COMPLETED),
			"incident_status": string(openapi.ESCALATED),
			"distill":         false,
			"fencing_token":   token,
		})
	})
	if errors.Is(err, errExecFencingLost) {
		return nil
	}
	return err
}

func (s *Service) beginVerificationTx(
	ctx context.Context,
	taskID string,
	snap *execSnapshot,
	token int64,
	pol security.Policy,
) (ready bool, err error) {
	err = s.Tx(ctx, func(tx *sql.Tx) error {
		now := platform.Now()

		_, owned, err := verifyNodeRuntimeFencingTx(tx, snap.NodeID, taskID, token, true)
		if err != nil {
			return err
		}
		if !owned {
			return errExecFencingLost
		}

		var (
			mNodeID  string
			mStatus  string
			mVersion int64
		)
		err = tx.QueryRow(`
			SELECT node_id, status, current_version
			FROM manifests
			WHERE id = ?`, snap.ManifestID).Scan(&mNodeID, &mStatus, &mVersion)
		if err != nil || mNodeID != snap.NodeID || mStatus != "Active" {
			reason := "ManifestNotActive"
			if errors.Is(err, sql.ErrNoRows) {
				reason = "ManifestNotFound"
			} else if err != nil {
				return err
			}
			res, uErr := tx.Exec(`
				UPDATE executions
				SET phase = ?, abort_reason = ?, finished_at = ?
				WHERE id = ? AND phase = ? AND fencing_token = ?`,
				string(openapi.VERIFICATION_UNCERTAIN), cleanText(pol, reason), now,
				snap.ExecutionID, string(openapi.RUNNING), token,
			)
			if uErr != nil {
				return uErr
			}
			if affected, aErr := res.RowsAffected(); aErr != nil || affected != 1 {
				if aErr != nil {
					return aErr
				}
				return errExecFencingLost
			}
			if err := escalateIncidentTx(tx, snap.IncidentID, ""); err != nil {
				return err
			}
			return platform.Audit(tx, "", snap.ApprovalRequestID, "VerificationUncertain", "execution", snap.ExecutionID, "Uncertain", map[string]any{
				"incident_id":     snap.IncidentID,
				"plan_id":         snap.PlanID,
				"node_id":         snap.NodeID,
				"manifest_id":     snap.ManifestID,
				"manifest_status": mStatus,
				"abort_reason":    reason,
				"fencing_token":   token,
			})
		}

		snap.ManifestVersion = mVersion

		res, err := tx.Exec(`
			UPDATE executions
			SET phase = ?
			WHERE id = ? AND phase = ? AND fencing_token = ?`,
			string(openapi.VERIFYING), snap.ExecutionID, string(openapi.RUNNING), token,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return errExecFencingLost
		}

		ready = true
		return nil
	})
	if errors.Is(err, errExecFencingLost) {
		return false, nil
	}
	return ready, err
}

func (s *Service) completeVerificationUncertainTx(
	taskID string,
	snap execSnapshot,
	token int64,
	pol security.Policy,
	probeID string,
	updateLatestProbe bool,
	reason string,
	extra map[string]any,
) error {
	pctx, cancel := freshBackgroundCtx()
	defer cancel()

	err := s.Tx(pctx, func(tx *sql.Tx) error {
		now := platform.Now()

		_, owned, err := verifyNodeRuntimeFencingTx(tx, snap.NodeID, taskID, token, true)
		if err != nil {
			return err
		}
		if !owned {
			return errExecFencingLost
		}

		var validProbeID string
		if probeID != "" && probeExistsTx(tx, probeID) {
			validProbeID = probeID
		}

		res, err := tx.Exec(`
			UPDATE executions
			SET phase = ?, verify_probe_id = COALESCE(?, verify_probe_id), abort_reason = ?, finished_at = ?
			WHERE id = ? AND phase IN (?, ?) AND fencing_token = ?`,
			string(openapi.VERIFICATION_UNCERTAIN), nullableString(validProbeID), cleanText(pol, reason), now,
			snap.ExecutionID, string(openapi.RUNNING), string(openapi.VERIFYING), token,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return errExecFencingLost
		}

		latest := ""
		if updateLatestProbe {
			latest = validProbeID
		}
		if err := escalateIncidentTx(tx, snap.IncidentID, latest); err != nil {
			return err
		}

		detail := map[string]any{
			"incident_id":   snap.IncidentID,
			"plan_id":       snap.PlanID,
			"node_id":       snap.NodeID,
			"phase":         string(openapi.VERIFICATION_UNCERTAIN),
			"abort_reason":  cleanText(pol, reason),
			"fencing_token": token,
		}
		if validProbeID != "" {
			detail["probe_id"] = validProbeID
		}
		for k, v := range extra {
			detail[k] = v
		}
		return platform.Audit(tx, "", snap.ApprovalRequestID, "VerificationUncertain", "execution", snap.ExecutionID, "Uncertain", detail)
	})
	if errors.Is(err, errExecFencingLost) {
		return nil
	}
	return err
}

func (s *Service) completeVerificationFailedTx(
	taskID string,
	snap execSnapshot,
	token int64,
	probeID string,
) error {
	pctx, cancel := freshBackgroundCtx()
	defer cancel()

	err := s.Tx(pctx, func(tx *sql.Tx) error {
		now := platform.Now()

		_, owned, err := verifyNodeRuntimeFencingTx(tx, snap.NodeID, taskID, token, true)
		if err != nil {
			return err
		}
		if !owned {
			return errExecFencingLost
		}

		if !probeExistsTx(tx, probeID) {
			return errors.New("复检探测快照不存在")
		}

		res, err := tx.Exec(`
			UPDATE executions
			SET phase = ?, verify_probe_id = ?, abort_reason = 'StillDrifted', finished_at = ?
			WHERE id = ? AND phase = ? AND fencing_token = ?`,
			string(openapi.VERIFICATION_FAILED), probeID, now,
			snap.ExecutionID, string(openapi.VERIFYING), token,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return errExecFencingLost
		}

		if err := escalateIncidentTx(tx, snap.IncidentID, probeID); err != nil {
			return err
		}

		return platform.Audit(tx, "", snap.ApprovalRequestID, "VerificationFailed", "execution", snap.ExecutionID, "Failed", map[string]any{
			"incident_id":   snap.IncidentID,
			"plan_id":       snap.PlanID,
			"node_id":       snap.NodeID,
			"probe_id":      probeID,
			"rule_key":      snap.RuleKey,
			"phase":         string(openapi.VERIFICATION_FAILED),
			"fencing_token": token,
		})
	})
	if errors.Is(err, errExecFencingLost) {
		return nil
	}
	return err
}

func (s *Service) completeVerificationConvergedTx(
	taskID string,
	snap execSnapshot,
	token int64,
	pol security.Policy,
	probeID string,
) error {
	pctx, cancel := freshBackgroundCtx()
	defer cancel()

	err := s.Tx(pctx, func(tx *sql.Tx) error {
		now := platform.Now()

		_, owned, err := verifyNodeRuntimeFencingTx(tx, snap.NodeID, taskID, token, true)
		if err != nil {
			return err
		}
		if !owned {
			return errExecFencingLost
		}

		if !probeExistsTx(tx, probeID) {
			return errors.New("复检探测快照不存在")
		}

		res, err := tx.Exec(`
			UPDATE executions
			SET phase = ?, verify_probe_id = ?, finished_at = ?
			WHERE id = ? AND phase = ? AND fencing_token = ?`,
			string(openapi.COMPLETED), probeID, now,
			snap.ExecutionID, string(openapi.VERIFYING), token,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return errExecFencingLost
		}

		incRes, err := tx.Exec(`
			UPDATE incidents
			SET status = ?, version = version + 1, latest_probe_id = ?, resolved_at = ?, close_reason = ?
			WHERE id = ? AND status = ?`,
			string(openapi.RESOLVED), probeID, now, "修复执行完成且基线复检已收敛",
			snap.IncidentID, string(openapi.EXECUTING),
		)
		if err != nil {
			return err
		}
		incAffected, err := incRes.RowsAffected()
		if err != nil {
			return err
		}

		distillEnqueued := false
		if incAffected == 1 {
			verifiedSteps := buildVerifiedSteps(snap.Actions, pol)
			if len(verifiedSteps) > 0 {
				if err := platform.Enqueue(tx, "Distill", "auto:"+snap.ExecutionID, map[string]any{
					"incident_id": snap.IncidentID,
					"steps":       verifiedSteps,
				}); err != nil {
					return err
				}
				distillEnqueued = true
			}
		}

		return platform.Audit(tx, "", snap.ApprovalRequestID, "ExecutionCompleted", "execution", snap.ExecutionID, "Succeeded", map[string]any{
			"incident_id":      snap.IncidentID,
			"plan_id":          snap.PlanID,
			"node_id":          snap.NodeID,
			"probe_id":         probeID,
			"rule_key":         snap.RuleKey,
			"steps_count":      len(snap.Actions),
			"phase":            string(openapi.COMPLETED),
			"incident_status":  string(openapi.RESOLVED),
			"distill_enqueued": distillEnqueued,
			"fencing_token":    token,
		})
	})
	if errors.Is(err, errExecFencingLost) {
		return nil
	}
	return err
}
