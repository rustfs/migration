# RustFS Migration

[English](README.md) | [Français](README_FR.md) | [Italiano](README_IT.md) | [Deutsch](README_DE.md) | [Español](README_ES.md) | **简体中文** | [日本語](README_JA.md) | [한국어](README_KO.md)

`migration` 是面向 S3 兼容对象存储（如 RustFS、MinIO 等）的**安全单向迁移工具**，采用路径风格寻址（Path-Style），配合本地 SQLite 断点记录与全文摘要校验，将源集群（`old`）中的现有对象可靠补齐至目标集群（`new`）。

四大核心安全保障：

- **永不覆盖**：向目标集群写入时，在 `PutObject` 与 `CompleteMultipartUpload` 上强制附加原子条件头 `If-None-Match: *`。目标已有同名对象时，工具会读取双端完整正文核对 SHA-256 与保留元数据——一致则记为 `done`，不一致则写入 `conflict.log` 并原样保留目标对象。
- **永不删除**：全程不调用 `DeleteObject` 或 `CopyObject`。分片上传中断或失败时仅中止当次未完成的分片会话（`AbortMultipartUpload`）。
- **断点续传**：对象清单与迁移状态持久化在本地 SQLite（WAL 模式 + 独立进程写锁）中，按 `Ctrl+C` 优雅退出后可随时续跑，已完成对象不会重复上传。
- **全文 SHA-256 回读校验**：每次上传完成后都会从目标端完整读回对象，逐字节校验大小、SHA-256 与保留元数据，不依赖跨集群不可靠的 ETag 对比。

> [!IMPORTANT]
> **从开始扫描到最终 `diff` 验收与割接完成，必须在外部冻结源集群的写入与删除**（含应用删除与桶生命周期过期清理），同时暂停目标端对历史清单对象的业务删除（或通过应用层墓碑协调）。`--source-frozen`（或 `source_frozen: true`）仅为运维人工确认声明，工具不会自动锁定 S3；生产上线前请务必确认目标存储服务的实际版本支持原子 `If-None-Match: *`。

## 文档导航

- **[完整中文使用手册](docs/MANUAL_ZH.md)** — 涵盖最小 IAM 策略模板、多平台安装、参数优先级、并发与限速调优、状态流转及排障指南。
- [设计说明（英文）](docs/DESIGN.md) · [历史审计报告（2026-10-29）](docs/AUDIT-2026-10-29.md) · [修复验证记录](docs/FIXES-2026-10-29.md) · [复测记录](docs/RETEST-2026-10-29.md)

## 安装

