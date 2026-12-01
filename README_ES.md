# RustFS Migration

[English](README.md) | [Français](README_FR.md) | [Italiano](README_IT.md) | [Deutsch](README_DE.md) | **Español** | [简体中文](README_ZH.md) | [日本語](README_JA.md) | [한국어](README_KO.md)

`migration` es una herramienta CLI segura de migración unidireccional para clústeres de almacenamiento de objetos compatibles con S3 (como RustFS y MinIO). Copia los objetos actuales desde un clúster de origen (`old`) hacia un clúster de destino (`new`) mediante direccionamiento de tipo ruta (*path-style*), puntos de control locales en SQLite y verificación íntegra del contenido.

Está diseñada en torno a cuatro garantías estrictas de seguridad:

- **Nunca sobrescribe**: Cada confirmación de escritura en el destino envía de forma atómica la cabecera `If-None-Match: *` tanto en `PutObject` como en `CompleteMultipartUpload`. Si una clave ya existe en el destino, se comparan mediante SHA-256 el contenido completo de ambos objetos y los metadatos preservados: los objetos idénticos se marcan como `done`, mientras que los divergentes se anotan en el registro de conflictos (`conflict.log`) y permanecen intactos en el destino.
- **Nunca elimina**: La herramienta jamás invoca `DeleteObject` ni `CopyObject`. Si una carga multiparte falla, solo se cancela su propia sesión de carga en curso (`AbortMultipartUpload`).
- **Reanudación tras interrupción**: El inventario y el estado de cada objeto se guardan en una base de datos local SQLite (en modo WAL con bloqueo exclusivo de escritura). Pulse `Ctrl+C` para detener la ejecución de forma controlada y reanudarla después sin volver a subir los objetos ya completados.
- **Verificación íntegra mediante SHA-256**: Cada objeto recién escrito se vuelve a leer desde el destino para comprobar byte a byte el resumen SHA-256 del origen y los metadatos preservados, en lugar de confiar en los ETag entre clústeres distintos.

> [!IMPORTANT]
> **Congele externamente las escrituras y los borrados en el origen antes de iniciar el escaneo, y manténgalos congelados hasta concluir la verificación final con `diff` y el corte y puesta en producción**, incluidos los borrados desde aplicaciones y la expiración por reglas de ciclo de vida del bucket. Pause también los borrados de negocio en el destino sobre claves presentes en el inventario o coordínelos mediante marcas de borrado lógicas (*tombstones*). La opción `--source-frozen` (o `source_frozen: true`) es una confirmación del operador, no un bloqueo remoto en S3. Antes de ejecutar la herramienta en producción, compruebe que la versión de su servidor de destino aplica realmente la semántica atómica de `If-None-Match: *`.

## Documentación

- **[Manual de usuario (Español)](docs/MANUAL_ES.md)** — Guía completa para entornos de producción: políticas IAM, instalación, ajuste de rendimiento, limitación de ancho de banda, ciclo de vida de los estados y resolución de problemas.
- [Arquitectura y diseño (en inglés)](docs/DESIGN.md) · [Auditoría histórica (2026-10-29)](docs/AUDIT-2026-10-29.md) · [Validación de correcciones](docs/FIXES-2026-10-29.md) · [Registro de nuevas pruebas](docs/RETEST-2026-10-29.md)

## Instalación

