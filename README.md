# probe-agent

心枢 ERP「工具系统 - VPS 探针」的 agent 和实时中枢 hub，都是 Go 写的单二进制。

- **agent**（仓库根目录）：装在每台 VPS 上，采集本机状态。erp 下发了 hub 地址时，通过 WebSocket 连 hub，每秒发一帧；没有 hub 或 hub 断开时，退回每 5 秒用 HTTP 直接上报 erp。
- **hub**（`cmd/hub`）：跑在 vmrack 上，收 agent 的每秒采样推给浏览器，同时每 5 秒把汇总转交 erp 的上报接口。erp 的落库、流量统计和告警都不用改。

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

- agent 启动 1 分钟后检查一次，之后大约每 6 小时检查一次：读 `github.com/qsirwyk/probe_agent/releases/latest` 的跳转地址拿到最新 tag。这样不走 API，也没有频率限制。
- 有新版就下载对应架构的二进制和 `.sig` 签名，用程序里内置的 ed25519 公钥验签。验签通过后原子替换自己并退出，由 systemd 拉起新版本。
- 签名私钥只放在本仓库的 Actions secret `PROBE_SIGN_KEY` 里（vmrack 的 `~/.config/probe-agent/sign.key` 有一份备份）。上报的服务端拿不到私钥，就算被攻破，也推不了程序到 VPS 上。
- 想关掉自动更新，在配置文件里写 `auto_update: false`。

## 实时中枢（hub）

```
agent ──wss /probe/agent（X-Probe-Key），每秒 1 帧──▶ hub ──每秒 1 帧──▶ 浏览器（wss /probe/live?ticket=）
                                                      └──每 5 秒汇总，带 agent 的 key──▶ erp /api/probe/v1/report
```

- hub 不连数据库，也不连 Redis，只依赖 erp 的两个 HTTP 接口：转交上报（`/api/probe/v1/report`），以及核销浏览器的一次性 ticket（`/api/probe/v1/live-ticket`）。
- agent 的 key 由 erp 校验：hub 第一次转交时 erp 回 401，hub 就发 `error` 并以 4401 关闭连接。验证通过前，这台 agent 的数据不会推给任何浏览器。
- 转交的汇总：CPU 和网速取这段时间的平均值，其他取最新值；延迟结果全部攒起来一起送，转交失败会放回去，下次再送。
- erp 的上报响应原样转给 agent，作为 `{"type":"config","config":{...}}`。agent 据此更新延迟目标、间隔和 `hub_url`。`hub_url` 变成空，agent 就断开 hub、改回 HTTP。
- agent 连接 hub 失败或断开后，退回 HTTP 上报，按 5 秒到 5 分钟指数退避重连。
- **Tailscale 优先**：erp 同时下发 `hub_url`（公网 wss）和 `hub_tailnet_url`（tailnet 上的 `ws://100.x.x.x:8190/probe/agent`，WireGuard 本身已加密）。本机网卡上有 Tailscale 地址（`100.64.0.0/10`）时先连 tailnet 地址，5 秒内连不上再走公网；没装 Tailscale（或者是没有网卡的 userspace 模式）就直接走公网。每次重连都按这个顺序重新挑。
- hub 在 tailnet 里是独立节点 `probe-hub`，由 vmrack 上的 Tailscale 边车容器 `probe-hub-ts` 提供（userspace 模式），hub 共用它的网络。
- 采集频率提高到每秒一次后，连接数和进程数要扫 `/proc`，所以每 5 秒才重算一次。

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
| `net_rx_total` / `net_tx_total` | 网卡开机以来的累计字节数，不算 lo、docker、veth 等虚拟网卡 |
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

流量统计由服务端完成：根据 `net_rx_total` / `net_tx_total` 两次上报的差值累计。如果计数变小，服务端认为机器重启过，这次增量就按当前计数算。

## 开发与发布

```bash
make test        # go vet + go test（含 hub）
make dist        # 交叉编译 dist/probe-agent-linux-{amd64,arm64}
```

发布流程：打 tag `v*` 并推送，GitHub Actions 会编译、签名，再把二进制、`.sig` 和 `SHA256SUMS` 上传到 Release。之后新装的机器会下载新版，已经在跑的 agent 也会自动更新。
