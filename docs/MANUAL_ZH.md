# RustFS Migration 中文使用手册

[English](MANUAL.md) | [Français](MANUAL_FR.md) | [Italiano](MANUAL_IT.md) | [Deutsch](MANUAL_DE.md) | [Español](MANUAL_ES.md) | **简体中文** | [日本語](MANUAL_JA.md) | [한국어](MANUAL_KO.md)

← 返回 [中文首页 README](../README_ZH.md)

`migration` 是面向 S3 兼容对象存储（如 RustFS、MinIO 等）的**单向离线与割接迁移工具**，用于将源集群（`old`）中的现有对象安全补齐至目标集群（`new`）。

它的核心设计原则是**宁可停下报错，绝不破坏目标数据**：

- **永不覆盖**：向目标端写入时强制携带 `If-None-Match: *` 条件头（覆盖 `PutObject` 与 `CompleteMultipartUpload`）。若目标端已存在同名对象，工具会自动读取双端完整正文计算 SHA-256 并比对保留元数据——完全一致则记为完成（`done`），不一致则记入冲突日志（`conflict.log`）并原样保留目标对象。
- **永不删除**：全程不调用 `DeleteObject` 或 `CopyObject`；分片上传中途失败时，仅中止当次未完成的分片会话（`AbortMultipartUpload`），绝不触碰已提交对象。
- **断点续传**：所有对象清单与迁移进度均持久化在本地 SQLite 数据库（WAL 模式 + 独立进程写锁）中，中断后可直接续跑。
- **端到端强校验**：每次上传完成后都会从目标端完整读回对象正文，逐字节核对大小、全文 SHA-256 摘要及保留元数据，不依赖跨集群不可靠的 ETag 对比。

```mermaid
flowchart LR
    freeze["1. 业务侧冻结源端写删"] --> list["2. migration list 连通探活"]
    list --> run["3. migration run 扫描并复制"]
    run --> status["4. migration status 核查进度"]
    status --> diff["5. migration diff 双端全文终验"]
    diff --> cutover["6. 审阅冲突与跳过记录后正式下线旧集群"]
```

---

## 一、适用场景与功能边界

### 1. 典型适用场景

- **新老集群割接补数**：业务新写入已切流至新集群（或正处于停写窗口），需要将旧集群沉淀的历史对象安全搬迁补齐至新集群。
- **跨机房 / 跨集群单向归档复制**：在源桶静止窗口期内，将指定桶或整套实例的数据完整复制到新集群，并通过全文摘要核验交付。

### 2. 迁移范围对照

| 维度 | 包含 / 支持 | 不包含（需另行规划） |
| :--- | :--- | :--- |
| **对象数据** | 当前最新版本的对象正文（含 `0` 字节空对象与超大分片对象） | 多版本历史（Versioning）、删除标记（Delete Marker） |
| **HTTP 头与元数据** | `Content-Type`（未设置时按 S3 标准归一为 `application/octet-stream`）、`Cache-Control`、`Content-Disposition`、`Content-Encoding`、`Content-Language`、`Expires`、自定义元数据 `x-amz-meta-*` | 对象标签（Tagging）、对象 ACL、存储类型（Storage Class） |
| **安全与桶级配置** | 目标桶不存在时自动创建基础桶（`CreateBucket`）；遵循目标集群默认加密策略 | 桶策略（Bucket Policy）、生命周期规则（Lifecycle）、CORS、对象锁（Object Lock / 合规保留期）、源端 SSE 加密参数 |
| **同步语义** | 冻结窗口内的单次全量迁移、中断断点续跑、重扫补齐新增对象 | 实时增量复制、双活双向同步、跨集群删除同步 |

---

## 二、迁移前必读（安全红线与最小权限）

> [!IMPORTANT]
> 命令行参数 `--source-frozen`（以及 `source_frozen: true` / `SOURCE_FROZEN=true`）只是运维人员的**人工确认声明**，工具本身不会替你修改 S3 桶策略或拦截业务流量。必须在业务侧或存储网关层真正完成停写停删后，再开启该开关。

正式启动生产迁移前，请逐项落实以下四项前提：

1. **全程冻结源端写入与删除**
   从开始扫描（`scan` / `run`）一直到最终验收（`diff`）通过并完成割接期间，源集群必须停止一切对象覆盖写、应用侧删除以及生命周期（Lifecycle）自动过期清理。