Descargue los paquetes precompilados desde [GitHub Releases](https://github.com/rustfs/migration/releases) o desde los [artefactos de CI/CD](https://github.com/rustfs/migration/actions/workflows/ci-cd.yml) y verifique sus sumas de comprobación `.sha256` antes de instalarlos:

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
- **Binario independiente para Linux / `.tar.gz`**: `migration-linux-amd64(.tar.gz)` / `migration-linux-arm64(.tar.gz)`
- **Windows (`amd64`)**: `migration-windows-amd64.zip` / `migration-windows-amd64.exe`
- **Compilación desde el código fuente** (Go 1.26+, motor SQLite en Go puro, sin CGO):
  ```bash
  git clone https://github.com/rustfs/migration.git
  cd migration
  CGO_ENABLED=0 go build -trimpath -o bin/migration .
  ```

Los paquetes `.deb` y `.rpm` instalan `/usr/bin/migration` y una configuración de ejemplo en `/etc/rustfs-migration/config.example.yaml`.

## Inicio rápido

```bash
# 1. Cree un directorio de trabajo aislado y proteja los permisos del archivo de configuración
mkdir -p ./jobs/cutover-01/spool
cp config.example.yaml ./jobs/cutover-01/config.yaml
chmod 600 ./jobs/cutover-01/config.yaml
# Edite ./jobs/cutover-01/config.yaml con los endpoints, claves y rutas de estado de origen y destino

# 2. Compruebe la conectividad con el origen (solo lectura)
migration list -c ./jobs/cutover-01/config.yaml

# 3. Tras congelar externamente las escrituras y borrados en el origen, escanee y copie los objetos
migration run -c ./jobs/cutover-01/config.yaml --source-frozen --workers 16 --rate-limit 30M

# 4. Consulte los contadores locales de progreso en SQLite (sin conexión y sin llamadas a S3)
migration status -c ./jobs/cutover-01/config.yaml

# 5. Ejecute la verificación íntegra mediante SHA-256 y metadatos mientras ambos clústeres permanecen sin actividad
migration diff -c ./jobs/cutover-01/config.yaml --workers 32
```

No dé de baja el clúster de origen únicamente porque `migration run` haya terminado con código de salida `0`. Confirme `FAILED=0` y `PENDING=0` en `status`, revise todos los objetos en estado `CONFLICT` o `SKIPPED` y exija un resultado limpio de `migration diff` antes del corte y puesta en producción.

## Resumen de configuración

```yaml
old:                                    # Clúster de origen (solo lectura)
  endpoint: "https://old.example.com"
  access_key: "OLD_AK"
  secret_key: "OLD_SK"
  region: "us-east-1"
  session_token: ""                     # Opcional: token temporal de STS

new:                                    # Clúster de destino (lectura/escritura; requiere s3:CreateBucket si el bucket no existe)
  endpoint: "https://new.example.com"
  access_key: "NEW_AK"
  secret_key: "NEW_SK"
  region: "us-east-1"
  session_token: ""

bucket: ""                              # Vacío = todos los buckets del origen; indique un nombre para migrar un solo bucket
source_frozen: false                    # Establezca en true únicamente tras congelar externamente escrituras y borrados
db_path: "./jobs/cutover-01/migration.db"
conflict_log: "./jobs/cutover-01/conflict.log"
spool_dir: "./jobs/cutover-01/spool"    # Por defecto utiliza el mismo directorio que db_path
spool_max_bytes: 1073741824             # Límite simultáneo de archivos temporales en disco (1 GiB)

workers: 16                             # Objetos concurrentes (1..1024; 0 u omitido = 16)
multipart_threshold: 52428800           # 50 MiB
multipart_part_size: 16777216           # 16 MiB (rango permitido: 5 MiB..5 GiB)
multipart_concurrency: 4                # Partes paralelas por objeto grande (1..64; producto <= 4096)
rate_limit: 0                           # Límite agregado de lectura en el origen (p. ej., 20M o 20MiB; 0 = sin límite)
list_max_keys: 100                      # Tamaño de página de ListObjectsV2 (1..1000; 0 u omitido = 100)
response_header_timeout: "60s"          # Tiempo de espera de cabeceras HTTP (0 u omitido = 60s, máx. 1h)
max_attempts: 5                         # Máximo de intentos S3 por solicitud (1..100; 0 u omitido = 5)
```

- **Análisis estricto**: Las claves YAML desconocidas y los archivos YAML con múltiples documentos producen un fallo inmediato al arrancar. Las URL de endpoint deben ser direcciones `http://` o `https://` simples, sin credenciales incrustadas, cadenas de consulta ni fragmentos `#`.
- **Orden de precedencia**: `Opciones CLI > Variables de entorno > YAML > Valores predeterminados`.
- **Variables de entorno**: `OLD_ENDPOINT`, `OLD_AK`, `OLD_SK`, `OLD_REGION`, `OLD_SESSION_TOKEN`, `NEW_ENDPOINT`, `NEW_AK`, `NEW_SK`, `NEW_REGION`, `NEW_SESSION_TOKEN`, `REGION`, `BUCKET`, `DB_PATH`, `CONFLICT_LOG`, `SPOOL_DIR`, `WORKERS`, `MULTIPART_CONCURRENCY`, `RATE_LIMIT`, `LIST_MAX_KEYS`, `RESPONSE_HEADER_TIMEOUT`, `MAX_ATTEMPTS` (o `AWS_MAX_ATTEMPTS`), `SOURCE_FROZEN`, `AWS_CA_BUNDLE`.

Consulte el [Manual de usuario](docs/MANUAL_ES.md) para conocer en detalle las reglas del valor `0`, la conversión de unidades (`20M` decimal frente a `20MiB` binario) y el dimensionamiento de disco y ancho de banda.

## Comandos

| Comando | Descripción | ¿Escribe en el destino? |
| :--- | :--- | :--- |
| `migration list` | Lista todos los buckets del origen y sus marcas de creación (UTC) | No |
| `migration scan` | Genera en un solo hilo el inventario mediante `ListObjectsV2` en SQLite local | No |
| `migration run` | **Recomendado**: escanea y luego copia los objetos en estado `pending` y `failed` | Sí (condicional, nunca sobrescribe) |
| `migration migrate` | Copia los objetos `pending` y `failed` a partir de un escaneo ya completado | Sí (condicional, nunca sobrescribe) |
| `migration status` | Muestra los contadores por bucket desde SQLite local (seguro durante una ejecución) | No |
| `migration diff` | Verifica buckets, tamaños, metadatos preservados y resumen SHA-256 íntegro | No (lee el contenido en ambos lados; sin limitación de velocidad) |

Opciones principales:
- `--strict` en `run` / `migrate`: devuelve error si queda algún objeto en estado `pending`, `failed`, `conflict` o `skipped` (incluidos resultados de ejecuciones anteriores).
- `--extra` en `diff`: informa también de las claves que existen únicamente en el destino (informativo; no provoca error por sí solo).
- `--strict` en `diff`: devuelve error también cuando existen buckets o claves presentes únicamente en el destino.
- `--issues-jsonl <nueva-ruta>` en `diff`: escribe de forma continua cada discrepancia (`bucket`, `key`, `kind`, `detail`) en un nuevo archivo JSON Lines sin sobrescribir archivos existentes.

## Alcance

- **Se migra**: Contenido de la versión actual del objeto, `Content-Type` (normalizado a `application/octet-stream` cuando no está presente), `Cache-Control`, `Content-Disposition`, `Content-Encoding`, `Content-Language`, `Expires` y metadatos de usuario `x-amz-meta-*`.
- **No se migra**: Historial de versiones, marcadores de eliminación (*delete markers*), etiquetas de objeto, ACL, clase de almacenamiento, parámetros SSE del origen, Object Lock / retención / retención legal, políticas de bucket, CORS ni reglas de ciclo de vida.

## Pruebas

```bash
go test ./...
go test -race ./...
go vet ./...

# Verificación opcional contra un servicio real usando dos instancias locales aisladas de RustFS:
python3 scripts/audit-local-rustfs.py \
  --rustfs-binary /absolute/path/to/rustfs --expect-version 1.0.4
```

## Licencia

Distribuido bajo la licencia [Apache License 2.0](LICENSE). Copyright 2024–2026 RustFS, Inc.
