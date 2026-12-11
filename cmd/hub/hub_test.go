package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const goodKey = "prb_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const goodTicket = "tttttttttttttttttttttttttttttttttttttttttttttttt"

// fakeERP 记录收到的上报
type fakeERP struct {
	mu      sync.Mutex
	reports []sample
	ips     []string
}

func (f *fakeERP) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/probe/v1/report", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Probe-Key") != goodKey {
			w.Write([]byte(`{"errcode":401,"message":"无效的探针 Key","data":null}`))
			return
		}
		var s sample
		json.NewDecoder(r.Body).Decode(&s)
		f.mu.Lock()
		f.reports = append(f.reports, s)
		f.ips = append(f.ips, r.Header.Get("X-Probe-Agent-IP"))
		f.mu.Unlock()
		w.Write([]byte(`{"errcode":0,"message":"ok","data":{"server_id":7,"user_id":1,"interval":1,"need_static":false,"ping_targets":[],"hub_url":"wss://x/probe/agent"}}`))
	})
	mux.HandleFunc("/api/probe/v1/live-ticket", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ticket") != goodTicket {
			w.Write([]byte(`{"errcode":401,"message":"ticket 无效","data":null}`))
			return
		}
		w.Write([]byte(`{"errcode":0,"message":"ok","data":{"user_id":1}}`))
	})
	return mux
}

func (f *fakeERP) snapshot() []sample {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sample{}, f.reports...)
}

func startHub(t *testing.T) (*fakeERP, string) {
	erp := &fakeERP{}
	erpSrv := httptest.NewServer(erp.handler())
	t.Cleanup(erpSrv.Close)
	hub := NewHub(newERPClient(erpSrv.URL, ""), []string{"*"})
	hub.forwardCheck = 200 * time.Millisecond
	hub.liveOffDelay = 300 * time.Millisecond
	mux := http.NewServeMux()
	mux.HandleFunc("/probe/agent", hub.ServeAgent)
	mux.HandleFunc("/probe/live", hub.ServeLive)
	hubSrv := httptest.NewServer(mux)
	t.Cleanup(hubSrv.Close)
	return erp, "ws" + strings.TrimPrefix(hubSrv.URL, "http")
}

