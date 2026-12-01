# RustFS Migration

[English](README.md) | [Français](README_FR.md) | [Italiano](README_IT.md) | **Deutsch** | [Español](README_ES.md) | [简体中文](README_ZH.md) | [日本語](README_JA.md) | [한국어](README_KO.md)

`migration` ist ein sicheres CLI-Werkzeug für die unidirektionale Migration zwischen S3-kompatiblen Objektspeicher-Clustern (wie RustFS und MinIO). Es kopiert die aktuellen Objektstände per Path-Style-Adressierung aus einem Quellcluster (`old`) in einen Zielcluster (`new`) – abgesichert durch lokale SQLite-Checkpoints und eine vollständige Inhaltsprüfung.

Das Werkzeug basiert auf vier strikten Sicherheitsgarantien:

- **Kein Überschreiben**: Jeder Schreibabschluss auf dem Zielcluster sendet den atomaren Header `If-None-Match: *` – sowohl bei `PutObject` als auch bei `CompleteMultipartUpload`. Existiert ein Objektschlüssel auf dem Ziel bereits, werden Objektinhalt und erhaltene Metadaten beider Seiten per SHA-256 verglichen: Identische Objekte erhalten den Zustand `done`, abweichende Objekte werden in `conflict.log` protokolliert und unangetastet belassen.
- **Kein Löschen**: Das Werkzeug ruft niemals `DeleteObject` oder `CopyObject` auf. Bei einem fehlgeschlagenen Multipart-Upload wird ausschließlich die laufende, unvollständige Upload-Sitzung abgebrochen (`AbortMultipartUpload`).
- **Wiederaufnahme nach Abbruch**: Objektinventar und objektbezogene Zustände werden dauerhaft in einer lokalen SQLite-Zustandsdatenbank (WAL-Modus mit exklusiver Schreibsperre) gesichert. Per `Ctrl+C` lässt sich der Vorgang geordnet stoppen und später fortsetzen, ohne bereits abgeschlossene Objekte erneut hochzuladen.
- **Vollständige SHA-256-Rückleseprüfung**: Neu geschriebene Objekte werden vom Zielcluster zurückgelesen und Byte für Byte gegen die SHA-256-Prüfsumme der Quelle sowie die erhaltenen Metadaten verifiziert – statt sich auf clusterübergreifende ETags zu verlassen.

> [!IMPORTANT]
> **Verhängen Sie vor dem Scan extern eine Schreib- und Löschsperre für die Quelle und halten Sie diese bis zur abschließenden `diff`-Prüfung und Produktionsumstellung (Cutover) aufrecht** – einschließlich anwendungsseitiger Löschvorgänge und Bucket-Lifecycle-Ablaufregeln. Pausieren Sie geschäftliche Löschungen von Inventarschlüsseln auch auf dem Zielcluster oder koordinieren Sie diese über Tombstones. `--source-frozen` (bzw. `source_frozen: true`) ist lediglich eine Bestätigung durch die Betriebsverantwortlichen und setzt keine serverseitige S3-Sperre. Vergewissern Sie sich vor dem Produktiveinsatz, dass die eingesetzte Version Ihres Zielspeichers den atomaren Header `If-None-Match: *` tatsächlich durchsetzt.

## Dokumentation

- **[Benutzerhandbuch (Deutsch)](docs/MANUAL_DE.md)** — Vollständiges Betriebshandbuch zu IAM-Richtlinien, Installation, Performance-Tuning, Bandbreitenbegrenzung, Zustandslebenszyklus und Fehlerbehebung.
- [Architektur & Design (Englisch)](docs/DESIGN.md) · [Historischer Audit (2026-10-29)](docs/AUDIT-2026-10-29.md) · [Korrektur-Validierung](docs/FIXES-2026-10-29.md) · [Nachtest-Protokoll](docs/RETEST-2026-10-29.md)

## Installation

