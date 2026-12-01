# RustFS Migration User Manual

**English** | [Français](MANUAL_FR.md) | [Italiano](MANUAL_IT.md) | [Deutsch](MANUAL_DE.md) | [Español](MANUAL_ES.md) | [简体中文](MANUAL_ZH.md) | [日本語](MANUAL_JA.md) | [한국어](MANUAL_KO.md)

← Back to [README](../README.md)

`migration` is a safe, one-way offline and cutover migration tool for S3-compatible object storage clusters (such as RustFS and MinIO). It copies current objects from a source cluster (`old`) to a destination cluster (`new`) without ever overwriting or deleting existing data.

Its design centers on four operational guarantees:

- **Never overwrites**: Every object commit to the destination sends an atomic `If-None-Match: *` header (`PutObject` and `CompleteMultipartUpload`). When a key already exists on the destination, the tool reads both object bodies to compare full SHA-256 digests and preserved metadata—identical objects are marked `done`, while differing objects are recorded in `conflict.log` and left untouched.
- **Never deletes**: The tool never issues `DeleteObject` or `CopyObject`. If a multipart upload fails mid-flight, only that incomplete upload session is aborted (`AbortMultipartUpload`).
- **Crash-safe resumability**: Every bucket's inventory and object states are persisted in a local SQLite database (WAL mode with an exclusive writer lock), allowing clean interruption and object-level resumption.
- **End-to-end integrity verification**: Every newly uploaded object is read back from the destination to verify exact length, full-body SHA-256, and preserved metadata—never relying on cross-cluster ETags as proof of equality.

```mermaid
flowchart LR
    freeze["1. Freeze source writes & deletes"] --> list["2. migration list connectivity check"]
    list --> run["3. migration run scan & copy"]
    run --> status["4. migration status check progress"]
    status --> diff["5. migration diff full SHA-256 audit"]
    diff --> cutover["6. Review conflicts/skips & decommission old cluster"]
```

---

## 1. Use Cases & Migration Scope

### Typical Use Cases

- **Cluster cutover backfill**: Production writes have already switched to a new cluster (or are paused for a maintenance window), and historical data from the legacy cluster must be backfilled safely.
- **One-way cross-cluster archival copy**: Replicating specific buckets or an entire storage instance during a quiescent freeze window with verifiable content parity.

### In Scope vs. Out of Scope

| Category | Migrated / Supported | Not Migrated (Plan Separately) |
| :--- | :--- | :--- |
| **Object Data** | Current version object payload (including 0-byte objects and multi-gigabyte multipart objects) | Version history (Versioning), delete markers |
| **Headers & Metadata** | `Content-Type` (defaults to `application/octet-stream` when omitted), `Cache-Control`, `Content-Disposition`, `Content-Encoding`, `Content-Language`, `Expires`, custom `x-amz-meta-*` user metadata | Object tags (Tagging), object ACLs, storage class |
| **Bucket & Security Config** | Automatic bucket creation (`CreateBucket`) when missing on target; respects target default server-side encryption | Bucket policies, lifecycle rules, CORS, Object Lock / retention / legal hold, source SSE parameters |
| **Sync Semantics** | One-shot frozen-window migration, resumable retries, re-scan backfill | Real-time continuous replication, active-active bidirectional sync, cross-cluster delete propagation |

---

## 2. Prerequisites & Safety Red Lines

> [!IMPORTANT]
> `--source-frozen` (and `source_frozen: true` / `SOURCE_FROZEN=true`) is strictly an **operator confirmation**. It does not modify bucket policies or block incoming client writes on S3. Always enforce the freeze externally at the application or gateway layer before running.

Confirm all four prerequisites before touching production buckets:

1. **Freeze all source writes and deletes end-to-end**
   From the start of `scan` / `run` until final `diff` verification and traffic cutover complete, no writes, overwrites, application deletes, or lifecycle expiration deletes may mutate the source buckets.
2. **Pause or tombstone-coordinate destination deletes of legacy keys**
   If live traffic is already hitting the destination cluster, do not directly delete keys that still exist in the source inventory while migration is in progress—otherwise a resume or re-scan could copy the legacy object back. Use application-level tombstones if deletions cannot wait.
