package recon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"simple-ops/internal/platform"
	"sync"
	"time"
)

type job struct {
	id, kind, key, node, owner string
	token                      int64
	attempts                   int
	Session                    string   `json:"session_id"`
	Execution                  string   `json:"execution_id"`
	Manifest                   string   `json:"manifest_id"`
	Revision                   int64    `json:"revision"`
	Incident                   string   `json:"incident_id"`
	Steps                      []string `json:"steps"`
}

const leaseMS = 30000

var errExpired = errors.New("执行队列等待超时")

func (s *Service) dispatch(ctx context.Context, wg *sync.WaitGroup) error {
	// Skip busy nodes in SQL, so that a long queue on one node cannot starve others.
	rows, err := s.QueryContext(ctx, `SELECT t.id,t.kind,t.dedup_key,t.payload_json,coalesce(d.node_id,i.node_id,''),t.attempts
 FROM outbox_tasks t
 LEFT JOIN diagnosis_sessions d ON d.id=json_extract(t.payload_json,'$.session_id')
 LEFT JOIN executions e ON e.id=json_extract(t.payload_json,'$.execution_id')
 LEFT JOIN plans p ON p.id=e.plan_id LEFT JOIN incidents i ON i.id=p.incident_id
 LEFT JOIN node_runtime rt ON rt.node_id=coalesce(d.node_id,i.node_id)
 WHERE t.status='Pending' AND t.available_at<=? AND (rt.owner_task_id IS NULL OR e.queue_deadline<=?)
 ORDER BY CASE t.kind WHEN 'Execute' THEN 0 WHEN 'RegisterSchedule' THEN 1 ELSE 2 END,t.created_at LIMIT 64`, platform.Now(), platform.Now())
	if err != nil {
		return err
	}
	var jobs []job
	for rows.Next() {
		var j job
		var raw string
		if err = rows.Scan(&j.id, &j.kind, &j.key, &raw, &j.node, &j.attempts); err != nil {
			rows.Close()
			return err
		}
		if err = json.Unmarshal([]byte(raw), &j); err != nil {
			rows.Close()
			return err
		}
		jobs = append(jobs, j)
	}
	rows.Close()
	if len(jobs) == 0 {
		return rows.Err()
	}
	var diag, distill int
	err = s.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE kind IN ('Diagnose','Replan')),count(*) FILTER(WHERE kind='Distill') FROM outbox_tasks WHERE status='Claimed'`).Scan(&diag, &distill)
	if err != nil {
		return err
	}
	policy, _ := s.Policy(ctx)
	for _, j := range jobs {
		diagnostic := j.kind == "Diagnose" || j.kind == "Replan"
		if diagnostic && diag >= policy.MaxConcurrent || j.kind == "Distill" && distill >= 2 {
			continue
		}
		claimed, e := s.claim(ctx, &j)
		if e != nil {
			return e
		}
		if !claimed {
			continue
		}
		if diagnostic {
			diag++
		}
		if j.kind == "Distill" {
			distill++
		}
		wg.Add(1)
		go func() { defer wg.Done(); s.runJob(ctx, j) }()
	}
	return nil
}

// A new owner always receives a strictly increasing fencing token. Claims for
// stale sessions terminate without touching the network.
func (s *Service) claim(ctx context.Context, j *job) (bool, error) {
	claimed := false
	j.owner = platform.ID()
	err := s.Tx(ctx, func(tx *sql.Tx) error {
		now := platform.Now()
		var pending bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM outbox_tasks WHERE id=? AND status='Pending')", j.id).Scan(&pending); err != nil || !pending {
			return err
		}
		obsolete := func(reason string) error {
			_, err := tx.Exec("UPDATE outbox_tasks SET status='Done',last_error=nullif(?,''),updated_at=? WHERE id=?", reason, now, j.id)
			return err
		}
		if j.kind == "Diagnose" || j.kind == "Replan" {
			var queued bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM diagnosis_sessions WHERE id=? AND status='Queued')", j.Session).Scan(&queued); err != nil {
				return err
			}
			if !queued {
				return obsolete("")
			}
		}
		if j.kind == "Execute" {
			var deadline int64
			err := tx.QueryRow("SELECT queue_deadline FROM executions WHERE id=? AND phase='Queued'", j.Execution).Scan(&deadline)
			if errors.Is(err, sql.ErrNoRows) {
				return obsolete("")
			}
			if err != nil {
				return err
			}
			if deadline <= now {
				if err := interrupted(tx, j.Execution, errExpired.Error()); err != nil {
					return err
				}
				return obsolete(errExpired.Error())
			}
		}
		if j.node != "" {
			if _, err := tx.Exec("INSERT INTO node_runtime(node_id,updated_at) VALUES(?,?) ON CONFLICT DO NOTHING", j.node, now); err != nil {
				return err
			}
			var blocked bool
			err := tx.QueryRow(`SELECT n.removed_at IS NOT NULL OR n.host_key_mismatch=1 OR rt.isolated_execution_id IS NOT NULL FROM nodes n JOIN node_runtime rt ON n.id=rt.node_id WHERE n.id=?`, j.node).Scan(&blocked)
			if err != nil {
				return err
			}
			if blocked {
				reason := "节点已隔离、指纹异常或已移除"
				if j.kind == "Execute" {
					err = interrupted(tx, j.Execution, reason)
				} else {
					err = failSession(tx, j.Session, reason)
				}
				if err != nil {
					return err
				}
				return obsolete(reason)
			}
			err = tx.QueryRow(`UPDATE node_runtime SET owner_task_id=?,lease_until=?,fencing_token=fencing_token+1,updated_at=?
    WHERE node_id=? AND owner_task_id IS NULL AND isolated_execution_id IS NULL RETURNING fencing_token`, j.id, now+leaseMS, now, j.node).Scan(&j.token)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if j.kind == "Execute" {
				if _, err = tx.Exec("UPDATE executions SET fencing_token=? WHERE id=? AND phase='Queued'", j.token, j.Execution); err != nil {
					return err
				}
			}
		}
		_, err := tx.Exec("UPDATE outbox_tasks SET status='Claimed',lease_owner=?,lease_until=?,attempts=attempts+1,updated_at=? WHERE id=?", j.owner, now+leaseMS, now, j.id)
		claimed = err == nil
		return err
	})
	return claimed, err
}

func (s *Service) pulse(ctx context.Context, j job, cancel context.CancelFunc, done chan<- struct{}) {
	defer close(done)
	tick := time.NewTicker(8 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			err := s.Tx(ctx, func(tx *sql.Tx) error {
				now := platform.Now()
				r, e := tx.Exec("UPDATE outbox_tasks SET lease_until=?,updated_at=? WHERE id=? AND status='Claimed' AND lease_owner=? AND lease_until>?", now+leaseMS, now, j.id, j.owner, now)
				if e != nil {
					return e
				}
				if n, _ := r.RowsAffected(); n != 1 {
					return errors.New("任务租约已丢失")
				}
				if j.node != "" {
					r, e = tx.Exec("UPDATE node_runtime SET lease_until=?,updated_at=? WHERE node_id=? AND owner_task_id=? AND fencing_token=? AND lease_until>?", now+leaseMS, now, j.node, j.id, j.token, now)
					if e != nil {
						return e
					}
					if n, _ := r.RowsAffected(); n != 1 {
						return errors.New("节点租约已丢失")
					}
				}
				return nil
			})
			if err != nil {
				cancel()
				return
			}
		}
	}
}

func (s *Service) runJob(root context.Context, j job) {
	parent := root
	if j.kind == "Execute" {
		parent = context.WithoutCancel(root)
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go s.pulse(ctx, j, cancel, done)
	var err error
	defer func() {
		if recover() != nil {
			err = errors.New("后台任务异常中断")
		}
		cancel()
		<-done
		for attempt := 0; attempt < 3; attempt++ {
			e := s.finishJob(j, err)
			if e == nil {
				return
			}
			slog.Error("保存任务结果失败", "task", j.id, "error", e)
			time.Sleep(200 * time.Millisecond)
		}
	}()
	switch j.kind {
	case "RegisterSchedule":
		_, err = s.ExecContext(ctx, "UPDATE manifests SET schedule_status='Ready',schedule_error=NULL,updated_at=? WHERE id=? AND status='Active' AND schedule_status='Pending' AND revision=?", platform.Now(), j.Manifest, j.Revision)
	case "Diagnose", "Replan":
		err = s.Diagnose(ctx, j.Session)
	case "Execute":
		err = s.Execute(ctx, j.id, j.Execution, j.token)
	case "Distill":
		err = s.Memory.Distill(ctx, j.Incident, j.key, j.Steps)
	default:
		err = fmt.Errorf("unknown job %q", j.kind)
	}
}

func (s *Service) finishJob(j job, runErr error) error {
	status, reason := "Done", ""
	next := platform.Now()
	if runErr != nil {
		status = "Failed"
		reason = j.kind + " 任务未完成"
		slog.Warn("后台任务未完成", "task", j.id, "kind", j.kind, "error_type", fmt.Sprintf("%T", runErr))
		if (j.kind == "Distill" || j.kind == "RegisterSchedule") && j.attempts < 2 {
			status = "Pending"
			next += int64(3000 * (j.attempts + 1))
		}
	}
	return s.Tx(context.Background(), func(tx *sql.Tx) error {
		r, err := tx.Exec(`UPDATE outbox_tasks SET status=?,lease_owner=NULL,lease_until=NULL,last_error=nullif(?,''),available_at=?,updated_at=?
   WHERE id=? AND lease_owner=? AND status='Claimed'`, status, reason, next, platform.Now(), j.id, j.owner)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n != 1 {
			return nil
		}
		// A worker can lose its lease just before dispatch and return without
		// writing a terminal phase. In that case close it without replay.
		if runErr != nil || j.kind == "Execute" {
			switch j.kind {
			case "Execute":
				err = interrupted(tx, j.Execution, "执行任务异常中断")
			case "Diagnose", "Replan":
				err = failSession(tx, j.Session, "诊断异常或中断，请重新诊断")
			case "RegisterSchedule":
				if status == "Failed" {
					_, err = tx.Exec("UPDATE manifests SET schedule_status='Failed',schedule_error=? WHERE id=? AND status='Active' AND schedule_status='Pending' AND revision=?", reason, j.Manifest, j.Revision)
				}
			}
			if err != nil {
				return err
			}
		}
		if j.node != "" {
			_, err = tx.Exec("UPDATE node_runtime SET owner_task_id=NULL,lease_until=NULL,updated_at=? WHERE node_id=? AND owner_task_id=? AND fencing_token=?", platform.Now(), j.node, j.id, j.token)
		}
		return err
	})
}
