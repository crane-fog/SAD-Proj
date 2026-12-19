package recon

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"

	"simple-ops/internal/openapi"
	"simple-ops/internal/platform"
	"simple-ops/internal/security"
)

type MemoryService interface {
	Search(context.Context, string, []string) ([]openapi.ActiveMemory, error)
	Distill(context.Context, string, string, []string) error
}
type Service struct {
	*security.Service
	Memory MemoryService
}

// Run owns all timers and concurrency limits. Stop accepting work on shutdown;
// read-only operations are cancelled, dispatched writes get time to finish.
func (s *Service) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	tick := time.NewTicker(350 * time.Millisecond)
	defer tick.Stop()
	lastSweep := time.Time{}
	var probing sync.Map
	slots := make(chan struct{}, 12)
	for ctx.Err() == nil {
		now := time.Now()
		if now.Sub(lastSweep) >= time.Second {
			lastSweep = now
			if err := s.scheduleProbes(ctx, &wg, &probing, slots); err != nil && ctx.Err() == nil {
				slog.Error("基线调度失败", "error", err)
			}
		}
		if err := s.dispatch(ctx, &wg); err != nil && ctx.Err() == nil {
			slog.Error("任务调度失败", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *Service) scheduleProbes(ctx context.Context, wg *sync.WaitGroup, probing *sync.Map, slots chan struct{}) error {
	rows, err := s.QueryContext(ctx, `SELECT m.id,m.current_version,m.revision FROM manifests m
 JOIN nodes n ON n.id=m.node_id JOIN manifest_versions v ON v.manifest_id=m.id AND v.version=m.current_version
 LEFT JOIN node_runtime nr ON nr.node_id=m.node_id
 LEFT JOIN probe_runs p ON p.id=(SELECT id FROM probe_runs WHERE manifest_id=m.id AND purpose='Periodic'
   AND manifest_revision=m.revision ORDER BY finished_at DESC LIMIT 1)
 WHERE m.status='Active' AND m.schedule_status='Ready' AND n.removed_at IS NULL AND n.host_key_mismatch=0 AND IFNULL(n.backoff_until,0)<=?
 AND NOT EXISTS (SELECT 1 FROM incidents i WHERE i.node_id=m.node_id AND i.status='Executing')
 AND (p.finished_at IS NULL OR p.finished_at+v.interval_sec*1000<=?
   OR (nr.isolated_execution_id IS NOT NULL AND p.finished_at+5000<=? AND EXISTS(
    SELECT 1 FROM executions e JOIN plans pl ON pl.id=e.plan_id JOIN incidents i ON i.id=pl.incident_id
    WHERE e.id=nr.isolated_execution_id AND i.manifest_id=m.id
    AND NOT EXISTS (SELECT 1 FROM probe_runs x WHERE x.manifest_id=m.id AND x.status='Succeeded'
        AND x.started_at>=coalesce((SELECT max(intent_at) FROM action_results WHERE execution_id=e.id),e.created_at)
        AND x.valid_until>?))))
 ORDER BY p.finished_at,m.created_at`, platform.Now(), platform.Now(), platform.Now(), platform.Now()+30000)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var v, revision int64
		if err = rows.Scan(&id, &v, &revision); err != nil {
			return err
		}
		if _, loaded := probing.LoadOrStore(id, true); loaded {
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			probing.Delete(id)
			return nil
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				<-slots
				probing.Delete(id)
				if recover() != nil {
					slog.Error("巡检异常", "manifest", id)
				}
			}()
			report, e := s.probe(ctx, id, v, "Periodic", revision)
			if e == nil && report.Status == "Succeeded" {
				e = s.reconcile(ctx, report)
			}
			if e != nil && ctx.Err() == nil {
				slog.Warn("巡检失败", "manifest", id, "error", e)
			}
		}()
	}
	return rows.Err()
}

func newDiagnosis(tx *sql.Tx, node, incident, actor string) error {
	sid := platform.ID()
	_, err := tx.Exec(`INSERT INTO diagnosis_sessions(id,incident_id,node_id,mode,initiated_by,status,max_turns,created_at)
 VALUES(?,?,?,'Automatic',nullif(?,''),'Queued',coalesce((SELECT max_turns FROM llm_policies WHERE id=1),8),?)`, sid, incident, node, actor, platform.Now())
	if err != nil {
		return err
	}
	return platform.Enqueue(tx, "Diagnose", "diag:"+sid, map[string]string{"session_id": sid})
}

// cancelPending is called in the same transaction as the change of ownership
// or closure. A claimed worker must observe cancellation before publishing.
func cancelPending(tx *sql.Tx, id string) error {
	if _, err := tx.Exec(`UPDATE plans SET status='Superseded' WHERE incident_id=? AND status='Pending'`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE diagnosis_sessions SET status='Cancelled',finished_at=? WHERE incident_id=? AND status IN ('Queued','Running','WaitingApproval')`, platform.Now(), id); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE outbox_tasks SET status='Done',updated_at=? WHERE kind IN ('Diagnose','Replan') AND status='Pending'
 AND json_extract(payload_json,'$.session_id') IN (SELECT id FROM diagnosis_sessions WHERE incident_id=?)`, platform.Now(), id)
	return err
}

