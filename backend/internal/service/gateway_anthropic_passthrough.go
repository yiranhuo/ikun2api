package service

// 本文件由 gateway_service.go 纯移动拆分而来：Anthropic APIKey 直通
// （passthrough）转发路径及其流式/非流式响应与 usage 解析。仅做代码搬迁，
// 无任何行为变更。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/logger"
	"github.com/MACOS-DO/sub4api/internal/util/responseheaders"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/MACOS-DO/sub4api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
)

type anthropicPassthroughForwardInput struct {
	Body          []byte
	Parsed        *ParsedRequest
	RequestModel  string
	OriginalModel string
	RequestStream bool
	StartTime     time.Time
}

func (s *GatewayService) forwardAnthropicAPIKeyPassthrough(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	reqModel string,
	originalModel string,
	reqStream bool,
	startTime time.Time,
) (*ForwardResult, error) {
	return s.forwardAnthropicAPIKeyPassthroughWithInput(ctx, c, account, anthropicPassthroughForwardInput{
		Body:          body,
		RequestModel:  reqModel,
		OriginalModel: originalModel,
		RequestStream: reqStream,
		StartTime:     startTime,
	})
}

func (s *GatewayService) forwardAnthropicAPIKeyPassthroughWithInput(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	input anthropicPassthroughForwardInput,
) (*ForwardResult, error) {
	token, tokenType, err := s.GetAccessToken(ctx, account)
	if err != nil {
		return nil, err
	}
	if tokenType != "apikey" {
		return nil, fmt.Errorf("anthropic api key passthrough requires apikey token, got: %s", tokenType)
	}

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	logger.LegacyPrintf("service.gateway", "[Anthropic 自动透传] 命中 API Key 透传分支: account=%d name=%s model=%s stream=%v",
		account.ID, account.Name, input.RequestModel, input.RequestStream)

	if c != nil {
		c.Set("anthropic_passthrough", true)
	}
	// Pre-filter: strip empty text blocks (including nested in tool_result) to prevent upstream 400.
	input.Body = StripEmptyTextBlocks(input.Body)
	// Pre-filter: strip web-search history blocks the upstream cannot accept
	// (emulation-synthesized ones always; genuine ones additionally for
	// passback-required third-party upstreams such as GLM/Kimi/DeepSeek,
	// which reject server_tool_use with 400). input.RequestModel 已是映射后的模型 ID。
	input.Body = FilterWebSearchHistoryBlocks(input.Body, input.RequestModel)
	if input.Parsed != nil {
		// 透传分支也会改写实际 wire body，成功 usage hash 依赖这里同步当前 body。
		if err := input.Parsed.ReplaceBody(input.Body); err != nil {
			return nil, err
		}
	}

	// 主动换签（入方向）：客户端历史里带的假签名在这里换回上游真签名。
	// 必须放在所有其他 body 改写之前——后面那些 strip/filter 是按 block 位置
	// 操作的，先换签不改变位置，反过来则有风险。
	if input.RequestModel != input.OriginalModel || s.thinkingSignatureRewriteActive(ctx) {
		restore := s.restoreThinkingSignatures(ctx, input.Body, s.thinkingSignatureRejectUnknown(ctx), input.RequestModel)
		if restore.Restored > 0 || restore.Unknown > 0 {
			input.Body = restore.Body
			if input.Parsed != nil {
				if err := input.Parsed.ReplaceBody(input.Body); err != nil {
					return nil, err
				}
			}
			logger.LegacyPrintf("service.gateway", "[thinking signature] restored=%d unknown=%d account=%d model=%s",
				restore.Restored, restore.Unknown, account.ID, input.RequestModel)
		}
		if restore.RejectedAt != "" {
			// 假签名还原不了：拒绝比放行更安全。放行会让上游给出一个位置完全
			// 不同、文案完全不同的 400，客户端反而找不到问题。
			//
			// 这里必须自己把 400 写出去，不能只 return err：handler 拿到 err 后会走
			// ensureForwardErrorResponse 兜底，那会把已经判定的 400 改写成 502
			// Upstream request failed，客户端看到的错误码与官方对不上。
			var err error
			if restore.RejectReason == thinkingSignatureFieldMissing {
				// thinking 块缺 signature 字段，官方也是 400，但文案是 schema 校验那套：
				// messages.N.content.M.thinking.signature: Field required
				err = newThinkingSignatureFieldMissingError(restore.RejectedAt)
			} else {
				err = newThinkingSignatureUnknownError(restore.RejectedAt)
			}
			// 用官方信封写出：顶层带 request_id，字段顺序与官方一致。
			writeAnthropicOfficialError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
			return nil, err
		}
	}

	// Keep the same bounded, session-scoped recovery state as the normal Claude
	// forward path. API Key passthrough remains byte-for-byte untouched on
	// successful requests; this state is consulted only after an explicit 400
	// invalid-thinking-signature response.
	metadataSession := ""
	if identity := ParseMetadataUserID(gjson.GetBytes(input.Body, "metadata.user_id").String()); identity != nil {
		metadataSession = identity.SessionID
	}
	thinkingScope, canRememberThinking := claudeThinkingRecoveryScope(c, account, input.RequestModel, metadataSession)
	thinkingRecoveryEnabled := s.settingService != nil && s.settingService.IsSignatureRectifierEnabled(ctx)
	// 保真度门控：未显式携带 thinking-binding-controls beta 的请求不做任何
	// thinking 历史改写，让上游的签名校验结果原样返回（带 beta 才允许修复）。
	thinkingRepairAllowed := s.gatewayFidelityAllowSignatureRepair(ctx, c, account, input.Parsed)
	if !thinkingRepairAllowed {
		thinkingRecoveryEnabled = false
	}
	if supportsClaudeThinkingHistoryRecovery(account, input.RequestModel) && canRememberThinking && thinkingRecoveryEnabled {
		known := s.claudeThinkingRecovery.known(thinkingScope, time.Now())
		if len(known) > 0 {
			if clean, _, changed := stripClaudeThinkingHistory(input.Body, known); changed {
				input.Body = clean
				if input.Parsed != nil {
					if err := input.Parsed.ReplaceBody(input.Body); err != nil {
						return nil, err
					}
				}
				logger.LegacyPrintf("service.gateway", "Account %d: reused accepted thinking history recovery in passthrough", account.ID)
			}
		}
	}

	// 上游流式 / 下游同步：面板打开后，非流式请求也以 stream=true 发给上游，拿到
	// 完整 SSE 再聚合成一份 message JSON 返回。这样上游很早就开始吐数据，不会在
	// 非流式下长时间空转被 Cloudflare 掐成 524（实测 latency_ms 125297）。
	forceUpstreamStream := s.gatewayFidelityShouldForceUpstreamStream(ctx, account, input.Parsed)
	if forceUpstreamStream {
		if updated, ok := gatewayFidelityForceStreamBody(input.Body); ok {
			input.Body = updated
			if input.Parsed != nil {
				if err := input.Parsed.ReplaceBody(input.Body); err != nil {
					return nil, err
				}
			}
			logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] 上游流式 / 下游同步已启用: account=%d model=%s", account.ID, input.RequestModel)
		}
	}

	var resp *http.Response
	retryStart := time.Now()
	retriedThinkingSignature := false
	for attempt := 1; attempt <= maxRetryAttempts; attempt++ {
		upstreamCtx, releaseUpstreamCtx := detachStreamUpstreamContext(ctx, input.RequestStream || forceUpstreamStream)
		upstreamReq, wireBody, err := s.buildUpstreamRequestAnthropicAPIKeyPassthrough(upstreamCtx, c, account, input.Body, token)
		releaseUpstreamCtx()
		if err != nil {
			return nil, err
		}
		if input.Parsed != nil && !bytes.Equal(wireBody, input.Body) {
			// build 阶段会按 beta 能力清理 body，发送前同步到 ParsedRequest 当前视图。
			if err := input.Parsed.ReplaceBody(wireBody); err != nil {
				return nil, err
			}
			input.Body = input.Parsed.Body.Bytes()
		}

		resp, err = s.httpUpstream.DoWithTLS(upstreamReq, proxyURL, account.ID, account.Concurrency, s.tlsFPProfileService.ResolveTLSProfile(account))
		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			return nil, s.handleUpstreamTransportError(ctx, c, account, err, OpsUpstreamErrorEvent{
				UpstreamURL: safeUpstreamURL(upstreamReq.URL.String()),
				Passthrough: true,
			})
		}

		// A precise Anthropic thinking-signature 400 is safe to repair once on the
		// same API Key account. Other 400 responses stay untouched and continue
		// through the existing passthrough handling below.
		if resp.StatusCode == http.StatusBadRequest && !retriedThinkingSignature && thinkingRepairAllowed {
			respBody, readErr := s.readUpstreamErrorBody(resp)
			if readErr == nil {
				// 后续会换成内存读取器，替换前先释放原上游响应，避免 400 分支泄漏连接。
				_ = resp.Body.Close()
				originalHeader := resp.Header.Clone()
				shouldRepair := s.shouldRectifySignatureError(ctx, account, respBody, input.RequestModel)
				if !shouldRepair {
					resp.Body = io.NopCloser(bytes.NewReader(respBody))
				} else {
					if ctx.Err() != nil {
						resp.Body = io.NopCloser(bytes.NewReader(respBody))
						break
					}
					if clean, recovered, changed := stripClaudeThinkingHistory(input.Body, nil); changed {
						retriedThinkingSignature = true
						retryCtx, releaseRetryCtx := detachStreamUpstreamContext(ctx, input.RequestStream || forceUpstreamStream)
						retryReq, retryWireBody, buildErr := s.buildUpstreamRequestAnthropicAPIKeyPassthrough(retryCtx, c, account, clean, token)
						releaseRetryCtx()
						if buildErr == nil {
							retryResp, retryErr := s.httpUpstream.DoWithTLS(retryReq, proxyURL, account.ID, account.Concurrency, s.tlsFPProfileService.ResolveTLSProfile(account))
							if retryErr == nil && retryResp != nil && retryResp.StatusCode < 400 {
								input.Body = retryWireBody
								if input.Parsed != nil {
									if err := input.Parsed.ReplaceBody(input.Body); err != nil {
										_ = retryResp.Body.Close()
										return nil, err
									}
								}
								if canRememberThinking {
									s.claudeThinkingRecovery.remember(thinkingScope, recovered, time.Now())
								}
								logger.LegacyPrintf("service.gateway", "Account %d: passthrough thinking block retry succeeded (historical thinking removed)", account.ID)
								resp = retryResp
								break
							}
							if retryResp != nil && retryResp.Body != nil {
								_ = retryResp.Body.Close()
							}
						}
					}
					// Repair failed or no thinking block was removable: preserve the
					// original upstream 400 body for the caller.
					resp = &http.Response{StatusCode: http.StatusBadRequest, Header: originalHeader, Body: io.NopCloser(bytes.NewReader(respBody))}
				}
			}
		}

		// 透传分支禁止 400 请求体降级重试（该重试会改写请求体）
		if resp.StatusCode >= 400 && resp.StatusCode != 400 && s.shouldRetryUpstreamError(account, resp.StatusCode) {
			if attempt < maxRetryAttempts {
				elapsed := time.Since(retryStart)
				if elapsed >= maxRetryElapsed {
					break
				}

				delay := retryBackoffDelay(attempt)
				remaining := maxRetryElapsed - elapsed
				if delay > remaining {
					delay = remaining
				}
				if delay <= 0 {
					break
				}

				respBody, _ := s.readUpstreamErrorBody(resp)
				_ = resp.Body.Close()
				if isDisabledAnthropicAPIKey(account, resp.StatusCode, respBody) {
					resp.Body = io.NopCloser(bytes.NewReader(respBody))
					break
				}
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					ProxyID:            opsUpstreamProxyID(account),
					ProxyName:          opsUpstreamProxyName(account),
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  resp.Header.Get("x-request-id"),
					UpstreamURL:        safeUpstreamURL(upstreamReq.URL.String()),
					Passthrough:        true,
					Kind:               "retry",
					Message:            extractUpstreamErrorMessage(respBody),
					Detail: func() string {
						if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
							return truncateString(string(respBody), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
						}
						return ""
					}(),
				})
				logger.LegacyPrintf("service.gateway", "Anthropic passthrough account %d: upstream error %d, retry %d/%d after %v (elapsed=%v/%v)",
					account.ID, resp.StatusCode, attempt, maxRetryAttempts, delay, elapsed, maxRetryElapsed)
				if err := sleepWithContext(ctx, delay); err != nil {
					return nil, err
				}
				continue
			}
			break
		}

		break
	}
	if resp == nil || resp.Body == nil {
		return nil, errors.New("upstream request failed: empty response")
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 && s.shouldRetryUpstreamError(account, resp.StatusCode) {
		if s.shouldFailoverUpstreamError(resp.StatusCode) {
			respBody, _ := s.readUpstreamErrorBody(resp)
			_ = resp.Body.Close()
			resp.Body = io.NopCloser(bytes.NewReader(respBody))

			logger.LegacyPrintf("service.gateway", "[Anthropic Passthrough] Upstream error (retry exhausted, failover): Account=%d(%s) Status=%d RequestID=%s Body=%s",
				account.ID, account.Name, resp.StatusCode, resp.Header.Get("x-request-id"), truncateString(string(respBody), 1000))

			s.handleRetryExhaustedSideEffects(ctx, resp, account, input.RequestModel)
			appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
				ProxyID:            opsUpstreamProxyID(account),
				ProxyName:          opsUpstreamProxyName(account),
				Platform:           account.Platform,
				AccountID:          account.ID,
				AccountName:        account.Name,
				UpstreamStatusCode: resp.StatusCode,
				UpstreamRequestID:  resp.Header.Get("x-request-id"),
				Passthrough:        true,
				Kind:               "retry_exhausted_failover",
				Message:            extractUpstreamErrorMessage(respBody),
				Detail: func() string {
					if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
						return truncateString(string(respBody), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
					}
					return ""
				}(),
			})
			return nil, &UpstreamFailoverError{
				StatusCode:             resp.StatusCode,
				ResponseBody:           respBody,
				RetryableOnSameAccount: account.IsPoolMode() && account.IsPoolModeRetryableStatus(resp.StatusCode) && !isDisabledAnthropicAPIKey(account, resp.StatusCode, respBody),
			}
		}
		return s.handleRetryExhaustedError(ctx, resp, c, account, input.RequestModel)
	}

	if resp.StatusCode >= 400 && s.shouldFailoverUpstreamError(resp.StatusCode) {
		respBody, _ := s.readUpstreamErrorBody(resp)
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(respBody))

		logger.LegacyPrintf("service.gateway", "[Anthropic Passthrough] Upstream error (failover): Account=%d(%s) Status=%d RequestID=%s Body=%s",
			account.ID, account.Name, resp.StatusCode, resp.Header.Get("x-request-id"), truncateString(string(respBody), 1000))

		s.handleFailoverSideEffects(ctx, resp, account, input.RequestModel)
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			ProxyID:            opsUpstreamProxyID(account),
			ProxyName:          opsUpstreamProxyName(account),
			Platform:           account.Platform,
			AccountID:          account.ID,
			AccountName:        account.Name,
			UpstreamStatusCode: resp.StatusCode,
			UpstreamRequestID:  resp.Header.Get("x-request-id"),
			Passthrough:        true,
			Kind:               "failover",
			Message:            extractUpstreamErrorMessage(respBody),
			Detail: func() string {
				if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
					return truncateString(string(respBody), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
				}
				return ""
			}(),
		})
		return nil, &UpstreamFailoverError{
			StatusCode:             resp.StatusCode,
			ResponseBody:           respBody,
			RetryableOnSameAccount: account.IsPoolMode() && account.IsPoolModeRetryableStatus(resp.StatusCode) && !isDisabledAnthropicAPIKey(account, resp.StatusCode, respBody),
		}
	}

	if resp.StatusCode >= 400 {
		return s.handleErrorResponse(ctx, resp, c, account, input.RequestModel)
	}

	// 上游已回 2xx：此刻它已经开始按 input_tokens 计费。主转发路径在
	// gateway_forward.go 里同一位置触发这个回调，透传分支此前漏了——而生产上
	// 大部分流量正是走透传，导致「上游已计费但没拿到 usage」的请求完全没有
	// 被标记，补记逻辑形同虚设。这里补上，语义与主路径一致。
	if input.Parsed != nil && input.Parsed.OnUpstreamAccepted != nil {
		input.Parsed.OnUpstreamAccepted()
	}

	var usage *ClaudeUsage
	var firstTokenMs *int
	var clientDisconnect bool
	if input.RequestStream {
		streamResult, err := s.handleStreamingResponseAnthropicAPIKeyPassthrough(ctx, resp, c, account, input.StartTime, input.RequestModel)
		if err != nil {
			// 流中断时保留已观测到的 usage 与错误一起返回，避免上游已计量的请求
			// 完全漏记漏计费（issue #5148）。
			if partial := partialStreamUsageResult(c, resp, streamResult, input.OriginalModel, input.RequestModel, input.StartTime, err); partial != nil {
				return partial, err
			}
			return nil, err
		}
		usage = streamResult.usage
		firstTokenMs = streamResult.firstTokenMs
		clientDisconnect = streamResult.clientDisconnect
	} else if forceUpstreamStream {
		// 上游已被强制成流式，这里把整段 SSE 聚合成同步响应再写回客户端。
		usage, err = s.handleNonStreamingFromAnthropicPassthroughStream(ctx, resp, c, account, input.Body, input.StartTime, input.RequestModel)
		if err != nil {
			return nil, err
		}
	} else {
		usage, err = s.handleNonStreamingResponseAnthropicAPIKeyPassthrough(ctx, resp, c, account)
		if err != nil {
			return nil, err
		}
	}
	if usage == nil {
		usage = &ClaudeUsage{}
	}

	return &ForwardResult{
		RequestID:                     resp.Header.Get("x-request-id"),
		UpstreamHeaders:               resp.Header,
		Usage:                         *usage,
		Model:                         input.OriginalModel,
		UpstreamModel:                 input.RequestModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		Stream:                        input.RequestStream,
		Duration:                      time.Since(input.StartTime),
		FirstTokenMs:                  firstTokenMs,
		ClientDisconnect:              clientDisconnect,
	}, nil
}

