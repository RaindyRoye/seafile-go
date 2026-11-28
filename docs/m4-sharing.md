# M4：共享 / 组库与权限模型

## 1. 模型

一个库只有一个 owner，其他人通过 `repo_shares` 拿到访问权：

```
repos          (owner 是 user id)
repo_shares    (repo_id, share_type='user'|'group', target_id, permission='rw'|'r')
groups         (id, name, creator)
group_members  (group_id, user_id)
```

只有两级权限，这是刻意的：官方客户端在 `download-info` 里只认 `rw` / `r`，桌面 daemon 把非 `rw` 一律当只读。
多加一级（比如「可上传但不可删除」）客户端根本表达不出来，只会让服务端行为和客户端预期错位。

**有效权限**取最强的一档：owner 与管理员恒为 `rw`；直接共享与组共享同时存在时取 `rw`。

## 2. 权限收口在哪

这件事必须只有一处判断，否则一定会漏。现在只有两个函数：

| 层 | 函数 | 调用点 |
|---|---|---|
| Web / api2 / 手机 | `writeAllowed`（server 包） | 上传、建目录、删除、改名、版本回退、回收站操作、库改名/删库 |
| 同步协议 | `canWrite`（protocol 包） | `PUT commit/{id}`、`PUT commit/HEAD`、`PUT block/{id}`、`recv-fs`、`upload-link`/`update-link`、`/seafhttp/upload-api` |

读路径（浏览、下载、Range、历史、`GET commit`、`pack-fs`、`check-*`）只要求「有访问权」，不要求 `rw`。

库改名与删库额外要求**必须是 owner**：被共享了 `rw` 也不等于能把别人的库改名或删掉。

## 3. 客户端看到什么

- `GET /api2/repos/` 现在返回自己拥有的 + 直接共享的 + 组共享的，每条带 `permission` 与 `share_type`；
- `GET /api2/repos/{id}/download-info/` 的 `permission` 反映真实权限（只读用户拿到 `r`）；
- `GET /seafhttp/repo/{id}/permission-check` 返回同一结论；
- 写请求被拒时统一返回 403 + `permission denied: read-only library`。

共享给只读用户后再用桌面客户端同步：客户端能拉取，但推送会被 403 挡住。**这一条没有用真实 seaf-daemon 验证过**——
本机只有一个客户端环境，要造两个 daemon 才能测只读端的失败路径，属于待验证项。

## 4. 组

- 组由创建者管理（加/移除成员），成员资格决定组共享是否生效；
- 组管理员角色、组内权限分级都**没有做**，只有「创建者」一种管理身份；
- 从组里移除某人，他立刻失去通过该组获得的所有库（有测试覆盖）。

## 5. 界面

- 侧栏：共享来的库标注「共享给我」，只读再标一个红色「只读」；
- 只读成员进入库后没有「上传文件 / 新建文件夹」，行内也没有「重命名 / 删除」，避免用户点了才吃 403；
- 「共享」「回收站」按钮对非 owner 隐藏——共享库的权限与回收站都是所有者的事；
- 共享对话框支持按邮箱加人（可选可读写/只读）、按组共享、就地改权限、移除。

截图：`docs/ui/share.png`（所有者视角）、`docs/ui/readonly.png`（只读成员视角，注意没有上传入口）。

## 6. 过程中真踩到的两个 bug

1. **列表把陌生人算成共享**：聚合权限的 SQL 写成 `CASE WHEN MAX(permission)='rw' THEN 'rw' ELSE 'r' END`，
   没有共享时 `MAX(...)` 是 NULL，`NULL='rw'` 为 NULL，于是落到 `ELSE 'r'` —— 任何登录用户都能在列表里看到全部库。
   改成按数值聚合再判档。这个 bug 只在「非共享用户看列表」时暴露，测试先写就能抓住。
2. **同步层只认 owner**：`repoUser` 原来先取库再比对 `u.ID == repo.Owner`，共享用户直接被判 403。
   改成先解析调用者，再用 `RepoByID(id, user, isAdmin)` 拿到带权限的库。

## 7. 未做 / 已知限制

- **按文件夹授权**（`/api2/repos/{id}/user-folder-perm/`）：未实现，权限粒度只到整个库。
- **共享通知**：不发邮件、不发消息，被共享的人要自己刷新列表才看得见。
- **用户查询只精确匹配邮箱**：避免任何登录用户枚举全站账号；代价是不能模糊搜索。
- **回收站属于 owner**：只读成员看不到别人的回收站（原先会泄露删除记录，已收紧）。
- **`head-commits-multi` 仍匿名**：与官方一致，只回 head commit id；库 id 是不可猜的 UUID，但这是个信息面。
- 组没有「管理员/普通成员」之分，也没有转让。
- 跨库去重仍未做：块按库隔离存，两个库放同一个文件还是两份。
