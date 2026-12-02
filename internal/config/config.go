// Package config 管理 bdpan 的登录凭据存储。
package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// ErrNotLogin 表示尚未登录(找不到凭据文件)。
var ErrNotLogin = errors.New("尚未登录: 请先执行 bdpan login")

// Config 保存登录凭据,只存放在本机用户目录下。
type Config struct {
	BDUSS  string `json:"BDUSS,omitempty"`
	STOKEN string `json:"STOKEN,omitempty"`

	// OAuth(百度网盘开放平台应用)
	AccessToken    string `json:"access_token,omitempty"`
	RefreshToken   string `json:"refresh_token,omitempty"`
	TokenExpiresAt int64  `json:"token_expires_at,omitempty"` // unix 秒
	AppKey         string `json:"app_key,omitempty"`
	AppSecret      string `json:"app_secret,omitempty"`
	OAuthRoot      string `json:"oauth_root,omitempty"` // 通常为 /apps/<应用名>
}

// OAuthEnabled 返回是否配置了 OAuth。
func (c *Config) OAuthEnabled() bool { return c.AccessToken != "" }

// Path 返回凭据文件路径: $BDPAN_HOME/config.json 或 ~/.bdpan/config.json
func Path() (string, error) {
	home, err := Home()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "config.json"), nil
}

// Home 返回 bdpan 数据目录: 环境变量 BDPAN_HOME 优先(供 SYSTEM 服务使用),
// 否则 ~/.bdpan。
func Home() (string, error) {
	if e := os.Getenv("BDPAN_HOME"); e != "" {
		return e, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".bdpan"), nil
}

// Load 读取凭据;文件不存在时返回 ErrNotLogin。
func Load() (*Config, error) {
	p, err := Path()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotLogin
		}
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, err
	}
	if c.BDUSS == "" && c.AccessToken == "" {
		return nil, ErrNotLogin
	}
	return &c, nil
}

// Save 写入凭据(0600 权限)。
func Save(c *Config) error {
	p, err := Path()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, data, 0o600)
}
