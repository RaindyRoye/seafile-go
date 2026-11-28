# 从官方 Seafile 接管：MySQL 后端 + 导入器 + 校验器

这一版回答的是「怎么把一套已经在跑的官方部署换成 Go 版本，而不是让用户重新上传」。做法不是让本服务去长期兼容官方 schema，而是：

1. 元数据层支持 MySQL（本服务自己的表放在 MySQL 里）；
2. `seafile-server import` 读一次官方 `seafile_db`，写成本服务的行；
3. `seafile-server verify` 逐库走 head，确认对象齐全、统计数字对得上。

官方库全程只读，出问题回滚就是换个连接串。

## 1. MySQL 后端

```bash
./bin/seafile-server serve --data /srv/seafile --addr 0.0.0.0:8082 \
    --db 'mysql://seafile:pass@tcp(127.0.0.1:3306)/seafile_go?parseTime=false'
```

- DSN 前缀 `mysql://` 走 MySQL，否则按 SQLite 文件路径处理（默认 `<data>/meta.db`）；
- 表结构与 SQLite 完全同名同列，差别只在类型与 upsert 语法（`ON CONFLICT` vs `ON DUPLICATE KEY`）；
- SQLite 仍是默认：单机单文件、零运维；MySQL 用于迁移接管与后续多实例。

## 2. 导入

```bash
# 先干跑，看会导哪些库
./bin/seafile-server import \
    --from 'mysql://root:pass@tcp(127.0.0.1:3306)/seafile_db' \
    --db   'mysql://seafile:pass@tcp(127.0.0.1:3307)/seafile_go' \
    --ccnet /opt/seafile/ccnet/ccnet.db \
    --seahub 'mysql://root:pass@tcp(127.0.0.1:3306)/seahub_db' \
    --temp-password 'ChangeMe123' \
    --dry-run

# 正式导
./bin/seafile-server import --from ... --db ... --ccnet ... --temp-password 'ChangeMe123'
```

字段映射：

| 官方 | 本服务 | 说明 |
|---|---|---|
| `Repo.repo_id` | `repos.id` | 原样保留，客户端本地缓存还能对上 |
| `RepoOwner.owner_id` | `repos.owner` | 官方存的是邮箱，按邮箱找到/新建账号 |
| `Branch('master').commit_id` | `repos.head` | **真正的 head 指针**；`RepoHead` 只说明哪个分支是 head |
| `RepoInfo.name / update_time / is_encrypted` | `repos.name / ctime,mtime / encrypted` | `RepoInfo` 是缓存，但名字只能从这里拿 |
| `RepoSize.size`、`RepoFileCount.file_count` | `repos.size / files` | 缓存值，导入后由 `verify` 与真实树对比 |
| `EmailUser.id / password / is_staff` | `users.email / passwd / is_admin` | `is_staff` → 管理员 |
| `SharedRepo(repo_id, from_email, to_email, permission)` | `repo_shares`（`user`） | 用户级共享 |
| `RepoGroup(repo_id, group_id, permission)` | `repo_shares`（`group`）+ `groups` | 组级共享；组名与成员来自 seahub |
| `groups_group(id, name, creator)` / `groups_groupmembership(group_id, username)` | `groups` / `group_members` | 需要 `--seahub` |

行为约定：

- **幂等**：已存在的库、已存在的账号直接跳过，重跑安全；
- **加密库默认导入**：只有文件块是密文（commit 与目录对象是明文），所以列表、同步、校验都能跑；`--skip-encrypted` 才排除；
- **dry-run 不写任何东西**，但会完整报告将导入多少库、多少账号；
- 缺 `RepoInfo` 的残库、没有 `master` 分支的库会跳过并告警，不猜。

### 共享

