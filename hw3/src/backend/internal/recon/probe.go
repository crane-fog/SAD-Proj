package recon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"strconv"
	"strings"
	"time"

	"simple-ops/internal/infra"
	"simple-ops/internal/openapi"
	"simple-ops/internal/platform"
)

const (
	probeValidityDuration  = 5 * time.Minute
	probeDefaultTimeoutSec = 30
	probeDefaultMaxBytes   = 65536
	probeDBWriteTimeout    = 5 * time.Second

	probeStatusSucceeded = "Succeeded"
	probeStatusFailed    = "Failed"
	probeStatusTimeout   = "Timeout"
)

var probeValidPurposes = map[string]struct{}{
	"DryRun":   {},
	"Periodic": {},
	"PreCheck": {},
	"Verify":   {},
	"Manual":   {},
}

type probeSQLQueryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type probeSQLExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

type probeTarget struct {
	NodeID                   string
	ManifestStatus           string
	Revision, CurrentVersion int64
	YAMLContent              string
	NodeRemovedAt            sql.NullInt64
}

type probeEvidencePayload struct {
	Observations []openapi.RuleObservation `json:"observations"`
}

type probeOutcome struct {
	Status       string
	IsConverged  bool
	Observations []openapi.RuleObservation
	Error        string
}

type probeBlock struct {
	Lines  []string
	Closed bool
}

// Probe 执行一次完整的声明式基线只读探测并将结果持久化至 probe_runs。
// 采集失败或超时时同样持久化失败报告并返回 report 与 nil error；
// 仅在参数无效、基线不存在或数据库等内部异常时返回非 nil error。
// 本方法不修改任何事件状态。
func (s *Service) Probe(ctx context.Context, manifestID string, version int64, purpose string) (openapi.DryRunReport, error) {
	return s.probe(ctx, manifestID, version, purpose, 0)
}

// A periodic sample remains historical evidence if its schedule changes during SSH.
// Only the revision that started it may use it for scheduling and reconciliation.
func (s *Service) probe(ctx context.Context, manifestID string, version int64, purpose string, expectedRevision int64) (openapi.DryRunReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	purpose = strings.TrimSpace(purpose)
	if _, ok := probeValidPurposes[purpose]; !ok {
		return openapi.DryRunReport{}, platform.Bad("不支持的探测用途")
	}

	manifestID = strings.TrimSpace(manifestID)
	if manifestID == "" || version <= 0 {
		return openapi.DryRunReport{}, platform.Bad("基线标识和版本号无效")
	}

	target, err := probeLoadTarget(ctx, s.DB, manifestID, version)
	if err != nil {
		return openapi.DryRunReport{}, err
	}
	if purpose == "Periodic" && (target.ManifestStatus != "Active" || expectedRevision != target.Revision || version != target.CurrentVersion) {
		return openapi.DryRunReport{}, nil
	}
	if purpose == "DryRun" && (target.ManifestStatus != "Draft" || version != target.CurrentVersion) {
		return openapi.DryRunReport{}, platform.Bad("草稿已变化，请刷新后试运行")
	}
	if target.ManifestStatus == "Deleted" {
		return openapi.DryRunReport{}, platform.Bad("基线已删除，无法执行探测")
	}
	if target.NodeRemovedAt.Valid {
		return openapi.DryRunReport{}, platform.Bad("目标节点已移除，无法执行探测")
	}

	rules, issues := infra.ParseRules(target.YAMLContent)
	if len(issues) > 0 || len(rules) == 0 {
		msg := "基线 YAML 规则校验失败"
		if len(issues) > 0 && issues[0].Message != "" {
			msg = msg + ": " + issues[0].Message
		}
		return openapi.DryRunReport{}, platform.Bad(msg)
	}

	// 模型未配置时 Policy 仍返回超时、截断和脱敏默认值，探测不依赖 LLM 配置。
	policy, _ := s.Policy(ctx)
	timeoutSec := policy.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = probeDefaultTimeoutSec
	}
	maxBytes := policy.MaxBytes
	if maxBytes <= 0 {
		maxBytes = probeDefaultMaxBytes
		policy.MaxBytes = probeDefaultMaxBytes
	}

	probeID := platform.ID()
	startedAt := platform.Now()

	// 在数据库事务之外执行单连接批量 SSH 只读探测，受策略超时与调用方上下文约束。
	probeCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	outcome := probeRunRules(
		probeCtx,
		rules,
		probeID,
		func(runCtx context.Context, script string) (platform.SSHResult, error) {
			return s.RunSSH(runCtx, target.NodeID, script, maxBytes)
		},
		policy.Clean,
		func() time.Time { return time.UnixMilli(platform.Now()).UTC() },
	)

	finishedAt := platform.Now()
	if finishedAt < startedAt {
		finishedAt = startedAt
	}

	report := probeBuildReport(manifestID, version, probeID, target.NodeID, finishedAt, outcome, policy.Clean)

	evidenceJSON, err := probeMarshalEvidence(report.Observations)
	if err != nil {
		return openapi.DryRunReport{}, fmt.Errorf("编码探测证据失败: %w", err)
	}

	persistCtx, persistCancel := probeDetachedDBContext(ctx)
	defer persistCancel()

	if err := s.Tx(persistCtx, func(tx *sql.Tx) error {
		return probePersistRun(persistCtx, tx, report, purpose, evidenceJSON, startedAt, target.Revision)
	}); err != nil {
		return openapi.DryRunReport{}, fmt.Errorf("保存探测报告失败: %w", err)
	}

	return report, nil
}

