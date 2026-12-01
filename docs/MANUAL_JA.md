# RustFS Migration ユーザーマニュアル

[English](MANUAL.md) | [Français](MANUAL_FR.md) | [Italiano](MANUAL_IT.md) | [Deutsch](MANUAL_DE.md) | [Español](MANUAL_ES.md) | [简体中文](MANUAL_ZH.md) | **日本語** | [한국어](MANUAL_KO.md)

← [README](../README_JA.md) に戻る

`migration` は、RustFS や MinIO などの S3 互換オブジェクトストレージクラスタ向けに開発された、安全な片方向オフライン移行・カットオーバー用ツールです。既存データを一切上書き・削除することなく、移行元クラスタ（`old`）の現行オブジェクトを移行先クラスタ（`new`）へコピーします。

設計の中核となる 4 つの運用安全保証は次のとおりです。

- **上書き防止（Never overwrites）**：移行先へのすべてのオブジェクトコミット（`PutObject` および `CompleteMultipartUpload`）で、アトミックな `If-None-Match: *` ヘッダーを送信します。移行先に同名キーがすでに存在する場合は、双方のオブジェクト本体を読み取って全文 SHA-256 ダイジェストと保持対象メタデータを照合します。完全一致すれば `done` と記録し、相違がある場合は `conflict.log` に記録して移行先のオブジェクトをそのまま保持します。
- **非削除（Never deletes）**：`DeleteObject` および `CopyObject` は一切発行しません。マルチパートアップロードが途中で失敗した場合は、その未完了アップロードセッションのみを中断（`AbortMultipartUpload`）します。
- **障害に強い中断からの再開（レジューム）**：各バケットのインベントリとオブジェクト単位の処理状態は、ローカルの SQLite データベース（WAL モード＋排他書き込みロック）に永続化されます。処理の安全な中断とオブジェクト単位の再開が可能です。
- **エンドツーエンドの整合性検証**：新たにアップロードしたすべてのオブジェクトを移行先から読み戻し、正確なサイズ・全文 SHA-256 ダイジェスト・保持対象メタデータを検証します。クラスタ間で信頼性の低い ETag を一致の根拠には使いません。

```mermaid
flowchart LR
    freeze["1. 移行元の書き込み・削除を凍結"] --> list["2. migration list で疎通確認"]
    list --> run["3. migration run でスキャンとコピー"]
    run --> status["4. migration status で進捗確認"]
    status --> diff["5. migration diff で全文 SHA-256 検証"]
    diff --> cutover["6. 競合・スキップを確認し旧クラスタを廃止"]
```

---

## 1. ユースケースと移行対象の範囲

### 主なユースケース

- **クラスタカットオーバー後の過去データ補完（バックフィル）**：本番書き込みトラフィックをすでに新クラスタへ切り替えた後（またはメンテナンスウィンドウで一時停止している間）に、旧クラスタに残る過去データを安全に補完します。
- **クラスタ間の片方向アーカイブコピー**：静止した凍結ウィンドウ内で特定バケットまたはストレージインスタンス全体を複製し、コンテンツの完全な一致を検証します。

### 移行対象・対象外の比較

| カテゴリ | 移行対象 / サポート範囲 | 移行対象外（別途計画が必要） |
| :--- | :--- | :--- |
| **オブジェクトデータ** | 現行バージョンのオブジェクト本体（0 バイトオブジェクトおよび数 GB 以上のマルチパートオブジェクトを含む） | バージョン履歴（Versioning）、削除マーカー |
| **ヘッダーとメタデータ** | `Content-Type`（省略時は `application/octet-stream`）、`Cache-Control`、`Content-Disposition`、`Content-Encoding`、`Content-Language`、`Expires`、カスタムユーザーメタデータ `x-amz-meta-*` | オブジェクトタグ（Tagging）、オブジェクト ACL、ストレージクラス |
| **バケット・セキュリティ設定** | 移行先にバケットが存在しない場合の自動作成（`CreateBucket`）；移行先のデフォルトサーバーサイド暗号化（SSE）設定に従う | バケットポリシー、ライフサイクルルール、CORS、Object Lock / リテンション / リーガルホールド、移行元の SSE パラメーター |
| **同期セマンティクス** | 凍結ウィンドウでの一括移行、中断からの再開（レジューム）リトライ、再スキャンによる差分補完 | リアルタイム継続レプリケーション、アクティブ・アクティブ双方向同期、クラスタ間の削除伝播 |

---

## 2. 前提条件と安全上の必須事項