Laden Sie vorkompilierte Pakete von [GitHub Releases](https://github.com/rustfs/migration/releases) oder aus den [CI/CD-Artefakten](https://github.com/rustfs/migration/actions/workflows/ci-cd.yml) herunter und prüfen Sie vor der Installation die zugehörigen `.sha256`-Prüfsummen:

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
- **Linux-Einzelbinary / `.tar.gz`**: `migration-linux-amd64(.tar.gz)` / `migration-linux-arm64(.tar.gz)`
- **Windows (`amd64`)**: `migration-windows-amd64.zip` / `migration-windows-amd64.exe`
- **Aus dem Quellcode bauen** (Go 1.26+, reine Go-SQLite-Implementierung, kein CGO erforderlich):
  ```bash
  git clone https://github.com/rustfs/migration.git
  cd migration
  CGO_ENABLED=0 go build -trimpath -o bin/migration .
  ```

Die `.deb`- und `.rpm`-Pakete installieren `/usr/bin/migration` sowie eine Beispielkonfiguration unter `/etc/rustfs-migration/config.example.yaml`.

## Schnellstart

```bash
# 1. Isoliertes Arbeitsverzeichnis anlegen und Konfigurationsdatei absichern
mkdir -p ./jobs/cutover-01/spool
cp config.example.yaml ./jobs/cutover-01/config.yaml
chmod 600 ./jobs/cutover-01/config.yaml
# ./jobs/cutover-01/config.yaml mit Quell-/Ziel-Endpunkten, Zugangsdaten und Zustandspfaden bearbeiten

# 2. Konnektivität zur Quelle prüfen (rein lesend)
migration list -c ./jobs/cutover-01/config.yaml

# 3. Nach externer Schreib- und Löschsperre der Quelle scannen und Objekte kopieren
migration run -c ./jobs/cutover-01/config.yaml --source-frozen --workers 16 --rate-limit 30M

# 4. Fortschrittszähler in der lokalen SQLite-Datenbank prüfen (offline, ohne S3-Aufrufe)
migration status -c ./jobs/cutover-01/config.yaml

# 5. Vollständige SHA-256- und Metadatenprüfung ausführen, solange beide Cluster ruhen
migration diff -c ./jobs/cutover-01/config.yaml --workers 32
```

Nehmen Sie den Quellcluster keinesfalls allein deshalb außer Betrieb, weil `migration run` mit Exit-Code `0` beendet wurde. Prüfen Sie in `status`, dass `FAILED=0` und `PENDING=0` gelten, werten Sie sämtliche `CONFLICT`- und `SKIPPED`-Objekte aus und setzen Sie vor der Produktionsumstellung (Cutover) einen fehlerfreien Lauf von `migration diff` voraus.

## Konfigurationsübersicht

```yaml
old:                                    # Quellcluster (nur lesend)
  endpoint: "https://old.example.com"
  access_key: "OLD_AK"
  secret_key: "OLD_SK"
  region: "us-east-1"
  session_token: ""                     # Optionales temporäres STS-Token

new:                                    # Zielcluster (Lese-/Schreibzugriff; benötigt s3:CreateBucket bei fehlenden Buckets)
  endpoint: "https://new.example.com"
  access_key: "NEW_AK"
  secret_key: "NEW_SK"
  region: "us-east-1"
  session_token: ""

bucket: ""                              # Leer = alle Quell-Buckets; Bucket-Name = Einzel-Bucket-Modus
source_frozen: false                    # Erst auf true setzen, wenn Schreib-/Löschzugriffe extern gesperrt sind
db_path: "./jobs/cutover-01/migration.db"
conflict_log: "./jobs/cutover-01/conflict.log"
spool_dir: "./jobs/cutover-01/spool"    # Standardmäßig das Verzeichnis von db_path
spool_max_bytes: 1073741824             # 1 GiB Budget für gleichzeitige temporäre Dateien

workers: 16                             # Parallele Objekte (1..1024; 0 oder weggelassen = 16)
multipart_threshold: 52428800           # 50 MiB
multipart_part_size: 16777216           # 16 MiB (zulässig: 5 MiB..5 GiB)
multipart_concurrency: 4                # Parallele Parts pro großem Objekt (1..64; Produkt <= 4096)
rate_limit: 0                           # Gesamt-Leselimit für die Quelle (z. B. 20M oder 20MiB; 0 = unbegrenzt)
list_max_keys: 100                      # ListObjectsV2-Seitengröße (1..1000; 0 oder weggelassen = 100)
response_header_timeout: "60s"          # HTTP-Response-Header-Timeout (0 oder weggelassen = 60s, max. 1h)
max_attempts: 5                         # Maximale S3-Versuche pro Anfrage (1..100; 0 oder weggelassen = 5)
```

- **Strikte Validierung**: Unbekannte YAML-Schlüssel und YAML-Dateien mit mehreren Dokumenten führen bereits beim Start zum Abbruch. Endpunkt-URLs müssen reine `http://`- oder `https://`-Adressen ohne eingebettete Zugangsdaten, Query-Strings oder `#`-Fragmente sein.
- **Rangfolge**: `CLI-Flags > Umgebungsvariablen > YAML > Integrierte Standardwerte`.
- **Umgebungsvariablen**: `OLD_ENDPOINT`, `OLD_AK`, `OLD_SK`, `OLD_REGION`, `OLD_SESSION_TOKEN`, `NEW_ENDPOINT`, `NEW_AK`, `NEW_SK`, `NEW_REGION`, `NEW_SESSION_TOKEN`, `REGION`, `BUCKET`, `DB_PATH`, `CONFLICT_LOG`, `SPOOL_DIR`, `WORKERS`, `MULTIPART_CONCURRENCY`, `RATE_LIMIT`, `LIST_MAX_KEYS`, `RESPONSE_HEADER_TIMEOUT`, `MAX_ATTEMPTS` (oder `AWS_MAX_ATTEMPTS`), `SOURCE_FROZEN`, `AWS_CA_BUNDLE`.

Ausführliche Informationen zur Bedeutung von `0`-Werten, zur Einheitenumrechnung (`20M` dezimal vs. `20MiB` binär) sowie zur Platten- und Bandbreitenplanung finden Sie im [Benutzerhandbuch](docs/MANUAL_DE.md).

## Befehle

| Befehl | Beschreibung | Schreibt auf Ziel |
| :--- | :--- | :--- |
| `migration list` | Alle Quell-Buckets samt Erstellungszeitpunkt (UTC) auflisten | Nein |
| `migration scan` | Single-Threaded-Inventarisierung per `ListObjectsV2` in lokale SQLite-DB | Nein |
| `migration run` | **Empfohlen**: Scannen und anschließend `pending`-/`failed`-Objekte kopieren | Ja (bedingt, überschreibt nie) |
| `migration migrate` | `pending`-/`failed`-Objekte auf Basis eines abgeschlossenen Scans kopieren | Ja (bedingt, überschreibt nie) |
| `migration status` | Fortschrittszähler pro Bucket aus lokaler SQLite-DB ausgeben (im laufenden Betrieb sicher) | Nein |
| `migration diff` | Buckets, Größen, erhaltene Metadaten und vollständige SHA-256-Prüfsummen abgleichen | Nein (liest beide Inhalte; ungedrosselt) |

Wichtige Optionen:
- `--strict` bei `run` / `migrate`: Bricht mit Fehler ab, wenn noch Objekte im Zustand `pending`, `failed`, `conflict` oder `skipped` verbleiben (einschließlich früherer Läufe).
- `--extra` bei `diff`: Meldet zusätzlich Schlüssel, die ausschließlich auf dem Ziel existieren (rein informativ; führt allein nicht zum Fehlschlag).
- `--strict` bei `diff`: Bewertet auch zielseitige Zusatz-Buckets oder -Schlüssel als Fehler.
- `--issues-jsonl <neuer-Pfad>` bei `diff`: Schreibt jede Abweichung (`bucket`, `key`, `kind`, `detail`) fortlaufend als JSON Lines in eine neue Datei, ohne bestehende Dateien zu überschreiben.

## Migrationsumfang

- **Wird migriert**: Aktueller Objektinhalt, `Content-Type` (wird bei Fehlen auf `application/octet-stream` normalisiert), `Cache-Control`, `Content-Disposition`, `Content-Encoding`, `Content-Language`, `Expires` sowie benutzerdefinierte Metadaten `x-amz-meta-*`.
- **Wird nicht migriert**: Versionshistorie, Delete Marker, Objekt-Tags, ACLs, Storage Class, quellseitige SSE-Parameter, Object Lock / Aufbewahrungsfristen (Retention) / Legal Hold, Bucket-Richtlinien, CORS und Lifecycle-Regeln.

## Tests

```bash
go test ./...
go test -race ./...
go vet ./...

# Optional: Verifikation im Echtbetrieb gegen zwei isolierte lokale RustFS-Instanzen:
python3 scripts/audit-local-rustfs.py \
  --rustfs-binary /absolute/path/to/rustfs --expect-version 1.0.4
```

## Lizenz

Veröffentlicht unter der [Apache License 2.0](LICENSE). Copyright 2024–2026 RustFS, Inc.
