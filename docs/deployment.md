# Docker 单机自托管部署

本指南用于在一台 `linux/amd64` 主机上部署 Smart Bill Manager 公开实测版。默认只监听 `127.0.0.1:8080`，适合在部署主机本机实测。它不是带 TLS、域名、远程数据库或高可用能力的生产部署方案。

## 前置条件

- `linux/amd64`；
- Docker Engine；
- 至少 6 GiB 可用内存和足够的数据库、对象文件空间；
- 首次拉取镜像时能访问 `ghcr.io` 和 Docker Hub。

首次进入 Clean Slate 新架构只支持全新数据库和对象目录，不读取或迁移 `v0.2.4` 及更早版本数据。完成首次安装后，后续新架构版本默认保留当前 PostgreSQL 数据并执行版本化结构升级。

## 安装

两条 `docker run` 起 PostgreSQL 和应用。应用容器发现数据库还没有 Schema 时会自行完成初始化，数据库连接和管理员账号都在浏览器里配置。

> [!IMPORTANT]
> 这是**单角色**部署：应用使用的数据库账号同时具备建表权限。`sbm_admin` / `sbm_migration` / `sbm_runtime` 三层权限分离不在这条路径上，应用被攻破时攻击者可以直接修改表结构。升级的备份门禁由 `SBM_ALLOW_MIGRATION` 承担，见「参数说明」。

### 1. 数据库

容器名随意，应用那边用地址指过去即可。两个容器都留在 Docker 默认的 `bridge` 网络，按 **IP + 端口**对接；默认网络不解析容器名，所以地址一律填 IP。

```bash
docker run -d --name smart-bill-manager-db \
  --restart unless-stopped \
  -p 127.0.0.1:5432:5432 \
  -e POSTGRES_USER=sbm_app \
  -e POSTGRES_DB=smart_bill_manager \
  -e POSTGRES_PASSWORD=<数据库密码> \
  -v sbm-postgres:/var/lib/postgresql/data \
  postgres:17-alpine

docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' smart-bill-manager-db
```

`-p 127.0.0.1:5432:5432` 把库开在宿主机回环上，供 `psql`、`pg_dump` 和图形客户端直接连接。**只能绑 `127.0.0.1`**：绑到 `0.0.0.0`（写成 `-p 5432:5432` 就是这个效果）会把数据库开给整个局域网，而 Docker 发布端口会绕过 ufw 等宿主机防火墙规则。宿主机 5432 被占用时改宿主侧端口即可，例如 `-p 127.0.0.1:15432:5432`，容器侧保持 `5432`。

应用容器不经过这个端口，它在默认 bridge 上按容器 IP 直连数据库。因此宿主端口改成什么都不影响应用，初始化页里填的始终是上面查到的容器 IP。

### 2. 应用

```bash
docker run -d --name smart-bill-manager \
  --restart unless-stopped --init --stop-timeout 20 \
  -p 127.0.0.1:8080:8080 \
  -v sbm-data:/var/lib/sbm \
  ghcr.io/tuoro/smart-bill-manager:v0.7.0
```

打开 <http://127.0.0.1:8080>，页面分两步引导：先填数据库连接信息（地址改成上一步查到的 IP，端口 `5432` 和库名保持预填值，账号密码用上一步设置的），验证通过后自动建表；再创建管理员账号。两步都完成后即可登录。

也可以用 `-e SBM_POSTGRES_HOST=<数据库 IP>`、`-e SBM_POSTGRES_USER`、`-e SBM_POSTGRES_PASSWORD` 预先指定，页面就会跳过第一步。环境变量优先于页面写入的配置。默认网络自带出站访问，Provider 调用无需额外配置。

### 2.1 IP 变化

IP 在 `docker restart` 后不变；数据库容器删除重建则**可能变**——地址按可用顺序分配，实测既出现过 `172.22.0.2` → `172.22.0.3`，也出现过原地址被立刻收回复用、重建后不变。变了应用就连不上，按 2.2 填新 IP 再重启应用容器即可。