func probeLoadTarget(ctx context.Context, q probeSQLQueryRower, manifestID string, version int64) (probeTarget, error) {
	var target probeTarget
	err := q.QueryRowContext(
		ctx,
		`SELECT m.node_id, m.status, mv.yaml_content, n.removed_at,m.revision,m.current_version
		 FROM manifests m
		 JOIN manifest_versions mv ON mv.manifest_id = m.id AND mv.version = ?
		 JOIN nodes n ON n.id = m.node_id
		 WHERE m.id = ?`,
		version, manifestID,
	).Scan(&target.NodeID, &target.ManifestStatus, &target.YAMLContent, &target.NodeRemovedAt, &target.Revision, &target.CurrentVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return probeTarget{}, platform.NotFound("未找到指定基线或版本")
	}
	if err != nil {
		return probeTarget{}, fmt.Errorf("加载基线探测目标失败: %w", err)
	}
	return target, nil
}

func probePersistRun(ctx context.Context, exec probeSQLExecer, report openapi.DryRunReport, purpose, evidenceJSON string, startedAt, revision int64) error {
	var isConverged any
	if report.Status == probeStatusSucceeded && report.IsConverged != nil {
		if *report.IsConverged {
			isConverged = 1
		} else {
			isConverged = 0
		}
	}

	var errVal any
	if report.Error != nil && strings.TrimSpace(*report.Error) != "" {
		errVal = *report.Error
	}

	var validUntil any
	if report.ValidUntil != nil {
		validUntil = *report.ValidUntil
	}

	_, err := exec.ExecContext(
		ctx,
		`INSERT INTO probe_runs (
			id, manifest_id, manifest_version, node_id, purpose,
			status, is_converged, evidence_json, error,
			started_at, finished_at, valid_until,manifest_revision
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?,?)`,
		report.ProbeId,
		report.ManifestId,
		report.Version,
		report.NodeId,
		purpose,
		report.Status,
		isConverged,
		evidenceJSON,
		errVal,
		startedAt,
		report.FinishedAt,
		validUntil, revision,
	)
	return err
}

func probeBuildReport(manifestID string, version int64, probeID, nodeID string, finishedAt int64, outcome probeOutcome, cleanFn func(string) string) openapi.DryRunReport {
	obs := outcome.Observations
	if obs == nil {
		obs = make([]openapi.RuleObservation, 0)
	}

	report := openapi.DryRunReport{
		ManifestId:   manifestID,
		Version:      version,
		ProbeId:      probeID,
		NodeId:       nodeID,
		FinishedAt:   finishedAt,
		Observations: obs,
		Status:       outcome.Status,
	}

	if outcome.Status == probeStatusSucceeded {
		validUntil := finishedAt + probeValidityDuration.Milliseconds()
		report.ValidUntil = openapi.PtrInt64(validUntil)
		report.IsConverged = openapi.PtrBool(outcome.IsConverged)
		return report
	}

	errMsg := strings.TrimSpace(outcome.Error)
	if cleanFn != nil && errMsg != "" {
		errMsg = strings.TrimSpace(cleanFn(errMsg))
	}
	if errMsg == "" {
		if outcome.Status == probeStatusTimeout {
			errMsg = "节点探测超时，未能在限定时间内完成全部规则采集"
		} else {
			errMsg = "节点探测失败，未能完整采集全部基线规则"
		}
	}
	report.Error = openapi.PtrString(errMsg)
	return report
}

