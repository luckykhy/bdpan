# bdpan GitHub + Gitee 挂载方案（本地文件系统）

状态：提案（未实施） · 日期：2026-09-30
前置：`docs/multi-provider-mount.md` 的 P0（`Backend` 窄接口抽象）。
一句话结论：**GitHub/Gitee 走「官方 API 直挂」——两家都有公开 API，是全部候选后端里风险最低的两个；但它们是 git 托管不是网盘，v1 默认只读，写路径 opt-in。绝不为它们手写 git 协议。**

---

## 1. 先说清楚：git 主机 ≠ 网盘

挂网盘，Backend 是「无状态文件 CRUD」；挂 git 托管，对象是「版本化的提交树」，有三个语义错位必须在设计期承认：

1. **git 没有空目录**。`Mkdir` 在 git 里不产生任何东西——目录只是文件的路径前缀。资源管理器/挂载客户端的「先建目录再写文件」流程可以兼容（Mkdir 记成虚拟成功），但「建了个空文件夹」这种用户操作在远端根本不存在。
2. **每次写 = 一个 commit**。WebDAV PUT 直通 git 提交，批量复制 20 个文件就是 20 个 commit（GitHub 可用 Git Data API 聚合，Gitee 做不到，见下）。没有 merge、没有冲突界面。
3. **历史不可变**。改名/移动 = 新 commit，不是 rename 操作；删文件也只是新 commit。`RemoveAll` 到 `/` 顶部要拦死。

所以本方案的定位：**给「浏览、读取、零散改几个文件」用的文件系统视图**，不是替代 git 工作流。要正经写代码，`git clone` 仍是正解——这条会在反模式里重申。

## 2. 两家硬事实（官方文档/配额，非社区猜测）

| | GitHub | Gitee（社区版/免费） |
|---|---|---|
| 列目录 | Contents API **单目录上限 1000 文件**，超限须用 Git Trees API `?recursive=1`（一次调用整棵树） | API v5 无此约束；trees 接口同样支持 `recursive=1` |
| 文件读取 | Contents API 读写均支持 ≤100MB；**>1MB 的读必须带 `Accept: application/vnd.github.raw` 媒体类型**；>100MB 不支持 | raw 获取支持最大 100MB；Contents CRUD（POST/PUT/DELETE）齐全 |
| **写路径关键差异** | **Git Data API 完整可写**：blob→tree→commit→更新 ref 四步，可聚合多文件为一个原子 commit | **Git Data API 只读**（官方仅开放 blobs/trees 的 GET）——写只能逐文件 Contents API，**无法聚合原子提交** |
| 平台配额 | 单文件 100MB 硬限；>50MB 警告 | **单仓库 500MB、单文件 50MB、用户总容量 5GB**，超限 push 直接被拒 |
| 认证 | Fine-grained PAT，权限位 `Contents: read`（读）/ `read+write`（写）；认证后 **5000 req/h** | 私人令牌（个人设置→私人令牌，scope: user_info + projects） |
| 大陆网络 | api.github.com / raw.githubusercontent.com **不稳定，需要代理** | 国内直连，快且稳 |

Gitee「Git Data 只读」是本方案最大的单点约束：它使「多文件原子写」在 Gitee 上不可实现，也强化了「v1 只读」的决策。

## 3. 挂载拓扑与 Backend 适配

复用 `multi-provider-mount.md` §4.1 的 `Backend` 接口，GitHub/Gitee 是第 4、5 个后端，进同一个虚拟根：

```
bdpan webdav --mounts baidu,quark,lanzou,github,gitee
/github/{owner}/{repo}/{path}     # 根 = 仓库列表(自己的仓库)
/gitee/{owner}/{repo}/{path}
```

接口映射：

