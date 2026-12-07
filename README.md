# probe-agent

心枢 ERP「工具系统 - VPS 探针」的 agent。它是一个 Go 单二进制，装在 VPS 上，定时把本机状态 POST 到 erp_be。

- 只往外发请求，不监听任何端口，也不执行服务端下发的命令。
- 运行身份是无登录的系统用户 `probe-agent`，采集只需要读 `/proc`，不用 root。

## 安装

1. 在 ERP 的「工具系统 → VPS 探针」里添加服务器，页面会给出一条一键安装命令：

   ```bash
   curl -fsSL https://api.vxnote.com/api/probe/install.sh | sudo bash -s -- prb_xxxxxxxx
   ```

   脚本做的事：
   - 用 key 从 erp_be 下载对应架构的二进制，放到 `/usr/local/bin/probe-agent`
   - 写配置文件 `/etc/probe-agent.yaml`
   - 注册 systemd 服务 `probe-agent`

2. 升级：重新执行同一条命令。
3. 卸载：把 key 换成 `uninstall`。

## 常用命令

```bash
probe-agent -once                  # 采集一次并打印 JSON，不上报
probe-agent -v                     # 显示版本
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
| `pings` | `{目标id: 毫秒}`，-1 表示连不上；每 30 秒测一轮，测完后的下一次上报才带 |
| `static` | 静态信息（主机名、系统、内核、CPU 型号、公网 IP 等）。启动后、每 10 分钟、以及服务端要求时才带 |

响应格式是 `{"errcode":0,"data":{"interval":5,"need_static":false,"ping_targets":[{"id":1,"host":"x","port":80}]}}`。

流量统计由服务端完成：根据 `net_rx_total` / `net_tx_total` 两次上报的差值累计。如果计数变小，服务端认为机器重启过，这次增量就按当前计数算。

## 开发与发布

```bash
make test        # go vet + go test
make dist        # 交叉编译 dist/probe-agent-linux-{amd64,arm64}
```

发布流程：

1. 打 tag `v*` 并推送，GitHub Actions 会自动编译，并把产物上传到 Release。
2. 本仓库是私有的，VPS 不能匿名下载 Release，所以二进制由 erp_be 转发。发版后要把产物放到生产机的 `storage/app/probe_agent/`：

   ```bash
   gh release download vX.Y.Z -p 'probe-agent-linux-*' -D dist
   scp dist/probe-agent-linux-* vmrack:<erp_be>/storage/app/probe_agent/
   ```

   也可以直接 `make dist`，把本地编译的产物 scp 上去。