func probeMarshalEvidence(observations []openapi.RuleObservation) (string, error) {
	if observations == nil {
		observations = make([]openapi.RuleObservation, 0)
	}
	raw, err := json.Marshal(probeEvidencePayload{Observations: observations})
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func probeRunRules(
	ctx context.Context,
	rules []infra.Rule,
	probeID string,
	runSSH func(context.Context, string) (platform.SSHResult, error),
	cleanFn func(string) string,
	nowFn func() time.Time,
) probeOutcome {
	marker := probeMarker(probeID)
	script, err := probeBuildScript(rules, marker)
	if err != nil {
		return probeOutcome{
			Status:       probeStatusFailed,
			Observations: make([]openapi.RuleObservation, 0),
			Error:        "构造探测脚本失败: " + err.Error(),
		}
	}

	res, runErr := runSSH(ctx, script)
	if runErr != nil {
		status := probeClassifySSHErrorStatus(ctx, runErr)
		msg := strings.TrimSpace(runErr.Error())
		if cleanFn != nil {
			msg = strings.TrimSpace(cleanFn(msg))
		}
		if msg == "" {
			if status == probeStatusTimeout {
				msg = "SSH 探测超时"
			} else {
				msg = "SSH 探测执行失败"
			}
		}
		return probeOutcome{
			Status:       status,
			Observations: make([]openapi.RuleObservation, 0),
			Error:        msg,
		}
	}

	nowUTC := time.Now().UTC()
	if nowFn != nil {
		nowUTC = nowFn().UTC()
	}

	observations, failures, sawDone := probeParseOutput(rules, marker, res.Output, res.ExitCode, nowUTC)
	if len(failures) == 0 && len(observations) == len(rules) && sawDone && res.ExitCode == 0 {
		converged := true
		for _, obs := range observations {
			if obs.Drifted {
				converged = false
				break
			}
		}
		return probeOutcome{
			Status:       probeStatusSucceeded,
			IsConverged:  converged,
			Observations: observations,
		}
	}

	errMsg := strings.Join(failures, "; ")
	if errMsg == "" {
		errMsg = fmt.Sprintf("探测输出不完整（已采集 %d/%d 条规则，退出码 %d）", len(observations), len(rules), res.ExitCode)
	}
	if cleanFn != nil {
		errMsg = strings.TrimSpace(cleanFn(errMsg))
	}
	return probeOutcome{
		Status:       probeStatusFailed,
		Observations: observations,
		Error:        errMsg,
	}
}

func probeMarker(probeID string) string {
	clean := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return r
		}
		return -1
	}, probeID)
	if clean == "" {
		clean = "PROBE"
	}
	return "__ML_PROBE_" + clean + "__"
}

func probeShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// probeBuildScript 将整份基线的全部规则编排为单次 POSIX sh 只读批量探测脚本，
// 避免建立多次 SSH 连接，并通过严格参数校验与单引号转义彻底阻断命令注入。
func probeBuildScript(rules []infra.Rule, marker string) (string, error) {
	if len(rules) == 0 {
		return "", errors.New("规则列表为空")
	}

	var (
		needSystemd    bool
		needDocker     bool
		needPort       bool
		needCertFile   bool
		needCertRemote bool
		needDisk       bool
		needMem        bool
	)

	for _, r := range rules {
		if err := r.ValidateParams(); err != nil {
			return "", err
		}
		switch r.Type {
		case infra.RuleTypeSystemd:
			needSystemd = true
		case infra.RuleTypeDocker:
			needDocker = true
		case infra.RuleTypePort:
			needPort = true
		case infra.RuleTypeCert:
			if strings.HasPrefix(r.Target, "/") {
				needCertFile = true
			} else {
				needCertRemote = true
			}
		case infra.RuleTypeResource:
			if r.MaxDiskPercent != nil {
				needDisk = true
			}
			if r.MaxMemPercent != nil {
				needMem = true
			}
		default:
			return "", fmt.Errorf("不支持的规则类型 %q", r.Type)
		}
	}

	var b strings.Builder
	b.WriteString("LC_ALL=C\nexport LC_ALL\n")

	if needSystemd {
		b.WriteString(`_ml_probe_systemd() {
  if ! command -v systemctl >/dev/null 2>&1; then
    printf 'ML_ERR=systemctl command not found\n'
    return
  fi
  _ml_out=$(systemctl show --no-pager -p LoadState -p ActiveState -p SubState -- "$1" 2>&1)
  _ml_rc=$?
  printf 'ML_RC=%d\n' "$_ml_rc"
  printf '%s\n' "$_ml_out"
}
`)
	}

	if needDocker {
		b.WriteString(`_ml_probe_docker() {
  if ! command -v docker >/dev/null 2>&1; then
    printf 'ML_ERR=docker command not found\n'
    return
  fi
  _ml_out=$(docker inspect --type=container --format '{{.State.Status}}|{{if .State.Health}}{{.State.Health.Status}}{{end}}' -- "$1" 2>&1)
  _ml_rc=$?
  printf 'ML_RC=%d\n' "$_ml_rc"
  printf '%s\n' "$_ml_out"
}
`)
	}

	if needPort {
		b.WriteString(`_ml_probe_port() {
  if command -v python3 >/dev/null 2>&1; then
    python3 -c 'import socket,sys
try:
 s=socket.create_connection((sys.argv[1],int(sys.argv[2])),2.0)
 s.close()
 print("ML_STATE=open")
except OSError as e:
 print("ML_STATE=closed")
 print("ML_DETAIL="+str(e).replace("\n"," "))' "$1" "$2" 2>&1
    printf 'ML_RC=%d\n' "$?"
  elif command -v nc >/dev/null 2>&1; then
    if nc -z -w 2 "$1" "$2" >/dev/null 2>&1; then
      printf 'ML_STATE=open\nML_RC=0\n'
    else
      printf 'ML_STATE=closed\nML_RC=0\n'
    fi
  elif command -v bash >/dev/null 2>&1 && command -v timeout >/dev/null 2>&1; then
    if timeout 2 bash -c 'exec 3<>"/dev/tcp/$1/$2" && exec 3>&-' _ "$1" "$2" >/dev/null 2>&1; then
      printf 'ML_STATE=open\nML_RC=0\n'
    else
      printf 'ML_STATE=closed\nML_RC=0\n'
    fi
  else
    printf 'ML_ERR=no tcp probe utility (python3/nc/bash) available\n'
  fi
}
`)
	}

	if needCertFile {
		b.WriteString(`_ml_probe_cert_file() {
  if ! command -v openssl >/dev/null 2>&1; then
    printf 'ML_ERR=openssl command not found\n'
    return
  fi
  if [ ! -f "$1" ] || [ ! -r "$1" ]; then
    printf 'ML_ERR=certificate file missing or unreadable\n'
    return
  fi
  _ml_out=$(openssl x509 -in "$1" -noout -enddate 2>&1)
  _ml_rc=$?
  printf 'ML_RC=%d\n' "$_ml_rc"
  printf '%s\n' "$_ml_out"
}
`)
	}

	if needCertRemote {
		b.WriteString(`_ml_probe_cert_remote() {
  if ! command -v openssl >/dev/null 2>&1; then
    printf 'ML_ERR=openssl command not found\n'
    return
  fi
  if command -v timeout >/dev/null 2>&1; then
    if [ -n "$2" ]; then
      _ml_raw=$(timeout 3 openssl s_client -connect "$1" -servername "$2" </dev/null 2>&1)
    else
      _ml_raw=$(timeout 3 openssl s_client -connect "$1" </dev/null 2>&1)
    fi
  else
    if [ -n "$2" ]; then
      _ml_raw=$(openssl s_client -connect "$1" -servername "$2" </dev/null 2>&1)
    else
      _ml_raw=$(openssl s_client -connect "$1" </dev/null 2>&1)
    fi
  fi
  _ml_out=$(printf '%s\n' "$_ml_raw" | openssl x509 -noout -enddate 2>&1)
  _ml_rc=$?
  printf 'ML_RC=%d\n' "$_ml_rc"
  if [ "$_ml_rc" -eq 0 ]; then
    printf '%s\n' "$_ml_out"
  else
    printf 'ML_ERR=failed to fetch TLS certificate from remote endpoint\n'
  fi
}
`)
	}

	if needDisk {
		b.WriteString(`_ml_probe_disk() {
  _ml_out=$(df -P "$1" 2>&1)
  _ml_rc=$?
  printf 'ML_DF_RC=%d\n' "$_ml_rc"
  printf 'ML_DF_BEGIN\n%s\nML_DF_END\n' "$_ml_out"
}
`)
	}

	if needMem {
		b.WriteString(`_ml_probe_mem() {
  if [ ! -r /proc/meminfo ]; then
    printf 'ML_MEM_ERR=/proc/meminfo not readable\n'
    return
  fi
  _ml_mt=""
  _ml_ma=""
  while read -r _ml_k _ml_v _ml_rest; do
    case "$_ml_k" in
      MemTotal:) _ml_mt=$_ml_v ;;
      MemAvailable:) _ml_ma=$_ml_v ;;
    esac
    if [ -n "$_ml_mt" ] && [ -n "$_ml_ma" ]; then
      break
    fi
  done < /proc/meminfo
  printf 'ML_MEM_RC=0\n'
  [ -n "$_ml_mt" ] && printf 'ML_MEM_TOTAL=%s\n' "$_ml_mt"
  [ -n "$_ml_ma" ] && printf 'ML_MEM_AVAILABLE=%s\n' "$_ml_ma"
}
`)
	}

	quotedMarker := probeShellQuote(marker)
	for i, r := range rules {
		fmt.Fprintf(&b, "printf '%%s START %%d\\n' %s %d\n", quotedMarker, i)
		switch r.Type {
		case infra.RuleTypeSystemd:
			fmt.Fprintf(&b, "_ml_probe_systemd %s\n", probeShellQuote(r.Unit))
		case infra.RuleTypeDocker:
			fmt.Fprintf(&b, "_ml_probe_docker %s\n", probeShellQuote(r.Container))
		case infra.RuleTypePort:
			fmt.Fprintf(&b, "_ml_probe_port %s %s\n", probeShellQuote(r.Host), probeShellQuote(strconv.Itoa(r.Port)))
		case infra.RuleTypeCert:
			if strings.HasPrefix(r.Target, "/") {
				fmt.Fprintf(&b, "_ml_probe_cert_file %s\n", probeShellQuote(r.Target))
			} else {
				host, portStr, splitErr := net.SplitHostPort(r.Target)
				if splitErr != nil {
					return "", fmt.Errorf("规则 %s 的证书端点 %q 格式无效", r.RuleKey, r.Target)
				}
				connectArg := net.JoinHostPort(host, portStr)
				sniArg := ""
				if net.ParseIP(host) == nil {
					sniArg = host
				}
				fmt.Fprintf(&b, "_ml_probe_cert_remote %s %s\n", probeShellQuote(connectArg), probeShellQuote(sniArg))
			}
		case infra.RuleTypeResource:
			if r.MaxDiskPercent != nil {
				fmt.Fprintf(&b, "_ml_probe_disk %s\n", probeShellQuote(r.DiskMount))
			}
			if r.MaxMemPercent != nil {
				b.WriteString("_ml_probe_mem\n")
			}
		}
		fmt.Fprintf(&b, "printf '\\n%%s END %%d\\n' %s %d\n", quotedMarker, i)
	}

	fmt.Fprintf(&b, "printf '%%s DONE %%d\\n' %s %d\nexit 0\n", quotedMarker, len(rules))
	return b.String(), nil
}

