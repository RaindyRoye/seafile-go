# seafile-go

用 Go 重写 Seafile 服务端。M0 完成**同步引擎地基**（内容定义分块、内容寻址对象、commit DAG、树遍历、完整性校验）；
M1 完成**Web 端**（账号、库管理、目录/文件 CRUD、流式切块上传与 Range 下载、版本历史与恢复、内嵌前端）；
M2 完成**官方客户端兼容**（`/api2` 认证链 + `/seafhttp` 二进制同步协议，官方 seaf-daemon 8.0.5 实测双向同步）；
M2.5 完成**移动端文件访问层**（App 用的 per-file REST + `/seafhttp/files` 上传下载，按开源 iOS 客户端源码逐条对齐）；
M3 完成**回收站与 GC**（删除只摘指针、按保留期清理、`gc` 回收不可达对象）；
M4 完成**共享与组库**（按用户/按组共享、`rw`/`r` 两级权限、服务端与同步协议双层只读拦截）；
M5 完成**迁移接管**（MySQL 后端、官方元数据导入、共享导入、对象幂等搬运、官方账号密码直接可用、逐库校验）；
M6 完成**加密库与分享链接**（官方加密库导入并在网页端凭密码只读、`/f/<token>`、`/d/<token>` 公开链接、seahub 链接导入）。

## WOPI 在线编辑

`--wopi-url` 指向 Collabora Online / ONLYOFFICE Docs 后，Web UI 对 Office 文件显示
“在线编辑”，服务端以 WOPI host 身份提供 CheckFileInfo / GetFile / PutFile / 锁。
详见 [docs/wopi.md](docs/wopi.md)。

## SeaDoc

Go 版自带 `/api/v2.1/seadoc/*` 桥接，可直接对接官方 `sdoc-server` 镜像：JWT 用同一把 `JWT_PRIVATE_KEY`，文档 UUID 存于 `file_uuid_map`，保存走正常的树提交。启动加 `--seadoc-key` 与 `--seadoc-url`，细节见 `docs/seadoc.md`。

## 当前状态

| 里程碑 | 状态 |
|---|---|
| M0 引擎 | ✅ 完成 |
| M1 Web 端 | ✅ 完成 |
| M2 官方客户端同步协议 | ✅ 完成（真机联调通过） |
| M2.5 移动端 REST 文件访问 | ✅ 完成（回放验证，真机未点按） |
| M3 回收站 + GC | ✅ 完成 |
| M4 共享 / 组库 | ✅ 完成 |
| M5 迁移：MySQL 后端 + 导入 / 校验 / 对象搬运 / 官方密码 | ✅ 完成（真实数据闭环实测） |
| M6 加密库 + 分享链接 | ✅ 完成（官方加密头解析、Django 口令校验、公开页实测） |

## 快速验证

```bash
go build -o bin/seafile-server ./cmd/seafile-server
go test ./...

# 1. 建库
./bin/seafile-server init --store ./storage

# 2. 把一个目录提交成 commit
./bin/seafile-server commit --store ./storage \
  --repo-id abcdefabcdefabcdefabcdefabcdefabcdefabcd \
  --dir ./src --creator 2222...2222 --creator-name alice \
  --desc "initial" --repo-name demo --repo-desc "demo lib"

# 3. 导出并逐字节比对
./bin/seafile-server export --store ./storage --repo-id <repo> --commit <commit> --dest ./out
diff -r ./src ./out

# 4. 完整性校验（缺失对象 / 孤儿对象）
./bin/seafile-server fsck --store ./storage --repo-id <repo> --commit <commit>

# 5. 看某个文件被切成哪些块
./bin/seafile-server chunk --file ./big.bin

# 6. 起服务（Web UI 在 /，API 在 /api/v1）
./bin/seafile-server serve --data ./data --addr 127.0.0.1:8082 \
  --admin-email admin@local --admin-password admin1234 --admin-name 管理员

# 7. 端到端验收（32 项断言，需要 jq）
./scripts/dev-server.sh     # 起开发服务（127.0.0.1:18082）
./scripts/e2e.sh

# 8. 官方客户端联调（seaf-daemon 8.0.5，需 /tmp/pkgs/root 里的官方包）
./scripts/client-sync-test.sh

# 8.1 官方 CLI 回归（seaf-cli 9.0.15 AppImage，47 项断言，含冲突合并与加密库）
./scripts/client-cli-test.sh

# 8.5 移动端接口回放（按 iOS 客户端源码的请求序列，28 项断言）
./scripts/mobile-api-test.sh

# 9. 把 M2 之前的明文树对象迁移成官方压缩格式
./bin/seafile-server migrate --data ./data

# 10. 回收不可达对象（先 dry-run 看一眼，建议停服跑）
./bin/seafile-server gc --data ./data --dry-run
./bin/seafile-server gc --data ./data
```

