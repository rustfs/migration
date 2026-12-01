# RustFS Migration

[English](README.md) | [Français](README_FR.md) | [Italiano](README_IT.md) | [Deutsch](README_DE.md) | [Español](README_ES.md) | [简体中文](README_ZH.md) | [日本語](README_JA.md) | **한국어**

`migration`은 RustFS, MinIO 등 S3 호환 객체 스토리지 클러스터를 위한 안전한 단방향 마이그레이션 CLI 도구입니다. 경로 스타일(Path-Style) 주소 지정, 로컬 SQLite 체크포인트, 전체 본문 검증을 바탕으로 원본 클러스터(`old`)의 최신 객체를 대상 클러스터(`new`)로 안정적으로 복사합니다.

네 가지 엄격한 안전 보장 원칙을 중심으로 설계되었습니다.

- **덮어쓰기 방지**: 대상 클러스터에 객체를 커밋할 때 `PutObject`와 `CompleteMultipartUpload` 모두에 원자적 `If-None-Match: *` 헤더를 전송합니다. 대상에 같은 키가 이미 존재하면 양쪽 객체 본문과 보존 대상 메타데이터를 SHA-256으로 비교하며, 일치하는 객체는 `done`으로 표시하고 내용이 다른 객체는 `conflict.log`에 기록한 뒤 대상 데이터를 그대로 유지합니다.
- **삭제 방지**: `DeleteObject`나 `CopyObject`는 일절 호출하지 않습니다. 멀티파트 업로드에 실패하더라도 진행 중이던 해당 업로드 세션만 중단(`AbortMultipartUpload`)합니다.
- **중단 후 재개**: 객체 목록과 개별 객체 상태를 로컬 SQLite 데이터베이스(WAL 모드 및 단독 쓰기 잠금 적용)에 저장합니다. `Ctrl+C`로 정상 종료한 뒤 나중에 작업을 재개해도 이미 완료된 객체는 다시 업로드하지 않습니다.
- **전체 본문 SHA-256 검증**: 클러스터 간 신뢰하기 어려운 ETag에 의존하는 대신, 새로 업로드한 객체를 대상 클러스터에서 다시 읽어 원본의 SHA-256 다이제스트 및 보존 대상 메타데이터와 바이트 단위로 대조합니다.

> [!IMPORTANT]
> **스캔을 시작하기 전 외부에서 원본 클러스터의 쓰기·삭제를 동결하고, 최종 `diff` 검증과 컷오버(전환)가 완료될 때까지 동결 상태를 유지하세요.** 여기에는 애플리케이션의 삭제 요청과 버킷 수명 주기(Lifecycle) 만료 삭제도 포함됩니다. 대상 클러스터에서도 마이그레이션 목록에 포함된 키에 대한 비즈니스 삭제를 일시 중지하거나 톰스톤(tombstone) 방식으로 조율해야 합니다. `--source-frozen`(또는 `source_frozen: true`)은 운영자의 사전 확인 플래그일 뿐 S3에 원격 잠금을 걸지 않습니다. 프로덕션 환경에 투입하기 전에 대상 스토리지 서버 버전이 원자적 `If-None-Match: *`를 실제로 지원하는지 반드시 확인하세요.

## 문서

- **[사용자 매뉴얼 (한국어)](docs/MANUAL_KO.md)** — IAM 정책, 설치, 성능 튜닝, 대역폭 제한, 객체 상태 생명주기, 문제 해결을 모두 다룬 프로덕션 운영 지침서입니다.
- [아키텍처 및 설계](docs/DESIGN.md) · [과거 감사 보고서 (2026-10-29)](docs/AUDIT-2026-10-29.md) · [수정 검증 기록](docs/FIXES-2026-10-29.md) · [재검증 로그](docs/RETEST-2026-10-29.md)

## 설치