func (s *GatewayService) buildUpstreamRequestAnthropicAPIKeyPassthrough(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	token string,
) (*http.Request, []byte, error) {
	// 原样 body 透传账号（accounts.extra.anthropic_raw_body_passthrough=true）跳过隐私裁剪，
	// 使未知字段与客户端实验字段 1:1 到达上游；默认关闭，保持既有裁剪行为。
	rawBodyPassthrough := account.IsAnthropicRawBodyPassthroughEnabled()
	if !rawBodyPassthrough {
		cleanBody, err := sanitizeClaudePrivacyBody(body)
		if err != nil {
			return nil, nil, err
		}
		body = cleanBody
	}
	body = stripDeferredToolCacheControl(body)
	// 网关侧压缩仿真：客户端带 context_management.edits[].type=compact* 且历史超过 trigger
	// 阈值时，在此折叠历史并在响应阶段回写 compaction 块，不依赖客户端 beta token。
	// 受面板开关控制：上游自己实现了真压缩时关掉，避免两侧摘要口径冲突。
	if GatewayCompactionEmulationEnabled(c) {
		body = emulateClaudeCompaction(c, body)
	}
	// thinking-binding-controls 仿真：客户端声明 block_binding.prefix_mismatch_behavior
	// =drop_block 时，网关侧直接丢掉历史 thinking 块，并在响应里补
	// input_transformations 回执。必须排在压缩仿真之后：压缩会重排 messages，
	// 先丢块再压缩需要重新索引。同样受面板开关控制。
	if GatewayThinkingBindingEmulationEnabled(c) {
		body = emulateClaudeThinkingDropBlock(c, body)
	}
	// 与 buildUpstreamRequest 同源的 base 协议化：CN/多协议账号按协议 base 拼
	// /v1/messages（无 ?beta=true）；classic anthropic 保持
	// GetBaseURL()+"/v1/messages?beta=true"。认证 / clamp 与本次实际选用的 base 同源。
	targetURL := claudeAPIURL
	baseURL := getAnthropicGatewayBaseURL(account)
	if account.Type == AccountTypeAPIKey {
		protocolTargetURL, err := s.anthropicUpstreamTargetURL(account, "/v1/messages")
		if err != nil {
			return nil, nil, err
		}
		if protocolTargetURL != "" {
			targetURL = protocolTargetURL
		} else if account.Platform != PlatformAnthropic {
			return nil, nil, fmt.Errorf("account %d (%s) has no anthropic base url and cannot default to api.anthropic.com", account.ID, account.Platform)
		}
	}

	// 能力维度 body sanitize：透传路径上 anthropic-beta header 原样透传客户端值，
	// 依此决定是否保留 body 中的 context_management。避免“客户端 body 带字段但
	// header 忘记带 beta token”的客户端 bug 在透传场景下让上游 400。
	clientBeta := ""
	if c != nil && c.Request != nil {
		clientBeta = getHeaderRaw(c.Request.Header, "anthropic-beta")
	}
	// 账号覆写了 anthropic-beta 时，覆写值即最终上游值：净化以覆写值为准
	if beta, ok := account.HeaderOverrideValue("anthropic-beta"); ok {
		clientBeta = beta
	}
	if sanitized, changed := sanitizeAnthropicBodyForBetaTokens(body, clientBeta); changed {
		body = sanitized
	}

	// Ollama Cloud DeepSeek 出站 max_tokens clamp：判定与上方 targetURL 的
	// base 取值同源，详见 helper 注释。
	body = clampOllamaCloudAnthropicMessagesMaxTokens(account, baseURL, body)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}

	if c != nil && c.Request != nil {
		for key, values := range c.Request.Header {
			lowerKey := strings.ToLower(strings.TrimSpace(key))
			if !allowedHeaders[lowerKey] {
				continue
			}
			wireKey := resolveWireCasing(key)
			for _, v := range values {
				addHeaderRaw(req.Header, wireKey, v)
			}
		}
	}

	// 覆盖入站鉴权残留，并注入上游认证
	req.Header.Del("authorization")
	req.Header.Del("x-api-key")
	req.Header.Del("x-goog-api-key")
	req.Header.Del("cookie")
	// Ollama Cloud Anthropic 兼容端点按实际 base_url 强制 Bearer（同上方
	// targetURL 的 base 取值），其余保持 extra/default 行为。
	setAnthropicAPIKeyAuthHeader(req.Header, account, token, baseURL)

	if getHeaderRaw(req.Header, "content-type") == "" {
		setHeaderRaw(req.Header, "content-type", "application/json")
	}
	if getHeaderRaw(req.Header, "anthropic-version") == "" {
		setHeaderRaw(req.Header, "anthropic-version", "2023-06-01")
	}

	// 账号级请求头覆写（最终生效，覆盖上面所有来源的同名头）
	account.ApplyHeaderOverrides(req.Context(), req.Header)
	filterSonnet55ToolsetBetaHeader(req.Header, body, gjson.GetBytes(body, "model").String())
	if !rawBodyPassthrough {
		sanitizeClaudePrivacyHeadersForAccount(req.Header, account)
	}

	return req, body, nil
}

