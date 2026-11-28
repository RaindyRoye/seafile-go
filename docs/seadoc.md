# SeaDoc 对接说明

SeaDoc（sdoc-server）不是 seahub 的插件，而是一个独立的 Node.js 协作服务。它和 Seafile 之间只有两种交互，这决定了 Go 版能否接它：

1. **HTTP + JWT**：sdoc-server 用 `Authorization: Token <HS256 JWT>` 调 Seafile 的 `/api/v2.1/seadoc/*`，JWT 的 `file_uuid` 声明就是文档标识；
2. **自己的 MySQL**：sdoc-server 只读写自己的 `sdoc_operation_log`（操作日志），不碰 `Repo`/`Branch` 等核心表。

所以接 SeaDoc 不需要兼容 seahub 的 Python RPC，也不需要复刻官方数据库 schema，只需要把这几条 HTTP 语义实现正确。

## 本实现提供的能力

| 端点 | 用途 |
|---|---|
| `GET /api/v2.1/seadoc/download-link/{uuid}/` | 返回 `{"download_link": ...}`，指向本服务签名的 `/seafhttp/files/...` |
| `GET /api/v2.1/seadoc/content/{uuid}/` | 直接流式返回 `.sdoc` 内容（部分编辑器版本使用） |
| `GET /api/v2.1/seadoc/upload-link/{uuid}/` | 返回 `update-api` 链接（sdoc-server 的兼容路径） |
| `POST /api/v2.1/seadoc/upload-file/{uuid}/` | multipart `file` + `last_modify_user`，写入原路径并生成正常提交 |
| `POST /api/v2.1/seadoc/editor-status-callback/{uuid}/` | 确认编辑状态回调 |
| `GET /api/v2.1/seadoc/comments/{uuid}/` | 当前返回空列表（评论存储待做） |
| `GET /api/v1/repos/{repo}/seadoc-token?path=/x.sdoc` | 给编辑器页面签发 10 分钟 JWT，并返回 `file_uuid`、`permission`、`editor_url` |

文档标识存放在 `file_uuid_map`（uuid、repo、父目录、文件名、md5）。UUID 在文件被重命名时跟随（`MoveFileUUID`），删除时注销（`DeleteFileUUID`），因此打开的编辑会话不会写到旧路径。

## 启动

```bash
./bin/seafile-server serve --data /data --addr 0.0.0.0:8082 \
  --seadoc-key "$JWT_PRIVATE_KEY" \
  --seadoc-url "https://files.example.com/sdoc-server"
```

`sdoc-server` 侧：

```bash
JWT_PRIVATE_KEY=$JWT_PRIVATE_KEY \
SEAHUB_SERVICE_URL=https://files.example.com \
DB_HOST=... DB_USER=... DB_PASSWORD=... DB_NAME=... \
node ./dist/_bin/www.js
```

两边的 `JWT_PRIVATE_KEY` 必须一致（sdoc-server 里叫 `SEADOC_PRIVATE_KEY`）。

## 实测记录

从官方镜像 `seafileltd/sdoc-server:2.0-latest`（2.0.14）取出 Node 应用，指向本服务启动：

- `GET /api/v1/docs/{uuid}/` 经本服务 `download-link` 拿到内容，`content_invalid` 消失，说明下载链路和 JWT 校验成立；
- 该版本随后报 `Error connecting to Database`，原因是它要写 `sdoc_operation_log`，而测试机没有 MySQL——不是协议不兼容；
- 保存路径（`upload-file` → 写入 → 提交）由 Go 单测覆盖，并校验了 `r` token 被拒。

## 还没做的部分

- 评论、修订历史的持久化（需要 seahub 的评论/修订表语义）；
- 编辑器页面本身。sdoc-server 镜像只提供 API 和 socket.io，不包含编辑器前端；官方编辑器资源在 seahub 的前端包里。要让用户真正“打开即编辑”，还需要一个承载编辑器的页面（自研或复用 seahub 前端资源）。