3. **Verify atomic conditional-write support on your target server version**
   The destination cluster must genuinely enforce atomic `If-None-Match: *` on both `PutObject` and `CompleteMultipartUpload`. A client cannot compensate for a server that silently ignores conditional headers.
4. **Provision least-privilege IAM credentials**

### Recommended Source (`old`) Read-Only Policy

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

### Recommended Destination (`new`) Read/Write Policy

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
> When migrating a single bucket (e.g., `bucket: "photos"`), scope the policy resources to `arn:aws:s3:::photos` and `arn:aws:s3:::photos/*` and drop `s3:ListAllMyBuckets`. If the target bucket is pre-created, `s3:CreateBucket` can be omitted as well.

---

## 3. Installation & Deployment

Download official release artifacts from [GitHub Releases](https://github.com/rustfs/migration/releases) and verify the accompanying `.sha256` or `SHA256SUMS` file before installation.

### Debian / Ubuntu (`.deb`)

```bash
# amd64 (use rustfs-migration_0.3.0_arm64.deb on ARM64 hosts)
sha256sum -c rustfs-migration_0.3.0_amd64.deb.sha256
sudo dpkg -i rustfs-migration_0.3.0_amd64.deb

migration --version
```

### RHEL / Rocky / AlmaLinux / CentOS (`.rpm`)

```bash
# x86_64 (use rustfs-migration-0.3.0-1.aarch64.rpm on ARM64 hosts)
sha256sum -c rustfs-migration-0.3.0-1.x86_64.rpm.sha256
sudo rpm -Uvh rustfs-migration-0.3.0-1.x86_64.rpm

migration --version
```

Installed paths for `.deb` and `.rpm` packages:
- Binary: `/usr/bin/migration`
- Sample configuration: `/etc/rustfs-migration/config.example.yaml`
- Documentation & license: `/usr/share/doc/rustfs-migration/`

### Linux Standalone Binary / `.tar.gz` Archive

```bash
sha256sum -c migration-linux-amd64.tar.gz.sha256
tar -xzf migration-linux-amd64.tar.gz
./migration --version
```

### Windows (`amd64`)

Verify and extract `migration-windows-amd64.zip` (or run `migration-windows-amd64.exe` directly) in PowerShell:

```powershell
.\migration.exe --version
```

### Build from Source

Requires Go 1.26 or later (uses a pure-Go SQLite engine; CGO is not needed):

```bash
git clone https://github.com/rustfs/migration.git
cd migration
CGO_ENABLED=0 go build -trimpath -o bin/migration .
```

---

## 4. Five-Minute Quick Start

A complete end-to-end production cutover workflow:

```bash
# 1. Create a dedicated job directory, copy the template, and lock down permissions
mkdir -p ./jobs/cutover-202611/spool
cp /etc/rustfs-migration/config.example.yaml ./jobs/cutover-202611/config.yaml
chmod 600 ./jobs/cutover-202611/config.yaml

# 2. Edit ./jobs/cutover-202611/config.yaml with your source/target endpoints and keys

# 3. Verify connectivity by listing source buckets (read-only)
migration list -c ./jobs/cutover-202611/config.yaml

# 4. Freeze source writes/deletes externally, then scan and copy at 30 MB/s source read cap
migration run -c ./jobs/cutover-202611/config.yaml --source-frozen --workers 16 --rate-limit 30M

# 5. Check local progress counters (offline, zero S3 traffic)
migration status -c ./jobs/cutover-202611/config.yaml

# 6. Keep both clusters quiescent and run full-body SHA-256 + metadata verification
migration diff -c ./jobs/cutover-202611/config.yaml --workers 32
```

> [!WARNING]
> **Never decommission the source cluster simply because `migration run` returned exit code `0`.**
> Before cutover, confirm `FAILED=0` and `PENDING=0` in `migration status`, audit every `CONFLICT` and `SKIPPED` entry against application expectations, and verify that `migration diff` exits `0` during a stable window.

---

## 5. Configuration & Parameters Reference

### Full Annotated `config.yaml`

Configuration files must contain exactly one YAML document, and **unknown field names are rejected immediately** (preventing a typo like `buckets:` from silently expanding a single-bucket job into an all-bucket migration). Always use `https://` across untrusted networks.

```yaml
old:                                              # Source cluster (read-only, path-style addressing)
  endpoint: "http://10.0.1.10:9000"               # Plain http(s)://host:port; no credentials, ?query, or #fragment
  access_key: "OLD_ACCESS_KEY"
  secret_key: "OLD_SECRET_KEY"
  region: "us-east-1"                             # Defaults to us-east-1
  session_token: ""                               # Optional STS session token

new:                                              # Target cluster (read/write; must differ from old.endpoint)
  endpoint: "http://10.0.2.20:9000"
  access_key: "NEW_ACCESS_KEY"
  secret_key: "NEW_SECRET_KEY"
  region: "us-east-1"
  session_token: ""

# Scope: set a bucket name for single-bucket mode, or "" to migrate every source bucket
bucket: ""

# Set true only after freezing source writes/deletes externally (or pass --source-frozen)
source_frozen: false

# Dedicated state paths per migration job — never share state files across different clusters
db_path: "./jobs/cutover-202611/migration.db"
conflict_log: "./jobs/cutover-202611/conflict.log"

# Temporary spool directory and reservation budget:
# Small objects and individual multipart parts spool to disk before upload.
# If /tmp is tmpfs (RAM-backed), point spool_dir to a real data volume.
spool_dir: "./jobs/cutover-202611/spool"          # Defaults to the directory of db_path
spool_max_bytes: 1073741824                       # Concurrent temp-file budget (default: 1 GiB)

# Concurrency & multipart tuning
workers: 16                                       # Concurrent objects (1..1024; 0 or omitted = 16)
multipart_threshold: 52428800                     # Objects >= this size use multipart upload (default: 50 MiB)
multipart_part_size: 16777216                     # Part size (default: 16 MiB; allowed: 5 MiB..5 GiB)
multipart_concurrency: 4                          # Parallel parts per large object (1..64; default: 4)

# Aggregate source-read bandwidth cap: 0 or omitted = unlimited; supports 20M (decimal) or 20MiB (binary)
rate_limit: 0

# Listing pagination, HTTP response-header timeout, and per-request S3 attempt budget
list_max_keys: 100                                # ListObjectsV2 page size (1..1000; 0 or omitted = 100)
response_header_timeout: "60s"                    # HTTP response-header timeout (0 or omitted = 60s; max 1h)
max_attempts: 5                                   # Max S3 attempts per request (1..100; 0 or omitted = 5)
```

### Precedence Order

When the same option is configured in multiple places, precedence flows from highest to lowest:

**CLI flags > Environment variables > YAML file > Built-in defaults**

For example, if YAML has `workers: 8`, the environment sets `WORKERS=32`, and the command passes `--workers 4`, the effective value is **`4`**.

### Semantics of `0` Across Layers

To guard against accidental typos in automation scripts, `0` behaves differently depending on where it appears:

| Setting | Omitted or `0` in YAML | `0` in Environment | `0` on CLI |
| :--- | :--- | :--- | :--- |
| `workers` | Default (`16`) | **Error** (must be integer `>= 1`) | **Error** (`--workers 0` rejected) |
| `multipart_concurrency` | Default (`4`) | **Error** (must be integer `>= 1`) | **Error** |
| `rate_limit` | **Unlimited** | **Unlimited** (overrides YAML cap) | **Unlimited** (`--rate-limit 0`) |
| `list_max_keys` | Default (`100`) | **Error** (must be `1..1000`) | **Error** |
| `response_header_timeout` | Default (`60s`) | **Error** (must be `> 0` and `<= 1h`) | **Error** |
| `max_attempts` | Default (`5`) | **Error** (must be `1..100`) | **Error** |
| `multipart_threshold` | Default (`50 MiB`) | No env var | No CLI flag |
| `multipart_part_size` | Default (`16 MiB`) | No env var | No CLI flag |
| `spool_max_bytes` | Default (`1 GiB`) | No env var | No CLI flag |

### Environment Variables Reference

Leave secrets empty in `config.yaml` and inject them via environment variables when disk-stored credentials are undesirable:

| Environment Variable | Overrides |
| :--- | :--- |
| `OLD_ENDPOINT`, `OLD_AK`, `OLD_SK`, `OLD_REGION`, `OLD_SESSION_TOKEN` | Source endpoint, credentials, region, and STS token |
| `NEW_ENDPOINT`, `NEW_AK`, `NEW_SK`, `NEW_REGION`, `NEW_SESSION_TOKEN` | Destination endpoint, credentials, region, and STS token |
| `REGION` | Fallback region for whichever endpoint has no region set |
| `BUCKET` | `bucket` (explicit CLI `--bucket ""` still switches back to all buckets) |
| `DB_PATH`, `CONFLICT_LOG`, `SPOOL_DIR` | Local state database, conflict log, and spool paths |
| `WORKERS`, `MULTIPART_CONCURRENCY` | Concurrency integers (`>= 1`, plain digits without units) |
| `RATE_LIMIT` | Aggregate source-read cap (e.g., `20M`, `50MiB`, `0`) |
| `LIST_MAX_KEYS` | `ListObjectsV2` page size (`1..1000`, default `100`) |
| `RESPONSE_HEADER_TIMEOUT` | HTTP response-header timeout (e.g., `60s`, `5m`; max `1h`) |
| `MAX_ATTEMPTS` (or `AWS_MAX_ATTEMPTS`) | Per-request S3 attempt budget (`1..100`, default `5`) |
| `AWS_CA_BUNDLE` | Custom PEM Root CA bundle for self-hosted HTTPS S3 endpoints |
| `SOURCE_FROZEN` | `true` or `false`, equivalent to `source_frozen` |

---

## 6. Subcommands & Real-World Workflows

### Subcommand Summary

| Subcommand | Purpose | Writes Target | Concurrency & Throttling |
| :--- | :--- | :--- | :--- |
| `migration list` | List source buckets and UTC creation timestamps | No | Single API call; validates source only |
| `migration scan` | Walk `ListObjectsV2` and persist object inventory to SQLite | No | **Single-threaded** (S3 pagination tokens are sequential; ignores `--workers` and `--rate-limit`) |
| `migration run` | **Recommended**: run `scan` then `migrate` per bucket sequentially | Yes (never overwrites) | Scan is single-threaded; copy uses `workers`, `multipart_concurrency`, `rate_limit` |
| `migration migrate` | Process `pending` and `failed` rows from a **completed** scan | Yes (never overwrites) | Uses `workers`, `multipart_concurrency`, `rate_limit` |
| `migration status` | Print per-bucket counters from local SQLite (safe while migrating) | No (offline) | Local read-only |
| `migration diff` | List source, HEAD target, and verify full-body SHA-256 & metadata on both sides | No | Parallelized by `workers`; **not throttled by `rate_limit`** |

### Global & Command-Specific Flags

- **Global flags**:
  - `-c, --config <path>`: YAML configuration file (default `config.yaml`).
  - `--bucket <name>`: Override target bucket; pass `--bucket ""` to force all-bucket mode.
  - `--workers <int>`: Override concurrent object workers (`>= 1`).
  - `--multipart-concurrency <int>`: Override parallel parts per large object (`>= 1`).
  - `--rate-limit <rate>`: Override source-read aggregate cap for `run` / `migrate` (`0` = unlimited).
  - `--list-max-keys <int>`: Override `ListObjectsV2` page size (`1..1000`, default `100`).
  - `--response-header-timeout <duration>`: Override HTTP response-header timeout (e.g., `60s`, `5m`; max `1h`).
  - `--max-attempts <int>`: Override per-request S3 attempt budget (`1..100`, default `5`).
  - `--source-frozen`: Confirm source writes and deletes are frozen externally.
- **`run` / `migrate` flags**:
  - `--strict`: Automated gate mode. Exits non-zero if the state database still contains any `pending`, `failed`, `conflict`, or `skipped` objects (including results from earlier runs).
- **`diff` flags**:
  - `--extra`: Also report keys and buckets that exist only on the destination (informational; does not independently cause failure).
  - `--strict`: Treat destination-only buckets and keys as failures as well (automatically enables `--extra`).
  - `--issues-jsonl <new-path>`: Stream all discrepancies as JSON Lines (`bucket`, `key`, `kind`, `detail`) into a brand-new file; refuses to overwrite an existing file.

### Practical Operational Workflows

#### Workflow 1: Standard Single-Bucket Cutover
```bash
migration run  -c config.yaml --source-frozen --bucket orders-2026 --workers 16 --rate-limit 50M
migration diff -c config.yaml --bucket orders-2026 --workers 32
```

#### Workflow 2: Two-Phase Migration for Multi-Million-Object Buckets
Inventory first to measure object count and estimate transfer duration, then copy during the scheduled window:
```bash
migration scan    -c config.yaml --bucket lake-raw
migration status  -c config.yaml --bucket lake-raw
migration migrate -c config.yaml --source-frozen --bucket lake-raw --workers 32 --rate-limit 120M
```

#### Workflow 3: Strict CI / Automated Cutover Gate
```bash
migration run  -c config.yaml --source-frozen --strict
migration diff -c config.yaml --strict --issues-jsonl ./audit/diff-report.jsonl
```

#### Workflow 4: Pre-Warm Pass + Short Freeze-Window Final Pass
While `migration` is not a live replication daemon, large clusters often run a pre-warm pass before the maintenance window (provided destructive deletes are paused), then enter the full freeze window and re-run `migration run -c config.yaml --source-frozen` to pick up only newly added or modified keys without re-copying unchanged `done` objects, followed by final `migration diff`.

---

## 7. Performance Tuning, Throttling & Disk Planning

### Concurrency Model & Limits

Peak in-flight HTTP requests toward a single cluster are roughly **`workers × multipart_concurrency`** (hard caps: `workers <= 1024`, `multipart_concurrency <= 64`, and `workers × multipart_concurrency <= 4096`). The transport enforces HTTP/1.1 with connection pooling, a configurable 60-second default response-header timeout (`response_header_timeout`), a `max(90s, response_header_timeout)` blocked read/write timeout (rate-limiter sleep intervals between reads do not trip this timeout), and 5 default S3 attempts per request (`max_attempts`) with bounded `ListObjectsV2` pages (`list_max_keys`, default `100`).

| Workload / Symptom | Recommended Tuning |
| :--- | :--- |
| **Millions of small objects (KB to a few MB)** | Increase `workers` (`32–64`); keep `multipart_concurrency` at `4` |
| **Mixed object sizes** | `workers: 16–32`, `multipart_concurrency: 4–8` |
| **Few multi-GB / TB archives** | Lower `workers` (`2–8`), increase `multipart_concurrency` (`8–16`) |
| **Reverse proxy (HAProxy / Nginx) 503s or timeouts** | Reduce `workers` first; if large objects stall, lower `multipart_concurrency` to stay below proxy `maxconn` |
| **Isolating a problematic object** | Run temporarily with `--workers 1` for serialized logs |

> [!NOTE]
> `multipart_part_size` accepts values between `5 MiB` and `5 GiB` (default `16 MiB`). If an object would exceed the S3 maximum of `10,000` parts, the tool automatically raises the part size for that object as needed.

### Bandwidth Throttling & Read Amplification

Suffixes are case-insensitive, an optional `/s` is accepted, and decimals (e.g., `1.5G`) are supported. **Distinguish decimal `MB` from binary `MiB`**:

| Syntax | Formula | Bytes / Second |
| :--- | :--- | :--- |
| `20M`, `20MB`, `20MB/s` | `20 × 1000 × 1000` | `20,000,000` |
| `20Mi`, `20MiB`, `20MiB/s` | `20 × 1024 × 1024` | `20,971,520` |
| `500K` / `500KiB` | `500 × 1000` / `500 × 1024` | `500,000` / `512,000` |
| `1G` / `1GiB` | `1000³` / `1024³` | `1,000,000,000` / `1,073,741,824` |
| `0` or omitted | — | **Unlimited** |

**Actual traffic multiplier to plan for**:
- **Small objects (`< 50 MiB`)**: 1× source read (throttled) → 1× destination upload → 1× destination readback.
- **Multipart objects (`>= 50 MiB`)**: 1× ranged part reads + 1× sequential source digest pass before commit (**~2× source reads total, both throttled by `rate_limit`**) → 1× destination upload → 1× destination readback.
- Destination uploads, destination readbacks, and `migration diff` (which reads both full bodies) are **not** subject to `rate_limit`. If the migration host shares a single NIC for source and target traffic, set `rate_limit` to roughly 30–40% of total NIC capacity.

### Spool Disk Planning (`spool_dir` & `spool_max_bytes`)

Each in-flight small object and each active multipart part spools to a temporary file inside `spool_dir` and is removed immediately after transfer:
- `spool_max_bytes` (default `1 GiB`) caps concurrent temporary reservations within one migration run (reserving 1 extra byte per file for overrun detection).
- If any single unsplit object (`< multipart_threshold`) or single part (`multipart_part_size`) exceeds `spool_max_bytes`, that object will fail immediately—raise `spool_max_bytes` whenever you increase `multipart_threshold` or `multipart_part_size`.
- Temporary files orphaned by `SIGKILL` or power loss are outside the in-memory budget counter. Mount `spool_dir` on a dedicated disk with ample headroom and clean up stale files only after confirming no migration process is active.

---

## 8. Resumability, Object Lifecycle & Conflict Investigation

### Signal Handling & Recovery

- **First `SIGINT` (`Ctrl+C`) or `SIGTERM`**: Triggers graceful shutdown—stops scheduling new jobs, cancels in-flight requests, calls `AbortMultipartUpload` on active sessions, flushes completed SQLite commits, and exits with code `1`.
- **Second `SIGINT` or `SIGTERM`**: Terminates immediately with exit code `130`. Configure an S3 lifecycle rule on the destination cluster to expire incomplete multipart uploads after N days to guard against hard kills or power failures.
- **Resuming**: Run `migration migrate -c config.yaml --source-frozen` (or re-run `migration run`). Completed (`done`), `conflict`, and `skipped` rows are skipped; only `pending` and `failed` objects are retried at whole-object granularity.

### Object State Machine

```mermaid
stateDiagram-v2
    [*] --> pending: scan discovers new or changed source object
    pending --> done: Uploaded & SHA-256 verified / target already matches
    pending --> conflict: Target key exists with different size, SHA-256, or metadata
    pending --> skipped: Source GET conclusively returns 404 NoSuchKey
    pending --> failed: Timeout, cancellation, source mutation, or digest mismatch
    failed --> done: migrate retry succeeds
    failed --> conflict: migrate retry finds differing target object
    failed --> pending: Re-scan refreshes inventory
    skipped --> pending: Key reappears during subsequent scan
```

| State | Meaning |
| :--- | :--- |
| `pending` | Recorded in SQLite inventory and waiting to be copied. |
| `done` | Uploaded and verified via full destination SHA-256 + metadata readback, or pre-existing destination object verified identical on both sides. |
| `conflict` | Destination key already exists (including after an atomic `If-None-Match: *` race) and differs in size, SHA-256 digest, or preserved metadata. **Destination is left intact** and logged to `conflict.log`. |
| `skipped` | Assigned only when a complete source `GET` definitively returns `404 NoSuchKey`. Cancellations, timeouts, and `NoSuchUpload` aborts become `failed` so they retry safely. |
| `failed` | Network/timeout error, source ETag drift between scan and copy, or verification failure. Exact cause is stored in SQLite (`objects.last_error`). |

### State Files & `conflict.log` Format

- **Single-bucket vs. all-bucket naming**:
  - Single bucket: uses `db_path` (e.g., `migration.db`) and `conflict_log` (`conflict.log`) verbatim.
  - All buckets (`bucket: ""`): preserves the configured basename and appends the bucket name (e.g., `./state/job1.db` → `./state/job1-photos.db`, `./state/job1-logs.db`).
- **Identity binding & lock files**: Every database permanently binds its bucket name plus canonicalized source and destination endpoints, guarded by a dedicated `.lock` file against concurrent writers (read-only `status` may run alongside an active migration). Never delete `.db`, `.db-wal`, `.db-shm`, or `.db.lock` while a job is active.
- **`conflict.log` format**: Tab-delimited lines with RFC3339 UTC timestamps (object keys containing control characters, backslashes, or leading quotes are Go-quoted):
  ```text
  <object-key>	<source-LastModified>	<target-LastModified>
  ```

---

## 9. Exit Codes & Troubleshooting FAQ

### Exit Codes

| Code | Meaning |
| :--- | :--- |
| `0` | Command completed without transfer or verification failures (note: without `--strict`, `conflict` and `skipped` rows still return `0`) |
| `1` | Invalid config/flags, missing `--source-frozen`, incomplete scan, object copy failures, missing state DB on `status`, `diff` gaps/errors, `--strict` gate failure, or graceful signal cancellation |
| `130` | Forced immediate termination on a second `SIGINT` / `SIGTERM` |

### Common Errors & Resolutions

| Error / Symptom | Cause & Fix |
| :--- | :--- |
| `migration requires frozen source writes and deletes...` | Freeze was not acknowledged. Stop source writes/deletes externally, then pass `--source-frozen` or set `source_frozen: true`. |
| `migration requires an existing completed scan; run scan or run first` | `migrate` was invoked without a completed scan generation (missing DB or interrupted previous `scan`). Run `scan` to completion or use `run`. |
| `no state DBs found; run scan first` | `status` ran before any scan or against the wrong `db_path`. Verify `-c` and run `scan` first. |
| `state DB ... is in use by another writer` | Another `migration` process holds the exclusive writer lock on this DB. Ensure only one writer runs per state file. |
| `state ... bound to "...", expected "..."` or endpoint mismatch | Reusing a state DB bound to another bucket/cluster (or a legacy unbound DB with processed rows). Point the new job to a fresh state directory. |
| `workers must be >= 1` / `env WORKERS="..." is not an integer` | `WORKERS` / `--workers` was set to `0`, negative, or a bandwidth value like `20M`. Use `--rate-limit 20M` / `RATE_LIMIT=20M` for bandwidth. |
| `concurrency exceeds resource limits` | Exceeded hard safety limits (`workers <= 1024`, `multipart_concurrency <= 64`, product `<= 4096`). Lower one or both settings. |
| `multipart_part_size must be >= 5242880 (5 MiB)` | S3 rejects non-final parts smaller than 5 MiB. Use the default `16777216` (16 MiB) or higher. |
| Object fails on `spool_max_bytes` budget | A single unsplit object or part exceeds `spool_max_bytes` (default 1 GiB). Increase `spool_max_bytes` or reduce `multipart_part_size` / `multipart_threshold`. |
| Raising `--workers` does not speed up `scan` | Expected: `ListObjectsV2` pagination is inherently sequential. `--workers` accelerates copying and `diff`. |
| `ListObjectsV2 ... net/http: timeout awaiting response headers` | Deep listing over slow HDDs, millions of small keys/delete markers, or a proxy exceeded `response_header_timeout`. Lower `--list-max-keys` (e.g., `20`–`50`), raise `--response-header-timeout` (e.g., `5m`), raise `--max-attempts` (e.g., `10`), and connect directly to a healthy source storage node. |
| High bandwidth during `diff` despite `--rate-limit` | Expected: `rate_limit` throttles only source reads in `run` / `migrate`; `diff` reads both full bodies at full speed. Schedule `diff` during off-peak hours. |
| `create diff JSONL: ... file exists` | `--issues-jsonl` refuses to overwrite existing audit files. Specify a new output path. |
