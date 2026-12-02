// Package cli 实现 bdpan 的命令行子命令。
package cli

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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
  upload [参数] <本地文件或目录> [远端路径]
             上传(自动秒传+分片续传),参数: --overwrite --recursive --skip-existing
             目录递归时默认跳过远端已存在且大小相同的文件,可重跑续传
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
	threads := fs.Int("threads", 6, "单个文件的分片上传并发数")
	recursive := fs.Bool("recursive", false, "递归上传目录(保留子目录结构)")
	skipSame := fs.Bool("skip-existing", true, "递归上传时跳过远端已存在且大小相同的文件")
	jobs := fs.Int("jobs", 4, "递归上传时的文件并发数")
	fs.Parse(args)
	if fs.NArg() < 1 {
		return fmt.Errorf("用法: bdpan upload [--recursive] [--overwrite] <本地文件或目录> [远端路径]")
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
	st, err := os.Stat(local)
	if err != nil {
		return err
	}
	if st.IsDir() {
		if !*recursive {
			return fmt.Errorf("%s 是目录,递归上传请加 --recursive", local)
		}
		return uploadDir(c, local, remote, *overwrite, *skipSame, *threads, *jobs)
	}
	remote, err = resolveRemoteTarget(c, local, remote)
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

// uploadTask 是一个待上传文件。
type uploadTask struct {
	local  string // 本地绝对路径
	remote string // 远端完整路径
	dirRel string // 相对上传根的父目录("" 表示根)
	name   string // 文件名
	size   int64
}

// runParallel 用 jobs 个 worker 并发执行 n 个下标任务。
func runParallel(jobs, n int, fn func(i int)) {
	if n <= 0 {
		return
	}
	if jobs < 1 {
		jobs = 1
	}
	var wg sync.WaitGroup
	ch := make(chan int)
	for w := 0; w < jobs; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range ch {
				fn(i)
			}
		}()
	}
	for i := 0; i < n; i++ {
		ch <- i
	}
	close(ch)
	wg.Wait()
}