需要地址长期固定，可以给数据库容器接一个自定义网络并用容器名作地址（`docker network create` 后两个容器都加 `--network`），或在宿主机上给它留一个固定地址。这不是默认路径，只在反复重建数据库容器时才值得。

### 2.2 修改已保存的数据库连接

登录后在「系统 → 数据库连接」里可以查看和修改，只有 Owner 可见。页面提供「检测连接」，保存前会先实际连一次，连不上就不保存。

**保存后需要重启应用容器才会生效**——现有连接池和后台任务仍绑定在旧配置上。页面会给出提示：

```bash
docker restart smart-bill-manager
```

连接由环境变量固定时（传了 `SBM_POSTGRES_PASSWORD_FILE` 或 `SBM_POSTGRES_PASSWORD`），页面只展示不可修改，并说明应在容器参数中修改——因为环境变量优先级高于该文件，改文件不会生效。

**数据库已经连不上的情况**下应用无法启动，自然也进不了设置页。此时用环境变量覆盖：`-e SBM_POSTGRES_HOST=<新地址>` 等，重建应用容器即可；或删除 `/var/lib/sbm/config/database.json` 后重启，会重新进入初始化页的数据库配置这一步（已创建的管理员账号不受影响）。应用拒绝启动时的错误信息会给出当前地址、配置文件路径和这两种修复方式。

### 3. 使用已有的 PostgreSQL

数据库连接的四项都是普通环境变量，指向任意可达实例即可——同一台机器上已有的 Postgres、NAS 上的共用实例或另一台主机。此时不需要起数据库容器，也不需要查 IP：

```bash
  -e SBM_POSTGRES_HOST=192.168.1.10 \
  -e SBM_POSTGRES_PORT=5432 \
  -e SBM_POSTGRES_DATABASE=smart_bill_manager \
  -e SBM_POSTGRES_USER=sbm_app \
  -e SBM_POSTGRES_PASSWORD=<数据库密码> \
```

该账号需要能在目标库建表（首启要应用迁移）。跨主机连接应把 `SBM_POSTGRES_SSL_MODE` 设为 `verify-full` 并通过 `SBM_POSTGRES_ROOT_CERTIFICATE_FILE` 挂载根证书；默认的 `disable` 只适合同机或可信内网。

### 4. 参数说明

**`SBM_DEPLOYMENT_MODE`（默认 `local`，通常不用传）。** 声明这个部署跑在明文回环还是 TLS 之后。

- `local`：会话 Cookie 不带 `Secure` 标志，不发送 HSTS 头。**明文 HTTP 必须用这个**——`Secure` Cookie 浏览器只在 HTTPS 下回传，在 `http://127.0.0.1` 上设了就会登录不上。
- `production`：Cookie 自动带 `Secure`，并发送 `Strict-Transport-Security`。

镜像默认 `local`，本节的明文回环部署不需要传。`SBM_COOKIE_SECURE` 同样不用传，默认由模式推导。只有一种情况需要显式覆盖：`local` 模式但由外部反向代理终止 TLS，此时设 `SBM_COOKIE_SECURE=true`。`production` 模式下设成 `false` 会被拒绝启动。

发布验证使用的内部 Compose 配置仍强制显式声明这两项，不受镜像默认值影响。

**其余有默认值，按需覆盖。** `SBM_POSTGRES_HOST`（`database`）、`SBM_POSTGRES_PORT`（`5432`）、`SBM_POSTGRES_DATABASE`（`smart_bill_manager`）、`SBM_POSTGRES_USER`（`sbm_runtime`）、`SBM_POSTGRES_SSL_MODE`（`disable`）、`SBM_SESSION_TTL`（`168h`）、`SBM_AI_CONCURRENCY`（`2`）。objects 路径、poppler 路径和迁移目录由镜像固定，正常不需要改。

**数据库连接。** 三种来源，按优先级：`SBM_POSTGRES_PASSWORD_FILE`（挂载 secret 文件）> `SBM_POSTGRES_PASSWORD` 明文环境变量 > 初始化页写入的 `/var/lib/sbm/config/database.json`。明文环境变量由入口脚本写入受限文件后即从环境中移除，应用进程的 `/proc/self/environ` 里不会保留。

