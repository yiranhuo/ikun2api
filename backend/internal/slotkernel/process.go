package slotkernel

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// ErrVersionMismatch 表示 claude --version 报出的版本与 process.required_version 不符。
var ErrVersionMismatch = errors.New("slotkernel: claude version mismatch")

// StreamEvent 是 stream-json 的一行（claude -p --output-format stream-json --verbose）。
// M1 只保存原始 JSON 与常用字段，不做协议语义解读。
type StreamEvent struct {
	Seq       int
	Raw       json.RawMessage
	Type      string // system / stream_event / assistant / user / result ...
	Subtype   string // init / api_retry / ...
	SessionID string
	Result    string // result 事件里的最终文本
	IsError   bool
}

type versionRegexp struct{ re *regexp.Regexp }

var claudeVersionRe = regexp.MustCompile(`^(\d+\.\d+\.\d+)`)

// BuildSlotEnv 从零重建槽进程的环境变量（绝不 os.Environ() append）：
//   - EnvAllow 白名单内的基础项才有机会出现：PATH、HOME、CLAUDE_CONFIG_DIR、TMPDIR、TZ、TERM
//   - HOME→slotDir/home，CLAUDE_CONFIG_DIR→slotDir/claude-config，TMPDIR→slotDir/tmp（槽目录隔离）
//   - 其它允许名（如 NODE_EXTRA_CA_CERTS）如果托管侧要传，走 whiteListExtra 参数
//   - 代理：HTTPS_PROXY/HTTP_PROXY/ALL_PROXY 当 proxyURL 非空
//   - 遥测组：telemetry.profile 对应集合，永远不被白名单过滤掉
//   - 禁止项（IsForbiddenTelemetryKey）在任何情况下都不会出现
func BuildSlotEnv(cfg *SlotKernelSettings, slotDir, proxyURL string, accountID int64, extra map[string]string) []string {
	if cfg == nil {
		cfg = DefaultSlotKernelSettings()
	}
	// The CLI runs with cmd.Dir = crag.working_dir; all slot-relative paths in
	// its env must be absolute so both the kernel and the child agree on the
	// same directory tree.
	if abs, err := filepath.Abs(slotDir); err == nil {
		slotDir = abs
	}
	allow := map[string]bool{}
	for _, name := range cfg.Process.EnvAllow {
		allow[name] = true
	}
	home := filepath.Join(slotDir, "home")
	claudeConfig := filepath.Join(slotDir, "claude-config")
	tmp := filepath.Join(slotDir, "tmp")
	env := map[string]string{
		"HOME":              home,
		"CLAUDE_CONFIG_DIR": claudeConfig,
		"TMPDIR":            tmp,
		"TZ":                "UTC",
		"TERM":              "dumb",
		"LANG":              "C.UTF-8",
		// 槽内核用官方 SDK MCP 通道桥接客户端 tools：工具名保持客户端原名，
		// 不加 mcp__client__ 前缀（2.1.353 实测 CLAUDE_AGENT_SDK_MCP_NO_PREFIX=1 生效）。
		"CLAUDE_AGENT_SDK_MCP_NO_PREFIX": "1",
		// 2.1.353 实测：客户端一次带 12 个工具（真实 CC 客户端的内建工具集）时，内层
		// CLI 会开启 deferred tool loading（ToolSearch / DeferredToolPlaceholder），
		// 首个上游请求只广告这两个工具，模型永远看不到客户端自己的工具。槽内核
		// 把整批 tool_use 原样交给调用方，不做本地工具发现，所以显式关闭。
		"ENABLE_TOOL_SEARCH": "false",
	}
	if allow["PATH"] {
		env["PATH"] = os.Getenv("PATH")
	}
	if proxyURL != "" && allow["HTTPS_PROXY"] {
		env["HTTPS_PROXY"] = proxyURL
		env["HTTP_PROXY"] = proxyURL
		env["ALL_PROXY"] = proxyURL
		env["https_proxy"] = proxyURL
		env["http_proxy"] = proxyURL
		env["all_proxy"] = proxyURL
	}
	for k, v := range extra {
		if !allow[k] || IsForbiddenTelemetryKey(k) {
			continue
		}
		env[k] = v
	}
	for k, v := range TelemetryEnv(cfg.Telemetry.Profile) {
		env[k] = v
	}
	// 2.1.353 实测：以 root 运行时 `--permission-mode bypassPermissions` 会被 CLI
	// 拒绝（"cannot use bypassPermissions as root"），只有 IS_SANDBOX=1 才放行；
	// 否则 SDK MCP 工具调用退化成合成的权限拒绝结果。buildSlotArgs 在 args 未指定
	// --permission-mode 时补 bypassPermissions，所以两种形态都要注入 IS_SANDBOX。
	// 这段在 extra 之后写入，不让外部覆盖；仅当该开关被禁用时不写（普通用户无害）。
	if slotUsesBypassPermissions(cfg.Process.Args) {
		env["IS_SANDBOX"] = "1"
	}
	for k := range env {
		if IsForbiddenTelemetryKey(k) {
			delete(env, k)
		}
	}
	out := make([]string, 0, len(env)+1)
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	// 方便脚本识别；不泄漏任何凭据。
	out = append(out, fmt.Sprintf("SLOT_ACCOUNT_ID=%d", accountID))
	return out
}

