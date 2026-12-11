package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"math"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	// agent 多久没发帧算掉线（没人看面板时 agent 每 60 秒才发一帧）
	agentReadTimeout = 150 * time.Second
	// 最新采样超过这个时间就不再推给浏览器（面板退回用 erp 的数据）
	liveFresh = 10 * time.Second
	// 每个目标最多攒多少个延迟结果（转交失败时会累积）
	maxPingsPerTarget = 600
	// 连接上来后多久做第一次转交（顺便验证 key）
	firstForwardDelay = 2 * time.Second
	// 多久检查一次要不要转交：窗口里有新数据、并且离上次转交满「上报间隔 - forwardCheck」就转交。
	// 没人看时 agent 每 60 秒一帧，收到后 5 秒内就转交，erp 的最后上报时间不会因为两边节奏错开而拖到 2 分钟
	forwardCheck = 5 * time.Second
	// 最后一个浏览器断开后，再等这么久才让 agent 回到慢速（刷新页面、切标签页不来回切换）
	liveOffDelay = 10 * time.Second
)

var keyPattern = regexp.MustCompile(`^prb_[A-Za-z0-9]{40}$`)

// sample agent 发来的一帧（有人看面板时每秒一帧，没人看时每 60 秒一帧），字段和 erp 上报接口一致
type sample struct {
	CPU        float64              `json:"cpu"`
	Load       []float64            `json:"load"`
	MemTotal   uint64               `json:"mem_total"`
	MemUsed    uint64               `json:"mem_used"`
	SwapTotal  uint64               `json:"swap_total"`
	SwapUsed   uint64               `json:"swap_used"`
	DiskTotal  uint64               `json:"disk_total"`
	DiskUsed   uint64               `json:"disk_used"`
	NetRxTotal uint64               `json:"net_rx_total"`
	NetTxTotal uint64               `json:"net_tx_total"`
	NetIn      uint64               `json:"net_in"`
	NetOut     uint64               `json:"net_out"`
	TCP        int                  `json:"tcp"`
	UDP        int                  `json:"udp"`
	Processes  int                  `json:"processes"`
	Uptime     uint64               `json:"uptime"`
	Pings      map[string][]float64 `json:"pings,omitempty"`
	Static     json.RawMessage      `json:"static,omitempty"`
}

// agentMessage agent 和 hub 之间的消息
type agentMessage struct {
	Type    string          `json:"type"`
	Sample  *sample         `json:"sample,omitempty"`
	Config  json.RawMessage `json:"config,omitempty"`
	Message string          `json:"message,omitempty"`
	// type=live：通知 agent 有没有人在看面板（true 每秒发帧，false 回到上报间隔）
	Live bool `json:"live,omitempty"`
}

// live 推给浏览器的实时状态，字段和面板的 ProbeLive 一致
type live struct {
	At         string             `json:"at"`
	CPU        float64            `json:"cpu"`
	MemUsed    uint64             `json:"mem_used"`
	MemTotal   uint64             `json:"mem_total"`
	SwapUsed   uint64             `json:"swap_used"`
	SwapTotal  uint64             `json:"swap_total"`
	DiskUsed   uint64             `json:"disk_used"`
	DiskTotal  uint64             `json:"disk_total"`
	Load       []float64          `json:"load"`
	NetIn      uint64             `json:"net_in"`
	NetOut     uint64             `json:"net_out"`
	NetRxTotal uint64             `json:"net_rx_total"`
	NetTxTotal uint64             `json:"net_tx_total"`
	TCP        int                `json:"tcp"`
	UDP        int                `json:"udp"`
	Processes  int                `json:"processes"`
	Uptime     uint64             `json:"uptime"`
	Pings      map[string]float64 `json:"pings"`
}

// window 两次转交之间攒下的数据
type window struct {
	n            int
	cpu, in, out float64
	pings        map[string][]float64
	static       json.RawMessage
}

