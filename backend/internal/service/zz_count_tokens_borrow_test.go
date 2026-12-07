package service

import (
	"encoding/json"
	"testing"

	"github.com/tidwall/gjson"
	"github.com/stretchr/testify/require"
)

func TestCountTokensBorrowableBodySanitizes(t *testing.T) {
	body := []byte(`{
		"model":"claude-opus-4-8",
		"max_tokens":4096,
		"stream":true,
		"stop_sequences":["\n\n"],
		"system":[{"type":"text","text":"You are helpful."}],
		"messages":[{"role":"user","content":"who are you"}],
		"thinking":{"type":"adaptive","display":"summarized"},
		"tools":[{"name":"t","description":"d","input_schema":{"type":"object"}}]
	}`)

	out, err := countTokensBorrowableBody(body)
	require.NoError(t, err)
	require.True(t, json.Valid(out))

	// 生成相关字段必须被剥掉
	require.False(t, gjson.GetBytes(out, "stream").Exists(), "stream must be dropped")
	require.False(t, gjson.GetBytes(out, "stop_sequences").Exists(), "stop_sequences must be dropped")

	// 计量相关字段必须保留
	require.Equal(t, "claude-opus-4-8", gjson.GetBytes(out, "model").String())
	require.Equal(t, "who are you", gjson.GetBytes(out, "messages.0.content").String())
	require.Equal(t, "You are helpful.", gjson.GetBytes(out, "system.0.text").String())
	require.Equal(t, "adaptive", gjson.GetBytes(out, "thinking.type").String())
	require.Equal(t, "t", gjson.GetBytes(out, "tools.0.name").String())

	// max_tokens 固定为 1
	require.Equal(t, int64(1), gjson.GetBytes(out, "max_tokens").Int())
}

func TestCountTokensBorrowableBodyRejectsInvalid(t *testing.T) {
	_, err := countTokensBorrowableBody([]byte(`{not json`))
	require.Error(t, err)

	_, err = countTokensBorrowableBody(nil)
	require.Error(t, err)
}