## 与原版 Seafile 的兼容点（已按源码核对）

| 项 | 值 | 来源 |
|---|---|---|
| 分块算法 | Rabin 滚动指纹，poly `0xbfe6b8a5bf378d83` | `common/cdc/rabin-checksum.c` |
| 分块参数 | 窗口 48B，目标 1MB，最小 256KB，最大 4MB，break `0x0013` | `common/cdc/cdc.c` |
| 文件对象 | `{"block_ids":[...],"size":N,"type":1,"version":1}`，id = SHA1(JSON) | `common/fs-mgr.c` |
| 目录对象 | `{"dirents":[...],"type":3,"version":1}`，dirents 按名字**降序** | `common/fs-mgr.c` |
| 目录 dirent | 文件含 `modifier`/`size`，目录不含 | `add_to_dirent_array` |
| 空目录 | id = 40 个 0，不落盘 | `seaf_dir_save` |
| commit id | `SHA1(root_id\0 + creator\0 + [creator_name\0] + desc\0 + hton64(ctime))` | `compute_commit_id` |
| 存储布局 | `<root>/<blocks|fs|commits>/<repo_id>/<id[:2]>/<id[2:]>` | `obj-backend-fs.c` |

`internal/chunker` 的黄金测试向量由原版 C 实现（`rabin-checksum.c` + `cdc.c` 的扫描循环）离线生成，5 组用例（8MB 随机 / 20MB 全零 / 12MB 周期 / 300KB 小文件 / 空文件）边界逐字节一致。C 参考实现只用于生成向量，不进仓库，避免 AGPL 代码混入。

## 目录结构

```
cmd/seafile-server      CLI：init/chunk/commit/export/fsck/useradd/serve
internal/chunker        Rabin 指纹 + CDC 切块
internal/store          对象存储抽象 + local 实现（含批量落盘 relaxed 模式），s3 待后续
internal/core           对象模型（file/dir/commit）、建树/改树、Range 读、导出、fsck
internal/db             SQLite 元数据库（users/tokens/repos/repo_log）
internal/auth           密码哈希、令牌、登录限流、输入校验
internal/authn          本地注册、LDAP、SAML 身份到本地账号的统一认证
internal/server         HTTP API（认证、库 CRUD、目录/文件、历史/恢复）
internal/protocol        官方客户端协议：/api2 REST + /seafhttp 同步
internal/web            内嵌单页前端（go:embed）
scripts/                dev-server.sh / e2e.sh / client-sync-test.sh / client-cli-test.sh
```

## Web 端

打开 `http://<host>:<port>/` 即是内嵌单页文件管理器（`go:embed`，无外部依赖）：

- 登录 / 库列表 / 面包屑导航；目录**单击**即进入（触屏也能用），PDF、图片、视频、音频单击/双击打开内联预览，其他文件双击下载
- PDF 使用浏览器原生阅读器；图片自适应显示；视频和音乐带原生播放控件，支持进度拖动、音量、全屏
- 后台 `preview` 端点统一返回 `inline` 和正确的媒体 Content-Type，支持 Range 与 HttpOnly cookie 鉴权
- 拖拽上传（XHR 进度托盘）+ 上传按钮；一次多选 → **只产生 1 个 commit**
- 新建文件夹（支持 `/a/b/c` 多级一次建）、重命名 / 跨目录移动、删除（目录递归）
- 文件版本历史弹窗 + 一键恢复；历史里只列**真正改过该文件**的提交
- 管理员额外有「全部资料库」入口：列出全库，他人库默认只读；只有显式共享 `rw` 后才能改
- 深浅色自适应