> [!IMPORTANT]
> `--source-frozen`（および `source_frozen: true` / `SOURCE_FROZEN=true`）は、あくまで**運用者による確認宣言**です。S3 側のバケットポリシーを変更したり、クライアントからの書き込みリクエストを遮断したりする機能はありません。実行前に必ずアプリケーション層またはゲートウェイ層で外部凍結を実施してください。

本番バケットを操作する前に、次の 4 つの前提条件をすべて満たしていることを確認してください。

1. **移行元の書き込み・削除を全工程にわたって凍結する**
   `scan` / `run` の開始から最終的な `diff` 検証およびトラフィックのカットオーバーが完了するまで、移行元バケットに対して書き込み・上書き・アプリケーション削除・ライフサイクルによる自動期限切れ削除が一切発生しない状態にしてください。
2. **移行先での既存キー削除を一時停止、またはトゥームストーンで調整する**
   本番トラフィックがすでに移行先クラスタへ流れている場合、移行完了前に移行元インベントリ内のキーを移行先から直接削除しないでください。直接削除すると、再開や再スキャン時に移行元の旧オブジェクトが再びコピーされてしまいます。削除を待てない場合は、アプリケーション層でトゥームストーン（論理削除）を用いて制御してください。
3. **移行先ストレージバージョンでのアトミック条件付き書き込み対応を確認する**
   移行先クラスタは、`PutObject` と `CompleteMultipartUpload` の双方でアトミックな `If-None-Match: *` を確実に評価・適用できる必要があります。条件付きヘッダーを黙って無視するサーバーの挙動をクライアント側で補うことはできません。
4. **最小権限の IAM 認証情報を準備する**

### 移行元（`old`）推奨読み取り専用ポリシー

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

### 移行先（`new`）推奨読み書きポリシー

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
> 単一バケットのみを移行する場合（例：`bucket: "photos"`）は、ポリシーのリソースを `arn:aws:s3:::photos` と `arn:aws:s3:::photos/*` に絞り込み、`s3:ListAllMyBuckets` を外すことができます。移行先バケットを事前に作成しておく場合は、`s3:CreateBucket` も省略可能です。

---

## 3. インストールとデプロイ

