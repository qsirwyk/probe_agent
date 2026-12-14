package main

import (
	"bufio"
	"context"
	"log"
	"net"
	"os"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
	psnet "github.com/shirou/gopsutil/v4/net"
)

// Sample 一次上报的动态数据
type Sample struct {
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
	Static     *StaticInfo          `json:"static,omitempty"`
}

// StaticInfo 不常变化的信息，启动时和每 10 分钟带一次
type StaticInfo struct {
	Hostname       string `json:"hostname"`
	OS             string `json:"os"`
	Platform       string `json:"platform"`
	Kernel         string `json:"kernel"`
	Arch           string `json:"arch"`
	Virtualization string `json:"virtualization"`
	CPUModel       string `json:"cpu_model"`
	CPUCores       int    `json:"cpu_cores"`
	MemTotal       uint64 `json:"mem_total"`
	SwapTotal      uint64 `json:"swap_total"`
	DiskTotal      uint64 `json:"disk_total"`
	IPv4           string `json:"ipv4"`
	IPv6           string `json:"ipv6"`
	BootTime       uint64 `json:"boot_time"`
	AgentVersion   string `json:"agent_version"`
}

// Collector 采集器：网速按两次采集的计数差算
type Collector struct {
	// 计入流量的网卡；空时自动选（见 trafficIfaces）
	Ifaces []string
	// 自动选出的网卡，打印一次日志用
	pickedIfaces string

	lastRx, lastTx uint64
	lastNetAt      time.Time
	// 连接数和进程数要扫 /proc，每秒采样时 5 秒才重算一次
	tcp, udp, procs int
	countedAt       time.Time
}

// 不计入流量的虚拟网卡
var skipIfacePrefixes = []string{"lo", "docker", "veth", "br-", "virbr", "vnet", "cni", "flannel", "kube", "cali", "tap", "dummy"}

func skipIface(name string) bool {
	for _, p := range skipIfacePrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// 不计入磁盘容量的文件系统
var skipFsTypes = map[string]bool{
	"tmpfs": true, "devtmpfs": true, "overlay": true, "squashfs": true, "iso9660": true,
	"nfs": true, "nfs4": true, "cifs": true, "fuse.sshfs": true, "autofs": true, "ramfs": true,
}

func (c *Collector) Collect(ctx context.Context) Sample {
	s := Sample{}

	// 两次调用之间的 CPU 使用率（第一次为启动以来）
	if p, err := cpu.PercentWithContext(ctx, 0, false); err == nil && len(p) > 0 {
		s.CPU = p[0]
	}
	if l, err := load.AvgWithContext(ctx); err == nil {
		s.Load = []float64{l.Load1, l.Load5, l.Load15}
	}
	if v, err := mem.VirtualMemoryWithContext(ctx); err == nil {
		s.MemTotal = v.Total
		// 已用 = 总量 - 可用（不把缓存算作已用）
		s.MemUsed = v.Total - v.Available
	}
	if sw, err := mem.SwapMemoryWithContext(ctx); err == nil {
		s.SwapTotal, s.SwapUsed = sw.Total, sw.Used
	}
	s.DiskTotal, s.DiskUsed = diskUsage(ctx)

	if counters, err := psnet.IOCountersWithContext(ctx, true); err == nil {
		names := make([]string, 0, len(counters))
		for _, n := range counters {
			names = append(names, n.Name)
		}
		use := c.trafficIfaces(names)
		for _, n := range counters {
			if !use[n.Name] {
				continue
			}
			s.NetRxTotal += n.BytesRecv
			s.NetTxTotal += n.BytesSent
		}
		now := time.Now()
		if !c.lastNetAt.IsZero() && s.NetRxTotal >= c.lastRx && s.NetTxTotal >= c.lastTx {
			sec := now.Sub(c.lastNetAt).Seconds()
			if sec > 0 {
				s.NetIn = uint64(float64(s.NetRxTotal-c.lastRx) / sec)
				s.NetOut = uint64(float64(s.NetTxTotal-c.lastTx) / sec)
			}
		}
		c.lastRx, c.lastTx, c.lastNetAt = s.NetRxTotal, s.NetTxTotal, now
	}

	if time.Since(c.countedAt) >= 5*time.Second {
		c.tcp = countProcNet("tcp", "tcp6")
		c.udp = countProcNet("udp", "udp6")
		c.procs = countProcesses()
		c.countedAt = time.Now()
	}
	s.TCP, s.UDP, s.Processes = c.tcp, c.udp, c.procs
	if up, err := host.UptimeWithContext(ctx); err == nil {
		s.Uptime = up
	}
	return s
}

// trafficIfaces 计入流量的网卡，口径和 vnstat 只看公网网卡一致：
//  1. 配置了 net_ifaces 就只用这些
//  2. 否则用物理网卡（/sys/class/net/<名>/device 存在）。tailscale0、wg0、tun0 这类隧道网卡
//     的流量已经以加密包的形式算在物理网卡上，再加会重复计；而且隧道程序重启时网卡重建、
//     计数归零，会让累计值往回掉
//  3. 没有物理网卡（OpenVZ 的 venet0 等）时用默认路由所在的网卡
//  4. 再不行退回老规则：排除虚拟网卡前缀
func (c *Collector) trafficIfaces(names []string) map[string]bool {
	use := map[string]bool{}
	if len(c.Ifaces) > 0 {
		for _, n := range c.Ifaces {
			use[n] = true
		}
		return use
	}
	for _, n := range names {
		if n != "lo" && isPhysicalIface(n) {
			use[n] = true
		}
	}
	if len(use) == 0 {
		for _, n := range defaultRouteIfaces() {
			use[n] = true
		}
	}
	if len(use) == 0 {
		for _, n := range names {
			if !skipIface(n) && !isTunnelIface(n) {
				use[n] = true
			}
		}
	}
	picked := make([]string, 0, len(use))
	for n := range use {
		picked = append(picked, n)
	}
	sort.Strings(picked)
	if key := strings.Join(picked, ","); key != c.pickedIfaces {
		log.Printf("流量统计网卡：%s", key)
		c.pickedIfaces = key
	}
	return use
}

var sysClassNet = "/sys/class/net"

func isPhysicalIface(name string) bool {
	_, err := os.Stat(sysClassNet + "/" + name + "/device")
	return err == nil
}

// 隧道网卡：流量已经算在承载它的物理网卡上
var tunnelIfacePrefixes = []string{"tailscale", "wg", "tun", "zt", "ipsec", "gre", "sit", "ip6tnl", "utun", "nebula", "warp"}

func isTunnelIface(name string) bool {
	for _, p := range tunnelIfacePrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

var procNetRoute = "/proc/net/route"

// /proc/net/route 里目标为 00000000 的路由所在网卡
func defaultRouteIfaces() []string {
	fh, err := os.Open(procNetRoute)
	if err != nil {
		return nil
	}
	defer fh.Close()
	var out []string
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) > 2 && f[1] == "00000000" && !isTunnelIface(f[0]) && !skipIface(f[0]) {
			out = append(out, f[0])
		}
	}
	return out
}

