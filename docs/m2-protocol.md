# M2 协议层：与官方客户端完全兼容

本文记录服务端为兼容官方桌面客户端（`seaf-daemon` 8.x）所实现的协议细节，以及逐条核对过的坑。
**依据是客户端与官方服务端源码**：`seafile/daemon/http-tx-mgr.c`（客户端发什么）、
`seafile-server/fileserver/sync_api.go` + `common/fs-mgr.c`（官方服务端怎么答）。
我们的实现是独立编写的，只把源码当作行为规范读，没有拷贝 AGPL 代码。

## 1. 两层接口

| 层 | 前缀 | 作用 |
|---|---|---|
| seahub REST | `/api2/` | 登录、库列表、库详情、下发「库级 token」 |
| 同步协议 | `/seafhttp/` | 提交对象、块、文件树，收发全部走二进制/JSON 混合格式 |

`service_url` 指向同一个端口即可，客户端会把两者拼在同一 host 下。

## 2. 认证链

1. `POST /api2/auth-token/`：表单 `username`/`password`，返回 `{"token": "<40 hex>"}`。
   这个 token 是「账号级」，放进 `Authorization: Token <t>`。
2. `GET /api2/repos/{id}/download-info/`：返回该库的元信息，其中 `token` 字段是
   **库级 token**，后续所有 `/seafhttp/repo/{id}/...` 请求用它，放在
   `Seafile-Repo-Token` 头里。
3. 库级 token 与 (库, 用户) 绑定；换库用同一 token 会得到 403（已加测试）。

> 官方把库级 token 存在 `RepoUserToken` 表，我们存在 `repo_tokens`，语义一致。

## 3. 接口清单（客户端实际调用的）

| 方法 | 路径 | 请求 | 响应要点 |
|---|---|---|---|
| GET | `/seafhttp/protocol-version` | – | `{"version": 2}`，客户端据此决定用 v2 流程 |
| GET | `/repo/{id}/commit/HEAD` | – | `{"head_commit_id": "<40hex>"}` |
| GET | `/repo/{id}/commit/{commit}` | – | commit 对象原文（**不压缩**） |
| PUT | `/repo/{id}/commit/{commit}` | commit JSON | 200；先落 commit 再传树 |
| PUT | `/repo/{id}/commit/HEAD/?head=<commit>` | – | 200；分支前移（update-branch） |
| POST | `/repo/{id}/check-fs/` | JSON 数组：树对象 id | 返回**缺失**的 id 数组（`[]` 表示齐了） |
| POST | `/repo/{id}/recv-fs/` | 二进制记录流 | 200；服务端按 id 去重后落盘 |
| POST | `/repo/{id}/pack-fs/` | JSON 数组：树对象 id | 二进制记录流，单包上限 32 MiB |
| POST | `/repo/{id}/check-blocks/` | JSON 数组：块 id | 返回缺失的块 id |
| GET | `/repo/{id}/block/{block}` | – | 块原始字节 |
| PUT | `/repo/{id}/block/{block}` | 块原始字节 | 200；id 必须等于内容的 SHA1 |
| GET | `/repo/{id}/quota-check/?delta=N` | – | `{"quota": 0}`，0 = 不限 |
| GET | `/repo/{id}/permission-check/` | – | `{"permission": "rw"}` |
| GET | `/repo/{id}/jwt-token/` | – | `{"jwt_token": "<HS256>"}`，给通知服务用 |
| GET | `/repo/{id}/fs-id-list/` | – | 该库全部树对象 id（fsck/GC 用） |
| POST | `/repo/head-commits-multi/` | JSON 数组：库 id | `{repo_id: head_commit_id}` |
| POST | `/api2/auth-token/` | 表单 | `{"token": ...}` |
| GET | `/api2/repos/` | – | 库数组 |
| GET | `/api2/repos/{id}/download-info/` | – | 含库级 token / head / size / permission |
| GET | `/api2/repo-tokens/?repos=a,b` | – | `{repo_id: token}` |

