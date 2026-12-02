# bdpan 统一挂载方案：百度 + 夸克 + 蓝奏云 + GitHub + Gitee + OneDrive + 华为云空间

状态：提案（未实施） · 日期：2026-09-30（合并版，原两份方案文档已并入本文；七家事实已二轮核对，核对记录见 §10）
一句话结论：**先做一次纯重构把 `PanFS` 拆成「通用 WebDAV 骨架 + `Backend` 窄接口」，百度作为第一个后端回归验证；然后七家按风险排序接入——Gitee/GitHub/OneDrive/华为云空间（官方 API 契约）→ 夸克 → 蓝奏云（网页逆向，只读先行）。所有写路径默认关闭，opt-in 才开。在此之上可选启用「双活镜像组」（§12）：多个后端互为副本，单入口、写镜像、读故障转移。绝不为 git 主机手写协议，绝不为夸克/蓝奏嵌 JS 引擎。**

---

## 1. 现状证据：卡点在哪

当前 WebDAV 链路已上线（README「WebDAV 盘符挂载(已部署)」：服务常驻、`net use B:`、autostart.cmd 自启）。多盘化的全部卡点集中在以下几处对百度具体类型的依赖：

| 位置 | 问题 |
|---|---|
| `internal/webdavsrv/panfs.go:22` | `PanFS.Client` 是具体类型 `*panapi.Client`，不是接口 |
| `internal/webdavsrv/panfs.go:29-30` | 缓存 value 直接用 `panapi.Entry` / `panapi.DlinkResult`（百度形状：`ServerFilename`/`IsDir`/`ServerMtime`） |
| `internal/webdavsrv/panfile.go:193-206` | `Close()` 直接调 `Client.UploadFileHashed(...)`，且 `PrecomputedHashes`（全量 MD5 + 256KB slice + 4MB 分片）是百度秒传协议专属 |
| `internal/webdavsrv/panfs.go:156-172` | `dlinkFor` 缓存的是 `panapi.DlinkResult`；但「直链+TTL+必需请求头」这个概念本身是七家通用的 |
| `internal/cli/webdav.go:95-100` | CLI 直接构造 `PanFS`，无后端选择入口 |

好消息：`PanFS` 对 `webdav.FileSystem` 的实现面（`Mkdir/OpenFile/RemoveAll/Rename/Stat`，panfs.go:199-270）、目录 TTL 缓存、watchdog（panfs.go:62-91）、PUT 本地缓冲（panfile.go:97-206）、并行预取读（prefetch.go）**全部是网盘无关的**，可以原样保留。要动的只有「数据源」这一层。

## 2. 两类对象，两套语义

七家不是一类东西，设计期必须分开对待：

**云盘类（百度/夸克/蓝奏云/OneDrive/华为云空间）**：无状态文件 CRUD。`Mkdir` 真建目录，`Upload` 真传字节，语义与本地文件系统基本对齐。其中 OneDrive 与华为云空间有官方 API（契约稳定），夸克/蓝奏云只能走网页逆向（随时会坏）。

**git 托管类（GitHub/Gitee）**：版本化提交树，与文件系统有三个语义错位——

1. **git 没有空目录**。`Mkdir` 在 git 里不产生任何东西——目录只是文件的路径前缀。资源管理器「先建目录再写文件」的流程可以兼容（Mkdir 记成虚拟成功），但「建了个空文件夹」在远端根本不存在。
2. **每次写 = 一个 commit**。WebDAV PUT 直通 git 提交，批量复制 20 个文件就是 20 个 commit（GitHub 可用 Git Data API 聚合；Gitee 的批量提交接口待实测，见 §7）。没有 merge、没有冲突界面。
3. **历史不可变**。改名/移动 = 新 commit，不是 rename 操作；`RemoveAll` 到 `/` 顶部要拦死。

所以 git 主机的挂载定位：**给「浏览、读取、零散改几个文件」用的文件系统视图**，不是替代 git 工作流——要正经写代码，`git clone` 仍是正解。

## 3. 目标 / 非目标

**目标**
1. 一条 WebDAV 服务同时暴露七家，虚拟根目录 `/baidu/`、`/quark/`、`/lanzou/`、`/github/`、`/gitee/`、`/onedrive/`、`/huawei/`（Alist 同款拓扑）。
2. 单盘模式完全向后兼容：`bdpan webdav` 不带新参数时行为与现在逐字节一致（B: 盘映射、autostart.cmd 不受影响）。
3. 维持零第三方依赖：全部用标准库 `net/http` 手写，不引入 SDK/goja/go-git 等模块（go.mod 目前只有 `module bdpan` + `go 1.23`）。
4. 新增 `bdpan quark/lanzou/github/gitee/onedrive/huawei login`，凭据各自独立存 JSON（0600），与百度 `config.json` 互不影响。
5. 所有写路径默认关闭，按后端逐家 opt-in 开启。
6. 可选启用镜像组（`mirror:vault`）：N≥2 个后端互为完整副本，用户只见一个本地挂载点；写镜像、读故障转移、节点离线自动摘除（§12）。

**非目标**
- 不做账号聚合搜索、不做跨盘秒传、不做「云端直传」式跨盘复制优化。
- 不做 WinFsp 直挂（README Roadmap 独立项，与多盘化解耦）——镜像层同样走已验证的 WebDAV 链路，不自动安装 WinFsp/Dokan。
- 不承诺蓝奏云「突破限制」上传（§8 反模式）。
- git 主机不替代 git 工作流，不实现 force push / 历史改写。
- OneDrive 不碰 `d.docs.live.net` 旧 WebDAV 端点（见 §8），只走 Microsoft Graph。
- 镜像层是**单机单进程**语义：不做跨主机分布式锁、不做多客户端并发写协调（§12.7 冲突隔离区兜底）。

## 4. 选型

### 4.1 云盘类：自研 vs 直接用 OpenList/Alist

诚实对照：**OpenList/Alist 一个二进制就能同时挂三家云盘**（Baidu/Quark/Lanzou 驱动都有），如果目的只是「能用」，这是成本最低的路。但有三点让它不适合作为本项目的主方案：

