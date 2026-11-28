# 官方客户端兼容回归

用**官方 Seafile CLI 客户端 9.0.15**（`Seafile-cli-x86_64-9.0.15.AppImage`，内含 `seaf-cli` 与 `seaf-daemon` 9.0.15）对本服务做真机回归，双向验证同步协议、库创建、加密库与权限语义。脚本：`scripts/client-cli-test.sh`，当前 **62 项断言全绿**。

## 怎么跑

```bash
curl -o /tmp/seaf-cli.AppImage https://download.seadrive.org/Seafile-cli-x86_64-9.0.15.AppImage
chmod +x /tmp/seaf-cli.AppImage && /tmp/seaf-cli.AppImage --appimage-extract
mv squashfs-root /tmp/squashfs-root
./scripts/dev-server.sh            # 或自己起 serve
./scripts/client-cli-test.sh       # PKGS=/path/to/squashfs-root 可覆盖
```

AppImage 自带 `usr/lib` 的动态库与 `usr/lib/python3.9/site-packages` 里的 `seafile`/`pysearpc`，脚本只加 `PATH`/`LD_LIBRARY_PATH`/`PYTHONPATH`，不装系统包。注意 `download.seafile.com` 在此网络下 TLS 被拦，`download.seadrive.org` 可用。

## 覆盖的语义

| 语义 | 断言 |
|---|---|
| 协议版本 | `/seafhttp/protocol-version` = 2 |
| 登录 | `api2/auth-token` |
| 列库 | `seaf-cli list-remote` 看到库名与 repo id |
| 下载 | 3 MB 文件、嵌套目录逐字节一致，状态 `synchronized` |
| 上传 | 改文件、建目录、9 MB 新文件，服务端内容/大小一致 |
| 特殊名 | 中文+空格文件名、三层深目录、0 字节空文件 |
| 服务端合并 | 两端各改同目录不同文件 → 自动合并无冲突副本 |
| 冲突 | 同一文件两端都改 → 原文件名留服务端版本，客户端版本落到 `<name> (SFConflict <who> <time>).<ext>`，客户端最终也持有两份 |
| 删除/改名 | 本地删文件、改目录名，服务端跟随 |
| desync/resync | 解绑后重新拉取，树完整 |
| 建库 | `seaf-cli create`（服务端返回 `repo_id`） |
| 加密库 | `seaf-cli create -e` → 服务端生成密钥与加密头；同步、写 2 MB 文件；服务端解锁后解密逐字节一致；第二个客户端用同一口令下载并解密一致 |
| 只读共享 | 被共享者能下载，本地改动上传被拒（`non-writable library`），服务端内容不变 |
| 用户共享 rw | 被共享者 `list-remote` 可见、同步成功、写入落到服务端 |
| 群共享 rw | 建组→加成员→组共享库在 `list-remote` 可见、同步、写入落盘 |
| 群共享 r | 组内只读成员下载成功，上传被拒，服务端不变 |
| 收藏 | `POST /api2/starredfiles/`（文件浏览器开关）与 `/api/v2.1/starred-items/`（9.x 客户端）读写同一条记录，删除后列表同步消失 |

## 这轮回归暴露并修掉的问题

1. **`POST /api2/repos/` 没有 `repo_id`**：`seaf-cli create` 读的是 `repo_info['repo_id']`，之前直接 KeyError。
2. **不支持服务端建加密库**：`seaf-cli create -e` 把 `passwd` 发给服务端，由服务端生成仓库密钥、`magic` 与加密后的 `key`（enc_version 2）。`internal/repoenc.Generate` 负责这一步，初始 commit 带加密头。
3. **并发推送会覆盖别人的提交**：官方在 `http-server.c put_update_branch_cb` 里发现 `base != head` 就做 **3 路合并**（base=推送 commit 的 parent，head=当前 head，remote=推送 commit），生成 `new_merge`/`conflict` 标记的合并提交，冲突文件按 `gen_conflict_path` 命名。本服务原来是直接快进，实测会丢掉服务端刚写的文件；`internal/core/merge.go` 按官方规则补齐。
4. **空文件**：官方用 `EMPTY_SHA1`（40 个 0）表示 0 字节文件且**不落对象**。之前按普通文件处理，客户端传上来的空文件下载 404。
5. **加密库创建后网页端可写**：仍按设计只读（403），不在本轮。

## 没覆盖的部分（诚实边界）

- **GUI/Drive 专属**：桌面 GUI 与 seadrive 走同一同步协议，但还依赖通知服务（本服务无 `notification-server`，客户端退化为轮询，CLI 无感、GUI 刷新可能滞后）、文件锁、内部链接、搜索、缩略图、按目录选择性同步的界面入口。
- **合并边角**：重命名与删除同一路径、目录被一端改成同名文件（D/F）之外的组合未逐项断言；冲突副本的 who/time 取客户端条目的 modifier 与 mtime，服务端按本机时区格式化。
- **大文件与断点**：9 MB 已验证；>100 MB、上传中断续传、块级重试未测。
- **加密库版本**：新建走 v2（官方服务端同样生成 v2），导入的 v1–v4 只读解密已有单测与向量，但未接真实官方库做回归。
- **quota、回收站、历史版本** 在 CLI 上没有对应命令，靠 Web/API 测（见 `scripts/e2e.sh`）。

## 结论

官方 CLI 的核心语义（认证、下载、上传、删除、改名、冲突合并、只读限制、加密库读写）已双向跑通；协议层没有出现客户端报错或数据不一致。GUI 与 seadrive 的增量语义（通知、选择性同步、锁）尚未回归，属于已知空白而非已证兼容。
