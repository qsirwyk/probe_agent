package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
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
