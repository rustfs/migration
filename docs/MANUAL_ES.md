# Manual de usuario de RustFS Migration

[English](MANUAL.md) | [Français](MANUAL_FR.md) | [Italiano](MANUAL_IT.md) | [Deutsch](MANUAL_DE.md) | **Español** | [简体中文](MANUAL_ZH.md) | [日本語](MANUAL_JA.md) | [한국어](MANUAL_KO.md)

← Volver al [README](../README_ES.md)

`migration` es una herramienta segura de migración unidireccional fuera de línea y para corte y puesta en producción, orientada a clústeres de almacenamiento de objetos compatibles con S3 (como RustFS y MinIO). Copia los objetos actuales desde un clúster de origen (`old`) hacia un clúster de destino (`new`) sin sobrescribir ni eliminar jamás datos existentes.

Su diseño se apoya en cuatro garantías operativas fundamentales:

- **Nunca sobrescribe**: Cada confirmación de escritura en el destino envía de forma atómica la cabecera `If-None-Match: *` (`PutObject` y `CompleteMultipartUpload`). Cuando una clave ya existe en el destino, la herramienta lee el contenido completo de ambos objetos para comparar sus resúmenes SHA-256 íntegros y los metadatos preservados: los objetos idénticos se marcan como `done`, mientras que los divergentes quedan registrados en el registro de conflictos (`conflict.log`) y permanecen intactos en el destino.
- **Nunca elimina**: La herramienta jamás ejecuta `DeleteObject` ni `CopyObject`. Si una carga multiparte falla a mitad de camino, únicamente se cancela esa sesión de carga incompleta (`AbortMultipartUpload`).
- **Reanudación tras interrupción tolerante a fallos**: El inventario de cada bucket y el estado de cada objeto se persisten en una base de datos local SQLite (en modo WAL con bloqueo exclusivo de escritura), lo que permite interrumpir la ejecución de forma limpia y reanudarla a nivel de objeto.
- **Verificación de integridad de extremo a extremo**: Cada objeto recién cargado se lee de vuelta desde el destino para comprobar su longitud exacta, la verificación íntegra mediante SHA-256 y los metadatos preservados, sin depender nunca de los ETag entre clústeres como prueba de equivalencia.

```mermaid
flowchart LR
    freeze["1. Congelar escrituras y borrados en origen"] --> list["2. migration list - verificar conectividad"]
    list --> run["3. migration run - escanear y copiar"]
    run --> status["4. migration status - revisar progreso"]
    status --> diff["5. migration diff - auditoría SHA-256 íntegra"]
    diff --> cutover["6. Revisar conflictos/omitidos y dar de baja origen"]
```

---

## 1. Casos de uso y alcance de la migración

### Casos de uso típicos

- **Carga retroactiva tras corte y puesta en producción**: Las escrituras de producción ya se redirigieron a un nuevo clúster (o están pausadas durante una ventana de mantenimiento) y es necesario completar de forma segura los datos históricos procedentes del clúster anterior.
- **Copia de archivo unidireccional entre clústeres**: Replicación de buckets específicos o de toda una instancia de almacenamiento durante una ventana de congelación sin actividad, con paridad de contenido verificable.

### Elementos incluidos y excluidos

| Categoría | Migrado / Soportado | No migrado (planificar por separado) |
| :--- | :--- | :--- |
| **Datos de objetos** | Contenido de la versión actual del objeto (incluidos objetos de 0 bytes y objetos de varios gigabytes mediante carga multiparte) | Historial de versiones (Versioning), marcadores de eliminación (*delete markers*) |
| **Cabeceras y metadatos** | `Content-Type` (toma `application/octet-stream` por defecto si se omite), `Cache-Control`, `Content-Disposition`, `Content-Encoding`, `Content-Language`, `Expires`, metadatos de usuario personalizados `x-amz-meta-*` | Etiquetas de objeto (Tagging), ACL de objeto, clase de almacenamiento |
| **Configuración de buckets y seguridad** | Creación automática de buckets (`CreateBucket`) cuando no existen en el destino; respeta el cifrado predeterminado en el servidor de destino | Políticas de bucket, reglas de ciclo de vida (*lifecycle*), CORS, Object Lock / retención / retención legal, parámetros SSE del origen |
| **Semántica de sincronización** | Migración puntual en ventana de congelación, reintentos con reanudación tras interrupción, relleno mediante nuevo escaneo | Replicación continua en tiempo real, sincronización bidireccional activo-activo, propagación de borrados entre clústeres |