func probeParseOutput(rules []infra.Rule, marker, rawOutput string, exitCode int, nowUTC time.Time) ([]openapi.RuleObservation, []string, bool) {
	normalized := strings.ReplaceAll(rawOutput, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := strings.Split(normalized, "\n")

	startPrefix := marker + " START "
	endPrefix := marker + " END "
	doneLine := fmt.Sprintf("%s DONE %d", marker, len(rules))

	blocks := make(map[int]*probeBlock, len(rules))
	currentIdx := -1
	sawDone := false

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == doneLine {
			sawDone = true
			currentIdx = -1
			continue
		}
		if strings.HasPrefix(trimmed, startPrefix) {
			idxStr := strings.TrimSpace(strings.TrimPrefix(trimmed, startPrefix))
			if idx, err := strconv.Atoi(idxStr); err == nil && idx >= 0 && idx < len(rules) {
				blocks[idx] = &probeBlock{Lines: make([]string, 0, 8)}
				currentIdx = idx
				continue
			}
		}
		if strings.HasPrefix(trimmed, endPrefix) {
			idxStr := strings.TrimSpace(strings.TrimPrefix(trimmed, endPrefix))
			if idx, err := strconv.Atoi(idxStr); err == nil && idx == currentIdx {
				if blk, ok := blocks[idx]; ok {
					blk.Closed = true
				}
				currentIdx = -1
				continue
			}
		}
		if currentIdx >= 0 {
			if blk, ok := blocks[currentIdx]; ok {
				blk.Lines = append(blk.Lines, line)
			}
		}
	}

	observations := make([]openapi.RuleObservation, 0, len(rules))
	failures := make([]string, 0)

	for i, rule := range rules {
		blk, ok := blocks[i]
		if !ok || !blk.Closed {
			failures = append(failures, fmt.Sprintf("%s: 采集结果缺失或输出被截断", rule.RuleKey))
			continue
		}

		var (
			obs openapi.RuleObservation
			err error
		)
		switch rule.Type {
		case infra.RuleTypeSystemd:
			obs, err = probeParseSystemdBlock(rule, blk.Lines)
		case infra.RuleTypeDocker:
			obs, err = probeParseDockerBlock(rule, blk.Lines)
		case infra.RuleTypePort:
			obs, err = probeParsePortBlock(rule, blk.Lines)
		case infra.RuleTypeCert:
			obs, err = probeParseCertBlock(rule, blk.Lines, nowUTC)
		case infra.RuleTypeResource:
			obs, err = probeParseResourceBlock(rule, blk.Lines)
		default:
			err = fmt.Errorf("不支持的规则类型 %q", rule.Type)
		}
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %s", rule.RuleKey, err.Error()))
			continue
		}
		observations = append(observations, obs)
	}

	if !sawDone {
		failures = append(failures, fmt.Sprintf("批量探测未完整结束（缺少完成标记，退出码 %d）", exitCode))
	} else if exitCode != 0 {
		failures = append(failures, fmt.Sprintf("批量探测脚本退出码异常（%d）", exitCode))
	}

	return observations, failures, sawDone
}

func probeParseSystemdBlock(rule infra.Rule, lines []string) (openapi.RuleObservation, error) {
	var (
		hasRC       bool
		rc          int
		loadState   string
		activeState string
		extraLines  []string
	)

	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "ML_ERR="):
			return openapi.RuleObservation{}, errors.New(strings.TrimPrefix(line, "ML_ERR="))
		case strings.HasPrefix(line, "ML_RC="):
			v, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "ML_RC=")))
			if err != nil {
				return openapi.RuleObservation{}, errors.New("无法解析 systemctl 返回码")
			}
			rc = v
			hasRC = true
		case strings.HasPrefix(line, "LoadState="):
			loadState = strings.TrimSpace(strings.TrimPrefix(line, "LoadState="))
		case strings.HasPrefix(line, "ActiveState="):
			activeState = strings.TrimSpace(strings.TrimPrefix(line, "ActiveState="))
		case strings.HasPrefix(line, "SubState="):
			// SubState 仅作为辅助信息，不覆盖主状态判断。
		default:
			extraLines = append(extraLines, line)
		}
	}

	if !hasRC {
		return openapi.RuleObservation{}, errors.New("systemd 探测输出不完整")
	}
	if rc != 0 {
		detail := strings.Join(extraLines, " ")
		if detail == "" {
			detail = fmt.Sprintf("systemctl 执行失败（退出码 %d）", rc)
		}
		return openapi.RuleObservation{}, errors.New(detail)
	}
	if activeState == "" && loadState != "not-found" {
		return openapi.RuleObservation{}, errors.New("未解析到 systemd ActiveState")
	}

	actual := activeState
	// 服务不存在（LoadState=not-found）按状态漂移记录，而非采集失败。
	if loadState == "not-found" {
		actual = "not-found"
	}

	return openapi.RuleObservation{
		RuleKey:  rule.RuleKey,
		Expected: rule.ExpectedState,
		Actual:   actual,
		Drifted:  actual != rule.ExpectedState,
	}, nil
}