2. **暂停或协调目标端对历史对象的删除**
   若业务已切流至新集群，切勿在迁移结束前直接在目标端删除旧清单里存在的对象键——否则续跑或重扫迁移时，工具会把源端同名老数据重新补回目标端。若业务在割接期确需删数据，必须在应用层通过删除墓碑（Tombstone）机制自行屏蔽。
3. **验证目标集群支持原子条件写**
   目标存储服务的实际运行版本必须在 `PutObject` 与 `CompleteMultipartUpload` 接口上严格实现 `If-None-Match: *` 原子语义，避免业务并发写入的新对象被覆盖。
4. **按最小权限原则配置访问密钥**

### 源集群（`old`）推荐只读策略示例

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": [
        "s3:ListAllMyBuckets",
        "s3:ListBucket",
        "s3:GetObject",
        "s3:GetObjectVersion"
      ],
      "Resource": [
        "arn:aws:s3:::*",
        "arn:aws:s3:::*/*"
      ]
    }
  ]
}
```

### 目标集群（`new`）推荐读写策略示例

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": [
        "s3:ListAllMyBuckets",
        "s3:CreateBucket",
        "s3:ListBucket",
        "s3:GetObject",
        "s3:PutObject",
        "s3:AbortMultipartUpload"
      ],
      "Resource": [
        "arn:aws:s3:::*",
        "arn:aws:s3:::*/*"
      ]
    }
  ]
}
```

> [!TIP]
> 若迁移时显式指定了单个桶名（如 `bucket: "photos"`），可将上述策略中的 `*` 收敛为 `arn:aws:s3:::photos` 与 `arn:aws:s3:::photos/*`，并去掉 `s3:ListAllMyBuckets`；若目标桶已提前建好，还可进一步去掉 `s3:CreateBucket`。

---

## 三、安装与部署

