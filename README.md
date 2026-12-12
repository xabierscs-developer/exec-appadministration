# exec-appadministration (executor)

Servicio Go pequeño que es el **único componente con acceso al Docker Engine** del host Debian.
La API de administración (Java, `mic-appadministration`) **no monta `docker.sock`**: habla con este
servicio por HTTP en la red interna. Una dependencia externa (`gopkg.in/yaml.v3`), binario estático
de ~8 MB, ~5 MB de RAM en reposo.

## Arquitectura

```
mic-appadministration ──HTTP+Bearer──▶ executor ──exec directo──▶ docker / docker compose ──▶ docker.sock
                                          │  └─ escribe /run/platform-ops/<op> ──▶ systemd .path ──▶ platform-op@<op>.service (root, host)
                                          └─ lee app-hub (ro): apps/*/app.yaml  ·  estado: /var/lib/executor/state.json
```

Paquetes (`internal/`): `api` (HTTP v1), `auth` (Bearer), `catalog` (carga/validación de `app.yaml`),
`compose` (CommandRunner + construcción de comandos), `ops` (cola idempotente y puerto `HostOps`),
`release` (release/rollback), `state` (JSON atómico).

### Por qué el CLI `docker compose` y no el SDK
El CLI mantiene paridad exacta con los ficheros compose de app-hub (variables, `--env-file`, perfiles,
`--wait`), añade 0 dependencias Go y la imagen final solo necesita `docker-cli` + `docker-cli-compose`.
El SDK obligaría a reimplementar la resolución de compose (o importar `compose-go`, ~100 dependencias).
Se invoca siempre con `exec` directo (sin shell) y argumentos construidos por el código.

### Por qué no se expone docker.sock a la API
Acceso a `docker.sock` equivale a root en el host (basta `docker run -v /:/host`). La API Java es la
superficie expuesta (usuarios, JWT, entradas externas); si se compromete, no debe heredar root. El executor
reduce el radio de impacto: solo acepta operaciones de lista cerrada del catálogo, no ofrece "ejecutar
comando", ni "montar ruta", ni "imagen arbitraria". Un atacante con el token solo puede hacer lo que
la API legítima ya podía (start/stop/release de imágenes permitidas del propio repo).

## Modelo de amenazas (resumen)

| Amenaza | Mitigación |
|---|---|
| Parámetros maliciosos (inyección, path traversal) | Todo se valida contra el catálogo y regex estrictas; rutas del catálogo deben ser relativas y sin `..`; sin shell; `--` antes del nombre de servicio en logs |
| Imagen arbitraria | Solo `repo@sha256:<64hex>` y el repo debe estar en `images` del entorno |
| Token filtrado/adivinado | Token ≥16 chars desde fichero, comparación SHA-256 + `ConstantTimeCompare`; no se loguean cabeceras ni cuerpos ni credenciales |
| Credenciales de registro | Fichero de solo lectura (`usuario:token`, scope `read:packages`), `docker login --password-stdin`, `DOCKER_CONFIG` en tmpfs |
| Abuso/DoS | Cuerpo ≤64 KB, timeouts HTTP, timeout por operación, máx. operaciones globales, 1 operación mutante por despliegue (cola), máx. streams de logs (429) |
| Repetición de peticiones | Idempotencia por `(despliegue, requestId)`; mismo requestId con otra operación → 409 |
| Escalada por el contenedor | no root (UID 10001 + `group_add` del GID docker), FS read-only, `cap_drop: ALL`, `no-new-privileges`, sin puertos publicados, hub en `:ro` |
| Operaciones de host (reboot…) | El contenedor **no** ejecuta nada en el host; ver siguiente sección |

Límites asumidos: quien tenga el token y alcance de red puede operar los despliegues del catálogo; el catálogo
(app-hub) es de confianza (quien lo modifique decide qué ficheros compose se ejecutan). El grupo `docker`
sigue siendo equivalente a root: el executor es el único servicio que lo tiene y está endurecido por lo anterior.

