# Seafile-Go 架构与实施规划（v0.8）

> 目标：用 Go 单二进制重写 Seafile 服务端，做到「Web 端 ↔ 桌面客户端」双端实时一致，块级增量同步，保留原版内容寻址/commit DAG 的核心语义。
> 状态：v0.8。**M0 已交付**（引擎）：CDC 与原版 C 逐字节一致，对象/commit 格式对齐源码，commit→export 往返一致，增量提交单字节改动仅新增 4 个对象。**M1 已交付**（Web 端）：账号、库 CRUD、目录/文件操作、流式切块上传、Range 下载、版本历史与恢复、内嵌单页前端；端到端 32 项断言 + 2 个 HTTP 集成测试全绿。实现与基线见 `README.md`、`docs/bench.md`、`docs/ui/`；**M2 已交付**（官方客户端兼容）：`/api2` 认证链 + `/seafhttp` 同步协议，官方 seaf-daemon 8.0.5 双向同步实测通过（含 3 MB 文件逐字节一致），树对象改为 zlib 落盘并提供 `migrate` 迁移老库。协议细则见 `docs/m2-protocol.md`；**M2.5 已交付**（移动端文件访问层）：按开源 iOS 客户端源码对齐 per-file REST（目录、下载地址、上传链接、改名/移动/删除、缩略图）与 `/seafhttp/files`、`upload-api`，补 `Range` 与 HMAC 访问令牌；回放 28 项断言全绿，真机未点按（Android/iOS 上架包闭源）。细则见 `docs/mobile.md`；**M3 已交付**（回收站与 GC）：删除只摘指针、object id 进 `trash` 表，恢复是纯指针操作；`SEAFILE_TRASH_DAYS`（默认 30）+ 每 6 小时过期清理；`seafile-server gc` 从全部 commit 与回收站标记可达对象，扫描删除孤儿并默认跳过 24 小时内写入。7 项 Web e2e + 两组 Go 测试覆盖冲突改名、父目录消失、目录整棵恢复、孤儿块回收。细则见 `docs/m3-trash-gc.md`；**M4 已交付**（共享/组库与权限模型）：库只有一个 owner，其他人经 `repo_shares`（用户或组）拿 `rw`/`r`；写权限在服务端收口成 `writeAllowed`（Web/api2/手机）与 `canWrite`（同步协议）两处，库改名/删库/共享管理/回收站只归 owner；Web 端补共享对话框与只读 UI（隐藏全部写入口）。Go 测试含未共享→404、只读 7 条写路由全 403、升级 rw、撤销、组加人/移人，e2e 39 项、移动端 28 项、客户端 11 项仍全绿。细则见 `docs/m4-sharing.md`；**M5 已交付**（迁移能力）：元数据层支持 MySQL（`--db mysql://...`，表结构与 SQLite 同名同列、upsert 语法按方言生成），`seafile-server import` 读官方 `seafile_db`（Repo/RepoOwner/Branch/RepoHead/RepoInfo/RepoSize/RepoFileCount）写成本服务的行，`verify` 逐库走 head 累计文件数/字节数并检查全部 block。实测：导入 1 库 2 文件 500 020 B → 用导入元数据直接 serve → 下载 MD5 一致；重跑幂等跳过；dry-run 零写入。**不做**官方 schema 长期主库（head 在 Branch、三张缓存表须与每次 commit 同步写，且账号/共享在 ccnet/seahub 库里，绕不开映射）。细则见 `docs/migration.md`；已补**共享关系导入**（`SharedRepo`/`RepoGroup` 两级、`admin` 折叠为 `rw`、组名与成员取自 seahub，空组明确告警）。实测：2 库 2 用户共享 + 2 组共享导入后，以被共享账号登录见 `permission: r`、上传 403，下载 MD5 一致。已补**官方密码兼容**（PBKDF2SHA256 直接校验并保留；SHA1/加盐 SHA256 老哈希校验后在登录时升级为 bcrypt；`!` 原样保留）与**对象搬运 `copy-objects`**（源可自动识别官方 `storage/` 或本服务 `objects/`，目标存在且大小一致即跳过，先写 `.tmp` 再 rename，按库并行，带进度与 dry-run）。真实数据闭环：复制 136 个对象 9.2 MiB → 导入元数据与带 PBKDF2 哈希的 ccnet → `serve` 后**用原密码登录** 200、2 库可见、`verify` 全绿。**M6 已交付**（加密库与分享链接）：加密头完全按官方位置解析——它在 head commit 而非数据库列（`encrypted`/`enc_version`/`magic`/`key`/`salt`，v4 用 `pwd_hash`），所以导入只要复制对象与 head。`internal/repoenc` 复刻 `seafile-crypt.c` 的四种 enc_version（v1 EVP_BytesToKey+AES-128-CBC、v2 固定盐 PBKDF2+AES-256-CBC、v3 仓库盐+AES-128-ECB、v4 同 v3 但口令走 pwd_hash，支持 PBKDF2 与 argon2id），并用 Python 独立实现生成的向量交叉验证。语义：块由客户端加解密、块 id 是密文 SHA1，故**同步与客户端写完全原样可用**；网页端输一次库密码（`POST /api/v1/repos/<id>/unlock`）即可读，密钥只在内存留一小时（对齐 passwd-mgr），写则 403 提示用客户端；协议侧补 `op=checkpassword`/`op=setpassword`。分享链接：seahub `share_fileshare` 导入到自有 `share_links`，公开页 `/f/<token>`、`/d/<token>`，下载 `/s/<token>/raw`，Django `pbkdf2_sha256`/`bcrypt_sha256` 口令校验、HMAC cookie、到期 410、`view_only` 不给字节、加密库上的链接跳过并告警。实测：Dev 服务上创建带密码文件链接 → 页面要求密码 → 未认证 raw 403 → 输密码后拿到原文；Go 测试覆盖加解密向量、锁/解锁、Range 明文切片、四种链接场景、链接导入幂等。下一站：收藏/通知、加密库网页写入、多节点。