[GitHub Releases](https://github.com/rustfs/migration/releases) 또는 [CI/CD Artifacts](https://github.com/rustfs/migration/actions/workflows/ci-cd.yml)에서 미리 빌드된 패키지를 내려받은 뒤, 설치 전에 `.sha256` 체크섬을 검증하세요.

- **Debian / Ubuntu (`.deb`)**: `rustfs-migration_0.3.0_amd64.deb` / `rustfs-migration_0.3.0_arm64.deb`
  ```bash
  sha256sum -c rustfs-migration_0.3.0_amd64.deb.sha256
  sudo dpkg -i rustfs-migration_0.3.0_amd64.deb
  ```
- **RHEL / Rocky / AlmaLinux / CentOS (`.rpm`)**: `rustfs-migration-0.3.0-1.x86_64.rpm` / `rustfs-migration-0.3.0-1.aarch64.rpm`
  ```bash
  sha256sum -c rustfs-migration-0.3.0-1.x86_64.rpm.sha256
  sudo rpm -Uvh rustfs-migration-0.3.0-1.x86_64.rpm
  ```
- **Linux 독립 실행 바이너리 / `.tar.gz`**: `migration-linux-amd64(.tar.gz)` / `migration-linux-arm64(.tar.gz)`
- **Windows (`amd64`)**: `migration-windows-amd64.zip` / `migration-windows-amd64.exe`
- **소스 코드에서 빌드** (Go 1.26 이상, 순수 Go SQLite 드라이버 사용, CGO 불필요):
  ```bash
  git clone https://github.com/rustfs/migration.git
  cd migration
  CGO_ENABLED=0 go build -trimpath -o bin/migration .
  ```

`.deb` 및 `.rpm` 패키지를 설치하면 실행 바이너리는 `/usr/bin/migration`에, 샘플 설정 파일은 `/etc/rustfs-migration/config.example.yaml`에 배치됩니다.

## 빠른 시작

```bash
# 1. 작업별 전용 디렉터리를 생성하고 설정 파일 권한을 제한합니다
mkdir -p ./jobs/cutover-01/spool
cp config.example.yaml ./jobs/cutover-01/config.yaml
chmod 600 ./jobs/cutover-01/config.yaml
# ./jobs/cutover-01/config.yaml에 원본/대상 엔드포인트, 액세스 키, 상태 경로를 입력합니다

# 2. 원본 클러스터 연결 상태를 점검합니다 (읽기 전용)
migration list -c ./jobs/cutover-01/config.yaml

# 3. 외부에서 원본 쓰기·삭제를 동결한 뒤 객체 스캔 및 복사를 실행합니다
migration run -c ./jobs/cutover-01/config.yaml --source-frozen --workers 16 --rate-limit 30M

# 4. 로컬 SQLite 진행률 집계를 확인합니다 (오프라인, S3 호출 없음)
migration status -c ./jobs/cutover-01/config.yaml

# 5. 양쪽 클러스터가 정지된 상태에서 전체 본문 SHA-256 및 메타데이터를 검증합니다
migration diff -c ./jobs/cutover-01/config.yaml --workers 32
```

`migration run`의 종료 코드가 `0`이라는 이유만으로 원본 클러스터를 폐기해서는 안 됩니다. 컷오버 전에 `status`에서 `FAILED=0`과 `PENDING=0`을 확인하고, `CONFLICT`나 `SKIPPED` 항목이 있다면 모두 검토한 뒤 `migration diff`가 오류 없이 통과하는지 반드시 확인하세요.

## 설정 개요

```yaml
old:                                    # 원본 클러스터 (읽기 전용)
  endpoint: "https://old.example.com"
  access_key: "OLD_AK"
  secret_key: "OLD_SK"
  region: "us-east-1"
  session_token: ""                     # 선택 사항: STS 임시 세션 토큰

new:                                    # 대상 클러스터 (읽기/쓰기, 버킷 미존재 시 s3:CreateBucket 필요)
  endpoint: "https://new.example.com"
  access_key: "NEW_AK"
  secret_key: "NEW_SK"
  region: "us-east-1"
  session_token: ""

bucket: ""                              # 비워 두면 원본의 모든 버킷 대상, 버킷명을 지정하면 단일 버킷 모드
source_frozen: false                    # 외부에서 쓰기·삭제를 동결한 뒤에만 true로 설정
db_path: "./jobs/cutover-01/migration.db"
conflict_log: "./jobs/cutover-01/conflict.log"
spool_dir: "./jobs/cutover-01/spool"    # 기본값은 db_path와 동일한 디렉터리
spool_max_bytes: 1073741824             # 동시 임시 파일 할당 한도 (기본값 1 GiB)

workers: 16                             # 동시 처리 객체 수 (1..1024, 0 또는 생략 시 16)
multipart_threshold: 52428800           # 멀티파트 전환 기준 크기 (기본값 50 MiB)
multipart_part_size: 16777216           # 파트 크기 (기본값 16 MiB, 허용 범위 5 MiB..5 GiB)
multipart_concurrency: 4                # 대용량 객체당 병렬 파트 수 (1..64, workers와의 곱 <= 4096)
rate_limit: 0                           # 원본 읽기 총 대역폭 제한 (예: 20M 또는 20MiB, 0 = 무제한)
list_max_keys: 100                      # ListObjectsV2 페이지 크기 (1..1000, 0 또는 생략 시 100)
response_header_timeout: "60s"          # HTTP 응답 헤더 타임아웃 (0 또는 생략 시 60s, 최대 1h)
max_attempts: 5                         # 요청당 최대 S3 시도 횟수 (1..100, 0 또는 생략 시 5)
```

- **엄격한 파싱**: 알 수 없는 YAML 키나 다중 문서 YAML 파일이 감지되면 시작 시점에 즉시 실패합니다. 엔드포인트 URL은 자격 증명, 쿼리 문자열, `#` 프래그먼트가 포함되지 않은 순수 `http://` 또는 `https://` 형식만 허용됩니다.
- **적용 우선순위**: `CLI 플래그 > 환경 변수 > YAML > 내장 기본값`
- **환경 변수**: `OLD_ENDPOINT`, `OLD_AK`, `OLD_SK`, `OLD_REGION`, `OLD_SESSION_TOKEN`, `NEW_ENDPOINT`, `NEW_AK`, `NEW_SK`, `NEW_REGION`, `NEW_SESSION_TOKEN`, `REGION`, `BUCKET`, `DB_PATH`, `CONFLICT_LOG`, `SPOOL_DIR`, `WORKERS`, `MULTIPART_CONCURRENCY`, `RATE_LIMIT`, `LIST_MAX_KEYS`, `RESPONSE_HEADER_TIMEOUT`, `MAX_ATTEMPTS`(또는 `AWS_MAX_ATTEMPTS`), `SOURCE_FROZEN`, `AWS_CA_BUNDLE`

설정 계층별 `0` 값 처리 규칙, 단위 환산(10진 `20M` 대 2진 `20MiB`), 디스크·대역폭 용량 산정에 대한 자세한 내용은 [사용자 매뉴얼](docs/MANUAL_KO.md)을 참고하세요.

## 명령어

| 명령어 | 설명 | 대상 쓰기 여부 |
| :--- | :--- | :--- |
| `migration list` | 원본 클러스터의 모든 버킷과 생성 시각(UTC) 조회 | 아니요 |
| `migration scan` | 단일 스레드 `ListObjectsV2`로 객체 목록을 로컬 SQLite에 저장 | 아니요 |
| `migration run` | **권장**: 스캔 후 `pending`/`failed` 객체 복사 실행 | 예 (조건부 쓰기, 덮어쓰기 방지) |
| `migration migrate` | 완료된 스캔 결과를 바탕으로 `pending`/`failed` 객체 복사 | 예 (조건부 쓰기, 덮어쓰기 방지) |
| `migration status` | 로컬 SQLite의 버킷별 진행 집계 출력 (실행 중 병행 가능) | 아니요 |
| `migration diff` | 버킷, 크기, 보존 대상 메타데이터 및 전체 본문 SHA-256 검증 | 아니요 (양쪽 본문 읽기, 대역폭 제한 미적용) |

주요 플래그:
- `run` / `migrate`의 `--strict`: 이전 실행분을 포함해 `pending`, `failed`, `conflict`, `skipped` 상태의 객체가 하나라도 남아 있으면 실패로 종료합니다.
- `diff`의 `--extra`: 대상 클러스터에만 존재하는 키도 함께 보고합니다(참고용이며, 이 항목만으로는 실패하지 않습니다).
- `diff`의 `--strict`: 대상 클러스터에만 존재하는 버킷이나 키가 발견되면 실패로 처리합니다.
- `diff`의 `--issues-jsonl <새-파일-경로>`: 모든 불일치 내역(`bucket`, `key`, `kind`, `detail`)을 새 JSON Lines 파일로 스트리밍 기록하며, 기존 파일은 덮어쓰지 않습니다.

## 마이그레이션 범위

- **마이그레이션 대상**: 최신 버전 객체 본문, `Content-Type`(미지정 시 `application/octet-stream`으로 정규화), `Cache-Control`, `Content-Disposition`, `Content-Encoding`, `Content-Language`, `Expires`, 사용자 정의 `x-amz-meta-*` 메타데이터.
- **마이그레이션 제외**: 버전 이력, 삭제 마커, 객체 태그, ACL, 스토리지 클래스, 원본 SSE 암호화 파라미터, Object Lock / 보존 / 법적 보존, 버킷 정책, CORS, 수명 주기 규칙.

## 테스트

```bash
go test ./...
go test -race ./...
go vet ./...

# 선택 사항: 격리된 로컬 RustFS 인스턴스 두 대를 대상으로 실제 서비스 검증 수행
python3 scripts/audit-local-rustfs.py \
  --rustfs-binary /absolute/path/to/rustfs --expect-version 1.0.4
```

## 라이선스

[Apache License 2.0](LICENSE)에 따라 배포됩니다. Copyright 2024–2026 RustFS, Inc.
