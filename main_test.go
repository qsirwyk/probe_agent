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
		w.Write([]byte(`{"errcode":0,"message":"ok","data":{"interval":7,"need_static":false,"ping_targets":[{"id":3,"host":"1.1.1.1","port":443}]}}`))
	}))
	defer srv.Close()

	c := &Collector{}
	s := c.Collect(context.Background())
	resp, err := report(srv.Client(), Config{Server: srv.URL, Key: "prb_test"}, s)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Data.Interval != 7 || len(resp.Data.PingTargets) != 1 || resp.Data.PingTargets[0].ID != 3 {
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