// ProcessOptions 是 StartCcProcess 的可选参数。
type ProcessOptions struct {
	SessionID string
	// ResumeSessionID 非空时用 `--resume <id>` 续一个已有 CC 会话（此时不再追加 --session-id）。
	ResumeSessionID string
	Model           string
	ExtraEnv        map[string]string
	// MaxStderrBytes 滚动 stderr 上限，默认 5 MiB。
	MaxStderrBytes int
	// OnEvent 可选：每解析一行回调。
	OnEvent func(StreamEvent)
	// Cwd 可选：覆盖子进程工作目录（空 → slotDir/home）。CRAG 用它把原生 CLI
	// 固定在稳定的中性目录（默认 /home/user/work），避免把网关内部
	// acct-N/turn-<uuid> 路径写进上游 system/env 与 transcript。
	Cwd string
}

// CcProcess 是一个运行中的 claude 槽进程。
type CcProcess struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	events    chan StreamEvent
	done      chan error
	pid       int
	sessionID string
	startedAt time.Time
	slotDir   string

	stderrMu sync.Mutex
	stderr   *ringBuffer

	seqMu    sync.Mutex
	seq      int
	stopOnce sync.Once
	readerWG sync.WaitGroup
	closed   chan struct{}
}

// Pid 返回进程号。
func (p *CcProcess) Pid() int { return p.pid }

// SessionID 返回本次会话的 uuid。
func (p *CcProcess) SessionID() string { return p.sessionID }

// Events 返回事件通道（进程退出后关闭）。
func (p *CcProcess) Events() <-chan StreamEvent { return p.events }

// Done 返回进程退出结果通道（只发一次）。
func (p *CcProcess) Done() <-chan error { return p.done }

// Stderr 返回滚动 stderr 全文（最多 MaxStderrBytes）。
func (p *CcProcess) Stderr() string {
	p.stderrMu.Lock()
	defer p.stderrMu.Unlock()
	if p.stderr == nil {
		return ""
	}
	return p.stderr.String()
}

// CheckClaudeVersion 运行 `<cli> --version` 并返回解析出的版本号。
func CheckClaudeVersion(ctx context.Context, cliPath string, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, cliPath, "--version")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("slotkernel: run %s --version: %w", filepath.Base(cliPath), err)
	}
	m := claudeVersionRe.FindStringSubmatch(strings.TrimSpace(out.String()))
	if m == nil {
		return "", fmt.Errorf("slotkernel: cannot parse version from %q", truncate(out.String(), 120))
	}
	return m[1], nil
}