func probeParseDockerBlock(rule infra.Rule, lines []string) (openapi.RuleObservation, error) {
	var (
		hasRC   bool
		rc      int
		payload []string
	)

	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "ML_ERR="):
			return openapi.RuleObservation{}, errors.New(strings.TrimPrefix(line, "ML_ERR="))
		case strings.HasPrefix(line, "ML_RC="):
			v, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "ML_RC=")))
			if err != nil {
				return openapi.RuleObservation{}, errors.New("无法解析 docker 返回码")
			}
			rc = v
			hasRC = true
		default:
			payload = append(payload, line)
		}
	}

	if !hasRC {
		return openapi.RuleObservation{}, errors.New("docker 探测输出不完整")
	}

	if rc != 0 {
		joined := strings.Join(payload, " ")
		lower := strings.ToLower(joined)
		// 容器不存在视为漂移（not-found）；Docker 守护进程不可用或权限拒绝视为采集失败。
		if strings.Contains(lower, "no such container") || strings.Contains(lower, "no such object") {
			return probeBuildDockerObservation(rule, "not-found", ""), nil
		}
		if joined == "" {
			joined = fmt.Sprintf("docker inspect 执行失败（退出码 %d）", rc)
		}
		return openapi.RuleObservation{}, errors.New(joined)
	}

	var statusLine string
	for _, line := range payload {
		if strings.Contains(line, "|") {
			statusLine = line
			break
		}
	}
	if statusLine == "" {
		return openapi.RuleObservation{}, errors.New("未解析到容器运行状态输出")
	}

	parts := strings.SplitN(statusLine, "|", 2)
	status := strings.TrimSpace(parts[0])
	health := strings.TrimSpace(parts[1])
	if status == "" {
		return openapi.RuleObservation{}, errors.New("容器状态为空")
	}

	return probeBuildDockerObservation(rule, status, health), nil
}

func probeBuildDockerObservation(rule infra.Rule, status, health string) openapi.RuleObservation {
	if rule.RequireHealthy {
		actualHealth := health
		if actualHealth == "" {
			actualHealth = "none"
		}
		drifted := status != rule.ExpectedStatus || health != "healthy"
		return openapi.RuleObservation{
			RuleKey: rule.RuleKey,
			Expected: map[string]any{
				"status": rule.ExpectedStatus,
				"health": "healthy",
			},
			Actual: map[string]any{
				"status": status,
				"health": actualHealth,
			},
			Drifted: drifted,
		}
	}

	return openapi.RuleObservation{
		RuleKey:  rule.RuleKey,
		Expected: rule.ExpectedStatus,
		Actual:   status,
		Drifted:  status != rule.ExpectedStatus,
	}
}

func probeParsePortBlock(rule infra.Rule, lines []string) (openapi.RuleObservation, error) {
	var (
		hasRC   bool
		rc      int
		state   string
		payload []string
	)

	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "ML_ERR="):
			return openapi.RuleObservation{}, errors.New(strings.TrimPrefix(line, "ML_ERR="))
		case strings.HasPrefix(line, "ML_RC="):
			v, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "ML_RC=")))
			if err != nil {
				return openapi.RuleObservation{}, errors.New("无法解析端口探测返回码")
			}
			rc = v
			hasRC = true
		case strings.HasPrefix(line, "ML_STATE="):
			state = strings.TrimSpace(strings.TrimPrefix(line, "ML_STATE="))
		case strings.HasPrefix(line, "ML_DETAIL="):
			// 连接拒绝或超时均属于端口不可达漂移，不视作探针自身故障。
		default:
			payload = append(payload, line)
		}
	}

	if !hasRC {
		return openapi.RuleObservation{}, errors.New("端口探测输出不完整")
	}
	if rc != 0 {
		detail := strings.Join(payload, " ")
		if detail == "" {
			detail = fmt.Sprintf("TCP 连通性探针执行异常（退出码 %d）", rc)
		}
		return openapi.RuleObservation{}, errors.New(detail)
	}
	if state != "open" && state != "closed" {
		return openapi.RuleObservation{}, errors.New("未解析到有效的 TCP 连通性结果")
	}

	reachable := state == "open"
	return openapi.RuleObservation{
		RuleKey: rule.RuleKey,
		Expected: map[string]any{
			"host":      rule.Host,
			"port":      rule.Port,
			"protocol":  rule.Protocol,
			"reachable": true,
		},
		Actual: map[string]any{
			"host":      rule.Host,
			"port":      rule.Port,
			"protocol":  rule.Protocol,
			"reachable": reachable,
		},
		Drifted: !reachable,
	}, nil
}

