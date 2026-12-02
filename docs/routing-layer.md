# bdpan 多后端挂载路由层方案（P0.5）

状态：提案（未实施） · 日期：2026-09-30
前置：`docs/multi-provider-mount.md` 的 P0（`Backend` 窄接口抽象）已完成并合入。
一句话结论：**在不动 `DavFS`/`Backend` 的前提下，加一层 provider 无关的 `RouterFS`（webdav.FileSystem 装饰器），按首段路径把多个后端挂到同一虚拟根 `/baidu/ /gitee/…`；不带 `--mounts` 且仅百度时逐字节向后兼容。这是接入任何第二家的真正地基，且纯 Go、可离线端到端验证。**

---

## 1. 为什么现在做这块（现状对齐）

已完成（本仓库实测）：
- **P0 抽象重构**：`webdavsrv` = `backend.go`(Entry/Download/Backend/HashingBackend/AuthExpiredReporter/QuotaBackend) + `davfs.go`(DavFS 持 Backend) + `davfile.go` + `backend_baidu.go` + `prefetch.go`。CLI 默认单百度、无前缀。
- **写路径修复**：`newWriteFile` 初始化 `contentMD5.h`（消除百度 PUT nil panic）。
- **quota 上报**：`QuotaBackend` → 根 PROPFIND 注入 RFC 4331 属性。
- **挂载改用 RaiDrive/Dokan**：实测 MiniRedir(`net use`) 无视 quota、只镜像本地盘；RaiDrive 读真实 2T。autostart.cmd 已去掉 MiniRedir 映射。

当前 `webdavsrv` 只有 `backend.go` + `backend_baidu.go`；**没有**多挂载路由、各家独立凭据、login 子命令、第二家后端、镜像层。P0 当时故意保持单百度无前缀。要挂第二家，必须先有路由层——这就是 P0.5。

## 2. 目标

1. 一条 WebDAV 服务同时暴露多个后端：虚拟根 `/baidu/`、`/gitee/`…，按**首段路径**分发（§multi-provider-mount 5.3）。
2. 完全向后兼容：不带 `--mounts` 且只有百度时，行为与现在逐字节一致（无前缀、RaiDrive 配置不动）。
3. provider 无关：路由层不认识具体家，只把"已登录后端"按名字挂上；新后端零改路由代码即可入列（对齐反模式 §8.2：通用层不得出现 `if provider==xxx`）。
4. 补齐各家独立凭据存储（§5.4）+ `login/whoami` 命令骨架（百度迁移进来，其余家随各自后端落地）。

## 3. 核心设计：`RouterFS`（webdav.FileSystem 装饰器，不是 Backend）

保持 `DavFS` 不动。新增 `RouterFS` 实现 `webdav.FileSystem`，内部 `map[string]*DavFS`（每后端一个独立 DavFS，各自缓存/watchdog/quota），按路径首段路由：

```
webdav.Handler → RouterFS → { "baidu": *DavFS, "gitee": *DavFS, ... }
```

- 请求 `/gitee/a/b.txt` → 剥掉首段 `gitee` → 以 `/a/b.txt` 调该后端 DavFS（其自身再套 Root）。
- 根 `/` 的 PROPFIND：合成一层"仅列出已登录后端名"的虚拟目录（不落任何后端）。
- 单百度兼容模式：`RouterFS` 退化为直接透传（无前缀），或仍走裸 `DavFS`，用一个开关区分。

## 4. 新增/改动文件

| 文件 | 作用 |
|---|---|
| `internal/webdavsrv/routerfs.go`（新） | `RouterFS`：首段路由、虚拟根合成、depth-1 写保护 |
| `internal/webdavsrv/registry.go`（新） | 后端工厂：`name → 构造 Backend`（读凭据→建后端；未登录则不挂） |
| `internal/config/creds.go`（新） | 通用各家凭据读写：`~/.bdpan/<provider>.json` 0600，独立文件（§5.4） |
| `internal/cli/webdav.go`（改） | 加 `--mounts`（默认=全部已登录；空/单百度=无前缀兼容）；装配 RouterFS |
| `internal/cli/mount.go`（新） | `bdpan <provider> login/whoami` 通用子命令骨架；百度 `login/oauth` 迁到同一凭据层 |

## 5. 关键取舍与坑（先定死，避免返工）

1. **虚拟根只读**：depth-1 的 `Mkdir/RemoveAll/Rename`（想新建/删一个"后端目录"）一律拒绝并给明确错误；只有 `/provider/...` 之下才可写。
2. **路径剥离正确性**：`webdav.Handler` 传进 FileSystem 的是完整 URL 路径；`RouterFS` 必须一致地剥/加 provider 段——含 PROPFIND Depth、以及 MOVE 的 `Destination` 头目标路径也要重解析到同一后端。
3. **LockSystem**：仍用共享 `MemLS`，按完整路径加锁即可，无需改。
4. **凭据失效降级**：某后端实现 `AuthExpiredReporter` 时，其子树根仍显示提示文件（沿用现有机制，天然按后端隔离）。
5. **quota**：`RouterFS` 根不报 quota（聚合视图）；各家子目录 quota 由其自身 DavFS 在 `/provider/` 的 PROPFIND 上报（DeadPropsHolder 已具备）。
6. **watchdog**：每个子 DavFS 独立 `StartWatchdog`，间隔按后端类型（云盘 30s / API 主机 5min）。

## 6. 验收（全部可离线，用 fake backend + httptest，像 P0 那样）

- `--mounts` 挂两个内存后端：`PROPFIND /` 恰好列出两者；`/a/…`→A、`/b/…`→B 的 List/Stat/OpenFile(读带 Range)/PUT/Mkdir/RemoveAll/Rename 全对；跨后端隔离。
- depth-1 写保护：对 `/` 或 `/newprovider` 的 Mkdir/删除被拒。
- 向后兼容：不带 `--mounts` 且仅百度 → 无前缀，现有 5 个 P0 测试仍全过。
- `go build/vet/test` 全绿；产物增幅 <5%。
- 迁移百度凭据到 `config/creds.go` 后，`bdpan webdav` 与 RaiDrive 挂载不受影响（真机 curl 复验 5245 根 PROPFIND + quota）。

## 7. 风险与止损

- 纯新增装饰层 + CLI 装配，**不动 `DavFS`/`Backend`/`backend_baidu`**，回归面小；最坏 revert 这一提交即回单百度。
- 与在服 5245 解耦：默认单百度路径不变，只有显式 `--mounts` 才启用路由。
- 独立成一次提交（延续 P0 的"不混新功能"纪律）。

## 8. 后续排期（本方案之后）

- **P1 Gitee 只读**：新增 `backend_gitee.go` + 其 `login`，直接插进 RouterFS（验证需 Gitee 令牌，见 §10）。
- **P9 镜像层**：`MirrorBackend` 本身实现 `Backend` → 可作为 `mirror:vault` 一个"provider"挂进 RouterFS；纯 Go、可离线全测，与 P1–P6 并行。

## 9. 依赖你提供才能真机验收的外部条件

P0.5 本身**不需要任何账号**（用 fake backend 全测）。但它服务的 P1+ 逐家需要：Gitee 私人令牌 / GitHub fine-grained PAT+代理 / OneDrive Azure 应用注册 / 夸克·蓝奏 cookie 抓包 / 华为开发者账号+Drive Kit。这些到各自期再取。
