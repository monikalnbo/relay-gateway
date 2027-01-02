package upstream

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/monikalnbo/relay-gateway/internal/application/ports"
	"github.com/monikalnbo/relay-gateway/internal/domain/billing"
	"github.com/monikalnbo/relay-gateway/internal/domain/channel"
	"github.com/monikalnbo/relay-gateway/internal/domain/protocol"
	"github.com/monikalnbo/relay-gateway/internal/shared"
)

// Client 上游 HTTP 流式客户端：
// - C5: HTTPS 校验 + 私网/回环 IP 拦截 + DNS 重绑定防护（校验与建连用同一解析 IP）。
// - D2: 连接/响应头超时与流式空闲超时分开配置，不设短总时长超时掐断长吐字。
// - B2: 按 SSE 帧切片并交由 domain/protocol.ClassifySSEEvent 判定首字节。
// - B3: 上游错误体永不透传下游，只返回脱敏安全错误。
type Client struct {
	Cipher             ports.KeyCipher
	Logger             ports.Logger
	ConnectTimeout     time.Duration
	StreamIdleTimeout  time.Duration
	AllowInsecureLocal bool
	Resolver           *net.Resolver
}

func New(cipher ports.KeyCipher, logger ports.Logger, connectTimeout, idleTimeout time.Duration, allowInsecureLocal bool) *Client {
	if connectTimeout <= 0 {
		connectTimeout = 15 * time.Second
	}
	if idleTimeout <= 0 {
		idleTimeout = 60 * time.Second
	}
	return &Client{
		Cipher:             cipher,
		Logger:             logger,
		ConnectTimeout:     connectTimeout,
		StreamIdleTimeout:  idleTimeout,
		AllowInsecureLocal: allowInsecureLocal,
		Resolver:           net.DefaultResolver,
	}
}

// ValidateBaseURL C5: 校验渠道 Base URL，防止 SSRF 指向内网/回环/链路本地地址。
func (c *Client) ValidateBaseURL(ctx context.Context, rawURL string) error {
	_, _, err := c.resolveAndValidate(ctx, rawURL)
	return err
}

func (c *Client) resolveAndValidate(ctx context.Context, rawURL string) (*url.URL, string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return nil, "", shared.NewSafeError(shared.ErrSSRFBlocked, "上游 Base URL 格式不合法")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" {
		if !(c.AllowInsecureLocal && scheme == "http") {
			return nil, "", shared.NewSafeError(shared.ErrSSRFBlocked, "上游 Base URL 必须使用 https")
		}
	}
	if u.User != nil {
		return nil, "", shared.NewSafeError(shared.ErrSSRFBlocked, "上游 Base URL 禁止内嵌认证信息")
	}
	host := u.Hostname()
	if host == "" {
		return nil, "", shared.NewSafeError(shared.ErrSSRFBlocked, "上游 Base URL 缺少主机名")
	}

	resolver := c.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	ips, err := resolver.LookupIPAddr(ctx, host)
	if err != nil || len(ips) == 0 {
		return nil, "", shared.NewSafeError(shared.ErrSSRFBlocked, "上游域名解析失败")
	}

	// 严格校验所有解析结果；非 allow_insecure_local 时拒绝任何私有/回环/链路本地/未指定 IP
	for _, ipAddr := range ips {
		ip := ipAddr.IP
		if !c.AllowInsecureLocal && isForbiddenIP(ip) {
			return nil, "", shared.NewSafeError(shared.ErrSSRFBlocked, "上游 Base URL 禁止指向回环、内网或保留地址")
		}
	}

	port := u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return u, net.JoinHostPort(ips[0].IP.String(), port), nil
}

func isForbiddenIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	// 云厂商 metadata 169.254.169.254（已被 IsLinkLocalUnicast 覆盖，再显式防御）
	if ip4 := ip.To4(); ip4 != nil {
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return true // CGNAT 100.64.0.0/10
		}
	}
	return false
}

// buildPinnedClient 构造绑定单个已校验 IP 的 HTTP 客户端（防 DNS 重绑定/重定向 SSRF/代理绕过，D2 超时分离）。
func (c *Client) buildPinnedClient(targetHost, pinnedAddr string) *http.Client {
	dialer := &net.Dialer{Timeout: c.ConnectTimeout, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, pinnedAddr)
		},
		TLSClientConfig: &tls.Config{
			ServerName: targetHost,
			MinVersion: tls.VersionTLS12,
		},
		ResponseHeaderTimeout: c.ConnectTimeout,
		IdleConnTimeout:       90 * time.Second,
		DisableKeepAlives:     true,
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func joinEndpoint(baseURL string, path string) string {
	trimmed := strings.TrimRight(baseURL, "/")
	if strings.HasSuffix(trimmed, "/v1") && strings.HasPrefix(path, "/v1/") {
		return trimmed + strings.TrimPrefix(path, "/v1")
	}
	if strings.HasSuffix(trimmed, "/v1beta") && strings.HasPrefix(path, "/v1beta/") {
		return trimmed + strings.TrimPrefix(path, "/v1beta")
	}
	return trimmed + path
}

