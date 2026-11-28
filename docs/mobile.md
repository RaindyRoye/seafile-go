# 移动端（iOS / Android）兼容

移动端不是同步协议的另一套实现，而是**同一台服务器上的 per-file REST 层**：App 浏览目录、按 URL 上传/下载单个文件、
改文件名、删除，全部走 `/api2`；字节传输走 `/seafhttp/files/...` 与 `/seafhttp/upload-api/...`。
桌面客户端那套「提交 + 对象图 + 块」的同步协议，App 基本不用。

## 1. 验证方式（先把边界说清楚）

- Seafile 的 **iOS 客户端是开源的**（`haiwen/seafile-ios`），请求形状直接从 `Pod/Classes/` 里读出来的，不是猜的：
  `SeafDir.m`（目录列表）、`SeafUploadOperation.m`（上传）、`SeafDownloadOperation.m`（下载）、
  `SeafFileOperationManager.m`（新建/改名/删除/建目录）。
- **Android 客户端与两端上架包都是闭源的**，本环境也没有模拟器/真机，所以**没有做过真机点按测试**。
  我们的验证是「按 iOS 源码逐条复现请求序列」：`internal/protocol/mobile_test.go`（进程内）+
  `scripts/mobile-api-test.sh`（真实 socket 上跑 28 项断言）。
- 结论口径：**接口契约已对齐并通过回放**；真机 UI 全流程未验。这个差别不能含糊。

## 2. App 实际调用的接口

| 方法 | 路径 | 用途 | 返回必须是什么 |
|---|---|---|---|
| POST | `/api2/auth-token/` | 登录（表单） | `{"token": 40hex}` |
| GET | `/api2/repos/` | 库列表 | 数组 |
| GET | `/api2/repos/{id}/` | 库详情 | 对象，含 `permission` |
| GET | `/api2/repos/{id}/dir/?p=/&with_thumbnail=true` | 列目录 | `{"dirents":[{type,name,id,size,mtime,permission}]}` |
| GET | `/api2/repos/{id}/file/?p=/x` | 取下载地址 | **裸 JSON 字符串** + 响应头 `oid` |
| POST | `/api2/repos/{id}/file/?p=/x&reloaddir=true` | create/rename/move/delete 单文件 | 目录列表 |
| POST | `/api2/repos/{id}/dir/?p=/x&reloaddir=true` | mkdir/rename/delete 目录 | 目录列表 |
| POST | `/api2/repos/{id}/fileops/delete/?p=/&reloaddir=true` | 多选删除，`file_names=a:b:c` | 目录列表 |
| GET | `/api2/repos/{id}/file/detail/?p=/x` | 预览页信息 | `{"file":{id,size,mtime,type}}` |
| GET | `/api2/repos/{id}/upload-link/?p=/dir` | 取上传地址 | **裸 JSON 字符串** |
| GET | `/api2/repos/{id}/thumbnail/?size=48&p=/x.png` | 缩略图 | 图片字节 + 正确 Content-Type |
| POST | `/seafhttp/upload-api/{token}` | multipart 上传 | `{"id": <file obj id>, "size": N}` |
| GET | `/seafhttp/files/{token}/{name}` | 下载 / Range | 文件字节 |

## 3. 七个必须照抄的「怪癖」

1. **`/file/` 返回裸 JSON 字符串**（`"http://host/seafhttp/files/..."`），不是元数据对象。iOS 直接把它当 `NSString` 用；
   返回对象会导致下载静默失败。
2. **`oid` 在响应头里**，不在 body 里。App 拿它做本地缓存键，缺了会退回用 UUID，缓存永远命中不了。
3. **上传响应必须有 `id`**。App 把它记成本地 oid；没有就随机生成 UUID，之后本地与服务端的对象身份对不上。
4. **带 `reloaddir=true` 的写操作要回目录列表**，不是 `{"success":true}`。App 用这份列表做增量索引更新。
5. **多选删除是 `file_names=a:b:c`**（冒号分隔，不是数组、不是多次提交）。
6. **重复上传返回 409**，除非带 `replace=1`。上游语义如此，App 会把 409 当成「需要确认覆盖」。
7. **`Range` 必须支持**。视频播放器与文档预览靠它 seek；整包返回会让它每次拖动都从头下载。
   （官方 C fileserver 支持，我们第一版漏了，回放测试的 range 断言把它抓出来了。）

## 4. 令牌设计

官方做法：seahub 签发一个不透明 token，C fileserver 通过 RPC 解密出库/用户/操作。
我们两端都自己实现，所以用**无状态 HMAC**：`v1.<base64url(claims)>.<hmac-sha1>`，claims 里签入库 id、用户 id、
操作（download/upload）、路径、2 小时过期时间。密钥落在对象库根目录的 `access.secret`（0600，首次启动生成）。

好处是不用建表、不依赖 RPC；代价是**撤销只能靠等过期**——文件删除后旧下载链接在 2 小时内仍可能有效。
改签名、改 payload、换路径都会 403，这三点有测试。

## 5. 未做 / 未验

- **分片上传**（`upload-blks-link` → `upload-blks-api`）：iOS 源码里已显式关闭（"Chunked upload disabled"），
  Android 在大文件时会用。**未实现**，所以 Android 传超大文件可能失败。
- **`/api2/repos/{id}/files/?p=` 递归列表**（部分 Android 版本用它做全库索引）：未实现。
- **分享链接**（`shared-links`、`/f/{token}`）、**seadoc/wiki**：未实现，App 里对应入口会报错。
- **缩略图不缩放**：原图直出（>8 MB 或非 png/jpg/gif/webp 返回 404，App 退化成图标）。功能可用，流量不省。
- 加密库的密码流程（`op=setpassword`）未实现。
- 真机 UI 未点按验证（见第 1 节）。

## 6. 复跑

```bash
./scripts/dev-server.sh
./scripts/mobile-api-test.sh          # 28 项，真实 socket
go test ./internal/protocol/ -run TestMobileIOSSession -v
```

脚本按 App 的真实顺序走一遍：登录 → 建库 → 上传 3 MB → 列目录 → 下载比对 → Range → 建中文目录 →
上传到子目录 → 改名 → 建空文件 → 多选删除 → 详情 → 缩略图 → 篡改 token 必须 403 → 提交数核对。
