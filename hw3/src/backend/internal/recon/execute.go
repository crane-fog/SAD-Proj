package recon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"simple-ops/internal/openapi"
	"simple-ops/internal/platform"
	"simple-ops/internal/security"
)

// Execute runs an approved remediation execution claimed by the scheduler.
// The scheduler owns task claiming, lock heartbeating, lock release, outbox completion,
// and startup recovery; Execute owns fencing verification, prechecks, step preconditions,
// static safety enforcement, DispatchIntent persistence before SSH, strict fail-fast,
// safe uncertainty isolation, verification, declarative incident closure, and distillation enqueueing.
func (s *Service) Execute(ctx context.Context, taskID, executionID string, token int64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(taskID) == "" || strings.TrimSpace(executionID) == "" || token <= 0 {
		return platform.Bad("执行任务参数无效")
	}

	pol, llmConfigured := s.loadExecPolicy(ctx)

	snap, proceed, err := s.beginExecutionTx(ctx, taskID, executionID, token, pol)
	if err != nil || !proceed {
		return err
	}

	proceed, err = s.runPrecheck(ctx, taskID, snap, token, pol)
	if err != nil || !proceed {
		return err
	}

	allSucceeded, err := s.runSteps(ctx, taskID, snap, token, pol, llmConfigured)
	if err != nil || !allSucceeded {
		return err
	}

	return s.finishExecution(ctx, taskID, snap, token, pol)
}

func (s *Service) loadExecPolicy(ctx context.Context) (security.Policy, bool) {
	polCtx := ctx
	var cancel context.CancelFunc
	if polCtx.Err() != nil {
		polCtx, cancel = freshBackgroundCtx()
		defer cancel()
	}
	pol, err := s.Policy(polCtx)
	return normalizeExecPolicy(pol), err == nil
}

func (s *Service) runPrecheck(
	ctx context.Context,
	taskID string,
	snap execSnapshot,
	token int64,
	pol security.Policy,
) (bool, error) {
	if ctx.Err() != nil {
		err := s.abortPrecheckTx(taskID, snap, token, pol, "", false, contextAbortReason(ctx.Err()), map[string]any{
			"error": cleanText(pol, ctx.Err().Error()),
		})
		return false, err
	}

	if snap.ManifestID != "" {
		return s.runManifestPrecheck(ctx, taskID, snap, token, pol)
	}
	return s.runSSHPrecheck(ctx, taskID, snap, token, pol)
}

func (s *Service) runManifestPrecheck(
	ctx context.Context,
	taskID string,
	snap execSnapshot,
	token int64,
	pol security.Policy,
) (bool, error) {
	probeCtx, cancel := context.WithTimeout(ctx, time.Duration(pol.TimeoutSec)*time.Second)
	report, probeErr := s.Probe(probeCtx, snap.ManifestID, snap.ManifestVersion, "PreCheck")
	cancel()

	if probeErr != nil || report.Status != "Succeeded" {
		reason := classifyProbeFailureReason(ctx, report.Status, probeErr, "PreCheck")
		extra := buildProbeFailureDetail(pol, report, probeErr)
		err := s.abortPrecheckTx(taskID, snap, token, pol, report.ProbeId, false, reason, extra)
		return false, err
	}

	valid, found, converged := evaluateSnapshotForRule(
		report,
		snap.ManifestID,
		snap.ManifestVersion,
		snap.NodeID,
		snap.RuleKey,
		platform.Now(),
	)
	if !valid {
		err := s.abortPrecheckTx(taskID, snap, token, pol, report.ProbeId, false, "PreCheckSnapshotInvalid", map[string]any{
			"probe_status": report.Status,
			"rule_key":     snap.RuleKey,
		})
		return false, err
	}
	if !found {
		err := s.abortPrecheckTx(taskID, snap, token, pol, report.ProbeId, true, "RuleNotFound", map[string]any{
			"rule_key": snap.RuleKey,
		})
		return false, err
	}
	if converged {
		err := s.completePrecheckSelfHealedTx(taskID, snap, token, report.ProbeId)
		return false, err
	}

	if ctx.Err() != nil {
		err := s.abortPrecheckTx(taskID, snap, token, pol, report.ProbeId, true, contextAbortReason(ctx.Err()), map[string]any{
			"error": cleanText(pol, ctx.Err().Error()),
		})
		return false, err
	}

	entered, err := s.transitionPrecheckToRunningTx(ctx, taskID, snap, token, pol, report.ProbeId)
	if err != nil && ctx.Err() != nil {
		cleanErr := s.abortPrecheckTx(taskID, snap, token, pol, report.ProbeId, true, contextAbortReason(ctx.Err()), map[string]any{
			"error": cleanText(pol, ctx.Err().Error()),
		})
		return false, cleanErr
	}
	return entered, err
}

