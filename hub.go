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
	// 多久没收到 hub 的消息算连接已死（hub 每几秒会转来一次配置）
	hubReadTimeout = 30 * time.Second
)

var errLeaveHub = errors.New("服务端关闭了实时中枢")

type hubMessage struct {
	Type    string       `json:"type"`
	Sample  *Sample      `json:"sample,omitempty"`
	Config  *agentConfig `json:"config,omitempty"`
	Message string       `json:"message,omitempty"`
}

// runHub 连上 hub 后每秒发一帧采样，直到连接出错才返回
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
	log.Printf("已连上实时中枢 %s，每秒发送", url)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	readErr := make(chan error, 1)
	go func() {
		readErr <- readHub(ctx, conn, pinger, st)
		cancel()
	}()

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return <-readErr
		case <-ticker.C:
		}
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

func readHub(ctx context.Context, conn *websocket.Conn, pinger *Pinger, st *agentState) error {
	for {
		readCtx, cancel := context.WithTimeout(ctx, hubReadTimeout)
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
		case "error":
			return fmt.Errorf("hub：%s", msg.Message)
		}
	}
}