func (s *GatewayService) handleStreamingResponseAnthropicAPIKeyPassthrough(
	ctx context.Context,
	resp *http.Response,
	c *gin.Context,
	account *Account,
	startTime time.Time,
	model string,
) (*streamingResult, error) {
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	if s.rateLimitService != nil {
		s.rateLimitService.UpdateSessionWindow(ctx, account, resp.Header)
	}
	// 响应侧计费漂移观测（防封）：整条流收敛到一个 service_tier 观测。
	billingSniffer := &slotBillingSniffer{}
	defer func() { s.recordSlotBillingTier(account, resp.Header, billingSniffer.tier) }()

	w := c.Writer
	flusher, ok := w.(http.Flusher)
	if !ok {
		return nil, errors.New("streaming not supported")
	}

	writerSizeBeforeStream := w.Size()
	headersWritten := false
	streamCommitted := false
	commitHeaders := func() {
		if headersWritten {
			return
		}
		headersWritten = true
		writeAnthropicPassthroughResponseHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)

		contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
		if contentType == "" {
			contentType = "text/event-stream"
		}
		c.Header("Content-Type", contentType)
		if c.Writer.Header().Get("Cache-Control") == "" {
			c.Header("Cache-Control", "no-cache")
		}
		if c.Writer.Header().Get("Connection") == "" {
			c.Header("Connection", "keep-alive")
		}
		c.Header("X-Accel-Buffering", "no")
		if v := resp.Header.Get("x-request-id"); v != "" {
			c.Header("x-request-id", v)
		}
	}
	isClientUncommitted := func() bool {
		return !streamCommitted && w.Size() == writerSizeBeforeStream
	}

	usage := &ClaudeUsage{}
	var firstTokenMs *int
	clientDisconnected := false
	var partial apicompat.PartialOutputMeter
	defer func() {
		usage.OutputTokens = partial.Finish(usage.OutputTokens, clientDisconnected || (c.Request != nil && c.Request.Context().Err() != nil))
	}()
	sawTerminalEvent := false
	sawInBandError := false
	sawNonPingData := false

	writeLineToClient := func(rawLine string) {
		if clientDisconnected {
			return
		}
		commitHeaders()
		streamCommitted = true
		restored := reverseToolNamesIfPresentString(c, rawLine)
		if _, err := io.WriteString(w, restored); err != nil {
			clientDisconnected = true
			logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] Client disconnected during streaming, continue draining upstream for usage: account=%d", account.ID)
			return
		}
		if _, err := io.WriteString(w, "\n"); err != nil {
			clientDisconnected = true
			logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] Client disconnected during streaming, continue draining upstream for usage: account=%d", account.ID)
		}
	}

	// 主动换签（出方向）：流式下扣住上游真签名，换成我们自己的再下发。
	sigRewrite := s.newThinkingSignatureRewriteState(ctx, model)

	scanner := bufio.NewScanner(resp.Body)
	maxLineSize := defaultMaxLineSize
	if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
		maxLineSize = s.cfg.Gateway.MaxLineSize
	}
	scanBuf := getSSEScannerBuf64K()
	scanner.Buffer(scanBuf[:0], maxLineSize)
	scanner.Split(newBoundedSSESplit(s.cfg, maxLineSize, nil))

	type scanEvent struct {
		line string
		err  error
	}
	events := make(chan scanEvent, 16)
	done := make(chan struct{})
	queueBudget := newSSEQueueBudget(s.cfg)
	sendEvent := func(ev scanEvent) bool {
		if !queueBudget.acquire(len(ev.line), done) {
			return false
		}
		select {
		case events <- ev:
			return true
		case <-done:
			queueBudget.release(len(ev.line))
			return false
		}
	}
	var lastReadAt int64
	atomic.StoreInt64(&lastReadAt, time.Now().UnixNano())
	go func(scanBuf *sseScannerBuf64K) {
		defer putSSEScannerBuf64K(scanBuf)
		defer close(events)
		for scanner.Scan() {
			atomic.StoreInt64(&lastReadAt, time.Now().UnixNano())
			if !sendEvent(scanEvent{line: scanner.Text()}) {
				return
			}
		}
		if err := scanner.Err(); err != nil {
			_ = sendEvent(scanEvent{err: err})
		}
	}(scanBuf)
	defer close(done)

	streamInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamDataIntervalTimeout > 0 {
		streamInterval = time.Duration(s.cfg.Gateway.StreamDataIntervalTimeout) * time.Second
	}
	var intervalTicker *time.Ticker
	if streamInterval > 0 {
		intervalTicker = time.NewTicker(streamInterval)
		defer intervalTicker.Stop()
	}
	var intervalCh <-chan time.Time
	if intervalTicker != nil {
		intervalCh = intervalTicker.C
	}

	keepaliveInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamKeepaliveInterval > 0 {
		keepaliveInterval = time.Duration(s.cfg.Gateway.StreamKeepaliveInterval) * time.Second
	}
	var keepaliveTimer *time.Timer
	if keepaliveInterval > 0 {
		keepaliveTimer = time.NewTimer(keepaliveInterval)
		defer keepaliveTimer.Stop()
	}
	var keepaliveCh <-chan time.Time
	if keepaliveTimer != nil {
		keepaliveCh = keepaliveTimer.C
	}
	lastDataAt := time.Now()
	resetKeepaliveTimer := func() {
		if keepaliveTimer == nil {
			return
		}
		if !keepaliveTimer.Stop() {
			select {
			case <-keepaliveTimer.C:
			default:
			}
		}
		keepaliveTimer.Reset(keepaliveInterval)
	}
	inPartialEvent := false
	clientModel := compositeClientModel(ctx, "")

	writeBlock := func(block string) bool {
		if clientDisconnected {
			return false
		}
		commitHeaders()
		streamCommitted = true
		restored := reverseToolNamesIfPresent(c, []byte(block))
		if _, err := io.WriteString(w, string(restored)); err != nil {
			clientDisconnected = true
			logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] Client disconnected during streaming, continue draining upstream for usage: account=%d", account.ID)
			return false
		}
		flusher.Flush()
		lastDataAt = time.Now()
		resetKeepaliveTimer()
		return true
	}
	processCompleteEvent := func(lines []string) {
		event := parseAnthropicSSEEvent(lines)
		if isClientUncommitted() && (event.eventName == "ping" || strings.TrimSpace(gjson.Get(event.data, "type").String()) == "ping" || sseLinesOnlyComments(lines)) {
			return
		}
		if event.hasData && strings.TrimSpace(event.data) != "" && event.eventName != "ping" {
			sawNonPingData = true
		}
		if event.hasData {
			data := strings.TrimSpace(event.data)
			billingSniffer.observe([]byte(data))
			observer.ObserveAnthropic([]byte(data))
			if data != "" && anthropicStreamEventIsTerminal(event.eventName, data) {
				sawTerminalEvent = true
			}
			if firstTokenMs == nil && data != "" && data != "[DONE]" {
				ms := int(time.Since(startTime).Milliseconds())
				firstTokenMs = &ms
			}
			partial.ObserveAnthropic(event.data, event.eventName)
			if MarkClaudeRefusalPayload(c, claudeAccountPlatform(account), []byte(data), usage) {
				UpdateOpsCyberPolicyUsage(c, usage.InputTokens+usage.CacheCreationInputTokens+usage.CacheReadInputTokens, usage.OutputTokens)
			}
			parseSSEUsagePassthrough(event.data, usage)
		}
		if sigRewrite != nil && event.hasData {
			rewritten, drop := sigRewrite.transformStreamEvent(event.data)
			if drop {
				// 真签名事件被扣下：不写这一块，但补发的假签名已经在下面排队。
				if sigRewrite.pendingSignature != "" {
					signatureEvent := fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":%d,\"delta\":{\"type\":\"signature_delta\",\"signature\":%q}}\n\n",
						sigRewrite.pendingIndex, sigRewrite.pendingSignature)
					sigRewrite.pendingSignature = ""
					_ = writeBlock(signatureEvent)
				}
				return
			}
			if rewritten != event.data {
				if updated := event.blockWithData(rewritten); updated != "" {
					_ = writeBlock(updated)
					return
				}
			}
			// content_block_stop 前先把假签名补发出去，顺序与官方一致。
			if sigRewrite.pendingSignature != "" && gjson.Get(event.data, "type").String() == "content_block_stop" {
				signatureEvent := fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":%d,\"delta\":{\"type\":\"signature_delta\",\"signature\":%q}}\n\n",
					sigRewrite.pendingIndex, sigRewrite.pendingSignature)
				sigRewrite.pendingSignature = ""
				_ = writeBlock(signatureEvent)
			}
		}
		block := event.rawBlock()
		// 流式不改写 content：注入 compaction 块需要同步重排后续 content_block_* 的 index，
		// 对不支持该块类型的客户端风险高于收益，压缩仿真回执仅在非流式响应里给出。
		if clientModel != "" && event.hasData && gjson.Get(event.data, "type").String() == "message_start" && gjson.Get(event.data, "message.model").Exists() {
			if rewritten, err := sjson.Set(event.data, "message.model", clientModel); err == nil {
				block = event.blockWithData(rewritten)
			}
		}
		// thinking-binding-controls 回执（流式）：官方把 input_transformations 放在
		// message_start.message 里。上游带了这个 beta 时会自己回一个空数组，
		// 我们真丢过块就必须改写它，否则客户端看到 [] 会以为没丢。
		if event.hasData && gjson.Get(event.data, "type").String() == "message_start" {
			if rewritten, ok := injectClaudeThinkingDroppedTransformStream(c, event.data); ok {
				block = event.blockWithData(rewritten)
			}
		}
		_ = writeBlock(block)
	}

	var pendingEventLines []string

	currentEventIsError := false

	currentEventErrorData := ""

	resetCurrentEvent := func() {
		pendingEventLines = pendingEventLines[:0]

		currentEventIsError = false

		currentEventErrorData = ""

		inPartialEvent = false
	}

	// finalizeInBandError 处理当前缓冲的带内 SSE 错误事件：
	//   - 无论响应是否已提交给客户端，均对账号执行错误策略（含池模式下的临时不可调度规则）；
	//   - 若响应尚未提交且语义状态码满足 failover 条件，返回 UpstreamFailoverError 供上层切号；
	//   - 否则将原始错误事件透传刷出给客户端并标记 ResponseCommitted，防止上层再补写通用 502 帧。
	finalizeInBandError := func(appendBlankLine bool) *UpstreamFailoverError {
		sawInBandError = true
		rawBody := []byte(strings.TrimSpace(currentEventErrorData))
		safeguardHit := MarkClaudeSafeguardError(c, claudeAccountPlatform(account), http.StatusOK, rawBody, usage)
		if !safeguardHit {
			semanticStatus := anthropicPassthroughStreamErrorStatus(rawBody)
			canFailover := s.shouldFailoverUpstreamError(semanticStatus)
			allowAccountPolicy := canFailover || semanticStatus == http.StatusPaymentRequired
			shouldDisable := s.applyAnthropicPassthroughStreamErrorSideEffects(ctx, c, account, semanticStatus, rawBody, model, allowAccountPolicy)

			if allowAccountPolicy {
				s.recordAnthropicPassthroughStreamErrorOps(c, account, resp, semanticStatus, rawBody)
			}

			if isClientUncommitted() && canFailover {
				return &UpstreamFailoverError{
					StatusCode:             semanticStatus,
					ResponseBody:           rawBody,
					RetryableOnSameAccount: !shouldDisable && account != nil && account.IsPoolMode() && account.IsPoolModeRetryableStatus(semanticStatus),
				}
			}
		} else if mark := GetOpsCyberPolicy(c); mark != nil {
			setOpsUpstreamError(c, http.StatusBadRequest, mark.Message, truncateString(string(rawBody), 2048))
		}

		for _, pending := range pendingEventLines {
			writeLineToClient(pending)
		}
		if appendBlankLine && !clientDisconnected {
			writeLineToClient("")
			if !clientDisconnected {
				flusher.Flush()
				lastDataAt = time.Now()
				resetKeepaliveTimer()
			}
		}
		if c != nil && streamCommitted {
			MarkResponseCommitted(c)
		}
		return nil
	}

	for {
		select {
		case ev, ok := <-events:
			if ok {
				queueBudget.release(len(ev.line))
			}
			if !ok {
				// bufio.Scanner does not emit a trailing blank line at EOF.
				// Dispatch the final buffered event once; a message_stop
				// header without data still cannot mark the stream terminal.
				if len(pendingEventLines) > 0 {
					event := parseAnthropicSSEEvent(pendingEventLines)
					if event.eventName == "error" || gjson.Get(event.data, "type").String() == "error" {
						currentEventIsError = true
						currentEventErrorData = event.data
						if failure := finalizeInBandError(true); failure != nil {
							return nil, failure
						}
					} else {
						processCompleteEvent(pendingEventLines)
					}
					resetCurrentEvent()
				}
				if !clientDisconnected && streamCommitted {
					flusher.Flush()
				}
				if !sawTerminalEvent {
					if clientDisconnected && streamInterval > 0 {
						lastRead := time.Unix(0, atomic.LoadInt64(&lastReadAt))
						if time.Since(lastRead) >= streamInterval {
							return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: true}, fmt.Errorf("stream usage incomplete after timeout")
						}
					}
					if !sawInBandError && !clientDisconnected && !sawNonPingData && !usage.hasObservedTokens() {
						emptyBody := []byte(anthropicEmptyStreamErrorJSON)
						shouldDisable := s.applyAnthropicPassthroughStreamTempUnsched(ctx, c, account, http.StatusBadGateway, emptyBody, model)
						s.recordAnthropicPassthroughStreamErrorOps(c, account, resp, http.StatusBadGateway, emptyBody)
						if isClientUncommitted() {
							return nil, &UpstreamFailoverError{
								StatusCode:             http.StatusBadGateway,
								ResponseBody:           emptyBody,
								RetryableOnSameAccount: !shouldDisable && account != nil && account.IsPoolMode() && account.IsPoolModeRetryableStatus(http.StatusBadGateway),
							}
						}
					}
					return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: clientDisconnected}, fmt.Errorf("stream usage incomplete: missing terminal event")
				}
				return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: clientDisconnected}, nil
			}
			if ev.err != nil {
				if sawTerminalEvent {
					return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: clientDisconnected}, nil
				}
				if clientDisconnected {
					return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: true}, fmt.Errorf("stream usage incomplete after disconnect: %w", ev.err)
				}
				if errors.Is(ev.err, context.Canceled) || errors.Is(ev.err, context.DeadlineExceeded) {
					return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: true}, fmt.Errorf("stream usage incomplete: %w", ev.err)
				}
				if errors.Is(ev.err, bufio.ErrTooLong) {
					logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] SSE line too long: account=%d max_size=%d error=%v", account.ID, maxLineSize, ev.err)
					return &streamingResult{usage: usage, firstTokenMs: firstTokenMs}, ev.err
				}
				if currentEventIsError {
					if failoverErr := finalizeInBandError(false); failoverErr != nil {
						return nil, failoverErr
					}
					resetCurrentEvent()
					if !clientDisconnected && streamCommitted {
						flusher.Flush()
					}
				}
				return &streamingResult{usage: usage, firstTokenMs: firstTokenMs}, fmt.Errorf("stream read error: %w", ev.err)
			}

			line := ev.line
			if line == "" {
				if len(pendingEventLines) == 0 {
					// A bare blank line is still an SSE event boundary.
					if !clientDisconnected && streamCommitted {
						_ = writeBlock("\n")
					}
					continue
				}
				event := parseAnthropicSSEEvent(pendingEventLines)
				if event.eventName == "error" || gjson.Get(event.data, "type").String() == "error" {
					currentEventIsError = true
					currentEventErrorData = event.data
					if failure := finalizeInBandError(true); failure != nil {
						return nil, failure
					}
				} else {
					processCompleteEvent(pendingEventLines)
				}
				resetCurrentEvent()
				continue
			}
			pendingEventLines = append(pendingEventLines, line)
			if strings.EqualFold(line, "event: error") {
				currentEventIsError = true
			}
			if data, ok := extractAnthropicSSEDataLine(line); ok && (currentEventIsError || gjson.Get(data, "type").String() == "error") {
				currentEventIsError = true
				currentEventErrorData = data
			}
			inPartialEvent = true

		case <-intervalCh:
			lastRead := time.Unix(0, atomic.LoadInt64(&lastReadAt))
			if time.Since(lastRead) < streamInterval {
				continue
			}
			if clientDisconnected {
				return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: true}, fmt.Errorf("stream usage incomplete after timeout")
			}
			logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] Stream data interval timeout: account=%d model=%s interval=%s", account.ID, model, streamInterval)
			if s.rateLimitService != nil {
				s.rateLimitService.HandleStreamTimeout(ctx, account, model)
			}
			return &streamingResult{usage: usage, firstTokenMs: firstTokenMs}, fmt.Errorf("stream data interval timeout")

		case <-keepaliveCh:
			if clientDisconnected {
				continue
			}
			if inPartialEvent {
				resetKeepaliveTimer()
				continue
			}
			if time.Since(lastDataAt) < keepaliveInterval {
				resetKeepaliveTimer()
				continue
			}
			commitHeaders()
			streamCommitted = true
			if _, err := fmt.Fprint(w, "event: ping\ndata: {\"type\": \"ping\"}\n\n"); err != nil {
				clientDisconnected = true
				logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] Client disconnected during keepalive ping, continue draining upstream for usage: account=%d", account.ID)
				continue
			}
			flusher.Flush()
			lastDataAt = time.Now()
			resetKeepaliveTimer()
		}
	}
}

