# RustFS Migration

[English](README.md) | [Français](README_FR.md) | [Italiano](README_IT.md) | [Deutsch](README_DE.md) | [Español](README_ES.md) | [简体中文](README_ZH.md) | **日本語** | [한국어](README_KO.md)

`migration` は、RustFS や MinIO などの S3 互換オブジェクトストレージクラスタ向けに設計された、安全な片方向移行 CLI です。パススタイル（Path-Style）アドレッシング、ローカル SQLite によるチェックポイント管理、および全文（フルボディ）検証を組み合わせ、移行元クラスタ（`old`）の現行オブジェクトを移行先クラスタ（`new`）へ確実にコピーします。

以下の 4 つの厳格な安全保証を中核に設計されています。

- **上書き防止（Never overwrites）**：移行先へのすべてのコミット（`PutObject` および `CompleteMultipartUpload`）で、アトミックな `If-None-Match: *` ヘッダーを付与します。移行先に同名キーがすでに存在する場合は、双方のオブジェクト本体と保持対象メタデータを SHA-256 で照合し、一致すれば `done` と記録します。内容が異なる場合は `conflict.log` へ記録し、移行先のオブジェクトには一切手を付けません。
- **非削除（Never deletes）**：`DeleteObject` および `CopyObject` は一切呼び出しません。マルチパートアップロードが途中で失敗した場合も、自身の進行中アップロードセッションのみを中断（`AbortMultipartUpload`）します。
- **中断からの再開（レジューム）**：オブジェクトのインベントリとオブジェクト単位の処理状態は、ローカルの SQLite データベース（WAL モード＋排他書き込みロック）に永続化されます。`Ctrl+C` で安全に停止し、後から再開しても完了済みオブジェクトを再アップロードすることはありません。
- **全文 SHA-256 検証**：クラスタ間で信頼できない ETag に依存せず、新たに書き込んだオブジェクトを移行先から読み戻し、移行元の SHA-256 ダイジェストおよび保持対象メタデータとバイト単位で照合します。

> [!IMPORTANT]
> **スキャン開始前に移行元の書き込み・削除を外部で凍結し、最終的な `diff` 検証とカットオーバーが完了するまで凍結状態を維持してください**（アプリケーションによる削除やバケットのライフサイクル期限切れ削除も含みます）。移行先クラスタ側でも、移行インベントリに含まれるキーに対する業務削除は一時停止するか、アプリケーション層のトゥームストーン（論理削除）で調整してください。`--source-frozen`（または `source_frozen: true`）は運用者による確認宣言であり、S3 側をリモートでロックする機能ではありません。本番実行前に、移行先ストレージのバージョンがアトミックな `If-None-Match: *` を確実にサポートしていることを検証してください。

## ドキュメント

- **[ユーザーマニュアル（日本語）](docs/MANUAL_JA.md)** — IAM ポリシー例、インストール手順、パラメーター調整、帯域制限、オブジェクト状態遷移、トラブルシューティングを網羅した本番運用ハンドブックです。
- [アーキテクチャと設計（英語）](docs/DESIGN.md) · [監査レポート（2026-10-29）](docs/AUDIT-2026-10-29.md) · [修正検証記録](docs/FIXES-2026-10-29.md) · [再テスト記録](docs/RETEST-2026-10-29.md)

## インストール