| 库视图 | 嵌套目录 | 版本历史 |
|---|---|---|
| ![库视图](docs/ui/library.png) | ![嵌套目录](docs/ui/folder.png) | ![版本历史](docs/ui/history.png) |

## HTTP API（前缀 `/api/v1`）

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/auth/session` | 探测现有 cookie/Bearer 会话，未登录也返回 200 |
| POST | `/auth/login` | 登录，返回 token（Bearer 或 cookie；支持 LDAP） |
| POST | `/auth/register` | 本地注册并直接登录（需 `--registration`） |
| POST | `/auth/logout` | 注销当前 token |
| GET | `/me` | 当前用户 |
| GET | `/server-info` | 服务端能力/版本 |
| GET | `/repos` | 列当前用户可见的库（自建 + 显式共享 + 组库） |
| POST | `/repos` | 建库 |
| GET | `/admin/repos` | 管理员全库列表，他人库默认 `r` |
| PATCH/DELETE | `/repos/{id}` | 改名 / 删除 |
| GET | `/repos/{id}/status` | head、大小、文件数 |
| GET | `/repos/{id}/dir?path=&commit=` | 列目录（可看历史快照） |
| POST | `/repos/{id}/mkdir` | 建目录（多级、幂等） |
| DELETE | `/repos/{id}/entry?path=` | 删文件/目录（目录递归） |
| POST | `/repos/{id}/rename` | 改名 / 跨目录移动 |
| PUT | `/repos/{id}/file?path=&name=` | raw 上传（流式切块） |
| POST | `/repos/{id}/files?path=` | multipart 批量上传 |
| GET | `/repos/{id}/file?path=&commit=` | 下载，支持单段 Range（含 suffix、416） |
| GET | `/repos/{id}/preview?path=&commit=` | 在线预览/播放：PDF、图片、视频、音频，`inline` + Range |
| GET | `/repos/{id}/commits?limit=` | 提交列表 |
| GET | `/repos/{id}/history?path=` | 单文件版本历史 |
| GET/POST | `/repos/{id}/shares` | 列共享 / 授权（`share_type`、`target`、`permission`） |
| GET/POST | `/groups` | 列组 / 建组 |
| GET | `/groups/{gid}` | 组成员明细 |
| POST/DELETE | `/groups/{gid}/members[/{uid}]` | 加人（`email`）/ 移除 |
| GET | `/users?email=` | 精确匹配邮箱（用于授权） |
| POST | `/repos/{id}/restore` | 恢复到某个历史版本（生成新 commit） |

官方客户端/网页还会走 `/api2/groups/*` 与 `/api/v2.1/groups/*`：组 CRUD、群主转让、组管理员、成员增删、组共享库与组自有库的列/建/改名/删除/转让都已实现，数字组 id 来自 `groups.seq`，组自有库靠 `repos.group_id` + `repos.group_perm` 记账。细节与未覆盖项见 [docs/groups.md](docs/groups.md)。

设计要点：

- 每个库一把互斥锁串行化写；读取无锁（对象不可变）。
- 恢复历史不重写 commit 链，而是产生新 commit，历史永不失真。
- 权限只到**整个库**，且只有 `rw` / `r` 两级——官方客户端在 `download-info` 里也只认这两级。
- `POST /files` 的批量上传先在内存里 staging 每一棵子树，末尾只写一个 commit（下载/历史才不会被碎片提交淹没）。
- 所有写路径先 `Sync()` 再落 commit，保证 commit 不会指向未落盘的块。

## 官方客户端兼容

`/api2` + `/seafhttp` 两层协议独立实现在 `internal/protocol`，细则见 `docs/m2-protocol.md`。要点：

- 认证链：`POST /api2/auth-token/` → `download-info` 里的库级 token → `Seafile-Repo-Token`
- 同步走库级 token；上传链路 `PUT commit → check-fs → recv-fs → check-blocks → PUT block → update-branch`
- 树对象 zlib 落盘（官方格式），commit/block 保持明文；老库可由 `migrate` 原地转换
- 真实回归：`scripts/client-sync-test.sh` 驱动 seaf-daemon 8.0.5（需官方包），下载逐字节一致、上行编辑与新文件落库
- 官方 CLI 回归：`scripts/client-cli-test.sh` 驱动 seaf-cli 9.0.15，47 项覆盖列库/下载/上传/删除/改名/冲突合并/只读/加密库，见 `docs/client-compat.md`
- 并发推送由服务端 3 路合并（`new_merge` + `SFConflict` 副本），与官方 `put_update_branch_cb` 同规则

## 移动端

App 不用同步协议，走的是 per-file REST + 文件服务器直传直下。已实现：
`/api2/repos/{id}/dir|file|file/detail|fileops/delete|upload-link|update-link|thumbnail`
与 `/seafhttp/files/{token}/{name}`、`/seafhttp/upload-api/{token}`，含 `Range` 与 HMAC 访问令牌。
细节与「哪些没验」见 `docs/mobile.md`。

## 回收站与 GC

删除只把 dirent 从树里摘掉，object id 记进 `trash` 表，字节原地不动，所以恢复是纯指针操作、和存活文件继续共享块。
`SEAFILE_TRASH_DAYS`（默认 30）控制保留期，服务每 6 小时清一次过期行；真正的空间回收交给
`seafile-server gc`（默认跳过 24 小时内写入的对象）。细节与算法见 `docs/m3-trash-gc.md`。

## 共享与组

一个库只有一个 owner，其他人靠 `repo_shares` 拿到 `rw` 或 `r`；组共享靠 `group_members` 生效。
所有写路径在服务端收口成两个函数（Web/api2 用 `writeAllowed`，同步协议用 `canWrite`），
只读用户拿到 403 而不是让客户端自己判断。库改名/删库、共享管理、回收站都只归 owner。
细节、两处踩过的 bug 和未做项见 `docs/m4-sharing.md`。

| 所有者视角的共享对话框 | 只读成员视角 |
|---|---|
| ![共享](docs/ui/share.png) | ![只读](docs/ui/readonly.png) |

## 从官方部署接管

元数据可以放在 MySQL（`--db mysql://...`），`import` 读一次官方 `seafile_db` 写成我们自己的行
（含用户/组共享），`copy-objects` 幂等搬运对象，`verify` 逐库走 head 检查对象齐全、统计对得上。
官方用户密码的三种哈希（PBKDF2SHA256 / 老 SHA1 / 老加盐 SHA256）都能校验，**用户用原密码即可登录**。
用法、字段映射与边界见 `docs/migration.md`。

## 已知限制

- 对象序列化目前不压缩（原版 v1 对象经 zlib 落盘，读取时按魔数识别）；接官方客户端前需补压缩兼容。
- 只有 local 存储后端，S3/RustFS 由同一 `Store` 接口扩展。
- 无 WebDAV、未验证手机 App。
- 前端是自研单页，不复用原版 sea-ui；移动端 App 未验证。
- 加密库：同步完全可用，网页端凭库密码**只读**（写操作 403，需桌面客户端）；密钥只在内存留一小时。
- 共享只到库级（`rw`/`r`），无按目录授权、无共享通知、无审计。
- 分享链接支持文件与目录、密码、到期、只读预览；不支持链接上传，加密库上的公开链接会被跳过。
- 迁移会导入收藏（`base_userstarredfiles`，用户/库/路径，目录带尾斜杠）；通知、上传链接与匿名邮件共享不导入；加密库默认导入（`--skip-encrypted` 可排除）。
- 回收站只支持单条恢复/清空，无配额，无后台自动 GC；块按库隔离，跨库同一文件各存一份。
- 移动端的分享链接、seadoc/wiki、分片上传（Android 大文件）未实现；缩略图不缩放。
- 通知服务、seaf-drive 专用接口（`block-map`/`accessible-repos`）未实现。
- `head-commits-multi` 与官方一致地不做鉴权，只暴露 head commit id。
- 库级写锁是进程内的，多实例部署需要换成分布式锁。
