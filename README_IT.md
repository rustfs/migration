# RustFS Migration

[English](README.md) | [Français](README_FR.md) | **Italiano** | [Deutsch](README_DE.md) | [Español](README_ES.md) | [简体中文](README_ZH.md) | [日本語](README_JA.md) | [한국어](README_KO.md)

`migration` è uno strumento CLI sicuro per la migrazione unidirezionale di cluster di object storage compatibili S3 (come RustFS e MinIO). Copia la versione corrente degli oggetti da un cluster sorgente (`old`) a un cluster di destinazione (`new`) utilizzando indirizzamento path-style, checkpoint locali su SQLite e verifica integrale del contenuto.

Progettato attorno a quattro garanzie di sicurezza rigorose:

- **Non sovrascrive mai**: ogni scrittura sul cluster di destinazione invia un header atomico `If-None-Match: *` sia su `PutObject` sia su `CompleteMultipartUpload`. Se una chiave esiste già sulla destinazione, lo strumento confronta entrambi i corpi degli oggetti e i metadati preservati tramite SHA-256: gli oggetti identici vengono contrassegnati come `done`, mentre quelli divergenti vengono registrati in `conflict.log` e lasciati intatti.
- **Non cancella mai**: lo strumento non invoca mai `DeleteObject` né `CopyObject`. In caso di errore durante un caricamento multipart, annulla esclusivamente la propria sessione di upload in corso (`AbortMultipartUpload`).
- **Ripresa dopo interruzione**: l'inventario e lo stato di ciascun oggetto sono salvati in un database SQLite locale (modalità WAL con lock esclusivo in scrittura). Premi `Ctrl+C` per un arresto controllato e riprendi successivamente senza ricaricare gli oggetti già completati.
- **Verifica integrale SHA-256**: ogni oggetto appena scritto viene riletto dal cluster di destinazione e verificato byte per byte rispetto al digest SHA-256 e ai metadati preservati del sorgente, senza fare affidamento sugli ETag tra cluster diversi.

> [!IMPORTANT]
> **Congela esternamente scritture e cancellazioni sul cluster sorgente prima di avviare la scansione e mantienile congelate fino alla verifica finale con `diff` e al passaggio in produzione (cutover)**, incluse le cancellazioni applicative e la scadenza tramite regole di ciclo di vita (lifecycle) dei bucket. Sospendi anche le cancellazioni applicative delle chiavi presenti nell'inventario sul cluster di destinazione (oppure coordinale con tombstone a livello applicativo). `--source-frozen` (o `source_frozen: true`) è una conferma dell'operatore, non un blocco remoto su S3. Prima di operare in produzione, assicurati che la versione del server di destinazione rispetti effettivamente l'header atomico `If-None-Match: *`.

## Documentazione

- **[Manuale utente (Italiano)](docs/MANUAL_IT.md)** — Guida completa per la produzione: policy IAM, installazione, tuning, limitazione di banda (throttling), ciclo di vita degli stati e risoluzione dei problemi.
- [Architettura e design (EN)](docs/DESIGN.md) · [Audit storico (2026-10-29)](docs/AUDIT-2026-10-29.md) · [Validazione fix](docs/FIXES-2026-10-29.md) · [Log di retest](docs/RETEST-2026-10-29.md)

## Installazione