## Operaciones de host sin dar root al contenedor
`HostOps` es un puerto (`ops.HostOps`). El adaptador por defecto (`ops.SignalDir`) solo **escribe un fichero**
`/run/platform-ops/<op>` (`op` ∈ `docker-prune, reboot, shutdown, refresh-images, run-backup, restore-test`;
cualquier otro valor se rechaza). Una unidad `platform-op@<op>.path` del host (`PathExists`) arranca
`platform-op@<op>.service`, que consume la señal y ejecuta `platform-op-run <op>` (lista cerrada de comandos
fijos; los largos usan `systemctl start --no-block <unidad>`). Así el contenedor solo necesita escribir en un
directorio, nunca habla con systemd/D-Bus ni tiene root; el contenido del fichero es solo el `requestId`
(informativo) y no influye en lo que se ejecuta. La operación se marca `succeeded` cuando la señal se ha
entregado (“solicitada al host”), no cuando el trabajo del host termina. Instalación: `deploy/systemd/install.sh`.

## Variables de entorno

| Variable | Defecto | Descripción |
|---|---|---|
| `EXECUTOR_ADDR` | `:8091` | Escucha (solo red interna; no publicar puertos) |
| `EXECUTOR_TOKEN_FILE` | **obligatoria** | Fichero con el token Bearer (≥16 chars) |
| `EXECUTOR_HUB_ROOT` | **obligatoria** | Ruta de app-hub (ro). **Montar en la misma ruta absoluta que en el host** (los bind mounts relativos de los compose los resuelve el executor pero los crea el daemon del host) |
| `EXECUTOR_STATE_DIR` | `/var/lib/executor` | `state.json` e `images/<project>.env` |
| `EXECUTOR_REGISTRY` / `EXECUTOR_REGISTRY_CREDENTIALS_FILE` | `ghcr.io` / vacío | Login de solo lectura (`usuario:token`) |
| `EXECUTOR_HOST_OPS_DIR` | `/run/platform-ops` | Directorio de señales |
| `EXECUTOR_HWMON_DIR` | `/sys/class/hwmon` | Temperaturas (vacío si no está montado) |
| `EXECUTOR_OP_TIMEOUT_SECONDS` | `300` | Base del timeout por operación (se suma el `health.timeoutSeconds`) |
| `EXECUTOR_PULL_TIMEOUT_SECONDS` | `600` | Timeout de `docker pull` |
| `EXECUTOR_MAX_CONCURRENT_OPS` | `4` | Operaciones simultáneas globales |
| `EXECUTOR_MAX_LOG_STREAMS` | `8` | Streams de logs simultáneos |
| `EXECUTOR_AUTOSTART` | `false` | Al arrancar, `up` de los entornos con `autostart: true` (dependencias primero) |
| `EXECUTOR_DOCKER_BIN` / `EXECUTOR_DOCKER_CONFIG` | `docker` / `/tmp/docker-config` | Binario y config de docker (tmpfs) |
| `EXECUTOR_SECRETS_DIR` | `/srv/secrets` | Si existe `<dir>/<env>/<app>/.env` (por `id` o por nombre de directorio de la app) se usa en lugar del `envFile` del hub (mismo criterio que `platform-up.sh`). Debe coincidir con el `SECRETS_DIR` montado en el contenedor |

### Catálogo: carga, recarga y arranque
- Se valida al arrancar (campos desconocidos = error, igual que `additionalProperties: false` del esquema). El `id` puede diferir del
  directorio (`libreria` en `apps/libreria-punto-aparte`).
- **Primer arranque con `app.yaml` inválido: el executor no arranca** y el error agregado (fichero + motivo) sale en los logs.
- Cada carga válida guarda una instantánea en `$EXECUTOR_STATE_DIR/catalog.last-good.json`. Si luego el hub se rompe y el executor
  se reinicia, **arranca con el último catálogo válido** (aviso en logs) en vez de quedarse caído.
- `POST /v1/catalog/reload` (autenticado) relee el hub sin reiniciar: `200 {"apps":N,"deployments":M}`; si es inválido
  `422 {"code":"CATALOG_INVALID"}` y se **conserva el catálogo anterior**.