type anthropicSSEEvent struct {
	lines     []string
	eventName string
	data      string
	hasData   bool
}

// parseAnthropicSSEEvent applies the SSE event framing rules to one complete
// event. The caller must only pass lines terminated by an empty line; an EOF
// without that delimiter is not a complete event and must not update stream
// state.
func parseAnthropicSSEEvent(lines []string) anthropicSSEEvent {
	event := anthropicSSEEvent{lines: lines}
	dataLines := make([]string, 0, 1)
	for _, line := range lines {
		field, value, ok := parseAnthropicSSELine(line)
		if !ok {
			continue
		}
		switch field {
		case "event":
			event.eventName = value
		case "data":
			event.hasData = true
			dataLines = append(dataLines, value)
		}
	}
	event.data = strings.Join(dataLines, "\n")
	return event
}

func parseAnthropicSSELine(line string) (field, value string, ok bool) {
	if line == "" {
		return "", "", false
	}
	colon := strings.IndexByte(line, ':')
	if colon < 0 {
		return line, "", true
	}
	field = line[:colon]
	value = line[colon+1:]
	// SSE removes one optional U+0020 after the field separator.
	if strings.HasPrefix(value, " ") {
		value = value[1:]
	}
	return field, value, true
}

func (event anthropicSSEEvent) rawBlock() string {
	return strings.Join(event.lines, "\n") + "\n\n"
}

