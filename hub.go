package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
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

// tailscaleNet Tailscale 给节点分配的地址段（CGNAT 100.64.0.0/10）
var tailscaleNet = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

// hasTailscaleAddr 本机网卡上有没有 Tailscale 地址（userspace 模式的 Tailscale 没有网卡，连不过去，按没装处理）
func hasTailscaleAddr() bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && tailscaleNet.Contains(ipnet.IP) {
			return true
		}
	}
	return false
}

// connectHub 按顺序尝试每个地址（tailnet 优先），连上的那个一直用到断开
func connectHub(ctx context.Context, cfg Config, urls []string, collector *Collector, pinger *Pinger, st *agentState) error {
	var err error
	for i, url := range urls {
		err = runHub(ctx, cfg, url, collector, pinger, st)
		if !errors.Is(err, errDial) {
			return err // 连上过：断开后由外层按退避重连，重连时还是 tailnet 优先
		}
		if i < len(urls)-1 {
			log.Printf("连不上 %s（%v），改用 %s", url, err, urls[i+1])
		}
	}
	return err
}

// errDial 握手阶段就失败（区别于连上后断开）
var errDial = errors.New("连接实时中枢失败")

type hubMessage struct {
	Type    string       `json:"type"`
	Sample  *Sample      `json:"sample,omitempty"`
	Config  *agentConfig `json:"config,omitempty"`
	Message string       `json:"message,omitempty"`
}

// runHub 连上 hub 后每秒发一帧采样，直到连接出错才返回
func runHub(ctx context.Context, cfg Config, url string, collector *Collector, pinger *Pinger, st *agentState) error {
	timeout := 15 * time.Second
	if strings.HasPrefix(url, "ws://") {
		timeout = 5 * time.Second // tailnet 地址：连不上就快点换公网
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, timeout)
	conn, _, err := websocket.Dial(dialCtx, url, &websocket.DialOptions{
		HTTPHeader:      http.Header{"X-Probe-Key": {cfg.Key}, "User-Agent": {"probe-agent/" + version}},
		CompressionMode: websocket.CompressionContextTakeover,
	})
	cancelDial()
	if err != nil {
		return fmt.Errorf("%w：%v", errDial, err)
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