1. Alist 原仓库 2025 年已停止公开维护，社区分叉 OpenList 的长期维护面存在不确定性；驱动都是逆向接口，上游停摆意味着接口变了没人修。
2. bdpan 的既有价值恰恰是「零依赖、单二进制、行为完全自己掌控」（README 开篇），引一个 ~40MB、几十个驱动的黑盒进来，方向相反。
3. 现有 WebDAV 层（缓存、预取、MiniRedir 兼容、autostart）是已经踩过坑的资产，Alist 会把这些全部重置一遍。

**结论：自研多后端。** OpenList 作为备胎保留——某家接口大改导致维护不过来时，退到「bdpan 只管百度，另起 OpenList 管其余」的双工具组合。注意 OpenList 的覆盖面：**OneDrive 有官方驱动可兜底；华为云空间（消费者版）不在其支持列表**，只能靠本项目自研或放弃。

### 4.2 git 托管类：API 直挂 vs git.exe 同步

| | API 直挂（本方案默认） | git.exe 同步（可选项，P8） |
|---|---|---|
| 依赖 | 纯标准库 HTTP，零依赖 | 引入 git.exe 运行时依赖（显式声明） |
| 读 | trees API 拉树 + raw 直链流式读 | 本地浅克隆工作树，读本地磁盘 |
| 写 | 逐文件 commit（GitHub 可聚合原子提交；Gitee 批量接口待实测） | 完整 git 语义（rename/原子多文件/二进制） |
| 风险 | 低（官方 API，契约稳定） | push 网络在大陆对 GitHub 不稳；本地仓库状态管理复杂 |

**结论：v1 用 API 直挂。** git.exe 同步模式仅当 API 写路径不够用时再评估（P8，可选）。

## 5. 架构设计

### 5.1 Backend 窄接口

接口从现有调用面反推（PanFS 实际用到的全部能力），不预支未来：

```go
// internal/webdavsrv/backend.go (新文件)
type Entry struct {
    Name  string
    IsDir bool
    Size  int64
    Mtime time.Time
}

// Download 描述「怎么把这个文件拉下来」
type Download struct {
    URL    string            // 直链(可能是 302 解析后的最终 URL)
    Header map[string]string // 必需请求头(UA/Referer/Cookie/Authorization)
    TTL    time.Duration     // 直链有效期(进通用直链缓存)
    ForceHTTP1 bool          // 百度需要强制 HTTP/1.1(README:81)
}

type Backend interface {
    Name() string                                            // "baidu"/"quark"/"lanzou"/"github"/"gitee"/"onedrive"/"huawei"
    List(dir string) ([]Entry, error)                        // 云盘:翻页列目录; git:仓库列表/内存树
    Mkdir(dir string) error
    Delete(path string) error                                // 递归删除
    Move(old, new string) error                              // 重命名/移动,跨目录
    ResolveDownload(path string) (*Download, error)          // 只拿直链,不拉流
    Upload(ctx context.Context, localPath, remotePath string) error // 整文件上传
    Probe(ctx context.Context) error                         // watchdog 探测(现 panfs.go:98-115 泛化)
}
```

关键取舍：

- **下载统一为「解析直链 + 通用 Range 拉流」**。百度 dlink、夸克 302 直链、蓝奏解析直链、GitHub/Gitee raw URL、OneDrive 302 CDN 直链、华为文件内容 URL，形状都是「URL + 头 + TTL」。Range 拉流、失败刷新直链重试、并行预取窗口全部留在通用层，**prefetch.go 零改动复用**。后端永远不碰流。
- **上传统一为「整文件 + 本地路径」**。写缓冲（PUT 落 `~/.bdpan/tmp`）留在通用层；分片协议各家差异太大，全部下沉到后端。边写边算哈希的优化（panfile.go:84-90）改为可选扩展接口，仅百度实现：

```go
// 可选:后端能利用写过程中顺手算出的哈希,避免 Close 后重读临时文件
type HashingBackend interface {
    UploadHashed(ctx context.Context, localPath, remotePath string, hashes PrecomputedHashes) error
}
```

  通用层做类型断言，是 `HashingBackend` 就传哈希、否则只传路径。其它后端重读临时文件算自己要的校验和，代价可接受（文件本来就在本地盘）。
- **watchdog 探测间隔按后端配置**：云盘 30s；API 主机（GitHub/Gitee/OneDrive/华为）放宽到 5min，GitHub 用 `GET /rate_limit`（不占 5000/h 配额），OneDrive 用低成本元数据请求。

### 5.2 目录布局

```
internal/
  panapi/          # 百度接口层,原样保留(已被 baidu 后端包住)
  webdavsrv/
    webdav/        # vendor,不动
    backend.go     # 新:Entry/Download/Backend/HashingBackend
    davfs.go       # 由 panfs.go 改名泛化:持有 Backend 接口 + 通用缓存/watchdog
    davfile.go     # 由 panfile.go 泛化:写缓冲与哈希钩子
    dirdav.go      # 目录文件(原 panDirFile,改用通用 Entry)
    prefetch.go    # 不动
    backend_baidu.go   # 包 panapi,实现 Backend+HashingBackend
    backend_quark.go   # 新
    backend_lanzou.go  # 新
    backend_github.go  # 新
    backend_gitee.go   # 新
    backend_onedrive.go # 新:Microsoft Graph
    backend_huawei.go   # 新:华为 Drive Kit
    backend_mirror.go  # 新(可选):组合后端——写镜像/读故障转移/墓碑
    mirror_wal.go      # 新:镜像上传队列持久化(写前日志,fsync)
    mirror_state.go    # 新:节点健康分/清单快照/冲突隔离区
  cli/
    webdav.go      # 加 --mounts 参数与路由挂载
    quark.go       # bdpan quark login/whoami
    lanzou.go      # bdpan lanzou login/whoami
    github.go      # bdpan github login/whoami
    gitee.go       # bdpan gitee login/whoami
    onedrive.go    # bdpan onedrive login(OAuth 网页流,本地 127.0.0.1 接跳转)
    huawei.go      # bdpan huawei login(OAuth 网页流,同上)
    mirror.go      # bdpan mirror status/check/failtest
```

