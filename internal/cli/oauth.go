package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"time"

	"bdpan/internal/config"
	"bdpan/internal/panapi"
)

type oauthTokenResp struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
}

// cmdOAuth 实现 `bdpan oauth`: 本地回调服务捕获授权码 → 换取 token → 保存。
// 需要先在开放平台"安全设置"里登记回调地址 http://localhost:<port>/
func cmdOAuth(args []string) error {
	fs := flag.NewFlagSet("oauth", flag.ExitOnError)
	appKey := fs.String("appkey", "", "开放平台 AppKey")
	appSecret := fs.String("secret", "", "开放平台 SecretKey")
	port := fs.Int("port", 5249, "本地回调端口")
	root := fs.String("root", "", "OAuth 沙箱根目录(默认 /apps/<应用名>,留空自动探测)")
	fs.Parse(args)

	if *appKey == "" || *appSecret == "" {
		return fmt.Errorf("用法: bdpan oauth --appkey <AppKey> --secret <SecretKey>\n" +
			"并先在开放平台控制台\"安全设置\"添加回调地址: http://localhost:" + fmt.Sprint(*port) + "/")
	}

	codeCh := make(chan string, 1)
	srv := &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", *port)}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("code") == "" {
			http.Error(w, "缺少 code 参数: "+r.URL.RawQuery, http.StatusBadRequest)
			return
		}
		fmt.Fprintln(w, "授权成功!请回到终端,本页面可以关闭。")
		codeCh <- r.URL.Query().Get("code")
	})
	srv.Handler = mux

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		return fmt.Errorf("本地端口 %d 监听失败: %w", *port, err)
	}
	go srv.Serve(ln)
	defer srv.Shutdown(context.Background())

	authURL := fmt.Sprintf(
		"https://openapi.baidu.com/oauth/2.0/authorize?client_id=%s&response_type=code&redirect_uri=%s&scope=basic,netdisk&display=page",
		url.QueryEscape(*appKey),
		url.QueryEscape(fmt.Sprintf("http://localhost:%d/", *port)),
	)
	fmt.Println("请在浏览器中完成百度账号授权(已自动打开,若未打开请手动访问):")
	fmt.Println(authURL)
	if err := exec.Command("rundll32", "url.dll,FileProtocolHandler", authURL).Start(); err != nil {
		fmt.Fprintln(os.Stderr, "[warn] 自动打开浏览器失败,请手动访问上面的链接")
	}

	var code string
	select {
	case code = <-codeCh:
	case <-time.After(5 * time.Minute):
		return fmt.Errorf("等待授权超时(5 分钟)")
	}

	// 换取 token
	tok, err := exchangeCode(*appKey, *appSecret, code, fmt.Sprintf("http://localhost:%d/", *port))
	if err != nil {
		return err
	}

	cfg, err := config.Load()
	if err != nil {
		if err != config.ErrNotLogin {
			return err
		}
		cfg = &config.Config{}
	}
	cfg.AccessToken = tok.AccessToken
	cfg.RefreshToken = tok.RefreshToken
	cfg.TokenExpiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	cfg.AppKey = *appKey
	cfg.AppSecret = *appSecret
	if *root != "" {
		cfg.OAuthRoot = *root
	}
	if err := config.Save(cfg); err != nil {
		return err
	}

	// 用 token 验证身份
	c := panapi.NewClient(cfg.BDUSS, cfg.STOKEN)
	c.AccessToken = cfg.AccessToken
	info, err := c.UserInfo()
	if err != nil {
		return fmt.Errorf("token 已保存但验证失败: %w", err)
	}
	rootTip := cfg.OAuthRoot
	if rootTip == "" {
		rootTip = "(未设置,通常是 /apps/<应用名>)"
	}
	fmt.Printf("OAuth 登录成功: %s\n", info.BaiduName)
	fmt.Printf("access_token 将于 %s 过期(refresh_token 可自动续期)\n",
		time.Unix(cfg.TokenExpiresAt, 0).Format("2006-01-02 15:04"))
	fmt.Printf("沙箱根目录: %s(WebDAV 挂载请加 --root %s)\n", rootTip, rootTip)
	return nil
}

func exchangeCode(appKey, appSecret, code, redirectURI string) (*oauthTokenResp, error) {
	v := url.Values{
		"grant_type":    []string{"authorization_code"},
		"code":          []string{code},
		"client_id":     []string{appKey},
		"client_secret": []string{appSecret},
		"redirect_uri":  []string{redirectURI},
	}
	resp, err := http.PostForm("https://openapi.baidu.com/oauth/2.0/token", v)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var tok oauthTokenResp
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
		return nil, err
	}
	if tok.Error != "" {
		return nil, fmt.Errorf("授权失败: %s (%s)", tok.Error, tok.ErrorDesc)
	}
	if tok.AccessToken == "" {
		return nil, fmt.Errorf("未获取到 access_token")
	}
	return &tok, nil
}

// refreshOAuthToken 用 refresh_token 换新 access_token。
func refreshOAuthToken(appKey, appSecret, refreshToken string) (*oauthTokenResp, error) {
	v := url.Values{
		"grant_type":    []string{"refresh_token"},
		"refresh_token": []string{refreshToken},
		"client_id":     []string{appKey},
		"client_secret": []string{appSecret},
	}
	resp, err := http.PostForm("https://openapi.baidu.com/oauth/2.0/token", v)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var tok oauthTokenResp
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
		return nil, err
	}
	if tok.Error != "" {
		return nil, fmt.Errorf("刷新 token 失败: %s (%s)", tok.Error, tok.ErrorDesc)
	}
	return &tok, nil
}

// maybeRefreshToken 在凭据即将过期时自动刷新并保存。
func maybeRefreshToken(cfg *config.Config) {
	if !cfg.OAuthEnabled() || cfg.RefreshToken == "" || cfg.AppKey == "" || cfg.AppSecret == "" {
		return
	}
	if time.Now().Unix() < cfg.TokenExpiresAt-5*60 {
		return // 未到期
	}
	tok, err := refreshOAuthToken(cfg.AppKey, cfg.AppSecret, cfg.RefreshToken)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[warn] 自动刷新 token 失败(将继续尝试旧 token): %v\n", err)
		return
	}
	cfg.AccessToken = tok.AccessToken
	if tok.RefreshToken != "" {
		cfg.RefreshToken = tok.RefreshToken
	}
	cfg.TokenExpiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	if err := config.Save(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "[warn] 刷新后的 token 保存失败: %v\n", err)
	} else {
		fmt.Println("[info] OAuth token 已自动续期")
	}
}