func (s *Service) reconcile(ctx context.Context, r openapi.DryRunReport) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		var active, isolated bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM manifests m JOIN nodes n ON m.node_id=n.id WHERE m.id=? AND m.current_version=? AND m.status='Active' AND m.schedule_status='Ready' AND n.removed_at IS NULL AND n.host_key_mismatch=0
 AND EXISTS(SELECT 1 FROM probe_runs p WHERE p.id=? AND p.manifest_id=m.id AND p.manifest_revision=m.revision)),
 EXISTS(SELECT 1 FROM node_runtime WHERE node_id=? AND isolated_execution_id IS NOT NULL)`, r.ManifestId, r.Version, r.ProbeId, r.NodeId).Scan(&active, &isolated); err != nil {
			return err
		}
		if !active {
			return nil
		}
		// Ignore a periodic sample that started before the last execution
		// finished. The executor's own verification is newer evidence.
		var stale bool
		err := tx.QueryRow(`SELECT EXISTS(
           SELECT 1 FROM executions e JOIN plans p ON p.id=e.plan_id
           JOIN incidents i ON i.id=p.incident_id
           JOIN probe_runs pr ON pr.id=? WHERE i.manifest_id=?
           AND (i.status='Executing' OR e.finished_at>=pr.started_at)
        )`, r.ProbeId, r.ManifestId).Scan(&stale)
		if err != nil || stale {
			return err
		}
		for _, obs := range r.Observations {
			var id, status string
			err := tx.QueryRow(`SELECT id,status FROM incidents WHERE node_id=? AND manifest_id=? AND rule_key=? AND source='Drift' AND status<>'Resolved'`, r.NodeId, r.ManifestId, obs.RuleKey).Scan(&id, &status)
			if errors.Is(err, sql.ErrNoRows) {
				if !obs.Drifted {
					continue
				}
				id = platform.ID()
				status = "Open"
				if isolated {
					status = "Escalated"
				}
				_, err = tx.Exec(`INSERT INTO incidents(id,node_id,manifest_id,rule_key,status,drift_count,latest_probe_id,opened_at,last_seen_at)
      VALUES(?,?,?,?,?,1,?,?,?)`, id, r.NodeId, r.ManifestId, obs.RuleKey, status, r.ProbeId, r.FinishedAt, r.FinishedAt)
				if err != nil {
					return err
				}
				if !isolated {
					if err = newDiagnosis(tx, r.NodeId, id, ""); err != nil {
						return err
					}
				}
				if err = platform.Audit(tx, "", "", "DriftDetected", "Incident", id, status, map[string]string{"probe_id": r.ProbeId}); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			if obs.Drifted {
				if _, err = tx.Exec("UPDATE incidents SET drift_count=drift_count+1,last_seen_at=?,latest_probe_id=? WHERE id=?", r.FinishedAt, r.ProbeId, id); err != nil {
					return err
				}
			} else if status != "Executing" && !isolated {
				if err = cancelPending(tx, id); err != nil {
					return err
				}
				if _, err = tx.Exec(`UPDATE incidents SET status='Resolved',version=version+1,resolved_at=?,close_reason='自动或外部恢复',latest_probe_id=? WHERE id=?`, platform.Now(), r.ProbeId, id); err != nil {
					return err
				}
				if err = platform.Audit(tx, "", "", "AutoResolved", "Incident", id, "Resolved", nil); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *Service) transition(ctx context.Context, actor string, r openapi.IncidentAction, retry bool) (any, error) {
	id := r.IncidentId
	var summary openapi.IncidentSummary
	err := s.Tx(ctx, func(tx *sql.Tx) error {
		var blocked bool
		var status string
		err := tx.QueryRow(`SELECT i.id,i.version,i.node_id,i.manifest_id,i.rule_key,i.status,i.opened_at,i.last_seen_at,nullif(i.drift_count,0),
 n.removed_at IS NOT NULL OR n.host_key_mismatch=1 OR rt.isolated_execution_id IS NOT NULL
 FROM incidents i JOIN nodes n ON n.id=i.node_id LEFT JOIN node_runtime rt ON rt.node_id=i.node_id WHERE i.id=?`, id).Scan(&summary.IncidentId, &summary.Version, &summary.NodeId, &summary.ManifestId, &summary.RuleKey, &status, &summary.OpenedAt, &summary.LastSeenAt, &summary.DriftCount, &blocked)
		if errors.Is(err, sql.ErrNoRows) {
			return platform.NotFound("故障不存在")
		}
		if err != nil {
			return err
		}
		if r.Version != summary.Version {
			return platform.Bad("故障版本已变化，请刷新")
		}
		action := "Takeover"
		if retry {
			if blocked || status != "Escalated" {
				return platform.Bad("仅可对未阻断节点上已转人工的故障重新诊断")
			}
			action = "Rediagnose"
			summary.Status = "Open"
			if err = newDiagnosis(tx, summary.NodeId, id, actor); err != nil {
				return err
			}
		} else {
			if status != "Open" && status != "Diagnosing" && status != "PendingApproval" {
				return platform.Bad("当前状态不能接手")
			}
			if err = cancelPending(tx, id); err != nil {
				return err
			}
			summary.Status = "Escalated"
		}
		if _, err = tx.Exec("UPDATE incidents SET version=version+1,status=? WHERE id=? AND version=?", summary.Status, id, r.Version); err != nil {
			return err
		}
		summary.Version++
		return platform.Audit(tx, actor, "", action, "Incident", id, "Success", nil)
	})
	return summary, err
}
func (s *Service) Takeover(ctx context.Context, actor string, r openapi.IncidentAction) (any, error) {
	return s.transition(ctx, actor, r, false)
}
func (s *Service) Rediagnose(ctx context.Context, actor string, r openapi.IncidentAction) (any, error) {
	return s.transition(ctx, actor, r, true)
}