func probeParseCertBlock(rule infra.Rule, lines []string, nowUTC time.Time) (openapi.RuleObservation, error) {
	var (
		hasRC    bool
		rc       int
		notAfter string
		payload  []string
	)

	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "ML_ERR="):
			return openapi.RuleObservation{}, errors.New(strings.TrimPrefix(line, "ML_ERR="))
		case strings.HasPrefix(line, "ML_RC="):
			v, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "ML_RC=")))
			if err != nil {
				return openapi.RuleObservation{}, errors.New("无法解析 openssl 返回码")
			}
			rc = v
			hasRC = true
		case strings.HasPrefix(line, "notAfter="):
			notAfter = strings.TrimSpace(strings.TrimPrefix(line, "notAfter="))
		default:
			payload = append(payload, line)
		}
	}

	if !hasRC {
		return openapi.RuleObservation{}, errors.New("证书探测输出不完整")
	}
	if rc != 0 {
		detail := strings.Join(payload, " ")
		if detail == "" {
			detail = fmt.Sprintf("openssl 读取证书失败（退出码 %d）", rc)
		}
		return openapi.RuleObservation{}, errors.New(detail)
	}
	if notAfter == "" {
		return openapi.RuleObservation{}, errors.New("未解析到证书到期时间 notAfter")
	}

	expiry, err := probeParseCertNotAfter(notAfter)
	if err != nil {
		return openapi.RuleObservation{}, fmt.Errorf("证书到期时间格式无效: %w", err)
	}

	daysRemaining := int(math.Floor(expiry.UTC().Sub(nowUTC.UTC()).Hours() / 24.0))
	return openapi.RuleObservation{
		RuleKey: rule.RuleKey,
		Expected: map[string]any{
			"min_days_remaining": rule.MinDaysRemaining,
		},
		Actual: map[string]any{
			"days_remaining": daysRemaining,
			"not_after":      expiry.UTC().Format(time.RFC3339),
		},
		Drifted: daysRemaining < rule.MinDaysRemaining,
	}, nil
}

func probeParseCertNotAfter(raw string) (time.Time, error) {
	s := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "notAfter="))
	if s == "" {
		return time.Time{}, errors.New("空时间值")
	}

	for _, tzSuffix := range []string{" GMT", " UTC"} {
		if strings.HasSuffix(s, tzSuffix) {
			trimmed := strings.TrimSpace(strings.TrimSuffix(s, tzSuffix))
			for _, layout := range []string{"Jan _2 15:04:05 2006", "Jan 2 15:04:05 2006"} {
				if t, err := time.ParseInLocation(layout, trimmed, time.UTC); err == nil {
					return t.UTC(), nil
				}
			}
		}
	}

	for _, layout := range []string{
		"Jan _2 15:04:05 2006 MST",
		"Jan 2 15:04:05 2006 MST",
		time.RFC3339,
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("无法识别的时间字符串 %q", s)
}

