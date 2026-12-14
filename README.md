# probe-agent

心枢 ERP「工具系统 - VPS 探针」的 agent 和实时中枢 hub，都是 Go 写的单二进制。

- **agent**（仓库根目录）：装在每台 VPS 上，采集本机状态。erp 下发了 hub 地址时，和 hub 保持一条 WebSocket 长连接：**有人开着面板时每秒发一帧，没人看时每 60 秒一帧**（兼做保活，每台每月约 10 MB）。没有 hub 或 hub 断开时，退回每 60 秒用 HTTP 直接上报 erp。
- **hub**（`cmd/hub`）：跑在 vmrack 上，按浏览器连接数通知 agent 进入/退出实时，把采样推给浏览器，同时按上报间隔（60 秒）把汇总转交 erp 的上报接口。erp 的落库、流量统计和告警都不用改。

- 只往外发请求，不监听任何端口，也不执行服务端下发的命令。
- 运行身份是无登录的系统用户 `probe-agent`，采集只需要读 `/proc`，不用 root。
- ICMP 延迟测试需要 raw socket，systemd 只额外给了 `CAP_NET_RAW` 这一项能力。拿不到时会退回非特权的 ICMP（依赖 `net.ipv4.ping_group_range`）；两种都不行，ICMP 目标就记为丢包。

## 安装

在 ERP 的「工具系统 → VPS 探针」里点「安装新服务器」，复制安装命令。所有服务器共用这一条，用的是注册 key（`pre_` 开头）：

```bash
curl -fsSL https://raw.githubusercontent.com/qsirwyk/probe_agent/main/install.sh | sudo bash -s -- pre_xxxxxxxx
```

`install.sh` 做的事：
1. 从 GitHub Release 下载最新的二进制，并用 `SHA256SUMS` 校验。
2. 用注册 key 在服务端登记这台机器，换到这台专用的 key（`prb_` 开头）。按 machine-id 加网卡 MAC 识别机器，重装时沿用原来的记录。
3. 把二进制装到 `/opt/probe-agent/`，写配置文件 `/etc/probe-agent.yaml`，注册 systemd 服务 `probe-agent`。

其他参数：
- 上报服务端默认是 `https://api.vxnote.com`，可以用 `--server URL` 换。
- 升级：重新执行这条命令，不带 key 也行，会沿用已有配置。一般用不着，agent 会自动更新。
- 卸载：把 key 换成 `uninstall`。

## 自动更新

- **发版即更新**：Actions 发完 Release 后，带密钥调 erp 的 `/api/probe/v1/release-hook` 通知新版本号。erp 把版本号放进上报响应的 `latest_version`（连着 hub 的 agent 由 hub 转来，一样能收到），agent 看到比自己新，就立刻自己去 GitHub 检查更新。一般发版后几秒钟到一两分钟内，所有机器都会更新，不需要任何定时轮询。
- erp 只负责提醒，下载哪个版本由 agent 自己读 `github.com/qsirwyk/probe_agent/releases/latest` 的跳转地址决定，而且必须验签通过。所以通知密钥（Actions secret `PROBE_RELEASE_HOOK_SECRET`，erp 的 `.env` 里也有一份）就算泄露，也只能让 agent 多查几次。两次检查至少间隔 5 分钟。
- 兜底：agent 启动 1 分钟后检查一次，之后每 24 小时检查一次，以防发版通知没送到。
- 有新版就下载对应架构的二进制和 `.sig` 签名，用程序里内置的 ed25519 公钥验签。验签通过后原子替换自己并退出，由 systemd 拉起新版本。
- 签名私钥只放在本仓库的 Actions secret `PROBE_SIGN_KEY` 里（vmrack 的 `~/.config/probe-agent/sign.key` 有一份备份）。上报的服务端拿不到私钥，就算被攻破，也推不了程序到 VPS 上。
- 想关掉自动更新，在配置文件里写 `auto_update: false`。
- 流量默认只统计物理网卡（和 vnstat 看公网网卡的口径一致），想指定网卡在配置文件里写 `net_ifaces: [eth0]`。

## 实时中枢（hub）

```
agent ──wss /probe/agent（X-Probe-Key）──▶ hub ──每秒 1 帧──▶ 浏览器（wss /probe/live?ticket=）
       没人看：每 60 秒 1 帧                │
       有人看：每秒 1 帧                    └──每 60 秒汇总，带 agent 的 key──▶ erp /api/probe/v1/report
```