---

## 2. Requisitos previos y líneas rojas de seguridad

> [!IMPORTANT]
> `--source-frozen` (así como `source_frozen: true` / `SOURCE_FROZEN=true`) es estrictamente una **confirmación del operador**. No modifica las políticas de los buckets ni bloquea las escrituras entrantes de clientes en S3. Aplique siempre la congelación externamente en la capa de aplicación o en la pasarela antes de ejecutar la herramienta.

Verifique estos cuatro requisitos previos antes de operar sobre buckets de producción:

1. **Congele de extremo a extremo todas las escrituras y borrados en el origen**
   Desde el inicio de `scan` / `run` hasta que concluyan la verificación final con `diff` y el corte y puesta en producción, ninguna escritura, sobrescritura, borrado de aplicación ni expiración automática por ciclo de vida debe modificar los buckets de origen.
2. **Pause o coordine mediante marcas de borrado lógicas los borrados de claves históricas en el destino**
   Si el tráfico en vivo ya llega al clúster de destino, no elimine directamente claves que todavía existan en el inventario del origen mientras la migración esté en curso; de lo contrario, una reanudación o un nuevo escaneo podrían volver a copiar el objeto antiguo. Utilice marcas de borrado lógicas (*tombstones*) en la capa de aplicación si los borrados no pueden esperar.
3. **Compruebe el soporte atómico de escrituras condicionales en la versión del servidor de destino**
   El clúster de destino debe respetar de forma estricta y atómica la cabecera `If-None-Match: *` tanto en `PutObject` como en `CompleteMultipartUpload`. Un cliente no puede compensar un servidor que ignore silenciosamente las cabeceras condicionales.
4. **Aprovisione credenciales IAM con privilegios mínimos**

### Política de solo lectura recomendada para el origen (`old`)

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

### Política de lectura y escritura recomendada para el destino (`new`)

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
> Al migrar un único bucket (por ejemplo, `bucket: "photos"`), limite los recursos de la política a `arn:aws:s3:::photos` y `arn:aws:s3:::photos/*`, y elimine `s3:ListAllMyBuckets`. Si el bucket de destino ya fue creado previamente, también puede omitir `s3:CreateBucket`.

---

## 3. Instalación y despliegue