可从 [GitHub Releases](https://github.com/rustfs/migration/releases) 获取对应系统和架构的发行包。安装或解压前，请先使用随附的 `.sha256` 或 `SHA256SUMS` 校验文件完整性。

### 1. Debian / Ubuntu 系统（`.deb` 安装包）

```bash
# amd64 架构（ARM64 服务器请替换为 rustfs-migration_0.3.0_arm64.deb）
sha256sum -c rustfs-migration_0.3.0_amd64.deb.sha256
sudo dpkg -i rustfs-migration_0.3.0_amd64.deb

migration --version
```

### 2. RHEL / Rocky / AlmaLinux / CentOS 系统（`.rpm` 安装包）

```bash
# x86_64 架构（ARM64 服务器请替换为 rustfs-migration-0.3.0-1.aarch64.rpm）
sha256sum -c rustfs-migration-0.3.0-1.x86_64.rpm.sha256
sudo rpm -Uvh rustfs-migration-0.3.0-1.x86_64.rpm

migration --version
```

通过 `.deb` 或 `.rpm` 安装后，文件路径布局如下：
- 可执行程序：`/usr/bin/migration`
- 配置模板：`/etc/rustfs-migration/config.example.yaml`
- 许可证与说明文档：`/usr/share/doc/rustfs-migration/`

### 3. Linux 独立二进制与 `.tar.gz` 压缩包

```bash
sha256sum -c migration-linux-amd64.tar.gz.sha256
tar -xzf migration-linux-amd64.tar.gz
./migration --version
```

### 4. Windows 平台（`amd64`）

校验并解压 `migration-windows-amd64.zip`（或直接使用 `migration-windows-amd64.exe`），在 PowerShell 中执行：

```powershell
.\migration.exe --version
```

### 5. 从源码编译

需要 Go 1.26 及以上版本（内置纯 Go SQLite 驱动，无需 CGO 依赖）：

```bash
git clone https://github.com/rustfs/migration.git
cd migration
CGO_ENABLED=0 go build -trimpath -o bin/migration .
```

---

## 四、五分钟快速上手

下面演示一次标准生产割接迁移的完整闭环操作：

```bash
# 1. 为本次迁移建立独立目录，拷贝配置模板并限制配置文件读写权限
mkdir -p ./jobs/cutover-202611/spool
cp /etc/rustfs-migration/config.example.yaml ./jobs/cutover-202611/config.yaml
chmod 600 ./jobs/cutover-202611/config.yaml

# 2. 编辑 ./jobs/cutover-202611/config.yaml，填入源/目标集群地址与密钥

# 3. 连通性探活：只读列出源集群上的全部存储桶
migration list -c ./jobs/cutover-202611/config.yaml

# 4. 确认源集群已在外部停写停删后，启动扫描与搬运（限制源端读取速率为 30 MB/s）
migration run -c ./jobs/cutover-202611/config.yaml --source-frozen --workers 16 --rate-limit 30M

# 5. 查看本地 SQLite 状态统计（纯本地只读，不消耗 S3 请求）
migration status -c ./jobs/cutover-202611/config.yaml

# 6. 双端保持静止，执行全量 SHA-256 与元数据终验
migration diff -c ./jobs/cutover-202611/config.yaml --workers 32
```

> [!WARNING]
> **切勿仅凭 `migration run` 返回退出码 `0` 就直接下线旧集群！**
> 割接放行前必须同时核实：`status` 输出中 `FAILED=0` 且 `PENDING=0`，逐条审阅 `CONFLICT`（冲突日志）与 `SKIPPED`（源端缺失）记录符合业务预期，且最终在静止窗口下执行 `migration diff` 返回退出码 `0`。

---

## 五、配置文件与参数详解

### 1. 完整配置模板（`config.yaml`）

配置文件只允许包含单个 YAML 文档，且**写错未知字段名会直接报错退出**（避免把 `bucket` 误拼成 `buckets` 后在不知情的情况下跑成全桶迁移）。跨公网或不可信网络传输时请务必启用 `https://`。

```yaml
old:                                              # 源集群（只读，固定使用 Path-Style 路径寻址）
  endpoint: "http://10.0.1.10:9000"               # 仅填 http(s)://主机:端口，不可包含账密、?查询串或 #锚点
  access_key: "OLD_ACCESS_KEY"
  secret_key: "OLD_SECRET_KEY"
  region: "us-east-1"                             # 省略默认 us-east-1
  session_token: ""                               # STS 临时凭据令牌（长期密钥留空即可）

new:                                              # 目标集群（读写，源与目标规范化地址不可相同）
  endpoint: "http://10.0.2.20:9000"
  access_key: "NEW_ACCESS_KEY"
  secret_key: "NEW_SECRET_KEY"
  region: "us-east-1"
  session_token: ""

# 迁移范围：填单个桶名则只迁该桶；留空 "" 表示迁移源集群上的每一个桶
bucket: ""

# 外部已停写停删源集群后可设为 true，也可保持 false 并在执行时显式传 --source-frozen
source_frozen: false

# 本地持久化路径：每次独立迁移任务请使用专属目录，严禁跨集群复用旧库
db_path: "./jobs/cutover-202611/migration.db"
conflict_log: "./jobs/cutover-202611/conflict.log"

# 临时落盘目录与并发预算：
# 小对象及大对象的每个分片均先落盘再上传；若 /tmp 挂载为内存盘（tmpfs），请务必指向真实数据盘
spool_dir: "./jobs/cutover-202611/spool"          # 留空默认使用 db_path 所在目录
spool_max_bytes: 1073741824                       # 并发临时文件总预算，默认 1 GiB（1073741824 字节）

# 并发与分片控制
workers: 16                                       # 同时迁移或校验的对象数（1~1024，填 0 或省略取默认 16）
multipart_threshold: 52428800                     # 对象大小 >= 该值启用分片上传，默认 50 MiB
multipart_part_size: 16777216                     # 单个分片大小，默认 16 MiB（须在 5 MiB ~ 5 GiB 之间）
multipart_concurrency: 4                          # 单个大对象内部并发上传的分片数（1~64，默认 4）

# 源端读取合计带宽上限：0 或省略表示不限速；支持 20M（十进制）或 20MiB（1024 进制）
rate_limit: 0

# 列举分页、等待 HTTP 响应头超时与单次请求重试上限
list_max_keys: 100                                # ListObjectsV2 每页最大条数（1~1000，0 或省略取默认 100）
response_header_timeout: "60s"                    # 等待 HTTP 响应头超时（0 或省略取默认 60s，上限 1h）
max_attempts: 5                                   # 单次 S3 请求最大尝试次数（1~100，0 或省略取默认 5）
```

### 2. 参数覆盖优先级

同一项配置同时出现在多处时，按从高到低的顺序生效：

**命令行参数（CLI） > 环境变量（Env） > YAML 配置文件 > 内置默认值**

示例：YAML 中写了 `workers: 8`，环境变量导出 `WORKERS=32`，命令行传入 `--workers 4`，最终生效值为 **`4`**。

### 3. 易踩坑点：数值 `0` 在不同位置的含义

为了防止线上手误敲错参数引发静默异常，`0` 在 YAML 配置文件与命令行/环境变量中的语义经过严格区分：

| 配置字段 | YAML 中省略或写 `0` | 环境变量写 `0` | 命令行参数写 `0` |
| :--- | :--- | :--- | :--- |
| `workers` | 取默认值 `16` | **启动报错**（须为 `>= 1` 的纯整数） | **启动报错**（`--workers 0` 非法） |
| `multipart_concurrency` | 取默认值 `4` | **启动报错**（须为 `>= 1` 的纯整数） | **启动报错** |
| `rate_limit` | **不限速** | **不限速**（可覆盖 YAML 中的限速） | **不限速**（`--rate-limit 0`） |
| `list_max_keys` | 取默认值 `100` | **启动报错**（须在 `1~1000` 之间） | **启动报错** |
| `response_header_timeout` | 取默认值 `60s` | **启动报错**（须 `> 0` 且 `<= 1h`） | **启动报错** |
| `max_attempts` | 取默认值 `5` | **启动报错**（须在 `1~100` 之间） | **启动报错** |
| `multipart_threshold` | 取默认值 `50 MiB` | 无对应环境变量 | 无对应命令行参数 |
| `multipart_part_size` | 取默认值 `16 MiB` | 无对应环境变量 | 无对应命令行参数 |
| `spool_max_bytes` | 取默认值 `1 GiB` | 无对应环境变量 | 无对应命令行参数 |

### 4. 环境变量速查表

生产环境中若不便将 AK/SK 明文写入磁盘，可在 `config.yaml` 中将密钥留空，通过环境变量注入：

| 环境变量 | 覆盖目标与说明 |
| :--- | :--- |
| `OLD_ENDPOINT` / `OLD_AK` / `OLD_SK` / `OLD_REGION` / `OLD_SESSION_TOKEN` | 源集群地址、长期/临时凭据与区域 |
| `NEW_ENDPOINT` / `NEW_AK` / `NEW_SK` / `NEW_REGION` / `NEW_SESSION_TOKEN` | 目标集群地址、长期/临时凭据与区域 |
| `REGION` | 当源或目标未单独配置区域时的统一兜底值 |
| `BUCKET` | 覆盖 `bucket`（命令行显式传 `--bucket ""` 仍可强制切回全桶模式） |
| `DB_PATH` / `CONFLICT_LOG` / `SPOOL_DIR` | 覆盖本地数据库、冲突日志与临时落盘目录 |
| `WORKERS` / `MULTIPART_CONCURRENCY` | 覆盖并发数（仅接受 `>= 1` 的纯整数，不可带单位） |
| `RATE_LIMIT` | 覆盖源端读取带宽上限（如 `20M`、`50MiB`、`0`） |
| `LIST_MAX_KEYS` | 覆盖 `ListObjectsV2` 每页条数上限（`1~1000`，默认 `100`） |
| `RESPONSE_HEADER_TIMEOUT` | 覆盖等待 HTTP 响应头超时（如 `60s`、`5m`，上限 `1h`） |
| `MAX_ATTEMPTS`（或 `AWS_MAX_ATTEMPTS`） | 覆盖单次 S3 请求最大尝试次数（`1~100`，默认 `5`） |
| `AWS_CA_BUNDLE` | 自建 HTTPS S3 集群的自定义 PEM 根证书路径 |
| `SOURCE_FROZEN` | 填写 `true` 或 `false`，等同于 `source_frozen` |

---

## 六、子命令全解与典型作业流

### 1. 子命令一览

| 命令 | 核心作用 | 是否写目标端 | 并发与限速特性 |
| :--- | :--- | :--- | :--- |
| `migration list` | 只读列出源集群全部桶名及创建时间（UTC） | 否 | 单次请求，仅需源端配置 |
| `migration scan` | 遍历源端 `ListObjectsV2`，将对象清单写入本地 SQLite | 否 | **单线程分页**（受 S3 分页令牌机制决定，不受 `--workers` 和 `--rate-limit` 影响） |
| `migration run` | **主力推荐**：按桶依次执行 `scan` + `migrate` | 是（绝不覆盖） | 扫描阶段单线程；复制阶段受 `workers`、`multipart_concurrency`、`rate_limit` 控制 |
| `migration migrate` | 基于**已完成扫描**的本地清单，处理 `pending` 与 `failed` 行 | 是（绝不覆盖） | 受 `workers`、`multipart_concurrency`、`rate_limit` 控制 |
| `migration status` | 读取本地 SQLite 打印每桶状态计数（支持与迁移进程并行执行） | 否（不连 S3） | 纯本地只读 |
| `migration diff` | 遍历源桶并完整读取双端对象正文，逐个核验大小、SHA-256 与保留元数据 | 否 | `workers` 控制并发校验数；**不受 `rate_limit` 限制** |

### 2. 全局参数与专属参数

- **全局通用参数**：
  - `-c, --config <文件路径>`：指定 YAML 配置文件（默认 `config.yaml`）。
  - `--bucket <桶名>`：仅处理指定桶；传 `--bucket ""` 强制指定全部源桶。
  - `--workers <整数>`：覆盖 `workers`（须 `>= 1`）。
  - `--multipart-concurrency <整数>`：覆盖单个大对象的分片并发（须 `>= 1`）。
  - `--rate-limit <速率>`：覆盖 `run` / `migrate` 的源端读取总带宽上限（`0` 为不限速）。
  - `--list-max-keys <整数>`：覆盖 `ListObjectsV2` 每页最大对象数（`1~1000`，默认 `100`）。
  - `--response-header-timeout <时长>`：覆盖等待 HTTP 响应头超时（如 `60s`、`5m`，上限 `1h`）。
  - `--max-attempts <整数>`：覆盖每次 S3 请求最大尝试次数（`1~100`，默认 `5`）。
  - `--source-frozen`：确认已在外部冻结源端写入和删除。
- **`run` / `migrate` 专属参数**：
  - `--strict`：严格门禁模式。跑完后只要状态库中仍有任何 `pending`、`failed`、`conflict` 或 `skipped` 记录（含历史遗留记录），即返回非零退出码。
- **`diff` 专属参数**：
  - `--extra`：额外扫描并报告仅存在于目标集群的对象键（默认仅做展示，不单独触发失败退出）。
  - `--strict`：将目标端多出的桶或对象也视为不一致并返回失败退出码（会自动开启 `--extra` 检查）。
  - `--issues-jsonl <新文件路径>`：将全量差异明细按 JSON Lines 格式流式写入新文件（每行含 `bucket`、`key`、`kind`、`detail`；为保护审计现场，若文件已存在则报错拒绝覆盖）。

### 3. 四种典型实战作业模式

#### 模式一：常规单桶一键割接
```bash
migration run  -c config.yaml --source-frozen --bucket orders-2026 --workers 16 --rate-limit 50M
migration diff -c config.yaml --bucket orders-2026 --workers 32
```

#### 模式二：千万级对象两阶段搬迁（先盘点规模，后择机复制）
```bash
# 第一步：提前扫描落库，摸清对象总数
migration scan -c config.yaml --bucket lake-raw

# 第二步：查看本地统计（TOTAL / PENDING）评估窗口时长
migration status -c config.yaml --bucket lake-raw

# 第三步：进入停写窗口后直接按清单搬运
migration migrate -c config.yaml --source-frozen --bucket lake-raw --workers 32 --rate-limit 120M
```

#### 模式三：自动化脚本 / CI 严格验收流水线
```bash
migration run  -c config.yaml --source-frozen --strict
migration diff -c config.yaml --strict --issues-jsonl ./audit/diff-report.jsonl
```

#### 模式四：停写前试跑摸底 + 停写后补齐差量
虽然本工具不是实时同步守护进程，但在大体量割接中可分两轮执行以缩短停机窗口：
1. 在确认不会产生破坏性删除的前提下先跑第一轮，搬走绝大部分冷历史对象；
2. 正式切入停写停删窗口后，再次执行 `migration run -c config.yaml --source-frozen`——完整重扫会自动将新增或变更的对象置回 `pending`，已一致的 `done` 对象无需重传；
3. 最后执行 `migration diff -c config.yaml` 完成终验。

---

## 七、性能调优、带宽限速与磁盘规划

### 1. 并发模型与调优参考

打向单个存储集群的峰值并发 HTTP 请求数约为 **`workers × multipart_concurrency`**（系统内置安全上限：`workers <= 1024`，`multipart_concurrency <= 64`，且乘积 `<= 4096`）。HTTP 客户端底层采用 HTTP/1.1 连接池，默认等待响应头超时为 60 秒（`response_header_timeout`），单次读写阻塞超时为 `max(90s, response_header_timeout)`（限速等待期间不计入阻塞超时），单次请求默认最多尝试 5 次（`max_attempts`），且 `ListObjectsV2` 显式限制每页条数（`list_max_keys`，默认 `100`）。

| 业务对象分布 / 现场表现 | 调参建议 |
| :--- | :--- |
| **海量小对象（几 KB ~ 数 MB），网络与磁盘充裕** | 调高 `workers`（`32 ~ 64`），`multipart_concurrency` 保持 `4` |
| **大小对象混合（常规综合桶）** | `workers: 16 ~ 32`，`multipart_concurrency: 4 ~ 8` |
| **少量超大对象（数 GB ~ TB 级镜像或归档包）** | 调低 `workers`（`2 ~ 8`），调高 `multipart_concurrency`（`8 ~ 16`） |
| **网关（HAProxy / Nginx）偶发 503 或连接超时** | 先降 `workers`；若慢在大文件再降 `multipart_concurrency`，确保乘积留足反代 `maxconn` 余量 |
| **排查个别报错对象** | 临时加 `--workers 1` 串行执行，便于对照日志排障 |

> [!NOTE]
> `multipart_part_size` 允许范围为 `5 MiB ~ 5 GiB`（默认 `16 MiB`）。当单个超大对象的总片数即将超过 S3 协议规定的 `10,000` 片上限时，工具会自动按需调大该对象的分片尺寸，无需人工手算。

### 2. 带宽限速换算与真实网卡流量估算

`rate_limit` 支持大小写不敏感的单位后缀（末尾可带 `/s`，支持小数如 `1.5G`），**请务必注意十进制 `MB` 与二进制 `MiB` 的区别**：

| 配置写法示例 | 换算公式 | 实际每秒字节数（B/s） |
| :--- | :--- | :--- |
| `20M` / `20MB` / `20MB/s` | `20 × 1000 × 1000` | `20,000,000` |
| `20Mi` / `20MiB` / `20MiB/s` | `20 × 1024 × 1024` | `20,971,520` |
| `500K` / `500KiB` | `500 × 1000` / `500 × 1024` | `500,000` / `512,000` |
| `1G` / `1GiB` | `1000³` / `1024³` | `1,000,000,000` / `1,073,741,824` |
| `0` 或省略 | — | **不限速** |

**流量放大与网卡带宽预留**：
- **普通小对象（`< 50 MiB`）**：读源端 1 次（受 `rate_limit` 限制）→ 写目标端 1 次 → 读回目标端校验 1 次。
- **分片大对象（`>= 50 MiB`）**：分片读源端 1 次 + 提交前顺序重读源端计算全文摘要 1 次（**合计读源端约 2 次，均计入 `rate_limit` 额度**）→ 写目标端 1 次 → 读回目标端校验 1 次。
- 向目标端上传、目标端回读校验，以及 `migration diff` 的双端全文读取**均不受 `rate_limit` 限制**。若迁移节点使用单网卡同时收发源端与目标端流量，建议按可用总带宽的 30%~40% 设置 `rate_limit`。

### 3. 临时落盘空间测算（`spool_dir` 与 `spool_max_bytes`）

小对象全文与大对象的单个分片都会先写入 `spool_dir` 下的临时文件（校验完长度与哈希后再上传，传毕立即删除）：
- `spool_max_bytes`（默认 `1 GiB`）控制单次任务并发申请的临时空间上限（每个临时文件额外多预留 1 字节用于越界检测）。
- 若单个小对象（`< multipart_threshold`）或单个分片（`multipart_part_size`）体积大于 `spool_max_bytes`，任务会直接报错拒绝；调大 `multipart_threshold` 或 `multipart_part_size` 时，请同步增大 `spool_max_bytes`。
- 进程被 `SIGKILL` 强杀或主机断电残留的临时文件不在内存计数器统计范围内，请为 `spool_dir` 挂载独立且充裕的数据盘，并在确认无任务运行后定期清理残留文件。

---

## 八、断点续传、状态流转与冲突排查

### 1. 信号中断与恢复行为

- **首次收到 `SIGINT`（`Ctrl+C`）或 `SIGTERM`**：进入优雅退出流程——停止领取新对象，取消在途请求，主动调用 `AbortMultipartUpload` 清理未提交的分片上传，已落库的 `done` 状态完整保留，最终以退出码 `1` 结束。
- **再次收到 `SIGINT` 或 `SIGTERM`**：立即强制退出，退出码为 `130`。建议在目标集群配置一条“自动清理未完成分片上传”的桶生命周期策略，兜底处理强杀或断电遗留的分片碎片。
- **恢复续跑**：排障后直接执行 `migration migrate -c config.yaml --source-frozen`（或再次执行 `migration run`），工具会自动跳过 `done`、`conflict`、`skipped` 对象，仅以对象粒度重试 `pending` 与 `failed` 记录。

### 2. 对象状态机流转说明

```mermaid
stateDiagram-v2
    [*] --> pending: scan 发现新对象或源端对象发生变更
    pending --> done: 上传并回读校验一致 / 目标端已有完全一致对象
    pending --> conflict: 目标端已有同名对象但大小、SHA-256 或元数据不一致
    pending --> skipped: GET 明确确认源端返回 404 NoSuchKey
    pending --> failed: 网络超时、中途取消、源端并发改动或校验失败
    failed --> done: migrate 重试成功
    failed --> conflict: migrate 重试时发现目标端存在不同内容
    failed --> pending: 重新执行 scan 刷新清单
    skipped --> pending: 重新执行 scan 时该对象再次出现在源端
```

| 状态 | 详细判定规则 |
| :--- | :--- |
| `pending` | 已登记入本地 SQLite 清单，尚未开始复制。 |
| `done` | 新上传对象已通过目标端全文 SHA-256 及元数据回读校验；或者目标端原本已存在同名同大小对象，且双端全文 SHA-256 与保留元数据完全一致。 |
| `conflict` | 目标端已存在同名对象（含并发条件写拦截触发的二次核验），但大小、正文 SHA-256 或保留元数据任一不一致。**目标对象原样保留绝不覆盖**，详情追加至冲突日志。 |
| `skipped` | 仅当源端 `GET` 请求完整结束并明确返回 `404 NoSuchKey` 时才记为 `skipped`。被取消、超时或分片中止附带的 `NoSuchUpload` 均会安全记为 `failed` 供后续重试，绝不误判为源对象删除。 |
| `failed` | 传输异常、读写超时、扫描后源对象 ETag 发生漂移或摘要核对不通过，具体报错保存在 SQLite `objects.last_error` 列中。 |

### 3. 状态库文件组成与冲突日志格式

- **单桶模式 vs 全桶模式文件命名**：
  - 指定单桶时：直接使用配置的 `db_path`（如 `migration.db`）和 `conflict_log`（如 `conflict.log`）。
  - 全桶模式（`bucket: ""`）时：保留配置的基础文件名前缀并按桶派生，如配置 `./state/job1.db` 会自动生成 `./state/job1-photos.db`、`./state/job1-docs.db` 等。
- **运行期关联文件保护**：
  每个状态库在初始化时都会永久绑定**桶名 + 规范化源地址 + 规范化目标地址**，并通过独立的 `.lock` 锁文件保证单进程独占写入（只读命令 `status` 不受阻塞）。任务运行期间，请保持同目录下的 `.db`、`.db-wal`、`.db-shm` 和 `.db.lock` 文件完整，切勿手动删除或拷贝正在写入的数据库文件。
- **`conflict.log` 记录格式**：
  每条冲突占一行以 Tab（`\t`）分隔的文本，时间戳统一采用 RFC3339 UTC 格式（若对象键含特殊字符或控制字符会自动按 Go 字符串字面量转义）：
  ```text
  <对象键名>	<源端 LastModified>	<目标端 LastModified>
  ```

---

## 九、退出码与常见故障排查（FAQ）

### 1. 退出码定义

| 退出码 | 含义说明 |
| :--- | :--- |
| `0` | 命令正常执行完毕（注意：未开启 `--strict` 时，即使存在 `conflict` 或 `skipped` 记录也会返回 `0`） |
| `1` | 配置/参数非法、未声明 `--source-frozen`、未完成完整扫描、存在 `failed` 对象、`status` 未找到状态库、`diff` 检出差异或读取报错、开启 `--strict` 未全部通过，或收到首次中断信号取消 |
| `130` | 连续收到两次 `SIGINT` / `SIGTERM` 信号强制终止进程 |

### 2. 常见报错与处理速查

| 现象 / 报错信息 | 根因与解决办法 |
| :--- | :--- |
| `migration requires frozen source writes and deletes...` | 未确认源端已冻结。请先在业务侧/存储侧停止源集群写入与删除，再传 `--source-frozen` 或设 `source_frozen: true`。 |
| `migration requires an existing completed scan; run scan or run first` | 直接运行了 `migrate`，但状态库不存在或上一轮 `scan` 中途中断导致完成凭证失效。先跑完一次 `scan`，或直接运行 `run`。 |
| `no state DBs found; run scan first` | 在尚未执行 `scan` / `run` 前运行了 `status`，或 `-c` 指向的 `db_path` 路径不一致。先扫描建库并核对配置文件路径。 |
| `state DB ... is in use by another writer` | 同一状态库已有另一个 `migration` 写进程在运行。排查后台进程，确保每个状态库只由单个写进程操作。 |
| `state ... bound to "...", expected "..."` 或端点绑定冲突 | 复用了绑定到其它桶或其它集群地址的旧状态库（或旧版无身份绑定的非空状态库）。请为新任务更换全新的状态目录。 |
| `workers must be >= 1` / `env WORKERS="..." is not an integer` | 命令行或环境变量将并发设为了 `0`/负数，或误把带宽单位写到了 `WORKERS=20M`。带宽限速请写在 `--rate-limit 20M` 或 `RATE_LIMIT=20M`。 |
| `concurrency exceeds resource limits` | 并发参数超出安全上限：需同时满足 `workers <= 1024`、`multipart_concurrency <= 64` 且 `workers × multipart_concurrency <= 4096`。 |
| `multipart_part_size must be >= 5242880 (5 MiB)` | S3 协议要求除最后一片外每片不得小于 `5 MiB`（`5242880` 字节）。请改为默认值 `16777216`（16 MiB）或以上。 |
| 报错提示超过 `spool_max_bytes` 预算 | 单个未分片对象或单个分片大于 `spool_max_bytes`（默认 1 GiB）。请调大 `spool_max_bytes`，或减小 `multipart_part_size` / `multipart_threshold`。 |
| 调大 `--workers` 后 `scan` 阶段依然没有变快 | 正常现象。S3 `ListObjectsV2` 分页列举必须串行等待上一页返回的 `ContinuationToken`，`--workers` 从复制与 `diff` 阶段开始生效。 |
| `ListObjectsV2 ... net/http: timeout awaiting response headers` | 源端在机械盘海量小文件/深层目录或反代下，单页列举耗时超过了等待响应头超时。可进一步调小分页（如 `--list-max-keys 20` 或 `50`）、调大 `--response-header-timeout 5m` 与 `--max-attempts 10`，并尽量将 `old.endpoint` 直连健康的源存储节点。 |
| 设置了 `--rate-limit` 但执行 `diff` 时带宽跑满 | 正常现象。`rate_limit` 只限制 `run` / `migrate` 对源端正文的读取；`diff` 会并发全速读取双端完整正文校验 SHA-256，请安排在低峰窗口执行。 |
| `create diff JSONL: ... file exists` | `--issues-jsonl` 为避免覆盖已有审计证据，要求目标文件必须不存在。请更换一个新的 `.jsonl` 文件路径。 |