---

## 0. 结论先行

1. **不要把 Seafile 当成「网盘」重写，它本质是「一套 git-like 的对象存储 + 同步引擎」**。工作量 70% 在这个引擎（CDC 分块、对象树、commit 协商、差异剪枝、冲突处理），前端与账号体系只占 30%。
2. **同步的正确性基准是「块级幂等 + 提交图可收敛」**，不是「文件 mtime 对比」。一旦引擎做对，Web 端和客户端只是两个写入方，天然一致。
3. **判定成败的唯一硬指标**：官方 Seafile 客户端（Win/macOS/Linux）能否与我们的服务端完成 双向同步、断点续传、冲突转副本、大库首次同步。这条不通，后面所有功能都是空中楼阁。

---

## 0.1 已采用的默认决策（可推翻）

| # | 决策点 | 默认选择 | 若改成其它选项的代价 |
|---|---|---|---|
| 1 | 客户端路线 | **C：先兼容官方客户端，再自研 Go 客户端** | 只兼容官方：省 M4 约 4 周；只自研：M2 省 4 周但 M4 变 8 周+，且立刻失去「官方客户端可用」 |
| 2 | 存量数据 | **全新空库，自定格式，但存储层预留迁移钩子** | 要接管旧数据：+3 周（block/commit 格式兼容 + SQLite schema 迁移 + 加密库密钥） |
| 3 | MVP 边界 | **基础文件操作 + 版本历史 + 回收站**；分享链接/群组权限进 M3，WebDAV/在线预览进 M5 | 每多带一项进 MVP，M2 延后约 1 周 |
| 4 | 部署形态 | **单二进制；store 抽象同时支持 local / s3(RustFS)，默认 local，生产可切 S3** | 直接上多节点 + Postgres：+4 周（分布式锁、事件总线、缓存一致性） |

**MVP 的完成定义（Definition of Done）**：官方 Seafile 客户端连上本项目，能完成「新建库 → 上传 1 万文件 → 双端改同一文件 → 冲突副本 → 断网恢复 → 回滚版本」全流程，Web 端全程可见且数据一致。

---

## 1. 原版组件拆解 → Go 映射

| 原版组件 | 语言 | 职责 | Go 方案 |
|---|---|---|---|
| ccnet-daemon | C | 进程间 RPC、peer 发现 | **直接删除**，内部改接口调用 |
| seaf-server | C | 核心：库/commit/fs 对象/块 IO | `internal/core` + `internal/store` |
| fileserver | C | HTTP 收发块、pack | 合并进 `internal/server`，net/http |
| seahub | Python/Django | Web UI、REST API、后台任务 | `internal/web` + 内嵌前端，任务用持久化队列 + goroutine |
| seafdav | Python | WebDAV | `golang.org/x/net/webdav` 适配对象模型 |
| notification-server | Python/gevent | WebSocket 推送 | SSE（简单）/ WebSocket |
| seafile-client | C + Qt | 客户端同步 | **自研 Go 客户端**（CLI 先行，GUI 后置） |
| pro 特性 | C/Python | 集群、审计、杀毒、对象存储 | 按里程碑按需 |