// blockWithData preserves comments and all non-data SSE fields when a JSON
// payload must be rewritten. Multiple data lines are replaced by one data
// field containing their protocol-defined newline-joined value.
func (event anthropicSSEEvent) blockWithData(data string) string {
	lines := make([]string, 0, len(event.lines)+1)
	replaced := false
	for _, line := range event.lines {
		field, _, ok := parseAnthropicSSELine(line)
		if ok && field == "data" {
			if !replaced {
				lines = append(lines, "data: "+data)
				replaced = true
			}
			continue
		}
		lines = append(lines, line)
	}
	if !replaced {
		lines = append(lines, "data: "+data)
	}
	return strings.Join(lines, "\n") + "\n\n"
}

const anthropicEmptyStreamErrorJSON = `{"type":"error","error":{"type":"upstream_error","message":"Upstream stream ended without a response"}}`

var anthropicStreamErrorStatusPaths = []string{
	"error.status_code",
	"error.status",
	"status_code",
	"status",
}

// anthropicPassthroughStreamErrorStatus 从 Anthropic 带内 SSE error JSON 提取语义 HTTP 状态码：
// 优先使用载荷显式携带的 4xx/5xx 状态码，否则按 error.type / error.code 归类，默认 502。
func anthropicPassthroughStreamErrorStatus(payload []byte) int {
	if len(payload) > 0 {
		for _, path := range anthropicStreamErrorStatusPaths {
			if status := int(gjson.GetBytes(payload, path).Int()); status >= 400 && status <= 599 {
				return status
			}
		}
		errType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "error.type").String()))
		errCode := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "error.code").String()))
		switch errType {
		case "overloaded_error":
			return 529
		case "rate_limit_error":
			return http.StatusTooManyRequests
		case "authentication_error":
			return http.StatusUnauthorized
		case "permission_error":
			return http.StatusForbidden
		case "billing_error":
			return http.StatusPaymentRequired
		case "not_found_error":
			return http.StatusNotFound
		case "request_too_large":
			return http.StatusRequestEntityTooLarge
		case "invalid_request_error":
			return http.StatusBadRequest
		}
		switch errCode {
		case "gateway_concurrency_limit", "rate_limit_exceeded":
			return http.StatusTooManyRequests
		case "overloaded", "overloaded_error":
			return 529
		}
	}
	return http.StatusBadGateway
}

