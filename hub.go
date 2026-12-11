package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/coder/websocket"
)

const (
	hubMinBackoff = 5 * time.Second
	hubMaxBackoff = 5 * time.Minute
	// 多久没收到 hub 的消息算连接已死：hub 每次转交 erp 后都会转来配置（间隔同上报间隔），
	// 超时取上报间隔的两倍再加这个余量
	hubReadSlack = 30 * time.Second
	// 有人在看面板时的发帧间隔
	liveFrameEvery = time.Second
)

var errLeaveHub = errors.New("服务端关闭了实时中枢")

type hubMessage struct {
	Type    string       `json:"type"`
	Sample  *Sample      `json:"sample,omitempty"`
	Config  *agentConfig `json:"config,omitempty"`
	Message string       `json:"message,omitempty"`
	// type=live：有没有人在看面板（hub 按浏览器连接数通知）
	Live bool `json:"live,omitempty"`
}

// runHub 连上 hub 后先立刻发一帧（让 hub 尽快校验 key、拿到最新数据），之后按需发帧：
// 有人在看面板时每秒一帧，没人看时按上报间隔（60 秒）一帧，兼做保活。直到连接出错才返回
func runHub(ctx context.Context, cfg Config, url string, collector *Collector, pinger *Pinger, st *agentState) error {
	dialCtx, cancelDial := context.WithTimeout(ctx, 15*time.Second)
	conn, _, err := websocket.Dial(dialCtx, url, &websocket.DialOptions{
		HTTPHeader:      http.Header{"X-Probe-Key": {cfg.Key}, "User-Agent": {"probe-agent/" + version}},
		CompressionMode: websocket.CompressionContextTakeover,
	})
	cancelDial()
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	log.Printf("已连上实时中枢 %s", url)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	readErr := make(chan error, 1)
	liveCh := make(chan bool, 4)
	go func() {
		readErr <- readHub(ctx, conn, pinger, st, liveCh)
		cancel()
	}()

	live := false
	every := func() time.Duration {
		if live {
			return liveFrameEvery
		}
		return st.interval()
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return <-readErr
		case on := <-liveCh:
			if on == live {
				continue
			}
			live = on
			if on {
				log.Printf("有人在看面板，改为每秒发送")
			} else {
				log.Printf("面板已关闭，改为每 %s 发送", st.interval())
			}
			// 切到实时时立刻发一帧，不等原来的 60 秒
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(0)
			continue
		case <-timer.C:
		}
		timer.Reset(every())
		s := collector.Collect(ctx)
		s.Pings = pinger.Take()
		withStatic := st.wantStatic()
		if withStatic {
			s.Static = collectStatic(ctx, s)
		}
		data, err := json.Marshal(hubMessage{Type: "sample", Sample: &s})
		if err != nil {
			return err
		}
		writeCtx, cancelWrite := context.WithTimeout(ctx, 5*time.Second)
		err = conn.Write(writeCtx, websocket.MessageText, data)
		cancelWrite()
		if err != nil {
			return err
		}
		if withStatic {
			st.staticSent()
		}
	}
}

func readHub(ctx context.Context, conn *websocket.Conn, pinger *Pinger, st *agentState, liveCh chan<- bool) error {
	for {
		readCtx, cancel := context.WithTimeout(ctx, 2*st.interval()+hubReadSlack)
		_, data, err := conn.Read(readCtx)
		cancel()
		if err != nil {
			return err
		}
		var msg hubMessage
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		switch msg.Type {
		case "config":
			if msg.Config != nil {
				st.apply(*msg.Config, pinger)
				if st.hub() == "" {
					conn.Close(websocket.StatusNormalClosure, "leaving hub")
					return errLeaveHub
				}
			}
		case "live":
			select {
			case liveCh <- msg.Live:
			case <-ctx.Done():
				return ctx.Err()
			}
		case "error":
			return fmt.Errorf("hub：%s", msg.Message)
		}
	}
}
