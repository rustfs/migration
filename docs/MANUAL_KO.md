# RustFS Migration 사용자 매뉴얼

[English](MANUAL.md) | [Français](MANUAL_FR.md) | [Italiano](MANUAL_IT.md) | [Deutsch](MANUAL_DE.md) | [Español](MANUAL_ES.md) | [简体中文](MANUAL_ZH.md) | [日本語](MANUAL_JA.md) | **한국어**

← [README](../README_KO.md)로 돌아가기

`migration`은 RustFS, MinIO 등 S3 호환 객체 스토리지 클러스터를 위한 안전한 단방향 오프라인·컷오버(전환) 마이그레이션 도구입니다. 기존 데이터를 덮어쓰거나 삭제하지 않고 원본 클러스터(`old`)의 최신 객체를 대상 클러스터(`new`)로 복사합니다.

설계의 핵심은 네 가지 운영 안전 보장 원칙에 있습니다.

- **덮어쓰기 방지**: 대상 클러스터에 객체를 커밋할 때마다 `PutObject`와 `CompleteMultipartUpload` 모두에 원자적 `If-None-Match: *` 헤더를 전송합니다. 대상에 같은 키가 이미 존재하면 양쪽 객체 본문을 모두 읽어 전체 SHA-256 다이제스트와 보존 대상 메타데이터를 대조합니다. 완전히 일치하면 `done`으로 표시하고, 차이가 있으면 `conflict.log`에 기록한 뒤 대상 객체는 그대로 보존합니다.
- **삭제 방지**: `DeleteObject`나 `CopyObject`는 일절 호출하지 않습니다. 멀티파트 업로드가 도중에 실패하더라도 완료되지 않은 해당 업로드 세션만 중단(`AbortMultipartUpload`)합니다.
- **장애 복원력과 중단 후 재개**: 각 버킷의 객체 목록과 개별 객체 상태를 로컬 SQLite 데이터베이스(WAL 모드 및 단독 쓰기 잠금 적용)에 영구 저장하므로, 작업을 안전하게 중단하고 객체 단위로 재개할 수 있습니다.
- **종단 간 무결성 검증**: 클러스터 간 ETag를 동일성 근거로 신뢰하지 않습니다. 새로 업로드한 모든 객체를 대상 클러스터에서 다시 읽어 정확한 길이, 전체 본문 SHA-256, 보존 대상 메타데이터를 검증합니다.

```mermaid
flowchart LR
    freeze["1. 원본 쓰기·삭제 동결"] --> list["2. migration list 연결 점검"]
    list --> run["3. migration run 스캔 및 복사"]
    run --> status["4. migration status 진행 상태 확인"]
    status --> diff["5. migration diff 전체 SHA-256 검증"]
    diff --> cutover["6. 충돌·건너뜀 검토 후 원본 클러스터 폐기"]
```

---

## 1. 활용 사례 및 마이그레이션 범위

### 주요 활용 사례

- **클러스터 컷오버 백필(Backfill)**: 프로덕션 쓰기 트래픽을 이미 새 클러스터로 전환했거나 점검 시간 동안 쓰기를 중단한 상태에서, 기존 클러스터의 과거 데이터를 안전하게 채워 넣어야 할 때 사용합니다.
- **클러스터 간 단방향 아카이브 복사**: 쓰기·삭제가 멈춘 유휴 구간 동안 특정 버킷이나 전체 스토리지 인스턴스를 복제하고, 전체 본문 기준의 데이터 일치 여부를 검증해야 할 때 적합합니다.

### 마이그레이션 대상 및 제외 범위

| 구분 | 마이그레이션 대상 / 지원 항목 | 마이그레이션 제외 (별도 계획 필요) |
| :--- | :--- | :--- |
| **객체 데이터** | 최신 버전 객체 본문(`0`바이트 객체 및 수 GB 규모 멀티파트 객체 포함) | 버전 이력(Versioning), 삭제 마커(Delete Marker) |
| **헤더 및 메타데이터** | `Content-Type`(미지정 시 `application/octet-stream`으로 정규화), `Cache-Control`, `Content-Disposition`, `Content-Encoding`, `Content-Language`, `Expires`, 사용자 정의 `x-amz-meta-*` 메타데이터 | 객체 태그(Tagging), 객체 ACL, 스토리지 클래스(Storage Class) |
| **버킷 및 보안 설정** | 대상에 버킷이 없을 때 자동 생성(`CreateBucket`); 대상 클러스터의 기본 서버 측 암호화(SSE) 정책 준수 | 버킷 정책(Bucket Policy), 수명 주기(Lifecycle) 규칙, CORS, Object Lock / 보존(Retention) / 법적 보존(Legal Hold), 원본 SSE 암호화 파라미터 |
| **동기화 특성** | 동결 구간 내 일회성 마이그레이션, 중단 후 재시도, 재스캔 기반 누락분 백필 | 실시간 상시 복제, 액티브-액티브 양방향 동기화, 클러스터 간 삭제 전파 |

