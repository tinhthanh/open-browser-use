## [2026-11-29 14:30] | Task: 修复压实后的 LevelDB 中 instanceId 反查失败

### 🤖 Execution Context

- **Agent ID**: `Claude Code`
- **Base Model**: `Claude Opus 5.5`
- **Runtime**: `Claude Code CLI`

### 📥 User Query

> 某个常用的 Chrome profile（extension 已安装、已启用、窗口已打开）一直显示 `open: false`，
> 其他 profile 正常。拉取仓库排查原因并修复。

### 🛠 Changes Overview

**Scope:** `cmd/open-browser-use`（host / CLI 的 profile 反查）

**Key Actions:**

- **[定位]**: `resolveProfileForInstanceID` 对 `Local Extension Settings/<id>/*.{log,ldb}`
  做原始字节匹配。LevelDB 把 write-ahead log 压实成 `.ldb` sorted table 后，数据块经
  Snappy 压缩，UUID 会被反向引用拆开（实测：`fe7757cc…3-47c1-…`，`-85f` 变成一次 copy），
  原始字节匹配失败，于是该 profile 的连接无法反查，显示为未打开。最常被 agent 使用的
  profile 写入最多、最先被压实，所以只有它出问题。
- **[修复]**: 新增 `leveldb_scan.go`：原始匹配失败且文件是 `.ldb`/`.sst` 时，按 footer →
  index block → data block 解析 table，Snappy 解压后再匹配。不引入新依赖（自带最小的
  Snappy block 解码器和 block 解析）。
- **[测试]**: `leveldb_scan_test.go` 构造一个数据块被 Snappy 压缩、UUID 被 copy 拆开的
  table（原始字节里不含 UUID），覆盖 Snappy 解码（literal、重叠 copy、越界/长度错误）、
  table 匹配，以及 `resolveProfileForInstanceID` 对压实 profile 的反查。也用一个真实
  压实后的 profile 文件本地验证过（原始匹配 false，解析后 true），样本未入库。

### 🧠 Design Intent (Why)

profile 反查依赖 instanceId 出现在 profile 的扩展存储里；LevelDB 压实是 Chrome 的正常行为，
不能假设值总以明文存在。保留原始匹配作为快速路径，只在未命中时解析 `.ldb`，
保持零新依赖并对损坏或未知格式安全退出（视为未命中）。

### 📁 Files Modified

- `cmd/open-browser-use/leveldb_scan.go`
- `cmd/open-browser-use/leveldb_scan_test.go`
- `cmd/open-browser-use/main.go`
- `docs/ARCHITECTURE.md`