### 5.3 挂载拓扑与兼容

- `bdpan webdav --mounts baidu,quark,lanzou,github,gitee,onedrive,huawei`（默认：全部已登录的盘）→ 虚拟根：
  - 云盘：`/baidu/...`、`/quark/...`、`/lanzou/...`、`/onedrive/...`、`/huawei/...` 直接映射网盘目录
  - git 主机：`/github/{owner}/{repo}/...`、`/gitee/{owner}/{repo}/...`，根 = 仓库列表（支持 `--github-repos` / `--gitee-repos` 白名单筛选，不填列全部自己的仓库）
  - 路由 = 通用层剥离第一段路径分发
- `bdpan webdav`（不带 `--mounts`）或 `--mount baidu` → **直接映射百度根，路径无前缀**，与现有 `net use B:`、autostart.cmd、RaiDrive 配置完全兼容。
- 挂载多个盘时仍映射同一个盘符 B:，各家在盘符下作为一级目录；Windows WebClient/RaiDrive 不需要任何新配置。

### 5.4 凭据存储

```
~/.bdpan/
  config.json    # 百度,现状不动
  quark.json     # {"cookie": "..."}               0600
  lanzou.json    # {"cookie": "..."}               0600
  github.json    # {"token": "github_pat_..."}     0600  权限位: Contents:read(v1)
  gitee.json     # {"token": "..."}                0600  scope: user_info + projects
  onedrive.json  # {"client_id","client_secret","refresh_token"}  0600
  huawei.json    # {"client_id","client_secret","refresh_token"}  0600
  webdav.json    # Basic Auth,不动
```

各家凭据独立文件。**别合并成一个 accounts.json**——凭据失效是高频事件，独立文件保证改一家碰不坏别家，也避免某个后端解析时误读别家字段。

token/权限最小化原则：**按期发放**——v1 只读（GitHub `Contents:read`、Gitee 读 scope），启用对应写路径时再换 `read+write`；GitHub 用 fine-grained PAT，别用经典全量 PAT。

## 6. 云盘类后端接入要点（百度/夸克/蓝奏云/OneDrive/华为云空间）

| | 百度(已有) | 夸克 | 蓝奏云 |
|---|---|---|---|
| 认证 | BDUSS+STOKEN cookie（约 30 天） | 网页 Cookie，字段多且随版本变（`__pus`/`__puus`/`QC005`/`QY_AUTH` 等，以抓包为准）；社区反馈存在 UA 绑定与时间戳校验 | 网页 Cookie（社区库用 `ylogin` + `phpdisk_info`），约 15 天过期 |
| 列目录 | `/api/list` 稳定（README:50） | `GET drive-pc.quark.cn/1/clouddrive/file/sort`（`pr=ucpro&fr=pc`，`_page/_size` 分页，社区实测代码确认）；**官方无网盘 API**——`open.quark.cn` 是小程序开发者平台，与网盘无关 | **无 API**，解析 `pc.woozooo.com` 网页版的文件列表接口，响应结构脆弱 |
| 下载 | filemetas→dlink，强制 netdisk UA + HTTP/1.1 | POST download 换 302 直链，带 sign 参数；sign 是前端 JS 算法，需 Go 直译（纯字符串运算，不引 JS 引擎） | 解析分享/文件页 JS 里的直链，直链有时效 |
| 上传 | precreate→superfile2→create（README:54-56） | 社区有分片上传实现但风控最敏感，**只读先行，上传后置观察** | 网页表单上传；**普通版单文件 ≤100MB，优享版 500MB**；存在格式黑名单 |
| 主要风险 | cookie 过期 errno=-6，已处理 | 限速（社区反馈约 30 req/min 量级，超了 429）；接口无契约随时变；风控对高频/异常 IP 敏感 | 网页结构变了就解析失败；响应类型不统一（Alist v3.41.0 有已知解析事故） |
| PUT 策略 | 全功能 | 写路径默认返回明确错误「夸克上传暂未启用」 | 前置校验：>100MB 直接报错；黑名单后缀直接报错（不改名绕过，§8） |

通用层已有的保护直接受益：目录缓存 TTL（默认 30s，panfs.go:24）天然压低请求频率。

### 6.1 OneDrive（官方 API，契约最稳的一家）

| | OneDrive（个人版） |
|---|---|
| 认证 | **Microsoft Graph 官方 OAuth2**：Azure 应用注册 → 授权码流（本地 `127.0.0.1` 收跳转，同 rclone 模式）；scope `Files.Read`（v1）/`Files.ReadWrite`（写）+ `offline_access`，refresh_token 长期有效 |
| 列目录 | `GET /v1.0/me/drive/root:/path:/children`，默认 200 条/页，`@odata.nextLink` 翻页；另有 **delta 查询**（增量变更，P7 可用于低耗刷新） |
| 下载 | `GET /v1.0/me/drive/root:/path:/content`（302 到预签名 CDN URL），原生支持 Range |
| 上传 | 简单 PUT `/content` 理论上限 250MB，但 **>4MB 必须走 createUploadSession 分片**（块大小 320KiB 的倍数，建议 5-10MB；断点续传；单文件上限 250GB） |
| 冲突控制 | `@microsoft.graph.conflictBehavior: rename/replace/fail` 三态显式可控——比其它家都干净，挂载场景用 `fail` + 上层重试 |
| 限速 | Graph 服务端节流，必须尊重 `Retry-After` 头退避 |
| 主要风险 | `graph.microsoft.com` 大陆可达性一般（慢/间歇不稳，无个人版世纪互联通道）——与 GitHub 同样需要代理兜底；Azure 应用注册有一次性门槛 |

### 6.2 华为云空间（消费者版，Drive Kit 官方 REST API）