- Campos: `dependsOn` (la acción `start` levanta antes las dependencias del mismo entorno, salvo las `selfManaged`), `autostart`
  (con `EXECUTOR_AUTOSTART=true`, salvo `selfManaged`: ese lo levanta `platform.service`), `capabilities` (`pause`), `selfManaged`.

### `selfManaged: true` (la plataforma se despliega a sí misma)
`start|stop|restart|shutdown|pause|unpause` sobre un despliegue `selfManaged` devuelven **409** `{"code":"SELF_MANAGED"}` sin tocar docker
(comprobado en API y en `compose.Client.Action`). Permitido: `release`, `rollback`, `status`, `logs`, `stats`. `selfManaged` + `pause` es inválido.
Limitación conocida: un release que cambie la imagen del propio executor recrea su contenedor y mata la operación en curso (no hay
rollback automático en ese caso; el estado en memoria se pierde). Para ese componente conviene hacer el release desde el host.

### Ficheros de entorno (`.env.pro` / `.env.pre`) y rutas de estado
- El hub se monta **solo lectura** y normalmente trae solo `.env.*.example`. Orden de búsqueda del `--env-file` de cada despliegue:
  `$EXECUTOR_SECRETS_DIR/<env>/<app.id>/.env` → `.../<env>/<directorio-de-app>/.env` → `apps/<dir>/<envFile>` del hub.
- Si no existe ninguno: **409 `ENV_FILE_MISSING`** (status/stats/logs) o operación `failed` con el mensaje
  `falta el fichero de entorno de <dep> ...: crea <ruta>` (acciones/release). No se llama a docker.
- El executor nunca escribe en el hub: el override de imágenes va a `$EXECUTOR_STATE_DIR/images/<project>.env` (segundo `--env-file`),
  y `state.json` / `catalog.last-good.json` en `$EXECUTOR_STATE_DIR` (escribible, propiedad de 10002).

### Qué debe montarse en el contenedor y por qué
Revisado contra `app-hub/apps/appadministration/compose.yaml`:

| Montaje | Motivo |
|---|---|
| `${APPHUB_HOST_PATH}` → **misma ruta** (`:ro`, `create_host_path: false`) y `EXECUTOR_HUB_ROOT` = esa ruta | El CLI lee `compose.yaml` aquí, pero los bind mounts **relativos** (`./x`) se resuelven a rutas absolutas *en este contenedor* y el daemon los busca en el **host**: solo funcionan si la ruta es idéntica |
| `${SECRETS_DIR}` → misma ruta (`:ro`) | `docker compose` valida que existan los `secrets: file:` de las apps y aquí se leen los `.env` de secretos |
| `/var/run/docker.sock` | Único servicio con acceso al daemon |
| `${DATA_DIR}/platform/executor` → `/var/lib/executor` (rw, UID 10002) | `state.json`, `images/<project>.env`, instantánea del catálogo |
| `/run/platform-ops` | Directorio de señales de host (`EXECUTOR_HOST_OPS_DIR`) |
| `/sys/class/hwmon` y `/sys/devices` → `/host/sys/...` (`:ro`) + `EXECUTOR_HWMON_DIR=/host/sys/class/hwmon` | Temperaturas (los `hwmon*` son enlaces a `/sys/devices`) |
| tmpfs `/tmp` | `DOCKER_CONFIG` (`docker login` por stdin) con el FS en solo lectura |

Las variables de interpolación de cada app (`DATA_DIR`, `SECRETS_DIR`, imágenes, …) las toma `docker compose` de su `.env` + override, **no** del
entorno del executor.