**结论**：6 个进程压成 1 个二进制 + 1 个客户端二进制，运维复杂度大幅下降（对齐 `svngod` 的单二进制风格）。

---

## 2. 对象模型（必须精确，决定能否跨端去重）

```
repo(库)
 └── commit DAG: commit{id, root_fs_id, parent_ids[], creator, ctime, desc}
      └── fs tree(dir): {entries[]: {name, mode, id}}
           ├── 子目录 → 另一个 fs tree（内容相同则 id 相同，可整棵剪枝）
           └── file: {version, size, blocks[]: {sha1, offset, size}}
                └── block: 内容寻址，SHA1，物理文件 blocks/<前2位>/<后38位>
```

- **分块**：滚动哈希 CDC（内容定义分块），块大小上限与滚动窗口参数**必须与官方客户端一致**，否则同一文件在客户端/服务端切出不同块，去重与增量全部失效（约 8MB 量级，M0 第一件事是抓源码核对常量）。
- **寻址**：块 = SHA1；目录树 = 序列化后 SHA1；文件对象 = 同样按内容寻址。全链路 CAS，天然幂等、可校验。
- **版本历史**：commit 图本身就是历史，`history` 接口 = 沿 parent 走链；保留策略（默认 N 天/ N 个版本）用后台 GC 标记清除。
- **GC**：三色标记（roots = 所有库 head + trash 内 commit + 保留期内 commit + 分享引用），块引用计数落库后异步清扫。**不做引用计数就做标记清除，别用 rc**（并发下必错）。
- **加密库**（M5）：密钥 PBKDF2 派生 + AES-256；若要与官方客户端互通，派生参数需逐字节对齐（高风险项，见第 10 节）。
- **本地元数据（客户端）**：SQLite 索引表 `path ↔ fs_id ↔ size ↔ mtime ↔ inode ↔ 状态`，用于 O(1) 判断变更、识别重命名、避免全盘重扫。

---

## 3. 同步协议：三条路线

### 路线 A：兼容官方客户端协议（协议级复刻）
服务端实现 `seafhttp` 系列端点，官方客户端原样可用（Windows/macOS/Linux/手机 App）。

需要对齐的端点（**以 seafile 源码 `daemon/http-server.c` 与客户端 `http-tx` 为准，M2 第一周逐条抓包核对**）：
```
GET  /seafhttp/server-info                     # 版本/特性协商
POST /seafhttp/repos/{repo}/commit             # 上传 commit
GET  /seafhttp/repos/{repo}/commit/{commit_id} # 拉 commit
GET  /seafhttp/repos/{repo}/fs/{fs_id}         # 拉目录树
POST /seafhttp/repos/{repo}/fs-id              # 上传目录树
GET  /seafhttp/repos/{repo}/block/{block_id}   # 单块下载
POST /seafhttp/repos/{repo}/blocks             # 批量上传块（multipart）
POST /seafhttp/repos/{repo}/check-blocks       # 块存在性批量查询
GET  /seafhttp/repos/{repo}/pack/{commit_id}   # pack 打包下载（fs+blocks）
```
- 优点：现成客户端全平台可用，Web 与客户端共用一套写入路径，一致性最好验证。
- 成本：协议细节（header 约定、multipart 字段名、pack 二进制格式、错误码）必须逐字对齐，验收靠真客户端跑端到端。
- 合规：Seafile 社区版 AGPLv3。**只参考协议行为、不搬运代码**；若直接移植代码片段，整个服务端需按 AGPL 开源。

### 路线 B：自研双端协议
HTTP/2 + JSON manifest 差异 + 块上传，协议自由、实现简单。
- 成本转移：客户端要自己写全平台，且失去「官方客户端直接可用」这一最大卖点。

### 路线 C：混合（推荐）
先 A（兼容官方客户端）打通服务端与 Web；再把官方客户端换成自研 Go 客户端（CLI → GUI），双端长期收敛到一套代码。
- 风险最低、收益最早，且客户端替换可以灰度（先内部用，再切默认）。

**同步算法（三路线共用）**
```
1) 协商：client 上报本地 head commit；server 返回远端 head
2) 快进判定：远端 head 是本地 head 的祖先 → 只需 pull；反之 push；分叉 → 三路合并
3) 树遍历：从 root 开始按 fs_id 比对，id 相同整棵剪枝（这是性能命门）
4) 块检查：只对变更文件的块做 check-blocks，缺失的批量上传/打包下载
5) 提交：本地生成 commit → 上传 → 服务端校验父 commit 存在、root 可达
6) 冲突：同一路径两端都改 → 保留一份为 `xxx (conflict copy YYYY-MM-DD).ext`，不阻塞其他文件同步
```
幂等要求：同一块重复上传 → 200；同一 commit 重复提交 → 幂等返回；断网中途失败 → 重启后从索引续传，不产生脏树。

