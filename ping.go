package main

import (
	"net"
	"strconv"
	"sync"
	"time"
)

// PingTarget 服务端下发的延迟监测目标
type PingTarget struct {
	ID   int    `json:"id"`
	Host string `json:"host"`
	Port int    `json:"port"`
}

// Pinger 定期对目标做 TCP 连接测时延，结果在下次上报时带上
type Pinger struct {
	mu      sync.Mutex
	targets []PingTarget
	results map[string]float64
}

func (p *Pinger) SetTargets(t []PingTarget) {
	p.mu.Lock()
	p.targets = t
	p.mu.Unlock()
}

// Take 取走上一轮的结果（没有新结果返回 nil）
func (p *Pinger) Take() map[string]float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.results
	p.results = nil
	return r
}

func (p *Pinger) Run(every time.Duration) {
	for {
		p.round()
		time.Sleep(every)
	}
}

func (p *Pinger) round() {
	p.mu.Lock()
	targets := append([]PingTarget(nil), p.targets...)
	p.mu.Unlock()
	if len(targets) == 0 {
		return
	}
	results := make(map[string]float64, len(targets))
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, t := range targets {
		wg.Add(1)
		go func(t PingTarget) {
			defer wg.Done()
			ms := tcping(t.Host, t.Port, 3*time.Second)
			mu.Lock()
			results[strconv.Itoa(t.ID)] = ms
			mu.Unlock()
		}(t)
	}
	wg.Wait()
	p.mu.Lock()
	p.results = results
	p.mu.Unlock()
}

// tcping 返回建立 TCP 连接的毫秒数，失败返回 -1
func tcping(host string, port int, timeout time.Duration) float64 {
	start := time.Now()
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), timeout)
	if err != nil {
		return -1
	}
	elapsed := time.Since(start)
	conn.Close()
	return float64(elapsed.Microseconds()) / 1000
}
