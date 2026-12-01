# Manuel utilisateur de RustFS Migration

[English](MANUAL.md) | **Français** | [Italiano](MANUAL_IT.md) | [Deutsch](MANUAL_DE.md) | [Español](MANUAL_ES.md) | [简体中文](MANUAL_ZH.md) | [日本語](MANUAL_JA.md) | [한국어](MANUAL_KO.md)

← Retour au [README](../README_FR.md)

`migration` est un outil fiable de migration unidirectionnelle, conçu pour les transferts hors ligne et les bascules de clusters de stockage objet compatibles S3 (tels que RustFS et MinIO). Il copie les objets courants d'un cluster source (`old`) vers un cluster de destination (`new`) sans jamais écraser ni supprimer de données existantes.

Sa conception s'articule autour de quatre garanties d'exploitation :

- **Aucun écrasement** : chaque validation d'objet sur la destination inclut un en-tête atomique `If-None-Match: *` (`PutObject` et `CompleteMultipartUpload`). Lorsqu'une clé existe déjà sur la cible, l'outil relit le contenu intégral des deux objets afin de comparer leurs empreintes SHA-256 et leurs métadonnées conservées : les objets identiques sont marqués `done`, tandis que les objets divergents sont consignés dans `conflict.log` et laissés intacts.
- **Aucune suppression** : l'outil n'émet jamais `DeleteObject` ni `CopyObject`. Si un envoi partitionné (*multipart*) échoue en cours de transfert, seule cette session incomplète est annulée (`AbortMultipartUpload`).
- **Reprise après interruption** : l'inventaire de chaque bucket et l'état de chaque objet sont persistés dans une base SQLite locale (en mode WAL avec verrou exclusif en écriture), permettant un arrêt propre et une reprise au niveau de l'objet.
- **Vérification d'intégrité de bout en bout** : chaque objet nouvellement téléversé est relu depuis la destination afin de vérifier sa taille exacte, son empreinte SHA-256 intégrale et ses métadonnées conservées, sans jamais considérer les ETag inter-clusters comme une preuve d'identité.

```mermaid
flowchart LR
    freeze["1. Geler les écritures et suppressions côté source"] --> list["2. migration list : test de connectivité"]
    list --> run["3. migration run : scan et copie"]
    run --> status["4. migration status : suivi de l'avancement"]
    status --> diff["5. migration diff : audit SHA-256 intégral"]
    diff --> cutover["6. Vérifier conflits/objets ignorés puis décommissionner l'ancien cluster"]
```

---

## 1. Cas d'usage et périmètre de migration

### Cas d'usage typiques

- **Rattrapage lors d'une bascule de cluster** : les écritures de production ont déjà basculé vers le nouveau cluster (ou sont suspendues le temps d'une fenêtre de maintenance) et les données historiques de l'ancien cluster doivent être rapatriées en toute sécurité.
- **Copie d'archivage unidirectionnelle inter-clusters** : réplication de certains buckets ou d'une instance de stockage complète durant une fenêtre de gel au repos, avec parité de contenu vérifiable.

### Périmètre inclus et exclu

