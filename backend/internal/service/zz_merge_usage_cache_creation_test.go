package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 上游 message_start 给的是完整 cache_creation（两个键），message_delta 只给
// 「本次用过的那一侧」。浅合并会让 delta 的残缺对象整块覆盖 start 的完整对象，
// 聚合出的非流式响应就只剩一个键，客户端读另一个键得到 undefined。
func TestMergeUsageObjectKeepsCacheCreationKeys(t *testing.T) {
	start := json.RawMessage(`{"input_tokens":7,"cache_creation_input_tokens":6583,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":6583,"ephemeral_1h_input_tokens":0},"output_tokens":1}`)
	delta := []byte(`{"input_tokens":7,"cache_creation_input_tokens":6583,"cache_read_input_tokens":0,"output_tokens":4,"output_tokens_details":{"thinking_tokens":0},"cache_creation":{"ephemeral_5m_input_tokens":6583}}`)

	merged := mergeUsageObject(start, delta)

	require.Equal(t, int64(6583), gjson.GetBytes(merged, "cache_creation.ephemeral_5m_input_tokens").Int())
	require.True(t, gjson.GetBytes(merged, "cache_creation.ephemeral_1h_input_tokens").Exists(),
		"1h 键在 message_delta 里缺失，必须保留 message_start 的值而不是被覆盖掉")
	require.Equal(t, int64(0), gjson.GetBytes(merged, "cache_creation.ephemeral_1h_input_tokens").Int())
	require.Equal(t, int64(4), gjson.GetBytes(merged, "output_tokens").Int(), "delta 的新值要覆盖")
	require.Equal(t, int64(0), gjson.GetBytes(merged, "output_tokens_details.thinking_tokens").Int())
}

// 1h 缓存场景：delta 只给 1h 一侧，5m 侧要从 start 保留。
func TestMergeUsageObjectKeepsFiveMinuteSide(t *testing.T) {
	start := json.RawMessage(`{"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":4200}}`)
	delta := []byte(`{"cache_creation":{"ephemeral_1h_input_tokens":4200}}`)

	merged := mergeUsageObject(start, delta)

	require.Equal(t, int64(0), gjson.GetBytes(merged, "cache_creation.ephemeral_5m_input_tokens").Int())
	require.Equal(t, int64(4200), gjson.GetBytes(merged, "cache_creation.ephemeral_1h_input_tokens").Int())
}

// 没有 cache_creation 对象时（不缓存场景）不应凭空造出这一层。
func TestMergeUsageObjectWithoutCacheCreation(t *testing.T) {
	start := json.RawMessage(`{"input_tokens":8,"output_tokens":1}`)
	delta := []byte(`{"input_tokens":8,"output_tokens":9}`)

	merged := mergeUsageObject(start, delta)

	require.False(t, gjson.GetBytes(merged, "cache_creation").Exists())
	require.Equal(t, int64(9), gjson.GetBytes(merged, "output_tokens").Int())
}
