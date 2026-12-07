// sign：发版时给二进制签名（ed25519），在每个文件旁边写 <文件>.sig（64 字节原始签名）。
// 私钥（32 字节 seed 的 base64）从环境变量 PROBE_SIGN_KEY 读，只放在 GitHub Actions secret 里。
//
//	PROBE_SIGN_KEY=... go run ./cmd/sign dist/probe-agent-linux-amd64 dist/probe-agent-linux-arm64
package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"os"
	"strings"
)

func main() {
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(os.Getenv("PROBE_SIGN_KEY")))
	if err != nil || len(seed) != ed25519.SeedSize {
		fmt.Fprintln(os.Stderr, "PROBE_SIGN_KEY 不是有效的 ed25519 seed（base64 的 32 字节）")
		os.Exit(1)
	}
	key := ed25519.NewKeyFromSeed(seed)
	for _, path := range os.Args[1:] {
		data, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if err := os.WriteFile(path+".sig", ed25519.Sign(key, data), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("signed", path)
	}
}
