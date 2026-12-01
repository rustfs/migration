# RustFS Migration – Benutzerhandbuch

[English](MANUAL.md) | [Français](MANUAL_FR.md) | [Italiano](MANUAL_IT.md) | **Deutsch** | [Español](MANUAL_ES.md) | [简体中文](MANUAL_ZH.md) | [日本語](MANUAL_JA.md) | [한국어](MANUAL_KO.md)

← Zurück zur [README](../README_DE.md)

`migration` ist ein sicheres Werkzeug für die unidirektionale Offline- und Cutover-Migration zwischen S3-kompatiblen Objektspeicher-Clustern (wie RustFS und MinIO). Es kopiert aktuelle Objektstände aus einem Quellcluster (`old`) in einen Zielcluster (`new`), ohne jemals vorhandene Daten zu überschreiben oder zu löschen.

Das Design beruht auf vier betrieblichen Sicherheitsgarantien:

- **Kein Überschreiben**: Jeder Objektabschluss auf dem Zielcluster sendet einen atomaren Header `If-None-Match: *` (`PutObject` und `CompleteMultipartUpload`). Existiert ein Objektschlüssel auf dem Ziel bereits, liest das Werkzeug beide Objektinhalte ein und vergleicht vollständige SHA-256-Prüfsummen sowie erhaltene Metadaten: Identische Objekte erhalten den Zustand `done`, abweichende Objekte werden in `conflict.log` protokolliert und unangetastet belassen.
- **Kein Löschen**: Das Werkzeug ruft niemals `DeleteObject` oder `CopyObject` auf. Schlägt ein Multipart-Upload während der Übertragung fehl, wird ausschließlich diese unvollständige Upload-Sitzung abgebrochen (`AbortMultipartUpload`).
- **Unterbrechungssichere Wiederaufnahme**: Das Objektinventar und alle objektbezogenen Zustände werden pro Bucket in einer lokalen SQLite-Zustandsdatenbank (WAL-Modus mit exklusiver Schreibsperre) persistiert. Dadurch sind saubere Unterbrechungen und eine objektgenaue Wiederaufnahme nach Abbruch jederzeit möglich.
- **End-to-End-Integritätsprüfung**: Jedes neu hochgeladene Objekt wird vom Zielcluster zurückgelesen, um exakte Größe, vollständige SHA-256-Prüfsumme und erhaltene Metadaten zu verifizieren – clusterübergreifende ETags werden niemals als Gleichheitsnachweis herangezogen.

```mermaid
flowchart LR
    freeze["1. Schreib- und Löschsperre auf Quelle setzen"] --> list["2. migration list Konnektivität prüfen"]
    list --> run["3. migration run Scannen und Kopieren"]
    run --> status["4. migration status Fortschritt prüfen"]
    status --> diff["5. migration diff Vollständiges SHA-256-Audit"]
    diff --> cutover["6. Konflikte und Skips prüfen, Altcluster abbauen"]
```

---

## 1. Einsatzszenarien & Migrationsumfang

### Typische Einsatzszenarien

- **Backfill bei einer Cluster-Produktionsumstellung (Cutover)**: Produktive Schreibzugriffe laufen bereits auf den neuen Cluster (oder sind für ein Wartungsfenster angehalten), und historische Datenbestände aus dem Altcluster müssen sicher nachgezogen werden.
- **Unidirektionale clusterübergreifende Archivkopie**: Vollständige Kopie einzelner Buckets oder einer gesamten Speicherinstanz während eines ruhigen Sperrfensters mit nachweisbarer Inhaltsgleichheit.

### Im Umfang enthalten vs. nicht enthalten

| Kategorie | Migriert / Unterstützt | Nicht migriert (separat planen) |
| :--- | :--- | :--- |
| **Objektdaten** | Aktueller Objektinhalt (einschließlich 0-Byte-Objekten und Multi-Gigabyte-Multipart-Objekten) | Versionshistorie (Versioning), Delete Marker |
| **Header & Metadaten** | `Content-Type` (Standard `application/octet-stream`, falls nicht gesetzt), `Cache-Control`, `Content-Disposition`, `Content-Encoding`, `Content-Language`, `Expires`, benutzerdefinierte Metadaten `x-amz-meta-*` | Objekt-Tags (Tagging), Objekt-ACLs, Storage Class |
| **Bucket- & Sicherheitskonfiguration** | Automatische Bucket-Erstellung (`CreateBucket`), falls auf dem Ziel nicht vorhanden; respektiert die standardmäßige serverseitige Verschlüsselung des Ziels | Bucket-Richtlinien, Lifecycle-Regeln, CORS, Object Lock / Aufbewahrungsfristen (Retention) / Legal Hold, quellseitige SSE-Parameter |
| **Synchronisationssemantik** | Einmalige Migration im Sperrfenster, wiederaufnehmbare Wiederholungen, Nachziehen per erneutem Scan | Kontinuierliche Echtzeit-Replikation, bidirektionale Active-Active-Synchronisation, clusterübergreifende Löschweitergabe |

---

## 2. Voraussetzungen & Sicherheitsregeln