// uploadDir 递归上传本地目录到远端(保留子目录结构)。
// 默认跳过远端已存在且大小相同的文件,便于中断后重跑续传;
// 单个文件失败不中断整批,最后汇总。
//
// 注意: 本机大量个人目录是指向 D:\Portable\3-assets 的 junction,
// Go 的 filepath.WalkDir 不会跟进,所以这里用 os.Stat 跟随并做环检测。
//
// 分三步,避免首次上传时为每个目录串行探测远端(几百个目录会卡几分钟):
//  1. 本地遍历,只收集目录和文件清单,不发网络请求;
//  2. 按层级并发建远端目录:父目录是新建的就直接建子目录,
//     父目录已存在才列一次子项判断,绝不盲目 MkdirOne(会生成时间戳副本);
//  3. 并发上传文件。
func uploadDir(c *panapi.Client, local, remote string, overwrite, skipSame bool, threads, jobs int) error {
	root := path.Clean("/" + strings.TrimSuffix(remote, "/"))
	if remote == "" || remote == "/" {
		root = "/" + filepath.Base(local)
	}
	if jobs < 1 {
		jobs = 1
	}
	start := time.Now()

	rootNew := true
	if e, err := c.EntryByPath(root); err == nil && e.IsDir == 1 {
		rootNew = false
	} else if err := c.Mkdir(root); err != nil {
		return fmt.Errorf("创建远端目录 %s 失败: %w", root, err)
	}

	// 步骤 1: 本地遍历(纯本地操作)。
	var dirs []string
	var tasks []uploadTask
	var empty, localErr int
	seenDirs := map[string]bool{}  // 已访问的真实目录,避免 junction 成环
	seenFiles := map[string]bool{} // 远端路径去重(多个 junction 可能指向同一目标)

	var walk func(dir, relDir string)
	walk = func(dir, relDir string) {
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			real = dir
		}
		if seenDirs[real] {
			return
		}
		seenDirs[real] = true

		ents, err := os.ReadDir(dir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "\n读取目录 %s 失败: %v", dir, err)
			localErr++
			return
		}
		for _, d := range ents {
			lp := filepath.Join(dir, d.Name())
			nextRel := path.Join(relDir, d.Name())
			info, ierr := os.Stat(lp) // 跟随 junction / 符号链接
			if ierr != nil {
				localErr++
				continue
			}
			if info.IsDir() {
				dirs = append(dirs, nextRel)
				walk(lp, nextRel)
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			if info.Size() == 0 {
				empty++ // 百度网盘不接受 0 字节文件
				continue
			}
			rp := path.Join(root, nextRel)
			if seenFiles[rp] {
				continue
			}
			seenFiles[rp] = true
			tasks = append(tasks, uploadTask{
				local: lp, remote: rp, dirRel: relDir, name: d.Name(), size: info.Size(),
			})
		}
	}
	walk(local, "")
	if len(dirs) == 0 && len(tasks) == 0 {
		fmt.Printf("本地目录为空或不可读: %s\n", local)
		return nil
	}

	// 步骤 2: 按层级并发建远端目录。
	byDepth := map[int][]string{}
	maxDepth := 0
	for _, d := range dirs {
		dep := strings.Count(d, "/") + 1
		byDepth[dep] = append(byDepth[dep], d)
		if dep > maxDepth {
			maxDepth = dep
		}
	}

	var mu sync.RWMutex
	newDir := map[string]bool{"": rootNew}             // 本次新建(远端原先没有)的目录
	remoteList := map[string]map[string]*panapi.Entry{} // 已存在目录的子项缓存
	var mkErr int64

	for dep := 1; dep <= maxDepth; dep++ {
		lvl := byDepth[dep]

		// 先列出「已存在」父目录的子项(每个目录只列一次)。
		var parents []string
		seenParent := map[string]bool{}
		for _, rel := range lvl {
			p := path.Dir(rel)
			if p == "." {
				p = ""
			}
			mu.RLock()
			isNew := newDir[p]
			_, cached := remoteList[p]
			mu.RUnlock()
			if isNew || cached || seenParent[p] {
				continue
			}
			seenParent[p] = true
			parents = append(parents, p)
		}
		runParallel(jobs, len(parents), func(i int) {
			m := map[string]*panapi.Entry{}
			if ents, err := c.List(path.Join(root, parents[i])); err == nil {
				for _, e := range ents {
					m[e.ServerFilename] = e
				}
			}
			mu.Lock()
			remoteList[parents[i]] = m
			mu.Unlock()
		})

		// 再建本层目录:父目录是新建的 -> 直接建;父目录已存在 -> 查子项后决定。
		runParallel(jobs, len(lvl), func(i int) {
			rel := lvl[i]
			p := path.Dir(rel)
			if p == "." {
				p = ""
			}
			name := path.Base(rel)
			mu.RLock()
			isNew := newDir[p]
			children, listed := remoteList[p]
			mu.RUnlock()
			if !isNew {
				if !listed {
					atomic.AddInt64(&mkErr, 1)
					fmt.Fprintf(os.Stderr, "\n无法读取远端目录 %s,跳过其子目录 %s", p, rel)
					return
				}
				if e, ok := children[name]; ok && e.IsDir == 1 {
					return // 远端已存在
				}
			}
			if err := c.MkdirOne(path.Join(root, rel)); err != nil {
				atomic.AddInt64(&mkErr, 1)
				fmt.Fprintf(os.Stderr, "\n创建目录 %s 失败: %v", rel, err)
				return
			}
			mu.Lock()
			newDir[rel] = true
			mu.Unlock()
		})
	}

	// 步骤 3: 跳过远端已存在且大小相同的文件。
	var skipped int
	if skipSame && !overwrite && len(tasks) > 0 {
		var parents []string
		seenParent := map[string]bool{}
		for _, t := range tasks {
			mu.RLock()
			isNew := newDir[t.dirRel]
			_, cached := remoteList[t.dirRel]
			mu.RUnlock()
			if isNew || cached || seenParent[t.dirRel] {
				continue
			}
			seenParent[t.dirRel] = true
			parents = append(parents, t.dirRel)
		}
		runParallel(jobs, len(parents), func(i int) {
			m := map[string]*panapi.Entry{}
			if ents, err := c.List(path.Join(root, parents[i])); err == nil {
				for _, e := range ents {
					m[e.ServerFilename] = e
				}
			}
			mu.Lock()
			remoteList[parents[i]] = m
			mu.Unlock()
		})

		kept := tasks[:0]
		for _, t := range tasks {
			mu.RLock()
			isNew := newDir[t.dirRel]
			children := remoteList[t.dirRel]
			mu.RUnlock()
			if !isNew {
				if e, ok := children[t.name]; ok && e.IsDir == 0 && e.Size == t.size {
					skipped++
					continue
				}
			}
			kept = append(kept, t)
		}
		tasks = kept
	}

	var pendingBytes int64
	for _, t := range tasks {
		pendingBytes += t.size
	}
	fmt.Printf("待上传 %d 个文件(%s),跳过已存在 %d 个,空文件 %d 个,本地错误 %d 个,建目录失败 %d 个\n",
		len(tasks), humanSize(pendingBytes), skipped, empty, localErr, mkErr)
	if len(tasks) == 0 {
		fmt.Printf("没有需要上传的文件,耗时 %s\n", time.Since(start).Round(time.Second))
		return nil
	}

	var done, uploaded, failedFiles int64
	var uploadedBytes int64
	queue := make(chan uploadTask)
	var wg sync.WaitGroup
	for i := 0; i < jobs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range queue {
				res, uerr := c.UploadFile(context.Background(), t.local, t.remote, overwrite, threads, nil)
				if uerr != nil {
					atomic.AddInt64(&failedFiles, 1)
					fmt.Fprintf(os.Stderr, "\n上传失败 %s: %v", t.remote, uerr)
				} else {
					atomic.AddInt64(&uploaded, 1)
					atomic.AddInt64(&uploadedBytes, t.size)
					if res.RapidUpload {
						fmt.Printf("\n秒传 %s", t.remote)
					}
				}
				atomic.AddInt64(&done, 1)
			}
		}()
	}

	stop := make(chan struct{})
	go func() {
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				dn := atomic.LoadInt64(&done)
				b := atomic.LoadInt64(&uploadedBytes)
				el := time.Since(start).Seconds()
				fmt.Printf("\r进度 %d/%d 个, 已传 %s, 平均 %.2f MB/s",
					dn, len(tasks), humanSize(b), float64(b)/1048576/el)
			}
		}
	}()

	for _, t := range tasks {
		queue <- t
	}
	close(queue)
	wg.Wait()
	close(stop)

	el := time.Since(start).Round(time.Second)
	avg := float64(uploadedBytes) / 1048576 / time.Since(start).Seconds()
	fmt.Printf("\n\n目录上传完成: 新传 %d 个(%s),跳过已存在 %d 个,空文件 %d 个,失败 %d 个,耗时 %s,平均 %.2f MB/s\n",
		uploaded, humanSize(uploadedBytes), skipped, empty, failedFiles+int64(localErr)+atomic.LoadInt64(&mkErr), el, avg)
	if failedFiles > 0 {
		return fmt.Errorf("%d 个文件上传失败,可重跑本命令续传", failedFiles)
	}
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
