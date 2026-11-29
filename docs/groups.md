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
| GET | `/api/v2.1/all-groups/` | 全站组列表 |
| GET | `/api/v2.1/shareable-groups/` | 当前用户可共享到的组 |

组信息字段与官方一致：`id`（数字）、`parent_group_id`、`name`、`owner`（邮箱）、`created_at`（ISO 8601）、`admins`（邮箱数组）。成员记录包含 `email`、`name`、`contact_email`、`is_admin`（组管理员，不是站点管理员）。

## 权限规则

- 看组、看成员、看组库：组员；站点管理员额外放行。
- 改名、加人、建组库：群主或组管理员。
- 转让群主、设撤组管理员、解散组：仅群主。
- 组管理员不能移除其他组管理员；群主不能被移除，也不能直接退出。
- 删除组只撤销 `repo_shares` 里的组授权和成员关系，库本身和文件不动。

## 尚未实现

- 组自有库（`group-owned-libraries`）：官方这是 Pro 功能，需要群组作为仓库 owner 的配额/伪用户模型。本版返回 `501`，不伪装成功。
- 邀请链接、xlsx 批量导入、组内搜索成员、组内文件夹权限。这些不阻挡官方客户端同步组共享库，但对应网页入口仍不完整。
- 部门组（`parent_group_id < 0`）与组织上下文。
- 组 wiki 目前只持久化开关，不生成/托管 wiki 库。
