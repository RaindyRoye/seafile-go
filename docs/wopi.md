# WOPI Host：用 Collabora / ONLYOFFICE 在线编辑 Office 文件

Go 版服务端自己实现 WOPI host（存储侧），把 docx/xlsx/pptx 交给开源编辑器
Collabora Online CODE 或 ONLYOFFICE Docs 打开。浏览器只和编辑器交互，编辑器用
WOPI 协议回访本服务读写文件，文件始终留在 Seafile 的块存储里，不落到编辑器容器。

## 为什么是 WOPI，而不是 SeaDoc

SeaDoc 只编辑它自己的 `.sdoc` 格式，且需要一套 Node 编辑器前端；用户手上的
历史资料绝大多数是 Office 二进制格式，SeaDoc 打不开。WOPI 是微软 Office 的
开放协议，Collabora/ONLYOFFICE 都实现了客户端侧，我们只要做 host 侧，就能让
浏览器直接编辑原生 docx/xlsx/pptx，且保存回原文件、走原有版本历史。

两条路并存：

| 场景 | 编辑器 | 文件格式 |
| --- | --- | --- |
| 原生 Office | Collabora / ONLYOFFICE（WOPI） | docx/xlsx/pptx/odt/ods/odp |
| 结构化协作文档 | SeaDoc（`/api/v2.1/seadoc/*`） | `.sdoc` |

## 数据模型

- 文档 id 复用 SeaDoc 的 `file_uuid_map`（`EnsureFileUUID`）。同一文件在 SeaDoc 和
  WOPI 下是同一个 UUID；重命名只改映射里的 `parent_path/filename`，UUID 不变。
- WOPI token：`w1.<base64url(claims)>.<base64url(HMAC-SHA1)>`，claims 为
  `{i:uuid, r:repo, u:user, m:"rw"|"r", e:过期秒}`，签名密钥复用
  `accessSecret()`（与下载链接同一把）。默认有效期 8 小时。
- 锁：进程内 map，TTL 30 分钟。重启即失效；打开的编辑会话本来就随重启断开，
  单节点部署可以接受。多节点需要换成 Redis/DB。

## 端点

| 方法 | 路径 | 作用 |
| --- | --- | --- |
| GET | `/wopi/files/{id}` | CheckFileInfo：文件名、大小、版本、可写性、锁能力 |
| GET | `/wopi/files/{id}/contents` | GetFile：按块流式输出原文件 |
| PUT/POST | `/wopi/files/{id}/contents` | PutFile：整文件写回，生成新 commit |
| POST | `/wopi/files/{id}` | `X-WOPI-Override`: LOCK / GET_LOCK / REFRESH_LOCK / UNLOCK / UNLOCK_AND_RELOCK |
| GET | `/api/v1/repos/{repo}/wopi-token?path=/a.docx` | 浏览器入口：签发 token、返回 `wopi_src` 与 `editor_url` |

`PutFile` 的行为：

1. 校验 token 的 `m=rw`，再实时查一次库权限，仓库加密则只读；
2. 若存在锁，必须带匹配的 `X-WOPI-Lock`，否则 409 + 当前锁；
3. 写入新文件对象，`Upsert` 到当前 head 的目录树，提交
   `Updated "x.docx" via WOPI.`，返回新的 `X-WOPI-ItemVersion`。

`editor_url` 不是硬编码路径，而是启动后拉取编辑器的 `/hosting/discovery`，
取 `<action name="edit">` 的 `urlsrc` 模板，替换 `<WOPISrc>` 再拼 `access_token`。
因此 Collabora 的带哈希路径（`/browser/<hash>/cool.html`）和不同版本都能适配；
discovery 结果缓存 10 分钟，失败时退回 `/browser/dist/cool.html`。

## 配置

```bash
./bin/seafile-server serve \
  --data /srv/seafile-data --addr 0.0.0.0:8082 \
  --wopi-url https://collab.example.com \
  --seadoc-key "$SEADOC_PRIVATE_KEY"
```

- `--wopi-url` / `WOPI_SERVER_URL`：编辑器基址，用于 iframe。
- `--wopi-discovery-url` / `WOPI_DISCOVERY_URL`：从哪里拉 `/hosting/discovery`，默认等于
  `--wopi-url`。同机部署时可填 `http://127.0.0.1:9980`，避开公网域名回环。
- `--public-url` / `SEAFILE_PUBLIC_URL`：强制 `wopi_src` 的 scheme+host，不再取请求头。
  当浏览器用 `127.0.0.1` 访问、而编辑器在容器里时必须设置。
- Web UI 的“在线编辑”按钮只在 `--wopi-url` 配置后出现（`/server-info` 的 `wopi` 字段）。
- `wopi_src` 里的主机名取自请求的 `Host`/`X-Forwarded-*`。**Collabora 容器必须能访问这个地址**，
  所以不能填 `127.0.0.1`，要用容器可达的内网 IP 或域名。

