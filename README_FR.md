# RustFS Migration

[English](README.md) | **Français** | [Italiano](README_IT.md) | [Deutsch](README_DE.md) | [Español](README_ES.md) | [简体中文](README_ZH.md) | [日本語](README_JA.md) | [한국어](README_KO.md)

`migration` est un outil CLI fiable de migration unidirectionnelle conçu pour les clusters de stockage objet compatibles S3 (tels que RustFS et MinIO). Il copie les objets courants d'un cluster source (`old`) vers un cluster de destination (`new`) en s'appuyant sur un adressage par chemin (*path-style*), des points de reprise stockés dans une base SQLite locale et une vérification intégrale du contenu.

Son fonctionnement repose sur quatre garanties de sécurité strictes :

- **Aucun écrasement** : chaque écriture vers la destination envoie un en-tête atomique `If-None-Match: *` sur `PutObject` comme sur `CompleteMultipartUpload`. Si une clé existe déjà sur la destination, le contenu complet des deux objets ainsi que les métadonnées conservées sont comparés via SHA-256 : les objets identiques passent à l'état `done`, tandis que les objets divergents sont consignés dans `conflict.log` et laissés intacts.
- **Aucune suppression** : l'outil n'invoque jamais `DeleteObject` ni `CopyObject`. En cas d'échec d'un envoi partitionné (*multipart*), seule la session d'envoi en cours est annulée (`AbortMultipartUpload`).
- **Reprise après interruption** : l'inventaire et l'état de chaque objet sont persistés dans une base SQLite locale (en mode WAL avec verrou exclusif en écriture). Un appui sur `Ctrl+C` arrête proprement l'exécution, qui peut ensuite reprendre sans renvoyer les objets déjà traités.
- **Vérification intégrale SHA-256** : chaque nouvel objet écrit est relu depuis la destination et contrôlé octet par octet par rapport à l'empreinte SHA-256 et aux métadonnées conservées de la source, sans jamais se fier aux ETag inter-clusters.

> [!IMPORTANT]
> **Effectuez le gel des écritures et suppressions côté source en externe avant de lancer le scan, et maintenez-le jusqu'à la vérification finale par `diff` et la bascule** — y compris pour les suppressions applicatives et les règles d'expiration de cycle de vie des buckets. Suspendez également, ou coordonnez par *tombstones*, les suppressions applicatives portant sur les clés de l'inventaire côté destination. L'option `--source-frozen` (ou `source_frozen: true`) constitue uniquement une confirmation de l'opérateur et ne pose aucun verrou distant sur S3. Assurez-vous que la version de votre serveur de destination honore effectivement l'en-tête atomique `If-None-Match: *` avant toute mise en production.

## Documentation

- **[Manuel utilisateur (Français)](docs/MANUAL_FR.md)** — Guide complet de mise en production couvrant les politiques IAM, l'installation, l'optimisation des performances, la limitation de débit, le cycle de vie des états et le dépannage.
- [Architecture et conception (en)](docs/DESIGN.md) · [Audit historique (2026-10-29)](docs/AUDIT-2026-10-29.md) · [Validation des correctifs](docs/FIXES-2026-10-29.md) · [Journal de retest](docs/RETEST-2026-10-29.md)

## Installation