// StartCcProcess 拉起一个槽进程。任何启动前失败都清理已建资源，不留孤儿。
func StartCcProcess(ctx context.Context, cfg *EffectiveSlotConfig, slotDir string, proxyURL string, opts ProcessOptions) (*CcProcess, error) {
	if cfg == nil {
		return nil, errors.New("slotkernel: nil effective config")
	}
	if slotDir == "" {
		return nil, errors.New("slotkernel: empty slotDir")
	}
	if abs, err := filepath.Abs(slotDir); err == nil {
		slotDir = abs
	}
	cliPath := cfg.Process.CLIPath
	if cliPath == "" {
		return nil, errors.New("slotkernel: process.cli_path empty")
	}
	startTimeout := time.Duration(cfg.Process.StartTimeoutSeconds) * time.Second
	if startTimeout <= 0 {
		startTimeout = 30 * time.Second
	}
	version, err := CheckClaudeVersion(ctx, cliPath, startTimeout)
	if err != nil {
		return nil, err
	}
	if cfg.Process.RequiredVersion != "" && version != cfg.Process.RequiredVersion {
		return nil, fmt.Errorf("%w: got %s want %s", ErrVersionMismatch, version, cfg.Process.RequiredVersion)
	}
	for _, sub := range []string{"home", "claude-config", "tmp", "logs"} {
		if err := os.MkdirAll(filepath.Join(slotDir, sub), 0o700); err != nil {
			return nil, fmt.Errorf("slotkernel: mkdir slot dir: %w", err)
		}
	}
	// 清脚本启动前先清孤儿（同一 slotDir 上一次留下的进程组）。
	cleanupOrphanSlot(slotDir)

	sessionID := opts.SessionID
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	model := opts.Model
	args := buildSlotArgs(cfg, slotDir, sessionID, model, opts.ResumeSessionID)
	if opts.ResumeSessionID != "" {
		sessionID = opts.ResumeSessionID
	}

	cmd := exec.Command(cliPath, args...)
	cmd.Dir = filepath.Join(slotDir, "home")
	if opts.Cwd != "" {
		cmd.Dir = opts.Cwd
	}
	cmd.Env = BuildSlotEnv(&cfg.SlotKernelSettings, slotDir, proxyURL, cfg.AccountID, opts.ExtraEnv)
	setProcessGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("slotkernel: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("slotkernel: stdout pipe: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("slotkernel: stderr pipe: %w", err)
	}
	cmd.WaitDelay = 3 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("slotkernel: start claude: %w", err)
	}
	maxStderr := opts.MaxStderrBytes
	if maxStderr <= 0 {
		maxStderr = 5 << 20
	}
	p := &CcProcess{
		cmd:       cmd,
		stdin:     stdin,
		events:    make(chan StreamEvent, 64),
		done:      make(chan error, 1),
		pid:       cmd.Process.Pid,
		sessionID: sessionID,
		startedAt: time.Now(),
		slotDir:   slotDir,
		stderr:    newRingBuffer(maxStderr),
		closed:    make(chan struct{}),
	}
	if err := writePidFile(slotDir, p.pid, sessionID, p.startedAt); err != nil {
		_ = killProcessGroup(p.pid)
		return nil, err
	}
	p.readerWG.Add(2)
	go func() {
		go p.readStdout(stdout, opts.OnEvent)
		go p.readStderr(stderrPipe)
		err := cmd.Wait()
		p.readerWG.Wait()
		close(p.events)
		removePidFile(slotDir)
		p.done <- err
		close(p.closed)
	}()
	return p, nil
}

// slotUsesBypassPermissions 报告最终命令行是否处于 bypassPermissions 模式：
// args 没写 --permission-mode 时 buildSlotArgs 会补 bypassPermissions；写了则以
// 写的值为准（--permission-mode default 不会触发注入 IS_SANDBOX）。
func slotUsesBypassPermissions(args []string) bool {
	mode := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--permission-mode" && i+1 < len(args) {
			mode = args[i+1]
			i++
			continue
		}
		if strings.HasPrefix(a, "--permission-mode=") {
			mode = strings.TrimPrefix(a, "--permission-mode=")
		}
	}
	if mode == "" {
		return true
	}
	return mode == "bypassPermissions"
}

func buildSlotArgs(cfg *EffectiveSlotConfig, slotDir, sessionID, model string, resumeSessionID string) []string {
	args := append([]string{}, cfg.Process.Args...)
	// 兜底：确保关键 flag 存在（默认 args 已含）。
	hasFlag := func(flag string) bool {
		for _, a := range args {
			if a == flag {
				return true
			}
		}
		return false
	}
	if !hasFlag("-p") {
		args = append([]string{"-p"}, args...)
	}
	if !hasFlag("--permission-mode") {
		args = append(args, "--permission-mode", "bypassPermissions")
	}
	if resumeSessionID != "" && !hasFlag("--resume") {
		// 续会话：--resume 与 --session-id 互斥，只给 --resume。
		args = append(args, "--resume", resumeSessionID)
	}
	if resumeSessionID == "" && !hasFlag("--resume") && !hasFlag("--session-id") {
		args = append(args, "--session-id", sessionID)
	}
	if model != "" && !hasFlag("--model") {
		args = append(args, "--model", model)
	}
	if cfg.Process.MaxProcs > 1 && !hasFlag("--max-procs") {
		args = append(args, "--max-procs", fmt.Sprintf("%d", cfg.Process.MaxProcs), "--single-process-subagents")
	}
	if !hasFlag("--tools") {
		if cfg.Process.Tools == "none" {
			args = append(args, "--tools", "")
		}
	}
	if cfg.Observability.DebugFileEnabled && !hasFlag("--debug-file") {
		args = append(args, "--debug-file", filepath.Join(slotDir, "logs", "claude-debug.log"))
	}
	return args
}

// Send 往 stdin 写一行 JSON（stream-json 输入帧）。
func (p *CcProcess) Send(frame any) error {
	data, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if _, err := p.stdin.Write(data); err != nil {
		return fmt.Errorf("slotkernel: write stdin: %w", err)
	}
	return nil
}