| Backend 方法 | GitHub/Gitee 实现 |
|---|---|
| `List("/")` | 仓库列表：GitHub `GET /user/repos`(per_page=100 翻页)；Gitee `GET /v5/user/repos`。支持 `--github-repos` / `--gitee-repos` 白名单参数筛选，不填列全部 |
| `List("/repo/...")` | **Git Trees API `recursive=1` 一次拉全树**，按 (repo, tree_sha) 缓存；后续 List/Stat 全走内存树，不再请求网络 |
| `ResolveDownload` | raw 直链 + 必需头：GitHub `raw.githubusercontent.com/{owner}/{repo}/{branch}/{path}`（私有仓带 `Authorization: Bearer <PAT>` 头，**token 走 Header 不进 URL**）；Gitee `gitee.com/{owner}/{repo}/raw/{branch}/{path}`。TTL = 树 sha 变更前有效 |
| `Mkdir` | 返回成功但不发请求（虚拟目录；写文件时路径前缀自然带出）。实现注释里必须写明这是 git 语义，防后人「修复」 |
| `Upload` | GitHub: Contents PUT（≤100MB）；Gitee: Contents PUT（≤50MB）。更新前先取文件 sha（409 冲突处理见 §5） |
| `Delete` | Contents DELETE |
| `Move` | v1 返回「不支持」而不是伪装成删+建（大文件移动会双倍流量+两个 commit，得不偿失） |
| `Probe` | GitHub `GET /rate_limit`（不占 5000 配额）；Gitee `GET /v5/user`。**watchdog 间隔按后端放宽到 5min**——API 主机没必香 30s 探一次 |

大树兜底：GitHub trees recursive 超 ~100k 条目/7MB 响应会失败，回退为逐目录 Contents 调用（记住 1000 文件/目录上限），只对超大仓库触发。

## 4. 读路径（v1 主体）

1. 首次访问某仓库：trees recursive 拉全树 → 内存树缓存（TTL 5min，watchdog 清缓存机制复用）。
2. 文件读：ResolveDownload 拿 raw URL → 通用层 Range 拉流（raw.githubusercontent 支持 Range，断点续传免费获得）。
3. 仓库刷新：TTL 过期后下次 List 重新拉树；树 sha 变了，直链缓存随之失效。

不建本地磁盘缓存（v1）：raw 拉流已经够快，本地缓存引入一致性问题，等真有性能诉求再说。

## 5. 写路径（opt-in，`--enable-git-write` 才开启）

默认关闭。开启后：

- **GitHub**：默认逐文件 Contents PUT；同一文件 N 秒内的重复写去重（debounce）。进阶：多文件聚合走 Git Data API 四步（blob→tree→commit→ref），把一批 PUT 合成一个原子 commit——只有 GitHub 能做，Gitee 没有此接口。
- **Gitee**：逐文件 Contents PUT，**不做聚合**（做不了），commit message 自动生成 `bdpan(webdav): update <path> at <time>`。
- **冲突策略**：更新时带旧 sha，远端已变则 409/400 → **重取 sha 重试一次；再失败就报错，绝不静默覆盖远端**。force-push、历史改写在 WebDAV 层永久禁用。
- **前置校验**：GitHub >100MB、Gitee >50MB 的 PUT 直接报明确错误（平台会拒，提前拒省流量）。

## 6. 网络：大陆现实问题

- **Gitee**：直连，无特殊处理。
- **GitHub**：api.github.com 与 raw.githubusercontent.com 在大陆时通时断。bdpan 的 `internal/panapi/httpclient.go` 自建 transport，需**显式启用 `http.ProxyFromEnvironment`** 并在 `bdpan webdav` 加 `--proxy` 参数（用户侧配 `HTTP_PROXY` 或启动参数）。GitHub 后端单独用带代理的 client，不影响百度/夸克等直连后端。
- GitHub 后端对连接失败要有清晰报错（提示检查代理），而不是 watchdog 里无限重试刷屏。

## 7. 凭据与配置

```
~/.bdpan/github.json   # {"token": "github_pat_..."}  0600  权限位: Contents:read
~/.bdpan/gitee.json    # {"token": "..."}             0600  scope: user_info projects
```

```
bdpan github login --token ...
bdpan gitee login --token ...
```

与百度/夸克/蓝奏云同一模式：各家独立文件、0600、互不影响。v1 只读授权——**token 权限位按期给**：先发 `Contents:read`，启用写路径时再换 `read+write`，最小权限不过夜。

