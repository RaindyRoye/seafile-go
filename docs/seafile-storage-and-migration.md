# 官方 Seafile 的对象结构与迁移测算

![对象架构与迁移时间线](arch/storage-arch.png)

## 1. 磁盘上到底有什么

对象路径规则（`common/obj-backend-fs.c`、`common/block-backend-fs.c`）：

```
seafile-data/storage/commits/<repo_id>/<commit_id[0:2]>/<commit_id[2:]>
seafile-data/storage/fs/<repo_id>/<obj_id[0:2]>/<obj_id[2:]>
seafile-data/storage/blocks/<repo_id>/<block_id[0:2]>/<block_id[2:]>
```

三种对象内容：

| 类型 | 格式 | 内容 |
|---|---|---|
| commit | 明文 JSON | `commit_id, repo_id, root_id, parent_id, ctime, creator, desc, version` |
| fs(dirent) | zlib 压缩 JSON | 目录：`dirents[{name,id,mode,mtime,size}]`；文件：`block_ids[], size` |
| block | 原始字节 | 文件按 CDC 切开后的数据片段，名字即 SHA-1 |

## 2. 关系库里只有指针

`seafile_db`（MySQL/SQLite）里参与迁移的表：

| 表 | 关键列 | 作用 |
|---|---|---|
| `Repo` | `repo_id` | 库存在 |
| `RepoOwner` | `repo_id, owner_id` | 所有者 |
| `Branch` | `repo_id, name, commit_id` | `master` → 当前 head |
| `RepoHead` | `repo_id, branch_name` | 指向哪个分支 |
| `RepoInfo` | `name, update_time, version, is_encrypted, last_modifier` | 列表页缓存 |
| `RepoSize` / `RepoFileCount` | `size, head_id` / `file_count` | 统计缓存，可重算 |

另外两处不在这个库：**用户与密码在 `ccnet/ccnet.db`**（`EmailUser`），**共享/群组/分享链接/收藏/通知在 `seahub_db`**。

## 3. 关键结论：对象层不需要“转换”

本项目的布局与官方**同构**（`objects/{blocks,fs,commits}/{repo}/{xx}/{rest}`），字节格式也已对齐（M0/M2 的 CDC 与对象格式逐字节验证）。所以：

- 不需要重算哈希、不需要重新切块、不需要解压再压缩、不需要客户端重新上传；
- 迁移 = **rsync 复制** + **写一遍元数据行**；
- 需要新写的代码只有元数据映射与校验工具，量级远小于“边角模块”。

## 4. 停机时间怎么压到分钟级

对象只增不改，块名即内容哈希 —— 在线复制出来的副本天然一致。因此：

| 阶段 | 在线？ | 耗时 |
|---|---|---|
| 预热 rsync 全部对象 | 是（业务照常） | 与数据总量线性，TB 级约数小时 |
| 冻结写入（停 seaf-server 或切只读） | 否 | 秒级 |
| 二次增量 rsync | 否 | 只补停机前的新对象，通常几百 MB 内 |
| 导入元数据（Repo/Owner/Branch/Head/Info/Size） | 否 | 秒级（几万库也就几 MB 行） |
| 校验（每库 head 全树遍历 + 抽块 SHA-1） | 否 | 与库数、文件数相关，可提前在副本上跑大半 |
| 切 DNS / 端口 | 否 | 秒级 |

停机窗口的长度取决于**“预热期间新增了多少数据”**和**元数据库大小**，而不是仓库总容量。这是这套架构白送的红利。

## 5. 真正要处理、且都不在对象层的四件事

1. **账号**：`ccnet.db` 的密码哈希（PBKDF2 变体）要么兼容校验，要么强制首登重置；`is_staff/is_active` 等字段一并映射。
2. **共享/群组/分享链接**：在 `seahub_db`，表多且语义细（`share_repo`/`group`/`share_link`）。第一版可以只迁“用户 + 库 + 所有者”，共享关系让用户重新授权，或逐步补映射。
3. **加密库**：块由客户端加密，服务端只能原样搬运；要么保留官方服务给这几个库，要么支持加密库协议（成本高）。
4. **非本地后端**：用了 S3/Ceph 的部署不能直接 rsync 磁盘，得先用官方 `migrate-repo` 或对象存储工具导出成同构目录。

## 6. 建议的起点

先做**导入器 + 校验器**，它同时解决三件事：替换路上最大的硬门槛、迁移的安全感（可对比、可回滚）、以及“到底还缺哪些元数据”的清单。

验收标准（可自动化）：

- 导入后启动本服务，用官方客户端连上，逐库列出目录树；
- 对每个库的 head commit 做完整遍历，所有 block 的 SHA-1 与磁盘内容一致；
- 随机抽 100 个文件下载，与旧端逐字节比对；
- 文件数、总字节数与 `RepoSize`/`RepoFileCount` 吻合。

边角模块（seadoc、wiki、onlyoffice）继续后置：它们不解决“能不能替”，只增加“替了以后功能缺多少”的账面。
