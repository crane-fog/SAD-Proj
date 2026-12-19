package recon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strings"

	"simple-ops/internal/openapi"
	"simple-ops/internal/platform"
	"simple-ops/internal/security"
)

type readProbeEvidence struct {
	Observations []readRuleObservation `json:"observations"`
}

type readRuleObservation struct {
	RuleKey  string  `json:"rule_key"`
	Expected any     `json:"expected"`
	Actual   any     `json:"actual"`
	Drifted  bool    `json:"drifted"`
	Error    *string `json:"error,omitempty"`
}

type readNodeMetricKey struct {
	nodeID string
	metric string
}

type readMemorySnapshot struct {
	MemoryId  string `json:"memory_id"`
	RootCause string `json:"root_cause"`
}

type readToolCallRaw struct {
	ToolCallId     string                 `json:"tool_call_id"`
	ToolName       string                 `json:"tool_name"`
	RedactedOutput *string                `json:"redacted_output,omitempty"`
	CommandReviews []readCommandReviewRaw `json:"command_reviews,omitempty"`
}

type readCommandReviewRaw struct {
	Command         string  `json:"command"`
	SecurityLevel   *string `json:"security_level,omitempty"`
	ReviewLayer     string  `json:"review_layer"`
	Allowed         bool    `json:"allowed"`
	RejectionReason *string `json:"rejection_reason,omitempty"`
}

type readPlanRow struct {
	planID    string
	sessionID string
	version   int64
	status    string
	rootCause string
	createdAt int64
}

type readSessionRootCauseRow struct {
	sessionID string
	rootCause string
	updatedAt int64
}

