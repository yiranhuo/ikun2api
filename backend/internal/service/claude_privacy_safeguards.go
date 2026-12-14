package service

import (
	"github.com/tidwall/gjson"
)

// SanitizeClaudePrivacySafeguards 在选号、计费和正文审计之前处理安全上下文。
// 不提前改写其余业务内容，避免影响 Claude Code 识别与现有会话机制。
//
// safeguards 是 Claude Code 客户端的本地权限判断上下文（工作目录、Git 状态、
// 规则根、受信目录、浏览器基线与分类器输入）。它有两个性质决定了在这里只能
// 整块丢弃：
//
//  1. 它是私有上下文的集合。逐字段脱敏需要穷举客户端 schema，而客户端每加一个
//     字段，旧的白名单就会把整条请求打成 400（不再转发），客户端反而更不可用。
//  2. 它不参与上游推理的路由、计费与正文审计。丢弃它不影响模型看到的对话内容。
//
// 因此这里只保留一个动作：把 safeguards 从包络里整体摘掉，其余字段逐字节透传。
func SanitizeClaudePrivacySafeguards(body []byte) ([]byte, error) {
	var err error
	body, err = SanitizeClaudePrivacyAuxiliary(body)
	if err != nil {
		return nil, err
	}
	if !gjson.GetBytes(body, "safeguards").Exists() {
		return body, nil
	}
	return filterClaudePrivacyObject(body, nil, func(name string, value gjson.Result) ([]byte, bool, error) {
		if name == "safeguards" {
			return nil, false, nil
		}
		return []byte(value.Raw), true, nil
	})
}