func TestHubForwardsAndPushesLive(t *testing.T) {
	erp, base := startHub(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	agentConn, _, err := websocket.Dial(ctx, base+"/probe/agent", &websocket.DialOptions{HTTPHeader: http.Header{"X-Probe-Key": {goodKey}, "X-Real-IP": {"203.0.113.9"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer agentConn.CloseNow()

	// 每 200ms 发一帧，cpu 交替 10/30，带两次延迟结果
	go func() {
		for i := 0; ctx.Err() == nil; i++ {
			s := sample{CPU: float64(10 + 20*(i%2)), MemTotal: 100, MemUsed: 40, NetIn: 1000, NetOut: 500, NetRxTotal: uint64(1000 * i)}
			if i == 1 || i == 3 {
				s.Pings = map[string][]float64{"3": {float64(20 + i)}}
			}
			if i == 0 {
				s.Static = json.RawMessage(`{"hostname":"t1"}`)
			}
			data, _ := json.Marshal(agentMessage{Type: "sample", Sample: &s})
			if agentConn.Write(ctx, websocket.MessageText, data) != nil {
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
	}()

	// agent 应收到 hub 转来的配置
	_, data, err := agentConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var msg struct {
		Type   string `json:"type"`
		Config struct {
			HubURL string `json:"hub_url"`
		} `json:"config"`
	}
	json.Unmarshal(data, &msg)
	if msg.Type != "config" || msg.Config.HubURL == "" {
		t.Fatalf("agent 收到的不是配置：%s", data)
	}

	reports := erp.snapshot()
	if len(reports) == 0 {
		t.Fatal("erp 没收到转交")
	}
	first := reports[0]
	erp.mu.Lock()
	if ip := erp.ips[0]; ip != "203.0.113.9" {
		t.Errorf("转交上报应带 agent 来源 IP，得到 %q", ip)
	}
	erp.mu.Unlock()
	if first.CPU < 10 || first.CPU > 30 || first.NetIn != 1000 {
		t.Fatalf("汇总不对：cpu=%v net_in=%v", first.CPU, first.NetIn)
	}
	if string(first.Static) != `{"hostname":"t1"}` {
		t.Fatalf("静态信息没转交：%s", first.Static)
	}
	if got := first.Pings["3"]; len(got) != 2 || got[0] != 21 || got[1] != 23 {
		t.Fatalf("延迟结果没按顺序攒起来：%v", got)
	}

	// 浏览器：无效 ticket 被拒，有效 ticket 收到实时帧
	if _, _, err := websocket.Dial(ctx, base+"/probe/live?ticket=bad"+goodTicket[3:], nil); err == nil {
		t.Fatal("无效 ticket 应被拒绝")
	}
	browser, _, err := websocket.Dial(ctx, base+"/probe/live?ticket="+goodTicket, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer browser.CloseNow()
	_, data, err = browser.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var frame struct {
		Type    string          `json:"type"`
		Servers map[string]live `json:"servers"`
	}
	json.Unmarshal(data, &frame)
	server, ok := frame.Servers["7"]
	if frame.Type != "live" || !ok {
		t.Fatalf("实时帧里没有 #7：%s", data)
	}
	if server.MemUsed != 40 || server.Pings["3"] != 23 {
		t.Fatalf("实时数据不对：%+v", server)
	}
}

func TestHubRejectsBadKey(t *testing.T) {
	_, base := startHub(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, _, err := websocket.Dial(ctx, base+"/probe/agent", &websocket.DialOptions{HTTPHeader: http.Header{"X-Probe-Key": {"nope"}}}); err == nil {
		t.Fatal("格式不对的 key 应在握手时被拒")
	}

	badKey := "prb_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	conn, _, err := websocket.Dial(ctx, base+"/probe/agent", &websocket.DialOptions{HTTPHeader: http.Header{"X-Probe-Key": {badKey}}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	data, _ := json.Marshal(agentMessage{Type: "sample", Sample: &sample{CPU: 1}})
	conn.Write(ctx, websocket.MessageText, data)

	_, msg, err := conn.Read(ctx)
	if err != nil || !strings.Contains(string(msg), `"error"`) {
		t.Fatalf("应收到 error 消息，实际 %s / %v", msg, err)
	}
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != 4401 {
		t.Fatalf("应以 4401 关闭，实际 %v", err)
	}
}

func TestRestoreKeepsPingOrder(t *testing.T) {
	a := &agent{lastPings: map[string]float64{}}
	a.add(sample{CPU: 10, Pings: map[string][]float64{"1": {1, 2}}}, time.Now())
	taken := a.take()
	a.add(sample{CPU: 20, Pings: map[string][]float64{"1": {3}}}, time.Now())
	a.restore(taken)
	again := a.take()
	if got := again.Pings["1"]; len(got) != 3 || got[0] != 1 || got[2] != 3 {
		t.Fatalf("放回后顺序不对：%v", got)
	}
}

// readType 读 agent 收到的消息，跳过 config，直到读到指定类型
func readType(ctx context.Context, t *testing.T, conn *websocket.Conn, typ string) agentMessage {
	t.Helper()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("等 %s 消息时出错：%v", typ, err)
		}
		var msg agentMessage
		json.Unmarshal(data, &msg)
		if msg.Type == typ {
			return msg
		}
	}
}

// 按需实时：浏览器连上时通知 agent 进入实时，都断开一会儿后通知退出；浏览器先连、agent 后连也能进入实时
func TestHubLiveOnDemand(t *testing.T) {
	_, base := startHub(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dialAgent := func() *websocket.Conn {
		conn, _, err := websocket.Dial(ctx, base+"/probe/agent", &websocket.DialOptions{HTTPHeader: http.Header{"X-Probe-Key": {goodKey}}})
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(agentMessage{Type: "sample", Sample: &sample{CPU: 1, MemTotal: 1}})
		conn.Write(ctx, websocket.MessageText, data)
		readType(ctx, t, conn, "config") // 第一次转交后才知道属于哪个用户
		return conn
	}

	agentConn := dialAgent()
	defer agentConn.CloseNow()

	browser, _, err := websocket.Dial(ctx, base+"/probe/live?ticket="+goodTicket, nil)
	if err != nil {
		t.Fatal(err)
	}
	if msg := readType(ctx, t, agentConn, "live"); !msg.Live {
		t.Fatal("浏览器连上后 agent 应收到 live=true")
	}
	// 再开一个浏览器、关掉一个：还有人在看，不应退出实时
	browser2, _, err := websocket.Dial(ctx, base+"/probe/live?ticket="+goodTicket, nil)
	if err != nil {
		t.Fatal(err)
	}
	browser.Close(websocket.StatusNormalClosure, "")

	// 浏览器在看时 agent 重连（同一个 key 只保留新连接）：验证通过后立刻收到 live=true
	agentConn.Close(websocket.StatusNormalClosure, "")
	agent2 := dialAgent()
	defer agent2.CloseNow()
	if msg := readType(ctx, t, agent2, "live"); !msg.Live {
		t.Fatal("有人在看时新连上的 agent 应收到 live=true")
	}

	start := time.Now()
	browser2.Close(websocket.StatusNormalClosure, "")
	if msg := readType(ctx, t, agent2, "live"); msg.Live {
		t.Fatal("浏览器都断开后 agent 应收到 live=false")
	}
	if time.Since(start) < 250*time.Millisecond {
		t.Fatal("应等 liveOffDelay 之后才退出实时")
	}
}