**钉钉收单（可选）。** 不需要任何环境变量。管理员在「系统 → 钉钉收单」页新增机器人，填入钉钉开放平台应用的 AppKey / AppSecret，点「检测凭据」，再「启用」；多家企业各用自己的钉钉时各配一个。AppSecret 用主密钥加密落库，界面只回显「已设置」。启用后进程向钉钉发起一条出站长连接（Stream 模式），**不需要公网入站**；停用或更换凭据即时生效，不必重启。成员在「账号与密码」页生成绑定码，在单聊里发给机器人完成绑定，之后把图片或 PDF 直接发给机器人即进入识别队列。同一个 AppKey 全局只能配置一次。某个机器人的密钥用当前主密钥解不开时（例如恢复到另一台机器），启动时只跳过它并标为检测失败，服务照常启动。建应用、绑定账号和聊天里可用的回复见[钉钉收单配置](dingtalk.md)。

初始化页写入的配置同样只保存非秘密字段；密码单独存为同目录下的 0600 文件，与挂载 secret 走同一条读取契约。连接验证失败时两个文件都会被删除，部署回到未配置状态而不是固化一份连不上的设置。

**卷内布局。** `-v sbm-data:/var/lib/sbm` 下有三个目录，权限各不相同：`objects/`（`sbm:sbm 0700`，上传的原件）、`secrets/`（`root:sbm 0710`，只放主密钥，应用只能穿越不能写）、`config/`（`sbm:sbm 0700`，初始化页写入的数据库配置与密码）。主密钥与应用可写目录刻意分开，避免被攻破的应用覆盖它。

**主密钥。** 未挂载 `/run/secrets/sbm_master_key` 时，入口脚本在 `/var/lib/sbm/secrets/master-key` 生成一份并在日志中提示。**必须把它单独备份出去**——丢失后已保存的 Provider API Key 无法恢复。注意它和数据在同一个卷里，因此备份时必须把它复制到另一处单独保管，不能只依赖卷本身。