Scarica i pacchetti precompilati da [GitHub Releases](https://github.com/rustfs/migration/releases) o dagli [Artifact CI/CD](https://github.com/rustfs/migration/actions/workflows/ci-cd.yml) e verifica i rispettivi checksum `.sha256` prima di procedere all'installazione:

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
- **Binario standalone Linux / `.tar.gz`**: `migration-linux-amd64(.tar.gz)` / `migration-linux-arm64(.tar.gz)`
- **Windows (`amd64`)**: `migration-windows-amd64.zip` / `migration-windows-amd64.exe`
- **Compilazione da sorgenti** (Go 1.26+, SQLite in pure Go, nessun requisito CGO):
  ```bash
  git clone https://github.com/rustfs/migration.git
  cd migration
  CGO_ENABLED=0 go build -trimpath -o bin/migration .
  ```

I pacchetti `.deb` e `.rpm` installano `/usr/bin/migration` e un file di configurazione di esempio in `/etc/rustfs-migration/config.example.yaml`.

## Avvio rapido

```bash
# 1. Crea una directory di lavoro isolata e proteggi i permessi del file di configurazione
mkdir -p ./jobs/cutover-01/spool
cp config.example.yaml ./jobs/cutover-01/config.yaml
chmod 600 ./jobs/cutover-01/config.yaml
# Modifica ./jobs/cutover-01/config.yaml inserendo endpoint, chiavi e percorsi di stato

# 2. Verifica la connettività verso il sorgente (sola lettura)
migration list -c ./jobs/cutover-01/config.yaml

# 3. Dopo aver congelato esternamente scritture e cancellazioni sul sorgente, scansiona e copia gli oggetti
migration run -c ./jobs/cutover-01/config.yaml --source-frozen --workers 16 --rate-limit 30M

# 4. Controlla i contatori di avanzamento su SQLite locale (offline, nessuna chiamata S3)
migration status -c ./jobs/cutover-01/config.yaml

# 5. Verifica SHA-256 integrale e metadati mantenendo entrambi i cluster in stato di quiete
migration diff -c ./jobs/cutover-01/config.yaml --workers 32
```

Non dismettere mai il cluster sorgente basandoti unicamente sul codice di uscita `0` di `migration run`. Prima del passaggio in produzione (cutover), conferma `FAILED=0` e `PENDING=0` in `status`, esamina eventuali oggetti `CONFLICT` o `SKIPPED` e verifica che `migration diff` termini con esito positivo.

## Panoramica della configurazione

```yaml
old:                                    # Cluster sorgente (sola lettura)
  endpoint: "https://old.example.com"
  access_key: "OLD_AK"
  secret_key: "OLD_SK"
  region: "us-east-1"
  session_token: ""                     # Opzionale: token temporaneo STS

new:                                    # Cluster di destinazione (lettura/scrittura; richiede s3:CreateBucket se i bucket mancano)
  endpoint: "https://new.example.com"
  access_key: "NEW_AK"
  secret_key: "NEW_SK"
  region: "us-east-1"
  session_token: ""

bucket: ""                              # Vuoto = tutti i bucket sorgente; imposta un nome per la modalità singolo bucket
source_frozen: false                    # Imposta true solo dopo aver congelato esternamente scritture e cancellazioni
db_path: "./jobs/cutover-01/migration.db"
conflict_log: "./jobs/cutover-01/conflict.log"
spool_dir: "./jobs/cutover-01/spool"    # Predefinito: directory di db_path
spool_max_bytes: 1073741824             # Budget concorrente per i file temporanei (1 GiB)

workers: 16                             # Oggetti concorrenti (1..1024; 0/omesso = 16)
multipart_threshold: 52428800           # 50 MiB
multipart_part_size: 16777216           # 16 MiB (intervallo ammesso: 5 MiB..5 GiB)
multipart_concurrency: 4                # Parti parallele per singolo oggetto grande (1..64; prodotto <= 4096)
rate_limit: 0                           # Tetto aggregato in lettura dal sorgente (es. 20M o 20MiB; 0 = illimitato)
list_max_keys: 100                      # Dimensione pagina ListObjectsV2 (1..1000; 0/omesso = 100)
response_header_timeout: "60s"          # Timeout header di risposta HTTP (0/omesso = 60s, max 1h)
max_attempts: 5                         # Tentativi S3 massimi per richiesta (1..100; 0/omesso = 5)
```

- **Parsing rigoroso**: chiavi YAML sconosciute e file YAML multi-documento causano un errore immediato all'avvio. Gli URL degli endpoint devono essere semplici URL `http://` o `https://` senza credenziali incorporate, stringhe di query o frammenti `#`.
- **Ordine di precedenza**: `Flag CLI > Variabili d'ambiente > YAML > Valori predefiniti`.
- **Variabili d'ambiente**: `OLD_ENDPOINT`, `OLD_AK`, `OLD_SK`, `OLD_REGION`, `OLD_SESSION_TOKEN`, `NEW_ENDPOINT`, `NEW_AK`, `NEW_SK`, `NEW_REGION`, `NEW_SESSION_TOKEN`, `REGION`, `BUCKET`, `DB_PATH`, `CONFLICT_LOG`, `SPOOL_DIR`, `WORKERS`, `MULTIPART_CONCURRENCY`, `RATE_LIMIT`, `LIST_MAX_KEYS`, `RESPONSE_HEADER_TIMEOUT`, `MAX_ATTEMPTS` (o `AWS_MAX_ATTEMPTS`), `SOURCE_FROZEN`, `AWS_CA_BUNDLE`.

Consulta il [Manuale utente](docs/MANUAL_IT.md) per le regole dettagliate sul valore `0`, le conversioni tra unità (`20M` decimale vs `20MiB` binario) e il dimensionamento di disco e banda.

## Comandi

| Comando | Descrizione | Scrive sulla destinazione |
| :--- | :--- | :--- |
| `migration list` | Elenca tutti i bucket sorgente con i relativi timestamp di creazione (UTC) | No |
| `migration scan` | Inventario single-threaded tramite `ListObjectsV2` nel database SQLite locale | No |
| `migration run` | **Consigliato**: scansiona e poi copia gli oggetti `pending` e `failed` | Sì (condizionale, non sovrascrive mai) |
| `migration migrate` | Copia gli oggetti `pending` e `failed` a partire da una scansione già completata | Sì (condizionale, non sovrascrive mai) |
| `migration status` | Stampa i contatori per bucket da SQLite locale (sicuro durante l'esecuzione) | No |
| `migration diff` | Verifica bucket, dimensioni, metadati preservati e SHA-256 integrale | No (legge entrambi i corpi; senza throttling) |

Flag principali:
- `--strict` su `run` / `migrate`: termina con errore se nel database di stato rimangono oggetti in stato `pending`, `failed`, `conflict` o `skipped` (incluse esecuzioni precedenti).
- `--extra` su `diff`: segnala anche le chiavi presenti solo sulla destinazione (informativo; non determina da solo un errore).
- `--strict` su `diff`: termina con errore anche in presenza di bucket o chiavi esistenti solo sulla destinazione.
- `--issues-jsonl <nuovo-percorso>` su `diff`: scrive in streaming ogni discrepanza (`bucket`, `key`, `kind`, `detail`) in un nuovo file JSON Lines senza mai sovrascrivere file esistenti.

## Ambito della migrazione

- **Migrato**: contenuto della versione corrente dell'oggetto, `Content-Type` (normalizzato ad `application/octet-stream` se assente), `Cache-Control`, `Content-Disposition`, `Content-Encoding`, `Content-Language`, `Expires` e metadati utente `x-amz-meta-*`.
- **Non migrato**: cronologia delle versioni, delete marker, tag degli oggetti, ACL, classe di storage, parametri SSE del sorgente, Object Lock / retention / legal hold, policy dei bucket, CORS e regole di ciclo di vita (lifecycle).

## Test

```bash
go test ./...
go test -race ./...
go vet ./...

# Verifica opzionale su servizio reale con due istanze RustFS locali isolate:
python3 scripts/audit-local-rustfs.py \
  --rustfs-binary /absolute/path/to/rustfs --expect-version 1.0.4
```

## Licenza

Distribuito con licenza [Apache License 2.0](LICENSE). Copyright 2024–2026 RustFS, Inc.
