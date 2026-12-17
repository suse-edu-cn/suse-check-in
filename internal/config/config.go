package config

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultAddr       = ":8099"
	DefaultDataDir    = "data"
	DefaultTimezone   = "Asia/Shanghai"
	DefaultUIASBase   = "https://uias.suse.edu.cn"
	DefaultQFHYBase   = "https://qfhy.suse.edu.cn"
	DefaultOIDCIssuer = "https://suseoaa.com"
	DefaultSessionTTL = 168 * time.Hour
)

type Config struct {
	Addr        string
	DataDir     string
	Timezone    string
	UIASBase    string
	QFHYBase    string
	HTTPTimeout time.Duration
	OIDC        OIDCConfig
}

// OIDCConfig 是 OIDC 授权码登录的配置，OIDC 是唯一的登录方式，ClientID 与 ClientSecret 必填。
type OIDCConfig struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	RedirectURL  string
	SessionTTL   time.Duration
}

func Load() (Config, error) {
	if err := loadEnvFile(); err != nil {
		return Config{}, err
	}
	cfg := Config{
		Addr:        getenv("CHECKIN_ADDR", DefaultAddr),
		DataDir:     filepath.Clean(getenv("CHECKIN_DATA_DIR", DefaultDataDir)),
		Timezone:    getenv("CHECKIN_TZ", DefaultTimezone),
		UIASBase:    strings.TrimRight(getenv("CHECKIN_UIAS_BASE", DefaultUIASBase), "/"),
		QFHYBase:    strings.TrimRight(getenv("CHECKIN_QFHY_BASE", DefaultQFHYBase), "/"),
		HTTPTimeout: 25 * time.Second,
	}
	if raw := strings.TrimSpace(os.Getenv("CHECKIN_TIMEOUT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("CHECKIN_TIMEOUT 不是合法时长: %w", err)
		}
		if d < time.Second || d > 2*time.Minute {
			return Config{}, fmt.Errorf("CHECKIN_TIMEOUT 需在 1s 到 2m 之间")
		}
		cfg.HTTPTimeout = d
	}
	sessionTTL := DefaultSessionTTL
	if raw := strings.TrimSpace(os.Getenv("CHECKIN_SESSION_TTL")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("CHECKIN_SESSION_TTL 不是合法时长: %w", err)
		}
		if d < time.Hour || d > 30*24*time.Hour {
			return Config{}, fmt.Errorf("CHECKIN_SESSION_TTL 需在 1h 到 720h 之间")
		}
		sessionTTL = d
	}
	cfg.OIDC = OIDCConfig{
		Issuer:       strings.TrimRight(getenv("CHECKIN_OIDC_ISSUER", DefaultOIDCIssuer), "/"),
		ClientID:     strings.TrimSpace(os.Getenv("CHECKIN_OIDC_CLIENT_ID")),
		ClientSecret: os.Getenv("CHECKIN_OIDC_CLIENT_SECRET"),
		RedirectURL:  strings.TrimSpace(os.Getenv("CHECKIN_OIDC_REDIRECT_URL")),
		SessionTTL:   sessionTTL,
	}
	if cfg.OIDC.ClientID == "" || cfg.OIDC.ClientSecret == "" {
		return Config{}, fmt.Errorf("需要配置 CHECKIN_OIDC_CLIENT_ID 与 CHECKIN_OIDC_CLIENT_SECRET（OIDC 授权码登录是唯一登录方式）")
	}
	if strings.TrimSpace(cfg.Addr) == "" {
		return Config{}, fmt.Errorf("监听地址不能为空")
	}
	if cfg.DataDir == "" || cfg.DataDir == "." {
		return Config{}, fmt.Errorf("数据目录不能为空")
	}
	if _, err := time.LoadLocation(cfg.Timezone); err != nil {
		return Config{}, fmt.Errorf("时区 %q 无效: %w", cfg.Timezone, err)
	}
	for name, raw := range map[string]string{"UIAS": cfg.UIASBase, "QFHY": cfg.QFHYBase, "OIDC": cfg.OIDC.Issuer} {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return Config{}, fmt.Errorf("%s 地址无效: %q", name, raw)
		}
	}
	if cfg.OIDC.RedirectURL != "" {
		u, err := url.Parse(cfg.OIDC.RedirectURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Fragment != "" {
			return Config{}, fmt.Errorf("CHECKIN_OIDC_REDIRECT_URL 无效: %q", cfg.OIDC.RedirectURL)
		}
	}
	return cfg, nil
}

func getenv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// loadEnvFile 自动读取 checkin.env（先当前目录，再二进制所在目录），
// 让直接运行 ./checkin 时也能拿到配置；已存在的环境变量优先，不会被文件覆盖。
func loadEnvFile() error {
	for _, path := range envFileCandidates() {
		f, err := os.Open(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("读取 %s: %w", path, err)
		}
		err = applyEnvFile(f)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("解析 %s: %w", path, err)
		}
		return nil
	}
	return nil
}

func envFileCandidates() []string {
	paths := []string{"checkin.env"}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidate := filepath.Join(dir, "checkin.env")
		if candidate != "checkin.env" {
			paths = append(paths, candidate)
		}
	}
	return paths
}

func applyEnvFile(r io.Reader) error {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "export "); ok {
			line = strings.TrimSpace(rest)
		}
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			return fmt.Errorf("无效行: %q", line)
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 {
			if (value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'') {
				value = value[1 : len(value)-1]
			}
		}
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, value)
		}
	}
	return scanner.Err()
}