// Hub 收 agent 的采样，推给浏览器；按上报间隔把一段时间的采样汇总，带着 agent 的 key 转交 erp 的上报接口。
// 按需实时：某个用户有浏览器连着时，通知他的 agent 每秒发帧；都断开后通知回到慢速
type Hub struct {
	erp           *erpClient
	maxAgents     int
	forwardEvery  time.Duration
	forwardCheck  time.Duration
	liveOffDelay  time.Duration
	originPattern []string

	mu     sync.Mutex
	agents map[string]*agent
	// 每个用户连着的浏览器数；liveUsers 是已通知 agent 进入实时的用户（断开后延迟一会儿才移除）
	viewers   map[int]int
	liveUsers map[int]bool
}

func NewHub(erp *erpClient, origins []string) *Hub {
	return &Hub{
		erp: erp, maxAgents: 200, forwardEvery: 60 * time.Second, forwardCheck: forwardCheck, liveOffDelay: liveOffDelay,
		originPattern: origins, agents: map[string]*agent{}, viewers: map[int]int{}, liveUsers: map[int]bool{},
	}
}

// addViewer 浏览器连上：这个用户第一个浏览器时通知他的 agent 进入实时
func (h *Hub) addViewer(userID int) {
	h.mu.Lock()
	h.viewers[userID]++
	turnOn := !h.liveUsers[userID]
	h.liveUsers[userID] = true
	h.mu.Unlock()
	if turnOn {
		h.notifyLive(userID, true)
	}
}

// removeViewer 浏览器断开：最后一个断开后等 liveOffDelay，期间没有新连接再通知 agent 回到慢速
func (h *Hub) removeViewer(userID int) {
	h.mu.Lock()
	h.viewers[userID]--
	last := h.viewers[userID] <= 0
	if last {
		delete(h.viewers, userID)
	}
	h.mu.Unlock()
	if !last {
		return
	}
	time.AfterFunc(h.liveOffDelay, func() {
		h.mu.Lock()
		turnOff := h.viewers[userID] == 0 && h.liveUsers[userID]
		if turnOff {
			delete(h.liveUsers, userID)
		}
		h.mu.Unlock()
		if turnOff {
			h.notifyLive(userID, false)
		}
	})
}

func (h *Hub) isLive(userID int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.liveUsers[userID]
}

func (h *Hub) notifyLive(userID int, on bool) {
	h.mu.Lock()
	var targets []*agent
	for _, a := range h.agents {
		a.mu.Lock()
		if a.userID == userID {
			targets = append(targets, a)
		}
		a.mu.Unlock()
	}
	h.mu.Unlock()
	for _, a := range targets {
		a.sendLive(on)
	}
}

type agent struct {
	hub    *Hub
	key    string
	conn   *websocket.Conn
	cancel context.CancelFunc

	mu        sync.Mutex
	serverID  int
	userID    int
	ip        string // agent 的来源 IP，转交上报时带给 erp（NAT 机器网卡上没有公网 IP，erp 靠它判断国家）
	latest    sample
	latestAt  time.Time
	lastPings map[string]float64
	win       window
	ctx       context.Context
}

// sendLive 通知 agent 进入/退出实时
func (a *agent) sendLive(on bool) {
	a.send(a.ctx, agentMessage{Type: "live", Live: on})
}

// ServeAgent agent 的长连接：/probe/agent，请求头 X-Probe-Key
func (h *Hub) ServeAgent(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("X-Probe-Key")
	if !keyPattern.MatchString(key) {
		http.Error(w, "invalid key", http.StatusUnauthorized)
		return
	}
	h.mu.Lock()
	full := len(h.agents) >= h.maxAgents
	h.mu.Unlock()
	if full {
		http.Error(w, "too many agents", http.StatusServiceUnavailable)
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionContextTakeover})
	if err != nil {
		return
	}
	conn.SetReadLimit(1 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	a := &agent{hub: h, key: key, ip: clientIP(r), conn: conn, cancel: cancel, ctx: ctx, lastPings: map[string]float64{}}

	// 同一个 key 只保留最新的连接
	h.mu.Lock()
	old := h.agents[key]
	h.agents[key] = a
	h.mu.Unlock()
	if old != nil {
		old.close(4000, "replaced by a newer connection")
	}

	go a.forwardLoop(ctx)
	err = a.readLoop(ctx)

	h.mu.Lock()
	if h.agents[key] == a {
		delete(h.agents, key)
	}
	h.mu.Unlock()
	cancel()
	a.mu.Lock()
	serverID := a.serverID
	a.mu.Unlock()
	if serverID > 0 {
		log.Printf("agent #%d 断开：%v", serverID, err)
	}
	conn.CloseNow()
}

