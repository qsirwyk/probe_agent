package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

// erpClient 调 erp 的两个接口：转交上报、核销浏览器的一次性 ticket
type erpClient struct {
	base   string
	client *http.Client
}

// newERPClient base 如 https://api.vxnote.com；dial 不为空时 TCP 连到这个地址（如 openresty:443），
// TLS 的 SNI、证书校验和 Host 仍按 base 里的域名，用于在容器网络里直连 openresty
func newERPClient(base, dial string) *erpClient {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 32
	if dial != "" {
		dialer := &net.Dialer{Timeout: 5 * time.Second}
		transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, dial)
		}
	}
	return &erpClient{base: base, client: &http.Client{Timeout: 10 * time.Second, Transport: transport}}
}

// erpRejected erp 明确拒绝（key 无效等），不用重试
type erpRejected struct {
	status  int
	message string
}

func (e *erpRejected) Error() string {
	return fmt.Sprintf("erp 拒绝（HTTP %d）：%s", e.status, e.message)
}

type reportResult struct {
	ServerID int
	UserID   int
	Interval int
	Raw      json.RawMessage
}

type envelope struct {
	Errcode int             `json:"errcode"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (c *erpClient) do(ctx context.Context, method, path string, header http.Header, body any) (*envelope, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", "probe-hub")

	res, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var env envelope
	jsonErr := json.Unmarshal(raw, &env)
	switch {
	case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
		return nil, &erpRejected{status: res.StatusCode, message: env.Message}
	case res.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("HTTP %d: %.200s", res.StatusCode, raw)
	case jsonErr != nil:
		return nil, fmt.Errorf("响应不是 JSON: %.200s", raw)
	case env.Errcode == 401 || env.Errcode == 403:
		return nil, &erpRejected{status: env.Errcode, message: env.Message}
	case env.Errcode != 0:
		return nil, fmt.Errorf("errcode %d: %s", env.Errcode, env.Message)
	}
	return &env, nil
}

// report 带着 agent 的 key 转交上报；响应原样作为配置下发给 agent
func (c *erpClient) report(ctx context.Context, key, agentIP string, s *sample) (*reportResult, error) {
	header := http.Header{"X-Probe-Key": {key}, "X-Probe-Via": {"hub"}}
	if agentIP != "" {
		header.Set("X-Probe-Agent-IP", agentIP)
	}
	env, err := c.do(ctx, http.MethodPost, "/api/probe/v1/report", header, s)
	if err != nil {
		return nil, err
	}
	var data struct {
		ServerID int `json:"server_id"`
		UserID   int `json:"user_id"`
		Interval int `json:"interval"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil || data.ServerID == 0 || data.UserID == 0 {
		return nil, fmt.Errorf("上报响应缺少 server_id/user_id（erp 版本太旧？）")
	}
	return &reportResult{ServerID: data.ServerID, UserID: data.UserID, Interval: data.Interval, Raw: env.Data}, nil
}

// consumeTicket 核销浏览器换来的一次性 ticket，得到用户 id
func (c *erpClient) consumeTicket(ctx context.Context, ticket string) (int, error) {
	if len(ticket) < 32 || len(ticket) > 64 {
		return 0, fmt.Errorf("ticket 格式不对")
	}
	env, err := c.do(ctx, http.MethodGet, "/api/probe/v1/live-ticket?ticket="+url.QueryEscape(ticket), nil, nil)
	if err != nil {
		return 0, err
	}
	var data struct {
		UserID int `json:"user_id"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil || data.UserID == 0 {
		return 0, fmt.Errorf("ticket 无效")
	}
	return data.UserID, nil
}