func sseLinesOnlyComments(lines []string) bool {
	if len(lines) == 0 {
		return false
	}
	for _, line := range lines {
		if !strings.HasPrefix(strings.TrimSpace(line), ":") {
			return false
		}
	}
	return true
}

func anthropicPassthroughAccountStateContext(ctx context.Context, c *gin.Context) (context.Context, context.CancelFunc) {
	baseCtx := ctx
	if baseCtx == nil && c != nil && c.Request != nil {
		baseCtx = c.Request.Context()
	}
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(baseCtx), 5*time.Second)
}

// applyAnthropicPassthroughStreamErrorSideEffects 对带内 SSE 错误执行账号侧错误策略：
// 满足 failover 条件的状态码走 HandleUpstreamError（兼容池模式下的临时不可调度规则及模型级作用域），
// 其余状态码仅评估显式配置的临时不可调度规则。
func (s *GatewayService) applyAnthropicPassthroughStreamErrorSideEffects(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	statusCode int,
	payload []byte,
	model string,
	allowAccountPolicy bool,
) bool {
	if s == nil || s.rateLimitService == nil || s.rateLimitService.accountRepo == nil || account == nil {
		return false
	}
	if !allowAccountPolicy {
		return s.applyAnthropicPassthroughStreamTempUnsched(ctx, c, account, statusCode, payload, model)
	}
	stateCtx, cancel := anthropicPassthroughAccountStateContext(ctx, c)
	defer cancel()
	// 传入空响应头，避免将外层 HTTP 200 的正常头当作错误限流头解析。
	return s.rateLimitService.HandleUpstreamError(stateCtx, account, statusCode, http.Header{}, payload, model)
}