### Variables: compose de app-hub vs código
`EXECUTOR_ADDR`, `EXECUTOR_TOKEN_FILE`, `EXECUTOR_HUB_ROOT`, `EXECUTOR_STATE_DIR`, `EXECUTOR_HOST_OPS_DIR` y `EXECUTOR_HWMON_DIR` que pasa el
compose son exactamente las que lee el código (sin sobrantes ni faltantes). `GET /healthz` responde `200 {"status":"ok"}` **sin** autenticación y el
healthcheck del compose (`wget -q -O /dev/null http://127.0.0.1:8091/healthz`) funciona con el `wget` busybox de la imagen alpine
(verificado: contenedor `healthy`; busybox `wget` no soporta `--header`, por eso no se puede usar para endpoints autenticados).
Observaciones sobre el compose (no editado): el executor no recibe `EXECUTOR_REGISTRY_CREDENTIALS_FILE` ni monta ningún secreto
`ghcr_readonly`, por lo que `docker pull` de imágenes privadas de GHCR fallará salvo que se añada; `EXECUTOR_SECRETS_DIR` tampoco se pasa
(vale el defecto `/srv/secrets`; si `SECRETS_DIR` es otro, hay que pasarla); `EXECUTOR_AUTOSTART` queda en `false` (el arranque lo hace `platform.service`).

## API v1
Todas con `Authorization: Bearer <token>` salvo `/healthz`. Errores: `{"error":"..."}`.

```bash
T=$(cat token); U=http://executor:8091
curl $U/healthz
curl -H "Authorization: Bearer $T" $U/v1/catalog
curl -X POST -H "Authorization: Bearer $T" $U/v1/catalog/reload   # relee el hub sin reiniciarcurl -H "Authorization: Bearer $T" $U/v1/deployments/libreria:pro/status
curl -X POST -H "Authorization: Bearer $T" -d '{"action":"restart","requestId":"r-0001"}' $U/v1/deployments/libreria:pro/actions   # 202 {"operationId":"..."}
curl -H "Authorization: Bearer $T" $U/v1/operations/<operationId>
curl -X POST -H "Authorization: Bearer $T" -d '{"image":"ghcr.io/xabierscs-developer/libreria-punto-aparte@sha256:<64hex>","requestId":"r-0002"}' $U/v1/deployments/libreria:pro/release
curl -X POST -H "Authorization: Bearer $T" -d '{"image":"ghcr.io/...@sha256:<previo>","requestId":"r-0003"}' $U/v1/deployments/libreria:pro/rollback
curl -N -H "Authorization: Bearer $T" "$U/v1/deployments/libreria:pro/logs?tail=100&since=10m&service=app&follow=true"
curl -H "Authorization: Bearer $T" $U/v1/deployments/libreria:pro/stats
curl -X POST -H "Authorization: Bearer $T" -d '{"op":"docker-prune","requestId":"r-0004"}' $U/v1/host/operations
curl -H "Authorization: Bearer $T" $U/v1/host/info
```

- **Acciones**: `start` (levanta antes las dependencias `dependsOn` del mismo entorno, si existen), `stop`, `restart`, `shutdown` (`down`), `pause`/`unpause` (requieren la capability `pause`, si no 422). Estado: `running|stopped|paused|degraded|missing` calculado sobre `health.services`.
- **Release/rollback**: valida imagen → login (si hay credenciales) → `docker pull` → escribe `/var/lib/executor/images/<project>.env` (atómico) → `compose up -d --no-build --wait --wait-timeout` → si falla restaura el override previo y relanza; la operación queda `failed` con `rolledBackTo` (imagen previa; vacío si se volvió al valor por defecto del compose y el `message` lo indica). El override se pasa como segundo `--env-file`, tras el `envFile` del entorno. `state.json` guarda por componente imagen/digest actual y previo. `GET /v1/operations/{id}` devuelve `rolledBackTo` cuando revirtió (el campo se omite si no hubo reversión o si se volvió al valor por defecto del compose) y `GET .../status` incluye `selfManaged` y `components` (`repo → {image,digest,previous,previousDigest,updatedAt}`), con la imagen anterior por componente. Tras un fallo el estado conserva la imagen vigente.
- **Idempotencia**: mismo `requestId` en el mismo despliegue (o `host`) devuelve el mismo `operationId` sin reejecutar; con otra operación → 409. Las operaciones se retienen 24 h en memoria.
- **Logs SSE**: `data: {"ts","service","stream","line"}`. Se cierra al cancelar el cliente. Limitación: compose multiplexa stdout/stderr, `stream` es siempre `stdout`.
- **Host info**: `power` es siempre `null` (sin fuente de potencia definida).