---

## 2. 사전 요구 사항 및 안전 수칙

> [!IMPORTANT]
> `--source-frozen`(및 `source_frozen: true`, `SOURCE_FROZEN=true`)은 오직 **운영자의 사전 확인 표시**입니다. S3 버킷 정책을 변경하거나 클라이언트 쓰기 요청을 차단하지 않습니다. 실행 전 반드시 애플리케이션이나 게이트웨이 계층에서 외부 동결 조치를 완료하세요.

프로덕션 버킷에 작업을 시작하기 전에 다음 네 가지 사전 조건을 모두 확인하세요.

1. **원본 클러스터의 쓰기·삭제를 전 구간에 걸쳐 동결**
   `scan` / `run` 시작 시점부터 최종 `diff` 검증과 트래픽 컷오버가 완료될 때까지, 원본 버킷에 쓰기·덮어쓰기·애플리케이션 삭제·수명 주기(Lifecycle) 만료 삭제 등 어떠한 변경도 발생해서는 안 됩니다.
2. **대상 클러스터에서 기존 키 삭제를 중지하거나 톰스톤(tombstone)으로 조율**
   실서비스 트래픽이 이미 대상 클러스터로 유입되고 있다면, 마이그레이션이 진행되는 동안 원본 목록에 남아 있는 키를 대상에서 직접 삭제하지 마세요. 그렇지 않으면 작업 재개나 재스캔 시 원본의 과거 객체가 다시 복사될 수 있습니다. 삭제를 미룰 수 없는 경우에는 애플리케이션 계층의 톰스톤(tombstone)으로 처리해야 합니다.
3. **대상 서버 버전의 원자적 조건부 쓰기 지원 여부 검증**
   대상 클러스터는 `PutObject`와 `CompleteMultipartUpload` 모두에서 원자적 `If-None-Match: *`를 실제로 강제해야 합니다. 서버가 조건부 헤더를 조용히 무시하는 경우 클라이언트 도구만으로는 덮어쓰기를 막을 수 없습니다.
4. **최소 권한 IAM 자격 증명 발급**

### 권장 원본(`old`) 읽기 전용 정책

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

### 권장 대상(`new`) 읽기/쓰기 정책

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
> 단일 버킷만 마이그레이션할 경우(예: `bucket: "photos"`) 정책 리소스를 `arn:aws:s3:::photos`와 `arn:aws:s3:::photos/*`로 축소하고 `s3:ListAllMyBuckets` 권한은 제거할 수 있습니다. 대상 버킷을 미리 생성해 두었다면 `s3:CreateBucket`도 생략할 수 있습니다.

---

## 3. 설치 및 배포