func (s *Service) runSSHPrecheck(
	ctx context.Context,
	taskID string,
	snap execSnapshot,
	token int64,
	pol security.Policy,
) (bool, error) {
	sshCtx, cancel := context.WithTimeout(ctx, time.Duration(pol.TimeoutSec)*time.Second)
	res, sshErr := s.RunSSH(sshCtx, snap.NodeID, "true", pol.MaxBytes)
	cancel()

	if sshErr != nil || res.ExitCode != 0 {
		reason := "SSHPreCheckFailed"
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(sshErr, context.Canceled) {
			reason = "ContextCanceled"
		} else if errors.Is(sshErr, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			reason = "PreCheckTimeout"
		}
		err := s.abortPrecheckTx(taskID, snap, token, pol, "", false, reason, map[string]any{
			"exit_code": res.ExitCode,
			"output":    combineSSHOutputAndErr(pol, res.Output, sshErr),
		})
		return false, err
	}

	if ctx.Err() != nil {
		err := s.abortPrecheckTx(taskID, snap, token, pol, "", false, contextAbortReason(ctx.Err()), map[string]any{
			"error": cleanText(pol, ctx.Err().Error()),
		})
		return false, err
	}

	entered, err := s.transitionPrecheckToRunningTx(ctx, taskID, snap, token, pol, "")
	if err != nil && ctx.Err() != nil {
		cleanErr := s.abortPrecheckTx(taskID, snap, token, pol, "", false, contextAbortReason(ctx.Err()), map[string]any{
			"error": cleanText(pol, ctx.Err().Error()),
		})
		return false, cleanErr
	}
	return entered, err
}