// clientIP openresty 传来的 X-Real-IP；直连时用 RemoteAddr
func clientIP(r *http.Request) string {
	if ip := net.ParseIP(strings.TrimSpace(r.Header.Get("X-Real-IP"))); ip != nil {
		return ip.String()
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if ip := net.ParseIP(host); err == nil && ip != nil {
		return ip.String()
	}
	return ""
}

// close 先发关闭帧再结束读循环（反过来的话读循环会抢先 CloseNow，对方收不到关闭码）
func (a *agent) close(code websocket.StatusCode, reason string) {
	a.conn.Close(code, reason)
	a.cancel()
}

func (a *agent) readLoop(ctx context.Context) error {
	for {
		readCtx, cancel := context.WithTimeout(ctx, agentReadTimeout)
		_, data, err := a.conn.Read(readCtx)
		cancel()
		if err != nil {
			return err
		}
		var msg agentMessage
		if json.Unmarshal(data, &msg) != nil || msg.Type != "sample" || msg.Sample == nil {
			continue
		}
		a.add(*msg.Sample, time.Now())
	}
}

func (a *agent) add(s sample, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.latest = s
	a.latestAt = now
	a.win.n++
	a.win.cpu += s.CPU
	a.win.in += float64(s.NetIn)
	a.win.out += float64(s.NetOut)
	for id, list := range s.Pings {
		if len(list) == 0 {
			continue
		}
		if a.win.pings == nil {
			a.win.pings = map[string][]float64{}
		}
		a.win.pings[id] = capPings(append(a.win.pings[id], list...))
		a.lastPings[id] = list[len(list)-1]
	}
	if len(s.Static) > 0 && string(s.Static) != "null" {
		a.win.static = s.Static
	}
}

// take 取出这段时间的汇总（转交给 erp 的上报内容），清空窗口；没有新采样返回 nil
func (a *agent) take() *sample {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.win.n == 0 {
		return nil
	}
	out := a.latest
	n := float64(a.win.n)
	out.CPU = math.Round(a.win.cpu/n*100) / 100
	out.NetIn = uint64(math.Round(a.win.in / n))
	out.NetOut = uint64(math.Round(a.win.out / n))
	out.Pings = a.win.pings
	out.Static = a.win.static
	a.win = window{}
	return &out
}

// restore 转交失败：把延迟结果和静态信息放回窗口，下次一起送
func (a *agent) restore(s *sample) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, list := range s.Pings {
		if a.win.pings == nil {
			a.win.pings = map[string][]float64{}
		}
		a.win.pings[id] = capPings(append(append([]float64{}, list...), a.win.pings[id]...))
	}
	if len(a.win.static) == 0 {
		a.win.static = s.Static
	}
	if a.win.n == 0 {
		// 至少让下次还有东西可送
		a.win.n, a.win.cpu, a.win.in, a.win.out = 1, s.CPU, float64(s.NetIn), float64(s.NetOut)
	}
}

func capPings(list []float64) []float64 {
	if len(list) > maxPingsPerTarget {
		return list[len(list)-maxPingsPerTarget:]
	}
	return list
}

func (a *agent) forwardLoop(ctx context.Context) {
	timer := time.NewTimer(firstForwardDelay)
	defer timer.Stop()
	every := a.hub.forwardEvery
	var last time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		timer.Reset(a.hub.forwardCheck)
		if !last.IsZero() && time.Since(last) < every-a.hub.forwardCheck {
			continue
		}
		if !a.hasData() {
			continue
		}
		last = time.Now()
		next := a.forward(ctx)
		if next == 0 {
			return
		}
		if next > 0 {
			every = next
		}
	}
}

func (a *agent) hasData() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.win.n > 0
}