[GitHub Releases](https://github.com/rustfs/migration/releases) から公式リリース成果物をダウンロードし、インストール前に同梱の `.sha256` または `SHA256SUMS` で整合性を検証してください。

### Debian / Ubuntu（`.deb`）

```bash
# amd64 用（ARM64 ホストでは rustfs-migration_0.3.0_arm64.deb を使用）
sha256sum -c rustfs-migration_0.3.0_amd64.deb.sha256
sudo dpkg -i rustfs-migration_0.3.0_amd64.deb

migration --version
```

### RHEL / Rocky / AlmaLinux / CentOS（`.rpm`）

```bash
# x86_64 用（ARM64 ホストでは rustfs-migration-0.3.0-1.aarch64.rpm を使用）
sha256sum -c rustfs-migration-0.3.0-1.x86_64.rpm.sha256
sudo rpm -Uvh rustfs-migration-0.3.0-1.x86_64.rpm

migration --version
```

`.deb` および `.rpm` パッケージのインストール先パスは次のとおりです。
- 実行バイナリ：`/usr/bin/migration`
- サンプル設定ファイル：`/etc/rustfs-migration/config.example.yaml`
- ドキュメント・ライセンス：`/usr/share/doc/rustfs-migration/`

### Linux スタンドアロンバイナリ / `.tar.gz` アーカイブ

```bash
sha256sum -c migration-linux-amd64.tar.gz.sha256
tar -xzf migration-linux-amd64.tar.gz
./migration --version
```

### Windows（`amd64`）

`migration-windows-amd64.zip` を検証・展開する（または `migration-windows-amd64.exe` を直接使用する）うえで、PowerShell から実行します。

```powershell
.\migration.exe --version
```

### ソースからのビルド

Go 1.26 以上が必要です（ピュア Go 製 SQLite エンジンを使用するため、CGO は不要です）。

```bash
git clone https://github.com/rustfs/migration.git
cd migration
CGO_ENABLED=0 go build -trimpath -o bin/migration .
```

---

## 4. 5 分で始めるクイックスタート

本番カットオーバーにおけるエンドツーエンドの標準手順は次のとおりです。

```bash
# 1. 専用ジョブディレクトリを作成し、テンプレートをコピーしてアクセス権を制限する
mkdir -p ./jobs/cutover-202611/spool
cp /etc/rustfs-migration/config.example.yaml ./jobs/cutover-202611/config.yaml
chmod 600 ./jobs/cutover-202611/config.yaml

# 2. ./jobs/cutover-202611/config.yaml を編集し、移行元・移行先のエンドポイントと認証キーを設定する

# 3. 移行元バケット一覧を取得して疎通を確認する（読み取り専用）
migration list -c ./jobs/cutover-202611/config.yaml

# 4. 移行元の書き込み・削除を外部で凍結した後、移行元読み取り上限 30 MB/s でスキャン＆コピーを実行する
migration run -c ./jobs/cutover-202611/config.yaml --source-frozen --workers 16 --rate-limit 30M

# 5. ローカルの進捗カウンターを確認する（オフライン動作・S3 トラフィックなし）
migration status -c ./jobs/cutover-202611/config.yaml

# 6. 双方のクラスタを静止状態に保ち、全文 SHA-256 とメタデータの検証を実行する
migration diff -c ./jobs/cutover-202611/config.yaml --workers 32
```

> [!WARNING]
> **`migration run` が終了コード `0` を返したという理由だけで、移行元クラスタを廃止しないでください。**
> カットオーバー前に、`migration status` で `FAILED=0` および `PENDING=0` であることを確認し、すべての `CONFLICT`・`SKIPPED` エントリがアプリケーションの想定と合致していることを監査したうえで、静止状態のウィンドウ内で `migration diff` が終了コード `0` で完了することを必ず確認してください。

---

## 5. 設定ファイルとパラメーターリファレンス

### 詳細コメント付き `config.yaml`

設定ファイルは単一の YAML ドキュメントである必要があり、**未知のフィールド名は即座にエラーとして拒否されます**（たとえば `bucket:` を `buckets:` と打ち間違えた結果、意図せず全バケット移行が走ってしまう事故を防ぐためです）。信頼できないネットワークを経由する場合は、必ず `https://` を使用してください。

```yaml
old:                                              # 移行元クラスタ（読み取り専用・パススタイル固定）
  endpoint: "http://10.0.1.10:9000"               # 純粋な http(s)://host:port 形式（認証情報・?query・#fragment 不可）
  access_key: "OLD_ACCESS_KEY"
  secret_key: "OLD_SECRET_KEY"
  region: "us-east-1"                             # デフォルト：us-east-1
  session_token: ""                               # 任意：STS セッショントークン

new:                                              # 移行先クラスタ（読み書き；old.endpoint と異なる必要あり）
  endpoint: "http://10.0.2.20:9000"
  access_key: "NEW_ACCESS_KEY"
  secret_key: "NEW_SECRET_KEY"
  region: "us-east-1"
  session_token: ""

# 移行範囲：バケット名を指定すると単一バケットモード、"" の場合は移行元の全バケットが対象
bucket: ""

# 移行元の書き込み・削除を外部で凍結した後にのみ true を設定（または実行時に --source-frozen を指定）
source_frozen: false

# ジョブごとの専用状態ファイルパス：異なるクラスタ間で状態ファイルを共有しないこと
db_path: "./jobs/cutover-202611/migration.db"
conflict_log: "./jobs/cutover-202611/conflict.log"

# 一時スプールディレクトリと予約上限：
# 小サイズオブジェクトおよび各マルチパートのパートはアップロード前にディスクへスプールされます。
# /tmp が tmpfs（メモリ上のファイルシステム）の場合は、実ディスク上のデータボリュームを指定してください。
spool_dir: "./jobs/cutover-202611/spool"          # 省略時は db_path の親ディレクトリを使用
spool_max_bytes: 1073741824                       # 同時一時ファイル容量の上限（デフォルト：1 GiB）

# 並列数およびマルチパート設定
workers: 16                                       # オブジェクト並列処理数（1〜1024；0 または省略で 16）
multipart_threshold: 52428800                     # このサイズ以上のオブジェクトでマルチパートを使用（デフォルト：50 MiB）
multipart_part_size: 16777216                     # パートサイズ（デフォルト：16 MiB；許容範囲：5 MiB〜5 GiB）
multipart_concurrency: 4                          # 大容量オブジェクト 1 件あたりの並列パート数（1〜64；デフォルト：4）

# 移行元読み取りの合計帯域上限：0 または省略で無制限；20M（10 進）や 20MiB（2 進）表記に対応
rate_limit: 0

# 一覧取得ページング、HTTP レスポンスヘッダータイムアウト、1 リクエストあたりの S3 試行上限
list_max_keys: 100                                # ListObjectsV2 のページサイズ（1〜1000；0 または省略で 100）
response_header_timeout: "60s"                    # HTTP レスポンスヘッダー待機タイムアウト（0 または省略で 60s；最大 1h）
max_attempts: 5                                   # 1 リクエストあたりの最大 S3 試行回数（1〜100；0 または省略で 5）
```

### 設定の優先順位

同じ設定項目が複数のレイヤーで指定された場合、高い方から順に次の優先順位で適用されます。

**CLI フラグ > 環境変数 > YAML ファイル > 組み込みデフォルト値**

たとえば、YAML に `workers: 8` が記述され、環境変数に `WORKERS=32` が設定されており、コマンドラインで `--workers 4` を渡した場合、実際に適用される値は **`4`** になります。

### 設定レイヤーごとの `0` の挙動

自動化スクリプトでの設定ミスを未然に防ぐため、`0` の意味は指定されたレイヤーによって異なります。

| 設定項目 | YAML で省略または `0` | 環境変数で `0` | CLI フラグで `0` |
| :--- | :--- | :--- | :--- |
| `workers` | デフォルト値（`16`） | **エラー**（`>= 1` の整数が必須） | **エラー**（`--workers 0` は拒否） |
| `multipart_concurrency` | デフォルト値（`4`） | **エラー**（`>= 1` の整数が必須） | **エラー** |
| `rate_limit` | **無制限** | **無制限**（YAML の上限を上書き） | **無制限**（`--rate-limit 0`） |
| `list_max_keys` | デフォルト値（`100`） | **エラー**（`1..1000` が必須） | **エラー** |
| `response_header_timeout` | デフォルト値（`60s`） | **エラー**（`> 0` かつ `<= 1h` が必須） | **エラー** |
| `max_attempts` | デフォルト値（`5`） | **エラー**（`1..100` が必須） | **エラー** |
| `multipart_threshold` | デフォルト値（`50 MiB`） | 対応する環境変数なし | 対応する CLI フラグなし |
| `multipart_part_size` | デフォルト値（`16 MiB`） | 対応する環境変数なし | 対応する CLI フラグなし |
| `spool_max_bytes` | デフォルト値（`1 GiB`） | 対応する環境変数なし | 対応する CLI フラグなし |

### 環境変数リファレンス

ディスク上の設定ファイルに認証情報を平文で残したくない場合は、`config.yaml` のキー欄を空にしておき、環境変数から注入できます。

| 環境変数 | 上書き対象 |
| :--- | :--- |
| `OLD_ENDPOINT`, `OLD_AK`, `OLD_SK`, `OLD_REGION`, `OLD_SESSION_TOKEN` | 移行元のエンドポイント、認証キー、リージョン、STS トークン |
| `NEW_ENDPOINT`, `NEW_AK`, `NEW_SK`, `NEW_REGION`, `NEW_SESSION_TOKEN` | 移行先のエンドポイント、認証キー、リージョン、STS トークン |
| `REGION` | 個別のリージョン指定がないエンドポイントに対するフォールバックリージョン |
| `BUCKET` | `bucket`（CLI で明示的に `--bucket ""` を指定すれば全バケットモードへ切り替え可能） |
| `DB_PATH`, `CONFLICT_LOG`, `SPOOL_DIR` | ローカル状態 DB、競合ログ、スプールディレクトリの各パス |
| `WORKERS`, `MULTIPART_CONCURRENCY` | 並列数の整数値（`>= 1`、単位なしの純粋な数値） |
| `RATE_LIMIT` | 移行元読み取りの合計帯域上限（例：`20M`、`50MiB`、`0`） |
| `LIST_MAX_KEYS` | `ListObjectsV2` のページサイズ（`1..1000`、デフォルト `100`） |
| `RESPONSE_HEADER_TIMEOUT` | HTTP レスポンスヘッダー待機タイムアウト（例：`60s`、`5m`；最大 `1h`） |
| `MAX_ATTEMPTS`（または `AWS_MAX_ATTEMPTS`） | 1 リクエストあたりの最大 S3 試行回数（`1..100`、デフォルト `5`） |
| `AWS_CA_BUNDLE` | セルフホスト HTTPS S3 エンドポイント用のカスタム PEM ルート CA バンドル |
| `SOURCE_FROZEN` | `true` または `false`（`source_frozen` と同等） |

---

## 6. サブコマンドと実践ワークフロー

### サブコマンド一覧

| サブコマンド | 用途 | 移行先への書き込み | 並列実行と帯域制限の挙動 |
| :--- | :--- | :--- | :--- |
| `migration list` | 移行元バケット一覧と作成日時（UTC）を表示 | なし | 単一 API 呼び出し；移行元の設定のみ検証 |
| `migration scan` | `ListObjectsV2` で走査し、オブジェクトインベントリを SQLite に永続化 | なし | **シングルスレッド**（S3 ページングトークンが逐次的なため、`--workers` と `--rate-limit` は無効） |
| `migration run` | **推奨**：バケットごとに `scan` → `migrate` を順次実行 | あり（上書きなし） | スキャンはシングルスレッド；コピーには `workers`、`multipart_concurrency`、`rate_limit` を適用 |
| `migration migrate` | **完了済み**スキャンの結果から `pending` および `failed` 行を処理 | あり（上書きなし） | `workers`、`multipart_concurrency`、`rate_limit` を適用 |
| `migration status` | ローカル SQLite からバケット別の進捗カウンターを表示（移行中も安全） | なし（オフライン） | ローカル読み取り専用 |
| `migration diff` | 移行元を列挙し、移行先を HEAD 確認したうえで双方の全文 SHA-256 とメタデータを検証 | なし | `workers` で並列化；**`rate_limit` の制限対象外** |

### グローバルフラグとコマンド固有フラグ

- **グローバルフラグ**：
  - `-c, --config <path>`：YAML 設定ファイルのパス（デフォルト：`config.yaml`）。
  - `--bucket <name>`：対象バケットを上書き指定。`--bucket ""` を指定すると全バケットモードを強制。
  - `--workers <int>`：オブジェクト並列処理数を上書き（`>= 1`）。
  - `--multipart-concurrency <int>`：大容量オブジェクト 1 件あたりの並列パート数を上書き（`>= 1`）。
  - `--rate-limit <rate>`：`run` / `migrate` における移行元読み取りの合計帯域上限を上書き（`0` = 無制限）。
  - `--list-max-keys <int>`：`ListObjectsV2` のページサイズを上書き（`1..1000`、デフォルト `100`）。
  - `--response-header-timeout <duration>`：HTTP レスポンスヘッダー待機タイムアウトを上書き（例：`60s`、`5m`；最大 `1h`）。
  - `--max-attempts <int>`：1 リクエストあたりの最大 S3 試行回数を上書き（`1..100`、デフォルト `5`）。
  - `--source-frozen`：移行元の書き込み・削除を外部で凍結済みであることを宣言。
- **`run` / `migrate` 固有フラグ**：
  - `--strict`：自動ゲートモード。前回の実行分も含め、状態 DB 内に `pending`、`failed`、`conflict`、`skipped` のオブジェクトが 1 件でも残っている場合は非ゼロで終了。
- **`diff` 固有フラグ**：
  - `--extra`：移行先のみに存在するキーおよびバケットも併せて報告（情報表示のみで、これ単体では失敗としない）。
  - `--strict`：移行先のみに存在するバケットやキーも失敗とみなす（自動的に `--extra` を有効化）。
  - `--issues-jsonl <new-path>`：すべての差分を JSON Lines 形式（`bucket`、`key`、`kind`、`detail`）で新規ファイルへ逐次出力。既存ファイルの上書きは拒否。

### 実践的な運用ワークフロー

#### ワークフロー 1：標準的な単一バケットのカットオーバー
```bash
migration run  -c config.yaml --source-frozen --bucket orders-2026 --workers 16 --rate-limit 50M
migration diff -c config.yaml --bucket orders-2026 --workers 32
```

#### ワークフロー 2：数百万オブジェクト規模バケットの 2 フェーズ移行
まずインベントリを取得してオブジェクト総数と所要時間を把握し、計画メンテナンスウィンドウ内でコピーを実行します。
```bash
migration scan    -c config.yaml --bucket lake-raw
migration status  -c config.yaml --bucket lake-raw
migration migrate -c config.yaml --source-frozen --bucket lake-raw --workers 32 --rate-limit 120M
```

#### ワークフロー 3：厳格な CI / 自動カットオーバーゲート
```bash
migration run  -c config.yaml --source-frozen --strict
migration diff -c config.yaml --strict --issues-jsonl ./audit/diff-report.jsonl
```

#### ワークフロー 4：事前ウォームアップ実行＋短時間凍結ウィンドウでの最終同期
`migration` は常駐型のリアルタイムレプリケーションデーモンではありませんが、大規模クラスタでは次の 2 段階方式がよく用いられます。まず破壊的な削除を一時停止した状態で事前ウォームアップ実行を行い、その後完全な凍結ウィンドウに入ってから `migration run -c config.yaml --source-frozen` を再実行します。これにより、変更のない `done` オブジェクトを再コピーすることなく、新規追加・変更されたキーのみを高速に補完でき、そのまま最終の `migration diff` へ進めます。

---

## 7. パフォーマンスチューニング・帯域制限・ディスク設計

### 並列モデルと上限値

単一クラスタに対するピーク時の同時インフライト HTTP リクエスト数は、おおよそ **`workers × multipart_concurrency`** となります（ハードリミット：`workers <= 1024`、`multipart_concurrency <= 64`、かつ `workers × multipart_concurrency <= 4096`）。HTTP トランスポートはコネクションプーリング付きの HTTP/1.1 を使用し、レスポンスヘッダータイムアウトはデフォルト 60 秒（`response_header_timeout` で変更可）、読み書きブロックタイムアウトは `max(90s, response_header_timeout)`（読み取り間のレート制限スリープ時間はタイムアウトとしてカウントされません）、リクエストごとの S3 最大試行回数はデフォルト 5 回（`max_attempts`）、`ListObjectsV2` ページ上限はデフォルト `100`（`list_max_keys`）に設定されています。

| ワークロード / 現象 | 推奨チューニング |
| :--- | :--- |
| **数百万件の小サイズオブジェクト（数 KB〜数 MB）** | `workers` を増やす（`32–64`）、`multipart_concurrency` は `4` のまま維持 |
| **大小さまざまなオブジェクトが混在** | `workers: 16–32`、`multipart_concurrency: 4–8` |
| **少数の数 GB〜TB 級アーカイブ** | `workers` を抑え（`2–8`）、`multipart_concurrency` を上げる（`8–16`） |
| **リバースプロキシ（HAProxy / Nginx）での 503 やタイムアウト** | まず `workers` を削減；大容量ファイルで詰まる場合は `multipart_concurrency` も下げ、プロキシの `maxconn` 以内に収める |
| **特定オブジェクトの不具合切り分け** | 一時的に `--workers 1` で逐次実行し、時系列でログを追跡する |

> [!NOTE]
> `multipart_part_size` の許容範囲は `5 MiB`〜`5 GiB`（デフォルト `16 MiB`）です。単一オブジェクトのパート数が S3 の上限である `10,000` パートを超える場合、ツールはそのオブジェクトに対してパートサイズを自動的に引き上げます。

### 帯域制限と読み取り増幅の考慮

帯域指定のサフィックスは大文字・小文字を区別せず、末尾の `/s` は省略可能で、小数点表記（例：`1.5G`）にも対応します。**10 進の `MB` と 2 進の `MiB` の違いに注意してください。**

| 表記 | 計算式 | バイト / 秒（B/s） |
| :--- | :--- | :--- |
| `20M`, `20MB`, `20MB/s` | `20 × 1000 × 1000` | `20,000,000` |
| `20Mi`, `20MiB`, `20MiB/s` | `20 × 1024 × 1024` | `20,971,520` |
| `500K` / `500KiB` | `500 × 1000` / `500 × 1024` | `500,000` / `512,000` |
| `1G` / `1GiB` | `1000³` / `1024³` | `1,000,000,000` / `1,073,741,824` |
| `0` または省略 | — | **無制限** |

**実トラフィックの増幅率を踏まえた見積もり**：
- **小サイズオブジェクト（`< 50 MiB`）**：移行元読み取り 1 回（制限対象）→ 移行先アップロード 1 回 → 移行先からの検証読み戻し 1 回。
- **マルチパートオブジェクト（`>= 50 MiB`）**：レンジ指定のパート読み取り 1 回＋コミット前のシーケンシャルな移行元ダイジェスト計算読み取り 1 回（**移行元読み取りは合計約 2 倍、いずれも `rate_limit` の対象**）→ 移行先アップロード 1 回 → 移行先からの検証読み戻し 1 回。
- 移行先へのアップロード、移行先からの検証読み戻し、および `migration diff`（双方の全文を読み取り）は **`rate_limit` の対象外**です。移行実行ホストが移行元・移行先の通信で単一 NIC を共有している場合は、`rate_limit` を NIC 総帯域の 30〜40% 程度に設定することを目安にしてください。

### スプールディスクの設計（`spool_dir` と `spool_max_bytes`）

処理中の小サイズオブジェクト本体およびマルチパートの各パートは、いったん `spool_dir` 配下の一時ファイルに書き出され、転送完了後ただちに削除されます。
- `spool_max_bytes`（デフォルト：`1 GiB`）は、1 回の移行実行内で同時に確保できる一時ファイル容量の合計上限です（超過検知のため、1 ファイルあたり 1 バイト余分に予約されます）。
- 分割されない単一オブジェクト（`< multipart_threshold`）または単一パート（`multipart_part_size`）のサイズが `spool_max_bytes` を上回る場合、そのオブジェクトは即座に失敗します。`multipart_threshold` や `multipart_part_size` を引き上げる際は、併せて `spool_max_bytes` も大きくしてください。
- `SIGKILL` や電源断によって取り残された孤立一時ファイルは、プロセス内のメモリ上限カウンターには計上されません。`spool_dir` には十分な空き容量を持つ専用ディスクを割り当て、稼働中の移行プロセスがないことを確認したうえで残留ファイルを清掃してください。

---

## 8. 中断からの再開・オブジェクトライフサイクル・競合調査

### シグナル処理とリカバリ

- **1 回目の `SIGINT`（`Ctrl+C`）または `SIGTERM`**：グレースフルシャットダウンを開始します。新規ジョブの払い出しを停止し、インフライト中のリクエストをキャンセルし、進行中のマルチパートセッションに対して `AbortMultipartUpload` を呼び出したうえで、完了分の SQLite コミットをフラッシュして終了コード `1` で終了します。
- **2 回目の `SIGINT` または `SIGTERM`**：終了コード `130` で即時強制終了します。強制終了や電源障害に備え、移行先クラスタ側で未完了マルチパートアップロードを N 日後に自動削除する S3 ライフサイクルルールを設定しておくことを推奨します。
- **再開（レジューム）**：`migration migrate -c config.yaml --source-frozen` を実行（または `migration run` を再実行）します。完了済み（`done`）・`conflict`・`skipped` の行はスキップされ、`pending` および `failed` のオブジェクトのみがオブジェクト単位で再試行されます。

### オブジェクト状態遷移（ステートマシン）

```mermaid
stateDiagram-v2
    [*] --> pending: scan が新規または変更済みの移行元オブジェクトを検出
    pending --> done: アップロードと SHA-256 検証が完了 / 移行先と完全一致
    pending --> conflict: 移行先に同名キーが存在しサイズ・SHA-256・メタデータが不一致
    pending --> skipped: 移行元 GET が確実に 404 NoSuchKey を返却
    pending --> failed: タイムアウト・キャンセル・移行元の変更・ダイジェスト不一致
    failed --> done: migrate の再実行で成功
    failed --> conflict: migrate の再実行で移行先の不一致を検出
    failed --> pending: 再スキャンでインベントリを更新
    skipped --> pending: 後続の scan でキーが再出現
```

| 状態 | 意味 |
| :--- | :--- |
| `pending` | SQLite インベントリに記録され、コピー待ちの状態。 |
| `done` | アップロード後に移行先からの全文 SHA-256 とメタデータ読み戻し検証を通過した状態、または既存の移行先オブジェクトが双方で完全一致と確認された状態。 |
| `conflict` | 移行先に同名キーが存在し（アトミックな `If-None-Match: *` の競合発生後を含む）、サイズ・SHA-256 ダイジェスト・保持対象メタデータのいずれかが異なる状態。**移行先のオブジェクトは変更せずそのまま維持**し、`conflict.log` へ記録。 |
| `skipped` | 移行元への完全な `GET` リクエストが確実に `404 NoSuchKey` を返した場合にのみ付与。キャンセル・タイムアウト・`NoSuchUpload` 中断などは安全に再試行できるよう `failed` 扱いとなる。 |
| `failed` | ネットワークエラー・タイムアウト、スキャンからコピー間の移行元 ETag 変化、または検証不一致。詳細な原因は SQLite の `objects.last_error` カラムに保存。 |

### 状態ファイルと `conflict.log` のフォーマット

- **単一バケットモードと全バケットモードの命名規則**：
  - 単一バケット：指定された `db_path`（例：`migration.db`）および `conflict_log`（例：`conflict.log`）をそのまま使用します。
  - 全バケット（`bucket: ""`）：設定されたベース名を維持しつつバケット名を付与します（例：`./state/job1.db` → `./state/job1-photos.db`、`./state/job1-logs.db`）。
- **クラスタ識別子のバインドとロックファイル**：各データベースには、バケット名と正規化された移行元・移行先エンドポイントが永続的に紐付けられ、専用の `.lock` ファイルによって同時書き込みから保護されます（読み取り専用の `status` コマンドは移行実行中でも並行して実行できます）。ジョブ実行中に `.db`、`.db-wal`、`.db-shm`、`.db.lock` を削除しないでください。
- **`conflict.log` のフォーマット**：RFC3339 UTC タイムスタンプを用いたタブ区切り形式です（制御文字・バックスラッシュ・先頭の引用符を含むオブジェクトキーは Go 文字列リテラル形式でクォートされます）。
  ```text
  <オブジェクトキー>	<移行元 LastModified>	<移行先 LastModified>
  ```

---

## 9. 終了コードとトラブルシューティング FAQ

### 終了コード

| コード | 意味 |
| :--- | :--- |
| `0` | 転送エラーおよび検証エラーなしで正常終了（※`--strict` 未指定時は、`conflict` や `skipped` 行があっても `0` を返します） |
| `1` | 設定・フラグ不正、`--source-frozen` 未指定、未完了のスキャン、オブジェクトコピー失敗、`status` 実行時の状態 DB 不在、`diff` での差分・エラー検出、`--strict` ゲート失敗、またはグレースフルシャットダウンによる中断 |
| `130` | 2 回目の `SIGINT` / `SIGTERM` による即時強制終了 |

### よくあるエラーと対処法

| エラー / 現象 | 原因と対処法 |
| :--- | :--- |
| `migration requires frozen source writes and deletes...` | 移行元の凍結確認が宣言されていません。外部で移行元の書き込み・削除を停止したうえで、`--source-frozen` を指定するか `source_frozen: true` を設定してください。 |
| `migration requires an existing completed scan; run scan or run first` | 完了済みのスキャン世代が存在しない状態（DB 不在または前回の `scan` が途中中断）で `migrate` が実行されました。`scan` を最後まで完了させるか、`run` を使用してください。 |
| `no state DBs found; run scan first` | スキャン実行前に `status` を実行したか、誤った `db_path` を参照しています。`-c` の設定ファイルを確認し、先に `scan` を実行してください。 |
| `state DB ... is in use by another writer` | 別の `migration` プロセスがこの状態 DB の排他書き込みロックを保持しています。1 つの状態ファイルに対して書き込みプロセスが 1 つだけになるよう確認してください。 |
| `state ... bound to "...", expected "..."` またはエンドポイント不一致 | 別バケット・別クラスタに紐付いた状態 DB（または処理済み行を含む旧形式の未バインド DB）を再利用しています。新しいジョブには別の新しい状態ディレクトリを指定してください。 |
| `workers must be >= 1` / `env WORKERS="..." is not an integer` | `WORKERS` または `--workers` に `0`・負数、あるいは `20M` のような帯域表記が指定されています。帯域制限には `--rate-limit 20M` または `RATE_LIMIT=20M` を使用してください。 |
| `concurrency exceeds resource limits` | 並列数の安全上限（`workers <= 1024`、`multipart_concurrency <= 64`、積 `<= 4096`）を超過しています。どちらか一方または両方の値を引き下げてください。 |
| `multipart_part_size must be >= 5242880 (5 MiB)` | S3 仕様では最終パート以外を 5 MiB 未満にできません。デフォルトの `16777216`（16 MiB）以上を指定してください。 |
| `spool_max_bytes` の上限超過でオブジェクトが失敗する | 分割されない単一オブジェクトまたは単一パートが `spool_max_bytes`（デフォルト 1 GiB）を超えています。`spool_max_bytes` を増やすか、`multipart_part_size` / `multipart_threshold` を小さくしてください。 |
| `--workers` を増やしても `scan` が速くならない | 正常な仕様です。`ListObjectsV2` のページングは本質的に逐次処理となります。`--workers` はコピーと `diff` を高速化します。 |
| `ListObjectsV2 ... net/http: timeout awaiting response headers` | 低速 HDD、数百万件の小ファイル・削除マーカー、またはプロキシ経由での深い一覧走査により `response_header_timeout` を超過しています。`--list-max-keys` を下げ（例：`20`〜`50`）、`--response-header-timeout`（例：`5m`）と `--max-attempts`（例：`10`）を引き上げ、健全な移行元ストレージノードへ直接接続してください。 |
| `--rate-limit` を指定しているのに `diff` 実行時の帯域消費が高い | 正常な仕様です。`rate_limit` は `run` / `migrate` の移行元読み取りのみを制限します。`diff` は双方のオブジェクト本体をフルスピードで読み取るため、オフピーク時間帯に実施してください。 |
| `create diff JSONL: ... file exists` | `--issues-jsonl` は既存の監査ファイルの上書きを拒否します。存在しない新しい出力ファイルパスを指定してください。 |
