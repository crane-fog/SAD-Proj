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
)

type humanReviewReceiptRecord struct {
	ExecutionID     string                 `json:"execution_id"`
	IncidentID      string                 `json:"incident_id"`
	ReviewID        string                 `json:"review_id"`
	Isolated        bool                   `json:"isolated"`
	Phase           openapi.ExecutionPhase `json:"phase"`
	IncidentStatus  openapi.IncidentStatus `json:"incident_status"`
	IncidentVersion int64                  `json:"incident_version"`
	RequestDigest   string                 `json:"request_digest,omitempty"`
}

func (s *Service) ReviewHistory(ctx context.Context, executionID string) (any, error) {
	execID := strings.TrimSpace(executionID)
	if execID == "" {
		return nil, platform.Bad("缺少有效的执行标识")
	}

	var history openapi.ExecutionReviewHistory
	err := s.Tx(ctx, func(tx *sql.Tx) error {
		var (
			execCreatedAt   int64
			incidentID      string
			nodeID          string
			manifestID      sql.NullString
			incidentVersion int64
			isolatedExecID  sql.NullString
		)
		err := tx.QueryRowContext(ctx, `
			SELECT e.created_at, p.incident_id,
			       i.node_id, i.manifest_id, i.version,
			       nr.isolated_execution_id
			FROM executions e
			JOIN plans p ON p.id = e.plan_id
			JOIN incidents i ON i.id = p.incident_id
			LEFT JOIN node_runtime nr ON nr.node_id = i.node_id
			WHERE e.id = ?
		`, execID).Scan(
			&execCreatedAt, &incidentID,
			&nodeID, &manifestID, &incidentVersion,
			&isolatedExecID,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return platform.NotFound("执行记录不存在")
		}
		if err != nil {
			return err
		}

		var latestProbePtr *string
		if manifestID.Valid && manifestID.String != "" {
			cutoff, err := humanExecutionLastIntentAt(ctx, tx, execID, execCreatedAt)
			if err != nil {
				return err
			}
			probe, found, err := humanFindLatestIsolationProbe(ctx, tx, nodeID, manifestID.String, cutoff, platform.Now())
			if err != nil {
				return err
			}
			if found {
				pid := probe.id
				latestProbePtr = &pid
			}
		}

		items, err := humanLoadExecutionReviews(ctx, tx, execID)
		if err != nil {
			return err
		}

		history = openapi.ExecutionReviewHistory{
			ExecutionId:     execID,
			IncidentId:      incidentID,
			Isolated:        isolatedExecID.Valid && isolatedExecID.String == execID,
			IncidentVersion: incidentVersion,
			LatestProbeId:   latestProbePtr,
			Items:           items,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return history, nil
}

func (s *Service) SubmitReview(ctx context.Context, actor string, r openapi.SubmitExecutionReview) (any, error) {
	execID := strings.TrimSpace(r.ExecutionId)
	incidentID := strings.TrimSpace(r.IncidentId)
	reqID := strings.TrimSpace(r.RequestId)
	rawEvidence := strings.TrimSpace(r.Evidence)
	if execID == "" || incidentID == "" || reqID == "" || r.IncidentVersion < 1 || rawEvidence == "" {
		return nil, platform.Bad("隔离核查请求缺少必要参数或核查依据为空")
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
		return nil, platform.Bad("核查依据不能为空")
	}
	cleanSteps, err := humanCleanSteps(pol, rawSteps)
	if err != nil {
		return nil, err
	}
	reqDigest := humanReviewDigest(execID, incidentID, r.IncidentVersion, r.RemoteEnded, rawEvidence, rawSteps, clientProbeID)

	var receipt openapi.ExecutionReviewReceipt
	err = s.Tx(ctx, func(tx *sql.Tx) error {
		if err := humanRequireRole(ctx, tx, actor, "仅管理员可提交隔离核查", "Admin"); err != nil {
			return err
		}

		// Idempotent acceptance check first (after auth).
		if existing, ok, err := humanCheckReviewIdempotency(
			ctx, tx, reqID, execID, incidentID, r.IncidentVersion, r.RemoteEnded,
			reqDigest, cleanEvidence, cleanSteps, clientProbeID,
		); err != nil {
			return err
		} else if ok {
			receipt = existing
			return nil
		}

		var (
			execPhase      string
			execCreatedAt  int64
			execIncidentID string
			nodeID         string
			manifestID     sql.NullString
			ruleKey        sql.NullString
			incStatus      string
			incVersion     int64
			isolatedExecID sql.NullString
		)
		err := tx.QueryRowContext(ctx, `
			SELECT e.phase, e.created_at, p.incident_id,
			       i.node_id, i.manifest_id, i.rule_key, i.status, i.version,
			       nr.isolated_execution_id
			FROM executions e
			JOIN plans p ON p.id = e.plan_id
			JOIN incidents i ON i.id = p.incident_id
			LEFT JOIN node_runtime nr ON nr.node_id = i.node_id
			WHERE e.id = ?
		`, execID).Scan(
			&execPhase, &execCreatedAt, &execIncidentID,
			&nodeID, &manifestID, &ruleKey, &incStatus, &incVersion,
			&isolatedExecID,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return platform.NotFound("执行记录不存在")
		}
		if err != nil {
			return err
		}

		if execIncidentID != incidentID {
			return platform.Bad("执行记录与指定故障事件不匹配")
		}
		if incVersion != r.IncidentVersion {
			return platform.Bad("故障事件版本已过时，请刷新后重试")
		}
		if execPhase != string(openapi.MANUAL_REVIEW) {
			return platform.Bad("执行记录当前未处于人工核查阶段，无法提交隔离核查")
		}
		if !isolatedExecID.Valid || isolatedExecID.String != execID {
			return platform.Bad("当前执行并非该节点的隔离来源，无法提交隔离核查")
		}

		hasBaseline := manifestID.Valid && manifestID.String != ""
		if clientProbeID != "" {
			clientProbe, err := humanLoadProbe(ctx, tx, clientProbeID)
			if err != nil {
				return err
			}
			if clientProbe.nodeID != nodeID {
				return platform.Bad("指定的探测快照与目标节点不匹配")
			}
			if hasBaseline && (!clientProbe.manifestID.Valid || clientProbe.manifestID.String != manifestID.String) {
				return platform.Bad("指定的探测快照与故障关联基线不匹配")
			}
		}

		now := platform.Now()
		var (
			canLift        bool
			converged      bool
			adoptedProbeID sql.NullString
		)

		if r.RemoteEnded {
			if !hasBaseline {
				canLift = true
			} else if clientProbeID != "" {
				cutoff, err := humanExecutionLastIntentAt(ctx, tx, execID, execCreatedAt)
				if err != nil {
					return err
				}
				latestProbe, foundLatest, err := humanFindLatestIsolationProbe(ctx, tx, nodeID, manifestID.String, cutoff, now)
				if err != nil {
					return err
				}
				if foundLatest && latestProbe.id == clientProbeID {
					canLift = true
					adoptedProbeID = sql.NullString{String: latestProbe.id, Valid: true}
					converged = humanProbeConverged(latestProbe, ruleKey.String)
				}
			}
		}

		reviewID := platform.ID()
		remoteEndedInt := int64(0)
		if r.RemoteEnded {
			remoteEndedInt = 1
		}

		resultIsolated := true
		resultPhase := openapi.MANUAL_REVIEW
		resultIncidentStatus := openapi.IncidentStatus(incStatus)
		resultIncidentVersion := incVersion
		resolvedDirectly := false

		if canLift {
			res, err := tx.ExecContext(ctx, `
				UPDATE executions
				SET phase = 'UncertainClosed', finished_at = ?
				WHERE id = ? AND phase = 'ManualReview'
			`, now, execID)
			if err != nil {
				return err
			}
			if affected, err := res.RowsAffected(); err != nil {
				return err
			} else if affected != 1 {
				return platform.Bad("执行阶段已变更，请刷新后重试")
			}

			res, err = tx.ExecContext(ctx, `
				UPDATE node_runtime
				SET isolated_execution_id = NULL,
				    isolation_reason = NULL,
				    updated_at = ?
				WHERE node_id = ? AND isolated_execution_id = ?
			`, now, nodeID, execID)
			if err != nil {
				return err
			}
			if affected, err := res.RowsAffected(); err != nil {
				return err
			} else if affected != 1 {
				return platform.Bad("节点隔离状态已变更，请刷新后重试")
			}

			resultIsolated = false
			resultPhase = openapi.UNCERTAIN_CLOSED

			if hasBaseline && converged && incStatus != string(openapi.RESOLVED) {
				res, err = tx.ExecContext(ctx, `
					UPDATE incidents
					SET status = 'Resolved',
					    version = version + 1,
					    resolved_at = ?,
					    close_reason = 'ManualReviewResolved',
					    latest_probe_id = ?
					WHERE id = ? AND version = ? AND status <> 'Resolved'
				`, now, adoptedProbeID.String, incidentID, incVersion)
				if err != nil {
					return err
				}
				if affected, err := res.RowsAffected(); err != nil {
					return err
				} else if affected != 1 {
					return platform.Bad("故障事件状态已变更，请刷新后重试")
				}
				resultIncidentStatus = openapi.RESOLVED
				resultIncidentVersion = incVersion + 1
				resolvedDirectly = true
			} else if hasBaseline && adoptedProbeID.Valid {
				if _, err := tx.ExecContext(ctx, `
					UPDATE incidents
					SET latest_probe_id = ?
					WHERE id = ? AND version = ?
				`, adoptedProbeID.String, incidentID, incVersion); err != nil {
					return err
				}
			}
		}

		receiptRec := humanReviewReceiptRecord{
			ExecutionID:     execID,
			IncidentID:      incidentID,
			ReviewID:        reviewID,
			Isolated:        resultIsolated,
			Phase:           resultPhase,
			IncidentStatus:  resultIncidentStatus,
			IncidentVersion: resultIncidentVersion,
			RequestDigest:   reqDigest,
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO manual_reviews (
				id, incident_id, execution_id, request_id, request_incident_version,
				receipt_json, reviewer_id, remote_ended, probe_id, evidence, repair_steps_json, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			reviewID,
			incidentID,
			execID,
			reqID,
			r.IncidentVersion,
			platform.JSON(receiptRec),
			actor,
			remoteEndedInt,
			humanNullStringVal(adoptedProbeID),
			cleanEvidence,
			platform.JSON(cleanSteps),
			now,
		); err != nil {
			return err
		}

		if resolvedDirectly && len(cleanSteps) > 0 {
			if err := platform.Enqueue(tx, "Distill", "manual:"+reviewID, map[string]any{
				"incident_id": incidentID,
				"steps":       cleanSteps,
			}); err != nil {
				return err
			}
		}

		detail := map[string]any{
			"execution_id":     execID,
			"incident_id":      incidentID,
			"review_id":        reviewID,
			"remote_ended":     r.RemoteEnded,
			"isolated":         resultIsolated,
			"phase":            string(resultPhase),
			"incident_status":  string(resultIncidentStatus),
			"incident_version": resultIncidentVersion,
			"distill_enqueued": resolvedDirectly && len(cleanSteps) > 0,
		}
		if adoptedProbeID.Valid {
			detail["probe_id"] = adoptedProbeID.String
		}
		if err := platform.Audit(tx, actor, reqID, "SubmitReview", "execution", execID, "Succeeded", detail); err != nil {
			return err
		}

		receipt = openapi.ExecutionReviewReceipt{
			ExecutionId:     execID,
			IncidentId:      incidentID,
			ReviewId:        reviewID,
			Isolated:        resultIsolated,
			Phase:           resultPhase,
			IncidentStatus:  resultIncidentStatus,
			IncidentVersion: resultIncidentVersion,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return receipt, nil
}

func humanExecutionLastIntentAt(ctx context.Context, tx *sql.Tx, execID string, fallbackCreatedAt int64) (int64, error) {
	var maxIntent sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
		SELECT MAX(intent_at)
		FROM action_results
		WHERE execution_id = ? AND intent_at IS NOT NULL
	`, execID).Scan(&maxIntent); err != nil {
		return 0, err
	}
	if maxIntent.Valid {
		return maxIntent.Int64, nil
	}
	return fallbackCreatedAt, nil
}

func humanFindLatestIsolationProbe(ctx context.Context, tx *sql.Tx, nodeID, manifestID string, afterIntentAt, now int64) (humanProbeRow, bool, error) {
	var p humanProbeRow
	err := tx.QueryRowContext(ctx, `
		SELECT id, manifest_id, manifest_version, node_id, purpose,
		       status, is_converged, evidence_json, started_at, finished_at, valid_until
		FROM probe_runs
		WHERE node_id = ?
		  AND manifest_id = ?
          AND manifest_version = (SELECT current_version FROM manifests WHERE id=probe_runs.manifest_id)
          AND json_array_length(evidence_json,'$.observations')>0
          AND finished_at IS NOT NULL
          AND status = 'Succeeded'
		  AND is_converged IS NOT NULL
		  AND started_at >= ?
		  AND (
		        (valid_until IS NOT NULL AND valid_until >= ?)
		     OR (valid_until IS NULL AND COALESCE(finished_at, started_at) + ? >= ?)
		  )
		ORDER BY COALESCE(finished_at, started_at) DESC, started_at DESC, id DESC
		LIMIT 1
	`, nodeID, manifestID, afterIntentAt, now, humanProbeTTLms, now).Scan(
		&p.id, &p.manifestID, &p.manifestVersion, &p.nodeID, &p.purpose,
		&p.status, &p.isConverged, &p.evidenceJSON, &p.startedAt, &p.finishedAt, &p.validUntil,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return p, false, nil
	}
	if err != nil {
		return p, false, err
	}
	return p, true, nil
}

func humanLoadExecutionReviews(ctx context.Context, tx *sql.Tx, execID string) ([]openapi.ReviewRecord, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, reviewer_id, remote_ended, probe_id, evidence, repair_steps_json, created_at
		FROM manual_reviews
		WHERE execution_id = ?
		ORDER BY created_at ASC, id ASC
	`, execID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]openapi.ReviewRecord, 0)
	for rows.Next() {
		var (
			reviewID       string
			reviewerID     string
			rawRemoteEnded sql.NullInt64
			rawProbeID     sql.NullString
			evidence       string
			rawSteps       string
			createdAt      int64
		)
		if err := rows.Scan(&reviewID, &reviewerID, &rawRemoteEnded, &rawProbeID, &evidence, &rawSteps, &createdAt); err != nil {
			return nil, err
		}
		var probePtr *string
		if rawProbeID.Valid && rawProbeID.String != "" {
			pid := rawProbeID.String
			probePtr = &pid
		}
		items = append(items, openapi.ReviewRecord{
			RemoteEnded: rawRemoteEnded.Valid && rawRemoteEnded.Int64 != 0,
			Evidence:    evidence,
			ProbeId:     probePtr,
			RepairSteps: humanParseStringArray(rawSteps),
			ReviewId:    reviewID,
			ReviewerId:  reviewerID,
			CreatedAt:   createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return items, nil
}

func humanCheckReviewIdempotency(
	ctx context.Context,
	tx *sql.Tx,
	reqID string,
	execID string,
	incidentID string,
	incVersion int64,
	remoteEnded bool,
	reqDigest string,
	cleanEvidence string,
	cleanSteps []string,
	clientProbeID string,
) (openapi.ExecutionReviewReceipt, bool, error) {
	var (
		existingReviewID    string
		existingIncidentID  string
		existingExecID      sql.NullString
		existingReqVersion  int64
		existingReceiptRaw  string
		existingRemoteEnded sql.NullInt64
		existingProbeID     sql.NullString
		existingEvidence    string
		existingStepsRaw    string
	)
	err := tx.QueryRowContext(ctx, `
		SELECT id, incident_id, execution_id, request_incident_version,
		       receipt_json, remote_ended, probe_id, evidence, repair_steps_json
		FROM manual_reviews
		WHERE request_id = ?
	`, reqID).Scan(
		&existingReviewID, &existingIncidentID, &existingExecID, &existingReqVersion,
		&existingReceiptRaw, &existingRemoteEnded, &existingProbeID, &existingEvidence, &existingStepsRaw,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return openapi.ExecutionReviewReceipt{}, false, nil
	}
	if err != nil {
		return openapi.ExecutionReviewReceipt{}, false, err
	}

	if !existingExecID.Valid || existingExecID.String != execID {
		return openapi.ExecutionReviewReceipt{}, false, platform.Bad("重复的 request_id 不能用于不同的执行或操作")
	}
	if existingIncidentID != incidentID || existingReqVersion != incVersion {
		return openapi.ExecutionReviewReceipt{}, false, platform.Bad("重复的 request_id 不能用于不同的故障或版本")
	}
	if !existingRemoteEnded.Valid || (existingRemoteEnded.Int64 != 0) != remoteEnded {
		return openapi.ExecutionReviewReceipt{}, false, platform.Bad("重复的 request_id 不能用于不同的核查参数")
	}

	var stored humanReviewReceiptRecord
	_ = json.Unmarshal([]byte(existingReceiptRaw), &stored)

	if stored.RequestDigest != "" {
		if stored.RequestDigest != reqDigest {
			return openapi.ExecutionReviewReceipt{}, false, platform.Bad("重复的 request_id 不能用于不同的核查参数")
		}
	} else {
		storedSteps := humanParseStringArray(existingStepsRaw)
		if existingEvidence != cleanEvidence || !humanStepsEqual(storedSteps, cleanSteps) || existingProbeID.String != clientProbeID {
			return openapi.ExecutionReviewReceipt{}, false, platform.Bad("重复的 request_id 不能用于不同的核查参数")
		}
	}

	receipt := openapi.ExecutionReviewReceipt{
		ExecutionId:     stored.ExecutionID,
		IncidentId:      stored.IncidentID,
		ReviewId:        stored.ReviewID,
		Isolated:        stored.Isolated,
		Phase:           stored.Phase,
		IncidentStatus:  stored.IncidentStatus,
		IncidentVersion: stored.IncidentVersion,
	}
	if receipt.ExecutionId == "" {
		receipt.ExecutionId = execID
	}
	if receipt.IncidentId == "" {
		receipt.IncidentId = existingIncidentID
	}
	if receipt.ReviewId == "" {
		receipt.ReviewId = existingReviewID
	}
	if receipt.Phase == "" {
		receipt.Phase = openapi.MANUAL_REVIEW
	}
	if receipt.IncidentStatus == "" {
		receipt.IncidentStatus = openapi.ESCALATED
	}
	if receipt.IncidentVersion < 1 {
		receipt.IncidentVersion = existingReqVersion
	}
	return receipt, true, nil
}

func humanReviewDigest(execID, incidentID string, incVersion int64, remoteEnded bool, rawEvidence string, rawSteps []string, clientProbeID string) string {
	payload := struct {
		Op              string   `json:"op"`
		ExecutionID     string   `json:"execution_id"`
		IncidentID      string   `json:"incident_id"`
		IncidentVersion int64    `json:"incident_version"`
		RemoteEnded     bool     `json:"remote_ended"`
		Evidence        string   `json:"evidence"`
		RepairSteps     []string `json:"repair_steps"`
		ProbeID         string   `json:"probe_id"`
	}{
		Op:              "review",
		ExecutionID:     execID,
		IncidentID:      incidentID,
		IncidentVersion: incVersion,
		RemoteEnded:     remoteEnded,
		Evidence:        rawEvidence,
		RepairSteps:     rawSteps,
		ProbeID:         clientProbeID,
	}
	sum := sha256.Sum256([]byte(platform.JSON(payload)))
	return hex.EncodeToString(sum[:])
}
