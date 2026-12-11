// probe-hub：VPS 探针的实时中枢（跑在 vmrack 上）。
//
//   - agent 通过 WebSocket（/probe/agent，请求头 X-Probe-Key）常连：没人看面板时每 60 秒一帧（兼做保活），
//     有浏览器连着时 hub 通知它的 agent 每秒一帧，浏览器都断开 10 秒后再通知回到 60 秒；
//   - 浏览器通过 WebSocket（/probe/live?ticket=，ticket 由 erp 发）每秒收一帧所有服务器的最新状态；
//   - 按上报间隔把这段时间的采样汇总，带着 agent 的 key 转交 erp 的上报接口，落库、流量、告警都还是 erp 做。
//
// 不连数据库也不连 Redis，只依赖 erp 的 HTTP 接口；hub 挂了 agent 会自动退回 HTTP 直接上报。
//
// 环境变量：
//
//	LISTEN        监听地址，默认 :8190
//	ERP_URL       erp 地址，默认 https://api.vxnote.com
//	ERP_DIAL      可选，TCP 实际连接的地址（如 openresty:443），TLS 和 Host 仍按 ERP_URL 的域名
//	ALLOW_ORIGINS 浏览器连接允许的 Origin（逗号分隔，支持通配），默认 *.vxnote.com,localhost:*,127.0.0.1:*
package main

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
	_ "time/tzdata"
)

var version = "dev"

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func main() {
	listen := env("LISTEN", ":8190")
	erpURL := strings.TrimRight(env("ERP_URL", "https://api.vxnote.com"), "/")
	origins := strings.Split(env("ALLOW_ORIGINS", "*.vxnote.com,localhost:*,127.0.0.1:*"), ",")

	hub := NewHub(newERPClient(erpURL, os.Getenv("ERP_DIAL")), origins)
	mux := http.NewServeMux()
	mux.HandleFunc("/probe/agent", hub.ServeAgent)
	mux.HandleFunc("/probe/live", hub.ServeLive)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "version": version, "stats": hub.Stats()})
	})

	srv := &http.Server{Addr: listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("probe-hub %s 监听 %s，erp %s", version, listen, erpURL)
	log.Fatal(srv.ListenAndServe())
}