// applyAnthropicPassthroughStreamTempUnsched 仅评估账号显式配置的临时不可调度规则，
// 遵循 ShouldHandleErrorCode 与 tempUnschedRulesApply 门控，不触发默认永久停用。
func (s *GatewayService) applyAnthropicPassthroughStreamTempUnsched(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	statusCode int,
	payload []byte,
	model string,
) bool {
	if s == nil || s.rateLimitService == nil || s.rateLimitService.accountRepo == nil || account == nil || !account.IsTempUnschedulableEnabled() {
		return false
	}
	if !account.ShouldHandleErrorCode(statusCode) || !tempUnschedRulesApply(account, statusCode, payload, model) {
		return false
	}
	stateCtx, cancel := anthropicPassthroughAccountStateContext(ctx, c)
	defer cancel()
	stateCtx = withTempUnschedulableModel(stateCtx, []string{model})
	return s.rateLimitService.tryTempUnschedulable(stateCtx, account, statusCode, payload, model)
}

func (s *GatewayService) recordAnthropicPassthroughStreamErrorOps(
	c *gin.Context,
	account *Account,
	resp *http.Response,
	semanticStatus int,
	rawBody []byte,
) {
	upstreamMsg := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(rawBody)))
	upstreamDetail := ""
	if s != nil && s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		upstreamDetail = truncateString(string(rawBody), maxBytes)
	}
	reqID := ""
	if resp != nil {
		reqID = resp.Header.Get("x-request-id")
	}
	var accountID int64
	var accountName, platform string
	if account != nil {
		accountID = account.ID
		accountName = account.Name
		platform = account.Platform
	}
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           platform,
		AccountID:          accountID,
		AccountName:        accountName,
		UpstreamStatusCode: semanticStatus,
		UpstreamRequestID:  reqID,
		Passthrough:        true,
		Kind:               "stream_error",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})
	logger.LegacyPrintf("service.gateway",
		"[Anthropic passthrough] SSE error event in stream: Account=%d(%s) Status=%d RequestID=%s Body=%s",
		accountID, accountName, semanticStatus, reqID, truncateString(string(rawBody), 1000),
	)
}

func extractAnthropicSSEDataLine(line string) (string, bool) {
	field, value, ok := parseAnthropicSSELine(line)
	if !ok || field != "data" {
		return "", false
	}
	return value, true
}

// parseSSEUsagePassthrough 从 Anthropic SSE data 行提取 usage（包级函数：
// Anthropic 平台 passthrough 与国产供应商原生 Anthropic 直通共用）。
func parseSSEUsagePassthrough(data string, usage *ClaudeUsage) {
	if usage == nil || data == "" || data == "[DONE]" {
		return
	}

	parsed := gjson.Parse(data)
	switch parsed.Get("type").String() {
	case "message_start":
		msgUsage := parsed.Get("message.usage")
		if msgUsage.Exists() {
			usage.InputTokens = int(msgUsage.Get("input_tokens").Int())
			// 与通用解析一致：保留 message_start 已上报的输出用量，message_delta 的累计值随后覆盖。
			if v := msgUsage.Get("output_tokens").Int(); v > 0 {
				usage.OutputTokens = int(v)
			}

			mergeRawAnthropicCacheCreationUsage(msgUsage, usage)
			noteAnthropicThinkingTokens(msgUsage, usage)
		}
	case "message_delta":
		deltaUsage := parsed.Get("usage")
		if deltaUsage.Exists() {
			if v := deltaUsage.Get("input_tokens").Int(); v > 0 {
				usage.InputTokens = int(v)
			}
			if v := deltaUsage.Get("output_tokens").Int(); v > 0 {
				usage.OutputTokens = int(v)
			}
			mergeRawAnthropicCacheCreationUsage(deltaUsage, usage)
			noteAnthropicThinkingTokens(deltaUsage, usage)
		}
	default:
		usageNode := parsed.Get("usage")
		if !usageNode.Exists() || usageNode.Type == gjson.Null {
			usageNode = parsed.Get("message.usage")
		}
		mergeRawAnthropicCacheCreationUsage(usageNode, usage)
	}

	// Kimi's Anthropic-compatible stream uses input_tokens with two meanings:
	// message_start reports total prompt input, while message_delta reports only
	// uncached input. prompt_tokens remains the total in both events. Normalize
	// to ClaudeUsage's mutually-exclusive buckets so downstream billing does not
	// subtract cache tokens from an already-uncached value.
	usageNode := parsed.Get("usage")
	if parsed.Get("type").String() == "message_start" {
		usageNode = parsed.Get("message.usage")
	}
	if !usageNode.Exists() || usageNode.Type == gjson.Null {
		usageNode = parsed.Get("message.usage")
	}
	for _, path := range []string{"cache_read_input_tokens", "cached_tokens", "prompt_tokens_details.cached_tokens", "prompt_cache_hit_tokens"} {
		if value := usageNode.Get(path); value.Exists() && value.Type != gjson.Null {
			if tokens := int(value.Int()); tokens > 0 {
				usage.CacheReadInputTokens = tokens
				break
			}
		}
	}
	normalizeAnthropicCompatiblePromptUsage(usageNode, usage)
}

// normalizeAnthropicCompatiblePromptUsage converts provider-native OpenAI-style
// prompt/cache fields into Claude's mutually-exclusive usage buckets. Native
// Anthropic responses do not expose these aliases and are left alone.
func normalizeAnthropicCompatiblePromptUsage(usageNode gjson.Result, usage *ClaudeUsage) bool {
	if usage == nil || !usageNode.Exists() {
		return false
	}
	promptTokens := usageNode.Get("prompt_tokens")
	promptCacheHitTokens := usageNode.Get("prompt_cache_hit_tokens")
	promptCacheMissTokens := usageNode.Get("prompt_cache_miss_tokens")
	if (!promptTokens.Exists() || promptTokens.Int() <= 0) &&
		!promptCacheHitTokens.Exists() && !promptCacheMissTokens.Exists() && !usage.promptTotalPresent {
		return false
	}

	cacheReadTokens := usage.CacheReadInputTokens
	for _, path := range []string{"cache_read_input_tokens", "cached_tokens", "prompt_tokens_details.cached_tokens", "prompt_cache_hit_tokens"} {
		if value := usageNode.Get(path); value.Exists() && value.Type != gjson.Null {
			cacheReadTokens = max(int(value.Int()), 0)
			if cacheReadTokens > 0 {
				break
			}
		}
	}

	mergeRawAnthropicCacheCreationUsage(usageNode, usage)
	if cacheReadTokens > 0 || usage.CacheReadInputTokens <= 0 {
		usage.CacheReadInputTokens = cacheReadTokens
	}
	var cacheMissTokens *int
	if promptCacheMissTokens.Exists() && promptCacheMissTokens.Type != gjson.Null {
		value := int(promptCacheMissTokens.Int())
		cacheMissTokens = &value
	}
	normalizeAnthropicPromptTotal(usage, int(promptTokens.Int()), cacheMissTokens)
	return true
}