[GitHub Releases](https://github.com/rustfs/migration/releases) または [CI/CD ビルド成果物](https://github.com/rustfs/migration/actions/workflows/ci-cd.yml) からビルド済みパッケージをダウンロードし、インストール前に同梱の `.sha256` チェックサムを検証してください。

- **Debian / Ubuntu（`.deb`）**：`rustfs-migration_0.3.0_amd64.deb` / `rustfs-migration_0.3.0_arm64.deb`
  ```bash
  sha256sum -c rustfs-migration_0.3.0_amd64.deb.sha256
  sudo dpkg -i rustfs-migration_0.3.0_amd64.deb
  ```
- **RHEL / Rocky / AlmaLinux / CentOS（`.rpm`）**：`rustfs-migration-0.3.0-1.x86_64.rpm` / `rustfs-migration-0.3.0-1.aarch64.rpm`
  ```bash
  sha256sum -c rustfs-migration-0.3.0-1.x86_64.rpm.sha256
  sudo rpm -Uvh rustfs-migration-0.3.0-1.x86_64.rpm
  ```
- **Linux スタンドアロンバイナリ / `.tar.gz`**：`migration-linux-amd64(.tar.gz)` / `migration-linux-arm64(.tar.gz)`
- **Windows（`amd64`）**：`migration-windows-amd64.zip` / `migration-windows-amd64.exe`
- **ソースからのビルド**（Go 1.26 以上、ピュア Go 製 SQLite 採用のため CGO 不要）：
  ```bash
  git clone https://github.com/rustfs/migration.git
  cd migration
  CGO_ENABLED=0 go build -trimpath -o bin/migration .
  ```

`.deb` および `.rpm` パッケージでは、実行ファイルが `/usr/bin/migration` に、サンプル設定ファイルが `/etc/rustfs-migration/config.example.yaml` にインストールされます。

## クイックスタート

```bash
# 1. 移行ジョブ専用の作業ディレクトリを作成し、設定ファイルの権限を保護する
mkdir -p ./jobs/cutover-01/spool
cp config.example.yaml ./jobs/cutover-01/config.yaml
chmod 600 ./jobs/cutover-01/config.yaml
# ./jobs/cutover-01/config.yaml を編集し、移行元・移行先のエンドポイント、認証キー、状態ファイルパスを設定する

# 2. 移行元への疎通を確認する（読み取り専用）
migration list -c ./jobs/cutover-01/config.yaml

# 3. 外部で移行元の書き込み・削除を凍結した後、スキャンとコピーを実行する
migration run -c ./jobs/cutover-01/config.yaml --source-frozen --workers 16 --rate-limit 30M

# 4. ローカル SQLite の進捗カウンターを確認する（オフライン動作・S3 への通信なし）
migration status -c ./jobs/cutover-01/config.yaml

# 5. 双方のクラスタを静止状態に保ったまま、全文 SHA-256 とメタデータを検証する
migration diff -c ./jobs/cutover-01/config.yaml --workers 32
```

`migration run` が終了コード `0` で完了したことだけを根拠に移行元クラスタを廃止しないでください。カットオーバー前に、`migration status` で `FAILED=0` および `PENDING=0` であることを確認し、`CONFLICT` や `SKIPPED` の対象オブジェクトをすべて精査したうえで、`migration diff` が差分なしで完了することを必須条件としてください。

## 設定の概要

```yaml
old:                                    # 移行元クラスタ（読み取り専用）
  endpoint: "https://old.example.com"
  access_key: "OLD_AK"
  secret_key: "OLD_SK"
  region: "us-east-1"
  session_token: ""                     # 任意：STS 一時セッショントークン

new:                                    # 移行先クラスタ（読み書き；バケット自動作成には s3:CreateBucket が必要）
  endpoint: "https://new.example.com"
  access_key: "NEW_AK"
  secret_key: "NEW_SK"
  region: "us-east-1"
  session_token: ""

bucket: ""                              # 空文字 = 移行元の全バケット対象；バケット名指定で単一バケットモード
source_frozen: false                    # 外部で書き込み・削除を凍結した後にのみ true を設定
db_path: "./jobs/cutover-01/migration.db"
conflict_log: "./jobs/cutover-01/conflict.log"
spool_dir: "./jobs/cutover-01/spool"    # 省略時は db_path と同じディレクトリを使用
spool_max_bytes: 1073741824             # 同時一時ファイル容量の上限（デフォルト：1 GiB）

workers: 16                             # オブジェクト並列処理数（1〜1024；0 または省略で 16）
multipart_threshold: 52428800           # マルチパートアップロードのしきい値（デフォルト：50 MiB）
multipart_part_size: 16777216           # パートサイズ（デフォルト：16 MiB、許容範囲：5 MiB〜5 GiB）
multipart_concurrency: 4                # 大容量オブジェクト 1 件あたりの並列パート数（1〜64；workers との積 <= 4096）
rate_limit: 0                           # 移行元読み取りの合計帯域上限（例：20M、20MiB；0 = 無制限）
list_max_keys: 100                      # ListObjectsV2 ページサイズ上限（1〜1000；0 または省略で 100）
response_header_timeout: "60s"          # HTTP レスポンスヘッダータイムアウト（0 または省略で 60s、上限 1h）
max_attempts: 5                         # リクエストごとの S3 最大試行回数（1〜100；0 または省略で 5）
```

- **厳格な構文検証**：未知の YAML キーや複数ドキュメントを含む YAML ファイルは起動時に即座にエラーとなります。エンドポイント URL には、埋め込み認証情報・クエリ文字列・`#` フラグメントを含まない純粋な `http://` または `https://` URL のみ指定できます。
- **設定の優先順位**：`CLI フラグ > 環境変数 > YAML > 組み込みデフォルト値`
- **環境変数**：`OLD_ENDPOINT`、`OLD_AK`、`OLD_SK`、`OLD_REGION`、`OLD_SESSION_TOKEN`、`NEW_ENDPOINT`、`NEW_AK`、`NEW_SK`、`NEW_REGION`、`NEW_SESSION_TOKEN`、`REGION`、`BUCKET`、`DB_PATH`、`CONFLICT_LOG`、`SPOOL_DIR`、`WORKERS`、`MULTIPART_CONCURRENCY`、`RATE_LIMIT`、`LIST_MAX_KEYS`、`RESPONSE_HEADER_TIMEOUT`、`MAX_ATTEMPTS`（または `AWS_MAX_ATTEMPTS`）、`SOURCE_FROZEN`、`AWS_CA_BUNDLE`

設定レイヤーごとの `0` の扱い、単位換算（10 進の `20M` と 2 進の `20MiB` の違い）、ディスク容量や帯域の見積もりについては、[ユーザーマニュアル](docs/MANUAL_JA.md)を参照してください。

## コマンド一覧

| コマンド | 説明 | 移行先への書き込み |
| :--- | :--- | :--- |
| `migration list` | 移行元の全バケットと作成日時（UTC）を一覧表示 | なし |
| `migration scan` | シングルスレッドの `ListObjectsV2` でインベントリをローカル SQLite に記録 | なし |
| `migration run` | **推奨**：スキャン後、`pending` / `failed` オブジェクトをコピー | あり（条件付き書き込み・上書きなし） |
| `migration migrate` | 完了済みスキャンの状態から `pending` / `failed` オブジェクトをコピー | あり（条件付き書き込み・上書きなし） |
| `migration status` | ローカル SQLite からバケット別の進捗カウンターを表示（移行実行中も安全に実行可） | なし |
| `migration diff` | バケット構成・サイズ・保持対象メタデータ・全文 SHA-256 を検証 | なし（双方の本体を読み取り・帯域制限対象外） |

主なフラグ：
- `run` / `migrate` の `--strict`：前回の実行分も含め、`pending`、`failed`、`conflict`、`skipped` のオブジェクトが 1 件でも残っている場合に失敗（非ゼロ終了）とします。
- `diff` の `--extra`：移行先のみに存在するキーも追加報告します（情報提供のみであり、これ単体では失敗しません）。
- `diff` の `--strict`：移行先のみに存在するバケットやキーがある場合も失敗として扱います。
- `diff` の `--issues-jsonl <new-path>`：検出されたすべての差分（`bucket`、`key`、`kind`、`detail`）を新規 JSON Lines ファイルへ逐次書き出します（既存ファイルの上書きは拒否します）。

## 移行対象の範囲

- **移行対象**：オブジェクトの現行バージョン本体、`Content-Type`（未設定時は `application/octet-stream` に正規化）、`Cache-Control`、`Content-Disposition`、`Content-Encoding`、`Content-Language`、`Expires`、および `x-amz-meta-*` ユーザーメタデータ。
- **移行対象外**：バージョン履歴、削除マーカー、オブジェクトタグ、ACL、ストレージクラス、移行元の SSE パラメーター、Object Lock / リテンション / リーガルホールド、バケットポリシー、CORS、ライフサイクルルール。

## テスト

```bash
go test ./...
go test -race ./...
go vet ./...

# 任意：隔離された 2 台のローカル RustFS インスタンスに対する実機検証
python3 scripts/audit-local-rustfs.py \
  --rustfs-binary /absolute/path/to/rustfs --expect-version 1.0.4
```

## ライセンス

[Apache License 2.0](LICENSE) の下で提供されています。Copyright 2024–2026 RustFS, Inc.