先澄清名词：**华为云空间**（个人，cloud.huawei.com）走 HMS **Drive Kit**；华为云企业版「KooDrive」是另一套政企产品，别混。若你实际想挂的是华为云 **OBS**（对象存储），那是 S3 兼容签名直连，比本节简单一个量级，可作为独立小后端随时插入。

| | 华为云空间（Drive Kit） |
|---|---|
| 认证 | **官方 OAuth2**：AppGallery Connect 建项目 → 开通 Drive Kit API → OAuth 客户端（rclone 已有完整先例，流程照抄）；scope `https://www.huawei.com/auth/drive`（读写）或 `drive.readonly` |
| API | `https://driveapis.cloud.huawei.com.cn/drive/v1/...`（files get/list/上传/搜索/批量操作，官方文档在 developer.huawei.com HMS Core 参考） |
| 上传 | >20MB 走分片续传（rclone 默认 cutoff 20MB）；**单文件上限 50GiB**；完整性校验 SHA256 |
| 修改时间 | **服务端时间戳，不支持自定义 mtime**——上传后 mtime 会变，盘符上复制文件后时间对不上属预期行为，非 bug |
| 文件名限制 | 严格：不能含 `\| : " * ? / \` 与 emoji，长度 ≤250 字节——PUT 前置校验并报明确错误 |
| 限速 | API 有速率限制，需退避处理（rclone 同款策略） |
| 主要风险 | 需注册华为开发者账号+建应用（一次性门槛）；官方文档注明「云空间新服务模式下仅会员支持云盘」——**账号侧限制需实测确认**；API 文档面向 HMS 生态，个人 PC 场景的边界要试 |

## 7. git 托管类后端接入要点（GitHub/Gitee）

### 7.1 硬事实（官方文档/配额，非社区猜测）

| | GitHub | Gitee（社区版/免费） |
|---|---|---|
| 列目录 | Contents API **单目录上限 1000 文件**，超限须用 Git Trees API `?recursive=1`（一次调用整棵树） | API v5 无此约束；trees 接口同样支持 `recursive=1` |
| 文件读取 | Contents API 读写均支持 ≤100MB；**>1MB 的读必须带 `Accept: application/vnd.github.raw` 媒体类型**；>100MB 不支持 | raw 获取支持最大 100MB；Contents CRUD（POST/PUT/DELETE）齐全 |
| **写路径关键差异** | **Git Data API 完整可写**：blob→tree→commit→更新 ref 四步，可聚合多文件为一个原子 commit | Git Data 写接口**确认缺失**（blobs/trees 仅 GET，双来源交叉确认）；但存在 `POST /v5/repos/{owner}/{repo}/commits` 批量提交接口（语义待实测，可能提供多文件一次提交） |
| 平台配额 | 单文件 100MB 硬限；>50MB 警告 | **单仓库 500MB、单文件 50MB、用户总容量 5GB**，超限 push 直接被拒 |
| 认证 | Fine-grained PAT；认证后 **5000 req/h**（匿名仅 60 req/h，不可用） | 私人令牌 |
| 大陆网络 | api.github.com / raw.githubusercontent.com **不稳定，需要代理** | 国内直连，快且稳 |

Gitee 的 Git Data 写缺失是 git 类方案最大的单点约束；但 `POST /v5/.../commits` 批量提交接口若实测可用，Gitee 也能多文件一次提交（§7.4），这条约束存在被部分解除的可能。

### 7.2 接口映射

| Backend 方法 | GitHub/Gitee 实现 |
|---|---|
| `List("/")` | 仓库列表：GitHub `GET /user/repos`(per_page=100 翻页)；Gitee `GET /v5/user/repos` |
| `List("/repo/...")` | **Git Trees API `recursive=1` 一次拉全树**，按 (repo, tree_sha) 缓存；后续 List/Stat 全走内存树，不再请求网络 |
| `ResolveDownload` | raw 直链 + 必需头：GitHub `raw.githubusercontent.com/{owner}/{repo}/{branch}/{path}`（私有仓带 `Authorization: Bearer <PAT>` 头，**token 走 Header 不进 URL**）；Gitee `gitee.com/{owner}/{repo}/raw/{branch}/{path}`。TTL = 树 sha 变更前有效 |
| `Mkdir` | 返回成功但不发请求（虚拟目录；写文件时路径前缀自然带出）。实现注释里必须写明这是 git 语义，防后人「修复」 |
| `Upload` | GitHub: Contents PUT（≤100MB）；Gitee: Contents PUT（≤50MB）。更新前先取文件 sha（冲突处理见 §7.4） |
| `Delete` | Contents DELETE |
| `Move` | v1 返回「不支持」而不是伪装成删+建（大文件移动会双倍流量+两个 commit，得不偿失） |
| `Probe` | GitHub `GET /rate_limit`；Gitee `GET /v5/user`。间隔放宽到 5min |

大树兜底：GitHub trees recursive 超 ~100k 条目/7MB 响应会失败，回退为逐目录 Contents 调用（记住 1000 文件/目录上限），只对超大仓库触发。

### 7.3 读路径（v1 主体）

1. 首次访问某仓库：trees recursive 拉全树 → 内存树缓存（TTL 5min，watchdog 清缓存机制复用）。
2. 文件读：ResolveDownload 拿 raw URL → 通用层 Range 拉流（raw.githubusercontent 支持 Range，断点续传免费获得）。
3. 仓库刷新：TTL 过期后下次 List 重新拉树；树 sha 变了，直链缓存随之失效。

不建本地磁盘缓存（v1）：raw 拉流已经够快，本地缓存引入一致性问题，等真有性能诉求再说。

### 7.4 写路径（opt-in，`--enable-git-write` 才开启）

默认关闭。开启后：

- **GitHub**：默认逐文件 Contents PUT；同一文件 N 秒内重复写去重（debounce）。进阶：多文件聚合走 Git Data API 四步（blob→tree→commit→ref），把一批 PUT 合成一个原子 commit——只有 GitHub 有这套完整可写接口（Gitee 的批量提交接口语义不同，见上条）。
- **Gitee**：逐文件 Contents PUT，commit message 自动生成 `bdpan(webdav): update <path> at <time>`。`POST /v5/repos/{owner}/{repo}/commits` 批量提交接口存在但语义未验证——P5 实测可用则批量写切换过去，不可用则维持逐文件。
- **冲突策略**：更新时带旧 sha，远端已变则 409/400 → **重取 sha 重试一次；再失败就报错，绝不静默覆盖远端**。force-push、历史改写在 WebDAV 层永久禁用。
- **前置校验**：GitHub >100MB、Gitee >50MB 的 PUT 直接报明确错误（平台会拒，提前拒省流量）。

### 7.5 网络：大陆现实问题

- **Gitee**：直连，无特殊处理。
- **GitHub**：bdpan 的 `internal/panapi/httpclient.go` 自建 transport，需**显式启用 `http.ProxyFromEnvironment`** 并在 `bdpan webdav` 加 `--proxy` 参数。GitHub 后端单独用带代理的 client，不影响直连后端。
- GitHub 后端对连接失败要有清晰报错（提示检查代理），而不是 watchdog 里无限重试刷屏。

## 8. 反模式清单（这条路别走）

**通用**
1. **别把各家凭据塞一个文件**（§5.4）。
2. **别在通用层写「if provider == xxx」**。各家特有的东西（秒传哈希、netdisk UA、HTTP/1.1 强制、MiniRedir 特判、git 虚拟目录）全部通过接口能力位表达（`ForceHTTP1`、`HashingBackend`、后端自定义语义注释）。出现第一个 if 就是抽象漏了。
3. **别一次 PR 全做完**。P0 动的是正在服役的 B: 盘链路，必须独立提交、独立回归。
4. **别期待跨盘复制有特殊优化**。`/baidu/x → /quark/x` 就是通用层 read+write 中转，够用。

**云盘类**
5. **别用「改后缀/塞 512 字节尾巴」绕蓝奏云限制并当默认行为**。LanZouCloud-API 这类方案会污染文件内容（纯文本直接损坏）——资源管理器复制出去的文件「莫名损坏」比「拒绝上传」恶劣得多。绕限制只能做成显式 opt-in 子命令，永不进 WebDAV 路径。
6. **别嵌 JS 引擎跑夸克 sign**。goja 是第三方依赖，违背零依赖；sign 是纯字符串运算，Go 直译 + 单测锁向量即可。同理别引任何夸克/蓝奏 SDK。
7. **别逆向夸克 App 私有协议**。只跟网页版接口走；App 协议换得快、风控重，网页版是社区已验证的最低风险面。

**git 托管类**
8. **别手写 git 协议/packfile，别引 go-git**。go-git 违背零依赖；手写 packfile 读写（delta 编码、smart HTTP、receive-pack）是几周级深坑，换来的能力 git.exe 一个子进程就有。真需要 git 语义就显式声明运行时依赖调 git.exe（P8），但那是 opt-in 不是默认。
9. **别默认开写路径**。每次写一个 commit、无冲突处理界面，Explorer 里批量操作会制造灾难性提交历史。git 主机的正经写工作流就是 git 本身，挂载写入只配处理「零散小改动」。
10. **别把 token 拼进 URL 或 query**。私有仓 raw 下载走 Header（`Download.Header` 机制现成）。日志、错误信息里同样不得出现 token。
11. **别用 Contents API 逐目录列大仓库**（1000 文件/目录上限会静默截断），一律 trees recursive，逐目录只做兜底。
12. **别实现「force push / 删库 / 历史改写」类操作**，WebDAV 层想都不要想。
13. **别让 GitHub 后端无代理裸跑重试**。网络不通时快速失败+提示，watchdog 里静默重试只会刷日志+烧配额。
14. **别匿名跑 GitHub API**（60 req/h 没法用），无 token 直接拒绝服务。
15. **别用 OneDrive 旧 WebDAV 端点（`d.docs.live.net`）**。非官方支持路径、认证混乱且随时可能关停；Graph API 是唯一正道。
16. **别混淆华为两套产品**：云空间（消费者，Drive Kit）与 KooDrive（政企）API、鉴权、计费完全不同；也别把「上传后 mtime 变化」当 bug 修——Drive Kit 不支持自定义修改时间，是平台行为。

## 9. 分期实施

**P0 — 抽象重构（纯重构，零行为变化）**
- 建 `backend.go` 接口；`panfs.go→davfs.go` 泛化持 `Backend`；百度实现 `backend_baidu.go` 包住 panapi；`Entry` 统一；watchdog 间隔可配置。
- CLI 不加新参数，默认仍单百度。
- 验收：`net use B:` 下 PROPFIND/读/写/删/改名/大文件 Range 全链路回归；`go build` 产物大小不涨超过 5%；现有 autostart.cmd 无感。
- 这一步**必须单独成次提交**，是整个方案里风险最高的一步（动了在产链路），不和任何新功能混在一起。

**P1 — Gitee 后端（只读）**：login + 仓库列表 + 全树缓存 + raw 读。先做它因为国内直连零网络变量、官方 API 契约稳，最适合当抽象层的第一个新后端试金石。
验收：`ls /gitee/` 列出仓库；`/gitee/{repo}/` 与网页文件树一致；下载文件与网页 raw 逐字节一致；Range 续传可用；trees 缓存生效（重复 ls 零 API 请求）。

**P2 — GitHub 后端（只读 + 代理）**：同 P1 加代理支持与 `/rate_limit` probe。
验收：走代理后同 P1 全项；断代理时报错清晰不挂死；5000/h 配额下正常使用（trees 模式每小时请求个位数）。

**P3 — OneDrive 后端（只读）**：`bdpan onedrive login`（Azure 应用注册 + OAuth 授权码流，本地收跳转）；List/Stat/ResolveDownload；写路径报「未启用」。排在 git 两家之后，因为官方契约同样稳，且多一步 Azure 应用注册。
验收：`ls /onedrive/` 与网页一致；下载内容逐字节一致；Range 续传可用；`Retry-After` 退避生效；断代理/断网报错清晰。

**P4 — 夸克后端（读路径）**：`bdpan quark login`；List/Stat/ResolveDownload/Delete/Move/Mkdir；写路径报「未启用」。
验收：`ls /quark/` 与官网一致；下载 MD5 与官网一致；Range 续传可用；30s 内连续 50 次列目录不被 429（缓存生效）。

**P5 — 蓝奏云后端（读 + 受限写）**：`bdpan lanzou login`；List/ResolveDownload；Mkdir/Delete/Move 按网页接口支持度做；Upload 做 100MB/后缀前置校验，超限报清晰错误。
验收：列表与 mydisk.php 一致；下载直链可用；>100MB PUT 返回明确错误而非挂死。

**P6 — 华为云空间后端（Drive Kit，只读先行）**：`bdpan huawei login`（OAuth 网页流）；List/Stat/ResolveDownload/文件名前置校验。排在蓝奏云之后，因为多一道开发者账号建应用的门槛，且「会员模式」账号限制需先实测。
验收：`ls /huawei/` 与云空间网页/客户端一致；下载 SHA256 校验通过；文件名非法字符的 PUT 报明确错误；限速退避生效。

**P7 — 各家写路径（opt-in，逐家独立）**：GitHub（PUT + Git Data 聚合提交）；Gitee（逐文件 PUT，批量接口实测）；OneDrive（PUT + upload session，conflictBehavior=fail）；夸克上传；蓝奏云上传；华为上传（分片续传）。
进入条件：对应家读路径稳定运行 ≥2 周、无风控/配额事故。验收：GitHub/Gitee 网页能看到 commit 且冲突场景报错而非覆盖；OneDrive 大文件分片可断点续传；夸克上传无风控误伤；蓝奏云上传全部走前置校验。

**P8 —（可选）git.exe 同步模式**：`--git-mode` 启用，本地浅克隆工作树直通 DavFS，写=commit+push。仅在 P7 的 API 写路径不够用时评估。

**P9 — 双活镜像层 MVP（§12，进入条件：≥2 个后端读路径已上线）**：`MirrorBackend` 组合后端——写 WAL 镜像、读健康分故障转移、删除墓碑、`bdpan mirror status/check/failtest`。可与 P3-P6 并行开发，验收以两家真实后端在线为准。
验收：任一节点 failtest 离线后，`/vault/` 读写照常；写后 kill 进程重启，WAL 回放补传无丢失；删除在离线节点重连后不复活（墓碑生效）；`mirror check` 报告全组一致。

**P10 —（可选）镜像增强**：同 provider 多账号实例（`baidu@work`/`baidu@home`，凭据文件按实例后缀拆分）；镜像策略字段（大文件延迟镜像等，默认仍全镜像）；IPv6 优先探测；「占位符」语义文档化（见 §12.8：WebDAV 天然按需取流，只需 LRU 缓存参数）。

## 10. 事实核对记录与不确定项

### 10.1 核对记录（2026-09-30 第二轮，七家全覆盖）

| 提供方 | 关键论断 | 核对结果 | 来源 |
|---|---|---|---|
| 百度 | 接口路线/参数/坑（README:49-59 全部） | **第一手证据**：本仓库已上线代码的踩坑实录，无需外部核对 | 本仓库 README |
| 夸克 | 无官方网盘 API | **已核实**：`open.quark.cn` 是小程序开发者平台，无网盘文件 API；第三方问答（2026-04）确认无公开 OAuth/接口文档，「Agent 接入」是平台内嵌能力不是公开 API | open.quark.cn、CSDN 问答 |
| 夸克 | 列目录走 file/sort | **已确认**：`GET drive-pc.quark.cn/1/clouddrive/file/sort`，Cookie+UA+Referer，`pr=ucpro&fr=pc`，`_page/_size` 分页，task 轮询收尾 | 腾讯云社区实测代码（2025） |
| 蓝奏云 | 普通版单文件 ≤100MB、优享 500MB；格式黑名单；无 API | **双来源一致**（Alist 驱动事故文 + LanZouCloud-API README），维持 | 第一轮检索 |
| GitHub | Contents ≤100MB（>1MB 读须 raw 媒体类型）、目录 1000 上限、5000 req/h、Git Data 可写 | **官方文档直接确认** | docs.github.com、github.blog/changelog |
| Gitee | 免费版 500MB/50MB/5GB；Git Data 写缺失 | **已交叉确认**：配额为官方帮助中心；Git Data 仅 GET blobs/trees（掘金+博客园独立两源一致）；**新发现** `POST /v5/.../commits` 批量提交接口（待实测） | help.gitee.com、juejin/cnblogs、go-gitee SDK |
| OneDrive | Graph 全官方；>4MB 走 upload session（320KiB 倍数、断点续传、250GB）；conflictBehavior 三态；限速 Retry-After | **已确认**（Graph 生态文档多方一致）；rclone OneDrive 后端为完整先例 | Microsoft Graph 文档生态、rclone |
| 华为云空间 | **有官方 REST API**（Drive Kit，`driveapis.cloud.huawei.com.cn/drive/v1`）；OAuth 官方流程；分片续传；50GiB；SHA256；文件名字符限制 | **二轮修正**：初判「无 API」是错的——rclone huaweidrive 后端 + HMS 官方文档双重实证；另注意「新服务模式仅会员可用云盘」的账号侧限制待实测 | developer.huawei.com、rclone.org/huaweidrive |

**修正带来的排期变化**：华为云空间从「预期最难、可能放弃」上调为「官方 API、中低难度」，但保留开发者账号门槛与会员模式两个实测前提，排在蓝奏云之后。

### 10.2 遗留不确定项（实施前需实测验证）

**云盘类**
- 夸克 cookie 当前必需字段集合：以实施当天抓包为准，社区口径不一，不预设。
- 夸克限速具体阈值（社区说 ~30 req/min）：按最保守值设节流，实测后放开。
- 蓝奏云列表接口当前返回结构：以实施当天 mydisk.php 抓包为准；普通版/优享版结构分歧则按账号类型分支。
- 蓝奏云直链是否对 Referer/UA 有校验：影响 `Download.Header` 内容。
- OneDrive `graph.microsoft.com` 大陆可达性：决定是否与 GitHub 共用 `--proxy` 通道；个人版无世纪互联通道，别指望国内直连优化。
- OneDrive 个人 MSA 是否支持设备码流：不支持就走授权码流（localhost 收跳转，rclone 模式，已验证可行）。
- 华为 Drive Kit 个人开发者建应用的实际审核门槛（是否需实名/审核周期）。
- 华为「云空间新服务模式仅会员可用云盘」：直接用目标账号实测 Drive Kit 授权后能否列目录，这一条决定 P6 是否成立。
- 华为 API 速率限制阈值：按 rclone 同款指数退避实现，实测后调参。

**git 托管类**
- **Gitee API 速率限制**：官方未公开明确数值，按「trees+raw 缓存后每小时请求个位数」的用量大概率无虞，实测确认；有限流按 429 退避。
- **Gitee 私有仓 raw URL 鉴权**：对私有仓是否需要 token Header，P1 实测定 `ResolveDownload` 的 Header 集。
- **GitHub trees recursive 上限的具体阈值**（条目数/响应体积）触发回退的实测边界。
- **raw.githubusercontent 大陆可用率**：决定 GitHub 后端是「代理可选」还是「无代理直接提示不可用」。
- Gitee 未来是否补 Git Data 写接口：补了就把聚合提交对 Gitee 打开，接口面留好。

**镜像层**
- **七家 mtime 可靠性矩阵**：逐家实测「WebDAV PUT 后各节点返回的 mtime 是否与写入值一致」（华为已知不支持自定义 mtime、蓝奏云存疑）——直接决定 §12.7 冲突判定能否用「新者胜」。
- 同 provider 多账号（P10）：两家百度账号的 cookie 并存与限速配额是否独立，实测确认。
- WAL 与各后端并发限制的协调：全局上传并发 vs 每节点并发上限（夸克 30req/min 这类硬限怎么分摊）。

## 11. 风险与止损

- **逆向接口无契约**（夸克/蓝奏）：随时可能变。止损：后端文件按家隔离，一家坏修一家；watchdog 探测失败自动清缓存已有（panfs.go:62-91），再补「单后端降级」（某家连续失败时在列表里标注离线而非整个挂载点报错）。
- **风控误伤账号**：默认缓存 TTL 保守、写路径默认关闭、限速节流内建；出现风控立即回退只读。
- **大陆网络不可控**（GitHub/OneDrive）：若代理方案仍不稳，这两家降级为「有网就挂」，Gitee/华为独立可用，互不牵连。
- **华为账号侧限制**：若实测确认目标账号因会员模式无法用 Drive Kit，P6 直接砍掉，止损成本≈0（此阶段尚未写代码）。
- **镜像写放大**：每写一份流量×N、配额消耗×N——镜像组默认只挂小体积工作集（配置/文档），别把 50GB 视频库拖进来；组容量受最小节点约束。
- **WAL 积压/重连风暴**：节点长时间离线+大量变更，重连后增量同步可能持续数小时——同步限速内建，状态在 `mirror status` 可见，必要时人工 `mirror sync --pause`。
- **镜像脑裂**（两端离线期间各改同一文件）：无法避免，靠隔离区兜底（§12.7），不自动裁决。
- **P0 重构回归翻车**：提交粒度控制 + 回归清单（§9 P0 验收）兜底；最坏情况 revert 单个提交即恢复现网。

## 12. 弹性双活镜像层（MirrorBackend，可选顶层能力）

需求来源：用户的「弹性双活镜像方案」文字框架（2026-09-30）。本章是对它的工程化落地与修正——**采纳其单入口/写镜像/读故障转移/三级缓存/最终一致性骨架，修正其中与现实的四处冲突**。

### 12.1 定位：镜像层是一个「组合 Backend」

镜像层不是新的协议对接，而是实现同一个 `Backend` 接口的组合体：内部持有 N 个子后端，对上伪装成一块盘。插入位置在通用层之下、各家后端之上，因此**天然 provider 无关**——未来任何新后端自动可入组，满足「禁止硬编码网盘名称」的约束；provider 特有能力（秒传、可靠 mtime）继续走能力位接口。

```
WebDAV 通用层(DavFS) → MirrorBackend → [baidu, onedrive, gitee, ...] 各子 Backend
```

### 12.2 对框架的四处修正（不照单全收的部分）

1. **「立即返回成功 + 后台异步上传」与「不允许数据丢失窗口」互斥**。异步镜像必有窗口（确认成功后、上传前本地盘损坏=丢）。工程解法不是否认窗口，而是把它收敛到可恢复：**上传队列写 WAL（fsync 落盘）**，丢失窗口从「进程崩溃就丢」缩小为「本地盘也坏了才丢」。完全同步双写会让 Explorer 的保存操作阻塞在所有网盘的上传完成上，体验不可接受——快确认 + WAL 是正确取舍。
2. **「毫秒级切换」在 WebDAV 链路上不成立**。成立的是**请求级故障转移**：当前请求超时/429/5xx 立即换下一健康节点重试，用户看到的是该次请求变慢而不是 I/O 报错；挂载会话不断。
3. **「保留时间戳最新的版本」对 mtime 不可信的节点会选错**（华为不支持自定义 mtime、蓝奏云时间存疑）。判定顺序改为：hash 相等→一致；hash 不等且节点 mtime 可信→新者胜；**判不出→双方进隔离区，不自动裁决**。
4. **「云端缓存（秒传/去重）」只有百度具备**。实现为可选能力位接口（`RapidUploadBackend`，复用 §5.1 HashingBackend 思路），有就秒传、没有就正常传，不作为镜像层依赖。

另：框架的「占位符（Files On-Demand）」在 WebDAV 挂载下**天然成立**——所有云端文件本来就不落本地、打开才拉流；LRU 磁盘缓存 + 常驻元数据就是等价物，无需额外开发（P10 只做缓存参数文档化）。

### 12.3 配置与挂载

```jsonc
// ~/.bdpan/mirror.json (0600)
{
  "groups": [
    {
      "name": "vault",
      "nodes": ["baidu", "onedrive", "gitee"],   // 引用已 login 的后端名
      "policy": "full",                           // v1 仅 full(全镜像); 预留: delayed/hybrid
      "disk_cache_gb": 2,                         // 本地 LRU 缓存上限
      "upload_concurrency": 3,                    // 单节点上传并发
      "retry_backoff": ["1m", "5m", "30m", "2h"]  // 可调,封顶后保持
    }
  ]
}
```

```
bdpan webdav --mounts mirror:vault
:: /vault/ 即镜像组根; 未入组的后端仍可单独挂 /onedrive 等
```

默认策略 v1 只有全镜像（框架的「媒体文件主存+备存元数据」破坏故障转移读，仅作字段预留，见 §12.9）。

### 12.4 写入路径（WAL 镜像）

1. 用户 PUT → 通用层已落本地缓冲（`~/.bdpan/tmp`，现有机制）。
2. MirrorBackend 追加 WAL 记录（op/path/来源/临时文件路径，**fsync**）→ **立即返回成功**。
3. 后台 worker 对每个健康子后端执行 Upload（并发数可配）。
4. 逐节点校验：hash 优先（百度 content-md5、OneDrive/华为 SHA256、GitHub blob sha、夸克 md5），蓝奏云等无 hash 节点用 size 兜底。
5. 全部成功 → 删 WAL 记录、置该路径 synced 掩码；单节点失败 → 指数退避重试（曲线可配），连败标记节点 degraded（读降权，写继续排队）。
6. 进程崩溃/断电 → 重启后 WAL 回放补传。**已确认的写不丢**（除非本地盘损坏）。

### 12.5 读取路径（三级缓存 + 健康分故障转移）

- L1 内存：元数据/目录缓存（已有，panfs.go:24 TTL 机制）。
- L2 本地磁盘：LRU 内容缓存（新，容量可配，保留元数据便于重建）。
- L3 云端：缓存未命中时**不并行探测所有节点**（配额爆炸，见 §12.9），按健康分选主节点：健康分 = EMA 延迟 + 近期错误率 + 限速状态（429 计数）被动积累；流中失败/超时/429 → 通用层重调 `ResolveDownload`，MirrorBackend 换下一节点返回新直链——这就是「读故障转移」，用户不看到错误。
- 下载完成后异步低优先级比对其它节点 size/hash 一致性（元数据级，不拉内容）。

### 12.6 删除/改名与墓碑（框架遗漏的关键件）

写镜像只覆盖新增/修改。**删除/改名若只打到在线节点，离线节点重连后会把文件同步回来（僵尸文件）**。因此 Delete/Move 同样写 WAL 墓碑记录；节点重连后处理顺序：**先回放墓碑 → 再做增量同步**。墓碑只在组内生效，不动组外。

### 12.7 节点健康、离线与重连增量同步

- 心跳 = 各后端 Probe（间隔按后端配置，§5.1）；连续 3 次失败 → 离线，读路由剔除、写操作挂入 WAL 等待。
- 每节点维护清单快照（path→size/hash/mtime，定期刷新）；重连后：回放墓碑 → diff 快照与现网 → 补镜像离线期间的变更 → 更新快照。
- 完全不可恢复（封号/服务停止）：保留其余节点与 WAL，`mirror status` 明确报「节点永久失联，请更换」，停止退避重试。

### 12.8 冲突与隔离区

- 检测时机：重连增量同步、后台一致性扫描、写前 size+hash 比对。
- 判定：hash 相等→一致；hash 不等且 mtime 可信→新者胜、旧者进隔离区；mtime 不可信→**双方都进隔离区**。
- 隔离区：`~/.bdpan/quarantine/<组>/<时间戳>-<节点>/`，同时在 `/vault/.quarantine/` 虚拟目录可见，人工恢复或删除；`mirror check` 报告冲突清单。
- 单机单进程语义（§3 非目标）：多个客户端同时写同一挂载点不做分布式锁，冲突一律走隔离区。

### 12.9 镜像层反模式（这条路别走）

1. **别「并行向所有节点请求元数据再挑最快」**——框架原文如此，但夸克 ~30 req/min 的限速会当场爆炸，且纯属浪费；用被动健康分。
2. **别把 WAL 放内存**——必须 fsync 落盘，否则快确认的全部意义归零。
3. **别在镜像层写 if node=="baidu"**——秒传、可靠 mtime 等能力一律走接口能力位。
4. **别默认启用「主存+备存元数据」混合策略**——备节点缺文件=故障转移读直接失效；v1 全镜像，策略字段只预留。
5. **别让一致性扫描全量拉内容**——默认 size+hash 元数据级比对，`--deep` 才拉流。

### 12.10 交付物清单（对应框架「交付物标准」）

| 框架要求 | 本方案落地 |
|---|---|
| 可执行挂载命令 | `bdpan webdav --mounts mirror:vault --addr 127.0.0.1:5245`（与普通后端同一入口，同一 Basic Auth） |
| 系统服务配置 | 沿用现有 autostart.cmd（webdav 进程即服务，HKCU Run 键已有），不新增系统服务 |
| 健康检查 | `bdpan mirror status`（组/节点/待同步/降级/隔离区计数）；`bdpan mirror check [--deep]`（一致性扫描，deep 逐文件 hash） |
| 故障切换测试 | `bdpan mirror failtest --node <name>`：把节点标记为离线模拟宕机，验证读写路由到剩余节点；恢复真实网络后自动重连 |
| 禁止硬编码 | 镜像层零 provider 判断（组合 Backend）；节点列表、并发、缓存容量、退避曲线全部来自 mirror.json/命令行 |
| 环境适配 | Windows 继续走 WebClient/RaiDrive 已验证链路（不自动装 WinFsp，非目标）；IPv6 优先探测列为 P10 可选项；代理复用 `--proxy`（§7.5） |
