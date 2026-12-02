// Package cli 实现 bdpan 的命令行子命令。
package cli

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"bdpan/internal/config"
	"bdpan/internal/panapi"
)

// Main 是 CLI 入口,返回退出码。
func Main(args []string) int {
	if len(args) < 1 {
		usage()
		return 2
	}
	cmd, rest := args[0], args[1:]
	var err error
	switch cmd {
	case "help", "-h", "--help":
		usage()
		return 0
	case "login":
		err = cmdLogin(rest)
	case "oauth":
		err = cmdOAuth(rest)
	case "whoami":
		err = cmdWhoami(rest)
	case "ls":
		err = cmdLs(rest)
	case "mkdir":
		err = cmdMkdir(rest)
	case "rm":
		err = cmdRm(rest)
	case "mv":
		err = cmdMv(rest)
	case "upload":
		err = cmdUpload(rest)
	case "download":
		err = cmdDownload(rest)
	case "webdav":
		err = cmdWebdav(rest)
	case "dldebug":
		err = cmdDlDebug(rest)
	default:
		fmt.Fprintf(os.Stderr, "未知命令: %s\n\n", cmd)
		usage()
		return 2
	}
	if err != nil {
		if err == config.ErrNotLogin {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		fmt.Fprintln(os.Stderr, "错误:", err)
		return 1
	}
	return 0
}

func usage() {
	fmt.Print(`bdpan - 百度网盘命令行工具

用法: bdpan <命令> [参数]

命令:
  login      登录并保存凭据 (--bduss X [--stoken Y] 或交互输入)
  oauth      开放平台 OAuth 登录 (--appkey K --secret S,长效 token 自动续期)
  whoami     显示当前账号与容量
  ls [路径]          列出网盘目录
  mkdir <路径>       创建目录
  rm <路径>...       删除文件或目录
  mv <源> <目标>     移动/重命名
  upload [参数] <本地文件> [远端路径]
             上传(自动秒传+分片续传),参数: --overwrite
  download [参数] <远端路径> [本地路径]
             下载(支持断点续传),参数: -o 输出路径
  webdav     启动本地 WebDAV 服务(供 RaiDrive 挂载盘符)
             参数: --addr 127.0.0.1:5245 --user --pass --root / --cache-ttl 30s

凭据保存在 ~/.bdpan/config.json,仅存放于本机。
`)
}

func client() (*panapi.Client, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	maybeRefreshToken(cfg)
	c := panapi.NewClient(cfg.BDUSS, cfg.STOKEN)
	c.AccessToken = cfg.AccessToken
	return c, nil
}

func cmdLogin(args []string) error {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	bduss := fs.String("bduss", "", "BDUSS 值")
	stoken := fs.String("stoken", "", "STOKEN 值")
	fs.Parse(args)

	cfg := &config.Config{}
	if *bduss != "" {
		cfg.BDUSS = *bduss
		cfg.STOKEN = *stoken
	} else {
		fmt.Println("请粘贴 BDUSS(登录 pan.baidu.com 后可在浏览器 Cookie 中找到):")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return err
		}
		cfg.BDUSS = strings.TrimSpace(line)
		fmt.Println("请粘贴 STOKEN(可留空):")
		line2, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		cfg.STOKEN = strings.TrimSpace(line2)
	}
	if cfg.BDUSS == "" {
		return fmt.Errorf("BDUSS 不能为空")
	}

	c := panapi.NewClient(cfg.BDUSS, cfg.STOKEN)
	info, err := c.UserInfo()
	if err != nil {
		return fmt.Errorf("Cookie 校验失败: %w", err)
	}
	if err := config.Save(cfg); err != nil {
		return err
	}
	fmt.Printf("登录成功: %s(凭据已保存到本机)\n", info.BaiduName)
	return nil
}

func cmdWhoami(args []string) error {
	c, err := client()
	if err != nil {
		return err
	}
	info, err := c.UserInfo()
	if err != nil {
		return err
	}
	q, err := c.Quota()
	if err != nil {
		return err
	}
	vip := "普通用户"
	if info.VipType != 0 {
		vip = "会员"
	}
	fmt.Printf("账号: %s(%s)\n", info.BaiduName, vip)
	fmt.Printf("容量: %s / %s\n", humanSize(q.Used), humanSize(q.Total))
	return nil
}

func cmdLs(args []string) error {
	fs := flag.NewFlagSet("ls", flag.ExitOnError)
	fs.Bool("l", true, "详细模式")
	fs.Parse(args)
	dir := "/"
	if fs.NArg() > 0 {
		dir = fs.Arg(0)
	}
	c, err := client()
	if err != nil {
		return err
	}
	entries, err := c.List(dir)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		fmt.Println("(空目录)")
		return nil
	}
	for _, e := range entries {
		kind := "-"
		if e.IsDir == 1 {
			kind = "d"
		}
		fmt.Printf("%s %12s %s  %s\n",
			kind, humanSize(e.Size),
			time.Unix(e.ServerMtime, 0).Format("2006-01-02 15:04"),
			e.ServerFilename)
	}
	return nil
}