- 两张表都在**官方 `seafile_db`**里（`SharedRepo`、`RepoGroup`），不在 seahub 库；
- 权限只有 `rw` / `r`，官方若写了 `admin`，在这里折叠成 `rw` 并告警（本服务与官方客户端都只有两级）；
- 共享目标账号不存在时会顺手创建（否则共享挂不上），并在输出里提示；
- 组：官方用整数 id，这里映射成 `legacy:<id>` 的稳定字符串；组名与成员来自 seahub 的 `groups_group` / `groups_groupmembership`，没有 `--seahub` 就只建组、不建成员，并明确告警「这个组还没有成员，共享暂时不生效」；
- 被跳过的库（head 坏的库、`--skip-encrypted` 的库）上的共享不会凭空造出来，计入 `skipped`。

### 密码（已兼容）

官方 ccnet 写用户的三种哈希现在都能校验（`common/user-mgr.c`）：

| 形式 | 算法 | 处理 |
|---|---|---|
| `PBKDF2SHA256$<iter>$<salt hex>$<hash hex>` | PBKDF2-HMAC-SHA256，32 字节盐、32 字节密钥 | 直接校验，原样保留 |
| 64 位 hex | SHA256(password + 固定盐 `db9145c306c7cc26`) | 校验通过后**在登录时升级为 bcrypt** |
| 40 位 hex | SHA1(password) | 同上 |

所以导入后**用户用原密码就能登录**，不需要重置；`--temp-password` 变成可选（统一发给所有人时用）。
`"!"` 这类不可用标记会被如实保留，不会伪造一个假哈希。

### 分享链接

取自 seahub 的 `share_fileshare`（token、repo、path、`s_type`、`permission`、密码哈希、到期时间）。
落成自己的 `share_links` 表，公开地址：

| 类型 | 页面 | 下载 |
|---|---|---|
| 文件链接 | `/f/<token>` | `/s/<token>/raw` |
| 目录链接 | `/d/<token>`（`?p=子目录` 继续下钻） | `/s/<token>/raw?p=子路径` |

- **密码**原样保留：Django 的 `pbkdf2_sha256` 与 `bcrypt_sha256` 都能校验，输对后发一个 HMAC 签名的 cookie（重启失效），不落明文；
- **权限**折叠成两档：`view_download` 可下载、`view_only` 只给预览，`edit_*` 按可下载处理（本服务没有链接上传）；
- **到期**照 `expire_date`，过期返回 410；删掉的链接 404；
- **加密库上的链接跳过并告警**：公开链接没有库密码，服务端解不开；
- 新链接用 `POST /api/v1/repos/<id>/links` 创建，可带 `password`、`expire_days`、`permission`。

### 加密库

官方把加密头写在 **head commit** 里（`encrypted`、`enc_version`、`magic`、`key`、`salt`，v4 用 `pwd_hash`），不是数据库列，所以导入只要复制对象与 head 就够了。

支持的版本与算法（`internal/repoenc`，与 `common/seafile-crypt.c` 对齐）：

| enc_version | 密钥派生 | 块加密 |
|---|---|---|
| 1 | EVP_BytesToKey(SHA1, 固定盐, 2^19 次) | AES-128-CBC |
| 2 | PBKDF2-SHA256(固定盐 `da9045c3…`, 1000 次)+10 次派生 IV | AES-256-CBC |
| 3 | PBKDF2-SHA256(仓库盐, 1000 次) | AES-128-ECB |
| 4 | 同 3，口令校验用 `pwd_hash`（PBKDF2 或 argon2id） | AES-256-CBC |

边界说明：

- **同步**完全走客户端：块由客户端加解密，块 id 是**密文**的 SHA1，服务端只存字节，因此桌面客户端拿到的是原样能力；
- **网页端可读**：输一次库密码（`POST /api/v1/repos/<id>/unlock`），密钥只在内存里留一小时，之后下载由服务端解密（`Range` 也按明文切）；
- **网页端写仍禁止**：服务端写会要求把明文重新加密成客户端格式，这块没做，写入一律 403 并提示用客户端；
- 协议侧还提供 `GET /api2/repos/<id>/?op=checkpassword&magic=…` 与 `POST /api2/repos/<id>/ op=setpassword`，与 seahub 一致。

