package main

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config 来自 /etc/probe-agent.yaml，命令行参数可覆盖
type Config struct {
	Server   string `yaml:"server"`
	Key      string `yaml:"key"`
	Interval int    `yaml:"interval"`
	// 自动更新（默认开）：从 GitHub Release 下载并验签后替换自己
	AutoUpdate *bool `yaml:"auto_update"`
	// 计入流量的网卡，如 [eth0]；不填自动选物理网卡
	NetIfaces []string `yaml:"net_ifaces"`
}

func (c Config) autoUpdate() bool {
	return c.AutoUpdate == nil || *c.AutoUpdate
}

func loadConfig(path string) (Config, error) {
	cfg := Config{Interval: 5}
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return cfg, fmt.Errorf("读取配置 %s 失败: %w", path, err)
		}
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return cfg, fmt.Errorf("解析配置 %s 失败: %w", path, err)
		}
	}
	return cfg, nil
}

func (c *Config) validate() error {
	c.Server = strings.TrimRight(strings.TrimSpace(c.Server), "/")
	c.Key = strings.TrimSpace(c.Key)
	if c.Server == "" {
		return fmt.Errorf("没有配置 server")
	}
	if c.Key == "" {
		return fmt.Errorf("没有配置 key")
	}
	if c.Interval < 1 {
		c.Interval = 5
	}
	return nil
}
