//go:build unix

package slotkernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// writeFakeClaude 写一个假的 claude 可执行脚本：
//   - 带 --version 时输出 "2.1.353 (Claude Code)"
//   - 否则把进程环境里所有非白名单变量的名字打印到 stderr，然后读 stdin 的每一行
//     输出一条 stream_event，最后在收到 EOF 后输出 result 事件并退出
func writeFakeClaude(t *testing.T, dir, version string, onStart string) string {
	t.Helper()
	path := filepath.Join(dir, "fake-claude")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "` + version + ` (Claude Code)"
  exit 0
fi
# 记录收到的 argv 与环境变量名（值不落盘，避免泄漏）
printf '%s\n' "$@" > "` + dir + `/argv.txt"
env | sed 's/=.*//' | sort > "` + dir + `/envnames.txt"
` + onStart + `
while IFS= read -r line; do
  printf '{"type":"stream_event","event":"input","raw":%s}\n' "$(printf '%s' "$line" | sed 's/\\/\\\\/g; s/"/\\"/g; s/^/"/; s/$/"/')"
  case "$line" in
    *'"type":"user"'*) ;;
  esac
  case "$line" in
    *"__EXIT__"*) break ;;
  esac
done
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"sess-1","result":"ok"}\n' 
exit 0
`
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755))
	return path
}

func processConfig(cliPath string) *EffectiveSlotConfig {
	s := DefaultSlotKernelSettings()
	s.Process.CLIPath = cliPath
	s.Process.RequiredVersion = "2.1.353"
	s.Process.MaxProcs = 1
	return &EffectiveSlotConfig{SlotKernelSettings: *s, AccountID: 99, Source: "global"}
}

func TestBuildSlotEnv_WhitelistOnly(t *testing.T) {
	s := DefaultSlotKernelSettings()
	env := BuildSlotEnv(s, "/slot/a", "http://127.0.0.1:18910", 99, map[string]string{
		"NODE_EXTRA_CA_CERTS":          "/slot/ca.pem",
		"https_proxy":                  "http://evil:1", // 小写变体不在白名单 → 丢弃
		"CLAUDE_CODE_ENABLE_TELEMETRY": "1",             // 禁止键 → 丢弃
		"ANTHROPIC_API_KEY":            "sk-ant-should-not-pass",
		"MY_RANDOM":                    "x",
	})
	kv := map[string]string{}
	for _, e := range env {
		parts := strings.SplitN(e, "=", 2)
		kv[parts[0]] = parts[1]
	}
	// 槽目录隔离
	require.Equal(t, "/slot/a/home", kv["HOME"])
	require.Equal(t, "/slot/a/claude-config", kv["CLAUDE_CONFIG_DIR"])
	require.Equal(t, "/slot/a/tmp", kv["TMPDIR"])
	require.Equal(t, "UTC", kv["TZ"])
	require.Equal(t, "dumb", kv["TERM"])
	// 白名单内允许的额外项
	require.Equal(t, "/slot/ca.pem", kv["NODE_EXTRA_CA_CERTS"])
	// 禁止与不在白名单的都不出现
	_, ok := kv["CLAUDE_CODE_ENABLE_TELEMETRY"]
	require.False(t, ok)
	_, ok = kv["ANTHROPIC_API_KEY"]
	require.False(t, ok)
	_, ok = kv["MY_RANDOM"]
	require.False(t, ok)
	require.Equal(t, "http://127.0.0.1:18910", kv["https_proxy"], "lowercase proxy set from proxyURL, not from extra")
	// telemetry.profile=off 默认：11 键遥测关闭组必须在
	for k := range TelemetryOffEnv {
		_, ok := kv[k]
		require.True(t, ok, "telemetry off env missing %s", k)
	}
	require.NoError(t, ValidateTelemetryEnv(kv))
}

func TestBuildSlotEnv_NoProxyNoProxyEnv(t *testing.T) {
	env := BuildSlotEnv(DefaultSlotKernelSettings(), "/slot/a", "", 1, nil)
	for _, e := range env {
		require.False(t, strings.HasPrefix(e, "HTTPS_PROXY="), "no proxy should not set HTTPS_PROXY")
	}
	// 父进程的敏感 env 绝不会透传
	for _, e := range env {
		require.False(t, strings.HasPrefix(e, "ANTHROPIC_AUTH_TOKEN="))
	}
}

func TestStartCcProcess_EnvWhitelistOnlyAndStreamJSON(t *testing.T) {
	dir := t.TempDir()
	cli := writeFakeClaude(t, dir, "2.1.353", "")
	// 给人为可能泄漏的父环境变量先设上（宿主机上可能本来就有）
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "parent-secret")
	t.Setenv("CLAUDE_CODE_ENABLE_TELEMETRY", "1")

	cfg := processConfig(cli)
	cfg.Process.Tools = "none"
	slotDir := filepath.Join(t.TempDir(), "slot1")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	p, err := StartCcProcess(ctx, cfg, slotDir, "http://127.0.0.1:18910", ProcessOptions{Model: "claude-opus-4-5", ExtraEnv: map[string]string{"FAKE_SESSION_ID": "sess-1"}})
	require.NoError(t, err)
	require.Greater(t, p.Pid(), 1)
	require.NotEmpty(t, p.SessionID())

	// 发一帧
	require.NoError(t, p.Send(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": "hi"}}))
	require.NoError(t, p.CloseStdin())

	// 收事件直到通道关闭
	var got []StreamEvent
	timeout := time.After(10 * time.Second)
collect:
	for {
		select {
		case ev, ok := <-p.Events():
			if !ok {
				break collect
			}
			got = append(got, ev)
		case <-timeout:
			t.Fatal("timed out waiting for events")
		}
	}
	require.NotEmpty(t, got)
	var sawResult, sawStream bool
	for _, ev := range got {
		if ev.Type == "result" {
			sawResult = true
			require.Equal(t, "ok", ev.Result)
			require.Equal(t, "sess-1", ev.SessionID)
		}
		if ev.Type == "stream_event" {
			sawStream = true
		}
	}
	require.True(t, sawStream, "should see echoed stream_event from stdin")
	require.True(t, sawResult, "should see final result event")
	// 进程退出后 done 通道应收到 nil（exit 0）
	select {
	case err := <-p.Done():
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("done channel not signaled")
	}

	// argv 校验：带 -p --input-format stream-json --output-format stream-json --verbose --tools ""
	argvData, err := os.ReadFile(filepath.Join(dir, "argv.txt"))
	require.NoError(t, err)
	argv := strings.Split(strings.TrimSpace(string(argvData)), "\n")
	joined := "\x00" + strings.Join(argv, "\x00") + "\x00"
	for _, want := range []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--include-partial-messages", "--verbose", "--permission-mode", "bypassPermissions", "--session-id", p.SessionID(), "--model", "claude-opus-4-5", "--tools"} {
		require.Contains(t, joined, "\x00"+want+"\x00", "argv missing %q in %q", want, joined)
	}
	require.NotContains(t, joined, "--dangerously-skip-permissions")

	// 环境变量名：父进程的敏感项与遥测开启项绝不能出现；off 组 11 键必须在
	envNamesData, err := os.ReadFile(filepath.Join(dir, "envnames.txt"))
	require.NoError(t, err)
	envNames := strings.Split(strings.TrimSpace(string(envNamesData)), "\n")
	nameSet := map[string]bool{}
	for _, n := range envNames {
		nameSet[n] = true
	}
	for _, forbidden := range []string{"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY", "CLAUDE_CODE_ENABLE_TELEMETRY", "CLAUDE_CODE_ATTRIBUTION_HEADER"} {
		require.False(t, nameSet[forbidden], "forbidden env var %s leaked into slot process", forbidden)
	}
	for k := range TelemetryOffEnv {
		require.True(t, nameSet[k], "telemetry off env %s missing in slot process", k)
	}
	require.True(t, nameSet["HOME"])
	require.True(t, nameSet["CLAUDE_CONFIG_DIR"])
	// pid 文件在进程退出后已被移除
	_, statErr := os.Stat(filepath.Join(slotDir, "slot.pid"))
	require.True(t, os.IsNotExist(statErr), "slot.pid should be removed after exit")
}

func TestStartCcProcess_VersionMismatchRefuses(t *testing.T) {
	dir := t.TempDir()
	cli := writeFakeClaude(t, dir, "2.1.352", "")
	cfg := processConfig(cli) // requires 2.1.353
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := StartCcProcess(ctx, cfg, filepath.Join(t.TempDir(), "slot"), "", ProcessOptions{})
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrVersionMismatch), "got %v", err)
	require.Contains(t, err.Error(), "2.1.352")
}

func TestStop_SendsSigtermToProcessGroup(t *testing.T) {
	dir := t.TempDir()
	// 假 claude：忽略 SIGTERM（trap ''），并起一个子 sleep，把子进程 pid 写到文件。
	cli := writeFakeClaude(t, dir, "2.1.353", `trap '' TERM