func diskUsage(ctx context.Context) (total, used uint64) {
	parts, err := disk.PartitionsWithContext(ctx, false)
	if err != nil {
		return
	}
	seen := map[string]bool{}
	for _, p := range parts {
		if skipFsTypes[p.Fstype] || seen[p.Device] {
			continue
		}
		seen[p.Device] = true
		if u, err := disk.UsageWithContext(ctx, p.Mountpoint); err == nil {
			total += u.Total
			used += u.Used
		}
	}
	// 根分区是 overlay 等被跳过的类型时（如容器里），退回统计 /
	if total == 0 {
		if u, err := disk.UsageWithContext(ctx, "/"); err == nil {
			total, used = u.Total, u.Used
		}
	}
	return
}

// /proc/net/tcp 等文件的行数（减去表头）即连接数
func countProcNet(files ...string) int {
	n := 0
	for _, f := range files {
		fh, err := os.Open("/proc/net/" + f)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(fh)
		first := true
		for sc.Scan() {
			if first {
				first = false
				continue
			}
			n++
		}
		fh.Close()
	}
	return n
}

func countProcesses() int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if e.IsDir() && e.Name()[0] >= '0' && e.Name()[0] <= '9' {
			n++
		}
	}
	return n
}

func collectStatic(ctx context.Context, s Sample) *StaticInfo {
	info := &StaticInfo{
		Arch:         runtime.GOARCH,
		MemTotal:     s.MemTotal,
		SwapTotal:    s.SwapTotal,
		DiskTotal:    s.DiskTotal,
		AgentVersion: version,
	}
	if h, err := host.InfoWithContext(ctx); err == nil {
		info.Hostname = h.Hostname
		info.OS = strings.TrimSpace(h.Platform + " " + h.PlatformVersion)
		info.Platform = h.OS
		info.Kernel = h.KernelVersion
		info.Virtualization = h.VirtualizationSystem
		info.BootTime = h.BootTime
	}
	if cs, err := cpu.InfoWithContext(ctx); err == nil && len(cs) > 0 {
		info.CPUModel = strings.TrimSpace(cs[0].ModelName)
	}
	if n, err := cpu.CountsWithContext(ctx, true); err == nil {
		info.CPUCores = n
	}
	info.IPv4, info.IPv6 = publicIPs()
	return info
}

// 运营商级 NAT（100.64/10）和基准测试网段（198.18/15）不算公网地址
var reservedNets = func() []*net.IPNet {
	var nets []*net.IPNet
	for _, cidr := range []string{"100.64.0.0/10", "198.18.0.0/15"} {
		_, n, _ := net.ParseCIDR(cidr)
		nets = append(nets, n)
	}
	return nets
}()

func isReserved(ip net.IP) bool {
	for _, n := range reservedNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// 网卡上的公网地址（VPS 通常直接绑在网卡上；NAT 机器取不到就留空）
func publicIPs() (v4, v6 string) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || skipIface(iface.Name) {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipnet.IP
			if !ip.IsGlobalUnicast() || ip.IsPrivate() || isReserved(ip) {
				continue
			}
			if ip.To4() != nil {
				if v4 == "" {
					v4 = ip.String()
				}
			} else if v6 == "" {
				v6 = ip.String()
			}
		}
	}
	return
}