func (s *Service) runSteps(
	ctx context.Context,
	taskID string,
	snap execSnapshot,
	token int64,
	pol security.Policy,
	llmConfigured bool,
) (bool, error) {
	for i, act := range snap.Actions {
		if ctx.Err() != nil {
			err := s.abortRunningBeforeDispatchTx(taskID, snap, token, pol, i, contextAbortReason(ctx.Err()), "", nil, map[string]any{
				"error": cleanText(pol, ctx.Err().Error()),
			})
			return false, err
		}

		preAudit, preOK, err := s.runOptionalStepPrecondition(ctx, taskID, snap, token, pol, llmConfigured, i)
		if err != nil || !preOK {
			return false, err
		}

		// Re-enforce static safety gate on each action command right before dispatch.
		staticRev := security.Static(act.Command)
		if !staticRev.Allowed {
			reasonText := cleanText(pol, staticRev.GetRejectionReason())
			if reasonText == "" {
				reasonText = "命令未通过静态破坏性安全检查"
			}
			err := s.abortRunningBeforeDispatchTx(taskID, snap, token, pol, i, "StaticSafetyBlocked", reasonText, preAudit, map[string]any{
				"command":          cleanText(pol, act.Command),
				"review_layer":     staticRev.ReviewLayer,
				"security_level":   staticRev.GetSecurityLevel(),
				"rejection_reason": reasonText,
			})
			return false, err
		}

		if ctx.Err() != nil {
			err := s.abortRunningBeforeDispatchTx(taskID, snap, token, pol, i, contextAbortReason(ctx.Err()), "", preAudit, map[string]any{
				"error": cleanText(pol, ctx.Err().Error()),
			})
			return false, err
		}

		dispatched, aborted, err := s.commitDispatchIntentTx(ctx, taskID, snap, token, pol, i, preAudit)
		if err != nil {
			if errors.Is(err, errExecFencingLost) {
				return false, nil
			}
			if ctx.Err() != nil {
				// RunSSH has not been invoked yet; clean up any boundary DispatchIntent as Skipped.
				cleanErr := s.abortRunningBeforeDispatchTx(taskID, snap, token, pol, i, contextAbortReason(ctx.Err()), "", preAudit, map[string]any{
					"error": cleanText(pol, ctx.Err().Error()),
				})
				return false, cleanErr
			}
			return false, err
		}
		if aborted || !dispatched {
			return false, nil
		}

		// Execute the approved command over SSH outside any database transaction.
		sshCtx, cancel := context.WithTimeout(ctx, time.Duration(pol.TimeoutSec)*time.Second)
		res, sshErr := s.RunSSH(sshCtx, snap.NodeID, act.Command, pol.MaxBytes)
		cancel()

		if sshErr == nil && res.ExitCode == 0 {
			held, err := s.recordActionSucceededTx(taskID, snap, token, pol, i, res.Output)
			if err != nil {
				return false, err
			}
			if !held {
				uErr := s.recordUncertainTx(
					taskID, snap, token, pol, i,
					"FencingLost",
					fmt.Sprintf("步骤 %d 已下发后节点执行权丢失，远端命令结果未知，需管理员人工核查", act.SeqNo),
					res.Output,
					"ExecutionFencingLost",
					true,
					map[string]any{"exit_code": 0},
				)
				return false, uErr
			}
			continue
		}

		if sshErr == nil && res.ExitCode != 0 {
			// Strict fail-fast: record PartialFailed, Skipped remaining steps, Escalated, no node isolation.
			held, err := s.recordPartialFailedTx(taskID, snap, token, pol, i, res.ExitCode, res.Output)
			if err != nil {
				return false, err
			}
			if !held {
				uErr := s.recordUncertainTx(
					taskID, snap, token, pol, i,
					"FencingLost",
					fmt.Sprintf("步骤 %d 已下发后节点执行权丢失，远端命令结果未知，需管理员人工核查", act.SeqNo),
					res.Output,
					"ExecutionFencingLost",
					true,
					map[string]any{"exit_code": res.ExitCode},
				)
				return false, uErr
			}
			// A nonzero exit may have left a partial change. Collect evidence
			// separately; it must not turn a failed command into a success.
			if snap.ManifestID != "" {
				report, e := s.Probe(ctx, snap.ManifestID, snap.ManifestVersion, "Manual")
				if e == nil {
					e = s.Tx(ctx, func(tx *sql.Tx) error {
						if _, err := tx.Exec("UPDATE executions SET verify_probe_id=? WHERE id=? AND phase='PartialFailed' AND fencing_token=?", report.ProbeId, snap.ExecutionID, token); err != nil {
							return err
						}
						if report.Status == "Succeeded" {
							_, err := tx.Exec("UPDATE incidents SET latest_probe_id=? WHERE id=? AND status='Escalated'", report.ProbeId, snap.IncidentID)
							return err
						}
						return nil
					})
				}
				if e != nil {
					return false, e
				}
			}
			return false, nil
		}

		// sshErr != nil: distinguish failure strictly before dispatch vs uncertain after dispatch.
		uncertain := res.Started || len(res.Output) > 0
		if !uncertain {
			abortReason := "SSHNotStarted"
			if errors.Is(ctx.Err(), context.Canceled) || errors.Is(sshErr, context.Canceled) {
				abortReason = "ContextCanceled"
			} else if errors.Is(sshErr, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				abortReason = "SSHConnectTimeout"
			}
			held, err := s.recordPreDispatchAbortTx(taskID, snap, token, pol, i, abortReason, sshErr)
			if err != nil {
				return false, err
			}
			if !held {
				uErr := s.recordUncertainTx(
					taskID, snap, token, pol, i,
					"FencingLost",
					fmt.Sprintf("步骤 %d 执行期间节点执行权丢失，需管理员人工核查", act.SeqNo),
					combineSSHOutputAndErr(pol, res.Output, sshErr),
					"ExecutionFencingLost",
					true,
					map[string]any{"started": false, "error": cleanText(pol, sshErr.Error())},
				)
				return false, uErr
			}
			return false, nil
		}

		// Uncertain outcome after dispatch: MUST persist with fresh background context (never retry).
		abortReason, isolationReason := classifyUncertainReason(ctx, sshErr, act.SeqNo)
		uErr := s.recordUncertainTx(
			taskID, snap, token, pol, i,
			abortReason,
			isolationReason,
			combineSSHOutputAndErr(pol, res.Output, sshErr),
			"ExecutionTimeoutUncertain",
			false,
			map[string]any{
				"started": res.Started,
				"error":   cleanText(pol, sshErr.Error()),
			},
		)
		return false, uErr
	}

	return true, nil
}

