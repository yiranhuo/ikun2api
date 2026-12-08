package service

import (
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 仿真开关必须能被面板单独关掉：关掉后对应仿真不得再改写请求体。
// 这三条断言的是「开关 → 上下文快照 → 转发路径」这条链的最后一环。
func TestGatewayEmulationEnabledDefaultsToTrue(t *testing.T) {
	c, _ := gin.CreateTestContext(nil)
	// 没有写入过快照时必须全开：直接调 buildUpstreamRequest 的旧路径
	// 不经过 applyGatewayFidelityRequestRewrites，缺省关闭会让仿真静默失效。
	require.True(t, GatewayCompactionEmulationEnabled(c))
	require.True(t, GatewayThinkingBindingEmulationEnabled(c))
	require.True(t, GatewayPrewarmEmulationEnabled(c))
}

func TestGatewayEmulationEnabledHonorsSnapshot(t *testing.T) {
	c, _ := gin.CreateTestContext(nil)
	setGatewayEmulationFlags(c, gatewayEmulationFlags{
		compaction:      false,
		thinkingBinding: true,
		prewarm:         false,
	})
	require.False(t, GatewayCompactionEmulationEnabled(c))
	require.True(t, GatewayThinkingBindingEmulationEnabled(c))
	require.False(t, GatewayPrewarmEmulationEnabled(c))
}

func TestGatewayEmulationEnabledNilContext(t *testing.T) {
	require.True(t, GatewayCompactionEmulationEnabled(nil))
	require.True(t, GatewayThinkingBindingEmulationEnabled(nil))
	require.True(t, GatewayPrewarmEmulationEnabled(nil))
}

// 三个仿真开关必须能在缺字段的老配置里回填成默认值 true，
// 否则线上老 JSON 会让它们静默变成关。
func TestGatewayFidelityEmulationDefaultsBackfilled(t *testing.T) {
	defaults := DefaultGatewayFidelitySettings()
	require.True(t, defaults.CompactionEmulation)
	require.True(t, defaults.ThinkingBindingEmulation)
	require.True(t, defaults.PrewarmEmulation)
}

// 签名引擎的正文绑定开关同样要能在缺字段的老配置里回填成 true。
func TestThinkingSignatureBindContentDefault(t *testing.T) {
	require.True(t, DefaultThinkingSignatureEngineSettings().BindThinkingContent)
}