Téléchargez les paquets précompilés depuis [GitHub Releases](https://github.com/rustfs/migration/releases) ou les [artefacts CI/CD](https://github.com/rustfs/migration/actions/workflows/ci-cd.yml) et vérifiez leurs sommes de contrôle `.sha256` avant l'installation :

- **Debian / Ubuntu (`.deb`)** : `rustfs-migration_0.3.0_amd64.deb` / `rustfs-migration_0.3.0_arm64.deb`
  ```bash
  sha256sum -c rustfs-migration_0.3.0_amd64.deb.sha256
  sudo dpkg -i rustfs-migration_0.3.0_amd64.deb
  ```
- **RHEL / Rocky / AlmaLinux / CentOS (`.rpm`)** : `rustfs-migration-0.3.0-1.x86_64.rpm` / `rustfs-migration-0.3.0-1.aarch64.rpm`
  ```bash
  sha256sum -c rustfs-migration-0.3.0-1.x86_64.rpm.sha256
  sudo rpm -Uvh rustfs-migration-0.3.0-1.x86_64.rpm
  ```
- **Binaire autonome Linux / `.tar.gz`** : `migration-linux-amd64(.tar.gz)` / `migration-linux-arm64(.tar.gz)`
- **Windows (`amd64`)** : `migration-windows-amd64.zip` / `migration-windows-amd64.exe`
- **Compilation depuis les sources** (Go 1.26+, SQLite en pur Go, sans CGO) :
  ```bash
  git clone https://github.com/rustfs/migration.git
  cd migration
  CGO_ENABLED=0 go build -trimpath -o bin/migration .
  ```

Les paquets `.deb` et `.rpm` installent le binaire `/usr/bin/migration` ainsi qu'un exemple de configuration dans `/etc/rustfs-migration/config.example.yaml`.

## Démarrage rapide

```bash
# 1. Créer un répertoire de travail isolé et sécuriser le fichier de configuration
mkdir -p ./jobs/cutover-01/spool
cp config.example.yaml ./jobs/cutover-01/config.yaml
chmod 600 ./jobs/cutover-01/config.yaml
# Éditer ./jobs/cutover-01/config.yaml avec les points de terminaison, clés et chemins d'état

# 2. Vérifier la connectivité vers la source (lecture seule)
migration list -c ./jobs/cutover-01/config.yaml

# 3. Après le gel externe des écritures et suppressions sur la source, scanner et copier les objets
migration run -c ./jobs/cutover-01/config.yaml --source-frozen --workers 16 --rate-limit 30M

# 4. Consulter les compteurs d'avancement SQLite en local (hors ligne, aucun appel S3)
migration status -c ./jobs/cutover-01/config.yaml

# 5. Vérifier les empreintes SHA-256 intégrales et les métadonnées pendant que les deux clusters restent au repos
migration diff -c ./jobs/cutover-01/config.yaml --workers 32
```

Ne décommissionnez jamais le cluster source sur la seule foi d'un code de retour `0` de `migration run`. Confirmez `FAILED=0` et `PENDING=0` dans `status`, examinez chaque objet en état `CONFLICT` ou `SKIPPED`, et exigez une passe `migration diff` exempte d'erreur avant la bascule.

## Aperçu de la configuration

```yaml
old:                                    # Cluster source (lecture seule)
  endpoint: "https://old.example.com"
  access_key: "OLD_AK"
  secret_key: "OLD_SK"
  region: "us-east-1"
  session_token: ""                     # Jeton temporaire STS (facultatif)

new:                                    # Cluster cible (lecture/écriture ; nécessite s3:CreateBucket si le bucket n'existe pas)
  endpoint: "https://new.example.com"
  access_key: "NEW_AK"
  secret_key: "NEW_SK"
  region: "us-east-1"
  session_token: ""

bucket: ""                              # Vide = tous les buckets source ; renseigner un nom pour le mode bucket unique
source_frozen: false                    # Passer à true uniquement après le gel externe des écritures et suppressions
db_path: "./jobs/cutover-01/migration.db"
conflict_log: "./jobs/cutover-01/conflict.log"
spool_dir: "./jobs/cutover-01/spool"    # Par défaut, le répertoire de db_path
spool_max_bytes: 1073741824             # Budget maximal de fichiers temporaires simultanés (1 GiB)

workers: 16                             # Objets traités en parallèle (1..1024 ; 0 ou omis = 16)
multipart_threshold: 52428800           # Seuil d'envoi partitionné (50 MiB)
multipart_part_size: 16777216           # Taille des parties (16 MiB ; plage autorisée : 5 MiB..5 GiB)
multipart_concurrency: 4                # Parties parallèles par gros objet (1..64 ; produit <= 4096)
rate_limit: 0                           # Plafond global de lecture source (ex. 20M ou 20MiB ; 0 = illimité)
list_max_keys: 100                      # Taille de page ListObjectsV2 (1..1000 ; 0 ou omis = 100)
response_header_timeout: "60s"          # Délai d'attente des en-têtes HTTP (0 ou omis = 60s, max. 1h)
max_attempts: 5                         # Nombre maximal de tentatives S3 par requête (1..100 ; 0 ou omis = 5)
```

- **Analyse stricte** : toute clé YAML inconnue ainsi que les fichiers YAML multi-documents provoquent un arrêt immédiat au démarrage. Les URL de point de terminaison doivent être de simples URL `http://` ou `https://`, sans identifiants intégrés, sans chaîne de requête ni fragment `#`.
- **Ordre de priorité** : `Options CLI > Variables d'environnement > Fichier YAML > Valeurs par défaut intégrées`.
- **Variables d'environnement** : `OLD_ENDPOINT`, `OLD_AK`, `OLD_SK`, `OLD_REGION`, `OLD_SESSION_TOKEN`, `NEW_ENDPOINT`, `NEW_AK`, `NEW_SK`, `NEW_REGION`, `NEW_SESSION_TOKEN`, `REGION`, `BUCKET`, `DB_PATH`, `CONFLICT_LOG`, `SPOOL_DIR`, `WORKERS`, `MULTIPART_CONCURRENCY`, `RATE_LIMIT`, `LIST_MAX_KEYS`, `RESPONSE_HEADER_TIMEOUT`, `MAX_ATTEMPTS` (ou `AWS_MAX_ATTEMPTS`), `SOURCE_FROZEN`, `AWS_CA_BUNDLE`.

Consultez le [Manuel utilisateur](docs/MANUAL_FR.md) pour le détail des règles sur la valeur `0`, la distinction des unités (`20M` décimal vs `20MiB` binaire), ainsi que le dimensionnement disque et bande passante.

## Commandes

| Commande | Description | Écritures sur la cible |
| :--- | :--- | :--- |
| `migration list` | Liste tous les buckets source avec leur horodatage de création (UTC) | Non |
| `migration scan` | Inventaire `ListObjectsV2` mono-thread enregistré dans la base SQLite locale | Non |
| `migration run` | **Recommandé** : lance le scan puis copie les objets `pending` et `failed` | Oui (conditionnelles, sans écrasement) |
| `migration migrate` | Copie les objets `pending` et `failed` à partir d'un scan déjà terminé | Oui (conditionnelles, sans écrasement) |
| `migration status` | Affiche les compteurs par bucket depuis SQLite (sans danger en cours d'exécution) | Non |
| `migration diff` | Vérifie les buckets, tailles, métadonnées conservées et empreintes SHA-256 intégrales | Non (lit le contenu des deux côtés ; non plafonné) |

Options clés :
- `--strict` sur `run` / `migrate` : échoue s'il subsiste le moindre objet `pending`, `failed`, `conflict` ou `skipped` (y compris issu d'exécutions antérieures).
- `--extra` sur `diff` : signale également les clés présentes uniquement sur la destination (à titre informatif ; ne suffit pas à provoquer un échec).
- `--strict` sur `diff` : échoue également si des buckets ou clés n'existent que sur la destination.
- `--issues-jsonl <nouveau-chemin>` sur `diff` : écrit en continu chaque écart (`bucket`, `key`, `kind`, `detail`) dans un nouveau fichier JSON Lines, sans jamais écraser un fichier existant.

## Périmètre de migration

- **Migré** : contenu de la version courante des objets, `Content-Type` (normalisé en `application/octet-stream` lorsqu'il est absent), `Cache-Control`, `Content-Disposition`, `Content-Encoding`, `Content-Language`, `Expires` et métadonnées utilisateur `x-amz-meta-*`.
- **Non migré** : historique des versions, marqueurs de suppression (*delete markers*), tags d'objet, ACL, classe de stockage, paramètres SSE de la source, Object Lock / rétention / conservation légale, politiques de bucket, CORS et règles de cycle de vie.

## Tests

```bash
go test ./...
go test -race ./...
go vet ./...

# Vérification facultative en conditions réelles entre deux instances RustFS locales isolées :
python3 scripts/audit-local-rustfs.py \
  --rustfs-binary /absolute/path/to/rustfs --expect-version 1.0.4
```

## Licence

Distribué sous licence [Apache License 2.0](LICENSE). Copyright 2024–2026 RustFS, Inc.