func (s *Service) Overview(ctx context.Context) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var out openapi.Overview
	err := s.readTx(ctx, func(tx *sql.Tx) error {
		totalNodes, healthyNodes, mismatchIDs, err := s.readOverviewNodes(ctx, tx)
		if err != nil {
			return err
		}

		resources, err := s.readOverviewResources(ctx, tx, int(totalNodes))
		if err != nil {
			return err
		}

		incidents, err := s.readOverviewIncidents(ctx, tx)
		if err != nil {
			return err
		}

		out = openapi.Overview{
			TotalNodes:             totalNodes,
			HealthyNodes:           healthyNodes,
			HostKeyMismatchNodeIds: mismatchIDs,
			Resources:              resources,
			Incidents:              incidents,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Service) ListIncidents(ctx context.Context, nodeID, status string) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	nodeID = strings.TrimSpace(nodeID)
	status = strings.TrimSpace(status)
	if status != "" && !openapi.IncidentStatus(status).IsValid() {
		return nil, platform.Bad("无效的故障状态")
	}

	var items []openapi.IncidentSummary
	err := s.readTx(ctx, func(tx *sql.Tx) error {
		var qErr error
		items, qErr = s.readIncidentList(ctx, tx, nodeID, status)
		return qErr
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"items": items}, nil
}

func (s *Service) IncidentDetail(ctx context.Context, id string) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	id = strings.TrimSpace(id)
	if id == "" {
		return nil, platform.Bad("缺少故障标识")
	}

	pol := s.readPolicy(ctx)

	var detail openapi.IncidentDetail
	err := s.readTx(ctx, func(tx *sql.Tx) error {
		var (
			incID         string
			version       int64
			nodeID        string
			manifestID    sql.NullString
			ruleKey       sql.NullString
			status        string
			openedAt      int64
			lastSeenAt    sql.NullInt64
			driftCount    int64
			latestProbeID sql.NullString
			closeReason   sql.NullString
			resolvedAt    sql.NullInt64
		)
		err := tx.QueryRowContext(ctx, `
			SELECT id, version, node_id, manifest_id, rule_key, status,
			       opened_at, last_seen_at, drift_count, latest_probe_id,
			       close_reason, resolved_at
			FROM incidents
			WHERE id = ?`,
			id,
		).Scan(
			&incID, &version, &nodeID, &manifestID, &ruleKey, &status,
			&openedAt, &lastSeenAt, &driftCount, &latestProbeID,
			&closeReason, &resolvedAt,
		)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return platform.NotFound("故障事件不存在")
			}
			return err
		}

		detail = openapi.IncidentDetail{
			IncidentId:      incID,
			Version:         version,
			NodeId:          nodeID,
			Status:          openapi.IncidentStatus(status),
			OpenedAt:        openedAt,
			MatchedMemories: make([]openapi.IncidentDetailAllOfMatchedMemories, 0),
		}

		if manifestID.Valid && strings.TrimSpace(manifestID.String) != "" {
			detail.ManifestId = openapi.PtrString(manifestID.String)
		}
		if ruleKey.Valid && strings.TrimSpace(ruleKey.String) != "" {
			detail.RuleKey = openapi.PtrString(ruleKey.String)
		}
		if lastSeenAt.Valid {
			detail.LastSeenAt = openapi.PtrInt64(lastSeenAt.Int64)
		}
		if driftCount > 0 {
			detail.DriftCount = openapi.PtrInt32(int32(driftCount))
		}
		if closeReason.Valid && strings.TrimSpace(closeReason.String) != "" {
			detail.CloseReason = openapi.PtrString(readCleanText(pol, closeReason.String))
		}
		if resolvedAt.Valid {
			detail.ResolvedAt = openapi.PtrInt64(resolvedAt.Int64)
		}

		if latestProbeID.Valid && strings.TrimSpace(latestProbeID.String) != "" {
			fallbackRule := ""
			if ruleKey.Valid {
				fallbackRule = ruleKey.String
			}
			obs, err := s.readObservation(ctx, tx, pol, latestProbeID.String, fallbackRule)
			if err != nil {
				return err
			}
			detail.LatestObservation = obs
		}

		memories, err := s.readMatchedMemories(ctx, tx, pol, incID)
		if err != nil {
			return err
		}
		detail.MatchedMemories = memories

		planRow, err := s.readCurrentPlan(ctx, tx, incID)
		if err != nil {
			return err
		}
		if planRow != nil {
			detail.CurrentPlan = &openapi.IncidentDetailAllOfCurrentPlan{
				PlanId:  planRow.planID,
				Version: planRow.version,
				Status:  openapi.PlanStatus(planRow.status),
			}
			execID, err := s.readPlanExecutionID(ctx, tx, planRow.planID)
			if err != nil {
				return err
			}
			if execID != "" {
				detail.ExecutionId = openapi.PtrString(execID)
			}
		}

		sessRC, err := s.readSessionRootCause(ctx, tx, incID)
		if err != nil {
			return err
		}
		if rc := readPickRootCause(pol, planRow, sessRC); rc != "" {
			detail.RootCause = openapi.PtrString(rc)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}
	return detail, nil
}

func (s *Service) Trace(ctx context.Context, id string) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	id = strings.TrimSpace(id)
	if id == "" {
		return nil, platform.Bad("缺少故障标识")
	}

	pol := s.readPolicy(ctx)

	var items []openapi.DiagnosticStep
	err := s.readTx(ctx, func(tx *sql.Tx) error {
		var exists int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM incidents WHERE id = ?`, id).Scan(&exists)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return platform.NotFound("故障事件不存在")
			}
			return err
		}

		items, err = s.readTraceSteps(ctx, tx, pol, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"items": items}, nil
}

func (s *Service) PlanDetail(ctx context.Context, id string) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	id = strings.TrimSpace(id)
	if id == "" {
		return nil, platform.Bad("缺少计划标识")
	}

	pol := s.readPolicy(ctx)

	var detail openapi.PlanDetail
	err := s.readTx(ctx, func(tx *sql.Tx) error {
		var (
			planID     string
			version    int64
			incidentID string
			nodeID     string
			status     string
			rootCause  string
			replacedBy sql.NullString
			execID     sql.NullString
		)
		err := tx.QueryRowContext(ctx, `
			SELECT p.id, p.version, p.incident_id, i.node_id,
			       p.status, p.root_cause, p.replaced_by, e.id
			FROM plans p
			JOIN incidents i ON i.id = p.incident_id
			LEFT JOIN executions e ON e.plan_id = p.id
			WHERE p.id = ?`,
			id,
		).Scan(
			&planID, &version, &incidentID, &nodeID,
			&status, &rootCause, &replacedBy, &execID,
		)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return platform.NotFound("修复计划不存在")
			}
			return err
		}

		actions, err := s.readPlanActions(ctx, tx, pol, planID)
		if err != nil {
			return err
		}

		detail = openapi.PlanDetail{
			PlanId:     planID,
			Version:    version,
			IncidentId: incidentID,
			NodeId:     nodeID,
			Status:     openapi.PlanStatus(status),
			RootCause:  readCleanText(pol, rootCause),
			Actions:    actions,
		}
		if replacedBy.Valid && strings.TrimSpace(replacedBy.String) != "" {
			detail.ReplacedBy = openapi.PtrString(replacedBy.String)
		}
		if execID.Valid && strings.TrimSpace(execID.String) != "" {
			detail.ExecutionId = openapi.PtrString(execID.String)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return detail, nil
}

func (s *Service) ExecutionDetail(ctx context.Context, id string) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	id = strings.TrimSpace(id)
	if id == "" {
		return nil, platform.Bad("缺少执行标识")
	}

	pol := s.readPolicy(ctx)

	var detail openapi.Execution
	err := s.readTx(ctx, func(tx *sql.Tx) error {
		var (
			execID          string
			planID          string
			nodeID          string
			incidentID      string
			incidentStatus  string
			ruleKey         sql.NullString
			phase           string
			currentSeqNo    sql.NullInt64
			precheckProbeID sql.NullString
			verifyProbeID   sql.NullString
			abortReason     sql.NullString
			createdAt       int64
			finishedAt      sql.NullInt64
			isolatedExecID  sql.NullString
			isolationReason sql.NullString
		)
		err := tx.QueryRowContext(ctx, `
			SELECT e.id, e.plan_id, i.node_id, i.id, i.status, i.rule_key,
			       e.phase, e.current_seq_no, e.precheck_probe_id, e.verify_probe_id,
			       e.abort_reason, e.created_at, e.finished_at,
			       nr.isolated_execution_id, nr.isolation_reason
			FROM executions e
			JOIN plans p ON p.id = e.plan_id
			JOIN incidents i ON i.id = p.incident_id
			LEFT JOIN node_runtime nr ON nr.node_id = i.node_id
			WHERE e.id = ?`,
			id,
		).Scan(
			&execID, &planID, &nodeID, &incidentID, &incidentStatus, &ruleKey,
			&phase, &currentSeqNo, &precheckProbeID, &verifyProbeID,
			&abortReason, &createdAt, &finishedAt,
			&isolatedExecID, &isolationReason,
		)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return platform.NotFound("执行记录不存在")
			}
			return err
		}

		steps, err := s.readExecutionSteps(ctx, tx, pol, execID)
		if err != nil {
			return err
		}

		nodeIsolated := isolatedExecID.Valid && strings.TrimSpace(isolatedExecID.String) != ""
		detail = openapi.Execution{
			ExecutionId:    execID,
			PlanId:         planID,
			NodeId:         nodeID,
			IncidentId:     incidentID,
			IncidentStatus: openapi.IncidentStatus(incidentStatus),
			Phase:          openapi.ExecutionPhase(phase),
			NodeIsolated:   nodeIsolated,
			Steps:          steps,
			CreatedAt:      openapi.PtrInt64(createdAt),
		}

		if nodeIsolated {
			detail.IsolatedExecutionId = openapi.PtrString(isolatedExecID.String)
			if isolationReason.Valid && strings.TrimSpace(isolationReason.String) != "" {
				detail.IsolationReason = openapi.PtrString(readCleanText(pol, isolationReason.String))
			}
		}
		if abortReason.Valid && strings.TrimSpace(abortReason.String) != "" {
			detail.AbortReason = openapi.PtrString(readCleanText(pol, abortReason.String))
		}
		if currentSeqNo.Valid && currentSeqNo.Int64 > 0 {
			detail.CurrentSeqNo = openapi.PtrInt32(int32(currentSeqNo.Int64))
		}
		if finishedAt.Valid {
			detail.FinishedAt = openapi.PtrInt64(finishedAt.Int64)
		}

		fallbackRule := ""
		if ruleKey.Valid {
			fallbackRule = ruleKey.String
		}

		if precheckProbeID.Valid && strings.TrimSpace(precheckProbeID.String) != "" {
			obs, err := s.readObservation(ctx, tx, pol, precheckProbeID.String, fallbackRule)
			if err != nil {
				return err
			}
			detail.Precheck = obs
		}
		if verifyProbeID.Valid && strings.TrimSpace(verifyProbeID.String) != "" {
			obs, err := s.readObservation(ctx, tx, pol, verifyProbeID.String, fallbackRule)
			if err != nil {
				return err
			}
			detail.Verification = obs
		}

		return nil
	})
	if err != nil {
		return nil, err
	}
	return detail, nil
}

func (s *Service) readTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(tx)
}

func (s *Service) readPolicy(ctx context.Context) security.Policy {
	pol, _ := s.Policy(ctx)
	if pol.MaxBytes <= 0 {
		pol.MaxBytes = 65536
	}
	return pol
}

func readCleanOutput(pol security.Policy, text string) string {
	if text == "" {
		return ""
	}
	if pol.MaxBytes <= 0 {
		pol.MaxBytes = 65536
	}
	return pol.Clean(text)
}

func readCleanText(pol security.Policy, text string) string {
	if text == "" {
		return ""
	}
	if pol.MaxBytes < 65536 {
		pol.MaxBytes = 65536
	}
	return pol.Clean(text)
}

func readNonNilExpected(v any) any {
	if v == nil {
		return ""
	}
	return v
}

func readSanitizeValue(pol security.Policy, v any) any {
	switch x := v.(type) {
	case string:
		return readCleanText(pol, x)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = readSanitizeValue(pol, item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = readSanitizeValue(pol, val)
		}
		return out
	default:
		return v
	}
}

func readJSONFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	case float32:
		f := float64(n)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case int:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

func (s *Service) readOverviewNodes(ctx context.Context, tx *sql.Tx) (int32, int32, []string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, health_status, host_key_mismatch
		FROM nodes
		WHERE removed_at IS NULL
		ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return 0, 0, nil, err
	}
	defer rows.Close()

	var total, healthy int32
	mismatch := make([]string, 0)
	for rows.Next() {
		var (
			id              string
			healthStatus    string
			hostKeyMismatch int
		)
		if err := rows.Scan(&id, &healthStatus, &hostKeyMismatch); err != nil {
			return 0, 0, nil, err
		}
		total++
		if hostKeyMismatch != 0 {
			mismatch = append(mismatch, id)
		} else if healthStatus == string(openapi.ONLINE) {
			healthy++
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, nil, err
	}
	return total, healthy, mismatch, nil
}

func (s *Service) readOverviewResources(ctx context.Context, tx *sql.Tx, activeNodes int) ([]openapi.OverviewResourcesInner, error) {
	resources := make([]openapi.OverviewResourcesInner, 0)
	if activeNodes <= 0 {
		return resources, nil
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT p.node_id, p.evidence_json, COALESCE(p.finished_at, p.started_at)
		FROM probe_runs p
		JOIN nodes n ON n.id = p.node_id
		WHERE n.removed_at IS NULL
		  AND p.status = 'Succeeded'
		  AND p.evidence_json LIKE '%"resource:%'
		ORDER BY COALESCE(p.finished_at, p.started_at) DESC, p.started_at DESC, p.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	latest := make(map[readNodeMetricKey]openapi.OverviewResourcesInner)
	maxEntries := activeNodes * 2

	for rows.Next() {
		var (
			nodeID     string
			evidence   string
			observedAt int64
		)
		if err := rows.Scan(&nodeID, &evidence, &observedAt); err != nil {
			return nil, err
		}

		var ev readProbeEvidence
		if err := json.Unmarshal([]byte(evidence), &ev); err != nil {
			continue
		}

		probeMetrics := make(map[string]float64, 2)
		for _, obs := range ev.Observations {
			if !strings.HasPrefix(obs.RuleKey, "resource:") {
				continue
			}
			actualMap, ok := obs.Actual.(map[string]any)
			if !ok {
				continue
			}
			for _, metric := range []string{"disk_percent", "mem_percent"} {
				rawVal, exists := actualMap[metric]
				if !exists {
					continue
				}
				val, ok := readJSONFloat(rawVal)
				if !ok {
					continue
				}
				if prev, dup := probeMetrics[metric]; !dup || val > prev {
					probeMetrics[metric] = val
				}
			}
		}

		for metric, val := range probeMetrics {
			key := readNodeMetricKey{nodeID: nodeID, metric: metric}
			if _, exists := latest[key]; exists {
				continue
			}
			latest[key] = openapi.OverviewResourcesInner{
				NodeId:     nodeID,
				Metric:     metric,
				Unit:       "%",
				Value:      float32(val),
				ObservedAt: observedAt,
			}
		}

		if len(latest) >= maxEntries {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for _, item := range latest {
		resources = append(resources, item)
	}
	sort.Slice(resources, func(i, j int) bool {
		if resources[i].NodeId != resources[j].NodeId {
			return resources[i].NodeId < resources[j].NodeId
		}
		return resources[i].Metric < resources[j].Metric
	})
	return resources, nil
}

func (s *Service) readOverviewIncidents(ctx context.Context, tx *sql.Tx) ([]openapi.IncidentSummary, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, version, node_id, manifest_id, rule_key, status,
		       opened_at, last_seen_at, drift_count
		FROM incidents
		ORDER BY CASE WHEN status <> 'Resolved' THEN 0 ELSE 1 END ASC,
		         COALESCE(last_seen_at, opened_at) DESC,
		         opened_at DESC,
		         id DESC
		LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return readScanIncidentSummaries(rows)
}

func (s *Service) readIncidentList(ctx context.Context, tx *sql.Tx, nodeID, status string) ([]openapi.IncidentSummary, error) {
	query := `
		SELECT id, version, node_id, manifest_id, rule_key, status,
		       opened_at, last_seen_at, drift_count
		FROM incidents`
	clauses := make([]string, 0, 2)
	args := make([]any, 0, 2)
	if nodeID != "" {
		clauses = append(clauses, "node_id = ?")
		args = append(args, nodeID)
	}
	if status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, status)
	}
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY COALESCE(last_seen_at, opened_at) DESC, opened_at DESC, id DESC"

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return readScanIncidentSummaries(rows)
}

func readScanIncidentSummaries(rows *sql.Rows) ([]openapi.IncidentSummary, error) {
	items := make([]openapi.IncidentSummary, 0)
	for rows.Next() {
		var (
			id         string
			version    int64
			nodeID     string
			manifestID sql.NullString
			ruleKey    sql.NullString
			status     string
			openedAt   int64
			lastSeenAt sql.NullInt64
			driftCount int64
		)
		if err := rows.Scan(
			&id, &version, &nodeID, &manifestID, &ruleKey, &status,
			&openedAt, &lastSeenAt, &driftCount,
		); err != nil {
			return nil, err
		}

		item := openapi.IncidentSummary{
			IncidentId: id,
			Version:    version,
			NodeId:     nodeID,
			Status:     openapi.IncidentStatus(status),
			OpenedAt:   openedAt,
		}
		if manifestID.Valid && strings.TrimSpace(manifestID.String) != "" {
			item.ManifestId = openapi.PtrString(manifestID.String)
		}
		if ruleKey.Valid && strings.TrimSpace(ruleKey.String) != "" {
			item.RuleKey = openapi.PtrString(ruleKey.String)
		}
		if lastSeenAt.Valid {
			item.LastSeenAt = openapi.PtrInt64(lastSeenAt.Int64)
		}
		if driftCount > 0 {
			item.DriftCount = openapi.PtrInt32(int32(driftCount))
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func (s *Service) readObservation(ctx context.Context, tx *sql.Tx, pol security.Policy, probeID, fallbackRuleKey string) (*openapi.Observation, error) {
	var (
		id         string
		status     string
		evidence   string
		probeErr   sql.NullString
		startedAt  int64
		finishedAt sql.NullInt64
	)
	err := tx.QueryRowContext(ctx, `
		SELECT id, status, evidence_json, error, started_at, finished_at
		FROM probe_runs
		WHERE id = ?`,
		probeID,
	).Scan(&id, &status, &evidence, &probeErr, &startedAt, &finishedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}

	observedAt := startedAt
	if finishedAt.Valid {
		observedAt = finishedAt.Int64
	}

	var ev readProbeEvidence
	_ = json.Unmarshal([]byte(evidence), &ev)

	diffs := make([]openapi.ProbeDifference, 0)
	for _, obs := range ev.Observations {
		if obs.Error != nil && strings.TrimSpace(*obs.Error) != "" {
			errMsg := readCleanText(pol, *obs.Error)
			diffs = append(diffs, openapi.ProbeDifference{
				RuleKey:  obs.RuleKey,
				Expected: readSanitizeValue(pol, readNonNilExpected(obs.Expected)),
				Error:    openapi.PtrString(errMsg),
			})
			continue
		}
		if !obs.Drifted {
			continue
		}
		diffs = append(diffs, openapi.ProbeDifference{
			RuleKey:  obs.RuleKey,
			Expected: readSanitizeValue(pol, readNonNilExpected(obs.Expected)),
			Actual:   readSanitizeValue(pol, obs.Actual),
		})
	}

	if status != "Succeeded" && len(diffs) == 0 {
		ruleKey := strings.TrimSpace(fallbackRuleKey)
		if ruleKey == "" {
			ruleKey = "probe"
		}
		errMsg := "探测采集失败"
		if probeErr.Valid && strings.TrimSpace(probeErr.String) != "" {
			errMsg = readCleanText(pol, probeErr.String)
		} else if status == "Timeout" {
			errMsg = "探测超时"
		}
		diffs = append(diffs, openapi.ProbeDifference{
			RuleKey:  ruleKey,
			Expected: "converged",
			Error:    openapi.PtrString(errMsg),
		})
	}

	return &openapi.Observation{
		ProbeId:     id,
		ObservedAt:  observedAt,
		Differences: diffs,
	}, nil
}

func (s *Service) readMatchedMemories(ctx context.Context, tx *sql.Tx, pol security.Policy, incidentID string) ([]openapi.IncidentDetailAllOfMatchedMemories, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT sm.memory_id, sm.snapshot_json, COALESCE(m.root_cause, '')
		FROM session_memories sm
		JOIN diagnosis_sessions ds ON ds.id = sm.session_id
		LEFT JOIN memories m ON m.id = sm.memory_id
		WHERE ds.incident_id = ?
		ORDER BY sm.created_at ASC, ds.created_at ASC, sm.session_id ASC, sm.memory_id ASC`,
		incidentID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]openapi.IncidentDetailAllOfMatchedMemories, 0)
	indexByID := make(map[string]int)
	for rows.Next() {
		var memID, snapJSON, fallbackRC string
		if err := rows.Scan(&memID, &snapJSON, &fallbackRC); err != nil {
			return nil, err
		}

		var snap readMemorySnapshot
		_ = json.Unmarshal([]byte(snapJSON), &snap)

		rc := strings.TrimSpace(snap.RootCause)
		if rc == "" {
			rc = strings.TrimSpace(fallbackRC)
		}
		rc = readCleanText(pol, rc)

		if idx, exists := indexByID[memID]; exists {
			items[idx].RootCause = rc
			continue
		}
		indexByID[memID] = len(items)
		items = append(items, openapi.IncidentDetailAllOfMatchedMemories{
			MemoryId:  memID,
			RootCause: rc,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func (s *Service) readCurrentPlan(ctx context.Context, tx *sql.Tx, incidentID string) (*readPlanRow, error) {
	var row readPlanRow
	err := tx.QueryRowContext(ctx, `
		SELECT id, session_id, version, status, root_cause, created_at
		FROM plans
		WHERE incident_id = ?
		ORDER BY CASE WHEN status = 'Pending' THEN 0 ELSE 1 END ASC,
		         version DESC,
		         created_at DESC,
		         id DESC
		LIMIT 1`,
		incidentID,
	).Scan(&row.planID, &row.sessionID, &row.version, &row.status, &row.rootCause, &row.createdAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

func (s *Service) readPlanExecutionID(ctx context.Context, tx *sql.Tx, planID string) (string, error) {
	var execID string
	err := tx.QueryRowContext(ctx, `SELECT id FROM executions WHERE plan_id = ?`, planID).Scan(&execID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return execID, nil
}

func (s *Service) readSessionRootCause(ctx context.Context, tx *sql.Tx, incidentID string) (*readSessionRootCauseRow, error) {
	var row readSessionRootCauseRow
	err := tx.QueryRowContext(ctx, `
		SELECT id, root_cause, COALESCE(finished_at, created_at)
		FROM diagnosis_sessions
		WHERE incident_id = ?
		  AND root_cause IS NOT NULL
		  AND TRIM(root_cause) <> ''
		ORDER BY COALESCE(finished_at, created_at) DESC, created_at DESC, id DESC
		LIMIT 1`,
		incidentID,
	).Scan(&row.sessionID, &row.rootCause, &row.updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

func readPickRootCause(pol security.Policy, planRow *readPlanRow, sessRow *readSessionRootCauseRow) string {
	planRC := ""
	if planRow != nil {
		planRC = strings.TrimSpace(planRow.rootCause)
	}
	sessRC := ""
	if sessRow != nil {
		sessRC = strings.TrimSpace(sessRow.rootCause)
	}

	switch {
	case planRC == "" && sessRC == "":
		return ""
	case planRC == "":
		return readCleanText(pol, sessRC)
	case sessRC == "":
		return readCleanText(pol, planRC)
	case sessRow.sessionID != planRow.sessionID && sessRow.updatedAt > planRow.createdAt:
		return readCleanText(pol, sessRC)
	default:
		return readCleanText(pol, planRC)
	}
}

func (s *Service) readTraceSteps(ctx context.Context, tx *sql.Tx, pol security.Policy, incidentID string) ([]openapi.DiagnosticStep, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT st.session_id, st.step_no, st.completion,
		       st.tool_calls_json, st.redacted_observation, st.created_at
		FROM diagnostic_steps st
		JOIN diagnosis_sessions ds ON ds.id = st.session_id
		WHERE ds.incident_id = ?
		ORDER BY ds.created_at ASC, st.session_id ASC, st.step_no ASC`,
		incidentID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]openapi.DiagnosticStep, 0)
	for rows.Next() {
		var (
			sessionID   string
			stepNo      int64
			completion  sql.NullString
			toolCallsJS string
			observation sql.NullString
			createdAt   int64
		)
		if err := rows.Scan(
			&sessionID, &stepNo, &completion,
			&toolCallsJS, &observation, &createdAt,
		); err != nil {
			return nil, err
		}

		step := openapi.DiagnosticStep{
			SessionId: sessionID,
			StepNo:    int32(stepNo),
			CreatedAt: createdAt,
		}

		summary := ""
		if completion.Valid && strings.TrimSpace(completion.String) != "" {
			summary = readCleanText(pol, completion.String)
		} else if observation.Valid && strings.TrimSpace(observation.String) != "" {
			summary = readCleanText(pol, observation.String)
		}
		if summary != "" {
			step.Summary = openapi.PtrString(summary)
		}

		if toolCalls := readProjectToolCalls(pol, toolCallsJS); len(toolCalls) > 0 {
			step.ToolCalls = toolCalls
		}

		items = append(items, step)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func readProjectToolCalls(pol security.Policy, rawJSON string) []openapi.DiagnosticToolCall {
	if strings.TrimSpace(rawJSON) == "" {
		return nil
	}
	var rawCalls []readToolCallRaw
	if err := json.Unmarshal([]byte(rawJSON), &rawCalls); err != nil || len(rawCalls) == 0 {
		return nil
	}

	out := make([]openapi.DiagnosticToolCall, 0, len(rawCalls))
	for _, raw := range rawCalls {
		tc := openapi.DiagnosticToolCall{
			ToolCallId: raw.ToolCallId,
			ToolName:   raw.ToolName,
		}
		if raw.RedactedOutput != nil {
			tc.RedactedOutput = openapi.PtrString(readCleanOutput(pol, *raw.RedactedOutput))
		}
		if len(raw.CommandReviews) > 0 {
			reviews := make([]openapi.CommandReview, 0, len(raw.CommandReviews))
			for _, rev := range raw.CommandReviews {
				cr := openapi.CommandReview{
					Command:     readCleanText(pol, rev.Command),
					ReviewLayer: rev.ReviewLayer,
					Allowed:     rev.Allowed,
				}
				if rev.SecurityLevel != nil {
					if lvl := readSecurityLevel(*rev.SecurityLevel); lvl != "" {
						cr.SecurityLevel = openapi.PtrString(lvl)
					}
				}
				if rev.RejectionReason != nil && strings.TrimSpace(*rev.RejectionReason) != "" {
					cr.RejectionReason = openapi.PtrString(readCleanText(pol, *rev.RejectionReason))
				}
				reviews = append(reviews, cr)
			}
			tc.CommandReviews = reviews
		}
		out = append(out, tc)
	}
	return out
}

func readSecurityLevel(level string) string {
	switch strings.TrimSpace(level) {
	case "READ_ONLY", "MUTATING", "DESTRUCTIVE":
		return strings.TrimSpace(level)
	default:
		return ""
	}
}

func (s *Service) readPlanActions(ctx context.Context, tx *sql.Tx, pol security.Policy, planID string) ([]openapi.PlanAction, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT seq_no, description, command, risk_level
		FROM plan_actions
		WHERE plan_id = ?
		ORDER BY seq_no ASC`,
		planID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	actions := make([]openapi.PlanAction, 0)
	for rows.Next() {
		var (
			seqNo       int64
			description string
			command     string
			riskLevel   string
		)
		if err := rows.Scan(&seqNo, &description, &command, &riskLevel); err != nil {
			return nil, err
		}
		actions = append(actions, openapi.PlanAction{
			SeqNo:       int32(seqNo),
			Description: readCleanText(pol, description),
			Command:     readCleanText(pol, command),
			RiskLevel:   riskLevel,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return actions, nil
}

func (s *Service) readExecutionSteps(ctx context.Context, tx *sql.Tx, pol security.Policy, executionID string) ([]openapi.ExecutionStep, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT seq_no, status, exit_code, redacted_output, finished_at
		FROM action_results
		WHERE execution_id = ?
		ORDER BY seq_no ASC`,
		executionID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	steps := make([]openapi.ExecutionStep, 0)
	for rows.Next() {
		var (
			seqNo          int64
			status         string
			exitCode       sql.NullInt64
			redactedOutput sql.NullString
			finishedAt     sql.NullInt64
		)
		if err := rows.Scan(&seqNo, &status, &exitCode, &redactedOutput, &finishedAt); err != nil {
			return nil, err
		}
		step := openapi.ExecutionStep{
			SeqNo:  int32(seqNo),
			Status: status,
		}
		if exitCode.Valid {
			step.ExitCode = openapi.PtrInt32(int32(exitCode.Int64))
		}
		if redactedOutput.Valid {
			step.RedactedOutput = openapi.PtrString(readCleanOutput(pol, redactedOutput.String))
		}
		if finishedAt.Valid {
			step.FinishedAt = openapi.PtrInt64(finishedAt.Int64)
		}
		steps = append(steps, step)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return steps, nil
}
