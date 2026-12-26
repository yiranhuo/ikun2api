package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/claude"
	"github.com/MACOS-DO/sub4api/internal/slotkernel"
)

const (
	// BundledClaudeCLIPathDefault 是运行镜像内置 Claude Code CLI 的默认路径：
	// Dockerfile / Dockerfile.goreleaser 把 npm 官方 musl 包解压到这里。
	BundledClaudeCLIPathDefault = "/opt/claude-code/claude"
	// BundledClaudeCLIPathEnv 覆盖内置 CLI 的探测路径（本地二进制部署时用）。
	BundledClaudeCLIPathEnv = "IKUN_CLAUDE_CLI_PATH"
	// BundledSlotKernelAutoseedEnv 设为 false/0/off/no 时关闭首次启动自动写入。
	BundledSlotKernelAutoseedEnv = "IKUN_SLOT_KERNEL_AUTOSEED"
)

func bundledClaudeCLIPath() string {
	if p := strings.TrimSpace(os.Getenv(BundledClaudeCLIPathEnv)); p != "" {
		return p
	}
	return BundledClaudeCLIPathDefault
}

func bundledSlotKernelAutoseedDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(BundledSlotKernelAutoseedEnv))) {
	case "false", "0", "off", "no":
		return true
	}
	return false
}

// defaultBundledSlotKernelSettings 返回「镜像内置 CLI」场景下首次启动写入的默认配置：
// 槽内核 + CRAG 逐轮原生内核开启，官方全量人设、调用方工具桥接、遥测硬闸开启
// （闸门按账号绑定代理出站），容量取保守值（2 槽 / 每账号 1 槽 / 1 个进程）。
// 不修改 slotkernel.DefaultSlotKernelSettings() 本身（保持 enabled=false fail-closed）。
func defaultBundledSlotKernelSettings(baseDir, cliPath string) *slotkernel.SlotKernelSettings {
	s := slotkernel.DefaultSlotKernelSettings()
	s.Enabled = true
	s.Process.CLIPath = cliPath
	s.Process.RequiredVersion = claude.SlotKernelTargetVersion
	s.Process.MaxProcs = 1
	s.Capacity.MaxSlots = 2
	s.Capacity.MaxSlotsPerAccount = 1
	s.Capacity.QueueTimeoutSeconds = 120
	crag := &slotkernel.SlotCrag{
		Enabled:                true,
		PersonaPreset:          "official_full",
		ContinuationTTLSeconds: 60,
		NativeToolsMode:        "caller",
	}
	if abs, err := filepath.Abs(baseDir); err == nil {
		crag.WorkingDir = filepath.Join(abs, "work")
	}
	if tz := strings.TrimSpace(os.Getenv("TZ")); tz != "" {
		if _, err := time.LoadLocation(tz); err == nil {
			crag.Timezone = tz
		}
	}
	s.Crag = crag
	return s
}

// SeedBundledSlotKernelSettings 在首次启动（settings 表没有 slot_kernel_settings 行）
// 且运行环境里存在与 slot kernel 目标版本一致的 Claude Code CLI 时，把一整套
// 可用的槽内核 + CRAG 配置写入 settings。已有配置（管理员保存过）绝不覆盖；
// CLI 缺失时保持默认 disabled；版本不一致/不可执行时返回错误由调用方记日志并保持
// 默认 disabled（fail-closed）。
func SeedBundledSlotKernelSettings(ctx context.Context, settingService *SettingService, baseDir string) error {
	if settingService == nil || bundledSlotKernelAutoseedDisabled() {
		return nil
	}
	_, _, gerr := settingService.GetSlotKernelSettingsRaw(ctx)
	if gerr == nil {
		return nil
	}
	if !errors.Is(gerr, slotkernel.ErrSettingMissing) {
		return fmt.Errorf("read slot kernel settings: %w", gerr)
	}
	cliPath := bundledClaudeCLIPath()
	info, serr := os.Stat(cliPath)
	if serr != nil {
		if errors.Is(serr, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat bundled claude cli: %w", serr)
	}
	if info.IsDir() || info.Mode()&0o111 == 0 {
		return fmt.Errorf("bundled claude cli %s is not executable", cliPath)
	}
	checkCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	version, verr := slotkernel.CheckClaudeVersion(checkCtx, cliPath, 15*time.Second)
	if verr != nil {
		return fmt.Errorf("bundled claude cli unusable: %w", verr)
	}
	if version != claude.SlotKernelTargetVersion {
		return fmt.Errorf("bundled claude cli version %s != slot kernel target %s", version, claude.SlotKernelTargetVersion)
	}
	settings := defaultBundledSlotKernelSettings(baseDir, cliPath)
	if err := slotkernel.ValidateSlotKernelSettingsStruct(settings); err != nil {
		return err
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	if _, err := settingService.SetSlotKernelSettingsRaw(ctx, string(raw), 0); err != nil {
		return fmt.Errorf("persist bundled slot kernel settings: %w", err)
	}
	if provider := settingService.SlotKernelSettingsProvider(); provider != nil {
		provider.Invalidate()
	}
	log.Printf("[slotkernel] seeded bundled defaults: cli_path=%s cli_version=%s crag=official_full", cliPath, version)
	return nil
}
