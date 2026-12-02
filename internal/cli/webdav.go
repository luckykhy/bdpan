package cli

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"bdpan/internal/config"
	"bdpan/internal/panapi"
	"bdpan/internal/webdavsrv"
	"bdpan/internal/webdavsrv/webdav"
)

type webdavCreds struct {
	User string `json:"user"`
	Pass string `json:"pass"`
}

// credsPath 返回 WebDAV 凭据路径: $BDPAN_HOME/webdav.json 或 ~/.bdpan/webdav.json
func credsPath() (string, error) {
	base, err := config.Home()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "webdav.json"), nil
}

// loadOrCreateCreds 读取(或首次生成)WebDAV 用户名/密码。
func loadOrCreateCreds(user, pass string) (*webdavCreds, error) {
	p, err := credsPath()
	if err != nil {
		return nil, err
	}
	var c webdavCreds
	if data, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(data, &c)
	}
	if user != "" {
		c.User = user
	}
	if pass != "" {
		c.Pass = pass
	}
	if c.User == "" {
		c.User = "admin"
	}
	if c.Pass == "" {
		b := make([]byte, 10)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		c.Pass = hex.EncodeToString(b)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return nil, err
	}
	data, _ := json.MarshalIndent(&c, "", "  ")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		return nil, err
	}
	return &c, nil
}