// ensureAnthropicOutputTokensDetails 把 thinking_tokens 回填进非流式响应体。
// 上游无条件上报该字段；若它已在 body 里就保持原样，只有在缺失且我们确实
// 从 usage 取到值时补上，避免把 0 与「没有这个字段」混为一谈。
func ensureAnthropicOutputTokensDetails(body []byte, usage *ClaudeUsage) []byte {
	if usage == nil || !usage.thinkingTokensPresent || len(body) == 0 {
		return body
	}
	if v := gjson.GetBytes(body, "type"); v.String() != "message" {
		return body
	}
	if gjson.GetBytes(body, "usage.output_tokens_details.thinking_tokens").Exists() {
		return body
	}
	out, err := sjson.SetBytes(body, "usage.output_tokens_details.thinking_tokens", usage.thinkingTokens)
	if err != nil {
		return body
	}
	return out
}

// noteAnthropicThinkingTokens 记录上游 usage.output_tokens_details.thinking_tokens。
// 上游无条件上报该字段（不思考时为 0），所以「字段存在」本身也是信息：
// 存在即标记 thinkingTokensPresent，值可能是 0。
func noteAnthropicThinkingTokens(usageNode gjson.Result, usage *ClaudeUsage) {
	if usage == nil || !usageNode.Exists() {
		return
	}
	thinking := usageNode.Get("output_tokens_details.thinking_tokens")
	if !thinking.Exists() || thinking.Type == gjson.Null {
		return
	}
	usage.thinkingTokens = int(thinking.Int())
	usage.thinkingTokensPresent = true
}

func parseClaudeUsageFromResponseBody(body []byte) *ClaudeUsage {
	usage := &ClaudeUsage{}
	if len(body) == 0 {
		return usage
	}

	parsed := gjson.ParseBytes(body)
	usageNode := parsed.Get("usage")
	if !usageNode.Exists() {
		return usage
	}

	usage.InputTokens = int(usageNode.Get("input_tokens").Int())
	usage.OutputTokens = int(usageNode.Get("output_tokens").Int())
	usage.CacheReadInputTokens = int(usageNode.Get("cache_read_input_tokens").Int())

	mergeRawAnthropicCacheCreationUsage(usageNode, usage)
	if usage.CacheReadInputTokens == 0 {
		if cached := usageNode.Get("cached_tokens").Int(); cached > 0 {
			usage.CacheReadInputTokens = int(cached)
		}
	}
	normalizeAnthropicCompatiblePromptUsage(usageNode, usage)
	// output_tokens_details.thinking_tokens 是 output_tokens 的子集（不另计费），
	// 上游无条件上报（不思考时也是 0）。客户端靠它判断本次请求到底思考了多少，
	// 我们只记不还就等于把这个观测点吞掉：要把「上游给了」和「值是多少」分开记，
	// 否则 0 与「没这个字段」在下游分不清。
	if details := usageNode.Get("output_tokens_details"); details.Exists() && details.IsObject() {
		if thinking := details.Get("thinking_tokens"); thinking.Exists() && thinking.Type != gjson.Null {
			usage.thinkingTokens = int(thinking.Int())
			usage.thinkingTokensPresent = true
		}
	}
	return usage
}

// invalidNonStreamingJSONFailoverError 把"上游 2xx 返回非 JSON body"归一为
// failover 错误（包级函数：Anthropic 平台 passthrough 与国产供应商原生
// Anthropic 直通共用）。
func invalidNonStreamingJSONFailoverError(
	ctx context.Context,
	rateLimitService *RateLimitService,
	resp *http.Response,
	account *Account,
	body []byte,
	parseErr error,
	requestedModel ...string,
) error {
	const statusCode = http.StatusBadGateway

	accountID := int64(0)
	accountName := ""
	retryableOnSameAccount := false
	if account != nil {
		accountID = account.ID
		accountName = account.Name
		retryableOnSameAccount = account.IsPoolMode() && account.IsPoolModeRetryableStatus(statusCode)
	}

	logger.LegacyPrintf(
		"service.gateway",
		"Account %d(%s): upstream returned non-JSON 2xx response, attempting failover: status=%d request_id=%s error=%v",
		accountID,
		accountName,
		resp.StatusCode,
		resp.Header.Get("x-request-id"),
		parseErr,
	)

	if rateLimitService != nil && account != nil {
		if len(requestedModel) > 0 {
			rateLimitService.HandleUpstreamError(ctx, account, statusCode, resp.Header, body, requestedModel[0])
		} else {
			rateLimitService.HandleUpstreamError(ctx, account, statusCode, resp.Header, body)
		}
	}

	return &UpstreamFailoverError{
		StatusCode:             statusCode,
		ResponseBody:           body,
		ResponseHeaders:        resp.Header,
		RetryableOnSameAccount: retryableOnSameAccount,
	}
}

func (s *GatewayService) handleNonStreamingResponseAnthropicAPIKeyPassthrough(
	ctx context.Context,
	resp *http.Response,
	c *gin.Context,
	account *Account,
) (*ClaudeUsage, error) {
	if s.rateLimitService != nil {
		s.rateLimitService.UpdateSessionWindow(ctx, account, resp.Header)
	}

	body, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, anthropicTooLargeError)
	if err != nil {
		return nil, err
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	observer.ObserveAnthropic(body)
	s.recordSlotBillingResponse(account, resp.Header, body)

	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		var raw json.RawMessage
		if err := json.Unmarshal(body, &raw); err != nil {
			return nil, invalidNonStreamingJSONFailoverError(ctx, s.rateLimitService, resp, account, body, err)
		}
	}

	usage := parseClaudeUsageFromResponseBody(body)
	MarkClaudeRefusalPayload(c, claudeAccountPlatform(account), body, usage)
	if IsForceCacheBilling(ctx) && usage.InputTokens > 0 {
		body, err = classifyAnthropicResponseInputAsCacheRead(body, usage)
		if err != nil {
			return nil, err
		}
	}

	writeAnthropicPassthroughResponseHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if contentType == "" {
		contentType = "application/json"
	}
	body = restoreCompositeClientModel(ctx, body)
	body = reverseToolNamesIfPresent(c, body)
	// 主动换签（出方向）：把上游真签名换成我们自己的，客户端只看得到假的。
	body = s.rewriteResponseThinkingSignatures(ctx, body, thinkingSignatureClientModel(ctx, body, ""))
	// 压缩仿真回执：把 compaction 块写回 content 首位并补 usage.iterations 记账。
	body = injectEmulatedClaudeCompaction(c, body, usage)
	// thinking-binding-controls 回执：只在网关真的丢过 thinking 块时补这一行。
	body = injectClaudeThinkingDroppedTransform(c, body)
	body = injectEmulatedClaudePrewarm(c, body)
	// usage 回填：上游上报了 thinking_tokens 就原样还给客户端，
	// 不依赖上游是否在 body 里保留该字段。
	body = ensureAnthropicOutputTokensDetails(body, usage)
	c.Data(resp.StatusCode, contentType, body)
	return usage, nil
}

func classifyAnthropicResponseInputAsCacheRead(body []byte, usage *ClaudeUsage) ([]byte, error) {
	classified, err := sjson.SetBytes(body, "usage.input_tokens", 0)
	if err != nil {
		return nil, fmt.Errorf("classify forced cache billing input tokens: %w", err)
	}
	classified, err = sjson.SetBytes(classified, "usage.cache_read_input_tokens", usage.CacheReadInputTokens+usage.InputTokens)
	if err != nil {
		return nil, fmt.Errorf("classify forced cache billing cache read tokens: %w", err)
	}
	return classified, nil
}

func writeAnthropicPassthroughResponseHeaders(dst http.Header, src http.Header, filter *responseheaders.CompiledHeaderFilter) {
	if dst == nil || src == nil {
		return
	}
	if filter != nil {
		responseheaders.WriteFilteredHeaders(dst, src, filter)
		return
	}
	if v := strings.TrimSpace(src.Get("Content-Type")); v != "" {
		dst.Set("Content-Type", v)
	}
	if v := strings.TrimSpace(src.Get("x-request-id")); v != "" {
		dst.Set("x-request-id", v)
	}
}
