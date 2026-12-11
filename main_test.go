package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestReportProtocol(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/probe/v1/report" || r.Header.Get("X-Probe-Key") != "prb_test" {
			w.Write([]byte(`{"errcode":401,"message":"无效的探针 Key","data":null}`))
			return
		}
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &got)
		w.Write([]byte(`{"errcode":0,"message":"ok","data":{"interval":7,"need_static":false,"ping_targets":[{"id":3,"type":"icmp","host":"1.1.1.1","port":0,"interval":10}]}}`))
	}))
	defer srv.Close()

	c := &Collector{}
	s := c.Collect(context.Background())
	resp, err := report(srv.Client(), Config{Server: srv.URL, Key: "prb_test"}, s)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Data.Interval != 7 || len(resp.Data.PingTargets) != 1 || resp.Data.PingTargets[0].ID != 3 || resp.Data.PingTargets[0].Type != "icmp" || resp.Data.PingTargets[0].Interval != 10 {
		t.Fatalf("响应解析不对: %+v", resp.Data)
	}
	for _, k := range []string{"cpu", "mem_total", "net_rx_total", "disk_total", "load"} {
		if _, ok := got[k]; !ok {
			t.Errorf("上报缺少字段 %s", k)
		}
	}

	if _, err := report(srv.Client(), Config{Server: srv.URL, Key: "bad"}, s); err == nil {
		t.Fatal("错误的 key 应该返回错误")
	}
}

func TestTcping(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	if ms := tcping("127.0.0.1", ln.Addr().(*net.TCPAddr).Port, time.Second); ms < 0 {
		t.Fatalf("应能连上本地端口，得到 %v", ms)
	}
	if ms := tcping("127.0.0.1", 1, 500*time.Millisecond); ms != -1 {
		t.Fatalf("关闭的端口应返回 -1，得到 %v", ms)
	}
}

func TestPingerCollectsPerInterval(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	p := NewPinger()
	p.SetTargets([]PingTarget{
		{ID: 1, Type: "tcp", Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, Interval: 1},
		{ID: 2, Type: "tcp", Host: "127.0.0.1", Port: 1, Interval: 1},
	})
	time.Sleep(2500 * time.Millisecond)
	got := p.Take()
	if len(got["1"]) < 2 || got["1"][0] < 0 {
		t.Fatalf("目标 1 应至少测到 2 次且成功: %v", got["1"])
	}
	if len(got["2"]) < 2 || got["2"][0] != -1 {
		t.Fatalf("目标 2（关闭的端口）应记为 -1: %v", got["2"])
	}
	if again := p.Take(); len(again["1"]) > 1 {
		t.Fatalf("Take 之后应清空: %v", again)
	}
	p.SetTargets(nil)
	if len(p.running) != 0 {
		t.Fatalf("目标清空后应停止所有任务")
	}
}

func TestICMPLoopback(t *testing.T) {
	p := NewPinger()
	ms := p.icmp("127.0.0.1")
	if ms < 0 {
		t.Skip("当前环境没有 ICMP 权限（需要 CAP_NET_RAW 或 ping_group_range），跳过")
	}
	t.Logf("ICMP 127.0.0.1 = %.3fms (privileged=%v)", ms, p.icmpPrivileged)
}

func TestNewerVersion(t *testing.T) {
	cases := []struct {
		latest, current string
		want            bool
	}{
		{"v0.3.0", "v0.2.0", true},
		{"v0.10.0", "v0.9.9", true},
		{"v0.2.0", "v0.2.0", false},
		{"v0.1.9", "v0.2.0", false},
		{"v1.0.0", "dev", false},
		{"garbage", "v0.1.0", false},
	}
	for _, c := range cases {
		if got := newerVersion(c.latest, c.current); got != c.want {
			t.Errorf("newerVersion(%q, %q) = %v, want %v", c.latest, c.current, got, c.want)
		}
	}
}

func TestVerifyRejectsTampered(t *testing.T) {
	if err := verify([]byte("hello"), make([]byte, 64)); err == nil {
		t.Fatal("伪造的签名应被拒绝")
	}
	if err := verify([]byte("hello"), []byte("short")); err == nil {
		t.Fatal("长度不对的签名应被拒绝")
	}
}

// agent 的 hub 模式：连上立刻发一帧；收到 live=true 立刻再发一帧并改为每秒一帧；收到配置后生效，服务端关掉 hub 时退出
func TestRunHub(t *testing.T) {
	const key = "prb_cccccccccccccccccccccccccccccccccccccccc"
	type frame struct {
		s  Sample
		at time.Time
	}
	got := make(chan frame, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Probe-Key") != key {
			http.Error(w, "bad key", http.StatusUnauthorized)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		read := func() bool {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return false
			}
			var msg hubMessage
			json.Unmarshal(data, &msg)
			got <- frame{*msg.Sample, time.Now()}
			return true
		}
		if !read() { // 连上立刻来的第一帧
			return
		}
		conn.Write(ctx, websocket.MessageText, []byte(`{"type":"live","live":true}`))
		if !read() || !read() { // 进入实时：立刻一帧，再过 1 秒一帧
			return
		}
		conn.Write(ctx, websocket.MessageText, []byte(`{"type":"config","config":{"interval":7,"need_static":false,"ping_targets":[],"hub_url":""}}`))
		conn.Read(ctx)
	}))
	defer srv.Close()

	st := newAgentState(5 * time.Second)
	st.hubURL = "ws" + strings.TrimPrefix(srv.URL, "http")
	collector := &Collector{}
	collector.Collect(context.Background())
	start := time.Now()
	err := runHub(context.Background(), Config{Key: key}, st.hubURL, collector, NewPinger(), st)
	if err != errLeaveHub {
		t.Fatalf("应因服务端关闭 hub 而退出，实际 %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("应收到 3 帧，实际 %d", len(got))
	}
	f1, f2, f3 := <-got, <-got, <-got
	if f1.s.MemTotal == 0 || f1.s.Static == nil {
		t.Fatalf("第一帧应带采样和静态信息：%+v", f1.s)
	}
	if d := f1.at.Sub(start); d > time.Second {
		t.Fatalf("连上后应立刻发第一帧，实际 %s", d)
	}
	if d := f2.at.Sub(f1.at); d > 500*time.Millisecond {
		t.Fatalf("收到 live=true 应立刻发一帧，实际隔了 %s", d)
	}
	if d := f3.at.Sub(f2.at); d < 700*time.Millisecond || d > 2*time.Second {
		t.Fatalf("实时模式应每秒一帧，实际隔了 %s", d)
	}
	if st.interval() != 7*time.Second || st.hub() != "" {
		t.Fatalf("配置没生效：interval=%s hub=%q", st.interval(), st.hub())
	}
}

// 服务端下发的 latest_version 比自己新时触发一次更新检查，不新不触发
func TestApplyTriggersUpdate(t *testing.T) {
	old := version
	version = "v0.4.0"
	defer func() { version = old }()
	drain := func() bool {
		select {
		case <-updateNow:
			return true
		default:
			return false
		}
	}
	drain()
	st := newAgentState(5 * time.Second)
	st.apply(agentConfig{LatestVersion: "v0.4.0"}, NewPinger())
	if drain() {
		t.Fatal("版本相同不应触发")
	}
	st.apply(agentConfig{LatestVersion: "v0.5.0"}, NewPinger())
	st.apply(agentConfig{LatestVersion: "v0.5.0"}, NewPinger())
	if !drain() {
		t.Fatal("有新版本应触发")
	}
	if drain() {
		t.Fatal("重复提示应合并成一次")
	}
}