从 [GitHub Releases](https://github.com/rustfs/migration/releases) 或 [CI/CD 构建产物](https://github.com/rustfs/migration/actions/workflows/ci-cd.yml) 下载对应平台的安装包，并用随附的 `.sha256` 文件核验完整性：

- **Debian / Ubuntu（`.deb`）**：`rustfs-migration_0.2.0_amd64.deb` / `rustfs-migration_0.2.0_arm64.deb`
  ```bash
  sha256sum -c rustfs-migration_0.2.0_amd64.deb.sha256
  sudo dpkg -i rustfs-migration_0.2.0_amd64.deb
  ```
- **RHEL / Rocky / AlmaLinux / CentOS（`.rpm`）**：`rustfs-migration-0.2.0-1.x86_64.rpm` / `rustfs-migration-0.2.0-1.aarch64.rpm`
  ```bash
  sha256sum -c rustfs-migration-0.2.0-1.x86_64.rpm.sha256
  sudo rpm -Uvh rustfs-migration-0.2.0-1.x86_64.rpm
  ```
- **Linux 独立二进制 / `.tar.gz` 压缩包**：`migration-linux-amd64(.tar.gz)` / `migration-linux-arm64(.tar.gz)`
- **Windows（`amd64`）**：`migration-windows-amd64.zip` / `migration-windows-amd64.exe`
- **源码编译**（Go 1.26+，内置纯 Go SQLite 驱动，无需 CGO）：
  ```bash
  git clone https://github.com/rustfs/migration.git
  cd migration
  CGO_ENABLED=0 go build -trimpath -o bin/migration .
  ```

通过 `.deb` / `.rpm` 安装后，可执行程序位于 `/usr/bin/migration`，配置模板位于 `/etc/rustfs-migration/config.example.yaml`。

## 快速上手

```bash
# 1. 为本次迁移建立独立目录，拷贝配置模板并收敛文件权限
mkdir -p ./jobs/cutover-01/spool
cp config.example.yaml ./jobs/cutover-01/config.yaml
chmod 600 ./jobs/cutover-01/config.yaml
# 编辑 ./jobs/cutover-01/config.yaml，填写源/目标地址、凭据与状态路径

# 2. 只读探活，列出源集群上的全部桶
migration list -c ./jobs/cutover-01/config.yaml

# 3. 确认源端已在外部停写停删后，扫描并搬运对象（限制源端读带宽 30 MB/s）
migration run -c ./jobs/cutover-01/config.yaml --source-frozen --workers 16 --rate-limit 30M

# 4. 离线查看本地 SQLite 状态统计（不请求 S3）
migration status -c ./jobs/cutover-01/config.yaml

# 5. 双端保持静止，执行全文 SHA-256 与元数据终验
migration diff -c ./jobs/cutover-01/config.yaml --workers 32
```

切勿仅凭 `migration run` 退出码为 `0` 就下线旧集群：割接放行前请务必确认 `status` 中 `FAILED=0`、`PENDING=0`，逐条审阅 `CONFLICT` 与 `SKIPPED` 记录，且最终 `migration diff` 退出码为 `0`。

## 配置速览

```yaml
old:                                    # 源集群（只读）
  endpoint: "https://old.example.com"
  access_key: "OLD_AK"
  secret_key: "OLD_SK"
  region: "us-east-1"
  session_token: ""                     # 选填：STS 临时令牌

new:                                    # 目标集群（读写，需自动建桶时须具备 s3:CreateBucket）
  endpoint: "https://new.example.com"
  access_key: "NEW_AK"
  secret_key: "NEW_SK"
  region: "us-east-1"
  session_token: ""

bucket: ""                              # 留空 = 迁移源端全部桶；填桶名 = 单桶模式
source_frozen: false                    # 仅在外部完成停写停删后设为 true
db_path: "./jobs/cutover-01/migration.db"
conflict_log: "./jobs/cutover-01/conflict.log"
spool_dir: "./jobs/cutover-01/spool"    # 默认跟随 db_path 所在目录
spool_max_bytes: 1073741824             # 并发临时落盘总预算（默认 1 GiB）

workers: 16                             # 对象并发数（1~1024；YAML 写 0 或省略取 16）
multipart_threshold: 52428800           # 分片阈值（默认 50 MiB）
multipart_part_size: 16777216           # 分片大小（默认 16 MiB，范围 5 MiB ~ 5 GiB）
multipart_concurrency: 4                # 单对象分片并发（1~64；与 workers 乘积 <= 4096）
rate_limit: 0                           # 源端读取总带宽上限（如 20M、20MiB；0 = 不限速）
list_max_keys: 100                      # ListObjectsV2 每页条数上限（1~1000；0 或省略取 100）
response_header_timeout: "60s"          # 等待 HTTP 响应头超时（0 或省略取 60s，上限 1h）
max_attempts: 5                         # 单次 S3 请求最大尝试次数（1~100；0 或省略取 5）
```

- **严格校验**：配置包含未知字段或多份 YAML 文档会立即报错退出；端点 URL 仅接受纯 `http://` 或 `https://`，不可带账密、查询参数或 `#` 锚点。
- **生效优先级**：`命令行参数 > 环境变量 > YAML 配置 > 内置默认值`。
- **环境变量**：`OLD_ENDPOINT`、`OLD_AK`、`OLD_SK`、`OLD_REGION`、`OLD_SESSION_TOKEN`、`NEW_ENDPOINT`、`NEW_AK`、`NEW_SK`、`NEW_REGION`、`NEW_SESSION_TOKEN`、`REGION`、`BUCKET`、`DB_PATH`、`CONFLICT_LOG`、`SPOOL_DIR`、`WORKERS`、`MULTIPART_CONCURRENCY`、`RATE_LIMIT`、`LIST_MAX_KEYS`、`RESPONSE_HEADER_TIMEOUT`、`MAX_ATTEMPTS`（兼容 `AWS_MAX_ATTEMPTS`）、`SOURCE_FROZEN`、`AWS_CA_BUNDLE`。

关于 `0` 值在不同层级的含义、十进制 `MB` 与二进制 `MiB` 换算、磁盘预算和排障说明，请阅读 [完整中文使用手册](docs/MANUAL_ZH.md)。

## 常用命令

| 命令 | 说明 | 是否写目标端 |
| :--- | :--- | :--- |
| `migration list` | 列出源集群所有桶及创建时间（UTC） | 否 |
| `migration scan` | 单线程遍历 `ListObjectsV2` 建立本地 SQLite 清单 | 否 |
| `migration run` | **推荐**：按桶依次执行扫描与复制 | 是（条件写入，绝不覆盖） |
| `migration migrate` | 基于已完成扫描的清单，复制 `pending` 与 `failed` 对象 | 是（条件写入，绝不覆盖） |
| `migration status` | 查看本地 SQLite 各桶计数（可与迁移并行运行） | 否 |
| `migration diff` | 核对两端桶、大小、保留元数据及全文 SHA-256 | 否（读双端正文，不受限速） |

常用校验与门禁开关：
- `run --strict` / `migrate --strict`：只要状态库仍存在任何 `pending`、`failed`、`conflict` 或 `skipped` 记录（含历史遗留），即返回非零退出码。
- `diff --extra`：额外报告仅目标端存在的对象键（仅作提示，不单独引发失败）。
- `diff --strict`：目标端多出桶或对象时同样返回失败退出码。
- `diff --issues-jsonl <新文件路径>`：将全部差异按 JSON Lines 流式写入新文件，拒绝覆盖已有文件。

## 迁移边界

- **会迁移**：对象当前正文、`Content-Type`（缺省归一为 `application/octet-stream`）、`Cache-Control`、`Content-Disposition`、`Content-Encoding`、`Content-Language`、`Expires` 及自定义元数据 `x-amz-meta-*`。
- **不迁移**：历史版本、删除标记、对象标签、ACL、存储类型、源端 SSE 加密参数、对象锁 / 合规保留期、桶策略、CORS 与生命周期规则。

## 本地测试与验收

```bash
go test ./...
go test -race ./...
go vet ./...

# 可选：拉起两个本地隔离 RustFS 实例进行真实服务验证
python3 scripts/audit-local-rustfs.py \
  --rustfs-binary /absolute/path/to/rustfs --expect-version 1.0.4
```

## 开源协议

基于 [Apache License 2.0](LICENSE) 许可发布。Copyright 2024–2026 RustFS, Inc.