> [!IMPORTANT]
> `--source-frozen` (sowie `source_frozen: true` / `SOURCE_FROZEN=true`) ist ausschließlich eine **Bestätigung durch die Betriebsverantwortlichen**. Das Werkzeug ändert keine Bucket-Richtlinien und blockiert keine eingehenden Client-Schreibvorgänge auf S3. Setzen Sie die Sperre vor der Ausführung stets extern auf Anwendungs- oder Gateway-Ebene durch.

Stellen Sie vor Eingriffen an Produktiv-Buckets alle vier Voraussetzungen sicher:

1. **Quellseitige Schreib- und Löschsperre durchgehend einhalten**
   Vom Beginn von `scan` / `run` bis zum Abschluss der finalen `diff`-Prüfung und der Verkehrsumstellung (Cutover) dürfen keinerlei Schreibvorgänge, Überschreibungen, anwendungsseitige Löschungen oder automatische Lifecycle-Ablaufregeln die Quell-Buckets verändern.
2. **Zielseitige Löschungen historischer Schlüssel pausieren oder per Tombstones koordinieren**
   Falls bereits Produktivverkehr auf dem Zielcluster liegt, dürfen Schlüssel aus dem Quellinventar während laufender Migration nicht direkt auf dem Ziel gelöscht werden – andernfalls könnte eine Wiederaufnahme oder ein erneuter Scan das historische Objekt erneut zurückkopieren. Wenn Löschungen nicht verschoben werden können, setzen Sie anwendungsseitige Tombstones ein.
3. **Unterstützung für atomares bedingtes Schreiben auf der Ziel-Serverversion prüfen**
   Der Zielcluster muss den Header `If-None-Match: *` sowohl bei `PutObject` als auch bei `CompleteMultipartUpload` tatsächlich atomar durchsetzen. Ein Client kann einen Server, der bedingte Header stillschweigend ignoriert, nicht absichern.
4. **IAM-Zugangsdaten nach dem Prinzip der minimalen Rechtevergabe (Least Privilege) bereitstellen**

### Empfohlene Nur-Lese-Richtlinie für die Quelle (`old`)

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

### Empfohlene Lese-/Schreib-Richtlinie für das Ziel (`new`)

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
> Wenn Sie nur einen einzelnen Bucket migrieren (z. B. `bucket: "photos"`), schränken Sie die Ressourcen auf `arn:aws:s3:::photos` und `arn:aws:s3:::photos/*` ein und entfernen Sie `s3:ListAllMyBuckets`. Wurde der Ziel-Bucket bereits vorab angelegt, kann zusätzlich `s3:CreateBucket` entfallen.

---

## 3. Installation & Bereitstellung

