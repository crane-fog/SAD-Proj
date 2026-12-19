package recon

import (
	"context"
	"database/sql"
	"errors"

	"simple-ops/internal/platform"
)

// Recover runs only after taking the exclusive store lock. A persisted
// DispatchIntent is not proof of failure. Never replay a possible mutation.
func (s *Service) Recover(ctx context.Context) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT e.id FROM executions e WHERE e.phase IN ('PreChecking','Running','Verifying','TimeoutUncertain') OR (
    e.phase='Queued' AND EXISTS(SELECT 1 FROM action_results r WHERE r.execution_id=e.id AND status IN ('DispatchIntent','Uncertain')))`)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			if err = interrupted(tx, id, "进程重启，原执行已中止"); err != nil {
				return err
			}
		}
		now := platform.Now()
		for _, q := range []string{
			`UPDATE node_runtime SET owner_task_id=NULL,lease_until=NULL,updated_at=? WHERE owner_task_id IS NOT NULL`,
			`UPDATE outbox_tasks SET status='Pending',lease_owner=NULL,lease_until=NULL,updated_at=? WHERE status='Claimed'`,
			`UPDATE outbox_tasks SET status='Done',updated_at=? WHERE kind='Execute' AND status='Pending'
    AND NOT EXISTS(SELECT 1 FROM executions WHERE id=json_extract(outbox_tasks.payload_json,'$.execution_id') AND phase='Queued')`,
			`UPDATE outbox_tasks SET status='Done',updated_at=? WHERE kind='RegisterSchedule' AND status='Pending'`,
			`UPDATE manifests SET schedule_status='Ready',schedule_error=NULL,updated_at=? WHERE status='Active' AND schedule_status!='Ready'`,
		} {
			if _, err = tx.Exec(q, now); err != nil {
				return err
			}
		}
		// A read-only diagnostic turn interrupted mid-tool may have incomplete
		// history. Preserve its evidence and let an operator explicitly retry.
		if _, err = tx.Exec(`UPDATE incidents SET status='Escalated',version=version+1 WHERE status IN ('Open','Diagnosing')
    AND id IN(SELECT incident_id FROM diagnosis_sessions WHERE status='Running')`); err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE diagnosis_sessions SET status='Failed',root_cause='重启时诊断被中断，请重新诊断',finished_at=? WHERE status='Running'`, now)
		return err
	})
}

func failSession(tx *sql.Tx, sid, reason string) error {
	var id sql.NullString
	err := tx.QueryRow(`UPDATE diagnosis_sessions SET status='Failed',root_cause=?,finished_at=?
 WHERE id=? AND status IN ('Running','Queued') RETURNING incident_id`, reason, platform.Now(), sid).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if id.Valid {
		if _, err = tx.Exec("UPDATE incidents SET status='Escalated',version=version+1 WHERE id=? AND (status IN ('Diagnosing','Open') OR (status='PendingApproval' AND NOT EXISTS(SELECT 1 FROM plans WHERE incident_id=incidents.id AND status='Pending')))", id.String); err != nil {
			return err
		}
	}
	return platform.Audit(tx, "", "", "DiagnosisFailed", "Session", sid, "Failed", map[string]string{"reason": reason})
}

func interrupted(tx *sql.Tx, id, reason string) error {
	var phase, incident, node, plan string
	var uncertain bool
	err := tx.QueryRow(`SELECT e.phase,i.id,i.node_id,e.plan_id,
 EXISTS(SELECT 1 FROM action_results r WHERE r.execution_id=e.id AND r.status IN ('DispatchIntent','Uncertain'))
 FROM executions e JOIN plans p ON p.id=e.plan_id JOIN incidents i ON i.id=p.incident_id
 WHERE e.id=? AND e.phase IN ('Queued','PreChecking','Running','Verifying','TimeoutUncertain')`, id).Scan(&phase, &incident, &node, &plan, &uncertain)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	now := platform.Now()
	result := "ExecutionAborted"
	if phase == "Verifying" {
		result = "VerificationUncertain"
	}
	if phase == "PreChecking" {
		result = "PreCheckAborted"
	}
	if uncertain || phase == "TimeoutUncertain" {
		result = "ManualReview"
		reason += "，远端结果未知，禁止重发"
		if _, err = tx.Exec("UPDATE action_results SET status='Uncertain',finished_at=? WHERE execution_id=? AND status='DispatchIntent'", now, id); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO node_runtime(node_id,isolated_execution_id,isolation_reason,updated_at) VALUES(?,?,?,?)
    ON CONFLICT(node_id) DO UPDATE SET isolated_execution_id=excluded.isolated_execution_id,isolation_reason=excluded.isolation_reason,updated_at=excluded.updated_at`, node, id, reason, now); err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE executions SET phase='TimeoutUncertain' WHERE id=?", id); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(`INSERT INTO action_results(execution_id,plan_id,seq_no,status,finished_at)
 SELECT ?,plan_id,seq_no,'Skipped',? FROM plan_actions WHERE plan_id=? ON CONFLICT DO NOTHING`, id, now, plan); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE executions SET phase=?,abort_reason=?,finished_at=? WHERE id=?", result, reason, now, id); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE incidents SET status='Escalated',version=version+1 WHERE id=? AND status='Executing'", incident); err != nil {
		return err
	}
	return platform.Audit(tx, "", "", "ExecutionInterrupted", "Execution", id, result, map[string]string{"reason": reason})
}
