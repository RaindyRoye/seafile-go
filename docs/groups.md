# 群组 API

群组在内部仍以 `groups.id`（16 字节 hex）作为主键，`repo_shares.target_id` 也继续引用它；对外则暴露 `groups.seq` 这个稳定自增数字，因为官方 `/api2/groups/<int:id>/` 和 `/api/v2.1/groups/<int:id>/` 的 `<int:id>` 必须是整数。旧库升级时 `migrate()` 会补 `seq`、`parent_group_id`、`wiki_enabled` 和 `group_members.is_staff`，并按创建时间回填数字 id，不需要重建数据库。

## 已实现

| 方法 | 路径 | 说明 |
|---|---|---|
| GET/POST | `/api2/groups/`、`/api/v2.1/groups/` | 我参与的组列表 / 建组 |
| GET/PUT/DELETE | `/api2/groups/{id}/`、`/api/v2.1/groups/{id}/` | 详情 / 改名、转让群主、wiki 开关 / 解散 |
| GET/POST | `/api2/groups/{id}/members/`、`/api/v2.1/groups/{id}/members/` | 成员列表（`page`、`per_page`、`is_admin`）/ 加人 |
| GET/PUT/DELETE | `.../members/{email}/` | 单个成员 / 设撤组管理员 / 移除或退出 |
| POST | `.../members/bulk/` | 批量加人（`emails` 数组） |
| GET/POST | `/api2/groups/{id}/repos/`、`/api/v2.1/groups/{id}/libraries/` | 组共享库列表 / 新建库并共享给组 |
| DELETE | `.../repos/{repo_id}/`、`.../libraries/{repo_id}/` | 取消组共享（不删库） |
| GET/POST | `/api/v2.1/groups/{id}/group-owned-libraries/` | 组自有库列表 / 新建（`name`、`permission`） |
| PUT/DELETE | `.../group-owned-libraries/{repo_id}/` | 改名 / 删除组自有库 |
| PUT | `.../group-owned-libraries/{repo_id}/transfer/` | 转让给个人（`email`，可选 `reshare`） |
| GET | `/api/v2.1/all-groups/` | 全站组列表 |
| GET | `/api/v2.1/shareable-groups/` | 当前用户可共享到的组 |

组信息字段与官方一致：`id`（数字）、`parent_group_id`、`name`、`owner`（邮箱）、`created_at`（ISO 8601）、`admins`（邮箱数组）。成员记录包含 `email`、`name`、`contact_email`、`is_admin`（组管理员，不是站点管理员）。

## Web 页面

侧栏「群组」进入群组页：列表 → 新建 → 点进详情，详情里分「成员」和「资料库」两栏。群主/组管理员可以直接改名、邀请成员、设撤组管理员、新建组自有库；群主额外能转让和解散。普通成员只能看成员、打开组库，操作按钮会按角色隐藏，后端仍做同一套权限检查。

## 权限规则

- 看组、看成员、看组库：组员；站点管理员额外放行。
- 改名、加人、建组库：群主或组管理员。
- 转让群主、设撤组管理员、解散组：仅群主。
- 组管理员不能移除其他组管理员；群主不能被移除，也不能直接退出。
- 删除组只撤销 `repo_shares` 里的组授权和成员关系，库本身和文件不动。

## 组自有库

组自有库不是 `repo_shares`，而是仓库本身属于组：`repos.group_id` 指向 `groups.id`，`repos.group_perm` 存 `r` / `rw`，`repos.owner` 写成官方的伪邮箱 `<组数字 id>@seafile_group`。所有组成员在 `/api2/repos/`、同步和 WOPI 里按 `group_perm` 拿到权限；组管理员可以建、改名、删除和转让。

- 迁移会补 `repos.group_id`、`repos.group_perm` 和索引，已有个人库不受影响。
- 解散组会连同组自有库一起删除（对象留待 GC）；共享给组的个人库只撤共享，不删库。
- 转让只支持转给个人用户；转给另一个组（部门库）暂不支持。
- 组配额没有单独记账，`group_quota_usage` 按组自有库大小求和，`group_quota` 不下发。

## 尚未实现

- 组自有库的加密（`passwd`）不支持，创建时传密码会拒绝。
- 邀请链接、xlsx 批量导入、组内搜索成员、组内文件夹权限。
- 部门组（`parent_group_id < 0`）与组织上下文。
- 组 wiki 目前只持久化开关，不生成/托管 wiki 库。
