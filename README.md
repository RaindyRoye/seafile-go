# seafile-go

用 Go 重写 Seafile 服务端。M0 阶段：**同步引擎地基**（内容定义分块、内容寻址对象、commit DAG、树遍历、完整性校验）。

## 当前状态

| 里程碑 | 状态 |
|---|---|
| M0 引擎 | ✅ 完成 |
| M1 Web 端 | ⏳ 下一步 |
| M2 官方客户端同步协议 | 待开工 |

## 快速验证

```bash
go build -o bin/seafile-server ./cmd/seafile-server
go test ./...

# 1. 建库
./bin/seafile-server init --store ./storage

# 2. 把一个目录提交成 commit
./bin/seafile-server commit --store ./storage \
  --repo-id abcdefabcdefabcdefabcdefabcdefabcdefabcd \
  --dir ./src --creator 2222...2222 --creator-name alice \
  --desc "initial" --repo-name demo --repo-desc "demo lib"

# 3. 导出并逐字节比对
./bin/seafile-server export --store ./storage --repo-id <repo> --commit <commit> --dest ./out
diff -r ./src ./out

# 4. 完整性校验（缺失对象 / 孤儿对象）
./bin/seafile-server fsck --store ./storage --repo-id <repo> --commit <commit>

# 5. 看某个文件被切成哪些块
./bin/seafile-server chunk --file ./big.bin
```

## 与原版 Seafile 的兼容点（已按源码核对）

| 项 | 值 | 来源 |
|---|---|---|
| 分块算法 | Rabin 滚动指纹，poly `0xbfe6b8a5bf378d83` | `common/cdc/rabin-checksum.c` |
| 分块参数 | 窗口 48B，目标 1MB，最小 256KB，最大 4MB，break `0x0013` | `common/cdc/cdc.c` |
| 文件对象 | `{"block_ids":[...],"size":N,"type":1,"version":1}`，id = SHA1(JSON) | `common/fs-mgr.c` |
| 目录对象 | `{"dirents":[...],"type":3,"version":1}`，dirents 按名字**降序** | `common/fs-mgr.c` |
| 目录 dirent | 文件含 `modifier`/`size`，目录不含 | `add_to_dirent_array` |
| 空目录 | id = 40 个 0，不落盘 | `seaf_dir_save` |
| commit id | `SHA1(root_id\0 + creator\0 + [creator_name\0] + desc\0 + hton64(ctime))` | `compute_commit_id` |
| 存储布局 | `<root>/<blocks|fs|commits>/<repo_id>/<id[:2]>/<id[2:]>` | `obj-backend-fs.c` |

`internal/chunker` 的黄金测试向量由原版 C 实现（`rabin-checksum.c` + `cdc.c` 的扫描循环）离线生成，5 组用例（8MB 随机 / 20MB 全零 / 12MB 周期 / 300KB 小文件 / 空文件）边界逐字节一致。C 参考实现只用于生成向量，不进仓库，避免 AGPL 代码混入。

## 目录结构

```
cmd/seafile-server      CLI：init/chunk/commit/export/fsck/serve(占位)
internal/chunker        Rabin 指纹 + CDC 切块
internal/store          对象存储抽象 + local 实现（s3 待 M1）
internal/core           对象模型（file/dir/commit）、建树、导出、fsck
```

## 已知限制（M0 范围外）

- 对象序列化目前不压缩（原版 v1 对象经 zlib 落盘，读取时按魔数识别）；上线前需补 `seaf_obj_store` 的压缩兼容。
- 只有 local 存储后端，S3/RustFS 由同一 `Store` 接口扩展。
- 无并发写锁、无 GC、无加密库、无 Web/协议层。
- 每对象一次 fsync，小文件批量提交偏慢（见 `docs/bench.md`）。
