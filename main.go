// probe-agent：VPS 探针 agent，定时把本机状态 POST 到心枢 ERP（/api/probe/v1/report）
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
	"time"
)

var version = "dev"

type reportResponse struct {
	Errcode int    `json:"errcode"`
	Message string `json:"message"`
	Data    struct {
		Interval    int          `json:"interval"`
		NeedStatic  bool         `json:"need_static"`
		PingTargets []PingTarget `json:"ping_targets"`
	} `json:"data"`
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

	collector.Collect(ctx) // 先采一次作为 CPU、网速的基准
	interval := time.Duration(cfg.Interval) * time.Second
	needStatic := true
	lastStatic := time.Time{}
	failures := 0

	for {
		time.Sleep(interval)
		s := collector.Collect(ctx)
		s.Pings = pinger.Take()
		if needStatic || time.Since(lastStatic) > 10*time.Minute {
			s.Static = collectStatic(ctx, s)
			lastStatic = time.Now()
		}

		resp, err := report(client, cfg, s)
		if err != nil {
			failures++
			// 连续失败只隔一段时间打一次日志，避免刷屏
			if failures == 1 || failures%60 == 0 {
				log.Printf("上报失败（连续 %d 次）：%v", failures, err)
			}
			if s.Static != nil {
				lastStatic = time.Time{} // 带静态信息的那次没送到，下次再带
			}
			continue
		}
		if failures > 0 {
			log.Printf("上报恢复（之前连续失败 %d 次）", failures)
			failures = 0
		}
		needStatic = resp.Data.NeedStatic
		pinger.SetTargets(resp.Data.PingTargets)
		if resp.Data.Interval > 0 && time.Duration(resp.Data.Interval)*time.Second != interval {
			interval = time.Duration(resp.Data.Interval) * time.Second
			log.Printf("上报间隔改为 %ds", resp.Data.Interval)
		}
	}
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