为避免密钥写进容器可写层后随容器一起丢失，入口脚本要求 `/var/lib/sbm` 或 `/var/lib/sbm/secrets` 确实来自挂载卷，否则以 `master_key_storage_not_persistent` 失败。上面的 `-v sbm-data:/var/lib/sbm` 满足该条件。原件目录还受入口持久化守卫和启动一致性守卫保护，旧匿名卷的迁移见[「原件目录迁移」](#原件目录迁移)。

**升级。** 换用新版本镜像重建应用容器即可，但**迁移不会自动执行**。检测到未执行的迁移时应用拒绝启动，并给出待执行条数：

```
检测到 1 条未执行的数据库迁移（已应用 8 / 共 9）。迁移会原地修改现有数据且不可回滚，
请先创建并验证备份，然后设置 SBM_ALLOW_MIGRATION=true 重新启动以应用它们
```

请先按[备份与恢复说明](backup-restore.md)创建并独立验证备份——把数据目录映射到宿主机只提供持久化，不构成可恢复的备份，迁移改坏的数据会被原样保留。确认备份可用后加上 `-e SBM_ALLOW_MIGRATION=true` 重建容器，应用会先执行迁移再启动。迁移完成后可以去掉该变量。

镜像比数据库旧（数据库里有镜像不认识的迁移）时始终拒绝启动，不受该变量影响——旧代码读新结构会写坏数据。

**首启初始化。** 应用启动时检查目标库有没有 `schema_migrations`。没有就自行应用全部迁移——此时把运行账号同时当作迁移身份使用，因此该账号需要建表权限，这就是本节开头所说的单角色模式。已有 Schema 且没有待执行迁移时完全不触发。

**创建管理员。** 没有任何环境变量参与，全部在浏览器完成。首次访问任意页面都会被引导到一次性初始化页 `/setup`，填写管理员用户名和密码即可；姓名、工作区名称、币种和时区在「更多设置」里可选。登录标识符可以是纯用户名（如 `admin`），系统不发送任何邮件，不要求可收信的邮箱地址。创建成功后 `GET /api/v1/setup` 永久返回 `required: false`，该页面不再出现，重复提交被拒绝。

"只能创建一次"由 [`BootstrapOwner`](../apps/api/internal/adapters/postgresql/identity.go) 的 Serializable 事务保证——它在同一事务里统计身份记录，非空即回滚，不依赖接口层的预检查，因此并发和重放都无法绕过。

### 5. 加固参数

上面的命令为了可读性省略了下面这组加固约束。生产以外的本机试用可以不加；需要收紧时补上：

```bash
  --read-only \
  --tmpfs /tmp:rw,noexec,nosuid,nodev,size=268435456 \
  --tmpfs /run/sbm-secrets:rw,noexec,nosuid,nodev,size=65536,mode=0700 \
  --cap-drop ALL \
  --cap-add CHOWN --cap-add DAC_OVERRIDE --cap-add SETGID --cap-add SETUID \
  --security-opt no-new-privileges:true \
  --pids-limit 256 --cpus 2 --memory 3584m
```

`--read-only` 与两条 `--tmpfs` 必须同时使用：入口脚本要写 `/run/sbm-secrets`，应用要写 `/tmp`。保留 `--cap-drop ALL` 时必须补回那四个 capability，入口脚本要用它们修正 secret 与对象目录属主后再降权到 `sbm`。

`--read-only` 与两条 `--tmpfs` 必须同时使用；保留 `--cap-drop ALL` 时必须补回那四个 capability，入口脚本要用它们修正 secret 与对象目录属主后再降权到 `sbm`。这两点在上文已说明。

## 首次登录后

登录后在“AI 配置”页面创建配置，依次完成能力检测和激活；API Key 只通过页面提交并加密保存，不要写入环境变量或命令行。

能力检测失败时，结果里会写明 HTTP 状态码和供应商自己的报错（认证失败除外），网络问题会指出是域名、证书、代理、端口还是超时。先按这句话排查，再换模型或供应商。

表单里还有「采样温度」和「深度推理」两项。识别只需照抄票面，温度 0、关闭深度推理最快也最稳；但有的模型锁死了温度、收到 0 会直接拒绝，有的模型只能思考、关不掉推理，而且各家关闭推理的参数写法不同。填好接口地址后，表单会按下表预选，其余地址保持「温度 0、推理由模型决定」：

| 接口地址 | 采样温度 | 深度推理 |
|---|---|---|
| 阿里云百炼 `*.aliyuncs.com` | 0 | 关闭：enable_thinking = false |
| Kimi `api.moonshot.cn` / `api.moonshot.ai` | 不指定 | 关闭：thinking.type = disabled |

检测若提示温度或推理参数被拒，按提示改选即可。升级前创建的配置保持「推理由模型决定」，与升级前的请求完全相同；要关掉推理，编辑配置改选后重新检测、启用。

Kimi 的填法：

| 项 | 填写 |
|---|---|
| 接口地址 | 国内站 `https://api.moonshot.cn/v1`；国际站 `https://api.moonshot.ai/v1`。两站的 Key 不通用。文档站已改名 platform.kimi.com，但接口地址没变 |
| 模型名称 | `kimi-k2.6`。`kimi-k3` 只能思考、关不掉推理，识别可能超过 60 秒的单次超时 |
| 采样温度 / 深度推理 | 填好地址后自动预选为「不指定」/「关闭：thinking.type = disabled」 |

Kimi 尚未用真实 Key 实测，以上依据 Kimi 官方文档，见 [ADR-0042](decisions/0042-explicit-sampling-settings-and-detection-diagnostics.md)。

真实模型正确率尚未完成正式评测。实测时应使用清晰、完整、无遮挡且关键字段可直接辨读的原始图片，并始终人工审核 Claim 后再确认 Fact。

## 日常操作

```bash
docker logs -f smart-bill-manager       # 查看日志
docker stop smart-bill-manager          # 停止
docker start smart-bill-manager         # 启动
docker restart smart-bill-manager       # 重启
```

停止和删除应用容器不会影响数据：数据库在 PostgreSQL 容器的卷里，对象、主密钥和连接配置在 `/var/lib/sbm` 卷里。不要使用 `docker volume rm` 或 `docker compose down --volumes` 删除这两个卷。

## 升级

换用新的镜像 tag 重建应用容器：

```bash
docker rm -f smart-bill-manager
docker run -d --name smart-bill-manager \
  --restart unless-stopped --init --stop-timeout 20 \
  -p 127.0.0.1:8080:8080 \
  -v sbm-data:/var/lib/sbm \
  ghcr.io/tuoro/smart-bill-manager:<新版本>
```

存在未执行的数据库迁移时应用会拒绝启动并给出待执行条数。先按[备份与恢复说明](backup-restore.md)创建并独立验证备份，再加 `-e SBM_ALLOW_MIGRATION=true` 重建；迁移完成后可去掉该变量。详见「参数说明」中的「升级」。

PostgreSQL 容器可以独立升级，但跨大版本需要 `pg_upgrade` 或 dump/restore，不能直接把新版本指向旧数据目录。


## 原件目录迁移

### 谁受影响

v0.7.0 及更早版本的镜像在 `/var/lib/sbm/objects` 上声明了匿名卷。如果这些部署同时按 README 只挂载 `sbm-data:/var/lib/sbm`，Docker 会在具名数据卷之上再叠一个匿名卷，上传的原件实际存在匿名卷里。升级到不再声明该卷的版本后，新容器看到的 `objects/` 是空的；启动守卫会以 `objects_directory_mismatch` 拒绝启动。

如果旧部署只挂了 `sbm_objects:/var/lib/sbm/objects`（v0.3.x 的单独对象卷布局），不在此列：新版本仍接受这种布局，见文末。迁移前先按[备份与恢复说明](backup-restore.md)创建并独立验证认证备份；迁移操作不替代备份。

### 自查

默认容器名是 `smart-bill-manager`（README 的 `docker run` 和 Compose 都设置了 `container_name: smart-bill-manager`）。查看挂载点：

```sh
docker inspect --format '{{range .Mounts}}{{println .Name "->" .Destination}}{{end}}' smart-bill-manager
```

如果 `/var/lib/sbm/objects` 对应的 `Name` 是一串 64 位十六进制哈希（而不是 `sbm-data`），这是 Docker 创建的匿名卷，需要迁移。输出为空表示没有单独挂 `objects`，通常不需要迁移。

### 迁移前停止应用

```sh
APP_CONTAINER=smart-bill-manager
OLD_IMAGE='ghcr.io/tuoro/smart-bill-manager:v0.7.0'
DATA_VOLUME=sbm-data
docker stop "$APP_CONTAINER"
```

不要先执行 `docker rm`、`docker compose down -v` 或删除任何卷；旧容器和旧匿名卷就是迁移源，确认新容器数据无误之前必须保留。

### docker run 部署

用旧镜像、旧容器的 `--volumes-from` 和同一个 `sbm-data` 卷做一次复制：

```sh
docker run --rm \
  --volumes-from "$APP_CONTAINER" \
  -v "$DATA_VOLUME":/migrate \
  --user 0 --entrypoint sh "$OLD_IMAGE" \
  -c 'mkdir -p /migrate/objects && cp -a /var/lib/sbm/objects/. /migrate/objects/'
```

核对两边的文件数：

```sh
docker run --rm \
  --volumes-from "$APP_CONTAINER" \
  -v "$DATA_VOLUME":/migrate \
  --user 0 --entrypoint sh "$OLD_IMAGE" -c '
    old=$(find /var/lib/sbm/objects -type f | wc -l)
    new=$(find /migrate/objects -type f | wc -l)
    printf "old=%s new=%s\n" "$old" "$new"
    test "$old" = "$new"
  '
```

数字一致后删旧容器，用新镜像按 README 的 `docker run` 重建：

```sh
docker rm "$APP_CONTAINER"
NEW_IMAGE='ghcr.io/tuoro/smart-bill-manager:<新版本>'
docker run -d --name smart-bill-manager \
  --restart unless-stopped --init --stop-timeout 20 \
  -p 127.0.0.1:8080:8080 \
  -v sbm-data:/var/lib/sbm \
  "$NEW_IMAGE"
```

打开一张旧单据或执行一次备份，确认原件可读后，再删除旧匿名卷（见下）。

### Compose 部署

Compose 的具名数据卷默认是 `smart-bill-manager_sbm-data`（项目名 `smart-bill-manager` + 卷名 `sbm-data`）。先停应用：

```sh
docker compose stop smart-bill-manager
OLD_IMAGE='ghcr.io/tuoro/smart-bill-manager:v0.7.0'
COMPOSE_DATA_VOLUME=smart-bill-manager_sbm-data
docker run --rm \
  --volumes-from smart-bill-manager \
  -v "$COMPOSE_DATA_VOLUME":/migrate \
  --user 0 --entrypoint sh "$OLD_IMAGE" \
  -c 'mkdir -p /migrate/objects && cp -a /var/lib/sbm/objects/. /migrate/objects/'
```

核对两边的文件数：

```sh
docker run --rm \
  --volumes-from smart-bill-manager \
  -v "$COMPOSE_DATA_VOLUME":/migrate \
  --user 0 --entrypoint sh "$OLD_IMAGE" -c '
    old=$(find /var/lib/sbm/objects -type f | wc -l)
    new=$(find /migrate/objects -type f | wc -l)
    printf "old=%s new=%s\n" "$old" "$new"
    test "$old" = "$new"
  '
```

数字一致后，把 Compose 文件里应用服务的 `image` 改成新版本，只重建应用服务：

```sh
docker compose up -d smart-bill-manager
```

**必须先迁移、再换镜像。**新镜像不再声明 `objects` 卷，Compose 重建容器时不会把旧匿名卷挂到新容器上；如果先换了镜像，新容器只看得到 `sbm-data`，启动守卫会以 `objects_directory_mismatch` 拒绝启动，这时按下面「新版本已经拒绝启动」一节恢复。只写应用服务名，数据库容器不用重建。确认新容器能打开旧单据或完成备份后，再删除旧卷。

### 确认后删除旧匿名卷

从之前的 `docker inspect` 输出或 `docker volume ls -f dangling=true` 找到那串 64 位十六进制名称；确认新容器已能打开旧单据或完成备份后：

```sh
ANON_VOLUME='<匿名卷名>'
docker volume rm "$ANON_VOLUME"
```

旧卷未挂载在新容器上时才能删除。若已经不存在，命令报 not found 可以忽略。

### 新版本已经拒绝启动（objects_directory_mismatch）

如果已经升级，日志出现：

```text
objects_directory_mismatch: 抽样检查了 N 个最近的原件引用，但在 /var/lib/sbm/objects 中一个都找不到。最常见的原因是升级时旧镜像留下的匿名卷没有挂上；请按 docs/deployment.md 的「原件目录迁移」恢复后再启动。
```

说明数据库有原件引用、当前 `objects/` 是空的。`restart` 策略会让应用反复重启并重复打出这条错误，先停掉应用（`docker stop smart-bill-manager`，Compose 用 `docker compose stop smart-bill-manager`），再用 dangling 卷找旧原件：

```sh
docker volume ls -f dangling=true
```

可能不止一个 dangling 卷。逐个挂进临时容器数文件，并用 `docker volume inspect -f '{{.CreatedAt}}' <卷名>` 看创建时间：要找的是有文件、创建于原部署时间的那一个。

```sh
ANON_VOLUME='<64位十六进制卷名>'
OLD_IMAGE='ghcr.io/tuoro/smart-bill-manager:v0.7.0'
docker run --rm -v "$ANON_VOLUME":/from --user 0 --entrypoint sh "$OLD_IMAGE" -c 'find /from -type f | wc -l'
```

有非零文件数后，复制到 `sbm-data` 的 `objects/`：

```sh
docker run --rm \
  -v "$ANON_VOLUME":/from \
  -v sbm-data:/to \
  --user 0 --entrypoint sh "$OLD_IMAGE" \
  -c 'mkdir -p /to/objects && cp -a /from/. /to/objects/'
```

Compose 用户把 `sbm-data:/to` 换成 `smart-bill-manager_sbm-data:/to`。核对两边的文件数：

```sh
docker run --rm \
  -v "$ANON_VOLUME":/from \
  -v sbm-data:/to \
  --user 0 --entrypoint sh "$OLD_IMAGE" -c '
    old=$(find /from -type f | wc -l)
    new=$(find /to/objects -type f | wc -l)
    printf "old=%s new=%s\n" "$old" "$new"
    test "$old" = "$new"
  '
```

数字一致后再启动应用（`docker start smart-bill-manager`，Compose 用 `docker compose up -d smart-bill-manager`）。确认能打开旧单据或完成备份后，按上一节删除旧匿名卷。

### v0.3.x 的单独 objects 卷

只挂 `sbm_objects:/var/lib/sbm/objects` 的旧布局仍被接受，不需要迁移：入口脚本允许 `/var/lib/sbm/objects` 作为挂载点，启动守卫也接受这种目录。若想改成单卷（卷名以 `docker volume ls` 为准；Compose 可能带项目前缀）：

```sh
OLD_IMAGE='ghcr.io/tuoro/smart-bill-manager:v0.7.0'
docker run --rm \
  -v sbm_objects:/from \
  -v sbm-data:/to \
  --user 0 --entrypoint sh "$OLD_IMAGE" \
  -c 'mkdir -p /to/objects && cp -a /from/. /to/objects/'
```

核对计数后，把运行命令或 Compose 改成挂载 `sbm-data:/var/lib/sbm`，再启动；确认无误前不要删除 `sbm_objects`。

### 错误码与提示

- `data_directory_not_persistent`：`/var/lib/sbm` 和 `/var/lib/sbm/objects` 都不是挂载点。入口脚本同时输出：

```text
entrypoint: data_directory_not_persistent
entrypoint: mount a persistent volume at /var/lib/sbm (recommended: -v sbm-data:/var/lib/sbm) or at /var/lib/sbm/objects for the legacy objects-only layout; otherwise uploaded objects will be lost when the container is replaced
```

- `objects_directory_mismatch`：数据库抽样中的原件在当前 objects 目录一个都找不到；完整文本见上一节，按本节迁移。
- `objects_directory_unavailable`：检查抽样原件时目录不可读或键无法检查。完整文本形状为：

```text
objects_directory_unavailable: 无法检查抽样原件是否存在于 <objects 路径>；请检查目录权限后重试
```

- 同时挂载 `/var/lib/sbm` 和 `/var/lib/sbm/objects` 时，入口脚本向 stderr 打一行提示：

```text
entrypoint: warning: /var/lib/sbm and /var/lib/sbm/objects are both mount points; uploaded objects are stored in the separate volume at /var/lib/sbm/objects, not in the /var/lib/sbm volume; if you use a separate objects volume on purpose (for example an existing sbm_objects volume), you can ignore this warning; otherwise see docs/deployment.md, section "原件目录迁移"
```

## 备份与恢复

- 升级或维护前先停止写入，并按 [备份与恢复说明](backup-restore.md) 创建和独立验证认证备份；
- 数据库、对象文件、主密钥和认证备份必须分别托管。把卷或数据目录整个复制不构成可恢复的备份；
- 当前没有自动更新器。新版本必须先阅读 Release 说明、完成备份，再显式更换镜像 tag；
- 恢复只允许写入全新目标，不能覆盖现有数据库或对象目录。

更深入的容量、健康检查、入口错误分类和恢复边界见 [本地运维说明](local-operations.md)。

## 网络暴露边界

默认 `local` 模式只适用于回环 HTTP。不要把 `SBM_BIND_ADDRESS` 改为 `0.0.0.0` 后直接暴露到局域网或公网。域名、TLS、反向代理、Secure Cookie、远程 PostgreSQL、高可用和生产部署尚未完成正式门禁，需要独立方案与验收。