Laden Sie die offiziellen Release-Artefakte von [GitHub Releases](https://github.com/rustfs/migration/releases) herunter und überprüfen Sie vor der Installation die zugehörige `.sha256`- oder `SHA256SUMS`-Datei.

### Debian / Ubuntu (`.deb`)

```bash
# amd64 (auf ARM64-Systemen stattdessen rustfs-migration_0.3.0_arm64.deb verwenden)
sha256sum -c rustfs-migration_0.3.0_amd64.deb.sha256
sudo dpkg -i rustfs-migration_0.3.0_amd64.deb

migration --version
```

### RHEL / Rocky / AlmaLinux / CentOS (`.rpm`)

```bash
# x86_64 (auf ARM64-Systemen stattdessen rustfs-migration-0.3.0-1.aarch64.rpm verwenden)
sha256sum -c rustfs-migration-0.3.0-1.x86_64.rpm.sha256
sudo rpm -Uvh rustfs-migration-0.3.0-1.x86_64.rpm

migration --version
```

Installationspfade der `.deb`- und `.rpm`-Pakete:
- Programmdatei: `/usr/bin/migration`
- Beispielkonfiguration: `/etc/rustfs-migration/config.example.yaml`
- Dokumentation & Lizenz: `/usr/share/doc/rustfs-migration/`

### Linux-Einzelbinary / `.tar.gz`-Archiv

```bash
sha256sum -c migration-linux-amd64.tar.gz.sha256
tar -xzf migration-linux-amd64.tar.gz
./migration --version
```

### Windows (`amd64`)

Prüfen und entpacken Sie `migration-windows-amd64.zip` (oder starten Sie `migration-windows-amd64.exe` direkt) in PowerShell:

```powershell
.\migration.exe --version
```

### Aus dem Quellcode bauen

Erfordert Go 1.26 oder neuer (nutzt eine reine Go-SQLite-Engine; CGO ist nicht erforderlich):

```bash
git clone https://github.com/rustfs/migration.git
cd migration
CGO_ENABLED=0 go build -trimpath -o bin/migration .
```

---

## 4. Schnellstart in fünf Minuten

Ein vollständiger End-to-End-Ablauf für eine produktive Umstellung (Cutover):

```bash
# 1. Dediziertes Arbeitsverzeichnis anlegen, Vorlage kopieren und Zugriffsrechte einschränken
mkdir -p ./jobs/cutover-202611/spool
cp /etc/rustfs-migration/config.example.yaml ./jobs/cutover-202611/config.yaml
chmod 600 ./jobs/cutover-202611/config.yaml

# 2. ./jobs/cutover-202611/config.yaml mit Quell-/Ziel-Endpunkten und Schlüsseln befüllen

# 3. Konnektivität durch Auflisten der Quell-Buckets prüfen (rein lesend)
migration list -c ./jobs/cutover-202611/config.yaml

# 4. Quelle extern gegen Schreib-/Löschzugriffe sperren, dann scannen und mit 30 MB/s Leselimit kopieren
migration run -c ./jobs/cutover-202611/config.yaml --source-frozen --workers 16 --rate-limit 30M

# 5. Lokale Fortschrittszähler prüfen (offline, keinerlei S3-Verkehr)
migration status -c ./jobs/cutover-202611/config.yaml

# 6. Beide Cluster ruhig halten und vollständige SHA-256- sowie Metadatenprüfung durchführen
migration diff -c ./jobs/cutover-202611/config.yaml --workers 32
```

> [!WARNING]
> **Nehmen Sie den Quellcluster niemals allein deshalb außer Betrieb, weil `migration run` den Exit-Code `0` geliefert hat.**
> Prüfen Sie vor dem Cutover, dass `migration status` sowohl `FAILED=0` als auch `PENDING=0` ausweist, werten Sie jeden `CONFLICT`- und `SKIPPED`-Eintrag gegen die Anwendungsanforderungen aus und stellen Sie sicher, dass `migration diff` in einem stabilen Fenster mit Exit-Code `0` abschließt.

---

## 5. Konfiguration & Parameterreferenz

### Vollständig kommentierte `config.yaml`

Konfigurationsdateien dürfen genau ein YAML-Dokument enthalten, und **unbekannte Feldnamen werden sofort abgewiesen** (so führt z. B. ein Tippfehler wie `buckets:` nicht stillschweigend dazu, dass ein Einzel-Bucket-Job alle Buckets migriert). Verwenden Sie über nicht vertrauenswürdige Netzwerke grundsätzlich `https://`.

```yaml
old:                                              # Quellcluster (nur lesend, Path-Style-Adressierung)
  endpoint: "http://10.0.1.10:9000"               # Reines http(s)://host:port; keine Zugangsdaten, ?query oder #fragment
  access_key: "OLD_ACCESS_KEY"
  secret_key: "OLD_SECRET_KEY"
  region: "us-east-1"                             # Standard: us-east-1
  session_token: ""                               # Optionales STS-Sitzungstoken

new:                                              # Zielcluster (Lese-/Schreibzugriff; muss sich von old.endpoint unterscheiden)
  endpoint: "http://10.0.2.20:9000"
  access_key: "NEW_ACCESS_KEY"
  secret_key: "NEW_SECRET_KEY"
  region: "us-east-1"
  session_token: ""

# Umfang: Bucket-Name für Einzel-Bucket-Modus oder "" für sämtliche Quell-Buckets
bucket: ""

# Erst auf true setzen, nachdem Schreib-/Löschzugriffe auf der Quelle extern gesperrt wurden (oder --source-frozen übergeben)
source_frozen: false

# Dedizierte Zustandspfade pro Migrationsjob – Zustandsdateien niemals über verschiedene Cluster hinweg teilen
db_path: "./jobs/cutover-202611/migration.db"
conflict_log: "./jobs/cutover-202611/conflict.log"

# Temporäres Spool-Verzeichnis und Reservierungsbudget:
# Kleine Objekte und einzelne Multipart-Teile werden vor dem Upload zwischengespeichert.
# Falls /tmp auf tmpfs (RAM) liegt, muss spool_dir auf ein echtes Datenvolume zeigen.
spool_dir: "./jobs/cutover-202611/spool"          # Standardmäßig das Verzeichnis von db_path
spool_max_bytes: 1073741824                       # Budget für parallele temporäre Dateien (Standard: 1 GiB)

# Parallelität & Multipart-Tuning
workers: 16                                       # Parallele Objekte (1..1024; 0 oder weggelassen = 16)
multipart_threshold: 52428800                     # Objekte >= diesem Wert nutzen Multipart-Upload (Standard: 50 MiB)
multipart_part_size: 16777216                     # Part-Größe (Standard: 16 MiB; zulässig: 5 MiB..5 GiB)
multipart_concurrency: 4                          # Parallele Parts pro großem Objekt (1..64; Standard: 4)

# Gesamt-Bandbreitenlimit beim Lesen der Quelle: 0 oder weggelassen = unbegrenzt; unterstützt 20M (dezimal) oder 20MiB (binär)
rate_limit: 0

# Paginierung der Auflistung, HTTP-Response-Header-Timeout und S3-Versuchsbudget pro Anfrage
list_max_keys: 100                                # ListObjectsV2-Seitengröße (1..1000; 0 oder weggelassen = 100)
response_header_timeout: "60s"                    # HTTP-Response-Header-Timeout (0 oder weggelassen = 60s; max. 1h)
max_attempts: 5                                   # Maximale S3-Versuche pro Anfrage (1..100; 0 oder weggelassen = 5)
```

### Rangfolge der Konfigurationsebenen

Wird dieselbe Option an mehreren Stellen gesetzt, gilt folgende Rangfolge von höchster zu niedrigster Priorität:

**CLI-Flags > Umgebungsvariablen > YAML-Datei > Integrierte Standardwerte**

Beispiel: Enthält die YAML-Datei `workers: 8`, setzt die Umgebung `WORKERS=32` und übergibt der Befehl `--workers 4`, lautet der wirksame Wert **`4`**.

### Bedeutung von `0` auf den einzelnen Ebenen

Um versehentliche Tippfehler in Automatisierungsskripten abzufangen, wird der Wert `0` je nach Herkunft unterschiedlich behandelt:

| Einstellung | Weggelassen oder `0` in YAML | `0` in Umgebungsvariable | `0` als CLI-Flag |
| :--- | :--- | :--- | :--- |
| `workers` | Standard (`16`) | **Fehler** (Ganzzahl `>= 1` erforderlich) | **Fehler** (`--workers 0` abgewiesen) |
| `multipart_concurrency` | Standard (`4`) | **Fehler** (Ganzzahl `>= 1` erforderlich) | **Fehler** |
| `rate_limit` | **Unbegrenzt** | **Unbegrenzt** (überschreibt YAML-Limit) | **Unbegrenzt** (`--rate-limit 0`) |
| `list_max_keys` | Standard (`100`) | **Fehler** (muss `1..1000` sein) | **Fehler** |
| `response_header_timeout` | Standard (`60s`) | **Fehler** (muss `> 0` und `<= 1h` sein) | **Fehler** |
| `max_attempts` | Standard (`5`) | **Fehler** (muss `1..100` sein) | **Fehler** |
| `multipart_threshold` | Standard (`50 MiB`) | Keine Umgebungsvariable | Kein CLI-Flag |
| `multipart_part_size` | Standard (`16 MiB`) | Keine Umgebungsvariable | Kein CLI-Flag |
| `spool_max_bytes` | Standard (`1 GiB`) | Keine Umgebungsvariable | Kein CLI-Flag |

### Übersicht der Umgebungsvariablen

Wenn Zugangsdaten nicht auf der Festplatte abgelegt werden sollen, lassen Sie die Felder in `config.yaml` leer und injizieren Sie die Werte über Umgebungsvariablen:

| Umgebungsvariable | Überschreibt |
| :--- | :--- |
| `OLD_ENDPOINT`, `OLD_AK`, `OLD_SK`, `OLD_REGION`, `OLD_SESSION_TOKEN` | Quell-Endpunkt, Zugangsdaten, Region und STS-Token |
| `NEW_ENDPOINT`, `NEW_AK`, `NEW_SK`, `NEW_REGION`, `NEW_SESSION_TOKEN` | Ziel-Endpunkt, Zugangsdaten, Region und STS-Token |
| `REGION` | Fallback-Region für Endpunkte ohne eigene Regionsangabe |
| `BUCKET` | `bucket` (ein explizites `--bucket ""` auf der CLI schaltet weiterhin auf alle Buckets zurück) |
| `DB_PATH`, `CONFLICT_LOG`, `SPOOL_DIR` | Pfade für lokale Zustandsdatenbank, Konfliktprotokoll und Spool-Verzeichnis |
| `WORKERS`, `MULTIPART_CONCURRENCY` | Parallelitätswerte (Ganzzahlen `>= 1`, reine Ziffern ohne Einheiten) |
| `RATE_LIMIT` | Gesamt-Leselimit für die Quelle (z. B. `20M`, `50MiB`, `0`) |
| `LIST_MAX_KEYS` | `ListObjectsV2`-Seitengröße (`1..1000`, Standard `100`) |
| `RESPONSE_HEADER_TIMEOUT` | HTTP-Response-Header-Timeout (z. B. `60s`, `5m`; max. `1h`) |
| `MAX_ATTEMPTS` (oder `AWS_MAX_ATTEMPTS`) | Maximale S3-Versuche pro Anfrage (`1..100`, Standard `5`) |
| `AWS_CA_BUNDLE` | Benutzerdefiniertes PEM-Root-CA-Bundle für selbstbetriebene HTTPS-S3-Endpunkte |
| `SOURCE_FROZEN` | `true` oder `false`, äquivalent zu `source_frozen` |

---

## 6. Unterbefehle & Praxis-Workflows

### Übersicht der Unterbefehle

| Unterbefehl | Zweck | Schreibt auf Ziel | Parallelität & Drosselung |
| :--- | :--- | :--- | :--- |
| `migration list` | Quell-Buckets und Erstellungszeitpunkte (UTC) auflisten | Nein | Einzelner API-Aufruf; validiert nur die Quelle |
| `migration scan` | `ListObjectsV2` durchlaufen und Objektinventar in SQLite persistieren | Nein | **Single-Threaded** (S3-Paginierungs-Tokens sind sequenziell; ignoriert `--workers` und `--rate-limit`) |
| `migration run` | **Empfohlen**: pro Bucket nacheinander `scan` und `migrate` ausführen | Ja (überschreibt nie) | Scan ist Single-Threaded; Kopieren nutzt `workers`, `multipart_concurrency`, `rate_limit` |
| `migration migrate` | Zeilen im Zustand `pending` und `failed` aus einem **abgeschlossenen** Scan abarbeiten | Ja (überschreibt nie) | Nutzt `workers`, `multipart_concurrency`, `rate_limit` |
| `migration status` | Fortschrittszähler pro Bucket aus lokaler SQLite-DB ausgeben (im laufenden Betrieb sicher) | Nein (offline) | Lokal, rein lesend |
| `migration diff` | Quelle auflisten, Ziel per HEAD prüfen sowie vollständige SHA-256-Prüfsummen und Metadaten auf beiden Seiten vergleichen | Nein | Parallelisiert über `workers`; **nicht durch `rate_limit` gedrosselt** |

### Globale und befehlsspezifische Optionen

- **Globale Optionen**:
  - `-c, --config <Pfad>`: YAML-Konfigurationsdatei (Standard: `config.yaml`).
  - `--bucket <Name>`: Ziel-Bucket überschreiben; `--bucket ""` erzwingt den Modus für alle Buckets.
  - `--workers <Ganzzahl>`: Anzahl paralleler Objekt-Worker überschreiben (`>= 1`).
  - `--multipart-concurrency <Ganzzahl>`: Parallele Parts pro großem Objekt überschreiben (`>= 1`).
  - `--rate-limit <Rate>`: Gesamt-Leselimit der Quelle für `run` / `migrate` überschreiben (`0` = unbegrenzt).
  - `--list-max-keys <Ganzzahl>`: `ListObjectsV2`-Seitengröße überschreiben (`1..1000`, Standard `100`).
  - `--response-header-timeout <Dauer>`: HTTP-Response-Header-Timeout überschreiben (z. B. `60s`, `5m`; max. `1h`).
  - `--max-attempts <Ganzzahl>`: Maximale S3-Versuche pro Anfrage überschreiben (`1..100`, Standard `5`).
  - `--source-frozen`: Bestätigen, dass Schreib- und Löschzugriffe auf der Quelle extern gesperrt sind.
- **Optionen für `run` / `migrate`**:
  - `--strict`: Automatisierter Gate-Modus. Beendet sich mit einem Exit-Code ungleich `0`, wenn die Zustandsdatenbank noch Objekte im Zustand `pending`, `failed`, `conflict` oder `skipped` enthält (einschließlich Ergebnissen früherer Läufe).
- **Optionen für `diff`**:
  - `--extra`: Meldet zusätzlich Schlüssel und Buckets, die nur auf dem Ziel existieren (rein informativ; löst für sich allein keinen Fehler aus).
  - `--strict`: Wertet auch zielseitige Zusatz-Buckets und -Schlüssel als Fehler (aktiviert automatisch `--extra`).
  - `--issues-jsonl <neuer-Pfad>`: Schreibt alle Abweichungen fortlaufend als JSON Lines (`bucket`, `key`, `kind`, `detail`) in eine neue Datei; verweigert das Überschreiben bereits vorhandener Dateien.

### Typische Betriebs-Workflows

#### Workflow 1: Standard-Cutover für einen einzelnen Bucket
```bash
migration run  -c config.yaml --source-frozen --bucket orders-2026 --workers 16 --rate-limit 50M
migration diff -c config.yaml --bucket orders-2026 --workers 32
```

#### Workflow 2: Zweiphasige Migration für Buckets mit mehreren Millionen Objekten
Zuerst das Inventar erfassen, um Objektanzahl und Übertragungsdauer abzuschätzen, und anschließend im geplanten Wartungsfenster kopieren:
```bash
migration scan    -c config.yaml --bucket lake-raw
migration status  -c config.yaml --bucket lake-raw
migration migrate -c config.yaml --source-frozen --bucket lake-raw --workers 32 --rate-limit 120M
```

#### Workflow 3: Strenges CI- / Automatisierungs-Gate für den Cutover
```bash
migration run  -c config.yaml --source-frozen --strict
migration diff -c config.yaml --strict --issues-jsonl ./audit/diff-report.jsonl
```

#### Workflow 4: Vorab-Durchlauf (Pre-Warm) + kurzer finaler Durchlauf im Sperrfenster
Obwohl `migration` kein Live-Replikations-Daemon ist, führen große Cluster häufig vor dem Wartungsfenster einen Vorab-Durchlauf aus (sofern destruktive Löschungen pausiert sind), wechseln anschließend in das vollständige Sperrfenster und starten `migration run -c config.yaml --source-frozen` erneut. Dabei werden ausschließlich neu hinzugekommene oder geänderte Schlüssel erfasst, ohne unveränderte `done`-Objekte nochmals zu übertragen. Den Abschluss bildet ein finales `migration diff`.

---

## 7. Performance-Tuning, Bandbreitenbegrenzung & Speicherplanung

### Parallelitätsmodell & Grenzwerte

Die Spitzenzahl gleichzeitiger HTTP-Anfragen an einen einzelnen Cluster beträgt näherungsweise **`workers × multipart_concurrency`** (harte Obergrenzen: `workers <= 1024`, `multipart_concurrency <= 64` sowie `workers × multipart_concurrency <= 4096`). Der HTTP-Transport nutzt HTTP/1.1 mit Connection-Pooling, einem konfigurierbaren Standard-Timeout von 60 Sekunden für Antwort-Header (`response_header_timeout`), einem `max(90s, response_header_timeout)`-Timeout für blockierte Lese-/Schreibvorgänge (Wartepausen des Rate-Limiters zwischen Lesevorgängen lösen dieses Timeout nicht aus) sowie standardmäßig 5 S3-Versuchen pro Anfrage (`max_attempts`) und begrenzter `ListObjectsV2`-Seitengröße (`list_max_keys`, Standard `100`).

| Arbeitslast / Symptom | Empfohlene Einstellung |
| :--- | :--- |
| **Millionen kleiner Objekte (KB bis wenige MB)** | `workers` erhöhen (`32–64`); `multipart_concurrency` bei `4` belassen |
| **Gemischte Objektgrößen** | `workers: 16–32`, `multipart_concurrency: 4–8` |
| **Wenige Multi-GB- / TB-Archive** | `workers` senken (`2–8`), `multipart_concurrency` erhöhen (`8–16`) |
| **503-Fehler oder Timeouts am Reverse-Proxy (HAProxy / Nginx)** | Zuerst `workers` reduzieren; hängen große Objekte, zusätzlich `multipart_concurrency` senken, um unterhalb von `maxconn` des Proxys zu bleiben |
| **Eingrenzen eines problematischen Objekts** | Vorübergehend mit `--workers 1` ausführen, um serielle Protokolle zu erhalten |

> [!NOTE]
> `multipart_part_size` akzeptiert Werte zwischen `5 MiB` und `5 GiB` (Standard: `16 MiB`). Würde ein Objekt das S3-Maximum von `10.000` Parts überschreiten, hebt das Werkzeug die Part-Größe für dieses Objekt automatisch nach Bedarf an.

### Bandbreitenbegrenzung & Leseverstärkung

Einheiten-Suffixe unterscheiden nicht zwischen Groß- und Kleinschreibung, ein optionales `/s` wird akzeptiert und Dezimalwerte (z. B. `1.5G`) sind zulässig. **Beachten Sie den Unterschied zwischen dezimalem `MB` und binärem `MiB`**:

| Schreibweise | Formel | Bytes / Sekunde |
| :--- | :--- | :--- |
| `20M`, `20MB`, `20MB/s` | `20 × 1000 × 1000` | `20.000.000` |
| `20Mi`, `20MiB`, `20MiB/s` | `20 × 1024 × 1024` | `20.971.520` |
| `500K` / `500KiB` | `500 × 1000` / `500 × 1024` | `500.000` / `512.000` |
| `1G` / `1GiB` | `1000³` / `1024³` | `1.000.000.000` / `1.073.741.824` |
| `0` oder weggelassen | — | **Unbegrenzt** |

**Tatsächlicher Verkehrsfaktor für die Kapazitätsplanung**:
- **Kleine Objekte (`< 50 MiB`)**: 1× Lesen von der Quelle (gedrosselt) → 1× Upload auf das Ziel → 1× Rücklesen vom Ziel.
- **Multipart-Objekte (`>= 50 MiB`)**: 1× bereichsweises Lesen der Parts + 1× sequenzieller Prüfsummendurchlauf auf der Quelle vor dem Commit (**insgesamt ~2× Lesen von der Quelle, beides durch `rate_limit` gedrosselt**) → 1× Upload auf das Ziel → 1× Rücklesen vom Ziel.
- Ziel-Uploads, Ziel-Rückleseprüfungen und `migration diff` (liest beide vollständigen Inhalte) unterliegen **nicht** dem `rate_limit`. Teilt sich der Migrations-Host eine einzelne Netzwerkschnittstelle (NIC) für Quell- und Zielverkehr, setzen Sie `rate_limit` auf etwa 30–40 % der gesamten NIC-Kapazität.

### Planung des Spool-Speichers (`spool_dir` & `spool_max_bytes`)

Jedes laufende kleine Objekt und jeder aktive Multipart-Teil wird zunächst in eine temporäre Datei unterhalb von `spool_dir` geschrieben und unmittelbar nach der Übertragung wieder entfernt:
- `spool_max_bytes` (Standard: `1 GiB`) begrenzt die gleichzeitigen temporären Speicherreservierungen innerhalb eines Migrationslaufs (pro Datei wird 1 zusätzliches Byte zur Überlauferkennung reserviert).
- Überschreitet ein einzelnes ungeteiltes Objekt (`< multipart_threshold`) oder ein einzelner Part (`multipart_part_size`) den Wert von `spool_max_bytes`, schlägt dieses Objekt sofort fehl – erhöhen Sie `spool_max_bytes` stets mit, wenn Sie `multipart_threshold` oder `multipart_part_size` anheben.
- Temporäre Dateien, die nach `SIGKILL` oder einem Stromausfall zurückbleiben, liegen außerhalb des Arbeitsspeicher-Budgets. Hängen Sie `spool_dir` auf einem dedizierten Datenträger mit ausreichend Reserve ein und bereinigen Sie verwaiste Dateien erst, nachdem Sie sichergestellt haben, dass kein Migrationsprozess mehr aktiv ist.

---

## 8. Wiederaufnahme nach Abbruch, Objekt-Lebenszyklus & Konfliktanalyse

### Signalbehandlung & Wiederherstellung

- **Erstes `SIGINT` (`Ctrl+C`) oder `SIGTERM`**: Löst ein geordnetes Herunterfahren aus – es werden keine neuen Aufgaben mehr gestartet, laufende Anfragen abgebrochen, aktive Multipart-Sitzungen per `AbortMultipartUpload` beendet, abgeschlossene SQLite-Commits gesichert und der Prozess mit Exit-Code `1` beendet.
- **Zweites `SIGINT` oder `SIGTERM`**: Erzwingt den sofortigen Abbruch mit Exit-Code `130`. Konfigurieren Sie auf dem Zielcluster eine S3-Lifecycle-Regel zum automatischen Verwerfen unvollständiger Multipart-Uploads nach N Tagen, um Rückstände nach harten Abbrüchen oder Stromausfällen abzusichern.
- **Wiederaufnahme**: Starten Sie `migration migrate -c config.yaml --source-frozen` (oder führen Sie `migration run` erneut aus). Einträge in den Zuständen `done`, `conflict` und `skipped` werden übersprungen; nur `pending`- und `failed`-Objekte werden auf Ebene ganzer Objekte erneut verarbeitet.

### Zustandsautomat für Objekte

```mermaid
stateDiagram-v2
    [*] --> pending: scan entdeckt neues oder geändertes Quellobjekt
    pending --> done: Hochgeladen und per SHA-256 geprüft / Ziel stimmt bereits überein
    pending --> conflict: Zielschlüssel existiert mit anderer Größe, SHA-256 oder Metadaten
    pending --> skipped: Quell-GET liefert eindeutig 404 NoSuchKey
    pending --> failed: Timeout, Abbruch, Quelländerung oder Prüfsummenfehler
    failed --> done: Erneuter Versuch mit migrate erfolgreich
    failed --> conflict: Erneuter Versuch mit migrate findet abweichendes Zielobjekt
    failed --> pending: Erneuter scan aktualisiert das Inventar
    skipped --> pending: Schlüssel taucht bei erneutem scan wieder auf
```

| Zustand | Bedeutung |
| :--- | :--- |
| `pending` | Im SQLite-Inventar verzeichnet und wartet auf die Übertragung. |
| `done` | Hochgeladen und durch vollständige Ziel-Rückleseprüfung (SHA-256 + Metadaten) bestätigt – oder ein bereits vorhandenes Zielobjekt wurde beidseitig als identisch verifiziert. |
| `conflict` | Der Zielschlüssel existiert bereits (auch nach einer atomaren `If-None-Match: *`-Kollision) und weicht in Größe, SHA-256-Prüfsumme oder erhaltenen Metadaten ab. **Das Zielobjekt bleibt unangetastet** und wird in `conflict.log` protokolliert. |
| `skipped` | Wird ausschließlich vergeben, wenn ein vollständig abgeschlossenes `GET` auf der Quelle eindeutig `404 NoSuchKey` liefert. Abbrüche, Timeouts und `NoSuchUpload`-Fehlermeldungen werden als `failed` markiert, damit sie sicher wiederholt werden können. |
| `failed` | Netzwerk-/Timeout-Fehler, ETag-Änderung auf der Quelle zwischen Scan und Kopie oder fehlgeschlagene Verifikation. Die genaue Ursache wird in SQLite (`objects.last_error`) gespeichert. |

### Zustandsdateien & Format von `conflict.log`

- **Benennung im Einzel-Bucket- vs. Alle-Buckets-Modus**:
  - Einzelner Bucket: verwendet `db_path` (z. B. `migration.db`) und `conflict_log` (`conflict.log`) unverändert.
  - Alle Buckets (`bucket: ""`): behält den konfigurierten Basisnamen bei und hängt den Bucket-Namen an (z. B. `./state/job1.db` → `./state/job1-photos.db`, `./state/job1-logs.db`).
- **Identitätsbindung & Sperrdateien**: Jede Zustandsdatenbank bindet dauerhaft ihren Bucket-Namen sowie die kanonisierten Quell- und Ziel-Endpunkte und wird über eine eigene `.lock`-Datei gegen konkurrierende Schreibprozesse geschützt (das rein lesende `status` darf parallel zu einer laufenden Migration ausgeführt werden). Löschen Sie niemals `.db`, `.db-wal`, `.db-shm` oder `.db.lock`, solange ein Job aktiv ist.
- **Format von `conflict.log`**: Tabulatorgetrennte Zeilen mit Zeitstempeln im Format RFC3339 UTC (Objektschlüssel mit Steuerzeichen, Backslashes oder führenden Anführungszeichen werden nach Go-Syntax gequotet):
  ```text
  <Objektschlüssel>	<Quelle-LastModified>	<Ziel-LastModified>
  ```

---

## 9. Exit-Codes & Fehlerbehebung (FAQ)

### Exit-Codes

| Code | Bedeutung |
| :--- | :--- |
| `0` | Befehl ohne Übertragungs- oder Verifikationsfehler abgeschlossen (Hinweis: ohne `--strict` liefern auch `conflict`- und `skipped`-Einträge weiterhin `0`) |
| `1` | Ungültige Konfiguration/Optionen, fehlendes `--source-frozen`, unvollständiger Scan, Kopierfehler bei Objekten, fehlende Zustandsdatenbank bei `status`, Abweichungen/Fehler bei `diff`, verfehltes `--strict`-Gate oder geordneter Abbruch per Signal |
| `130` | Erzwungener sofortiger Abbruch nach einem zweiten `SIGINT` / `SIGTERM` |

### Häufige Fehler & Lösungen

| Fehler / Symptom | Ursache & Lösung |
| :--- | :--- |
| `migration requires frozen source writes and deletes...` | Die Schreib- und Löschsperre wurde nicht bestätigt. Sperren Sie Schreib- und Löschzugriffe auf der Quelle extern und übergeben Sie anschließend `--source-frozen` oder setzen Sie `source_frozen: true`. |
| `migration requires an existing completed scan; run scan or run first` | `migrate` wurde ohne abgeschlossenen Scan gestartet (fehlende Datenbank oder zuvor abgebrochener `scan`). Führen Sie `scan` vollständig aus oder nutzen Sie `run`. |
| `no state DBs found; run scan first` | `status` wurde vor einem Scan oder gegen einen falschen `db_path` ausgeführt. Prüfen Sie `-c` und führen Sie zuerst `scan` aus. |
| `state DB ... is in use by another writer` | Ein anderer `migration`-Prozess hält die exklusive Schreibsperre für diese Datenbank. Stellen Sie sicher, dass pro Zustandsdatei nur ein Schreibprozess läuft. |
| `state ... bound to "...", expected "..."` oder Endpunkt-Konflikt | Es wurde eine Zustandsdatenbank wiederverwendet, die an einen anderen Bucket bzw. Cluster gebunden ist (oder eine ungebundene Altdatenbank mit bereits verarbeiteten Zeilen). Legen Sie für den neuen Job ein frisches Zustandsverzeichnis an. |
| `workers must be >= 1` / `env WORKERS="..." is not an integer` | `WORKERS` / `--workers` wurde auf `0`, eine negative Zahl oder eine Bandbreitenangabe wie `20M` gesetzt. Verwenden Sie für die Bandbreitenbegrenzung `--rate-limit 20M` bzw. `RATE_LIMIT=20M`. |
| `concurrency exceeds resource limits` | Die harten Sicherheitsgrenzen wurden überschritten (`workers <= 1024`, `multipart_concurrency <= 64`, Produkt `<= 4096`). Reduzieren Sie einen oder beide Werte. |
| `multipart_part_size must be >= 5242880 (5 MiB)` | S3 lehnt nicht-abschließende Parts unter 5 MiB ab. Nutzen Sie den Standardwert `16777216` (16 MiB) oder höher. |
| Objekt schlägt wegen des `spool_max_bytes`-Budgets fehl | Ein einzelnes ungeteiltes Objekt oder ein einzelner Part ist größer als `spool_max_bytes` (Standard: 1 GiB). Erhöhen Sie `spool_max_bytes` oder senken Sie `multipart_part_size` / `multipart_threshold`. |
| Erhöhen von `--workers` beschleunigt `scan` nicht | Erwartetes Verhalten: Die `ListObjectsV2`-Paginierung ist systembedingt sequenziell. `--workers` beschleunigt das Kopieren sowie `diff`. |
| `ListObjectsV2 ... net/http: timeout awaiting response headers` | Tiefe Auflistung auf langsamen HDDs, Millionen kleiner Schlüssel/Delete-Marker oder ein Proxy hat `response_header_timeout` überschritten. Senken Sie `--list-max-keys` (z. B. `20`–`50`), erhöhen Sie `--response-header-timeout` (z. B. `5m`) sowie `--max-attempts` (z. B. `10`) und verbinden Sie sich direkt mit einem gesunden Quell-Speicherknoten. |
| Hohe Bandbreitenauslastung bei `diff` trotz `--rate-limit` | Erwartetes Verhalten: `rate_limit` drosselt ausschließlich Quell-Lesevorgänge in `run` / `migrate`; `diff` liest beide vollständigen Inhalte mit voller Geschwindigkeit. Planen Sie `diff` in verkehrsarme Zeiten ein. |
| `create diff JSONL: ... file exists` | `--issues-jsonl` überschreibt keine vorhandenen Audit-Dateien. Geben Sie einen neuen Ausgabepfad an. |