func cmdMkdir(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: bdpan mkdir <远端目录>")
	}
	c, err := client()
	if err != nil {
		return err
	}
	if err := c.Mkdir(args[0]); err != nil {
		return err
	}
	fmt.Println("已创建:", args[0])
	return nil
}

func cmdRm(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: bdpan rm <远端路径>...")
	}
	c, err := client()
	if err != nil {
		return err
	}
	if err := c.Delete(args...); err != nil {
		return err
	}
	fmt.Printf("已删除 %d 项\n", len(args))
	return nil
}

func cmdMv(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("用法: bdpan mv <远端源路径> <远端目标路径>")
	}
	c, err := client()
	if err != nil {
		return err
	}
	if err := c.Move(args[0], args[1]); err != nil {
		return err
	}
	fmt.Printf("已移动: %s -> %s\n", args[0], args[1])
	return nil
}

func cmdUpload(args []string) error {
	fs := flag.NewFlagSet("upload", flag.ExitOnError)
	overwrite := fs.Bool("overwrite", false, "远端同名文件直接覆盖")
	threads := fs.Int("threads", 6, "分片上传并发数")
	fs.Parse(args)
	if fs.NArg() < 1 {
		return fmt.Errorf("用法: bdpan upload [--overwrite] <本地文件> [远端路径]")
	}
	local := fs.Arg(0)
	remote := "/"
	if fs.NArg() > 1 {
		remote = fs.Arg(1)
	}

	c, err := client()
	if err != nil {
		return err
	}
	remote, err = resolveRemoteTarget(c, local, remote)
	if err != nil {
		return err
	}
	st, err := os.Stat(local)
	if err != nil {
		return err
	}
	fmt.Printf("上传 %s(%s) -> %s\n", local, humanSize(st.Size()), remote)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	lastPrint := time.Now()
	res, err := c.UploadFile(ctx, local, remote, *overwrite, *threads, func(done, total int) {
		if time.Since(lastPrint) > 300*time.Millisecond || done == total {
			fmt.Printf("\r分片 %d/%d", done, total)
			lastPrint = time.Now()
			if done == total {
				fmt.Println()
			}
		}
	})
	if err != nil {
		return err
	}
	if res.RapidUpload {
		fmt.Println("命中秒传,无需传输文件内容。")
	}
	fmt.Printf("上传完成(%s,耗时 %s)fs_id=%d\n",
		humanSize(st.Size()), time.Since(start).Round(time.Millisecond), res.FsID)
	return nil
}

func cmdDownload(args []string) error {
	fs := flag.NewFlagSet("download", flag.ExitOnError)
	out := fs.String("o", "", "本地输出路径")
	threads := fs.Int("threads", 12, "并行下载线程数(1=单流)")
	fs.Parse(args)
	if fs.NArg() < 1 {
		return fmt.Errorf("用法: bdpan download <远端路径> [本地路径]")
	}
	remote := fs.Arg(0)
	local := *out
	if local == "" {
		if fs.NArg() > 1 {
			local = fs.Arg(1)
		} else {
			local = path.Base(remote)
		}
	}
	c, err := client()
	if err != nil {
		return err
	}
	fmt.Printf("下载 %s -> %s\n", remote, local)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	lastPrint := time.Now()
	written, err := c.DownloadFileParallel(ctx, remote, local, *threads, func(done, total int64) {
		if time.Since(lastPrint) > 500*time.Millisecond {
			fmt.Printf("\r%s / %s", humanSize(done), humanSize(total))
			lastPrint = time.Now()
		}
	})
	fmt.Println()
	if err != nil {
		fmt.Fprintf(os.Stderr, "下载中断(已下载 %s,重新执行可续传): %v\n", humanSize(written), err)
		return err
	}
	fmt.Printf("下载完成(%s,耗时 %s)\n", humanSize(written), time.Since(start).Round(time.Millisecond))
	return nil
}

// resolveRemoteTarget 决定上传后的完整远端路径。
// remote 为空或 / → /文件名;remote 是已存在目录 → 目录/文件名;否则视为完整目标路径(父目录须存在)。
func resolveRemoteTarget(c *panapi.Client, local, remote string) (string, error) {
	base := path.Base(strings.ReplaceAll(local, "\\", "/"))
	remote = strings.TrimSuffix(remote, "/")
	if remote == "" || remote == "/" {
		return "/" + base, nil
	}
	if e, err := c.EntryByPath(remote); err == nil && e.IsDir == 1 {
		return remote + "/" + base, nil
	} else if err != nil {
		parent := path.Dir(remote)
		if _, perr := c.EntryByPath(parent); perr != nil {
			return "", fmt.Errorf("远端父目录不存在: %s", parent)
		}
	}
	return remote, nil
}

func humanSize(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}
