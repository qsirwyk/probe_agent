// probe-agent：VPS 探针 agent。默认定时把本机状态 POST 到心枢 ERP（/api/probe/v1/report）；
// erp 下发了 hub_url 时改为连 probe-hub 的 WebSocket，每秒发一帧，hub 断开就退回 HTTP。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sync"
	"time"
)

var version = "dev"

// agentConfig 服务端下发的配置：HTTP 上报的响应，或 hub 转来的同样内容
type agentConfig struct {
	Interval    int          `json:"interval"`
	NeedStatic  bool         `json:"need_static"`
	PingTargets []PingTarget `json:"ping_targets"`
	// 实时中枢地址（wss://...），空表示只用 HTTP 上报
	HubURL string `json:"hub_url"`
	// hub 在 tailnet 里的地址（ws://100.x.x.x:8190/...）。本机装了 Tailscale 时优先用它，连不上再走 HubURL
	HubTailnetURL string `json:"hub_tailnet_url"`
}

type reportResponse struct {
	Errcode int         `json:"errcode"`
	Message string      `json:"message"`
	Data    agentConfig `json:"data"`
}

func main() {
	confPath := flag.String("c", "/etc/probe-agent.yaml", "配置文件")
	server := flag.String("server", "", "上报地址（覆盖配置），如 https://api.vxnote.com")
	key := flag.String("key", "", "探针 key（覆盖配置）")
	interval := flag.Int("interval", 0, "上报间隔秒（覆盖配置）")
	once := flag.Bool("once", false, "采集一次并打印，不上报")
	showVersion := flag.Bool("v", false, "显示版本")
	checkOnly := flag.Bool("check-update", false, "查一下 GitHub 上的最新版本并退出")
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		return
	}
	if *checkOnly {
		latest, err := latestTag()
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("当前 %s，最新 %s，需要更新：%v\n", version, latest, newerVersion(latest, version))
		return
	}

	ctx := context.Background()
	collector := &Collector{}

	if *once {
		collector.Collect(ctx)
		time.Sleep(time.Second)
		s := collector.Collect(ctx)
		s.Static = collectStatic(ctx, s)
		out, _ := json.MarshalIndent(s, "", "  ")
		fmt.Println(string(out))
		return
	}

	path := *confPath
	if _, err := os.Stat(path); err != nil && (*server != "" || *key != "") {
		path = "" // 全部用命令行参数时允许没有配置文件
	}
	cfg, err := loadConfig(path)
	if err != nil {
		log.Fatal(err)
	}
	if *server != "" {
		cfg.Server = *server
	}
	if *key != "" {
		cfg.Key = *key
	}
	if *interval > 0 {
		cfg.Interval = *interval
	}
	if err := cfg.validate(); err != nil {
		log.Fatal(err)
	}

	log.Printf("probe-agent %s 启动，上报到 %s，间隔 %ds，自动更新 %v", version, cfg.Server, cfg.Interval, cfg.autoUpdate())
	if cfg.autoUpdate() {
		go runUpdater()
	}
	run(ctx, cfg, collector)
}

func run(ctx context.Context, cfg Config, collector *Collector) {
	client := &http.Client{Timeout: 10 * time.Second}
	pinger := NewPinger()
	st := newAgentState(time.Duration(cfg.Interval) * time.Second)

	collector.Collect(ctx) // 先采一次作为 CPU、网速的基准
	failures := 0
	hubBackoff := hubMinBackoff
	var hubRetryAt time.Time

	for {
		// 有 hub 就走 WebSocket（每秒一帧），断开后按退避时间重连，期间用 HTTP
		if urls := st.hubURLs(); len(urls) > 0 && time.Now().After(hubRetryAt) {
			started := time.Now()
			err := connectHub(ctx, cfg, urls, collector, pinger, st)
			if time.Since(started) > time.Minute {
				hubBackoff = hubMinBackoff
			} else if hubBackoff *= 2; hubBackoff > hubMaxBackoff {
				hubBackoff = hubMaxBackoff
			}
			hubRetryAt = time.Now().Add(hubBackoff)
			if st.hub() != "" {
				log.Printf("hub 连接断开（%v），先用 HTTP 上报，%s 后重连", err, hubBackoff)
			}
		}

		time.Sleep(st.interval())
		s := collector.Collect(ctx)
		s.Pings = pinger.Take()
		withStatic := st.wantStatic()
		if withStatic {
			s.Static = collectStatic(ctx, s)
		}

		resp, err := report(client, cfg, s)
		if err != nil {
			failures++
			// 连续失败只隔一段时间打一次日志，避免刷屏
			if failures == 1 || failures%60 == 0 {
				log.Printf("上报失败（连续 %d 次）：%v", failures, err)
			}
			continue
		}
		if failures > 0 {
			log.Printf("上报恢复（之前连续失败 %d 次）", failures)
			failures = 0
		}
		if withStatic {
			st.staticSent()
		}
		st.apply(resp.Data, pinger)
	}
}

// agentState HTTP 和 hub 两种模式共用的状态
type agentState struct {
	mu         sync.Mutex
	every      time.Duration
	needStatic bool
	lastStatic time.Time
	hubURL     string
	tailnetURL string
}

func newAgentState(interval time.Duration) *agentState {
	return &agentState{every: interval, needStatic: true}
}

func (st *agentState) apply(c agentConfig, pinger *Pinger) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.needStatic = c.NeedStatic
	pinger.SetTargets(c.PingTargets)
	if c.Interval > 0 && time.Duration(c.Interval)*time.Second != st.every {
		st.every = time.Duration(c.Interval) * time.Second
		log.Printf("上报间隔改为 %ds", c.Interval)
	}
	if c.HubURL != st.hubURL {
		if c.HubURL != "" {
			log.Printf("服务端启用了实时中枢：%s", c.HubURL)
		}
		st.hubURL = c.HubURL
	}
	st.tailnetURL = c.HubTailnetURL
}

// hubURLs 按优先级排好的 hub 地址：本机有 Tailscale 地址时 tailnet 在前，公网在后
func (st *agentState) hubURLs() []string {
	st.mu.Lock()
	hub, tailnet := st.hubURL, st.tailnetURL
	st.mu.Unlock()
	if hub == "" {
		return nil
	}
	if tailnet != "" && hasTailscaleAddr() {
		return []string{tailnet, hub}
	}
	return []string{hub}
}

func (st *agentState) interval() time.Duration {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.every
}

func (st *agentState) hub() string {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.hubURL
}

// wantStatic 这次要不要带静态信息：服务端要（但 30 秒内刚送过就先不重复采）或者每 10 分钟一次
func (st *agentState) wantStatic() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	since := time.Since(st.lastStatic)
	return (st.needStatic && since > 30*time.Second) || since > 10*time.Minute
}

func (st *agentState) staticSent() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.lastStatic = time.Now()
}

func report(client *http.Client, cfg Config, s Sample) (*reportResponse, error) {
	body, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, cfg.Server+"/api/probe/v1/report", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Probe-Key", cfg.Key)
	req.Header.Set("User-Agent", "probe-agent/"+version)

	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %.200s", res.StatusCode, raw)
	}
	var out reportResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("响应不是 JSON: %.200s", raw)
	}
	if out.Errcode != 0 {
		return nil, fmt.Errorf("errcode %d: %s", out.Errcode, out.Message)
	}
	return &out, nil
}