// forward 转交一次。返回值：-1 照旧，0 结束连接，>0 erp 下发的新间隔
func (a *agent) forward(ctx context.Context) time.Duration {
	s := a.take()
	if s == nil {
		return -1
	}
	resp, err := a.hub.erp.report(ctx, a.key, a.ip, s)
	var rejected *erpRejected
	if errors.As(err, &rejected) {
		// key 无效等：告诉 agent，断开（agent 会退回 HTTP 直连）
		a.send(ctx, agentMessage{Type: "error", Message: rejected.Error()})
		a.close(4401, "rejected")
		return 0
	}
	if err != nil {
		a.restore(s)
		if ctx.Err() == nil {
			log.Printf("转交上报失败（稍后重试）：%v", err)
		}
		return -1
	}

	a.mu.Lock()
	first := a.serverID == 0
	a.serverID, a.userID = resp.ServerID, resp.UserID
	a.mu.Unlock()
	a.send(ctx, agentMessage{Type: "config", Config: resp.Raw})
	if first {
		log.Printf("agent #%d 已连接", resp.ServerID)
		// 验证通过后才知道属于哪个用户：他正开着面板就立刻进入实时
		if a.hub.isLive(resp.UserID) {
			a.sendLive(true)
		}
	}
	if resp.Interval > 0 {
		return time.Duration(resp.Interval) * time.Second
	}
	return -1
}

func (a *agent) send(ctx context.Context, msg agentMessage) {
	data, _ := json.Marshal(msg)
	writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := a.conn.Write(writeCtx, websocket.MessageText, data); err != nil {
		a.cancel()
	}
}

// liveFrame 某个用户所有在线服务器的最新状态
func (h *Hub) liveFrame(userID int, now time.Time) map[string]live {
	h.mu.Lock()
	agents := make([]*agent, 0, len(h.agents))
	for _, a := range h.agents {
		agents = append(agents, a)
	}
	h.mu.Unlock()

	out := map[string]live{}
	for _, a := range agents {
		a.mu.Lock()
		if a.userID == userID && a.serverID > 0 && now.Sub(a.latestAt) <= liveFresh {
			s := a.latest
			pings := make(map[string]float64, len(a.lastPings))
			for id, ms := range a.lastPings {
				pings[id] = ms
			}
			out[strconv.Itoa(a.serverID)] = live{
				At: a.latestAt.Format("2006-01-02 15:04:05"), CPU: math.Round(s.CPU*100) / 100,
				MemUsed: s.MemUsed, MemTotal: s.MemTotal, SwapUsed: s.SwapUsed, SwapTotal: s.SwapTotal,
				DiskUsed: s.DiskUsed, DiskTotal: s.DiskTotal, Load: s.Load,
				NetIn: s.NetIn, NetOut: s.NetOut, NetRxTotal: s.NetRxTotal, NetTxTotal: s.NetTxTotal,
				TCP: s.TCP, UDP: s.UDP, Processes: s.Processes, Uptime: s.Uptime, Pings: pings,
			}
		}
		a.mu.Unlock()
	}
	return out
}

// ServeLive 浏览器的长连接：/probe/live?ticket=（ticket 由 erp 发，一次性）；每秒推一帧
func (h *Hub) ServeLive(w http.ResponseWriter, r *http.Request) {
	userID, err := h.erp.consumeTicket(r.Context(), r.URL.Query().Get("ticket"))
	if err != nil {
		http.Error(w, "invalid ticket", http.StatusUnauthorized)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns:  h.originPattern,
		CompressionMode: websocket.CompressionContextTakeover,
	})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx := conn.CloseRead(r.Context()) // 浏览器不用发消息；断开时 ctx 结束
	h.addViewer(userID)
	defer h.removeViewer(userID)

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		now := time.Now()
		data, _ := json.Marshal(map[string]any{"type": "live", "at": now.Format("2006-01-02 15:04:05"), "servers": h.liveFrame(userID, now)})
		writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := conn.Write(writeCtx, websocket.MessageText, data)
		cancel()
		if err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Stats 健康检查用
func (h *Hub) Stats() map[string]int {
	h.mu.Lock()
	defer h.mu.Unlock()
	ready := 0
	for _, a := range h.agents {
		a.mu.Lock()
		if a.serverID > 0 {
			ready++
		}
		a.mu.Unlock()
	}
	return map[string]int{"agents": len(h.agents), "ready": ready}
}
