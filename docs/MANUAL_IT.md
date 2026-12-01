# Manuale utente di RustFS Migration

[English](MANUAL.md) | [Français](MANUAL_FR.md) | **Italiano** | [Deutsch](MANUAL_DE.md) | [Español](MANUAL_ES.md) | [简体中文](MANUAL_ZH.md) | [日本語](MANUAL_JA.md) | [한국어](MANUAL_KO.md)

← Torna al [README](../README_IT.md)

`migration` è uno strumento sicuro per la migrazione unidirezionale offline e di passaggio in produzione (cutover) tra cluster di object storage compatibili S3 (come RustFS e MinIO). Copia la versione corrente degli oggetti da un cluster sorgente (`old`) a un cluster di destinazione (`new`) senza mai sovrascrivere né cancellare i dati esistenti.

Il suo funzionamento si fonda su quattro garanzie operative rigorose:

- **Non sovrascrive mai**: ogni commit di un oggetto sul cluster di destinazione invia un header atomico `If-None-Match: *` (sia su `PutObject` sia su `CompleteMultipartUpload`). Se una chiave esiste già sulla destinazione, lo strumento legge entrambi i corpi degli oggetti per confrontarne i digest SHA-256 integrali e i metadati preservati: gli oggetti identici vengono marcati `done`, mentre quelli divergenti vengono annotati in `conflict.log` e lasciati intatti.
- **Non cancella mai**: lo strumento non invoca mai `DeleteObject` né `CopyObject`. Se un caricamento multipart fallisce a metà trasferimento, viene annullata esclusivamente quella sessione incompleta (`AbortMultipartUpload`).
- **Ripresa affidabile dopo interruzione**: l'inventario di ogni bucket e lo stato di ciascun oggetto vengono salvati in un database SQLite locale (modalità WAL con lock esclusivo in scrittura), consentendo arresti puliti e riprese a granularità di singolo oggetto.
- **Verifica di integrità end-to-end**: ogni oggetto appena caricato viene riletto dal cluster di destinazione per verificarne lunghezza esatta, SHA-256 integrale del corpo e metadati preservati, senza mai fare affidamento sugli ETag tra cluster diversi come prova di equivalenza.

```mermaid
flowchart LR
    freeze["1. Congela scritture e cancellazioni sul sorgente"] --> list["2. migration list — verifica connettività"]
    list --> run["3. migration run — scansione e copia"]
    run --> status["4. migration status — controllo avanzamento"]
    status --> diff["5. migration diff — verifica integrale SHA-256"]
    diff --> cutover["6. Revisione conflitti/skip e dismissione vecchio cluster"]
```

---

## 1. Casi d'uso e ambito della migrazione

### Casi d'uso tipici

- **Backfill per passaggio in produzione (cutover)**: le scritture di produzione sono già state dirottate verso il nuovo cluster (oppure sono sospese per una finestra di manutenzione) e occorre riallineare in sicurezza i dati storici dal cluster precedente.
- **Copia di archiviazione unidirezionale tra cluster**: replica di bucket specifici o di un'intera istanza di storage durante una finestra di congelamento in stato di quiete, con parità di contenuto verificabile.

### Incluso vs. escluso

| Categoria | Migrato / Supportato | Non migrato (da pianificare a parte) |
| :--- | :--- | :--- |
| **Dati degli oggetti** | Payload della versione corrente (inclusi oggetti da 0 byte e oggetti multipart da diversi gigabyte) | Cronologia delle versioni (Versioning), delete marker |
| **Header e metadati** | `Content-Type` (predefinito ad `application/octet-stream` se omesso), `Cache-Control`, `Content-Disposition`, `Content-Encoding`, `Content-Language`, `Expires`, metadati utente personalizzati `x-amz-meta-*` | Tag degli oggetti (Tagging), ACL degli oggetti, classe di storage |
| **Configurazione bucket e sicurezza** | Creazione automatica del bucket (`CreateBucket`) se mancante sulla destinazione; rispetto della crittografia server-side predefinita della destinazione | Policy dei bucket, regole di ciclo di vita (lifecycle), CORS, Object Lock / retention / legal hold, parametri SSE del sorgente |
| **Semantica di sincronizzazione** | Migrazione one-shot in finestra congelata, nuovi tentativi con ripresa dopo interruzione, backfill tramite nuova scansione | Replica continua in tempo reale, sincronizzazione bidirezionale active-active, propagazione delle cancellazioni tra cluster |

---