func buildUpstreamURL(baseURL string, req ports.UpstreamRequest) string {
	switch req.TargetProtocol {
	case protocol.KindGeminiGenerate:
		model := strings.TrimSpace(req.TargetModel)
		if model == "" {
			model = "gemini-2.5-flash"
		}
		if req.Stream {
			return joinEndpoint(baseURL, "/v1beta/models/"+urlEscapeSegment(model)+":streamGenerateContent?alt=sse")
		}
		return joinEndpoint(baseURL, "/v1beta/models/"+urlEscapeSegment(model)+":generateContent")
	case protocol.KindAnthropicMessages:
		return joinEndpoint(baseURL, "/v1/messages")
	case protocol.KindOpenAIResponses:
		return joinEndpoint(baseURL, "/v1/responses")
	case protocol.KindOpenAIEmbeddings:
		return joinEndpoint(baseURL, "/v1/embeddings")
	default:
		return joinEndpoint(baseURL, "/v1/chat/completions")
	}
}

func urlEscapeSegment(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "/", ""), "?", "")
}

// Call 执行上游调用并在内存中解密密钥、用完清零。
func (c *Client) Call(ctx context.Context, req ports.UpstreamRequest, onEvent func(ev ports.UpstreamEvent, class protocol.EventClass) error) (ports.UpstreamResult, error) {
	started := time.Now()
	var res ports.UpstreamResult

	u, pinnedAddr, err := c.resolveAndValidate(ctx, req.Channel.BaseURL)
	if err != nil {
		return res, err
	}
	fullURL := buildUpstreamURL(u.String(), req)

	plainKey, err := c.Cipher.Decrypt(req.Channel.KeyVersion, req.Channel.EncryptedKey)
	if err != nil {
		return res, shared.NewSafeError(shared.ErrUpstream, "上游凭证解密失败")
	}
	defer clearBytes(plainKey)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(req.Payload))
	if err != nil {
		return res, shared.NewSafeError(shared.ErrInvalidRequest, "构造上游请求失败")
	}
	httpReq.Header.Set("Content-Type", "application/json")
	switch req.Channel.Protocol {
	case channel.ProtocolAnthropic:
		httpReq.Header.Set("x-api-key", string(plainKey))
		httpReq.Header.Set("anthropic-version", "2023-06-01")
	case channel.ProtocolGemini:
		httpReq.Header.Set("x-goog-api-key", string(plainKey))
	default:
		httpReq.Header.Set("Authorization", "Bearer "+string(plainKey))
	}

	httpClient := c.buildPinnedClient(u.Hostname(), pinnedAddr)
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			res.Disconnected = true
		}
		c.logUpstreamErr(req.RequestID.String(), req.Channel.ID, 0, err.Error(), string(plainKey))
		return res, shared.NewSafeError(shared.ErrUpstream, "上游服务暂时不可用，请稍后重试")
	}
	defer resp.Body.Close()

	res.StatusCode = resp.StatusCode
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		c.logUpstreamErr(req.RequestID.String(), req.Channel.ID, resp.StatusCode, string(errBody), string(plainKey))
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == 529 {
			return res, shared.NewSafeError(shared.ErrUpstreamRateLimited, "服务繁忙，请稍后重试")
		}
		if resp.StatusCode == http.StatusBadRequest {
			return res, shared.NewSafeError(shared.ErrInvalidRequest, "请求参数不被支持")
		}
		return res, shared.NewSafeError(shared.ErrUpstream, "上游服务暂时不可用，请稍后重试")
	}

	if !req.Stream {
		body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		if err != nil {
			res.Disconnected = true
			return res, shared.NewSafeError(shared.ErrUpstream, "读取上游响应失败")
		}
		res.Body = body
		res.OutputBytes = int64(len(body))
		res.FirstByteHit = len(bytes.TrimSpace(body)) > 0
		res.FirstByteMS = int(time.Since(started).Milliseconds())
		res.ResponseID = protocol.ExtractResponseID(req.TargetProtocol, body)
		if usage, ok := protocol.ExtractUsage(req.TargetProtocol, body); ok {
			res.Usage = usage
			res.HasUsage = true
		}
		return res, nil
	}

	// 流式 SSE 读取（D2: 按相邻 chunk 空闲超时控制，不误掐长输出）
	return c.readSSEStream(ctx, started, resp.Body, req.TargetProtocol, res, onEvent)
}