func (s *Service) runOptionalStepPrecondition(
	ctx context.Context,
	taskID string,
	snap execSnapshot,
	token int64,
	pol security.Policy,
	llmConfigured bool,
	stepIndex int,
) (*execPreconditionAudit, bool, error) {
	act := snap.Actions[stepIndex]

	preCmd, hasPre, parseErr := parseStepPrecondition(act.PreconditionsJSON)
	if parseErr != nil {
		err := s.abortRunningBeforeDispatchTx(taskID, snap, token, pol, stepIndex, "PreconditionInvalid", parseErr.Error(), nil, map[string]any{
			"error": cleanText(pol, parseErr.Error()),
		})
		return nil, false, err
	}
	if !hasPre {
		return nil, true, nil
	}

	// Layer 1 static safety gate on precondition command.
	staticRev := security.Static(preCmd)
	if !staticRev.Allowed {
		reasonText := cleanText(pol, staticRev.GetRejectionReason())
		if reasonText == "" {
			reasonText = "步骤前置条件命令命中静态破坏性安全拦截"
		}
		audit := execPreconditionAudit{
			Command:         cleanText(pol, firstNonEmpty(staticRev.Command, preCmd)),
			ReviewLayer:     firstNonEmpty(staticRev.ReviewLayer, "Static"),
			SecurityLevel:   staticRev.GetSecurityLevel(),
			RejectionReason: reasonText,
			Allowed:         false,
		}
		err := s.abortRunningBeforeDispatchTx(taskID, snap, token, pol, stepIndex, "PreconditionReviewDenied", reasonText, &audit, map[string]any{
			"precondition_command": audit.Command,
			"rejection_reason":     reasonText,
		})
		return nil, false, err
	}

	// Layer 2 independent semantic read-only review (fail-closed if LLM policy is unconfigured).
	if !llmConfigured {
		reasonText := "模型安全策略未配置，拒绝执行步骤前置条件命令"
		audit := execPreconditionAudit{
			Command:         cleanText(pol, preCmd),
			ReviewLayer:     "LLM",
			RejectionReason: reasonText,
			Allowed:         false,
		}
		err := s.abortRunningBeforeDispatchTx(taskID, snap, token, pol, stepIndex, "PreconditionReviewDenied", reasonText, &audit, map[string]any{
			"precondition_command": audit.Command,
			"rejection_reason":     reasonText,
		})
		return nil, false, err
	}

	reviewCtx, cancel := context.WithTimeout(ctx, time.Duration(pol.TimeoutSec)*time.Second)
	rev := s.Review(reviewCtx, pol, preCmd)
	cancel()

	allowed := rev.Allowed && rev.ReviewLayer == "LLM" && rev.GetSecurityLevel() == "READ_ONLY"
	audit := execPreconditionAudit{
		Command:         cleanText(pol, firstNonEmpty(rev.Command, preCmd)),
		ReviewLayer:     firstNonEmpty(rev.ReviewLayer, "LLM"),
		SecurityLevel:   rev.GetSecurityLevel(),
		RejectionReason: cleanText(pol, rev.GetRejectionReason()),
		Allowed:         allowed,
	}
	if !allowed {
		reasonText := audit.RejectionReason
		if reasonText == "" {
			reasonText = "步骤前置条件命令未通过只读安全审查"
		}
		audit.RejectionReason = reasonText
		err := s.abortRunningBeforeDispatchTx(taskID, snap, token, pol, stepIndex, "PreconditionReviewDenied", reasonText, &audit, map[string]any{
			"precondition_command": audit.Command,
			"rejection_reason":     reasonText,
		})
		return nil, false, err
	}

	if ctx.Err() != nil {
		err := s.abortRunningBeforeDispatchTx(taskID, snap, token, pol, stepIndex, contextAbortReason(ctx.Err()), "", &audit, map[string]any{
			"error": cleanText(pol, ctx.Err().Error()),
		})
		return nil, false, err
	}

	// Execute reviewed read-only precondition command; exit code 0 required.
	sshCtx, cancel := context.WithTimeout(ctx, time.Duration(pol.TimeoutSec)*time.Second)
	preRes, preErr := s.RunSSH(sshCtx, snap.NodeID, preCmd, pol.MaxBytes)
	cancel()

	if preErr != nil {
		reason := "PreconditionError"
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(preErr, context.Canceled) {
			reason = "ContextCanceled"
		} else if errors.Is(preErr, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			reason = "PreconditionTimeout"
		}
		err := s.abortRunningBeforeDispatchTx(taskID, snap, token, pol, stepIndex, reason, combineSSHOutputAndErr(pol, preRes.Output, preErr), &audit, map[string]any{
			"precondition_command": audit.Command,
			"error":                cleanText(pol, preErr.Error()),
		})
		return nil, false, err
	}

	if preRes.ExitCode != 0 {
		out := cleanText(pol, preRes.Output)
		if out == "" {
			out = fmt.Sprintf("步骤前置条件检查未满足（退出码 %d）", preRes.ExitCode)
		}
		err := s.abortRunningBeforeDispatchTx(taskID, snap, token, pol, stepIndex, "PreconditionFailed", out, &audit, map[string]any{
			"precondition_command": audit.Command,
			"exit_code":            preRes.ExitCode,
		})
		return nil, false, err
	}

	return &audit, true, nil
}