func cmdWebdav(args []string) error {
	fs := flag.NewFlagSet("webdav", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:5245", "监听地址(建议保持 127.0.0.1)")
	user := fs.String("user", "", "Basic Auth 用户名(默认 admin)")
	pass := fs.String("pass", "", "Basic Auth 密码(默认首次随机生成并保存)")
	root := fs.String("root", "/", "映射的网盘目录,默认整个网盘")
	ttl := fs.Duration("cache-ttl", 30*time.Second, "目录缓存 TTL")
	tmp := fs.String("tmp", "", "上传临时缓冲目录(默认 $BDPAN_HOME/tmp 或 ~/.bdpan/tmp)")
	uploadThreads := fs.Int("upload-threads", 6, "PUT 收尾上传的分片并发数")
	prefix := fs.String("prefix", "", `虚拟挂载前缀(如 /网盘,支持 URL 编码形式),`+
		"映射 http://host<prefix> 后 Explorer 盘符标签会显示该名称")
	mounts := fs.String("mounts", "", "逗号分隔的后端名(如 baidu,gitee)或 all;留空=单百度无前缀(向后兼容)")
	fs.Parse(args)

	creds, err := loadOrCreateCreds(*user, *pass)
	if err != nil {
		return err
	}
	if *tmp == "" {
		base, _ := config.Home()
		*tmp = filepath.Join(base, "tmp")
	}

	// --mounts 为空 → 单百度、无前缀,与现有 RaiDrive 配置逐字节兼容;
	// 非空 → 多后端路由层(RouterFS),各家挂在虚拟根 /baidu/ /gitee/ 之下。
	var davFS webdav.FileSystem
	var stopFns []func()
	defer func() {
		for _, s := range stopFns {
			s()
		}
	}()

	if strings.TrimSpace(*mounts) == "" {
		c, err := client()
		if err != nil {
			return err
		}
		baidu := webdavsrv.NewBaiduBackend(c)
		baidu.SetUploadThreads(*uploadThreads)
		dav, err := webdavsrv.NewDavFS(baidu, *root, *ttl, *tmp)
		if err != nil {
			return err
		}
		stopFns = append(stopFns, dav.StartWatchdog(), startCredentialRefresher(c))
		davFS = dav
	} else {
		names, err := parseMounts(*mounts)
		if err != nil {
			return err
		}
		m := map[string]webdav.FileSystem{}
		for _, name := range names {
			dav, stops, err := buildMount(name, *ttl, *tmp, *uploadThreads)
			if err != nil {
				return err
			}
			m[name] = dav
			stopFns = append(stopFns, stops...)
		}
		davFS = webdavsrv.NewRouterFS(m, names)
	}

	handler := &webdav.Handler{
		FileSystem: davFS,
		LockSystem: webdav.NewMemLS(),
		Logger: func(r *http.Request, err error) {
			if err != nil {
				fmt.Fprintf(os.Stderr, "[webdav] %s %s -> %v\n", r.Method, r.URL.Path, err)
			}
		},
	}
	auth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, p, ok := r.BasicAuth()
			if !ok || subtle.ConstantTimeCompare([]byte(u), []byte(creds.User)) != 1 ||
				subtle.ConstantTimeCompare([]byte(p), []byte(creds.Pass)) != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="bdpan"`)
				http.Error(w, "401 unauthorized", http.StatusUnauthorized)
				return
			}
			if r.Method == "PUT" {
				fmt.Fprintf(os.Stderr, "[debug] PUT %s ContentLength=%d TransferEncoding=%v Headers=%v\n",
					r.URL.Path, r.ContentLength, r.TransferEncoding, r.Header)
			}
			next.ServeHTTP(w, r)
		})
	}

	// 虚拟前缀: 让盘符标签显示为该名称(如 /网盘)。
	// 同时接受原始与 URL 编码形式(autostart 脚本里只能用 ASCII 编码形式)。
	var rootHandler http.Handler = handler
	rawPrefix := strings.TrimSuffix(*prefix, "/")
	if rawPrefix != "" && !strings.HasPrefix(rawPrefix, "/") {
		rawPrefix = "/" + rawPrefix
	}
	if rawPrefix != "" {
		rawPrefixAlt := ""
		if dec, err := url.PathUnescape(rawPrefix); err == nil && dec != rawPrefix {
			rawPrefixAlt = dec
		}
		rootHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw := r.URL.EscapedPath()
			if raw == rawPrefix || raw == rawPrefixAlt {
				http.Redirect(w, r, rawPrefix+"/", http.StatusMovedPermanently)
				return
			}
			rest := ""
			if strings.HasPrefix(raw, rawPrefix+"/") {
				rest = raw[len(rawPrefix):]
			} else if rawPrefixAlt != "" && strings.HasPrefix(raw, rawPrefixAlt+"/") {
				rest = raw[len(rawPrefixAlt):]
			} else {
				http.NotFound(w, r)
				return
			}
			dec, err := url.PathUnescape(rest)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			u2 := *r.URL
			u2.Path = dec
			u2.RawPath = ""
			r.URL = &u2
			handler.ServeHTTP(w, r)
		})
	}

	srv := &http.Server{Addr: *addr, Handler: auth(rootHandler), ReadHeaderTimeout: 30 * time.Second}
	rootName := *root
	if !strings.HasSuffix(rootName, "/") {
		rootName += "/"
	}
	fmt.Printf("bdpan WebDAV 服务已启动: http://%s\n", *addr)
	fmt.Printf("  网盘目录: %s\n", rootName)
	fmt.Printf("  账号: %s\n", creds.User)
	fmt.Printf("  密码: %s\n", creds.Pass)
	if rawPrefix != "" {
		fmt.Printf("  虚拟前缀: %s (挂载 http://%s%s 后盘符显示该名称)\n", rawPrefix, *addr, rawPrefix)
	}
	fmt.Println("按 Ctrl+C 停止。")
	return srv.ListenAndServe()
}

// startCredentialRefresher 每小时从磁盘重读凭据并热更新运行中的客户端。
// Cookie 过期无法程序化续期(需 bdpan login 重新导入),
// 但 OAuth token 会在此自动续期(refresh_token 长效)。
func startCredentialRefresher(c *panapi.Client) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			cfg, err := config.Load()
			if err != nil {
				continue
			}
			changed := false
			if cfg.BDUSS != c.BDUSS {
				c.BDUSS = cfg.BDUSS
				changed = true
			}
			if cfg.STOKEN != c.STOKEN {
				c.STOKEN = cfg.STOKEN
				changed = true
			}
			if cfg.OAuthEnabled() {
				maybeRefreshToken(cfg)
				if cfg.AccessToken != c.AccessToken {
					c.AccessToken = cfg.AccessToken
					changed = true
				}
			}
			if changed {
				fmt.Fprintf(os.Stderr, "[info] 凭据已热更新(token/cookie 变动自动生效)\n")
			}
		}
	}()
	return cancel
}

var _ = panapi.AppID
