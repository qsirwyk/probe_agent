package main

import (
	"context"
	"errors"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	probing "github.com/prometheus-community/pro-bing"
)

// PingTarget 服务端下发的延迟监测目标（参考 Komari 的 ping task）
type PingTarget struct {
	ID       int    `json:"id"`
	Type     string `json:"type"` // icmp / tcp（老服务端不带，按 tcp）
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Interval int    `json:"interval"` // 秒（老服务端不带，按 30）
}

const pingTimeout = 3 * time.Second

// Pinger 每个目标按自己的间隔定时测，结果攒着，下次上报时一并带上（-1 为丢包）
type Pinger struct {
	mu      sync.Mutex
	running map[int]runningTarget
	results map[string][]float64
	// ICMP：先用 raw socket（需要 CAP_NET_RAW），不行再试非特权的 UDP ping
	icmpPrivileged bool
	icmpChecked    bool
	icmpWarned     bool
}

type runningTarget struct {
	target PingTarget
	cancel context.CancelFunc
}

func NewPinger() *Pinger {
	return &Pinger{running: map[int]runningTarget{}, results: map[string][]float64{}}
}

// SetTargets 按服务端下发的列表启停各目标的定时任务（配置变了的重启）
func (p *Pinger) SetTargets(targets []PingTarget) {
	p.mu.Lock()
	defer p.mu.Unlock()
	want := map[int]PingTarget{}
	for _, t := range targets {
		if t.Type == "" {
			t.Type = "tcp"
		}
		if t.Interval <= 0 {
			t.Interval = 30
		}
		want[t.ID] = t
	}
	for id, r := range p.running {
		if t, ok := want[id]; !ok || t != r.target {
			r.cancel()
			delete(p.running, id)
		}
	}
	for id, t := range want {
		if _, ok := p.running[id]; ok {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		p.running[id] = runningTarget{target: t, cancel: cancel}
		go p.loop(ctx, t)
	}
}

// Take 取走攒下的结果（没有返回 nil）
func (p *Pinger) Take() map[string][]float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.results) == 0 {
		return nil
	}
	r := p.results
	p.results = map[string][]float64{}
	return r
}

func (p *Pinger) loop(ctx context.Context, t PingTarget) {
	ticker := time.NewTicker(time.Duration(t.Interval) * time.Second)
	defer ticker.Stop()
	for {
		ms := p.measure(t)
		p.mu.Lock()
		key := strconv.Itoa(t.ID)
		// 上报一直失败时最多攒 600 个，防止内存涨
		if list := p.results[key]; len(list) < 600 {
			p.results[key] = append(list, ms)
		}
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (p *Pinger) measure(t PingTarget) float64 {
	if t.Type == "icmp" {
		return p.icmp(t.Host)
	}
	port := t.Port
	if port <= 0 {
		port = 80
	}
	return tcping(t.Host, port, pingTimeout)
}

// icmp 发一个 echo，返回往返毫秒，失败返回 -1
func (p *Pinger) icmp(host string) float64 {
	p.mu.Lock()
	checked, privileged := p.icmpChecked, p.icmpPrivileged
	p.mu.Unlock()

	if checked {
		ms, _ := icmpOnce(host, privileged)
		return ms
	}
	// 第一次：先试 raw socket，权限不够再试非特权模式，记住能用的那种
	for _, priv := range []bool{true, false} {
		ms, err := icmpOnce(host, priv)
		if err == nil || !isPermissionError(err) {
			p.mu.Lock()
			p.icmpChecked, p.icmpPrivileged = true, priv
			p.mu.Unlock()
			return ms
		}
	}
	p.mu.Lock()
	if !p.icmpWarned {
		log.Printf("ICMP 不可用（需要 CAP_NET_RAW 或 net.ipv4.ping_group_range），ICMP 目标都记为丢包")
		p.icmpWarned = true
	}
	p.mu.Unlock()
	return -1
}

func icmpOnce(host string, privileged bool) (float64, error) {
	pinger, err := probing.NewPinger(host)
	if err != nil {
		return -1, err // 解析失败
	}
	pinger.Count = 1
	pinger.Timeout = pingTimeout
	pinger.SetPrivileged(privileged)
	if err := pinger.Run(); err != nil {
		return -1, err
	}
	stats := pinger.Statistics()
	if stats.PacketsRecv == 0 {
		return -1, nil
	}
	return float64(stats.AvgRtt.Microseconds()) / 1000, nil
}

func isPermissionError(err error) bool {
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		err = opErr.Err
	}
	msg := err.Error()
	return strings.Contains(msg, "operation not permitted") || strings.Contains(msg, "permission denied") || strings.Contains(msg, "protocol not supported")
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