- **按需实时**：某个用户的第一个浏览器连上时，hub 给他所有 agent 发 `{"type":"live","live":true}`，agent 立刻发一帧并改为每秒一帧；最后一个浏览器断开 10 秒后（刷新页面、切标签页不来回切），发 `live:false`，agent 回到上报间隔。浏览器在看时 agent 才连上（或重连），验证通过后立刻收到 `live:true`。面板切到后台标签页时会断开浏览器连接。
- **转交节奏**：hub 每 5 秒检查一次，窗口里有新数据、并且离上次转交满「上报间隔 - 5 秒」就转交。没人看时 agent 的那一帧 5 秒内就会转到 erp，不会因为两边节奏错开让 erp 的最后上报时间拖到 2 分钟。
- hub 不连数据库，也不连 Redis，只依赖 erp 的两个 HTTP 接口：转交上报（`/api/probe/v1/report`），以及核销浏览器的一次性 ticket（`/api/probe/v1/live-ticket`）。
- agent 的 key 由 erp 校验：hub 第一次转交时 erp 回 401，hub 就发 `error` 并以 4401 关闭连接。验证通过前，这台 agent 的数据不会推给任何浏览器。
- 转交的汇总：CPU 和网速取这段时间的平均值，其他取最新值；延迟结果全部攒起来一起送，转交失败会放回去，下次再送。
- erp 的上报响应原样转给 agent，作为 `{"type":"config","config":{...}}`。agent 据此更新延迟目标、间隔和 `hub_url`。`hub_url` 变成空，agent 就断开 hub、改回 HTTP。
- agent 连接 hub 失败或断开后，退回 HTTP 上报，按 5 秒到 5 分钟指数退避重连。
- 超时：hub 150 秒收不到 agent 的帧算掉线；agent 在上报间隔的两倍加 30 秒内收不到 hub 的消息（每次转交后都会转来配置）算掉线。
- 实时模式每秒采样，连接数和进程数要扫 `/proc`，所以每 5 秒才重算一次。

部署（vmrack）：

```bash
docker build -f Dockerfile.hub --build-arg VERSION=$(git describe --tags) -t probe-hub .
# 在 ~/dlnmp/docker-compose-online.yml 里的 probe-hub 服务：net_custom 网络，
# 环境变量 ERP_DIAL=openresty:443（容器网络里直连 openresty，TLS 仍按 api.vxnote.com 校验）
```

openresty 的反代配置在 erp_be 的 `vhost/api.conf`，路径 `/probe/agent` 和 `/probe/live`。

## 常用命令

```bash
probe-agent -once                  # 采集一次并打印 JSON，不上报
probe-agent -v                     # 显示版本
probe-agent -check-update          # 查 GitHub 上的最新版本
probe-agent -c /etc/probe-agent.yaml
probe-agent -server https://api.vxnote.com -key prb_xxx -interval 5
journalctl -u probe-agent -f       # 查看日志
```

## 上报协议

`POST {server}/api/probe/v1/report`，请求头 `X-Probe-Key: prb_...`，请求体是 JSON：

| 字段 | 说明 |
|---|---|
| `cpu` | CPU 使用率 %，取两次上报之间的值 |
| `load` | `[load1, load5, load15]` |
| `mem_total` / `mem_used` | 内存，单位字节；已用 = 总量 − 可用 |
| `swap_total` / `swap_used` | swap，单位字节 |
| `disk_total` / `disk_used` | 所有物理分区合计，单位字节 |
| `net_rx_total` / `net_tx_total` | 物理网卡开机以来的累计字节数；不算 lo、docker、veth 等虚拟网卡，也不算 tailscale0、wg0 等隧道网卡（它们的流量已经算在物理网卡上）。没有物理网卡时取默认路由所在网卡 |
| `net_in` / `net_out` | 当前网速，单位 B/s |
| `tcp` / `udp` | 连接数 |
| `processes` | 进程数 |
| `uptime` | 开机时长，单位秒 |
| `pings` | `{目标id: [毫秒, ...]}`：自上次上报以来每次测试的结果，-1 表示丢包（超时或连不上） |
| `static` | 静态信息（主机名、系统、内核、CPU 型号、公网 IP 等）。启动后、每 10 分钟、以及服务端要求时才带 |

响应格式是 `{"errcode":0,"data":{"interval":5,"need_static":false,"ping_targets":[{"id":1,"type":"icmp","host":"x","port":0,"interval":10}]}}`。

## 延迟监测

做法参考 Komari 的 ping task：
- 服务端下发目标，每个目标有类型（`icmp` 或 `tcp`）、主机、端口和间隔。
- agent 给每个目标起一个定时任务，按它自己的间隔测一次：ICMP 用 pro-bing 发一个 echo，TCP 测建立连接的耗时，超时都是 3 秒。
- 每次结果攒起来，随下一次上报发出，失败记为 -1。
- 服务端按分钟统计每个目标的平均延迟和丢包率（-1 的占比）。
- 目标列表变了，agent 会自动启停对应的任务。

流量统计由服务端完成：根据 `net_rx_total` / `net_tx_total` 两次上报的差值累计。如果计数变小：开机时长显示重启过，这次增量按当前计数算；没重启（网卡重建、换了统计网卡）就从当前计数重新起算；开机时长比上次还小的是迟到的旧上报，不记流量。

## 开发与发布

```bash
make test        # go vet + go test（含 hub）
make dist        # 交叉编译 dist/probe-agent-linux-{amd64,arm64}
```

发布流程：打 tag `v*` 并推送，GitHub Actions 会编译、签名，再把二进制、`.sig` 和 `SHA256SUMS` 上传到 Release。之后新装的机器会下载新版，已经在跑的 agent 也会自动更新。
