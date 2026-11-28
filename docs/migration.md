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

行为约定：

- **幂等**：已存在的库、已存在的账号直接跳过，重跑安全；
- **加密库默认跳过**：块由客户端加密，导进来也是不可读的；要保留元数据加 `--include-encrypted`；
- **dry-run 不写任何东西**，但会完整报告将导入多少库、多少账号；
- 缺 `RepoInfo` 的残库、没有 `master` 分支的库会跳过并告警，不猜。

### 密码

官方用户密码是 `pbkdf2_sha256` / `argon2id`，与这里的 bcrypt 不同，**没有做哈希格式兼容**（格式随 ccnet 版本变，硬猜容易做出「看起来能登、其实全错」的迁移）。因此：

- 不给 `--temp-password`：账号导入但无法登录，输出会明确告警；
- 给 `--temp-password`：所有导入账号统一设成这个密码，管理员登录后逐个改。

这是有意保守的选择，比假装兼容安全。

## 3. 校验

```bash
./bin/seafile-server verify --data /srv/seafile --db 'mysql://.../seafile_go'
```

每个库做三件事：取 head commit → 遍历整棵树累计文件数与字节数 → 逐个 block 检查是否在对象存储里。输出 `ok` / `MISMATCH`（库里缓存的 size/files 与真实树不一致）/ `FAIL`（commit 或对象缺失）。

## 4. 实测结果（本机，真实对象）

用一套 Go 版自身产生的库造了一份「官方 schema」夹具（`Repo/RepoOwner/Branch/RepoHead/RepoInfo/RepoSize/RepoFileCount`），然后：

```
imported 1 libraries, skipped 0, created 1 accounts
repo                                   files      size     name
d16a8d03-052c-455f-8cb3-cf35844dd716   2          500020   导入验收

verify:
ok   d16a... "导入验收" 2 files 500020 B
verified 1 libraries
```

- 用导入出来的元数据 + 原对象目录直接 `serve`，登录、列表、下载正常；
- 下载 500 000 字节的文件，MD5 与原文件一致；
- 重跑 import：`imported 0 libraries, skipped 1`（幂等成立）；
- `--dry-run` 目标库零写入。

## 5. 还没做的

1. **共享关系**（`seahub_db` 的 `share_repo` / 群组 / 分享链接）：未导入，导入后共享需重新授权；
2. **密码格式兼容**：见上，目前靠 `--temp-password` + 重置；
3. **回收站**：官方是库内 `/trash` 目录，与这里的 `trash` 表模型不同，迁移后旧回收站不会出现（已删内容仍在对象里，GC 前可手工捞）；
4. **S3/Ceph 后端**：需要先用官方 `migrate-repo.sh` 把对象落成目录结构，再走 rsync；
5. **对象搬运编排**：目前是「目录同构、直接 rsync」，还没写成一条命令（含二次增量、断点续传、进度报告）。

## 6. 切流量时的窗口

对象同构 → 预热 rsync 可在线做；停机窗口只有「冻结写入 → 二次增量 rsync → 导元数据（秒级）→ verify 抽样 → 改连接串」。数据量越大，预热越久，但停机时间基本不变。