## 4. 二进制格式（recv-fs / pack-fs）

两条方向共用一种记录流，无分隔符、无结束标记，读到 EOF 为止：

```
+----------------+---------------------+----------------------+
| obj_id (40 B)  | size (uint32 BE)    | payload (size 字节)   |
+----------------+---------------------+----------------------+
```

- `obj_id` 是**未压缩 JSON** 的 SHA1；
- `payload` 是 JSON 经 **zlib（`Z_DEFAULT_COMPRESSION`）** 压缩后的字节；
- 客户端与官方服务端都把 `size` 解释为压缩后的长度。

## 5. 对象在磁盘上的布局

| 对象 | 落盘形态 | id 计算 |
|---|---|---|
| file（`{"block_ids":[...],"size":N,"type":1,"version":1}`） | zlib 压缩 | SHA1(未压缩 JSON) |
| dir（`{"dirents":[...],"type":3,"version":1}`） | zlib 压缩 | 同上；空目录 = 40 个 0 且不落盘 |
| commit | 明文 JSON | `SHA1(root\0creator\0[creator_name\0]desc\0hton64(ctime))` |
| block | 原始字节 | SHA1(内容) |

M2 之前本项目的树对象是明文存的，客户端读不了。现在：

- 新写入一律压缩；
- 读取时先看前两字节判断是不是 zlib（`0x78` 且 CMF/FLG 校验通过），不是则按明文解析，老库照常可用；
- `seafile-server migrate --data <dir>` 把历史明文对象原地重写成压缩格式（id 不变，无需改库）。

## 6. 踩过的坑（都由真实客户端打出来的）

1. **`quota-check` 是 GET**，不是 POST。一开始只挂了 POST，客户端直接判定「配额不足」中止上传。
2. **`head-commits-multi` 完全不带凭据**：客户端传的是 `NULL` token，官方服务端也不鉴权。
   给它加鉴权会让客户端每次启动都 403。我们保持与官方一致，且只暴露 head commit id。
3. **`/api/v1` 只认 `Bearer`**，而 `/api2` 发的 token 习惯用 `Token`。现在两种 scheme 都接受。
4. **dirent 只有文件才写 `modifier`/`size`**，目录写这两个字段会导致 id 与官方不一致。
   现在以 `mode` 为准判断，而不是依赖调用方记得置标志位。
5. **客户端一次上传会走完整链路**：PUT commit → check-fs → recv-fs → check-blocks → PUT block → update-branch。
   任何一步 4xx，客户端状态就变成 `error`，且要重启 daemon 才会重试。
6. 客户端在 `update-branch` 之后会 `Removing blocks for repo ...`，那是它清自己的本地块缓存，不是错误。

## 7. 验证方式

```bash
# Go 侧协议回放（无需真实客户端，覆盖下载/上传两条会话）
go test ./internal/protocol/ -v

# 真实官方客户端（seaf-daemon 8.0.5）双端联调
./scripts/dev-server.sh
./scripts/client-sync-test.sh
```

`scripts/client-sync-test.sh` 会：用 web API 建库并塞入 3 个文件（含 3 MB）→ `seaf-cli init/start/download`
→ 逐字节比对 → 在客户端工作区改文件、加新文件 → 等 daemon 上行 → 用服务端 API 校验内容与历史。

最近一次结果：11 项断言全绿，包含 3 MB 文件逐字节一致、上行编辑与新文件落库。

## 8. 明确不在范围

- 加密库（`encrypted=1` 的密码学格式）未实现，客户端仅支持明文库；
- 多用户/共享/组库的权限模型只有「owner 全权限」，`permission` 恒为 `rw`；
- 通知服务（`notification-server`）未实现，`jwt-token` 只保证格式合法；
- `seaf-drive`（挂载盘）专用的 `block-map`、`accessible-repos` 未实现。