## 2. Prerequisiti e regole di sicurezza inderogabili

> [!IMPORTANT]
> `--source-frozen` (così come `source_frozen: true` / `SOURCE_FROZEN=true`) è esclusivamente una **conferma dell'operatore**. Non modifica le policy dei bucket né blocca le scritture in ingresso su S3. Applica sempre il congelamento esternamente a livello applicativo o sul gateway prima dell'esecuzione.

Verifica tutti e quattro i prerequisiti prima di intervenire sui bucket di produzione:

1. **Congela integralmente scritture e cancellazioni sul sorgente**
   Dall'avvio di `scan` / `run` fino al completamento della verifica finale con `diff` e del passaggio in produzione (cutover), nessuna scrittura, sovrascrittura, cancellazione applicativa o scadenza tramite regole di ciclo di vita (lifecycle) deve alterare i bucket sorgente.
2. **Sospendi o coordina con tombstone le cancellazioni sulla destinazione delle chiavi storiche**
   Se il traffico reale colpisce già il cluster di destinazione, non cancellare direttamente chiavi ancora presenti nell'inventario sorgente mentre la migrazione è in corso: in caso contrario una ripresa o una nuova scansione potrebbe ricopiare il vecchio oggetto. Se le cancellazioni non possono attendere, usa dei tombstone a livello applicativo.
3. **Verifica il supporto alla scrittura condizionale atomica sulla versione del server di destinazione**
   Il cluster di destinazione deve rispettare realmente e in modo atomico `If-None-Match: *` sia su `PutObject` sia su `CompleteMultipartUpload`. Un client non può compensare un server che ignori silenziosamente gli header condizionali.
4. **Predisponi credenziali IAM con privilegi minimi**

### Policy in sola lettura consigliata per il sorgente (`old`)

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

### Policy in lettura/scrittura consigliata per la destinazione (`new`)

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
> Quando migri un singolo bucket (ad esempio `bucket: "photos"`), restringi le risorse della policy ad `arn:aws:s3:::photos` e `arn:aws:s3:::photos/*` e rimuovi `s3:ListAllMyBuckets`. Se il bucket di destinazione esiste già, puoi omettere anche `s3:CreateBucket`.

---

## 3. Installazione e distribuzione