### Collabora 侧

```yaml
services:
  code:
    image: collabora/code:24.04
    environment:
      aliasgroup1: "https://files.example.com:443"
      extra_params: "--o:ssl.enable=false --o:ssl.termination=true"
    ports: ["9980:9980"]
```

- `aliasgroup1` 必须覆盖 `wopi_src` 的 scheme+host+port，否则 COOL 拒绝加载文档。
- 反代到 9980 时要透传 WebSocket（`/cool/` 路径）。
- iframe 所在页面需要允许 `frame-ancestors` 指向本站；Collabora 默认按 aliasgroup 放行。
- `access_token` 走 query，Collabora 会原样回传；本服务同时接受
  `Authorization: Bearer`，便于 ONLYOFFICE 某些版本。

### ONLYOFFICE 侧（可选）

ONLYOFFICE Docs 6.4+ 支持 WOPI，但需要在 `local.json` 打开
`services.CoAuthoring.wopi.enable=true`，并把本服务加入允许的 WOPI 主机。
其 discovery 同样是 `/hosting/discovery`，实现不用改。

## 同机部署时 127.0.0.1 能不能用

关键不是“同一台机器”，而是**编辑器和 seafile-server 是否共享同一个网络命名空间**。
`wopi_src` 是交给 Collabora 去访问的，浏览器不会访问它。

| Collabora 的部署方式 | `wopi_src` 用 127.0.0.1 | 说明 |
| --- | --- | --- |
| 原生包 / systemd，直接跑在宿主机 | 可以 | 和 seafile-server 同网络栈，`http://127.0.0.1:18082` 可达 |
| Docker `--network host`（Linux） | 可以 | 容器共享宿主网络栈；仍需 `aliasgroup` 放行 |
| Docker 默认 bridge 网络 | **不行** | 容器里的 `127.0.0.1` 是容器自己，不是宿主机 |
| docker-compose 两个服务 | **不行** | 用服务名，如 `http://seafile:8082` |
| Docker Desktop（Mac/Windows） | 不行 | 用 `host.docker.internal`，并加 `--add-host` |

Docker bridge 下正确的组合：

```bash
# seafile 必须监听 0.0.0.0，不能只监听 127.0.0.1
./bin/seafile-server serve --addr 0.0.0.0:18082   --wopi-url https://collab.example.com   --wopi-discovery-url http://127.0.0.1:9980   --public-url http://172.17.0.1:18082      # docker0 网关，容器可达
```

或者给 Collabora 容器加 host 映射，`--public-url http://host.docker.internal:18082`：

```bash
docker run --add-host host.docker.internal:host-gateway ...
```

同时 `aliasgroup1` 要写成容器实际访问的那个 origin，例如
`aliasgroup1: "http://172.17.0.1:18082"`；Collabora 会校验 `wopi_src` 的
scheme+host+port，不匹配就拒绝加载。

**推荐**：同机部署优先用原生 Collabora 或 `--network host`，`127.0.0.1` 最省事；
用 bridge 网络时不要图省事写 `127.0.0.1`，那一定会失败。

## 已验证

- `go test ./internal/protocol/`：CheckFileInfo 字段、GetFile 内容、锁冲突、
  PutFile 无锁 409 / 有锁成功、UNLOCK、跨文件 token 拒绝、只读 token 拒绝写、
  重命名后 UUID 仍可打开、`Size` 为 JSON number。
- 实测（mock discovery + 本机服务）：登录 → 建库 → 上传 `demo.docx` →
  `wopi-token` 返回带哈希的 `editor_url` → 用 `wopi_src + access_token` 取
  CheckFileInfo，`Size=15`、`UserCanWrite=true`。
- 实测 `--wopi-url`（公网编辑器）与 `--wopi-discovery-url http://127.0.0.1:19001`
  分离：discovery 走本地，`wopi_src` 用 `--public-url http://192.168.1.50:18082`，
  `editor_url` 同时带正确的公网 `WOPISrc`。
- **未做**：真实 Collabora/ONLYOFFICE 容器联调（当前 VM 无容器运行时）。协议层
  已按规范覆盖编辑器实际调用的端点，但 discovery/反代/`aliasgroup` 需在部署环境验证。

## 已知限制

- 只实现整文件 PutFile，不实现 PutRelativeFile / RenameFile / DeleteFile；
  编辑器“另存为/重命名”会退回普通保存，不影响主流程。
- 锁在内存，单节点；多节点需外置锁。
- 加密仓库只读打开（避免在编辑器侧解密）。
- 没有做 WOPI 的 `X-WOPI-Proof`（旧版 Office 校验）；Collabora/ONLYOFFICE 不需要。
