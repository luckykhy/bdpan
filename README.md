# bdpan - 百度网盘命令行工具

参考 [BaiduPCS-Go](https://github.com/qjfoidnh/BaiduPCS-Go) 的接口路线,用 Go 实现的百度网盘 CLI。
纯 Go 标准库实现,**零第三方依赖**,编译产物为单个 `bdpan.exe`(约 8MB)。

## 功能(MVP)

| 命令 | 说明 |
|---|---|
| `login` | 登录并保存凭据(`--bduss X --stoken Y`,或交互粘贴) |
| `whoami` | 显示账号、会员类型、容量 |
| `ls [路径]` | 列出目录(自动翻页) |
| `mkdir <路径>` | 创建目录(自动逐级创建) |
| `rm <路径>...` | 删除文件/目录(批量,移入回收站) |
| `mv <源> <目标>` | 移动 / 重命名(目标为已存在目录时移入) |
| `upload [--overwrite] <本地> [远端]` | 上传:自动秒传检测 + 4MB 分片上传 + 单片重试 |
| `download [-o 输出] <远端> [本地]` | 下载:支持断点续传(Range) |

## 使用

```bat
:: 登录(凭据保存在 ~/.bdpan/config.json,仅本机)
bdpan login --bduss <你的BDUSS> --stoken <你的STOKEN>

bdpan whoami
bdpan ls /
bdpan mkdir /apps/bdpan
bdpan upload bigfile.zip /apps/bdpan/
bdpan download /apps/bdpan/bigfile.zip
bdpan mv /apps/bdpan/bigfile.zip /apps/bdpan/backup.zip
bdpan rm /apps/bdpan/backup.zip
```

## BDUSS / STOKEN 从哪里来

登录 https://pan.baidu.com 后,浏览器 F12 → Network → 任意请求 → Request Headers → `cookie` 行,
从中截取 `BDUSS=...` 与 `STOKEN=...` 两段。
也可以从已登录的百度网盘官方客户端读取:
`%AppData%\Roaming\baidunetdisk\Network\Cookies`(SQLite,`cookies` 表,host 为 `.baidu.com` 的 BDUSS/STOKEN 行)。

> Cookie 约 30 天过期,失效时接口报 errno=-6,重新 login 即可。
> 凭据只保存在本机 `~/.bdpan/config.json`。

## 接口路线(踩坑实录)

所有请求带 Cookie(BDUSS + STOKEN),UA 使用 `netdisk;P2SP;...` 官方客户端格式。

| 操作 | 接口 | 关键点 |
|---|---|---|
| 列目录 | `GET /api/list?dir=&web=5` | 稳定可用 |
| 建目录 | `POST /api/create?a=commit`(isdir=1) | `filemanager?func=mkdir` 已废弃(报 errno=2) |
| 删除/改名/移动 | `POST /rest/2.0/xpan/file?method=filemanager&opera=...` | **必须带 `clienttype=4`**,否则 delete 报 errno=8001 |
| 下载直链 | `GET /rest/2.0/xpan/file?method=filemetas&fsids=[..]&dlink=1` | 响应数组字段是 `info` 不是文档写的 `list`;dlink 下载必须用 netdisk UA |
| 上传预传 | `POST /api/precreate` | 不能带 rtype;秒传命中时 `return_type=2 && return_code=0`(普通上传 return_code 字段不存在!) |
| 分片上传 | `POST http://d.pcs.baidu.com/rest/2.0/pcs/superfile2` | **必须带 app_id=250528**(否则 31024);**必须定长 body**(chunked 报 403 31211) |
| 上传收尾 | `POST /api/create` | rtype: 1=跳过 3=覆盖 |

旧 `pcs.baidu.com/rest/2.0/pcs/file` 接口对第三方已返回 31030 "pcs token not exist"
(BaiduPCS-Go 也有同样问题),因此本项目全部改用上述 pan.baidu.com 的 web/xpan 接口。

## WebDAV 盘符挂载(已部署,NSSM 服务化)

```bat
bdpan webdav --addr 127.0.0.1:5245
```

- 只监听 127.0.0.1,Basic Auth 凭据保存在 `~/.bdpan/webdav.json`
- 本机当前部署: 服务运行中,已用 `net use B:`(Windows WebClient)映射为 **B: 盘符**
- 开机自启: HKCU Run 键 `bdpan-webdav` → `autostart.cmd`(启动服务 + 重连 B:)
- **NSSM Windows 服务** `bdpan-webdav`:开机自启、崩溃 3 秒自动重启、日志轮转
  (D:\Portable\bdpan\service-out.log);凭据目录 BDPAN_HOME=D:\Portable\bdpan\service-home
- 登录时 `autostart.cmd`(HKCU Run 键)负责重连 B: 盘符
- OAuth 官方接口:`bdpan oauth --appkey K --secret S`(开放平台应用),
  access_token 30 天自动续期;OAuth 优先走 xpan 接口,`--root` 指向沙箱 /apps/<应用名>
- **下载速度说明**:百度对第三方下载按账号总带宽限速(实测 ~80KB/s,与线程数无关),
  工具层无法突破;大文件请用官方客户端。上传不受限(~3MB/s)。
- RaiDrive(2026.6.25)也已安装(`C:\Program Files\OpenBoxLab\RaiDrive Mount`),
  如需换用: 打开 RaiDrive.Mount.exe → WebDAV → 服务器 127.0.0.1 端口 5245 → 路径 / →
  填 webdav.json 里的账号密码 → 盘符 B:

WebDAV 实现要点(与百度接口联动):
- vendor `golang.org/x/net/webdav`(含 internal/xml),零外部模块
- PROPFIND/Stat 走 30s 目录缓存;GET 经 filemetas→dlink 按需 Range 拉流,dlink 缓存 1h
- PUT 先落本地缓冲(`~/.bdpan/tmp`),关闭时走 precreate→superfile2→create 覆盖上传(rtype=3)
- MiniRedir(Windows WebDAV 客户端)会先发 Content-Length:0 的占位 PUT,已特殊处理
- dlink 下载强制 HTTP/1.1(HTTP/2 会间歇性 403)并走 http 通道,失败自动刷新直链重试

## 已知限制 / Roadmap

- [ ] 秒传是机会式的:百度只对它云端已有的 md5 才返回秒传命中,随机新内容不会命中
- [ ] 上传目前顺序分片,可加并发与断点续传(uploadid 复用)
- [ ] `--from-bdnetdisk` 自动从官方客户端 Cookie 库导入(需引入纯 Go SQLite 驱动)
- [ ] WebDAV 服务端(像 Alist 那样,配合 RaiDrive/Windows 映射盘符)
- [ ] WinFsp 文件系统直挂盘符(参考 rclone mount)

## 构建

```bat
go build -o bdpan.exe .
```

需要 Go 1.23+(本项目零依赖,离线可编译)。
本机工具链位于 `D:\Portable\Tools\go\go\bin\go.exe`。