Scarica gli artifact ufficiali da [GitHub Releases](https://github.com/rustfs/migration/releases) e verifica il file `.sha256` o `SHA256SUMS` allegato prima dell'installazione.

### Debian / Ubuntu (`.deb`)

```bash
# amd64 (su host ARM64 usa rustfs-migration_0.3.0_arm64.deb)
sha256sum -c rustfs-migration_0.3.0_amd64.deb.sha256
sudo dpkg -i rustfs-migration_0.3.0_amd64.deb

migration --version
```

### RHEL / Rocky / AlmaLinux / CentOS (`.rpm`)

```bash
# x86_64 (su host ARM64 usa rustfs-migration-0.3.0-1.aarch64.rpm)
sha256sum -c rustfs-migration-0.3.0-1.x86_64.rpm.sha256
sudo rpm -Uvh rustfs-migration-0.3.0-1.x86_64.rpm

migration --version
```

Percorsi installati dai pacchetti `.deb` e `.rpm`:
- Binario: `/usr/bin/migration`
- Configurazione di esempio: `/etc/rustfs-migration/config.example.yaml`
- Documentazione e licenza: `/usr/share/doc/rustfs-migration/`

### Binario standalone Linux / archivio `.tar.gz`

```bash
sha256sum -c migration-linux-amd64.tar.gz.sha256
tar -xzf migration-linux-amd64.tar.gz
./migration --version
```

### Windows (`amd64`)

Verifica ed estrai `migration-windows-amd64.zip` (oppure esegui direttamente `migration-windows-amd64.exe`) in PowerShell:

```powershell
.\migration.exe --version
```

### Compilazione da sorgenti

Richiede Go 1.26 o successivo (utilizza un motore SQLite in pure Go; CGO non è necessario):

```bash
git clone https://github.com/rustfs/migration.git
cd migration
CGO_ENABLED=0 go build -trimpath -o bin/migration .
```

---

## 4. Avvio rapido in cinque minuti

Un flusso completo end-to-end per il passaggio in produzione (cutover):

```bash
# 1. Crea una directory dedicata al job, copia il template e proteggi i permessi
mkdir -p ./jobs/cutover-202611/spool
cp /etc/rustfs-migration/config.example.yaml ./jobs/cutover-202611/config.yaml
chmod 600 ./jobs/cutover-202611/config.yaml

# 2. Modifica ./jobs/cutover-202611/config.yaml con endpoint e chiavi di sorgente e destinazione

# 3. Verifica la connettività elencando i bucket sorgente (sola lettura)
migration list -c ./jobs/cutover-202611/config.yaml

# 4. Congela esternamente scritture e cancellazioni sul sorgente, quindi scansiona e copia con tetto in lettura dal sorgente di 30 MB/s
migration run -c ./jobs/cutover-202611/config.yaml --source-frozen --workers 16 --rate-limit 30M

# 5. Controlla i contatori locali di avanzamento (offline, zero traffico S3)
migration status -c ./jobs/cutover-202611/config.yaml

# 6. Mantieni entrambi i cluster in stato di quiete ed esegui la verifica integrale SHA-256 + metadati
migration diff -c ./jobs/cutover-202611/config.yaml --workers 32
```

> [!WARNING]
> **Non dismettere mai il cluster sorgente solo perché `migration run` ha restituito codice di uscita `0`.**
> Prima del passaggio in produzione (cutover), conferma `FAILED=0` e `PENDING=0` in `migration status`, verifica ogni voce `CONFLICT` e `SKIPPED` rispetto ai requisiti applicativi e accertati che `migration diff` termini con codice `0` durante una finestra stabile.

---

## 5. Riferimento configurazione e parametri

### File `config.yaml` completo e commentato

I file di configurazione devono contenere un solo documento YAML e **i nomi di campi sconosciuti vengono rifiutati immediatamente** (evitando che un refuso come `buckets:` trasformi silenziosamente un job su singolo bucket in una migrazione di tutti i bucket). Usa sempre `https://` su reti non fidate.

```yaml
old:                                              # Cluster sorgente (sola lettura, indirizzamento path-style)
  endpoint: "http://10.0.1.10:9000"               # Semplice http(s)://host:port; nessuna credenziale, ?query o #fragment
  access_key: "OLD_ACCESS_KEY"
  secret_key: "OLD_SECRET_KEY"
  region: "us-east-1"                             # Predefinito: us-east-1
  session_token: ""                               # Opzionale: token di sessione STS

new:                                              # Cluster di destinazione (lettura/scrittura; deve differire da old.endpoint)
  endpoint: "http://10.0.2.20:9000"
  access_key: "NEW_ACCESS_KEY"
  secret_key: "NEW_SECRET_KEY"
  region: "us-east-1"
  session_token: ""

# Ambito: imposta un nome bucket per la modalità singolo bucket, oppure "" per migrare tutti i bucket sorgente
bucket: ""

# Imposta true solo dopo aver congelato esternamente scritture e cancellazioni sul sorgente (oppure passa --source-frozen)
source_frozen: false

# Percorsi di stato dedicati per ciascun job — non condividere mai file di stato tra cluster diversi
db_path: "./jobs/cutover-202611/migration.db"
conflict_log: "./jobs/cutover-202611/conflict.log"

# Directory temporanea di spool e budget di prenotazione:
# Gli oggetti piccoli e le singole parti multipart vengono appoggiati su disco prima dell'upload.
# Se /tmp è un tmpfs (in RAM), fai puntare spool_dir a un volume dati reale.
spool_dir: "./jobs/cutover-202611/spool"          # Predefinito: la directory di db_path
spool_max_bytes: 1073741824                       # Budget concorrente per i file temporanei (predefinito: 1 GiB)

# Tuning di concorrenza e caricamento multipart
workers: 16                                       # Oggetti concorrenti (1..1024; 0 o omesso = 16)
multipart_threshold: 52428800                     # Oggetti >= questa soglia usano caricamento multipart (predefinito: 50 MiB)
multipart_part_size: 16777216                     # Dimensione singola parte (predefinito: 16 MiB; ammesso: 5 MiB..5 GiB)
multipart_concurrency: 4                          # Parti parallele per singolo oggetto grande (1..64; predefinito: 4)

# Tetto aggregato alla banda in lettura dal sorgente: 0 o omesso = illimitato; supporta 20M (decimale) o 20MiB (binario)
rate_limit: 0

# Paginazione delle liste, timeout header di risposta HTTP e budget di tentativi S3 per richiesta
list_max_keys: 100                                # Dimensione pagina ListObjectsV2 (1..1000; 0 o omesso = 100)
response_header_timeout: "60s"                    # Timeout header di risposta HTTP (0 o omesso = 60s; max 1h)
max_attempts: 5                                   # Tentativi S3 max per richiesta (1..100; 0 o omesso = 5)
```

### Ordine di precedenza

Quando la stessa opzione viene definita in più punti, la precedenza procede dal livello più alto al più basso:

**Flag CLI > Variabili d'ambiente > File YAML > Valori predefiniti**

Ad esempio, se il file YAML imposta `workers: 8`, l'ambiente definisce `WORKERS=32` e il comando passa `--workers 4`, il valore effettivo sarà **`4`**.

### Semantica dello `0` nei diversi livelli

Per prevenire errori involontari negli script di automazione, il valore `0` si comporta in modo diverso a seconda del livello in cui compare:

| Parametro | Omesso o `0` in YAML | `0` in variabile d'ambiente | `0` da CLI |
| :--- | :--- | :--- | :--- |
| `workers` | Predefinito (`16`) | **Errore** (deve essere un intero `>= 1`) | **Errore** (`--workers 0` rifiutato) |
| `multipart_concurrency` | Predefinito (`4`) | **Errore** (deve essere un intero `>= 1`) | **Errore** |
| `rate_limit` | **Illimitato** | **Illimitato** (sovrascrive il limite YAML) | **Illimitato** (`--rate-limit 0`) |
| `list_max_keys` | Predefinito (`100`) | **Errore** (deve essere `1..1000`) | **Errore** |
| `response_header_timeout` | Predefinito (`60s`) | **Errore** (deve essere `> 0` e `<= 1h`) | **Errore** |
| `max_attempts` | Predefinito (`5`) | **Errore** (deve essere `1..100`) | **Errore** |
| `multipart_threshold` | Predefinito (`50 MiB`) | Nessuna variabile d'ambiente | Nessun flag CLI |
| `multipart_part_size` | Predefinito (`16 MiB`) | Nessuna variabile d'ambiente | Nessun flag CLI |
| `spool_max_bytes` | Predefinito (`1 GiB`) | Nessuna variabile d'ambiente | Nessun flag CLI |

### Riferimento variabili d'ambiente

Quando non è opportuno salvare le credenziali su disco, lasciale vuote in `config.yaml` e iniettale tramite variabili d'ambiente:

| Variabile d'ambiente | Valore sovrascritto |
| :--- | :--- |
| `OLD_ENDPOINT`, `OLD_AK`, `OLD_SK`, `OLD_REGION`, `OLD_SESSION_TOKEN` | Endpoint, credenziali, regione e token STS del sorgente |
| `NEW_ENDPOINT`, `NEW_AK`, `NEW_SK`, `NEW_REGION`, `NEW_SESSION_TOKEN` | Endpoint, credenziali, regione e token STS della destinazione |
| `REGION` | Regione di fallback per gli endpoint privi di regione specifica |
| `BUCKET` | `bucket` (il flag CLI esplicito `--bucket ""` riporta comunque alla modalità tutti i bucket) |
| `DB_PATH`, `CONFLICT_LOG`, `SPOOL_DIR` | Percorsi locali di database di stato, log conflitti e directory di spool |
| `WORKERS`, `MULTIPART_CONCURRENCY` | Interi di concorrenza (`>= 1`, sole cifre senza unità di misura) |
| `RATE_LIMIT` | Tetto aggregato in lettura dal sorgente (es. `20M`, `50MiB`, `0`) |
| `LIST_MAX_KEYS` | Dimensione pagina `ListObjectsV2` (`1..1000`, predefinito `100`) |
| `RESPONSE_HEADER_TIMEOUT` | Timeout header di risposta HTTP (es. `60s`, `5m`; max `1h`) |
| `MAX_ATTEMPTS` (o `AWS_MAX_ATTEMPTS`) | Budget di tentativi S3 per richiesta (`1..100`, predefinito `5`) |
| `AWS_CA_BUNDLE` | Bundle Root CA PEM personalizzato per endpoint S3 HTTPS self-hosted |
| `SOURCE_FROZEN` | `true` o `false`, equivalente a `source_frozen` |

---

## 6. Sottocomandi e flussi operativi reali

### Riepilogo dei sottocomandi

| Sottocomando | Scopo | Scrive sulla destinazione | Concorrenza e throttling |
| :--- | :--- | :--- | :--- |
| `migration list` | Elenca i bucket sorgente con i timestamp di creazione UTC | No | Singola chiamata API; valida solo il sorgente |
| `migration scan` | Scorre `ListObjectsV2` e salva l'inventario degli oggetti in SQLite | No | **Single-threaded** (i token di paginazione S3 sono sequenziali; ignora `--workers` e `--rate-limit`) |
| `migration run` | **Consigliato**: esegue `scan` e poi `migrate` in sequenza per ogni bucket | Sì (non sovrascrive mai) | Scansione single-threaded; copia regolata da `workers`, `multipart_concurrency`, `rate_limit` |
| `migration migrate` | Elabora le righe `pending` e `failed` di una scansione **completata** | Sì (non sovrascrive mai) | Usa `workers`, `multipart_concurrency`, `rate_limit` |
| `migration status` | Stampa i contatori per bucket da SQLite locale (sicuro durante la migrazione) | No (offline) | Sola lettura locale |
| `migration diff` | Elenca il sorgente, esegue `HEAD` sulla destinazione e verifica SHA-256 integrale e metadati su entrambi i lati | No | Parallelizzato da `workers`; **non limitato da `rate_limit`** |

### Flag globali e specifici per comando

- **Flag globali**:
  - `-c, --config <percorso>`: file di configurazione YAML (predefinito `config.yaml`).
  - `--bucket <nome>`: sovrascrive il bucket selezionato per la migrazione; passa `--bucket ""` per forzare la modalità tutti i bucket.
  - `--workers <intero>`: sovrascrive il numero di worker concorrenti per oggetto (`>= 1`).
  - `--multipart-concurrency <intero>`: sovrascrive il numero di parti parallele per singolo oggetto grande (`>= 1`).
  - `--rate-limit <velocità>`: sovrascrive il tetto aggregato in lettura dal sorgente per `run` / `migrate` (`0` = illimitato).
  - `--list-max-keys <intero>`: sovrascrive la dimensione pagina di `ListObjectsV2` (`1..1000`, predefinito `100`).
  - `--response-header-timeout <durata>`: sovrascrive il timeout degli header di risposta HTTP (es. `60s`, `5m`; max `1h`).
  - `--max-attempts <intero>`: sovrascrive il budget di tentativi S3 per richiesta (`1..100`, predefinito `5`).
  - `--source-frozen`: conferma che scritture e cancellazioni sul sorgente sono state congelate esternamente.
- **Flag di `run` / `migrate`**:
  - `--strict`: modalità gate automatizzato. Restituisce codice di uscita diverso da zero se nel database di stato rimangono oggetti `pending`, `failed`, `conflict` o `skipped` (inclusi gli esiti di esecuzioni precedenti).
- **Flag di `diff`**:
  - `--extra`: segnala anche chiavi e bucket esistenti solo sulla destinazione (informativo; da solo non provoca il fallimento del comando).
  - `--strict`: considera come errore anche i bucket e le chiavi presenti solo sulla destinazione (abilita automaticamente `--extra`).
  - `--issues-jsonl <nuovo-percorso>`: scrive in streaming tutte le discrepanze in formato JSON Lines (`bucket`, `key`, `kind`, `detail`) in un nuovo file; rifiuta di sovrascrivere un file già esistente.

### Flussi operativi pratici

#### Flusso 1: Passaggio in produzione (cutover) standard su singolo bucket
```bash
migration run  -c config.yaml --source-frozen --bucket orders-2026 --workers 16 --rate-limit 50M
migration diff -c config.yaml --bucket orders-2026 --workers 32
```

#### Flusso 2: Migrazione in due fasi per bucket con milioni di oggetti
Esegui prima l'inventario per misurare il numero di oggetti e stimare la durata del trasferimento, poi avvia la copia nella finestra pianificata:
```bash
migration scan    -c config.yaml --bucket lake-raw
migration status  -c config.yaml --bucket lake-raw
migration migrate -c config.yaml --source-frozen --bucket lake-raw --workers 32 --rate-limit 120M
```

#### Flusso 3: Gate rigoroso per CI / cutover automatizzato
```bash
migration run  -c config.yaml --source-frozen --strict
migration diff -c config.yaml --strict --issues-jsonl ./audit/diff-report.jsonl
```

#### Flusso 4: Passaggio di pre-riscaldamento (pre-warm) + passaggio finale in finestra di congelamento breve
Sebbene `migration` non sia un demone di replica continua, sui cluster di grandi dimensioni è prassi eseguire un passaggio di pre-riscaldamento prima della finestra di manutenzione (a condizione di sospendere le cancellazioni distruttive), entrare poi nella finestra di congelamento completo e rilanciare `migration run -c config.yaml --source-frozen` per intercettare solo le chiavi aggiunte o modificate senza ricopiare gli oggetti `done` invariati, concludendo con `migration diff`.

---

## 7. Tuning delle prestazioni, throttling e pianificazione disco

### Modello di concorrenza e limiti

Il picco di richieste HTTP simultanee verso un singolo cluster è approssimativamente **`workers × multipart_concurrency`** (limiti rigidi: `workers <= 1024`, `multipart_concurrency <= 64` e `workers × multipart_concurrency <= 4096`). Il livello di trasporto utilizza HTTP/1.1 con connection pooling, un timeout configurabile di 60 secondi per impostazione predefinita sugli header di risposta (`response_header_timeout`), un timeout `max(90s, response_header_timeout)` su letture/scritture bloccate (le pause introdotte dal rate limiter tra una lettura e l'altra non fanno scattare questo timeout), 5 tentativi S3 predefiniti per richiesta (`max_attempts`) e pagine `ListObjectsV2` limitate (`list_max_keys`, predefinito `100`).

| Carico di lavoro / Sintomo | Tuning consigliato |
| :--- | :--- |
| **Milioni di piccoli oggetti (da KB a pochi MB)** | Aumenta `workers` (`32–64`); mantieni `multipart_concurrency` a `4` |
| **Dimensioni degli oggetti miste** | `workers: 16–32`, `multipart_concurrency: 4–8` |
| **Pochi archivi da molti GB / TB** | Riduci `workers` (`2–8`), aumenta `multipart_concurrency` (`8–16`) |
| **Errori 503 o timeout su reverse proxy (HAProxy / Nginx)** | Riduci prima `workers`; se gli oggetti grandi si bloccano, abbassa `multipart_concurrency` per restare sotto il `maxconn` del proxy |
| **Isolamento di un oggetto problematico** | Esegui temporaneamente con `--workers 1` per ottenere log serializzati |

> [!NOTE]
> `multipart_part_size` accetta valori compresi tra `5 MiB` e `5 GiB` (predefinito `16 MiB`). Se un oggetto dovesse superare il limite massimo S3 di `10.000` parti, lo strumento aumenta automaticamente la dimensione delle parti per quell'oggetto quanto basta.

### Limitazione di banda (throttling) e amplificazione in lettura

I suffissi non distinguono tra maiuscole e minuscole, accettano `/s` facoltativo e supportano valori decimali (ad esempio `1.5G`). **Distingui sempre tra `MB` decimale e `MiB` binario**:

| Sintassi | Formula | Byte / Secondo |
| :--- | :--- | :--- |
| `20M`, `20MB`, `20MB/s` | `20 × 1000 × 1000` | `20.000.000` |
| `20Mi`, `20MiB`, `20MiB/s` | `20 × 1024 × 1024` | `20.971.520` |
| `500K` / `500KiB` | `500 × 1000` / `500 × 1024` | `500.000` / `512.000` |
| `1G` / `1GiB` | `1000³` / `1024³` | `1.000.000.000` / `1.073.741.824` |
| `0` o omesso | — | **Illimitato** |

**Moltiplicatore di traffico reale da mettere in conto**:
- **Oggetti piccoli (`< 50 MiB`)**: 1× lettura dal sorgente (limitata da `rate_limit`) → 1× upload sulla destinazione → 1× rilettura di verifica dalla destinazione.
- **Oggetti multipart (`>= 50 MiB`)**: 1× letture a intervalli per le parti + 1× passaggio sequenziale di calcolo del digest sul sorgente prima del commit (**~2× letture totali dal sorgente, entrambe soggette a `rate_limit`**) → 1× upload sulla destinazione → 1× rilettura di verifica dalla destinazione.
- Gli upload verso la destinazione, le riletture dalla destinazione e `migration diff` (che legge integralmente entrambi i corpi) **non** sono soggetti a `rate_limit`. Se l'host di migrazione condivide una sola interfaccia di rete (NIC) per il traffico di sorgente e destinazione, imposta `rate_limit` intorno al 30–40% della capacità totale della NIC.

### Pianificazione dello spazio di spool (`spool_dir` e `spool_max_bytes`)

Ogni oggetto piccolo in trasferimento e ciascuna parte multipart attiva vengono appoggiati su un file temporaneo all'interno di `spool_dir` e rimossi subito dopo il trasferimento:
- `spool_max_bytes` (predefinito `1 GiB`) limita lo spazio temporaneo prenotabile simultaneamente all'interno di una singola esecuzione (riservando 1 byte extra per file per il rilevamento di sforamento).
- Se un singolo oggetto non suddiviso (`< multipart_threshold`) o una singola parte (`multipart_part_size`) supera `spool_max_bytes`, quell'oggetto fallisce immediatamente: aumenta `spool_max_bytes` ogni volta che incrementi `multipart_threshold` o `multipart_part_size`.
- I file temporanei rimasti orfani in seguito a `SIGKILL` o a un'interruzione di corrente esulano dal contatore in memoria del budget. Monta `spool_dir` su un disco dedicato con ampio margine e pulisci eventuali file residui solo dopo aver confermato che non vi sia alcun processo di migrazione attivo.

---

## 8. Ripresa dopo interruzione, ciclo di vita degli oggetti e analisi dei conflitti

### Gestione dei segnali e ripristino

- **Primo `SIGINT` (`Ctrl+C`) o `SIGTERM`**: avvia l'arresto controllato (graceful shutdown): interrompe l'assegnazione di nuovi job, annulla le richieste in corso, invoca `AbortMultipartUpload` sulle sessioni attive, completa il flush dei commit SQLite già terminati ed esce con codice `1`.
- **Secondo `SIGINT` o `SIGTERM`**: termina immediatamente con codice di uscita `130`. Configura sul cluster di destinazione una regola di ciclo di vita (lifecycle) S3 per far scadere i caricamenti multipart incompleti dopo N giorni, a tutela contro terminazioni forzate o blackout.
- **Ripresa**: esegui `migration migrate -c config.yaml --source-frozen` (oppure rilancia `migration run`). Le righe `done`, `conflict` e `skipped` vengono saltate; solo gli oggetti `pending` e `failed` vengono ritentati a granularità di singolo oggetto.

### Macchina a stati degli oggetti

```mermaid
stateDiagram-v2
    [*] --> pending: scan rileva un oggetto nuovo o modificato sul sorgente
    pending --> done: Caricato e verificato via SHA-256 / già identico su destinazione
    pending --> conflict: Chiave già presente su destinazione con dimensione, SHA-256 o metadati diversi
    pending --> skipped: GET sul sorgente restituisce con certezza 404 NoSuchKey
    pending --> failed: Timeout, annullamento, mutazione sul sorgente o mismatch del digest
    failed --> done: Nuovo tentativo di migrate riuscito
    failed --> conflict: Nuovo tentativo di migrate rileva un oggetto divergente su destinazione
    failed --> pending: Nuova scansione aggiorna l'inventario
    skipped --> pending: La chiave riappare in una scansione successiva
```

| Stato | Significato |
| :--- | :--- |
| `pending` | Registrato nell'inventario SQLite e in attesa di essere copiato. |
| `done` | Caricato e verificato tramite rilettura integrale SHA-256 + metadati dalla destinazione, oppure oggetto preesistente sulla destinazione verificato identico su entrambi i lati. |
| `conflict` | La chiave esiste già sulla destinazione (anche a seguito di una race condition atomica su `If-None-Match: *`) e differisce per dimensione, digest SHA-256 o metadati preservati. **L'oggetto sulla destinazione resta intatto** e l'evento viene annotato in `conflict.log`. |
| `skipped` | Assegnato esclusivamente quando una `GET` completa sul sorgente restituisce con certezza `404 NoSuchKey`. Annullamenti, timeout e interruzioni `NoSuchUpload` passano a `failed` così da essere ritentati in sicurezza. |
| `failed` | Errore di rete o timeout, variazione dell'ETag sorgente tra scansione e copia, oppure fallimento della verifica. La causa esatta è memorizzata in SQLite (`objects.last_error`). |

### File di stato e formato di `conflict.log`

- **Nomenclatura singolo bucket vs. tutti i bucket**:
  - Singolo bucket: utilizza alla lettera `db_path` (es. `migration.db`) e `conflict_log` (`conflict.log`).
  - Tutti i bucket (`bucket: ""`): conserva il nome base configurato e aggiunge il nome del bucket (es. `./state/job1.db` → `./state/job1-photos.db`, `./state/job1-logs.db`).
- **Vincolo di identità e file di lock**: ogni database si vincola in modo permanente al nome del bucket e agli endpoint normalizzati di sorgente e destinazione, protetto da un file `.lock` dedicato contro scrittori concorrenti (il comando in sola lettura `status` può girare in parallelo a una migrazione attiva). Non eliminare mai `.db`, `.db-wal`, `.db-shm` o `.db.lock` mentre un job è in esecuzione.
- **Formato di `conflict.log`**: righe delimitate da tabulazione con timestamp RFC3339 UTC (le chiavi oggetto che contengono caratteri di controllo, backslash o virgolette iniziali vengono racchiuse con escape in stile Go):
  ```text
  <chiave-oggetto>	<LastModified-sorgente>	<LastModified-destinazione>
  ```

---

## 9. Codici di uscita e risoluzione dei problemi (FAQ)

### Codici di uscita

| Codice | Significato |
| :--- | :--- |
| `0` | Comando completato senza errori di trasferimento o verifica (nota: senza `--strict`, righe `conflict` e `skipped` restituiscono comunque `0`) |
| `1` | Configurazione o flag non validi, `--source-frozen` mancante, scansione incompleta, errori nella copia degli oggetti, database di stato mancante su `status`, discrepanze/errori su `diff`, fallimento del gate `--strict` o annullamento tramite segnale controllato |
| `130` | Terminazione forzata immediata al secondo `SIGINT` / `SIGTERM` |

### Errori comuni e soluzioni

| Errore / Sintomo | Causa e soluzione |
| :--- | :--- |
| `migration requires frozen source writes and deletes...` | Il congelamento non è stato confermato. Ferma esternamente scritture e cancellazioni sul sorgente, quindi passa `--source-frozen` o imposta `source_frozen: true`. |
| `migration requires an existing completed scan; run scan or run first` | `migrate` è stato invocato senza una generazione di scansione completata (DB mancante o `scan` precedente interrotto). Porta a termine `scan` oppure usa `run`. |
| `no state DBs found; run scan first` | `status` è stato eseguito prima di qualsiasi scansione o con un `db_path` errato. Verifica `-c` ed esegui prima `scan`. |
| `state DB ... is in use by another writer` | Un altro processo `migration` detiene il lock esclusivo in scrittura su questo DB. Assicurati che operi un solo scrittore per ciascun file di stato. |
| `state ... bound to "...", expected "..."` o discrepanza di endpoint | Riutilizzo di un DB di stato vincolato a un altro bucket o cluster (oppure un DB legacy privo di vincolo con righe già elaborate). Assegna al nuovo job una directory di stato pulita. |
| `workers must be >= 1` / `env WORKERS="..." is not an integer` | `WORKERS` / `--workers` è stato impostato a `0`, a un numero negativo o a un valore di banda come `20M`. Per limitare la banda usa `--rate-limit 20M` / `RATE_LIMIT=20M`. |
| `concurrency exceeds resource limits` | Superati i limiti di sicurezza (`workers <= 1024`, `multipart_concurrency <= 64`, prodotto `<= 4096`). Riduci uno o entrambi i parametri. |
| `multipart_part_size must be >= 5242880 (5 MiB)` | S3 rifiuta parti non finali più piccole di 5 MiB. Usa il valore predefinito `16777216` (16 MiB) o superiore. |
| Errore su un oggetto per superamento del budget `spool_max_bytes` | Un singolo oggetto non suddiviso o una singola parte supera `spool_max_bytes` (predefinito 1 GiB). Aumenta `spool_max_bytes` oppure riduci `multipart_part_size` / `multipart_threshold`. |
| L'aumento di `--workers` non velocizza la fase `scan` | Comportamento previsto: la paginazione di `ListObjectsV2` è intrinsecamente sequenziale. `--workers` accelera la copia e `diff`. |
| `ListObjectsV2 ... net/http: timeout awaiting response headers` | Elencazione profonda su HDD lenti, milioni di piccoli oggetti/delete marker o un proxy ha superato `response_header_timeout`. Riduci `--list-max-keys` (es. `20`–`50`), aumenta `--response-header-timeout` (es. `5m`), aumenta `--max-attempts` (es. `10`) e collegati direttamente a un nodo storage sorgente sano. |
| Banda elevata durante `diff` nonostante `--rate-limit` | Comportamento previsto: `rate_limit` limita solo le letture dal sorgente in `run` / `migrate`; `diff` legge integralmente entrambi i corpi alla massima velocità. Pianifica `diff` nelle fasce a basso traffico. |
| `create diff JSONL: ... file exists` | `--issues-jsonl` rifiuta di sovrascrivere file di audit esistenti. Specifica un nuovo percorso di output. |