## Desarrollo y verificación
No hace falta Go en el host; todo en Docker:
```bash
docker build --target test -t executor:test .   # gofmt + go vet + go test -race
docker build -t executor:latest .
docker run --rm -v ${PWD}:/src -w /src golang:1.23 go test ./...
```
Despliegue de ejemplo: `compose.example.yaml` (el `docker.sock` se monta solo en este servicio). El despliegue real es
`app-hub/apps/appadministration/compose.yaml`.

### Tests
- Unitarios/API (fakes de docker): `docker run --rm -v ${PWD}:/src -w /src golang:1.23 go test ./...`.
- **Hub real** (`internal/catalog/hub_test.go`, `TestRealHub`): carga `app-hub` completo, valida cada `app.yaml` contra
  `apps/app.schema.json` (validador JSON Schema mínimo en el propio test), comprueba que los campos del esquema coinciden con los
  que entiende el executor (detecta deriva en ambos sentidos) y la semántica de `selfManaged`/`autostart`/`capabilities`. Ruta por
  `EXECUTOR_TEST_HUB_ROOT` (defecto `../../../app-hub`); **se omite si no existe**:
  `docker run --rm -v ${PWD}:/src -v D:\server\app-hub:/hub:ro -e EXECUTOR_TEST_HUB_ROOT=/hub -w /src golang:1.23 go test -v -run RealHub ./internal/catalog`
- **Prueba de humo real** (`internal/smoke`, build tag `smoke`; `sh scripts/smoke.sh`, requiere Docker y red a Docker Hub): servidor API en proceso
  con `ExecRunner` real contra `testdata/hub` (proyectos `smoke-demo`/`smoke-flaky`, se eliminan al terminar). Cubre
  start → pause → unpause → stop → start → restart, stats, logs SSE (histórico y `follow` recibiendo una línea nueva), release correcto por
  digest y **rollback automático por healthcheck real** (`nginx:1.24-alpine` hace fallar el healthcheck de `testdata/hub/apps/flaky`;
  `nginx:alpine` pasa): la operación queda `failed` con `rolledBackTo` = digest bueno, el contenedor sigue `running` con la imagen buena,
  `state.json` y el override `images/smoke-flaky.env` coherentes; `rollback` explícito y `shutdown`.
  En PowerShell: compilar con `docker run --rm -v ${PWD}:/src -w /src -e CGO_ENABLED=0 golang:1.23 go test -c -tags smoke -o /src/.smoke.test ./internal/smoke`
  y ejecutar `docker run --rm -v ${PWD}:/src -v /var/run/docker.sock:/var/run/docker.sock -w /src/internal/smoke alpine:3.20 sh -c 'apk add --no-cache -q docker-cli docker-cli-compose && /src/.smoke.test -test.v'`.

### Unidades systemd (`deploy/systemd/`)
`platform-op-run` asume tres unidades que ahora se incluyen: `platform-backup.service` y `platform-restore-test.service` (mismas que
`app-hub/platform/backup/systemd/`, ejecutan `/srv/platform/platform/backup/{backup,restore-test}.sh`; `PLATFORM_ROOT=/srv/platform`
= raíz del hub) y `platform-refresh-images.service` → `platform-refresh-images`, que hace **solo** `docker compose pull --ignore-buildable`
de `platform/monitoring`, `platform/edge` y las `PRO_APPS` de `/etc/platform/platform.env` (mismo cálculo de `.env` que `platform-up.sh`),
sin `up`/restart, con `flock`, continuando ante fallos y saliendo con 1 si alguno falla. `install.sh` instala todo.
Validación: `docker run --rm -v ${PWD}/deploy/systemd:/u:ro -v ${PWD}/scripts:/s:ro debian:12 sh /s/verify-systemd.sh`
(`systemd-analyze verify` exit 0 sobre las tres unidades y las instancias de `platform-op@`; `bash -n`; el script de refresh se probó con un `docker` falso:
sin `up`, error de un proyecto → exit 1 pero el resto se descarga). Si el hub no está en `/srv/platform`, los `ExecStart` de backup/restore-test hay que ajustarlos.

`testdata/hub/` contiene un catálogo de ejemplo (nginx:alpine) para las pruebas de humo.