func (c *Client) readSSEStream(
	ctx context.Context,
	started time.Time,
	body io.Reader,
	kind protocol.Kind,
	res ports.UpstreamResult,
	onEvent func(ev ports.UpstreamEvent, class protocol.EventClass) error,
) (ports.UpstreamResult, error) {
	type lineRes struct {
		line string
		err  error
	}
	ch := make(chan lineRes, 16)
	done := make(chan struct{})
	go func() {
		defer close(ch)
		br := bufio.NewReaderSize(body, 64*1024)
		for {
			l, err := br.ReadString('\n')
			select {
			case ch <- lineRes{line: l, err: err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	defer close(done)

	timer := time.NewTimer(c.StreamIdleTimeout)
	defer timer.Stop()

	var eventName string
	var dataBuf bytes.Buffer
	var rawBuf bytes.Buffer

	flushFrame := func() error {
		if rawBuf.Len() == 0 {
			return nil
		}
		dataBytes := dataBuf.Bytes()
		rawBytes := append([]byte(nil), rawBuf.Bytes()...)
		evName := eventName
		eventName = ""
		dataBuf.Reset()
		rawBuf.Reset()

		class, u := protocol.ClassifySSEEvent(kind, evName, dataBytes)
		mergeUsage(&res.Usage, u)
		if u.InputTokens > 0 || u.OutputTokens > 0 {
			res.HasUsage = true
		}
		if res.ResponseID == "" && len(dataBytes) > 0 {
			res.ResponseID = protocol.ExtractResponseID(kind, dataBytes)
		}
		if class.CountsAsFirstByte() {
			if !res.FirstByteHit {
				res.FirstByteHit = true
				res.FirstByteMS = int(time.Since(started).Milliseconds())
			}
			res.OutputBytes += int64(len(dataBytes))
		}
		if onEvent != nil {
			if err := onEvent(ports.UpstreamEvent{EventName: evName, Data: dataBytes, Raw: rawBytes}, class); err != nil {
				res.Disconnected = true
				return err
			}
		}
		return nil
	}

	for {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(c.StreamIdleTimeout)

		select {
		case <-ctx.Done():
			res.Disconnected = true
			return res, shared.NewSafeError(shared.ErrUpstream, "客户端已断开连接")
		case <-timer.C:
			res.Disconnected = true
			return res, shared.NewSafeError(shared.ErrUpstream, "上游流式响应空闲超时")
		case lr, ok := <-ch:
			if !ok {
				_ = flushFrame()
				return res, nil
			}
			if lr.line != "" {
				rawBuf.WriteString(lr.line)
				trimmed := strings.TrimRight(lr.line, "\r\n")
				if trimmed == "" {
					if err := flushFrame(); err != nil {
						return res, err
					}
				} else if strings.HasPrefix(trimmed, "event:") {
					eventName = strings.TrimSpace(trimmed[len("event:"):])
				} else if strings.HasPrefix(trimmed, "data:") {
					if dataBuf.Len() > 0 {
						dataBuf.WriteByte('\n')
					}
					dataBuf.WriteString(strings.TrimSpace(trimmed[len("data:"):]))
				}
				// `: keep-alive` 注释行保留在 rawBuf 中但不进 dataBuf → 判定为 EventControl
			}
			if lr.err != nil {
				if errors.Is(lr.err, io.EOF) {
					if err := flushFrame(); err != nil {
						return res, err
					}
					return res, nil
				}
				res.Disconnected = true
				return res, shared.NewSafeError(shared.ErrUpstream, "上游流式连接中断")
			}
		}
	}
}

// Probe D3 低成本健康探针（仅探测连通性与鉴权，不消耗 Token 费用）。
func (c *Client) Probe(ctx context.Context, ch channel.Channel) error {
	pCtx, cancel := context.WithTimeout(ctx, c.ConnectTimeout)
	defer cancel()
	u, pinnedAddr, err := c.resolveAndValidate(pCtx, ch.BaseURL)
	if err != nil {
		return err
	}
	probeURL := joinEndpoint(u.String(), "/v1/models")
	if ch.Protocol == channel.ProtocolGemini {
		probeURL = joinEndpoint(u.String(), "/v1beta/models")
	}
	plainKey, err := c.Cipher.Decrypt(ch.KeyVersion, ch.EncryptedKey)
	if err != nil {
		return err
	}
	defer clearBytes(plainKey)

	req, err := http.NewRequestWithContext(pCtx, http.MethodGet, probeURL, nil)
	if err != nil {
		return err
	}
	switch ch.Protocol {
	case channel.ProtocolAnthropic:
		req.Header.Set("x-api-key", string(plainKey))
		req.Header.Set("anthropic-version", "2023-06-01")
	case channel.ProtocolGemini:
		req.Header.Set("x-goog-api-key", string(plainKey))
	default:
		req.Header.Set("Authorization", "Bearer "+string(plainKey))
	}
	resp, err := c.buildPinnedClient(u.Hostname(), pinnedAddr).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil
	}
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("probe status %d", resp.StatusCode)
	}
	return nil
}

func mergeUsage(dst *billing.Usage, src billing.Usage) {
	if src.InputTokens > dst.InputTokens {
		dst.InputTokens = src.InputTokens
	}
	if src.OutputTokens > dst.OutputTokens {
		dst.OutputTokens = src.OutputTokens
	}
}

func (c *Client) logUpstreamErr(reqID string, chID int64, status int, raw, secret string) {
	if c.Logger == nil {
		return
	}
	if secret != "" {
		raw = strings.ReplaceAll(raw, secret, "[REDACTED]")
	}
	if len(raw) > 512 {
		raw = raw[:512]
	}
	c.Logger.Warn("upstream", reqID, "upstream error", map[string]any{
		"channel_id": chID,
		"status":     status,
		"detail":     raw,
	})
}

func clearBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