Descargue los artefactos oficiales desde [GitHub Releases](https://github.com/rustfs/migration/releases) y verifique el archivo `.sha256` o `SHA256SUMS` correspondiente antes de proceder con la instalación.

### Debian / Ubuntu (`.deb`)

```bash
# amd64 (utilice rustfs-migration_0.3.0_arm64.deb en servidores ARM64)
sha256sum -c rustfs-migration_0.3.0_amd64.deb.sha256
sudo dpkg -i rustfs-migration_0.3.0_amd64.deb

migration --version
```

### RHEL / Rocky / AlmaLinux / CentOS (`.rpm`)

```bash
# x86_64 (utilice rustfs-migration-0.3.0-1.aarch64.rpm en servidores ARM64)
sha256sum -c rustfs-migration-0.3.0-1.x86_64.rpm.sha256
sudo rpm -Uvh rustfs-migration-0.3.0-1.x86_64.rpm

migration --version
```

Rutas instaladas por los paquetes `.deb` y `.rpm`:
- Binario: `/usr/bin/migration`
- Configuración de ejemplo: `/etc/rustfs-migration/config.example.yaml`
- Documentación y licencia: `/usr/share/doc/rustfs-migration/`

### Binario independiente para Linux / archivo `.tar.gz`

```bash
sha256sum -c migration-linux-amd64.tar.gz.sha256
tar -xzf migration-linux-amd64.tar.gz
./migration --version
```

### Windows (`amd64`)

Verifique y extraiga `migration-windows-amd64.zip` (o ejecute `migration-windows-amd64.exe` directamente) en PowerShell:

```powershell
.\migration.exe --version
```

### Compilación desde el código fuente

Requiere Go 1.26 o superior (utiliza un motor SQLite en Go puro; no requiere CGO):

```bash
git clone https://github.com/rustfs/migration.git
cd migration
CGO_ENABLED=0 go build -trimpath -o bin/migration .
```

---

## 4. Inicio rápido en cinco minutos

Flujo completo de extremo a extremo para un corte y puesta en producción:

```bash
# 1. Cree un directorio dedicado para el trabajo, copie la plantilla y restrinja los permisos
mkdir -p ./jobs/cutover-202611/spool
cp /etc/rustfs-migration/config.example.yaml ./jobs/cutover-202611/config.yaml
chmod 600 ./jobs/cutover-202611/config.yaml

# 2. Edite ./jobs/cutover-202611/config.yaml con los endpoints y credenciales de origen y destino

# 3. Compruebe la conectividad listando los buckets del origen (solo lectura)
migration list -c ./jobs/cutover-202611/config.yaml

# 4. Congele externamente escrituras/borrados en el origen; luego escanee y copie con un límite de 30 MB/s en origen
migration run -c ./jobs/cutover-202611/config.yaml --source-frozen --workers 16 --rate-limit 30M

# 5. Revise los contadores locales de progreso (sin conexión, cero tráfico hacia S3)
migration status -c ./jobs/cutover-202611/config.yaml

# 6. Mantenga ambos clústeres sin actividad y ejecute la verificación íntegra mediante SHA-256 y metadatos
migration diff -c ./jobs/cutover-202611/config.yaml --workers 32
```

> [!WARNING]
> **Nunca dé de baja el clúster de origen únicamente porque `migration run` haya devuelto el código de salida `0`.**
> Antes del corte y puesta en producción, confirme `FAILED=0` y `PENDING=0` en `migration status`, audite cada entrada `CONFLICT` y `SKIPPED` según los requisitos de la aplicación y compruebe que `migration diff` finalice con código `0` durante una ventana estable.

---

## 5. Referencia de configuración y parámetros

### Archivo `config.yaml` completo y anotado

Los archivos de configuración deben contener exactamente un documento YAML y **cualquier nombre de campo desconocido se rechaza de inmediato** (lo que evita que una errata como `buckets:` convierta silenciosamente un trabajo de un solo bucket en una migración de todos los buckets). Utilice siempre `https://` al atravesar redes no confiables.

```yaml
old:                                              # Clúster de origen (solo lectura, direccionamiento path-style)
  endpoint: "http://10.0.1.10:9000"               # Solo http(s)://host:puerto; sin credenciales, ?query ni #fragment
  access_key: "OLD_ACCESS_KEY"
  secret_key: "OLD_SECRET_KEY"
  region: "us-east-1"                             # Valor predeterminado: us-east-1
  session_token: ""                               # Token de sesión STS opcional

new:                                              # Clúster de destino (lectura/escritura; debe diferir de old.endpoint)
  endpoint: "http://10.0.2.20:9000"
  access_key: "NEW_ACCESS_KEY"
  secret_key: "NEW_SECRET_KEY"
  region: "us-east-1"
  session_token: ""

# Alcance: indique el nombre de un bucket para modo de bucket único, o "" para migrar todos los buckets del origen
bucket: ""

# Establezca en true únicamente tras congelar externamente escrituras/borrados en el origen (o pase --source-frozen)
source_frozen: false

# Rutas de estado dedicadas por trabajo de migración: nunca comparta archivos de estado entre clústeres distintos
db_path: "./jobs/cutover-202611/migration.db"
conflict_log: "./jobs/cutover-202611/conflict.log"

# Directorio temporal (spool) y presupuesto de reserva en disco:
# Los objetos pequeños y cada parte de una carga multiparte se escriben temporalmente en disco antes de subirse.
# Si /tmp está montado sobre tmpfs (en memoria RAM), apunte spool_dir a un volumen de datos real.
spool_dir: "./jobs/cutover-202611/spool"          # Por defecto usa el directorio de db_path
spool_max_bytes: 1073741824                       # Presupuesto concurrente de archivos temporales (por defecto: 1 GiB)

# Ajuste de concurrencia y carga multiparte
workers: 16                                       # Objetos concurrentes (1..1024; 0 u omitido = 16)
multipart_threshold: 52428800                     # Objetos >= este tamaño usan carga multiparte (por defecto: 50 MiB)
multipart_part_size: 16777216                     # Tamaño de parte (por defecto: 16 MiB; permitido: 5 MiB..5 GiB)
multipart_concurrency: 4                          # Partes en paralelo por objeto grande (1..64; por defecto: 4)

# Límite agregado de ancho de banda de lectura en el origen: 0 u omitido = sin límite; admite 20M (decimal) o 20MiB (binario)
rate_limit: 0

# Paginación de listado, tiempo de espera de cabeceras HTTP y presupuesto de intentos S3 por solicitud
list_max_keys: 100                                # Tamaño de página de ListObjectsV2 (1..1000; 0 u omitido = 100)
response_header_timeout: "60s"                    # Tiempo de espera de cabeceras HTTP (0 u omitido = 60s; máx. 1h)
max_attempts: 5                                   # Máximo de intentos S3 por solicitud (1..100; 0 u omitido = 5)
```

### Orden de precedencia

Cuando la misma opción se configura en varios lugares, la precedencia se aplica de mayor a menor:

**Opciones CLI > Variables de entorno > Archivo YAML > Valores predeterminados**

Por ejemplo, si el archivo YAML tiene `workers: 8`, el entorno define `WORKERS=32` y el comando pasa `--workers 4`, el valor efectivo será **`4`**.

### Semántica del valor `0` en cada nivel

Para prevenir errores accidentales en scripts de automatización, el valor `0` se comporta de manera diferente según el nivel en que se especifique:

| Parámetro | Omitido o `0` en YAML | `0` en variable de entorno | `0` en CLI |
| :--- | :--- | :--- | :--- |
| `workers` | Predeterminado (`16`) | **Error** (debe ser un entero `>= 1`) | **Error** (`--workers 0` es rechazado) |
| `multipart_concurrency` | Predeterminado (`4`) | **Error** (debe ser un entero `>= 1`) | **Error** |
| `rate_limit` | **Sin límite** | **Sin límite** (anula el límite del YAML) | **Sin límite** (`--rate-limit 0`) |
| `list_max_keys` | Predeterminado (`100`) | **Error** (debe estar entre `1..1000`) | **Error** |
| `response_header_timeout` | Predeterminado (`60s`) | **Error** (debe ser `> 0` y `<= 1h`) | **Error** |
| `max_attempts` | Predeterminado (`5`) | **Error** (debe estar entre `1..100`) | **Error** |
| `multipart_threshold` | Predeterminado (`50 MiB`) | Sin variable de entorno | Sin opción CLI |
| `multipart_part_size` | Predeterminado (`16 MiB`) | Sin variable de entorno | Sin opción CLI |
| `spool_max_bytes` | Predeterminado (`1 GiB`) | Sin variable de entorno | Sin opción CLI |

### Referencia de variables de entorno

Deje los secretos vacíos en `config.yaml` e inyéctelos mediante variables de entorno cuando no sea deseable almacenar credenciales en disco:

| Variable de entorno | Parámetro sobrescrito |
| :--- | :--- |
| `OLD_ENDPOINT`, `OLD_AK`, `OLD_SK`, `OLD_REGION`, `OLD_SESSION_TOKEN` | Endpoint, credenciales, región y token STS del origen |
| `NEW_ENDPOINT`, `NEW_AK`, `NEW_SK`, `NEW_REGION`, `NEW_SESSION_TOKEN` | Endpoint, credenciales, región y token STS del destino |
| `REGION` | Región alternativa para cualquier endpoint que no tenga región configurada |
| `BUCKET` | `bucket` (pasar explícitamente `--bucket ""` en CLI sigue restaurando el modo de todos los buckets) |
| `DB_PATH`, `CONFLICT_LOG`, `SPOOL_DIR` | Rutas locales de la base de datos de estado, el registro de conflictos y el directorio temporal |
| `WORKERS`, `MULTIPART_CONCURRENCY` | Enteros de concurrencia (`>= 1`, solo dígitos sin unidades) |
| `RATE_LIMIT` | Límite agregado de lectura en el origen (p. ej., `20M`, `50MiB`, `0`) |
| `LIST_MAX_KEYS` | Tamaño de página de `ListObjectsV2` (`1..1000`, predeterminado `100`) |
| `RESPONSE_HEADER_TIMEOUT` | Tiempo de espera de cabeceras de respuesta HTTP (p. ej., `60s`, `5m`; máx. `1h`) |
| `MAX_ATTEMPTS` (o `AWS_MAX_ATTEMPTS`) | Presupuesto de intentos S3 por solicitud (`1..100`, predeterminado `5`) |
| `AWS_CA_BUNDLE` | Paquete PEM de CA raíz personalizada para endpoints HTTPS S3 autohospedados |
| `SOURCE_FROZEN` | `true` o `false`, equivalente a `source_frozen` |

---

## 6. Subcomandos y flujos de trabajo en producción

### Resumen de subcomandos

| Subcomando | Propósito | ¿Escribe en el destino? | Concurrencia y limitación de ancho de banda |
| :--- | :--- | :--- | :--- |
| `migration list` | Lista los buckets del origen y sus marcas de creación en UTC | No | Una sola llamada API; valida únicamente el origen |
| `migration scan` | Recorre `ListObjectsV2` y guarda el inventario de objetos en SQLite | No | **Un solo hilo** (los tokens de paginación de S3 son secuenciales; ignora `--workers` y `--rate-limit`) |
| `migration run` | **Recomendado**: ejecuta `scan` y luego `migrate` por cada bucket de forma secuencial | Sí (nunca sobrescribe) | Escaneo en un solo hilo; la copia usa `workers`, `multipart_concurrency` y `rate_limit` |
| `migration migrate` | Procesa las filas `pending` y `failed` de un escaneo **completado** | Sí (nunca sobrescribe) | Usa `workers`, `multipart_concurrency` y `rate_limit` |
| `migration status` | Muestra los contadores por bucket desde SQLite local (seguro durante la migración) | No (sin conexión) | Solo lectura local |
| `migration diff` | Lista el origen, ejecuta HEAD en el destino y verifica SHA-256 íntegro y metadatos en ambos extremos | No | Paralelizado mediante `workers`; **no está limitado por `rate_limit`** |

### Opciones globales y específicas de cada comando

- **Opciones globales**:
  - `-c, --config <ruta>`: Archivo de configuración YAML (por defecto `config.yaml`).
  - `--bucket <nombre>`: Sobrescribe el bucket objetivo; pase `--bucket ""` para forzar el modo de todos los buckets.
  - `--workers <entero>`: Sobrescribe los trabajadores concurrentes por objeto (`>= 1`).
  - `--multipart-concurrency <entero>`: Sobrescribe el número de partes en paralelo por objeto grande (`>= 1`).
  - `--rate-limit <tasa>`: Sobrescribe el límite agregado de lectura en origen para `run` / `migrate` (`0` = sin límite).
  - `--list-max-keys <entero>`: Sobrescribe el tamaño de página de `ListObjectsV2` (`1..1000`, por defecto `100`).
  - `--response-header-timeout <duración>`: Sobrescribe el tiempo de espera de cabeceras HTTP (p. ej., `60s`, `5m`; máx. `1h`).
  - `--max-attempts <entero>`: Sobrescribe el número máximo de intentos S3 por solicitud (`1..100`, por defecto `5`).
  - `--source-frozen`: Confirma que las escrituras y los borrados en el origen están congelados externamente.
- **Opciones de `run` / `migrate`**:
  - `--strict`: Modo de control automatizado. Devuelve código de salida distinto de cero si la base de datos de estado aún contiene algún objeto en estado `pending`, `failed`, `conflict` o `skipped` (incluidos resultados de ejecuciones previas).
- **Opciones de `diff`**:
  - `--extra`: Informa también sobre claves y buckets que existen únicamente en el destino (informativo; no provoca fallo por sí solo).
  - `--strict`: Considera también como fallo los buckets y claves presentes únicamente en el destino (activa automáticamente `--extra`).
  - `--issues-jsonl <nueva-ruta>`: Escribe de forma continua todas las discrepancias en formato JSON Lines (`bucket`, `key`, `kind`, `detail`) en un archivo nuevo; rechaza sobrescribir un archivo existente.

### Flujos de trabajo operativos prácticos

#### Flujo 1: Corte y puesta en producción estándar de un solo bucket
```bash
migration run  -c config.yaml --source-frozen --bucket orders-2026 --workers 16 --rate-limit 50M
migration diff -c config.yaml --bucket orders-2026 --workers 32
```

#### Flujo 2: Migración en dos fases para buckets con millones de objetos
Genere primero el inventario para medir el total de objetos y estimar la duración de la transferencia, y ejecute la copia durante la ventana programada:
```bash
migration scan    -c config.yaml --bucket lake-raw
migration status  -c config.yaml --bucket lake-raw
migration migrate -c config.yaml --source-frozen --bucket lake-raw --workers 32 --rate-limit 120M
```

#### Flujo 3: Control estricto en CI / corte automatizado
```bash
migration run  -c config.yaml --source-frozen --strict
migration diff -c config.yaml --strict --issues-jsonl ./audit/diff-report.jsonl
```

#### Flujo 4: Pasada de precarga + pasada final en ventana de congelación corta
Aunque `migration` no es un demonio de replicación en vivo, en clústeres de gran tamaño suele ejecutarse una pasada de precarga antes de la ventana de mantenimiento (siempre que los borrados destructivos estén pausados), para después entrar en la ventana de congelación completa y volver a ejecutar `migration run -c config.yaml --source-frozen`, recogiendo únicamente las claves nuevas o modificadas sin volver a copiar los objetos `done` sin cambios, y cerrar con un `migration diff` final.

---

## 7. Ajuste de rendimiento, limitación de ancho de banda y planificación de disco

### Modelo de concurrencia y límites

El pico de peticiones HTTP simultáneas contra un mismo clúster es aproximadamente **`workers × multipart_concurrency`** (límites estrictos: `workers <= 1024`, `multipart_concurrency <= 64` y `workers × multipart_concurrency <= 4096`). La capa de transporte fuerza HTTP/1.1 con reutilización de conexiones (*connection pooling*), un tiempo de espera predeterminado y configurable de 60 segundos para cabeceras de respuesta (`response_header_timeout`), un tiempo de espera de `max(90s, response_header_timeout)` para lecturas/escrituras bloqueadas (las pausas del limitador de velocidad entre lecturas no disparan este tiempo de espera), 5 intentos S3 por petición de forma predeterminada (`max_attempts`) y páginas `ListObjectsV2` acotadas (`list_max_keys`, predeterminado `100`).

| Carga de trabajo / Síntoma | Ajuste recomendado |
| :--- | :--- |
| **Millones de objetos pequeños (de KB a unos pocos MB)** | Aumente `workers` (`32–64`); mantenga `multipart_concurrency` en `4` |
| **Tamaños de objeto mixtos** | `workers: 16–32`, `multipart_concurrency: 4–8` |
| **Pocos archivos grandes de varios GB / TB** | Reduzca `workers` (`2–8`) y aumente `multipart_concurrency` (`8–16`) |
| **Errores 503 o tiempos de espera agotados en proxy inverso (HAProxy / Nginx)** | Reduzca primero `workers`; si los objetos grandes se bloquean, baje `multipart_concurrency` para mantenerse por debajo del `maxconn` del proxy |
| **Aislar un objeto problemático** | Ejecute temporalmente con `--workers 1` para obtener registros secuenciales |

> [!NOTE]
> `multipart_part_size` admite valores entre `5 MiB` y `5 GiB` (por defecto `16 MiB`). Si un objeto fuese a superar el máximo de `10 000` partes impuesto por S3, la herramienta incrementa automáticamente el tamaño de parte para ese objeto según sea necesario.

### Limitación de ancho de banda y amplificación de lectura

Los sufijos no distinguen mayúsculas de minúsculas, admiten un `/s` opcional y aceptan decimales (por ejemplo, `1.5G`). **Distinga entre `MB` decimal y `MiB` binario**:

| Sintaxis | Fórmula | Bytes por segundo |
| :--- | :--- | :--- |
| `20M`, `20MB`, `20MB/s` | `20 × 1000 × 1000` | `20 000 000` |
| `20Mi`, `20MiB`, `20MiB/s` | `20 × 1024 × 1024` | `20 971 520` |
| `500K` / `500KiB` | `500 × 1000` / `500 × 1024` | `500 000` / `512 000` |
| `1G` / `1GiB` | `1000³` / `1024³` | `1 000 000 000` / `1 073 741 824` |
| `0` u omitido | — | **Sin límite** |

**Multiplicador de tráfico real a considerar en el dimensionamiento**:
- **Objetos pequeños (`< 50 MiB`)**: 1× lectura en origen (limitada) → 1× carga en destino → 1× lectura de verificación en destino.
- **Objetos en carga multiparte (`>= 50 MiB`)**: 1× lecturas de partes por rangos + 1× pasada secuencial en origen para calcular el resumen antes de confirmar (**~2× lecturas en origen en total, ambas sujetas a `rate_limit`**) → 1× carga en destino → 1× lectura de verificación en destino.
- Las cargas al destino, las relecturas desde el destino y `migration diff` (que lee el contenido completo en ambos extremos) **no** están sujetas a `rate_limit`. Si el nodo de migración comparte una única interfaz de red (NIC) para el tráfico de origen y destino, configure `rate_limit` alrededor del 30–40 % de la capacidad total de la NIC.

### Planificación del disco temporal (`spool_dir` y `spool_max_bytes`)

Cada objeto pequeño en vuelo y cada parte activa de una carga multiparte se almacenan temporalmente en un archivo dentro de `spool_dir` y se eliminan inmediatamente después de la transferencia:
- `spool_max_bytes` (por defecto `1 GiB`) acota las reservas temporales simultáneas dentro de una misma ejecución de migración (reservando 1 byte adicional por archivo para detectar desbordamientos).
- Si un único objeto sin dividir (`< multipart_threshold`) o una sola parte (`multipart_part_size`) supera `spool_max_bytes`, ese objeto fallará de inmediato: aumente `spool_max_bytes` cada vez que incremente `multipart_threshold` o `multipart_part_size`.
- Los archivos temporales huérfanos dejados por un `SIGKILL` o un corte de energía quedan fuera del contador en memoria. Monte `spool_dir` en un disco dedicado con margen suficiente y limpie los archivos residuales únicamente tras confirmar que no hay ningún proceso de migración activo.

---

## 8. Reanudación tras interrupción, ciclo de vida de los objetos e investigación de conflictos

### Manejo de señales y recuperación

- **Primera señal `SIGINT` (`Ctrl+C`) o `SIGTERM`**: Inicia un apagado controlado: deja de planificar nuevos objetos, cancela las solicitudes en curso, invoca `AbortMultipartUpload` sobre las sesiones activas, guarda las confirmaciones completadas en SQLite y termina con código de salida `1`.
- **Segunda señal `SIGINT` o `SIGTERM`**: Termina inmediatamente con código de salida `130`. Configure una regla de ciclo de vida en S3 en el clúster de destino para expirar cargas multiparte incompletas al cabo de N días y cubrir así cierres abruptos o cortes eléctricos.
- **Reanudación**: Ejecute `migration migrate -c config.yaml --source-frozen` (o vuelva a lanzar `migration run`). Las filas `done`, `conflict` y `skipped` se omiten; solo se reintentan los objetos `pending` y `failed` con granularidad de objeto completo.

### Máquina de estados de los objetos

```mermaid
stateDiagram-v2
    [*] --> pending: scan detecta un objeto nuevo o modificado en el origen
    pending --> done: Subido y verificado con SHA-256 / el destino ya coincide
    pending --> conflict: La clave existe en destino con tamaño, SHA-256 o metadatos distintos
    pending --> skipped: GET en origen devuelve de forma concluyente 404 NoSuchKey
    pending --> failed: Tiempo agotado, cancelación, mutación en origen o fallo de resumen
    failed --> done: Reintento con migrate exitoso
    failed --> conflict: Reintento con migrate encuentra un objeto diferente en destino
    failed --> pending: Nuevo scan actualiza el inventario
    skipped --> pending: La clave reaparece durante un scan posterior
```

| Estado | Significado |
| :--- | :--- |
| `pending` | Registrado en el inventario SQLite y en espera de ser copiado. |
| `done` | Subido y validado mediante verificación íntegra con SHA-256 y lectura de metadatos desde el destino, o bien objeto preexistente en el destino verificado como idéntico en ambos extremos. |
| `conflict` | La clave de destino ya existe (incluido tras una condición de carrera detectada por `If-None-Match: *`) y difiere en tamaño, resumen SHA-256 o metadatos preservados. **El objeto de destino se conserva intacto** y el caso queda anotado en el registro de conflictos (`conflict.log`). |
| `skipped` | Se asigna únicamente cuando una petición `GET` completa al origen devuelve de forma definitiva `404 NoSuchKey`. Las cancelaciones, los tiempos de espera agotados y los abortos con `NoSuchUpload` pasan a `failed` para reintentarse de forma segura. |
| `failed` | Error de red o tiempo de espera agotado, cambio del ETag en el origen entre el escaneo y la copia, o fallo de verificación. La causa exacta queda guardada en SQLite (`objects.last_error`). |

### Archivos de estado y formato de `conflict.log`

- **Nomenclatura en modo de bucket único frente a todos los buckets**:
  - Bucket único: utiliza literalmente `db_path` (p. ej., `migration.db`) y `conflict_log` (`conflict.log`).
  - Todos los buckets (`bucket: ""`): conserva el nombre base configurado y añade el nombre del bucket (p. ej., `./state/job1.db` → `./state/job1-photos.db`, `./state/job1-logs.db`).
- **Vinculación de identidad y archivos de bloqueo**: Cada base de datos queda vinculada permanentemente al nombre del bucket más los endpoints canonizados de origen y destino, protegida mediante un archivo `.lock` dedicado frente a escritores concurrentes (`status`, al ser de solo lectura, puede ejecutarse en paralelo con una migración activa). Nunca elimine `.db`, `.db-wal`, `.db-shm` ni `.db.lock` mientras haya un trabajo activo.
- **Formato de `conflict.log`**: Líneas delimitadas por tabuladores con marcas de tiempo RFC3339 en UTC (las claves de objeto que contienen caracteres de control, barras invertidas o comillas iniciales se escapan con formato de comillas de Go):
  ```text
  <clave-del-objeto>	<LastModified-origen>	<LastModified-destino>
  ```

---

## 9. Códigos de salida y resolución de problemas frecuentes (FAQ)

### Códigos de salida

| Código | Significado |
| :--- | :--- |
| `0` | El comando finalizó sin fallos de transferencia ni de verificación (nota: sin `--strict`, las filas `conflict` y `skipped` siguen devolviendo `0`) |
| `1` | Configuración u opciones inválidas, falta de `--source-frozen`, escaneo incompleto, fallos al copiar objetos, ausencia de base de datos de estado en `status`, discrepancias o errores en `diff`, fallo del control `--strict` o cancelación controlada por señal |
| `130` | Terminación inmediata forzada tras recibir una segunda señal `SIGINT` / `SIGTERM` |

### Errores comunes y soluciones

| Error / Síntoma | Causa y solución |
| :--- | :--- |
| `migration requires frozen source writes and deletes...` | No se confirmó la congelación del origen. Detenga externamente las escrituras y borrados en el origen y después pase `--source-frozen` o configure `source_frozen: true`. |
| `migration requires an existing completed scan; run scan or run first` | Se invocó `migrate` sin una generación de escaneo completada (falta la base de datos o un `scan` anterior se interrumpió). Complete `scan` o utilice `run`. |
| `no state DBs found; run scan first` | Se ejecutó `status` antes de cualquier escaneo o con una ruta `db_path` incorrecta. Revise `-c` y ejecute `scan` primero. |
| `state DB ... is in use by another writer` | Otro proceso de `migration` mantiene el bloqueo exclusivo de escritura sobre esta base de datos. Asegúrese de que solo haya un escritor por archivo de estado. |
| `state ... bound to "...", expected "..."` o discrepancia de endpoints | Se está reutilizando una base de datos de estado vinculada a otro bucket o clúster (o una base de datos heredada sin vincular con filas ya procesadas). Apunte el nuevo trabajo a un directorio de estado limpio. |
| `workers must be >= 1` / `env WORKERS="..." is not an integer` | Se configuró `WORKERS` / `--workers` en `0`, con un valor negativo o con un valor de ancho de banda como `20M`. Utilice `--rate-limit 20M` / `RATE_LIMIT=20M` para limitar el ancho de banda. |
| `concurrency exceeds resource limits` | Se superaron los límites máximos de seguridad (`workers <= 1024`, `multipart_concurrency <= 64`, producto `<= 4096`). Reduzca uno o ambos valores. |
| `multipart_part_size must be >= 5242880 (5 MiB)` | S3 rechaza partes no finales menores de 5 MiB. Utilice el valor predeterminado `16777216` (16 MiB) o uno superior. |
| Un objeto falla por exceder el presupuesto de `spool_max_bytes` | Un solo objeto sin dividir o una sola parte supera `spool_max_bytes` (por defecto 1 GiB). Aumente `spool_max_bytes` o reduzca `multipart_part_size` / `multipart_threshold`. |
| Aumentar `--workers` no acelera `scan` | Comportamiento esperado: la paginación de `ListObjectsV2` es intrínsecamente secuencial. `--workers` acelera la fase de copia y `diff`. |
| `ListObjectsV2 ... net/http: timeout awaiting response headers` | Un listado profundo sobre discos HDD lentos, millones de objetos pequeños/marcadores de borrado o un proxy superó `response_header_timeout`. Reduzca `--list-max-keys` (p. ej., `20`–`50`), aumente `--response-header-timeout` (p. ej., `5m`) y `--max-attempts` (p. ej., `10`), y conéctese directamente a un nodo de almacenamiento de origen sano. |
| Alto consumo de ancho de banda durante `diff` pese a `--rate-limit` | Comportamiento esperado: `rate_limit` limita únicamente las lecturas en el origen durante `run` / `migrate`; `diff` lee el contenido completo en ambos lados a máxima velocidad. Programe `diff` en horarios de baja demanda. |
| `create diff JSONL: ... file exists` | `--issues-jsonl` rechaza sobrescribir archivos de auditoría ya existentes. Indique una nueva ruta de salida. |