func probeParseResourceBlock(rule infra.Rule, lines []string) (openapi.RuleObservation, error) {
	var (
		hasDFRC      bool
		dfRC         int
		inDF         bool
		sawDFBegin   bool
		sawDFEnd     bool
		dfLines      []string
		hasMemRC     bool
		memRC        int
		memErr       string
		hasMemTotal  bool
		memTotal     int64
		hasMemAvail  bool
		memAvailable int64
	)

	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "ML_DF_BEGIN" {
			inDF = true
			sawDFBegin = true
			continue
		}
		if line == "ML_DF_END" {
			inDF = false
			sawDFEnd = true
			continue
		}
		if inDF {
			if line != "" {
				dfLines = append(dfLines, line)
			}
			continue
		}
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "ML_DF_RC="):
			v, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "ML_DF_RC=")))
			if err != nil {
				return openapi.RuleObservation{}, errors.New("无法解析 df 返回码")
			}
			dfRC = v
			hasDFRC = true
		case strings.HasPrefix(line, "ML_MEM_ERR="):
			memErr = strings.TrimSpace(strings.TrimPrefix(line, "ML_MEM_ERR="))
		case strings.HasPrefix(line, "ML_MEM_RC="):
			v, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "ML_MEM_RC=")))
			if err != nil {
				return openapi.RuleObservation{}, errors.New("无法解析内存探测返回码")
			}
			memRC = v
			hasMemRC = true
		case strings.HasPrefix(line, "ML_MEM_TOTAL="):
			v, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "ML_MEM_TOTAL=")), 10, 64)
			if err != nil {
				return openapi.RuleObservation{}, errors.New("无法解析 MemTotal 数值")
			}
			memTotal = v
			hasMemTotal = true
		case strings.HasPrefix(line, "ML_MEM_AVAILABLE="):
			v, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "ML_MEM_AVAILABLE=")), 10, 64)
			if err != nil {
				return openapi.RuleObservation{}, errors.New("无法解析 MemAvailable 数值")
			}
			memAvailable = v
			hasMemAvail = true
		}
	}

	expected := make(map[string]any)
	actual := make(map[string]any)
	drifted := false

	if rule.MaxDiskPercent != nil {
		if !hasDFRC || !sawDFBegin || !sawDFEnd {
			return openapi.RuleObservation{}, errors.New("磁盘探测输出不完整")
		}
		if dfRC != 0 {
			detail := strings.Join(dfLines, " ")
			if detail == "" {
				detail = fmt.Sprintf("df 执行失败（退出码 %d）", dfRC)
			}
			return openapi.RuleObservation{}, errors.New(detail)
		}
		diskPct, err := probeParseDFPercent(dfLines)
		if err != nil {
			return openapi.RuleObservation{}, err
		}
		expected["disk_mount"] = rule.DiskMount
		expected["max_disk_percent"] = *rule.MaxDiskPercent
		actual["disk_percent"] = diskPct
		if diskPct > *rule.MaxDiskPercent {
			drifted = true
		}
	}

	if rule.MaxMemPercent != nil {
		if memErr != "" {
			return openapi.RuleObservation{}, errors.New(memErr)
		}
		if !hasMemRC || memRC != 0 {
			return openapi.RuleObservation{}, errors.New("内存探测输出不完整")
		}
		if !hasMemTotal || !hasMemAvail {
			return openapi.RuleObservation{}, errors.New("未能从 /proc/meminfo 读取 MemTotal 与 MemAvailable")
		}
		memPct, err := probeComputeMemPercent(memTotal, memAvailable)
		if err != nil {
			return openapi.RuleObservation{}, err
		}
		expected["max_mem_percent"] = *rule.MaxMemPercent
		actual["mem_percent"] = memPct
		if memPct > *rule.MaxMemPercent {
			drifted = true
		}
	}

	if len(actual) == 0 {
		return openapi.RuleObservation{}, errors.New("资源规则未产生任何有效指标")
	}

	return openapi.RuleObservation{
		RuleKey:  rule.RuleKey,
		Expected: expected,
		Actual:   actual,
		Drifted:  drifted,
	}, nil
}

func probeParseDFPercent(lines []string) (float64, error) {
	if len(lines) < 2 {
		return 0, errors.New("df -P 输出缺少数据行")
	}

	var dataLine string
	for i := len(lines) - 1; i >= 1; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			dataLine = line
			break
		}
	}
	if dataLine == "" {
		return 0, errors.New("df -P 输出缺少数据行")
	}

	fields := strings.Fields(dataLine)
	if len(fields) < 6 {
		return 0, errors.New("df -P 输出列数不足")
	}

	// df -P 的倒数第二列为 Capacity%（挂载点不含空白），兼容设备名含空格的场景从右向左查找。
	for i := len(fields) - 2; i >= 1; i-- {
		tok := fields[i]
		if !strings.HasSuffix(tok, "%") {
			continue
		}
		numStr := strings.TrimSuffix(tok, "%")
		pct, err := strconv.ParseFloat(numStr, 64)
		if err != nil || math.IsNaN(pct) || math.IsInf(pct, 0) || pct < 0 || pct > 100 {
			return 0, fmt.Errorf("df -P 磁盘占用率 %q 无效", tok)
		}
		return math.Round(pct*100) / 100, nil
	}

	return 0, errors.New("未能从 df -P 输出解析磁盘占用率百分比")
}

func probeComputeMemPercent(memTotal, memAvailable int64) (float64, error) {
	if memTotal <= 0 {
		return 0, errors.New("MemTotal 必须大于 0")
	}
	if memAvailable < 0 {
		return 0, errors.New("MemAvailable 不能为负数")
	}
	used := memTotal - memAvailable
	if used < 0 {
		used = 0
	}
	pct := (float64(used) / float64(memTotal)) * 100.0
	if pct > 100 {
		pct = 100
	}
	return math.Round(pct*100) / 100, nil
}

func probeClassifySSHErrorStatus(ctx context.Context, err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return probeStatusTimeout
	}
	if ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return probeStatusTimeout
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return probeStatusTimeout
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "deadline exceeded") || strings.Contains(lower, "timed out") || strings.Contains(lower, "超时") {
		return probeStatusTimeout
	}
	return probeStatusFailed
}

func probeDetachedDBContext(ctx context.Context) (context.Context, context.CancelFunc) {
	base := context.Background()
	if ctx != nil {
		base = context.WithoutCancel(ctx)
	}
	return context.WithTimeout(base, probeDBWriteTimeout)
}