---

## 4. Web 端

- **API**：优先对齐 seahub `/api2/`、`/api/v2.1/` 的 JSON 形状（便于复用生态与第三方脚本），缺失能力再开 `/_go/` 私有命名空间。核心：登录/token、库 CRUD、目录列表、上传、下载（Range）、重命名/移动/删除、版本历史、分享链接、回收站、搜索。
- **上传路径**：v1 采用「浏览器整文件流式上传 → 服务端 CDC 切块」，实现最简单且与客户端产物一致；v2 再做浏览器端预切块（JS 实现同一套滚动哈希，参数必须与 Go 端一致，用同一批测试向量校验）。
- **下载**：支持 Range 断点、目录打包 zip 流式（不落临时全量文件）。
- **前端**：React 18 + TS + Vite，产物 `go:embed` 进二进制；先做「文件管理器」单页 MVP，不追 seahub 的 wiki/表单/在线文档。
- **实时性**：SSE `/events` 推送库级变更事件（客户端 push 后 Web 端列表自动刷新）；Web 端写入同样发事件给客户端轮询/长连接。

---

## 5. 桌面客户端（自研，M4）

```
watcher(fsnotify + 轮询兜底) → 变更队列(持久化) → 本地索引(SQLite) → sync engine → 传输层(HTTP)
```
- **状态机**：`clean / modified / renamed / deleted / ignored / conflict / locked`，每条变更带 inode 以识别「移动=删除+新增」。
- **能力**：断点续传、块级重传、带宽限速、选择性同步（`.seafile-ignore` 规则）、冲突副本、文件锁提示、暂停/恢复、托盘常驻。
- **平台**：Linux/macOS 先跑通 CLI 守护进程（`seaf-cli` 等价），GUI 用 Wails（复用 Web 前端组件）或原生托盘，Windows 最后补（fsnotify 在 Windows 上语义差异最多）。

---

## 6. 权限与共享

- 主体：用户 / 组。（组织(部门)、外部协作未做）
- 库级权限：**已实现 `rw` / `r` 两级**（owner 之外没有 admin 级；官方客户端 `download-info` 只认这两级，再细的级别客户端表达不出来）。
- 目录级权限、审计日志：未做，放后续（seahub 的实现也很重）。
- 分享链接：下载链接、上传链接、密码、有效期、次数限制、审计。
- 审计日志：登录、上传下载、分享、删除，落表 + 结构化日志双写。

---

## 7. 技术选型

| 维度 | 选择 | 理由 |
|---|---|---|
| 语言/版本 | Go 1.23（当前环境已装） | 与 svngod 一致 |
| HTTP | 标准库 `net/http`（Go 1.22 路由）+ 少量中间件 | 零依赖、好审计 |
| 数据库 | SQLite（`modernc.org/sqlite`，纯 Go 无 CGO）单机；Postgres(`pgx`) 多节点 | 单机零运维，可平滑扩 |
| 对象存储 | `local` / `s3`（minio-go v7，已用于 svngod）/ `mirror` 主备 | 直接复用 RustFS 那套经验 |
| 日志/配置 | `log/slog` + JSON 配置 | 单二进制、可运维 |
| 前端 | React 18 + TS + Vite → go:embed | 与 Web 端一体交付 |
| 测试 | `testing` + 属性测试(fuzz) + 真客户端 e2e | 引擎正确性靠随机树比对 |

目录骨架：
```
seafile-go/
├── cmd/seafile-server/        # 服务端主程序（serve/migrate/admin 子命令）
├── cmd/seafile-client/        # 客户端（daemon/cli）
├── internal/core/             # 对象模型、submit/commit、merge
├── internal/chunker/          # CDC 滚动哈希（含固定测试向量）
├── internal/store/            # block/tree 存储：local/s3/mirror
├── internal/db/               # schema + 迁移 + 仓储层
├── internal/sync/             # 协商、pack、差异计算
├── internal/server/           # seafhttp + REST + SSE + webdav
├── internal/auth/             # 本地密码/LDAP/token
├── internal/client/           # watcher、索引、状态机
├── web/                       # React 前端
└── docs/
```

---

## 8. 里程碑（按第 0.1 节默认决策排期）