## 1.5 对象搬运

```bash
./bin/seafile-server copy-objects --from /opt/seafile/seafile-data --to /srv/seafile     --jobs 4 [--dry-run] [--kinds blocks,fs,commits]
```

- 源可以是官方 `seafile-data`（自动识别 `storage/`）、本服务的数据目录（识别 `objects/`），或直接给对象根目录；
- 目标已存在且大小一致就跳过：**幂等**，预热、增量、断点续跑都是同一条命令；
- 先写 `.tmp` 再 rename，中断不会留下“看起来完整”的短对象；
- 每 2 秒打一次进度（文件数/B/失败数），`--dry-run` 只统计不写；
- 按库并行（`--jobs`）。

## 3. 校验

```bash
./bin/seafile-server verify --data /srv/seafile --db 'mysql://.../seafile_go'
```

每个库做三件事：取 head commit → 遍历整棵树累计文件数与字节数 → 逐个 block 检查是否在对象存储里。输出 `ok` / `MISMATCH`（库里缓存的 size/files 与真实树不一致）/ `FAIL`（commit 或对象缺失）。

## 4. 实测结果（本机，真实对象）

夹具按官方 schema 造（`Repo/RepoOwner/Branch/RepoHead/RepoInfo/RepoSize/RepoFileCount/SharedRepo/RepoGroup`
+ seahub 的 `groups_group`/`groups_groupmembership`），对象是真实的：

```
imported 2 libraries, skipped 0, created 1 accounts
shares: 2 user, 2 group (1 groups, 0 members)
d16a8d03-…  2 files  500020 B   导入验收
10257003-…  3 files  3145823 B  手机端联调

warning: created account bob@local to receive a share
warning: group 9 (同德教研组) has no imported members: … 共享暂时不生效
```

- 导入后用导入的元数据直接 `serve`，以 `bob@local` 登录：
  两个库都出现在列表里，`permission: r`、`share_type: shared`；
- 对其中任一库上传 → **403**（只读共享在服务端生效）；
- 下载 500 000 字节文件 MD5 与原文件一致；
- 重跑 import 全部跳过；`--dry-run` 零写入；
- `verify`：`ok`，文件数与字节数和源库一致。

对象搬运 + 原密码登录（同一套真实数据）：

```
copy-objects --from /tmp/sfdata --to /tmp/newdata/objects --jobs 4
copied 136 files (9.2 MiB), skipped 0, failed 0 in 0.0s

import --from 官方夹具 --db 新库 --ccnet 带 PBKDF2SHA256 哈希的 ccnet.db
imported 2 libraries, skipped 0, created 1 accounts

serve --data /tmp/newdata --db 新库
POST /api/v1/auth/login  {"email":"admin@local","password":"OfficialPass1"}  → 200
GET  /api/v1/repos → 2 libs visible
```

即：对象复制后的副本上，用**原来的密码**登录、看到库、`verify` 全绿——迁移闭环成立。

## 5. 还没做的

1. **通知、上传链接（`share_uploadlinkshare`）、匿名邮件共享**：未导入；收藏（`base_userstarredfiles`）已按用户/库/路径导入，路径统一成 `/dir/` 与 `/file`；
2. **加密库的网页端写入**：块级加密写入未做，只读；桌面客户端不受影响；
3. **回收站**：官方是库内 `/trash` 目录，与这里的 `trash` 表模型不同，迁移后旧回收站不会出现（已删内容仍在对象里，GC 前可手工捞）；
4. **S3/Ceph 后端**：需要先用官方 `migrate-repo.sh` 把对象落成目录结构，再走 rsync；
5. **对象搬运编排**：`copy-objects` 已覆盖预热/增量/断点续跑，但还没做「按库校验后自动重试」的编排层。

## 6. 切流量时的窗口

对象同构 → 预热 rsync 可在线做；停机窗口只有「冻结写入 → 二次增量 rsync → 导元数据（秒级）→ verify 抽样 → 改连接串」。数据量越大，预热越久，但停机时间基本不变。