| Catégorie | Migré / Pris en charge | Non migré (à planifier séparément) |
| :--- | :--- | :--- |
| **Données objet** | Contenu de la version courante des objets (y compris objets de 0 octet et objets partitionnés de plusieurs gigaoctets) | Historique des versions (*Versioning*), marqueurs de suppression (*delete markers*) |
| **En-têtes et métadonnées** | `Content-Type` (`application/octet-stream` par défaut lorsqu'il est absent), `Cache-Control`, `Content-Disposition`, `Content-Encoding`, `Content-Language`, `Expires`, métadonnées utilisateur personnalisées `x-amz-meta-*` | Tags d'objet (*Tagging*), ACL d'objet, classe de stockage |
| **Configuration du bucket et sécurité** | Création automatique du bucket (`CreateBucket`) s'il est absent sur la cible ; respect du chiffrement côté serveur par défaut de la cible | Politiques de bucket, règles de cycle de vie, CORS, Object Lock / rétention / conservation légale, paramètres SSE de la source |
| **Sémantique de synchronisation** | Migration ponctuelle en fenêtre gelée, reprise après interruption, nouveau scan de rattrapage | Réplication continue en temps réel, synchronisation bidirectionnelle actif-actif, propagation inter-clusters des suppressions |

---

## 2. Prérequis et garde-fous de sécurité

> [!IMPORTANT]
> `--source-frozen` (ainsi que `source_frozen: true` / `SOURCE_FROZEN=true`) est strictement une **confirmation de l'opérateur**. Cette option ne modifie aucune politique de bucket et ne bloque aucun trafic client sur S3. Appliquez toujours le gel en externe, au niveau applicatif ou de la passerelle, avant de lancer la migration.

Validez ces quatre prérequis avant toute intervention sur des buckets de production :

1. **Effectuez un gel complet des écritures et suppressions côté source**
   Du début du `scan` / `run` jusqu'à la fin de la vérification `diff` et de la bascule du trafic, aucune écriture, aucun écrasement, aucune suppression applicative ni aucune expiration liée au cycle de vie ne doit altérer les buckets source.
2. **Suspendez ou coordonnez par *tombstones* les suppressions d'anciennes clés sur la cible**
   Si du trafic actif sollicite déjà le cluster de destination, ne supprimez pas directement les clés encore présentes dans l'inventaire source tant que la migration est en cours : une reprise ou un nouveau scan recopierait sinon l'ancien objet. Utilisez des *tombstones* applicatifs si les suppressions ne peuvent pas attendre.
3. **Vérifiez la prise en charge des écritures conditionnelles atomiques sur la cible**
   La version déployée du serveur de destination doit réellement appliquer l'en-tête atomique `If-None-Match: *` sur `PutObject` et sur `CompleteMultipartUpload`. Un client ne peut pas compenser un serveur qui ignore silencieusement les en-têtes conditionnels.
4. **Provisionnez des identifiants IAM selon le principe du moindre privilège**

### Politique en lecture seule recommandée pour la source (`old`)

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

### Politique en lecture/écriture recommandée pour la destination (`new`)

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
> Pour migrer un seul bucket (par exemple `bucket: "photos"`), restreignez les ressources de la politique à `arn:aws:s3:::photos` et `arn:aws:s3:::photos/*` et retirez `s3:ListAllMyBuckets`. Si le bucket cible est préalablement créé, `s3:CreateBucket` peut également être retiré.

---

## 3. Installation et déploiement

Téléchargez les paquets officiels depuis [GitHub Releases](https://github.com/rustfs/migration/releases) et contrôlez leur intégrité à l'aide du fichier `.sha256` ou `SHA256SUMS` associé avant toute installation.

### Debian / Ubuntu (`.deb`)

```bash
# amd64 (utilisez rustfs-migration_0.3.0_arm64.deb sur les hôtes ARM64)
sha256sum -c rustfs-migration_0.3.0_amd64.deb.sha256
sudo dpkg -i rustfs-migration_0.3.0_amd64.deb

migration --version
```

### RHEL / Rocky / AlmaLinux / CentOS (`.rpm`)

```bash
# x86_64 (utilisez rustfs-migration-0.3.0-1.aarch64.rpm sur les hôtes ARM64)
sha256sum -c rustfs-migration-0.3.0-1.x86_64.rpm.sha256
sudo rpm -Uvh rustfs-migration-0.3.0-1.x86_64.rpm

migration --version
```

Chemins installés par les paquets `.deb` et `.rpm` :
- Binaire : `/usr/bin/migration`
- Exemple de configuration : `/etc/rustfs-migration/config.example.yaml`
- Documentation et licence : `/usr/share/doc/rustfs-migration/`

### Binaire autonome Linux / Archive `.tar.gz`

```bash
sha256sum -c migration-linux-amd64.tar.gz.sha256
tar -xzf migration-linux-amd64.tar.gz
./migration --version
```

### Windows (`amd64`)

Vérifiez et extrayez `migration-windows-amd64.zip` (ou exécutez directement `migration-windows-amd64.exe`) dans PowerShell :

```powershell
.\migration.exe --version
```

### Compilation depuis les sources

Nécessite Go 1.26 ou une version ultérieure (s'appuie sur un moteur SQLite en pur Go, sans CGO) :

```bash
git clone https://github.com/rustfs/migration.git
cd migration
CGO_ENABLED=0 go build -trimpath -o bin/migration .
```

---

## 4. Démarrage rapide en cinq minutes

Exemple complet de bascule en production de bout en bout :

```bash
# 1. Créer un répertoire dédié à la tâche, copier le modèle et restreindre ses droits
mkdir -p ./jobs/cutover-202611/spool
cp /etc/rustfs-migration/config.example.yaml ./jobs/cutover-202611/config.yaml
chmod 600 ./jobs/cutover-202611/config.yaml

# 2. Éditer ./jobs/cutover-202611/config.yaml avec les points de terminaison et clés source/cible

# 3. Vérifier la connectivité en listant les buckets source (lecture seule)
migration list -c ./jobs/cutover-202611/config.yaml

# 4. Geler les écritures et suppressions sur la source en externe, puis scanner et copier à 30 Mo/s max côté source
migration run -c ./jobs/cutover-202611/config.yaml --source-frozen --workers 16 --rate-limit 30M

# 5. Vérifier les compteurs d'avancement en local (hors ligne, aucun trafic S3)
migration status -c ./jobs/cutover-202611/config.yaml

# 6. Maintenir les deux clusters au repos et lancer la vérification intégrale SHA-256 + métadonnées
migration diff -c ./jobs/cutover-202611/config.yaml --workers 32
```

> [!WARNING]
> **Ne décommissionnez jamais le cluster source uniquement parce que `migration run` a retourné le code de sortie `0`.**
> Avant la bascule, vérifiez que `migration status` affiche `FAILED=0` et `PENDING=0`, auditez chaque entrée `CONFLICT` et `SKIPPED` au regard des attentes applicatives, et assurez-vous que `migration diff` se termine avec le code `0` durant une fenêtre stable.

---

## 5. Référence de configuration et des paramètres

### Fichier `config.yaml` complet et annoté

Un fichier de configuration doit contenir exactement un seul document YAML, et **tout nom de champ inconnu est rejeté immédiatement** (ce qui évite qu'une faute de frappe comme `buckets:` ne transforme silencieusement la migration d'un seul bucket en migration de tout le cluster). Utilisez systématiquement `https://` sur les réseaux non approuvés.

```yaml
old:                                              # Cluster source (lecture seule, adressage path-style)
  endpoint: "http://10.0.1.10:9000"               # URL simple http(s)://hote:port ; sans identifiants, ?requete ni #fragment
  access_key: "OLD_ACCESS_KEY"
  secret_key: "OLD_SECRET_KEY"
  region: "us-east-1"                             # Par défaut : us-east-1
  session_token: ""                               # Jeton de session STS (facultatif)

new:                                              # Cluster cible (lecture/écriture ; doit différer de old.endpoint)
  endpoint: "http://10.0.2.20:9000"
  access_key: "NEW_ACCESS_KEY"
  secret_key: "NEW_SECRET_KEY"
  region: "us-east-1"
  session_token: ""

# Périmètre : indiquez un nom de bucket pour le mode bucket unique, ou "" pour migrer tous les buckets source
bucket: ""

# Passer à true uniquement après le gel externe des écritures/suppressions source (ou utiliser --source-frozen)
source_frozen: false

# Chemins d'état dédiés à chaque migration : ne partagez jamais ces fichiers entre des clusters différents
db_path: "./jobs/cutover-202611/migration.db"
conflict_log: "./jobs/cutover-202611/conflict.log"

# Répertoire tampon (spool) et budget de réservation :
# Les petits objets et chaque partie d'un envoi partitionné transitent sur disque avant téléversement.
# Si /tmp est monté en tmpfs (RAM), dirigez spool_dir vers un véritable volume de données.
spool_dir: "./jobs/cutover-202611/spool"          # Par défaut, le répertoire contenant db_path
spool_max_bytes: 1073741824                       # Budget simultané de fichiers temporaires (par défaut : 1 GiB)

# Concurrence et réglage de l'envoi partitionné (multipart)
workers: 16                                       # Objets traités en parallèle (1..1024 ; 0 ou omis = 16)
multipart_threshold: 52428800                     # Envoi partitionné activé pour les objets >= cette taille (défaut : 50 MiB)
multipart_part_size: 16777216                     # Taille d'une partie (défaut : 16 MiB ; plage autorisée : 5 MiB..5 GiB)
multipart_concurrency: 4                          # Parties parallèles par gros objet (1..64 ; défaut : 4)

# Plafond global de lecture côté source : 0 ou omis = illimité ; accepte 20M (décimal) ou 20MiB (binaire)
rate_limit: 0

# Pagination du listage, délai d'attente des en-têtes HTTP et budget de tentatives S3 par requête
list_max_keys: 100                                # Taille de page ListObjectsV2 (1..1000 ; 0 ou omis = 100)
response_header_timeout: "60s"                    # Délai d'attente des en-têtes HTTP (0 ou omis = 60s ; max. 1h)
max_attempts: 5                                   # Nombre maximal de tentatives S3 par requête (1..100 ; 0 ou omis = 5)
```

### Ordre de priorité

Lorsqu'un même paramètre est défini à plusieurs endroits, la priorité s'applique de la plus forte à la plus faible :

**Options CLI > Variables d'environnement > Fichier YAML > Valeurs par défaut intégrées**

Par exemple, si le YAML indique `workers: 8`, que l'environnement définit `WORKERS=32` et que la commande passe `--workers 4`, la valeur retenue est **`4`**.

### Comportement de la valeur `0` selon la source

Afin de prévenir les erreurs de saisie dans les scripts d'automatisation, la valeur `0` obéit à des règles distinctes selon le niveau où elle est fournie :

| Paramètre | Omis ou `0` dans le YAML | `0` en variable d'environnement | `0` en option CLI |
| :--- | :--- | :--- | :--- |
| `workers` | Défaut (`16`) | **Erreur** (entier `>= 1` requis) | **Erreur** (`--workers 0` refusé) |
| `multipart_concurrency` | Défaut (`4`) | **Erreur** (entier `>= 1` requis) | **Erreur** |
| `rate_limit` | **Illimité** | **Illimité** (annule le plafond YAML) | **Illimité** (`--rate-limit 0`) |
| `list_max_keys` | Défaut (`100`) | **Erreur** (doit être entre `1..1000`) | **Erreur** |
| `response_header_timeout` | Défaut (`60s`) | **Erreur** (doit être `> 0` et `<= 1h`) | **Erreur** |
| `max_attempts` | Défaut (`5`) | **Erreur** (doit être entre `1..100`) | **Erreur** |
| `multipart_threshold` | Défaut (`50 MiB`) | Pas de variable d'env. | Pas d'option CLI |
| `multipart_part_size` | Défaut (`16 MiB`) | Pas de variable d'env. | Pas d'option CLI |
| `spool_max_bytes` | Défaut (`1 GiB`) | Pas de variable d'env. | Pas d'option CLI |

### Référence des variables d'environnement

Si vous préférez ne pas stocker de secrets sur disque, laissez les clés vides dans `config.yaml` et injectez-les par variables d'environnement :

| Variable d'environnement | Remplace |
| :--- | :--- |
| `OLD_ENDPOINT`, `OLD_AK`, `OLD_SK`, `OLD_REGION`, `OLD_SESSION_TOKEN` | Point de terminaison, identifiants, région et jeton STS de la source |
| `NEW_ENDPOINT`, `NEW_AK`, `NEW_SK`, `NEW_REGION`, `NEW_SESSION_TOKEN` | Point de terminaison, identifiants, région et jeton STS de la destination |
| `REGION` | Région de repli pour tout point de terminaison dont la région n'est pas définie |
| `BUCKET` | `bucket` (l'option explicite `--bucket ""` en CLI rétablit tout de même le mode tous les buckets) |
| `DB_PATH`, `CONFLICT_LOG`, `SPOOL_DIR` | Chemins de la base d'état locale, du journal de conflits et du répertoire tampon |
| `WORKERS`, `MULTIPART_CONCURRENCY` | Entiers de concurrence (`>= 1`, chiffres uniquement, sans unité) |
| `RATE_LIMIT` | Plafond global de lecture côté source (ex. `20M`, `50MiB`, `0`) |
| `LIST_MAX_KEYS` | Taille de page `ListObjectsV2` (`1..1000`, défaut `100`) |
| `RESPONSE_HEADER_TIMEOUT` | Délai d'attente des en-têtes de réponse HTTP (ex. `60s`, `5m` ; max. `1h`) |
| `MAX_ATTEMPTS` (ou `AWS_MAX_ATTEMPTS`) | Nombre maximal de tentatives S3 par requête (`1..100`, défaut `5`) |
| `AWS_CA_BUNDLE` | Fichier PEM d'autorité de certification racine personnalisée pour les points de terminaison HTTPS S3 auto-hébergés |
| `SOURCE_FROZEN` | `true` ou `false`, équivalent à `source_frozen` |

---

## 6. Sous-commandes et scénarios d'exploitation

### Récapitulatif des sous-commandes

| Sous-commande | Rôle | Écritures sur la cible | Concurrence et limitation de débit |
| :--- | :--- | :--- | :--- |
| `migration list` | Liste les buckets source et leur date de création UTC | Non | Un seul appel API ; vérifie uniquement la source |
| `migration scan` | Parcourt `ListObjectsV2` et enregistre l'inventaire des objets dans SQLite | Non | **Mono-thread** (les jetons de pagination S3 sont séquentiels ; ignore `--workers` et `--rate-limit`) |
| `migration run` | **Recommandé** : exécute `scan` puis `migrate` successivement pour chaque bucket | Oui (sans écrasement) | Scan mono-thread ; copie pilotée par `workers`, `multipart_concurrency` et `rate_limit` |
| `migration migrate` | Traite les lignes `pending` et `failed` d'un scan **terminé** | Oui (sans écrasement) | Piloté par `workers`, `multipart_concurrency` et `rate_limit` |
| `migration status` | Affiche les compteurs par bucket depuis la base SQLite locale (utilisable pendant une migration) | Non (hors ligne) | Lecture locale uniquement |
| `migration diff` | Liste la source, interroge la cible via `HEAD` et vérifie les empreintes SHA-256 intégrales et métadonnées des deux côtés | Non | Parallélisé via `workers` ; **non soumis à `rate_limit`** |

### Options globales et spécifiques aux commandes

- **Options globales** :
  - `-c, --config <chemin>` : fichier de configuration YAML (`config.yaml` par défaut).
  - `--bucket <nom>` : surcharge le bucket cible ; passez `--bucket ""` pour forcer le mode tous les buckets.
  - `--workers <entier>` : surcharge le nombre d'objets traités en parallèle (`>= 1`).
  - `--multipart-concurrency <entier>` : surcharge le nombre de parties parallèles par gros objet (`>= 1`).
  - `--rate-limit <debit>` : surcharge le plafond global de lecture source pour `run` / `migrate` (`0` = illimité).
  - `--list-max-keys <entier>` : surcharge la taille de page `ListObjectsV2` (`1..1000`, défaut `100`).
  - `--response-header-timeout <duree>` : surcharge le délai d'attente des en-têtes HTTP (ex. `60s`, `5m` ; max. `1h`).
  - `--max-attempts <entier>` : surcharge le nombre maximal de tentatives S3 par requête (`1..100`, défaut `5`).
  - `--source-frozen` : confirme que les écritures et suppressions côté source ont été gelées en externe.
- **Options de `run` / `migrate`** :
  - `--strict` : mode contrôle automatisé. Retourne un code non nul si la base d'état contient encore des objets `pending`, `failed`, `conflict` ou `skipped` (y compris issus d'exécutions antérieures).
- **Options de `diff`** :
  - `--extra` : signale également les clés et buckets présents uniquement sur la destination (informatif ; ne déclenche pas d'échec à lui seul).
  - `--strict` : considère aussi comme des échecs les buckets et clés présents uniquement sur la destination (active automatiquement `--extra`).
  - `--issues-jsonl <nouveau-chemin>` : écrit en continu chaque écart au format JSON Lines (`bucket`, `key`, `kind`, `detail`) dans un fichier neuf ; refuse d'écraser un fichier existant.

### Scénarios opérationnels courants

#### Scénario 1 : Bascule standard d'un bucket unique
```bash
migration run  -c config.yaml --source-frozen --bucket orders-2026 --workers 16 --rate-limit 50M
migration diff -c config.yaml --bucket orders-2026 --workers 32
```

#### Scénario 2 : Migration en deux phases pour les buckets de plusieurs millions d'objets
Dressez d'abord l'inventaire pour mesurer la volumétrie et estimer la durée de transfert, puis lancez la copie durant la fenêtre planifiée :
```bash
migration scan    -c config.yaml --bucket lake-raw
migration status  -c config.yaml --bucket lake-raw
migration migrate -c config.yaml --source-frozen --bucket lake-raw --workers 32 --rate-limit 120M
```

#### Scénario 3 : Contrôle strict en CI / porte de validation automatisée
```bash
migration run  -c config.yaml --source-frozen --strict
migration diff -c config.yaml --strict --issues-jsonl ./audit/diff-report.jsonl
```

#### Scénario 4 : Passe de préchauffage + passe finale dans une courte fenêtre de gel
Bien que `migration` ne soit pas un démon de réplication temps réel, les clusters volumineux bénéficient souvent d'une passe de préchauffage avant la fenêtre de maintenance (à condition que les suppressions destructrices soient suspendues). Une fois entré dans la fenêtre de gel complet, relancez `migration run -c config.yaml --source-frozen` pour ne transférer que les clés ajoutées ou modifiées sans recopier les objets déjà `done`, puis terminez par `migration diff`.

---

## 7. Optimisation des performances, limitation de débit et dimensionnement disque

### Modèle de concurrence et limites

Le pic de requêtes HTTP simultanées vers un même cluster correspond approximativement à **`workers × multipart_concurrency`** (plafonds stricts : `workers <= 1024`, `multipart_concurrency <= 64` et `workers × multipart_concurrency <= 4096`). La couche transport impose HTTP/1.1 avec réutilisation des connexions, un délai maximal configurable de 60 secondes par défaut pour les en-têtes de réponse (`response_header_timeout`), un délai maximal `max(90s, response_header_timeout)` en cas de blocage lecture/écriture (les pauses introduites par le limiteur de débit entre deux lectures ne déclenchent pas ce délai d'expiration), 5 tentatives S3 par requête par défaut (`max_attempts`) et des pages `ListObjectsV2` bornées (`list_max_keys`, défaut `100`).

| Profil de charge / Symptôme | Réglage recommandé |
| :--- | :--- |
| **Millions de petits objets (quelques Ko à quelques Mo)** | Augmentez `workers` (`32–64`) ; conservez `multipart_concurrency` à `4` |
| **Tailles d'objets mixtes** | `workers: 16–32`, `multipart_concurrency: 4–8` |
| **Quelques archives de plusieurs Go / To** | Réduisez `workers` (`2–8`), augmentez `multipart_concurrency` (`8–16`) |
| **Erreurs 503 ou timeouts côté proxy inverse (HAProxy / Nginx)** | Abaissez d'abord `workers` ; si les gros objets saturent, réduisez `multipart_concurrency` pour rester sous la limite `maxconn` du proxy |
| **Isolement d'un objet problématique** | Relancez temporairement avec `--workers 1` pour obtenir des journaux séquentiels |

> [!NOTE]
> `multipart_part_size` accepte des valeurs comprises entre `5 MiB` et `5 GiB` (`16 MiB` par défaut). Si un objet dépasse la limite S3 de `10 000` parties, l'outil relève automatiquement la taille de partie pour cet objet.

### Limitation de bande passante et amplification des lectures

Les suffixes sont insensibles à la casse, un `/s` facultatif est accepté et les nombres décimaux (ex. `1.5G`) sont pris en charge. **Veillez à bien distinguer le mégaoctet décimal `MB` du mébioctet binaire `MiB`** :

| Syntaxe | Formule | Octets / seconde |
| :--- | :--- | :--- |
| `20M`, `20MB`, `20MB/s` | `20 × 1000 × 1000` | `20 000 000` |
| `20Mi`, `20MiB`, `20MiB/s` | `20 × 1024 × 1024` | `20 971 520` |
| `500K` / `500KiB` | `500 × 1000` / `500 × 1024` | `500 000` / `512 000` |
| `1G` / `1GiB` | `1000³` / `1024³` | `1 000 000 000` / `1 073 741 824` |
| `0` ou omis | — | **Illimité** |

**Multiplicateur de trafic réel à anticiper** :
- **Petits objets (`< 50 MiB`)** : 1× lecture source (plafonnée) → 1× téléversement cible → 1× relecture de contrôle cible.
- **Objets partitionnés (`>= 50 MiB`)** : 1× lecture par plages de parties + 1× passe séquentielle de calcul d'empreinte sur la source avant validation (**~2× lectures source au total, toutes deux soumises à `rate_limit`**) → 1× téléversement cible → 1× relecture de contrôle cible.
- Les téléversements vers la cible, les relectures de contrôle côté cible et `migration diff` (qui lit le contenu complet des deux clusters) ne sont **pas** plafonnés par `rate_limit`. Si l'hôte de migration partage une même interface réseau entre les flux source et cible, réglez `rate_limit` aux alentours de 30 à 40 % de la capacité totale de la carte réseau.

### Dimensionnement du répertoire tampon (`spool_dir` et `spool_max_bytes`)

Chaque petit objet en cours de transfert et chaque partie active d'un envoi partitionné transitent par un fichier temporaire dans `spool_dir`, supprimé dès la fin du transfert :
- `spool_max_bytes` (`1 GiB` par défaut) plafonne les réservations temporaires simultanées d'une exécution (avec 1 octet supplémentaire réservé par fichier pour détecter tout dépassement).
- Si un objet non découpé (`< multipart_threshold`) ou une partie (`multipart_part_size`) dépasse `spool_max_bytes`, le transfert de cet objet échoue immédiatement : augmentez `spool_max_bytes` dès que vous relevez `multipart_threshold` ou `multipart_part_size`.
- Les fichiers temporaires orphelins laissés après un `SIGKILL` ou une coupure électrique échappent au compteur en mémoire. Montez `spool_dir` sur un disque dédié disposant d'une marge confortable et ne nettoyez les résidus qu'après avoir confirmé qu'aucun processus `migration` ne tourne.

---

## 8. Reprise après interruption, cycle de vie des objets et analyse des conflits

### Gestion des signaux et reprise

- **Premier `SIGINT` (`Ctrl+C`) ou `SIGTERM`** : déclenche un arrêt propre : plus aucune nouvelle tâche n'est lancée, les requêtes en cours sont annulées, `AbortMultipartUpload` est appelé sur les sessions actives, les validations SQLite terminées sont enregistrées sur disque et le processus se termine avec le code `1`.
- **Second `SIGINT` ou `SIGTERM`** : provoque un arrêt immédiat avec le code `130`. Configurez une règle de cycle de vie S3 sur le cluster cible pour expirer les envois partitionnés incomplets au bout de N jours afin de vous prémunir contre les arrêts brutaux ou les pannes électriques.
- **Reprise** : exécutez `migration migrate -c config.yaml --source-frozen` (ou relancez `migration run`). Les lignes `done`, `conflict` et `skipped` sont ignorées ; seuls les objets `pending` et `failed` sont relancés, à la granularité de l'objet entier.

### Machine à états des objets

```mermaid
stateDiagram-v2
    [*] --> pending: scan détecte un objet source nouveau ou modifié
    pending --> done: Téléversé et vérifié par SHA-256 / déjà identique sur la destination
    pending --> conflict: La clé cible existe avec une taille, un SHA-256 ou des métadonnées différents
    pending --> skipped: GET source renvoie formellement 404 NoSuchKey
    pending --> failed: Délai dépassé, annulation, modification côté source ou empreinte divergente
    failed --> done: Nouvelle tentative via migrate réussie
    failed --> conflict: Nouvelle tentative via migrate face à un objet cible différent
    failed --> pending: Nouveau scan actualisant l'inventaire
    skipped --> pending: La clé réapparaît lors d'un scan ultérieur
```

| État | Signification |
| :--- | :--- |
| `pending` | Enregistré dans l'inventaire SQLite et en attente de copie. |
| `done` | Téléversé et vérifié par relecture intégrale SHA-256 + métadonnées côté cible, ou objet déjà présent sur la cible et confirmé identique des deux côtés. |
| `conflict` | La clé cible existe déjà (y compris à la suite d'une condition de course sur `If-None-Match: *`) et diffère par la taille, l'empreinte SHA-256 ou les métadonnées conservées. **L'objet cible est laissé intact** et consigné dans `conflict.log`. |
| `skipped` | Attribué uniquement lorsqu'un `GET` complet côté source renvoie formellement `404 NoSuchKey`. Les annulations, expirations de délai et abandons `NoSuchUpload` passent en `failed` afin d'être relancés sans risque. |
| `failed` | Erreur réseau ou dépassement de délai, dérive de l'ETag source entre le scan et la copie, ou échec de vérification. La cause exacte est stockée dans SQLite (`objects.last_error`). |

### Fichiers d'état et format de `conflict.log`

- **Nommage en mode bucket unique vs tous les buckets** :
  - Bucket unique : utilise tels quels `db_path` (ex. `migration.db`) et `conflict_log` (`conflict.log`).
  - Tous les buckets (`bucket: ""`) : conserve le nom de base configuré et y accole le nom de chaque bucket (ex. `./state/job1.db` → `./state/job1-photos.db`, `./state/job1-logs.db`).
- **Liaison d'identité et fichiers de verrou** : chaque base de données est liée de manière permanente au nom de son bucket ainsi qu'aux points de terminaison canoniques source et cible, et protégée par un fichier `.lock` dédié contre les écritures concurrentes (la commande en lecture seule `status` peut s'exécuter en parallèle d'une migration active). Ne supprimez jamais les fichiers `.db`, `.db-wal`, `.db-shm` ou `.db.lock` pendant l'exécution d'une tâche.
- **Format de `conflict.log`** : lignes délimitées par des tabulations avec horodatages RFC3339 UTC (les clés d'objet contenant des caractères de contrôle, des antislashs ou des guillemets initiaux sont échappées au format de chaîne Go) :
  ```text
  <cle-objet>	<LastModified-source>	<LastModified-destination>
  ```

---

## 9. Codes de sortie et dépannage (FAQ)

### Codes de sortie

| Code | Signification |
| :--- | :--- |
| `0` | Commande terminée sans erreur de transfert ni de vérification (attention : sans `--strict`, la présence d'objets `conflict` ou `skipped` retourne tout de même `0`) |
| `1` | Configuration ou options invalides, `--source-frozen` manquant, scan incomplet, échecs de copie d'objets, base d'état absente pour `status`, écarts ou erreurs détectés par `diff`, échec du contrôle `--strict`, ou interruption propre par signal |
| `130` | Arrêt immédiat forcé à réception d'un second `SIGINT` / `SIGTERM` |

### Erreurs fréquentes et solutions

| Erreur / Symptôme | Cause et résolution |
| :--- | :--- |
| `migration requires frozen source writes and deletes...` | Le gel n'a pas été confirmé. Arrêtez les écritures et suppressions sur la source en externe, puis passez `--source-frozen` ou définissez `source_frozen: true`. |
| `migration requires an existing completed scan; run scan or run first` | `migrate` a été appelé sans scan mené à terme (base absente ou `scan` précédent interrompu). Exécutez `scan` jusqu'au bout ou utilisez `run`. |
| `no state DBs found; run scan first` | `status` a été exécuté avant tout scan ou pointe sur un mauvais `db_path`. Vérifiez `-c` et lancez d'abord `scan`. |
| `state DB ... is in use by another writer` | Un autre processus `migration` détient déjà le verrou exclusif en écriture sur cette base. Assurez-vous qu'un seul processus écrivain accède à chaque fichier d'état. |
| `state ... bound to "...", expected "..."` ou incompatibilité de point de terminaison | Réutilisation d'une base d'état liée à un autre bucket/cluster (ou d'une ancienne base non liée contenant déjà des lignes traitées). Utilisez un répertoire d'état neuf pour la nouvelle tâche. |
| `workers must be >= 1` / `env WORKERS="..." is not an integer` | `WORKERS` ou `--workers` a reçu `0`, une valeur négative ou un débit tel que `20M`. Utilisez `--rate-limit 20M` / `RATE_LIMIT=20M` pour limiter la bande passante. |
| `concurrency exceeds resource limits` | Dépassement des plafonds de sécurité (`workers <= 1024`, `multipart_concurrency <= 64`, produit `<= 4096`). Réduisez l'un des paramètres ou les deux. |
| `multipart_part_size must be >= 5242880 (5 MiB)` | S3 rejette les parties non finales inférieures à 5 MiB. Conservez la valeur par défaut `16777216` (16 MiB) ou choisissez une valeur supérieure. |
| Échec d'un objet sur le budget `spool_max_bytes` | Un objet non découpé ou une seule partie dépasse `spool_max_bytes` (1 GiB par défaut). Augmentez `spool_max_bytes` ou réduisez `multipart_part_size` / `multipart_threshold`. |
| Augmenter `--workers` n'accélère pas `scan` | Comportement normal : la pagination `ListObjectsV2` est intrinsèquement séquentielle. `--workers` accélère la copie et `diff`. |
| `ListObjectsV2 ... net/http: timeout awaiting response headers` | Un listage profond sur disques HDD lents, des millions de petits objets/marqueurs de suppression ou un proxy a dépassé `response_header_timeout`. Réduisez `--list-max-keys` (ex. `20`–`50`), augmentez `--response-header-timeout` (ex. `5m`) et `--max-attempts` (ex. `10`), et connectez-vous directement à un nœud de stockage source sain. |
| Forte bande passante durant `diff` malgré `--rate-limit` | Comportement normal : `rate_limit` plafonne uniquement les lectures source lors de `run` / `migrate` ; `diff` lit le contenu intégral des deux clusters à pleine vitesse. Planifiez `diff` en heures creuses. |
| `create diff JSONL: ... file exists` | `--issues-jsonl` refuse d'écraser un fichier d'audit existant. Indiquez un nouveau chemin de sortie. |