[GitHub Releases](https://github.com/rustfs/migration/releases)에서 공식 릴리스 아티팩트를 내려받은 뒤, 설치 전에 함께 제공되는 `.sha256` 또는 `SHA256SUMS` 파일로 무결성을 검증하세요.

### Debian / Ubuntu (`.deb`)

```bash
# amd64 (ARM64 호스트에서는 rustfs-migration_0.3.0_arm64.deb 사용)
sha256sum -c rustfs-migration_0.3.0_amd64.deb.sha256
sudo dpkg -i rustfs-migration_0.3.0_amd64.deb

migration --version
```

### RHEL / Rocky / AlmaLinux / CentOS (`.rpm`)

```bash
# x86_64 (ARM64 호스트에서는 rustfs-migration-0.3.0-1.aarch64.rpm 사용)
sha256sum -c rustfs-migration-0.3.0-1.x86_64.rpm.sha256
sudo rpm -Uvh rustfs-migration-0.3.0-1.x86_64.rpm

migration --version
```

`.deb` 및 `.rpm` 패키지 설치 경로:
- 실행 바이너리: `/usr/bin/migration`
- 샘플 설정 파일: `/etc/rustfs-migration/config.example.yaml`
- 문서 및 라이선스: `/usr/share/doc/rustfs-migration/`

### Linux 독립 실행 바이너리 / `.tar.gz` 아카이브

```bash
sha256sum -c migration-linux-amd64.tar.gz.sha256
tar -xzf migration-linux-amd64.tar.gz
./migration --version
```

### Windows (`amd64`)

PowerShell에서 `migration-windows-amd64.zip`의 체크섬을 확인하고 압축을 해제(또는 `migration-windows-amd64.exe` 직접 실행)한 뒤 실행합니다.

```powershell
.\migration.exe --version
```

### 소스 코드에서 빌드

Go 1.26 이상이 필요합니다(순수 Go SQLite 엔진을 사용하므로 CGO가 필요하지 않습니다).

```bash
git clone https://github.com/rustfs/migration.git
cd migration
CGO_ENABLED=0 go build -trimpath -o bin/migration .
```

---

## 4. 5분 빠른 시작

프로덕션 컷오버를 위한 전체 엔드투엔드 워크플로 예시입니다.

```bash
# 1. 작업 전용 디렉터리를 생성하고 템플릿을 복사한 뒤 파일 권한을 제한합니다
mkdir -p ./jobs/cutover-202611/spool
cp /etc/rustfs-migration/config.example.yaml ./jobs/cutover-202611/config.yaml
chmod 600 ./jobs/cutover-202611/config.yaml

# 2. ./jobs/cutover-202611/config.yaml에 원본/대상 엔드포인트와 액세스 키를 입력합니다

# 3. 원본 버킷 목록을 조회해 연결 상태를 점검합니다 (읽기 전용)
migration list -c ./jobs/cutover-202611/config.yaml

# 4. 외부에서 원본 쓰기·삭제를 동결한 뒤 원본 읽기 대역폭을 30 MB/s로 제한해 스캔 및 복사를 실행합니다
migration run -c ./jobs/cutover-202611/config.yaml --source-frozen --workers 16 --rate-limit 30M

# 5. 로컬 진행률 집계를 확인합니다 (오프라인, S3 트래픽 없음)
migration status -c ./jobs/cutover-202611/config.yaml

# 6. 양쪽 클러스터를 정지 상태로 유지한 채 전체 본문 SHA-256 및 메타데이터를 검증합니다
migration diff -c ./jobs/cutover-202611/config.yaml --workers 32
```

> [!WARNING]
> **`migration run`이 종료 코드 `0`을 반환했다는 이유만으로 원본 클러스터를 절대 폐기하지 마세요.**
> 컷오버 전 반드시 `migration status`에서 `FAILED=0`과 `PENDING=0`을 확인하고, 모든 `CONFLICT` 및 `SKIPPED` 항목이 서비스 요구 사항과 부합하는지 검토한 뒤, 변경이 없는 안정화 구간에서 `migration diff`가 종료 코드 `0`으로 통과하는지 확인해야 합니다.

---

## 5. 설정 및 파라미터 레퍼런스

### 상세 주석이 포함된 `config.yaml`

설정 파일에는 정확히 하나의 YAML 문서만 포함되어야 하며, **알 수 없는 필드 이름은 즉시 오류로 거부됩니다**(예: `bucket`을 `buckets`로 잘못 입력해 의도치 않게 전체 버킷 마이그레이션이 실행되는 사고를 방지). 신뢰할 수 없는 네트워크 구간에서는 반드시 `https://`를 사용하세요.

```yaml
old:                                              # 원본 클러스터 (읽기 전용, 경로 스타일 주소 지정)
  endpoint: "http://10.0.1.10:9000"               # 순수 http(s)://host:port 형식 (자격 증명, ?query, #fragment 불가)
  access_key: "OLD_ACCESS_KEY"
  secret_key: "OLD_SECRET_KEY"
  region: "us-east-1"                             # 기본값: us-east-1
  session_token: ""                               # 선택 사항: STS 세션 토큰

new:                                              # 대상 클러스터 (읽기/쓰기, old.endpoint와 달라야 함)
  endpoint: "http://10.0.2.20:9000"
  access_key: "NEW_ACCESS_KEY"
  secret_key: "NEW_SECRET_KEY"
  region: "us-east-1"
  session_token: ""

# 범위 지정: 특정 버킷명을 입력하면 단일 버킷 모드, ""로 비워 두면 원본의 모든 버킷 마이그레이션
bucket: ""

# 외부에서 원본 쓰기·삭제를 동결한 뒤에만 true로 설정 (또는 실행 시 --source-frozen 전달)
source_frozen: false

# 작업별 전용 상태 파일 경로 — 서로 다른 클러스터 간에 상태 파일을 절대 공유하지 마세요
db_path: "./jobs/cutover-202611/migration.db"
conflict_log: "./jobs/cutover-202611/conflict.log"

# 임시 스풀 디렉터리 및 예약 한도:
# 소형 객체와 개별 멀티파트 파트는 업로드 전 디스크에 임시 기록됩니다.
# /tmp가 tmpfs(RAM 기반)인 경우 반드시 실제 데이터 볼륨을 지정하세요.
spool_dir: "./jobs/cutover-202611/spool"          # 기본값: db_path가 위치한 디렉터리
spool_max_bytes: 1073741824                       # 동시 임시 파일 할당 한도 (기본값: 1 GiB)

# 동시성 및 멀티파트 튜닝
workers: 16                                       # 동시 처리 객체 수 (1..1024, 0 또는 생략 시 16)
multipart_threshold: 52428800                     # 이 크기 이상이면 멀티파트 업로드 사용 (기본값: 50 MiB)
multipart_part_size: 16777216                     # 파트 크기 (기본값: 16 MiB, 허용 범위: 5 MiB..5 GiB)
multipart_concurrency: 4                          # 대용량 객체당 병렬 파트 수 (1..64, 기본값: 4)

# 원본 읽기 총 대역폭 제한: 0 또는 생략 시 무제한, 20M(10진) 또는 20MiB(2진) 형식 지원
rate_limit: 0

# 목록 페이지네이션, HTTP 응답 헤더 타임아웃 및 요청당 S3 최대 시도 횟수
list_max_keys: 100                                # ListObjectsV2 페이지 크기 (1..1000, 0 또는 생략 시 100)
response_header_timeout: "60s"                    # HTTP 응답 헤더 대기 타임아웃 (0 또는 생략 시 60s, 최대 1h)
max_attempts: 5                                   # 요청당 최대 S3 시도 횟수 (1..100, 0 또는 생략 시 5)
```

### 적용 우선순위

동일한 옵션이 여러 계층에 설정된 경우 높은 우선순위부터 다음과 같이 적용됩니다.

**CLI 플래그 > 환경 변수 > YAML 파일 > 내장 기본값**

예를 들어 YAML에 `workers: 8`이 있고 환경 변수에 `WORKERS=32`가 설정되어 있더라도, 명령행에서 `--workers 4`를 전달하면 최종적으로 **`4`** 값이 적용됩니다.

### 설정 계층별 `0` 값의 의미

자동화 스크립트에서의 입력 실수를 방지하기 위해, `0` 값은 지정된 계층에 따라 서로 다르게 동작합니다.

| 설정 항목 | YAML에서 생략 또는 `0` | 환경 변수에서 `0` | CLI에서 `0` |
| :--- | :--- | :--- | :--- |
| `workers` | 기본값(`16`) | **오류** (`>= 1` 정수 필수) | **오류** (`--workers 0` 거부) |
| `multipart_concurrency` | 기본값(`4`) | **오류** (`>= 1` 정수 필수) | **오류** |
| `rate_limit` | **무제한** | **무제한** (YAML 제한 덮어씀) | **무제한** (`--rate-limit 0`) |
| `list_max_keys` | 기본값(`100`) | **오류** (`1..1000` 필수) | **오류** |
| `response_header_timeout` | 기본값(`60s`) | **오류** (`> 0` 및 `<= 1h` 필수) | **오류** |
| `max_attempts` | 기본값(`5`) | **오류** (`1..100` 필수) | **오류** |
| `multipart_threshold` | 기본값(`50 MiB`) | 해당 환경 변수 없음 | 해당 CLI 플래그 없음 |
| `multipart_part_size` | 기본값(`16 MiB`) | 해당 환경 변수 없음 | 해당 CLI 플래그 없음 |
| `spool_max_bytes` | 기본값(`1 GiB`) | 해당 환경 변수 없음 | 해당 CLI 플래그 없음 |

### 환경 변수 레퍼런스

디스크에 자격 증명을 저장하지 않으려면 `config.yaml`의 키 항목을 비워 두고 환경 변수로 주입하세요.

| 환경 변수 | 재정의 대상 |
| :--- | :--- |
| `OLD_ENDPOINT`, `OLD_AK`, `OLD_SK`, `OLD_REGION`, `OLD_SESSION_TOKEN` | 원본 엔드포인트, 자격 증명, 리전, STS 토큰 |
| `NEW_ENDPOINT`, `NEW_AK`, `NEW_SK`, `NEW_REGION`, `NEW_SESSION_TOKEN` | 대상 엔드포인트, 자격 증명, 리전, STS 토큰 |
| `REGION` | 리전이 지정되지 않은 엔드포인트에 적용되는 기본 리전 |
| `BUCKET` | `bucket` (CLI에서 `--bucket ""`를 명시하면 다시 전체 버킷 모드로 전환) |
| `DB_PATH`, `CONFLICT_LOG`, `SPOOL_DIR` | 로컬 상태 데이터베이스, 충돌 로그, 스풀 디렉터리 경로 |
| `WORKERS`, `MULTIPART_CONCURRENCY` | 동시성 정수 값 (`>= 1`, 단위 없는 순수 숫자만 허용) |
| `RATE_LIMIT` | 원본 읽기 총 대역폭 제한 (예: `20M`, `50MiB`, `0`) |
| `LIST_MAX_KEYS` | `ListObjectsV2` 페이지 크기 (`1..1000`, 기본값 `100`) |
| `RESPONSE_HEADER_TIMEOUT` | HTTP 응답 헤더 대기 타임아웃 (예: `60s`, `5m`; 최대 `1h`) |
| `MAX_ATTEMPTS` (또는 `AWS_MAX_ATTEMPTS`) | 요청당 최대 S3 시도 횟수 (`1..100`, 기본값 `5`) |
| `AWS_CA_BUNDLE` | 자체 호스팅 HTTPS S3 엔드포인트용 사용자 지정 PEM 루트 CA 번들 |
| `SOURCE_FROZEN` | `true` 또는 `false`, `source_frozen`과 동일 |

---

## 6. 하위 명령어 및 실무 워크플로

### 하위 명령어 요약

| 하위 명령어 | 역할 | 대상 쓰기 여부 | 동시성 및 대역폭 제한 특성 |
| :--- | :--- | :--- | :--- |
| `migration list` | 원본 버킷 목록과 UTC 생성 시각 출력 | 아니요 | 단일 API 호출, 원본 설정만 검증 |
| `migration scan` | `ListObjectsV2` 순회 후 객체 목록을 SQLite에 저장 | 아니요 | **단일 스레드** (S3 페이지네이션 토큰은 순차 처리, `--workers` 및 `--rate-limit` 무시) |
| `migration run` | **권장**: 버킷별로 `scan` 후 `migrate`를 순차 실행 | 예 (덮어쓰기 방지) | 스캔은 단일 스레드, 복사는 `workers`·`multipart_concurrency`·`rate_limit` 적용 |
| `migration migrate` | **완료된** 스캔 결과의 `pending`·`failed` 항목 처리 | 예 (덮어쓰기 방지) | `workers`, `multipart_concurrency`, `rate_limit` 적용 |
| `migration status` | 로컬 SQLite의 버킷별 집계 출력 (마이그레이션 중 실행 가능) | 아니요 (오프라인) | 로컬 읽기 전용 |
| `migration diff` | 원본 목록 조회, 대상 HEAD 조회, 양쪽 전체 본문 SHA-256 및 메타데이터 검증 | 아니요 | `workers`로 병렬화, **`rate_limit` 미적용** |

### 전역 및 명령어별 플래그

- **전역 플래그**:
  - `-c, --config <경로>`: YAML 설정 파일 경로 (기본값 `config.yaml`).
  - `--bucket <버킷명>`: 대상 버킷 재정의. `--bucket ""`를 전달하면 강제로 전체 버킷 모드로 전환합니다.
  - `--workers <정수>`: 동시 처리 객체 워커 수 재정의 (`>= 1`).
  - `--multipart-concurrency <정수>`: 대용량 객체당 병렬 파트 수 재정의 (`>= 1`).
  - `--rate-limit <속도>`: `run` / `migrate`의 원본 읽기 총 대역폭 제한 재정의 (`0` = 무제한).
  - `--list-max-keys <정수>`: `ListObjectsV2` 페이지 크기 재정의 (`1..1000`, 기본값 `100`).
  - `--response-header-timeout <시간>`: HTTP 응답 헤더 대기 타임아웃 재정의 (예: `60s`, `5m`; 최대 `1h`).
  - `--max-attempts <정수>`: 요청당 최대 S3 시도 횟수 재정의 (`1..100`, 기본값 `5`).
  - `--source-frozen`: 외부에서 원본 쓰기·삭제가 동결되었음을 확인.
- **`run` / `migrate` 전용 플래그**:
  - `--strict`: 자동 검증 게이트 모드. 이전 실행 결과를 포함해 상태 데이터베이스에 `pending`, `failed`, `conflict`, `skipped` 상태의 객체가 하나라도 남아 있으면 `0`이 아닌 종료 코드로 실패합니다.
- **`diff` 전용 플래그**:
  - `--extra`: 대상 클러스터에만 존재하는 키와 버킷도 함께 보고합니다(참고용 출력이며, 이 항목만으로는 실패하지 않음).
  - `--strict`: 대상 클러스터에만 존재하는 버킷과 키도 실패로 처리합니다(`--extra`를 자동으로 활성화).
  - `--issues-jsonl <새-파일-경로>`: 모든 불일치 항목을 JSON Lines 형식(`bucket`, `key`, `kind`, `detail`)으로 새 파일에 스트리밍 기록합니다. 기존 파일이 있으면 덮어쓰기를 거부합니다.

### 실무 운영 워크플로

#### 워크플로 1: 표준 단일 버킷 컷오버
```bash
migration run  -c config.yaml --source-frozen --bucket orders-2026 --workers 16 --rate-limit 50M
migration diff -c config.yaml --bucket orders-2026 --workers 32
```

#### 워크플로 2: 수백만 객체 버킷을 위한 2단계 마이그레이션
먼저 객체 목록을 수집해 전체 수량과 예상 전송 시간을 산정한 뒤, 예정된 점검 시간에 복사를 실행합니다.
```bash
migration scan    -c config.yaml --bucket lake-raw
migration status  -c config.yaml --bucket lake-raw
migration migrate -c config.yaml --source-frozen --bucket lake-raw --workers 32 --rate-limit 120M
```

#### 워크플로 3: 엄격한 CI / 자동화 컷오버 게이트
```bash
migration run  -c config.yaml --source-frozen --strict
migration diff -c config.yaml --strict --issues-jsonl ./audit/diff-report.jsonl
```

#### 워크플로 4: 사전 적재(Pre-Warm) 실행 + 짧은 동결 구간 최종 실행
`migration`은 실시간 복제 데몬이 아니지만, 대규모 클러스터에서는 점검 시간 전에 삭제 작업을 중지한 상태로 사전 적재(Pre-warm) 실행을 먼저 수행할 수 있습니다. 이후 본격적인 동결 구간에 진입해 `migration run -c config.yaml --source-frozen`을 다시 실행하면 변경되지 않은 `done` 객체는 건너뛰고 새로 추가되거나 수정된 키만 복사하며, 마지막으로 `migration diff`로 최종 검증을 마칩니다.

---

## 7. 성능 튜닝, 대역폭 제한 및 디스크 용량 산정

### 동시성 모델 및 한도

단일 클러스터로 동시에 전송되는 최대 HTTP 요청 수는 대략 **`workers × multipart_concurrency`** 수준입니다(하드 상한: `workers <= 1024`, `multipart_concurrency <= 64`, `workers × multipart_concurrency <= 4096`). 전송 계층은 커넥션 풀링을 사용하는 HTTP/1.1로 고정되어 있으며, 응답 헤더 타임아웃은 기본 60초(`response_header_timeout`으로 조정 가능), 읽기/쓰기 블로킹 타임아웃은 `max(90s, response_header_timeout)`(대역폭 제한기 대기 시간은 블로킹 타임아웃에 포함되지 않습니다), 요청당 기본 S3 최대 시도 횟수는 5회(`max_attempts`), `ListObjectsV2` 페이지 크기는 기본 `100`(`list_max_keys`)입니다.

| 워크로드 / 증상 | 권장 튜닝 설정 |
| :--- | :--- |
| **수백만 개의 소형 객체 (KB ~ 수 MB)** | `workers` 상향 (`32–64`), `multipart_concurrency`는 `4` 유지 |
| **크기가 혼재된 일반 워크로드** | `workers: 16–32`, `multipart_concurrency: 4–8` |
| **소수의 수 GB ~ TB급 아카이브 파일** | `workers` 하향 (`2–8`), `multipart_concurrency` 상향 (`8–16`) |
| **리버스 프록시(HAProxy / Nginx) 503 또는 타임아웃** | `workers`를 먼저 낮추고, 대용량 객체가 정체되면 프록시 `maxconn` 이하가 되도록 `multipart_concurrency` 축소 |
| **특정 오류 객체 원인 분리** | 순차 로그 확보를 위해 임시로 `--workers 1` 지정 |

> [!NOTE]
> `multipart_part_size`는 `5 MiB`부터 `5 GiB`까지 설정할 수 있습니다(기본값 `16 MiB`). 특정 객체의 파트 수가 S3 최대 한도인 `10,000`개를 초과할 경우, 도구가 해당 객체에 한해 파트 크기를 자동으로 상향 조정합니다.

### 대역폭 제한 및 읽기 증폭

단위 접미사는 대소문자를 구분하지 않으며, 선택적 `/s` 표기와 소수점(예: `1.5G`)을 지원합니다. **10진 `MB`와 2진 `MiB`를 명확히 구분하세요.**

| 표기 예시 | 계산식 | 초당 바이트 수 (B/s) |
| :--- | :--- | :--- |
| `20M`, `20MB`, `20MB/s` | `20 × 1000 × 1000` | `20,000,000` |
| `20Mi`, `20MiB`, `20MiB/s` | `20 × 1024 × 1024` | `20,971,520` |
| `500K` / `500KiB` | `500 × 1000` / `500 × 1024` | `500,000` / `512,000` |
| `1G` / `1GiB` | `1000³` / `1024³` | `1,000,000,000` / `1,073,741,824` |
| `0` 또는 생략 | — | **무제한** |

**고려해야 할 실제 트래픽 배수**:
- **소형 객체(`< 50 MiB`)**: 원본 읽기 1회(제한 적용) → 대상 업로드 1회 → 대상 재읽기 검증 1회.
- **멀티파트 객체(`>= 50 MiB`)**: 범위 지정 파트 읽기 1회 + 커밋 전 순차 원본 다이제스트 계산 1회(**원본 읽기 총 약 2회, 모두 `rate_limit` 적용**) → 대상 업로드 1회 → 대상 재읽기 검증 1회.
- 대상 업로드, 대상 재읽기, 그리고 양쪽 본문을 모두 읽는 `migration diff`에는 `rate_limit`이 **적용되지 않습니다**. 마이그레이션 호스트가 단일 NIC로 원본과 대상 트래픽을 모두 처리한다면, `rate_limit`을 전체 NIC 대역폭의 30~40% 수준으로 설정하는 것이 안전합니다.

### 스풀 디스크 용량 산정 (`spool_dir` 및 `spool_max_bytes`)

전송 중인 소형 객체와 활성 멀티파트 파트는 각각 `spool_dir` 내부의 임시 파일에 기록된 뒤 전송 완료 즉시 삭제됩니다.
- `spool_max_bytes`(기본값 `1 GiB`)는 한 번의 마이그레이션 실행에서 동시에 예약할 수 있는 임시 공간의 총량을 제한합니다(초과 쓰기 감지를 위해 파일당 1바이트를 추가로 예약).
- 분할되지 않는 단일 객체(`< multipart_threshold`)나 단일 파트(`multipart_part_size`) 크기가 `spool_max_bytes`를 초과하면 해당 객체는 즉시 실패합니다. `multipart_threshold`나 `multipart_part_size`를 키울 때는 `spool_max_bytes`도 함께 늘려 주세요.
- `SIGKILL`이나 정전으로 남은 잔여 임시 파일은 메모리 내 예산 카운터에 반영되지 않습니다. `spool_dir`은 여유 공간이 충분한 전용 디스크에 마운트하고, 실행 중인 마이그레이션 프로세스가 없음을 확인한 뒤에만 잔여 파일을 정리하세요.

---

## 8. 중단 후 재개, 객체 생명주기 및 충돌 조사

### 시그널 처리 및 복구

- **첫 번째 `SIGINT`(`Ctrl+C`) 또는 `SIGTERM`**: 정상 종료(graceful shutdown)를 시작합니다. 신규 작업 할당을 중단하고 진행 중인 요청을 취소하며, 활성 세션에 `AbortMultipartUpload`를 호출하고 완료된 SQLite 커밋을 플러시한 뒤 종료 코드 `1`로 종료합니다.
- **두 번째 `SIGINT` 또는 `SIGTERM`**: 종료 코드 `130`으로 즉시 강제 종료합니다. 강제 종료나 전원 장애에 대비해 대상 클러스터에 N일 후 미완료 멀티파트 업로드를 자동 만료하는 S3 수명 주기 규칙을 설정해 두세요.
- **작업 재개**: `migration migrate -c config.yaml --source-frozen`을 실행하거나 `migration run`을 다시 실행합니다. `done`, `conflict`, `skipped` 행은 건너뛰고 `pending`과 `failed` 객체만 객체 단위로 재시도합니다.

### 객체 상태 머신

```mermaid
stateDiagram-v2
    [*] --> pending: scan이 신규 또는 변경된 원본 객체 탐지
    pending --> done: 업로드 및 SHA-256 검증 완료 / 대상 객체와 이미 일치
    pending --> conflict: 대상 키가 존재하며 크기, SHA-256 또는 메타데이터 불일치
    pending --> skipped: 원본 GET이 404 NoSuchKey를 명확히 반환
    pending --> failed: 타임아웃, 작업 취소, 원본 변경 또는 다이제스트 불일치
    failed --> done: migrate 재시도 성공
    failed --> conflict: migrate 재시도 중 내용이 다른 대상 객체 발견
    failed --> pending: 재스캔으로 목록 갱신
    skipped --> pending: 후속 scan에서 해당 키 재발견
```

| 상태 | 의미 |
| :--- | :--- |
| `pending` | SQLite 목록에 기록되어 복사를 대기 중인 상태입니다. |
| `done` | 업로드 후 대상의 전체 본문 SHA-256 및 메타데이터 재읽기 검증을 통과했거나, 대상에 이미 존재하던 객체가 원본과 완전히 일치함을 확인한 상태입니다. |
| `conflict` | 대상 키가 이미 존재하며(원자적 `If-None-Match: *` 경합 이후 포함) 크기, SHA-256 다이제스트, 보존 대상 메타데이터 중 하나 이상이 다릅니다. **대상 객체는 손대지 않고 그대로 두며** `conflict.log`에 기록합니다. |
| `skipped` | 원본 `GET` 요청이 정상 완료되어 `404 NoSuchKey`를 명확히 반환한 경우에만 부여됩니다. 작업 취소, 타임아웃, `NoSuchUpload` 중단은 안전하게 재시도할 수 있도록 `failed`로 기록됩니다. |
| `failed` | 네트워크·타임아웃 오류, 스캔과 복사 사이의 원본 ETag 변경, 또는 검증 실패 상태입니다. 정확한 오류 원인은 SQLite(`objects.last_error`)에 저장됩니다. |

### 상태 파일 및 `conflict.log` 형식

- **단일 버킷 모드 대 전체 버킷 모드 파일명 규칙**:
  - 단일 버킷 모드: 설정한 `db_path`(예: `migration.db`)와 `conflict_log`(`conflict.log`) 경로를 그대로 사용합니다.
  - 전체 버킷 모드(`bucket: ""`): 설정한 기본 파일명 뒤에 버킷 이름을 붙여 생성합니다(예: `./state/job1.db` → `./state/job1-photos.db`, `./state/job1-logs.db`).
- **식별 정보 바인딩 및 잠금 파일**: 모든 데이터베이스에는 버킷 이름과 정규화된 원본·대상 엔드포인트가 영구 바인딩되며, 전용 `.lock` 파일로 동시 쓰기를 차단합니다(읽기 전용 `status`는 마이그레이션 진행 중에도 병행 가능). 작업이 실행되는 동안 `.db`, `.db-wal`, `.db-shm`, `.db.lock` 파일을 절대 삭제하지 마세요.
- **`conflict.log` 형식**: RFC3339 UTC 타임스탬프를 포함한 탭(Tab) 구분 행으로 기록됩니다(제어 문자, 백슬래시, 선행 따옴표가 포함된 객체 키는 Go 문자열 리터럴 형식으로 이스케이프됨).
  ```text
  <객체-키>	<원본-LastModified>	<대상-LastModified>
  ```

---

## 9. 종료 코드 및 문제 해결 FAQ

### 종료 코드

| 코드 | 의미 |
| :--- | :--- |
| `0` | 전송 또는 검증 실패 없이 명령 완료 (참고: `--strict` 미지정 시 `conflict`와 `skipped` 행이 있어도 `0` 반환) |
| `1` | 잘못된 설정·플래그, `--source-frozen` 누락, 미완료 스캔, 객체 복사 실패, `status` 실행 시 상태 DB 없음, `diff` 불일치·오류, `--strict` 게이트 실패, 또는 첫 번째 시그널에 의한 정상 취소 |
| `130` | 두 번째 `SIGINT` / `SIGTERM` 수신으로 즉시 강제 종료 |

### 자주 발생하는 오류 및 해결 방법

| 오류 / 증상 | 원인 및 해결 방법 |
| :--- | :--- |
| `migration requires frozen source writes and deletes...` | 원본 동결 확인이 누락되었습니다. 외부에서 원본 쓰기·삭제를 중지한 뒤 `--source-frozen`을 전달하거나 `source_frozen: true`로 설정하세요. |
| `migration requires an existing completed scan; run scan or run first` | 완료된 스캔 기록(DB 없음 또는 이전 `scan` 중단)이 없는 상태에서 `migrate`를 실행했습니다. `scan`을 끝까지 실행하거나 `run`을 사용하세요. |
| `no state DBs found; run scan first` | 스캔을 한 번도 실행하지 않았거나 잘못된 `db_path`를 가리킨 채 `status`를 호출했습니다. `-c` 경로를 확인하고 먼저 `scan`을 실행하세요. |
| `state DB ... is in use by another writer` | 다른 `migration` 프로세스가 해당 DB의 단독 쓰기 잠금을 점유 중입니다. 상태 파일당 쓰기 프로세스가 하나만 실행되도록 정리하세요. |
| `state ... bound to "...", expected "..."` 또는 엔드포인트 불일치 | 다른 버킷·클러스터에 바인딩된 상태 DB(또는 처리 이력이 있는 구버전 미바인딩 DB)를 재사용하려 했습니다. 새 작업에는 새 상태 디렉터리를 지정하세요. |
| `workers must be >= 1` / `env WORKERS="..." is not an integer` | `WORKERS` / `--workers`에 `0`, 음수, 또는 `20M` 같은 대역폭 값을 지정했습니다. 대역폭 제한에는 `--rate-limit 20M` 또는 `RATE_LIMIT=20M`을 사용하세요. |
| `concurrency exceeds resource limits` | 동시성 안전 상한(`workers <= 1024`, `multipart_concurrency <= 64`, 곱 `<= 4096`)을 초과했습니다. 두 값 중 하나 이상을 낮추세요. |
| `multipart_part_size must be >= 5242880 (5 MiB)` | S3는 마지막 파트를 제외한 파트 크기가 `5 MiB` 미만인 업로드를 거부합니다. 기본값 `16777216`(16 MiB) 이상으로 설정하세요. |
| `spool_max_bytes` 한도 초과로 객체 실패 | 분할되지 않는 단일 객체나 단일 파트가 `spool_max_bytes`(기본값 1 GiB)보다 큽니다. `spool_max_bytes`를 늘리거나 `multipart_part_size` / `multipart_threshold`를 줄이세요. |
| `--workers`를 높여도 `scan` 속도가 빨라지지 않음 | 정상 동작입니다. `ListObjectsV2` 페이지네이션은 구조상 순차 처리되며, `--workers`는 복사와 `diff` 단계를 가속합니다. |
| `ListObjectsV2 ... net/http: timeout awaiting response headers` | 느린 HDD, 수백만 개의 소형 객체·삭제 마커, 또는 프록시 경유 중 깊은 페이지 조회로 `response_header_timeout`을 초과했습니다. `--list-max-keys`를 낮추고(예: `20`–`50`), `--response-header-timeout`(예: `5m`)과 `--max-attempts`(예: `10`)를 높이며, 정상 상태의 원본 스토리지 노드에 직접 연결하세요. |
| `--rate-limit`을 설정했는데도 `diff` 실행 중 대역폭이 높음 | 정상 동작입니다. `rate_limit`은 `run` / `migrate`의 원본 읽기만 제한하며, `diff`는 양쪽 전체 본문을 최대 속도로 읽습니다. `diff`는 트래픽이 적은 시간대에 실행하세요. |
| `create diff JSONL: ... file exists` | `--issues-jsonl`은 기존 감사 파일 덮어쓰기를 거부합니다. 아직 존재하지 않는 새 출력 경로를 지정하세요. |
