package config

import (
	"fmt"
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
	DefaultOAABase    = "http://127.0.0.1:8080"
	DefaultOIDCIssuer = "https://suseoaa.com"
	DefaultSessionTTL = 168 * time.Hour
)

type Config struct {
	Addr        string
	DataDir     string
	Timezone    string
	UIASBase    string
	QFHYBase    string
	OAABase     string
	HTTPTimeout time.Duration
	OIDC        OIDCConfig
}

// OIDCConfig 是 OIDC 授权码登录的配置；ClientID 与 ClientSecret 都配置后才启用。
type OIDCConfig struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	RedirectURL  string
	SessionTTL   time.Duration
}

func (o OIDCConfig) Enabled() bool {
	return o.ClientID != "" && o.ClientSecret != ""
}

func Load() (Config, error) {
	cfg := Config{
		Addr:        getenv("CHECKIN_ADDR", DefaultAddr),
		DataDir:     filepath.Clean(getenv("CHECKIN_DATA_DIR", DefaultDataDir)),
		Timezone:    getenv("CHECKIN_TZ", DefaultTimezone),
		UIASBase:    strings.TrimRight(getenv("CHECKIN_UIAS_BASE", DefaultUIASBase), "/"),
		QFHYBase:    strings.TrimRight(getenv("CHECKIN_QFHY_BASE", DefaultQFHYBase), "/"),
		OAABase:     strings.TrimRight(getenv("CHECKIN_OAA_BASE", DefaultOAABase), "/"),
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
	if (cfg.OIDC.ClientID == "") != (cfg.OIDC.ClientSecret == "") {
		return Config{}, fmt.Errorf("CHECKIN_OIDC_CLIENT_ID 与 CHECKIN_OIDC_CLIENT_SECRET 需要同时配置")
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
	for name, raw := range map[string]string{"UIAS": cfg.UIASBase, "QFHY": cfg.QFHYBase, "OAA": cfg.OAABase, "OIDC": cfg.OIDC.Issuer} {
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
