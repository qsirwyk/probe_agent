package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// 自动更新：直接查 GitHub Release，不经过 erp。
// 下载的新版本必须用下面这把公钥验签通过才替换，私钥只在 GitHub Actions secret 里，
// 所以即便上报的服务端被攻破，也推不了程序到 VPS 上。
const (
	updateRepo    = "qsirwyk/probe_agent"
	signPubKeyB64 = "H1MfPMNVU4AsckFL9YSkD4AZbn2YuxiFhXkOAynU+oE="
)

// updateNow 服务端说有新版本时触发一次检查（发版通知 → erp → 上报响应里的 latest_version）
var updateNow = make(chan struct{}, 1)

// requestUpdate 非阻塞地触发一次检查；已经有一个在排队就忽略
func requestUpdate() {
	select {
	case updateNow <- struct{}{}:
	default:
	}
}

const (
	// 兜底：发版通知万一没送到，也会在这个间隔内更新
	updateFallbackEvery = 24 * time.Hour
	// 两次检查至少间隔这么久，免得服务端反复提示时一直去 GitHub
	updateMinGap = 5 * time.Minute
)

// runUpdater 启动 1 分钟后检查一次；之后收到服务端的新版本提示就立刻检查，另外每 24 小时兜底检查一次。
// 发现新版本替换自己后退出，由 systemd 拉起新版本
func runUpdater() {
	if version == "dev" {
		log.Printf("开发版本，不自动更新")
		return
	}
	timer := time.NewTimer(time.Minute)
	var lastCheck time.Time
	for {
		select {
		case <-timer.C:
		case <-updateNow:
			if wait := updateMinGap - time.Since(lastCheck); wait > 0 {
				// 刚查过：等到间隔够了再查（期间的提示合并成这一次）
				timer.Reset(wait)
				continue
			}
			log.Printf("服务端提示有新版本，立即检查更新")
		}
		lastCheck = time.Now()
		updated, err := checkUpdate()
		if err != nil {
			log.Printf("检查更新失败：%v", err)
		}
		if updated {
			log.Printf("已更新，退出以加载新版本")
			os.Exit(0)
		}
		timer.Reset(updateFallbackEvery + time.Duration(rand.Intn(60))*time.Minute)
	}
}

func checkUpdate() (bool, error) {
	latest, err := latestTag()
	if err != nil {
		return false, err
	}
	if !newerVersion(latest, version) {
		return false, nil
	}
	log.Printf("发现新版本 %s（当前 %s），开始下载", latest, version)

	name := "probe-agent-linux-" + runtime.GOARCH
	base := fmt.Sprintf("https://github.com/%s/releases/download/%s/", updateRepo, latest)
	bin, err := download(base+name, 64<<20)
	if err != nil {
		return false, err
	}
	sig, err := download(base+name+".sig", 1024)
	if err != nil {
		return false, err
	}
	if err := verify(bin, sig); err != nil {
		return false, err
	}
	if err := replaceSelf(bin); err != nil {
		return false, err
	}
	return true, nil
}

// latestTag 读 /releases/latest 的跳转地址拿最新 tag（不走 API，没有频率限制）
func latestTag() (string, error) {
	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	res, err := client.Get(fmt.Sprintf("https://github.com/%s/releases/latest", updateRepo))
	if err != nil {
		return "", err
	}
	res.Body.Close()
	loc := res.Header.Get("Location")
	i := strings.LastIndex(loc, "/tag/")
	if i < 0 {
		return "", fmt.Errorf("没拿到最新版本（HTTP %d）", res.StatusCode)
	}
	return loc[i+5:], nil
}

func download(url string, limit int64) ([]byte, error) {
	client := &http.Client{Timeout: 5 * time.Minute}
	res, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("下载 %s 失败：HTTP %d", url, res.StatusCode)
	}
	return io.ReadAll(io.LimitReader(res.Body, limit))
}

func verify(bin, sig []byte) error {
	pub, err := base64.StdEncoding.DecodeString(signPubKeyB64)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return errors.New("内置公钥无效")
	}
	if len(sig) != ed25519.SignatureSize || !ed25519.Verify(ed25519.PublicKey(pub), bin, sig) {
		return errors.New("签名校验失败，拒绝更新")
	}
	return nil
}

// replaceSelf 在同目录写临时文件再改名覆盖（原子替换，正在运行的旧进程不受影响）
func replaceSelf(bin []byte) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	tmp := exe + ".new"
	if err := os.WriteFile(tmp, bin, 0o755); err != nil {
		return fmt.Errorf("写入新版本失败（程序目录需要可写）：%w", err)
	}
	if err := os.Rename(tmp, exe); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// newerVersion 比较 vX.Y.Z，latest 比 current 新返回 true
func newerVersion(latest, current string) bool {
	l, okL := parseVersion(latest)
	c, okC := parseVersion(current)
	if !okL || !okC {
		return false
	}
	for i := 0; i < 3; i++ {
		if l[i] != c[i] {
			return l[i] > c[i]
		}
	}
	return false
}

func parseVersion(v string) ([3]int, bool) {
	var out [3]int
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}