sleep 60 &
echo $! > "`+dir+`/child.pid"
`)
	cfg := processConfig(cli)
	slotDir := filepath.Join(t.TempDir(), "slot")
	p, err := StartCcProcess(context.Background(), cfg, slotDir, "", ProcessOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(dir, "child.pid"))
		return err == nil
	}, 5*time.Second, 20*time.Millisecond)
	childBytes, err := os.ReadFile(filepath.Join(dir, "child.pid"))
	require.NoError(t, err)
	childPID, err := strconv.Atoi(strings.TrimSpace(string(childBytes)))
	require.NoError(t, err)
	require.Greater(t, childPID, 1)

	// Stop：SIGTERM 被忽略 → 等 graceful 后 SIGKILL 整个进程组 → 子进程也必须死
	start := time.Now()
	require.NoError(t, p.Stop(300*time.Millisecond))
	elapsed := time.Since(start)
	require.GreaterOrEqual(t, elapsed, 250*time.Millisecond, "should wait graceful before SIGKILL")
	// 进程与子进程都不能活着（信号 0 探测 ESRCH）
	require.Eventually(t, func() bool {
		return syscall.Kill(childPID, 0) != nil
	}, 3*time.Second, 50*time.Millisecond, "child in process group should be dead after SIGKILL")
	require.NotNil(t, syscall.Kill(p.Pid(), 0), "slot process should be dead")
}

func TestStop_GracefulExitOnSigterm(t *testing.T) {
	dir := t.TempDir()
	// 默认行为：SIGTERM 结束；不读 stdin 阻塞
	cli := writeFakeClaude(t, dir, "2.1.353", "sleep 60 &\nwait $!\n")
	cfg := processConfig(cli)
	slotDir := filepath.Join(t.TempDir(), "slot")
	p, err := StartCcProcess(context.Background(), cfg, slotDir, "", ProcessOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return syscall.Kill(-p.Pid(), 0) == nil
	}, 3*time.Second, 20*time.Millisecond)
	start := time.Now()
	require.NoError(t, p.Stop(5*time.Second))
	require.Less(t, time.Since(start), 3*time.Second, "graceful SIGTERM should exit quickly")
}

func TestOrphanCleanupOnStart(t *testing.T) {
	dir := t.TempDir()
	cli := writeFakeClaude(t, dir, "2.1.353", "trap '' TERM\nsleep 120 &\nwait $!\n")
	cfg := processConfig(cli)
	slotDir := filepath.Join(t.TempDir(), "slot")
	// 直接手工造一个「上一次留下的进程组」并写 pid 文件
	orphan := exec.Command("sh", "-c", "trap '' TERM; sleep 120")
	setProcessGroup(orphan)
	require.NoError(t, orphan.Start())
	go func() { _ = orphan.Wait() }()
	pid := orphan.Process.Pid
	t.Cleanup(func() { _ = killProcessGroup(pid) })
	require.NoError(t, os.MkdirAll(slotDir, 0o700))
	require.NoError(t, writePidFile(slotDir, pid, "old-session", time.Now().Add(-time.Hour)))
	require.True(t, processGroupAlive(pid))

	// 启动新进程前，孤儿应被整组 SIGKILL
	p, err := StartCcProcess(context.Background(), cfg, slotDir, "", ProcessOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Stop(time.Second) })
	require.Eventually(t, func() bool {
		return syscall.Kill(pid, 0) != nil
	}, 3*time.Second, 30*time.Millisecond, "orphan process group should be killed on slot start")
	// 新 pid 文件写的是自己
	data, err := os.ReadFile(pidFilePath(slotDir))
	require.NoError(t, err)
	var pf pidFile
	require.NoError(t, json.Unmarshal(data, &pf))
	require.Equal(t, p.Pid(), pf.PID)
}

func TestParseStreamEventTolerant(t *testing.T) {
	ev := parseStreamEvent([]byte(`{"type":"assistant","session_id":"s1","message":{"id":"m"}}`))
	require.Equal(t, "assistant", ev.Type)
	require.Equal(t, "s1", ev.SessionID)
	// 非 JSON 行：不 panic，Type 为空，Raw 保留
	ev2 := parseStreamEvent([]byte(`not json at all`))
	require.Empty(t, ev2.Type)
	require.Equal(t, "not json at all", string(ev2.Raw))
}

var _ = fmt.Sprintf

func TestBuildSlotEnv_IsSandboxForBypassPermissions(t *testing.T) {
	envOf := func(args []string) map[string]string {
		s := DefaultSlotKernelSettings()
		s.Process.Args = args
		kv := map[string]string{}
		for _, e := range BuildSlotEnv(s, "/slot/a", "", 7, map[string]string{"MY_RANDOM": "x"}) {
			if i := strings.IndexByte(e, '='); i > 0 {
				kv[e[:i]] = e[i+1:]
			}
		}
		return kv
	}
	// 默认 args 没写 --permission-mode → buildSlotArgs 会补 bypassPermissions → 必须注入 IS_SANDBOX。
	base := envOf(DefaultSlotKernelSettings().Process.Args)
	require.Equal(t, "1", base["IS_SANDBOX"])
	// 显式 bypassPermissions（空格与 = 两种写法）。
	require.Equal(t, "1", envOf([]string{"-p", "--permission-mode", "bypassPermissions"})["IS_SANDBOX"])
	require.Equal(t, "1", envOf([]string{"-p", "--permission-mode=bypassPermissions"})["IS_SANDBOX"])
	// 显式 default / plan：不注入，保持 v1 语义（非 bypass 模式不会自动放行）。
	_, ok := envOf([]string{"-p", "--permission-mode", "default"})["IS_SANDBOX"]
	require.False(t, ok)
	_, ok = envOf([]string{"-p", "--permission-mode=acceptEdits"})["IS_SANDBOX"]
	require.False(t, ok)
	// 外部即便传了 IS_SANDBOX 也不允许覆盖成其他值（extra 无白名单也被 BuildSlotEnv 拒绝）。
	kv := map[string]string{}
	for _, e := range BuildSlotEnv(DefaultSlotKernelSettings(), "/slot/a", "", 7, map[string]string{"IS_SANDBOX": "0"}) {
		if i := strings.IndexByte(e, '='); i > 0 {
			kv[e[:i]] = e[i+1:]
		}
	}
	require.Equal(t, "1", kv["IS_SANDBOX"])
}

// TestBuildSlotEnv_DisablesDeferredToolSearch pins ENABLE_TOOL_SEARCH=false for
// the legacy M1 slot path as well: 2.1.353 flips to deferred tool loading
// (ToolSearch + DeferredToolPlaceholder only in the first upstream request)
// when the caller supplies many tools over SDK MCP, which would hide every
// caller tool from the model on the first turn.
func TestBuildSlotEnv_DisablesDeferredToolSearch(t *testing.T) {
	s := DefaultSlotKernelSettings()
	kv := map[string]string{}
	for _, e := range BuildSlotEnv(s, "/slot/a", "http://127.0.0.1:18910", 7, map[string]string{"ENABLE_TOOL_SEARCH": "true"}) {
		if i := strings.IndexByte(e, '='); i > 0 {
			kv[e[:i]] = e[i+1:]
		}
	}
	require.Equal(t, "false", kv["ENABLE_TOOL_SEARCH"], "slot path must pin ENABLE_TOOL_SEARCH=false even if extra tries to override")
	require.Equal(t, "1", kv["CLAUDE_AGENT_SDK_MCP_NO_PREFIX"])
}