func (s *Service) finishExecution(
	ctx context.Context,
	taskID string,
	snap execSnapshot,
	token int64,
	pol security.Policy,
) error {
	// No baseline manifest: skip verification, mark Completed, escalate incident for manual resolution, do not distill.
	if snap.ManifestID == "" {
		return s.completeNoBaselineTx(taskID, snap, token)
	}

	if ctx.Err() != nil {
		return s.completeVerificationUncertainTx(taskID, snap, token, pol, "", false, contextAbortReason(ctx.Err()), map[string]any{
			"error": cleanText(pol, ctx.Err().Error()),
		})
	}

	ready, err := s.beginVerificationTx(ctx, taskID, &snap, token, pol)
	if err != nil {
		if ctx.Err() != nil {
			return s.completeVerificationUncertainTx(taskID, snap, token, pol, "", false, contextAbortReason(ctx.Err()), map[string]any{
				"error": cleanText(pol, ctx.Err().Error()),
			})
		}
		return err
	}
	if !ready {
		return nil
	}

	verifyCtx, cancel := context.WithTimeout(ctx, time.Duration(pol.TimeoutSec)*time.Second)
	report, probeErr := s.Probe(verifyCtx, snap.ManifestID, snap.ManifestVersion, "Verify")
	cancel()

	if probeErr != nil || report.Status != "Succeeded" {
		reason := classifyProbeFailureReason(ctx, report.Status, probeErr, "Verify")
		extra := buildProbeFailureDetail(pol, report, probeErr)
		return s.completeVerificationUncertainTx(taskID, snap, token, pol, report.ProbeId, false, reason, extra)
	}

	valid, found, converged := evaluateSnapshotForRule(
		report,
		snap.ManifestID,
		snap.ManifestVersion,
		snap.NodeID,
		snap.RuleKey,
		platform.Now(),
	)
	if !valid {
		return s.completeVerificationUncertainTx(taskID, snap, token, pol, report.ProbeId, false, "VerifySnapshotInvalid", map[string]any{
			"probe_status": report.Status,
			"rule_key":     snap.RuleKey,
		})
	}
	if !found {
		return s.completeVerificationUncertainTx(taskID, snap, token, pol, report.ProbeId, true, "RuleNotFound", map[string]any{
			"rule_key": snap.RuleKey,
		})
	}
	if !converged {
		return s.completeVerificationFailedTx(taskID, snap, token, report.ProbeId)
	}

	return s.completeVerificationConvergedTx(taskID, snap, token, pol, report.ProbeId)
}

func contextAbortReason(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "ContextDeadlineExceeded"
	}
	return "ContextCanceled"
}

func classifyProbeFailureReason(ctx context.Context, status string, probeErr error, stage string) string {
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(probeErr, context.Canceled) {
		return "ContextCanceled"
	}
	if status == "Timeout" || errors.Is(probeErr, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return stage + "ProbeTimeout"
	}
	return stage + "ProbeFailed"
}

func buildProbeFailureDetail(pol security.Policy, report openapi.DryRunReport, probeErr error) map[string]any {
	detail := map[string]any{}
	if report.Status != "" {
		detail["probe_status"] = report.Status
	}
	if report.Error != nil && strings.TrimSpace(*report.Error) != "" {
		detail["probe_error"] = cleanText(pol, *report.Error)
	}
	if probeErr != nil {
		detail["error"] = cleanText(pol, probeErr.Error())
	}
	return detail
}

func classifyUncertainReason(ctx context.Context, sshErr error, seqNo int64) (abortReason string, isolationReason string) {
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(sshErr, context.Canceled) {
		return "ContextCanceledAfterDispatch", fmt.Sprintf("步骤 %d 已下发后执行上下文被取消，远端命令结果未知，需管理员人工核查", seqNo)
	}
	if errors.Is(sshErr, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "TimeoutUncertain", fmt.Sprintf("步骤 %d 已下发但 SSH 执行超时，远端命令结果未知，需管理员人工核查", seqNo)
	}
	return "SSHDisconnectUncertain", fmt.Sprintf("步骤 %d 已下发但 SSH 连接异常中断，远端命令结果未知，需管理员人工核查", seqNo)
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