## 8. 分期实施

**P0** = multi-provider-mount.md 的抽象重构（前置，不重复展开）。

**P1 — Gitee 后端（只读）**：login + 仓库列表 + 全树缓存 + raw 读。先做它因为国内直连零网络变量，最适合当抽象层的第一个新后端试金石。
验收：`ls /gitee/` 列出仓库；`/gitee/{repo}/` 与网页文件树一致；下载文件与网页 raw 逐字节一致；Range 续传可用；trees 缓存生效（重复 ls 零 API 请求）。

**P2 — GitHub 后端（只读 + 代理）**：同 P1 加代理支持与 `/rate_limit` probe。
验收：走代理后同 P1 全项；断代理时报错清晰不挂死；5000/h 配额下正常使用（trees 模式每小时请求个位数）。

**P3 — 写路径（opt-in）**：Gitee 逐文件 PUT；GitHub PUT + Git Data 聚合提交。
验收：编辑文本文件 → GitHub/Gitee 网页能看到 commit；冲突场景（远端先行变更）报错而非覆盖；>50MB(Gitee)/>100MB(GitHub) 前置拒绝。

**P4 —（可选）git.exe 同步模式**：`--git-mode` 启用，本地浅克隆工作树直通 DavFS，写=commit+push。语义最完整但引入 git.exe 运行时依赖 + push 网络不稳，仅在 P3 写路径不够用时再评估。

## 9. 反模式清单（这条路别走）

1. **别手写 git 协议/packfile，别引 go-git**。go-git 违背零依赖；手写 packfile 读写（delta 编码、smart HTTP、receive-pack）是几周级深坑，换来的能力 git.exe 一个子进程就有。真需要 git 语义就显式声明运行时依赖调 git.exe（P4），但那是 opt-in 不是默认。
2. **别默认开写路径**。每次写一个 commit、无冲突处理界面，Explorer 里批量操作会制造灾难性提交历史。git 主机的正经写工作流就是 git 本身，挂载写入只配处理「零散小改动」。
3. **别把 token 拼进 URL 或 query**。私有仓 raw 下载走 Header（Backend.Download.Header 机制现成）。日志、错误信息里同样不得出现 token。
4. **别用 Contents API 逐目录列大仓库**（1000 文件/目录上限），一律 trees recursive，逐目录只做兜底。
5. **别实现「force push / 删库 / 历史改写」类操作**，WebDAV 层想都不要想。
6. **别让 GitHub 后端无代理裸跑重试**。网络不通时快速失败+提示，watchdog 里静默重试只会刷日志+烧配额。
7. **别匿名跑 GitHub API**（60 req/h 没法用），无 token 直接拒绝服务。

## 10. 不确定项（实施前实测）

- **Gitee API 速率限制**：官方未公开明确数值，按「trees+raw 缓存后每小时请求个位数」的用量大概率无虞，实测确认；若有限流按 429 退避。
- **Gitee 私有仓 raw URL 鉴权**：网页 raw 直链对私有仓是否需要 token Header，P1 实测定 ResolveDownload 的 Header 集。
- **GitHub trees recursive 上限的具体阈值**（条目数/响应体积）触发回退的实测边界。
- **raw.githubusercontent 大陆可用率**：决定 GitHub 后端是「代理可选」还是「无代理直接提示不可用」。
- Gitee 未来是否补 Git Data 写接口：补了就把 P3 的聚合提交对 Gitee 打开，接口面留好。

## 11. 与整体路线的关系

- 依赖：multi-provider-mount.md **P0 完成后随时可插队**——官方 API 后端风险最低，适合用来验证抽象层，优先级可以排到夸克之前（P1/P2 都做完也花不了夸克 P1 的工时）。
- 拓扑不变：还是一条 WebDAV、一个 B: 盘，`/baidu /quark /lanzou /github /gitee` 五个一级目录。
- 止损：GitHub 大陆网络不可控——若代理方案仍不稳，GitHub 后端降级为「有网就挂」，Gitee 独立可用，互不牵连。