| 阶段 | 内容 | 交付物 | 验收 |
|---|---|---|---|
| **M0** 引擎骨架 | CDC + CAS + fs tree + commit + 本地/S3 store + fsck | `chunker` 单测与固定向量、`seafile-server fsck` | ✅ 已通过：5 组向量与原版一致；往返逐字节相同；单字节改动仅新增 4 对象（local store 已做，S3 顺延到 M1） |
| **M1** Web 可用 | 账号/token、库 CRUD、浏览/上传/下载/重命名/删除、版本历史、内嵌前端 | 可登录的单页网盘 | ✅ 已通过：浏览器全流程实测（登录/建库/嵌套目录/批量上传/历史恢复）；`scripts/e2e.sh` 32 项全绿；批量上传 5000 文件 6.5s（较逐对象 fsync 快 4.7x） |
| **M2** 同步协议（官方客户端） | seafhttp 全端点、协商、pack、冲突 | 官方客户端连上本项目 | 官方客户端双向同步/断点/冲突副本全绿 |
| **M3** 协作能力 | 回收站、分享链接、群组权限、WebDAV、SSE、审计 | 团队可用 | 三人协作场景回归 |
| **M4** 自研客户端 | CLI 守护 + 索引 + 选择性同步 + 冲突 + GUI | 客户端安装包 | 与服务端/Web 三端一致；kill -9 恢复无脏数据 |
| **M5** 进阶 | 加密库、在线预览、配额、LDAP/SAML、多节点、目录权限 | 生产版 | 压测与混沌测试通过 |

粗估（1 人全职）：M0 ≈ 2 周，M1 ≈ 3 周，M2 ≈ 4 周（协议对齐是最大不确定项），M3 ≈ 3 周，M4 ≈ 4 周，M5 ≈ 6 周+。**MVP（M0–M2，能双端同步）约 2 个月**。

---

## 9. 测试与验收策略

- **协议一致性**：官方客户端 × 3 平台 × 场景矩阵（新建/改/删/改名/大文件/断网/只读库/冲突）。
- **属性测试**：随机生成文件树与内容 → 两端分别切块/提交 → 比对 root id；这是防回归的核心手段。
- **并发/幂等**：同块并发上传、同 commit 重复提交、边同步边删除。
- **性能基线**：10 万文件 / 100GB 库首次同步与增量同步耗时、内存峰值、块上传吞吐（目标：千兆网跑满）。
- **混沌**：服务端/client 在传输中被 kill -9、S3 中途不可用、磁盘满。

---

## 10. 风险清单

| 风险 | 影响 | 应对 |
|---|---|---|
| CDC 参数/pack 格式对不上官方客户端 | 无法兼容，M2 返工 | M0 先抓源码常量 + 抓包，做「协议沙盒」 |
| fs tree 遍历在百万文件库上 O(n) 爆炸 | 同步慢到不可用 | fs_id 剪枝 + 目录树缓存 + 分批 pack |
| 重命名检测跨平台（inode 语义差异） | 误判为删除+新增，浪费带宽 | 索引记录 (inode, size, mtime, 前 4KB 哈希) 组合判定 |
| 加密库密钥派生细节 | 老库无法解密 | M5 独立做，先不阻塞主线 |
| AGPL 合规 | 分发受限 | 只参考行为不复制代码；法务确认后再定许可证 |
| 范围膨胀（wiki/在线文档/表单） | 永远做不完 | 严格按里程碑，M5 之后再说 |

---

## 11. 下一步：M0 开工清单（确认即可启动）

M0 只做「引擎正确性」，不碰 UI，产出可被后续所有里程碑复用的地基：

1. `go mod init seafile-go`，目录骨架落地（第 7 节）。
2. `internal/chunker`：CDC 滚动哈希，**先用 seafile 源码里的常量与测试向量做基准**，再补 fuzz 单测（随机内容切块 → 重组 → 逐字节比对）。
3. `internal/store`：`local` 与 `s3`（minio-go，复用 svngod 的 RustFS 配置习惯），接口 `Get/Put/Has/Delete/Stat` + 分片路径。
4. `internal/core`：fs tree 序列化与 id 计算、file object、commit 生成与 parent 校验、树级 diff（id 相同即剪枝）。
5. `seafile-server fsck`：全库遍历校验「commit → tree → file → block」可达性，输出孤儿块与缺失块报告。
6. 属性测试 + 性能基线脚本（10 万文件/100GB 生成器），把首轮数据（切块速度、去重率、遍历耗时）写进 `docs/bench.md`。

M0 验收通过后 M1（Web）与 M2（同步协议）可以并行开工；M1 已完成，M2 优先做官方桌面客户端兼容。

**要我开工的话，回一句「按默认开工」即可；要改哪条，直接说编号。**