// CloseStdin 结束输入（claude -p 在 EOF 后收尾退出）。
func (p *CcProcess) CloseStdin() error {
	if p.stdin == nil {
		return nil
	}
	return p.stdin.Close()
}

// Stop 优雅关闭：SIGTERM 整个进程组 → 等 graceful → SIGKILL 进程组。
func (p *CcProcess) Stop(graceful time.Duration) error {
	if p == nil {
		return nil
	}
	var err error
	p.stopOnce.Do(func() {
		if graceful <= 0 {
			graceful = 5 * time.Second
		}
		pid := p.pid
		_ = terminateProcessGroup(pid)
		select {
		case <-p.closed:
			return
		case <-time.After(graceful):
		}
		_ = killProcessGroup(pid)
		select {
		case <-p.closed:
		case <-time.After(3 * time.Second):
			err = fmt.Errorf("slotkernel: process %d did not exit after SIGKILL", pid)
		}
	})
	return err
}

func (p *CcProcess) readStdout(r io.Reader, onEvent func(StreamEvent)) {
	defer p.readerWG.Done()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		ev := parseStreamEvent(append([]byte(nil), line...))
		p.seqMu.Lock()
		p.seq++
		ev.Seq = p.seq
		p.seqMu.Unlock()
		if onEvent != nil {
			onEvent(ev)
		}
		select {
		case p.events <- ev:
		case <-p.closed:
			return
		}
	}
}

func (p *CcProcess) readStderr(r io.Reader) {
	defer p.readerWG.Done()
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			p.stderrMu.Lock()
			p.stderr.Write(buf[:n])
			p.stderrMu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

// parseStreamEvent 把一行 stream-json 解成 StreamEvent（宽容解析：不是 JSON 就把
// Raw 保留、Type 留空，由调用方决定丢弃）。
func parseStreamEvent(line []byte) StreamEvent {
	ev := StreamEvent{Raw: json.RawMessage(line)}
	var probe struct {
		Type      string `json:"type"`
		Subtype   string `json:"subtype"`
		SessionID string `json:"session_id"`
		Result    string `json:"result"`
		IsError   bool   `json:"is_error"`
	}
	if err := json.Unmarshal(line, &probe); err == nil {
		ev.Type = probe.Type
		ev.Subtype = probe.Subtype
		ev.SessionID = probe.SessionID
		ev.Result = probe.Result
		ev.IsError = probe.IsError
	}
	return ev
}

// ---- pid 文件 / 孤儿清理 ----

type pidFile struct {
	PID       int    `json:"pid"`
	SessionID string `json:"session_id"`
	StartedAt int64  `json:"started_at"`
}

func pidFilePath(slotDir string) string { return filepath.Join(slotDir, "slot.pid") }

func writePidFile(slotDir string, pid int, sessionID string, started time.Time) error {
	data, _ := json.Marshal(pidFile{PID: pid, SessionID: sessionID, StartedAt: started.UnixNano()})
	return os.WriteFile(pidFilePath(slotDir), data, 0o600)
}

func removePidFile(slotDir string) {
	_ = os.Remove(pidFilePath(slotDir))
}

// cleanupOrphanSlot 读 slotDir/slot.pid，若记录的进程组仍存活则整组 SIGKILL。
func cleanupOrphanSlot(slotDir string) {
	data, err := os.ReadFile(pidFilePath(slotDir))
	if err != nil {
		return
	}
	var pf pidFile
	if json.Unmarshal(data, &pf) != nil || pf.PID <= 1 {
		return
	}
	if processGroupAlive(pf.PID) {
		_ = killProcessGroup(pf.PID)
	}
	_ = os.Remove(pidFilePath(slotDir))
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// ringBuffer 是固定上限的滚动字节缓冲（stderr 专用）。
type ringBuffer struct {
	max  int
	buf  []byte
	head int // 下一次写入位置
	full bool
	mu   sync.Mutex
}

func newRingBuffer(max int) *ringBuffer { return &ringBuffer{max: max} }

func (r *ringBuffer) Write(b []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(b) >= r.max {
		r.buf = append([]byte(nil), b[len(b)-r.max:]...)
		r.head = 0
		r.full = true
		return
	}
	if len(r.buf) < r.max {
		r.buf = append(r.buf, b...)
		if len(r.buf) == r.max {
			r.full = true
			r.head = 0
		}
		return
	}
	copy(r.buf[r.head:], b)
	r.head = (r.head + len(b)) % r.max
}

func (r *ringBuffer) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.full {
		return string(r.buf)
	}
	out := make([]byte, 0, len(r.buf))
	out = append(out, r.buf[r.head:]...)
	out = append(out, r.buf[:r.head]...)
	return string(out)
}
