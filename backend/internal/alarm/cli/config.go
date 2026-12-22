package cli

import (
	"os"

	"gopkg.in/yaml.v3"
)

// Rule Sync CLI 配置（plan/alarm_platform 3 号文档 6.1）
//
// 示例 rule-sync.yaml：
//
//	gords:
//	  api_url: "http://gords:8083"
//	  token: "${GORDS_SYNC_TOKEN}"   # 与 config.alarm.sync_token 一致
//	sync:
//	  interval: 10m
//	  timeout: 5m
//	targets:
//	  - id: prometheus-prod-01
//	    env: prod
//	    rule_dir: /etc/prometheus/rules
//	    reload_url: http://prometheus:9090/-/reload
//	    promtool: /usr/local/bin/promtool   # 可省略，取 PATH
type Config struct {
	Gords struct {
		APIURL string `yaml:"api_url"`
		Token  string `yaml:"token"`
	} `yaml:"gords"`
	Sync struct {
		Interval string `yaml:"interval"`
		Timeout  string `yaml:"timeout"`
	} `yaml:"sync"`
	Targets []Target `yaml:"targets"`
}

// Target 单个 Prometheus 发布目标
type Target struct {
	ID        string `yaml:"id"`
	Env       string `yaml:"env"`
	RuleDir   string `yaml:"rule_dir"`
	ReloadURL string `yaml:"reload_url"`
	Promtool  string `yaml:"promtool"`
	RuleFile  string `yaml:"rule_file"` // 可省略，默认 rule_dir/alarm_rules_<id>.yml
}

// LoadConfig 读取配置文件并展开默认值
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg := &Config{}
	if err := yaml.Unmarshal(raw, cfg); err != nil {
		return nil, err
	}
	if len(cfg.Targets) == 0 {
		return nil, errNoTargets
	}
	for i := range cfg.Targets {
		t := &cfg.Targets[i]
		if t.RuleFile == "" {
			t.RuleFile = t.RuleDir + "/alarm_rules_" + t.ID + ".yml"
		}
		if t.Promtool == "" {
			t.Promtool = "promtool"
		}
	}
	return cfg, nil
}

// stateFile 本地同步状态文件（记录上次成功发布的 hash，与 GoRDS applied_hash 双写）
func stateFile(t *Target) string { return t.RuleDir + "/.alarm_sync_state_" + t.ID }
