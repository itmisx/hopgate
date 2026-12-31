# 部署

- [部署前须知](#部署前须知)
- [首次登录](#首次登录)
- [Docker](#docker)
- [Kubernetes](#kubernetes)
- [二进制文件](#二进制文件)
  - [systemd](#systemd)
- [启用 HTTPS](#启用-https)
- [反向代理](#反向代理)
- [数据与备份](#数据与备份)
- [命令行](#命令行)

## 部署前须知

- 所有集群使用相同的程序和部署方式，区别只在配置
- 初始账号为 `admin`，密码在首次启动时随机生成，见[首次登录](#首次登录)
- 互联的集群之间名称不能重复，建议使用相同的版本
- 同一份数据只能由一个实例使用，集群之间不能共用数据库。需要高可用时，在 Kubernetes 中使用[主备](#主备)

涉及的端口：

| 端口 | 用途 | 是否需要开放 |
| --- | --- | --- |
| 8080 | 控制台，以及通过控制台访问的内网网页 | 对使用者开放 |
| 7000 | 供其他集群连入 | 仅接受连入的集群需要，对其他集群开放 |

## 首次登录

首次启动时，程序为 `admin` 生成随机的初始密码，并在日志中显示一次：

```sh
docker compose logs hopgate | grep password=            # Docker
kubectl -n hopgate logs hopgate-0 | grep password=      # Kubernetes
sudo journalctl -u hopgate | grep password=             # systemd
```

直接运行二进制文件时，密码显示在程序的输出中。登录后请立即修改密码：日志可能被其他人查看或长期保存。

日志中找不到时，可随时生成新密码：

```sh
docker compose run --rm hopgate reset-password          # Docker
hopgate -c config.yaml reset-password                   # 二进制文件，使用 systemd 时见下文
kubectl -n hopgate exec hopgate-0 -- hopgate -c /etc/hopgate/config.yaml reset-password
```

使用原密码的登录会在数秒内终止，无需重启。

早期版本的初始密码为 `admin`。如仍未修改，升级后首次启动时会自动替换为随机密码，同样显示在日志中。

## Docker

推荐使用 Docker Compose，配置位于 [deploy/docker](../deploy/docker)，不修改即可在本机试用。两台机器互联的完整步骤见[入门](getting-started.md)。

```sh
cd deploy/docker
docker compose up -d      # 打开 http://localhost:8080
```

控制台默认只能从本机访问。供其他机器使用时，删除 `compose.yaml` 中的 `127.0.0.1:`，并按需修改 `config.yaml`，然后执行 `docker compose up -d --force-recreate`：

| 配置 | 说明 |
| --- | --- |
| `name` | 集群名称 |
| `http.public_url` | 在浏览器中访问控制台的地址，必须与实际地址一致 |
| `listen` | 不需要其他集群连入时，删除此段和 `compose.yaml` 中的 7000 端口 |

全部配置项见[配置示例](../config.example.yaml)。

- **镜像**：`ghcr.io/itmisx/hopgate`，支持 amd64 和 arm64。默认使用 `latest`，正式使用时请固定版本：`VERSION=1.2.3 docker compose up -d`
- **文件权限**：容器以 UID 10001 运行。在 Linux 上，须允许它读取配置文件和证书，例如 `sudo chown 10001 config.yaml certs/*`
- **访问宿主机**：目标地址填写 `host.docker.internal`。在 Linux 上直接使用 `docker run` 时，须添加参数 `--add-host host.docker.internal:host-gateway`。容器中的“本机终端”进入的是容器，要登录宿主机，请添加 SSH 服务

## Kubernetes

使用 [Helm Chart](../deploy/helm/hopgate) 部署，需要 Helm 3.8 或更高版本。全部参数见 [values.yaml](../deploy/helm/hopgate/values.yaml)。

### 仅主动连接其他集群

适用于内网中的 Kubernetes：

```sh
helm install hopgate oci://ghcr.io/itmisx/charts/hopgate \
  -n hopgate --create-namespace --set name=office
kubectl -n hopgate port-forward svc/hopgate 8080:80   # 打开 http://localhost:8080
```

### 接受其他集群连入

控制台通过 Ingress 提供，其他集群通过单独的 LoadBalancer 连入：

```sh
kubectl create namespace hopgate

# 控制台的证书，使用 cert-manager 时由它生成
kubectl -n hopgate create secret tls hopgate-tls --cert=fullchain.pem --key=privkey.pem

helm install hopgate oci://ghcr.io/itmisx/charts/hopgate -n hopgate \
  --set name=cloud \
  --set publicUrl=https://tunnel.example.com \
  --set ingress.enabled=true \
  --set ingress.tlsSecretName=hopgate-tls \
  --set 'ingress.trustedProxies={10.42.0.0/16}' \
  --set link.enabled=true

kubectl -n hopgate get svc hopgate-link   # 其他集群连入的地址，端口 7000
```

- `ingress.trustedProxies` 填写 Ingress 控制器所在的 Pod 网段，用于识别用户的真实地址
- 其他集群加入时，填写 `hopgate-link` 的 IP 或解析到它的域名，而不是控制台的地址
- 上传大文件和保持长连接需要调整 Ingress 控制器，见下一节

### Ingress 控制器

Chart 使用标准的 Ingress 资源，不限定控制器，用 `ingress.className` 指定。控制器须满足以下要求，否则可能出现终端无法打开、大文件上传失败或连接中断：

- 支持 WebSocket
- 不限制上传大小，且允许单次上传持续较长时间
- 空闲连接至少保留 1 分钟，内网网页使用长连接时建议 1 小时

**Traefik**（k3s 默认）：支持 WebSocket，不限制上传大小，但默认在 60 秒后中断仍在上传的请求。这是 Traefik 自身的设置，不能通过注解修改，须写在 Traefik 的 Helm 参数中：

```yaml
ports:
  websecure:
    transport:
      respondingTimeouts:
        readTimeout: 1h # 单次上传的最长时间，0s 为不限制
```

k3s 自带的 Traefik 须通过 `HelmChartConfig` 设置，把以上内容写入 `valuesContent`。该设置对经过此入口的全部网站生效。

**NGINX Ingress Controller**（F5 / NGINX 公司，`nginx/kubernetes-ingress`）：在 HopGate 的参数中添加注解：

```yaml
ingress:
  annotations:
    nginx.org/websocket-services: hopgate # 与 Helm 的 release 名称相同
    nginx.org/client-max-body-size: "0"
    nginx.org/proxy-buffering: "false"
    nginx.org/proxy-read-timeout: 1h
    nginx.org/proxy-send-timeout: 1h
```

上传的文件会先暂存在控制器的 Pod 中，请为其预留足够的磁盘空间。

**ingress-nginx**（Kubernetes 社区，`kubernetes/ingress-nginx`）：已于 2026 年 3 月停止维护，不再修复安全漏洞，不建议新部署使用。现有环境可添加以下注解：

```yaml
ingress:
  annotations:
    nginx.ingress.kubernetes.io/proxy-body-size: "0"
    nginx.ingress.kubernetes.io/proxy-request-buffering: "off"
    nginx.ingress.kubernetes.io/proxy-read-timeout: "3600"
    nginx.ingress.kubernetes.io/proxy-send-timeout: "3600"
```

### 常用操作

- **管理所在的 Kubernetes 集群**：设置 `clusterAccess.enabled=true`，再添加一个不填 kubeconfig 的 K8s 服务。默认只读，可用 `clusterAccess.clusterRole` 调整
- **其他配置项**：写在 `config` 中，格式与配置文件相同
- **升级**：`helm upgrade --reuse-values`
- **卸载**：`helm uninstall` 会保留数据卷，不再需要时请手动删除
- **不使用 Helm**：可用 `helm template` 生成 YAML

### 主备

默认为单副本。需要在节点故障时自动切换，可使用两个副本：

```sh
helm upgrade --install hopgate oci://ghcr.io/itmisx/charts/hopgate -n hopgate --reuse-values \
  --set replicas=2 \
  --set database=postgres://hopgate:<密码>@<地址>:5432/hopgate \
  --set persistence.accessMode=ReadWriteMany \
  --set persistence.storageClass=<支持 ReadWriteMany 的存储类>
```

**数据库**：须使用 MySQL 或 PostgreSQL，见[使用 MySQL 或 PostgreSQL](#使用-mysql-或-postgresql)。内置数据库的文件在多个节点共用的存储上可能损坏，因此不能用于主备。

**存储要求**：录像、操作日志和数据库的密钥仍保存在数据卷中，由两个 Pod 共用。存储须支持多节点同时挂载（ReadWriteMany），如 CephFS 或 NFS。访问模式创建后不能修改，以后可能启用主备时，建议首次安装就使用 `ReadWriteMany`。

**工作方式**：同一时间只有一个 Pod 工作，由 Kubernetes 的 Lease 选出，Service 只指向它。所需的权限由 Chart 自动创建。

**切换时间**：

| 场景 | 中断时间 |
| --- | --- |
| 正常重启、升级 | 备用 Pod 立即接管 |
| Pod 或节点突然故障 | 约 15–20 秒 |
| 首次从单副本改为主备 | 约 15–20 秒 |

切换后，其他集群会自动重连，通常再需几秒到 30 秒。

**切换的影响**：用户不需要重新登录，但已打开的终端和数据库会话会中断，未提交的事务会回滚，未使用的加入令牌会失效。

与 Kubernetes API 断开超过 10 秒时，工作中的 Pod 会主动退出，避免两个 Pod 同时写入数据。数据库、存储、Ingress 和负载均衡自身也需要高可用，否则仍是单点。

## 二进制文件

从 [Releases](https://github.com/itmisx/hopgate/releases) 下载对应系统的压缩包，支持 Linux 和 macOS 的 amd64 与 arm64 架构，可用 `checksums.txt` 校验完整性：

```sh
tar -xzf hopgate_1.2.3_linux_amd64.tar.gz
cd hopgate_1.2.3_linux_amd64
cp config.example.yaml config.yaml
./hopgate -c config.yaml         # 打开 http://localhost:8080
```

也可以从源码构建，执行 `make build` 生成 `bin/hopgate`，环境要求见[开发文档](development.md#环境要求)。

请使用普通用户运行：“本机终端”的权限等同于运行本程序的用户。

### systemd

在 Linux 服务器上长期运行时，建议由 systemd 管理，以便开机自动启动和异常退出后自动重启。需要 systemd 235 或更高版本，服务文件 [hopgate.service](../deploy/systemd/hopgate.service) 已包含在 Linux 压缩包中。

**1. 安装**

在解压后的目录中执行：

```sh
sudo useradd --system --user-group --home-dir /var/lib/hopgate --no-create-home --shell /usr/sbin/nologin hopgate
sudo install -m 0755 hopgate /usr/local/bin/hopgate
sudo install -d -m 0750 -o root -g hopgate /etc/hopgate
sudo install -m 0640 -o root -g hopgate config.example.yaml /etc/hopgate/config.yaml
sudo sed -i 's|^data_dir:.*|data_dir: /var/lib/hopgate|' /etc/hopgate/config.yaml
sudo install -m 0644 hopgate.service /etc/systemd/system/hopgate.service
```

**2. 修改配置**

编辑 `/etc/hopgate/config.yaml`，设置集群名称 `name` 和控制台地址 `public_url`。`data_dir` 须保持为 `/var/lib/hopgate`。证书、私钥等文件须允许 `hopgate` 用户读取。

**3. 启动并查看初始密码**

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now hopgate
sudo journalctl -u hopgate | grep password=
```

修改配置后，执行 `sudo systemctl restart hopgate` 生效。

**执行命令**：本文中的 `hopgate -c config.yaml` 须替换为以下形式，以 `hopgate` 用户执行。请勿使用 root，否则数据目录中可能产生服务无法读写的文件。导出和导入时，使用标准输出和标准输入：

```sh
sudo -u hopgate /usr/local/bin/hopgate -c /etc/hopgate/config.yaml reset-password
sudo -u hopgate /usr/local/bin/hopgate -c /etc/hopgate/config.yaml export - > backup.json
sudo -u hopgate /usr/local/bin/hopgate -c /etc/hopgate/config.yaml import - < backup.json
```

**调整服务设置**：执行 `sudo systemctl edit hopgate`，保存后重启服务。例如直接监听 443 端口时，添加：

```ini
[Service]
AmbientCapabilities=CAP_NET_BIND_SERVICE
```

不使用“本机终端”时，建议启用服务文件末尾列出的安全加固选项。

**升级**：先[备份](#备份与恢复)，再在新版本解压后的目录中执行：

```sh
sudo install -m 0755 hopgate /usr/local/bin/hopgate
sudo install -m 0644 hopgate.service /etc/systemd/system/hopgate.service
sudo systemctl daemon-reload
sudo systemctl restart hopgate
```

**卸载**：

```sh
sudo systemctl disable --now hopgate
sudo rm /etc/systemd/system/hopgate.service /usr/local/bin/hopgate
sudo systemctl daemon-reload
```

配置和数据分别保留在 `/etc/hopgate` 和 `/var/lib/hopgate`，确认不再需要后，可手动删除这两个目录和 `hopgate` 用户。

## 启用 HTTPS

控制台对公网开放时务必启用。部分安全机制[只在 HTTPS 下有效](security.md#控制台与内网网页的隔离)。

以 Docker 为例：

1. 把证书和私钥放到 `deploy/docker/certs/tls.crt` 和 `deploy/docker/certs/tls.key`
2. 修改 `config.yaml`：

   ```yaml
   http:
     address: ":8080"
     public_url: https://tunnel.example.com
     tls_cert: /etc/hopgate/certs/tls.crt
     tls_key: /etc/hopgate/certs/tls.key
   ```

3. 把 `compose.yaml` 中的 `"127.0.0.1:8080:8080"` 改为 `"443:8080"`
4. 执行 `docker compose up -d --force-recreate`

证书文件更新后自动生效，不需要重启。也可以由[反向代理](#反向代理)提供 HTTPS。

集群之间的通信始终加密，证书自动生成，不需要配置，见[通信加密](clusters.md#通信加密)。

## 反向代理

由反向代理提供 HTTPS 时，`public_url` 填写用户实际访问的 `https://` 地址，不设置 `tls_cert` 和 `tls_key`，并声明代理的地址：

```yaml
http:
  address: "127.0.0.1:8080"
  public_url: https://tunnel.example.com
  trusted_proxies: ["127.0.0.1"] # 代理的地址或网段
```

nginx 配置示例：

```nginx
map $http_upgrade $connection_upgrade {
    default upgrade;
    ""      close;
}

server {
    listen 443 ssl;
    server_name tunnel.example.com;
    ssl_certificate     /etc/nginx/certs/fullchain.pem;
    ssl_certificate_key /etc/nginx/certs/privkey.pem;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $http_host;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $connection_upgrade;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;

        client_max_body_size 0;       # 不限制上传大小
        proxy_request_buffering off;
        proxy_buffering off;
        proxy_read_timeout 1h;
    }
}
```

- **必须保留原始的 `Host`**（包括端口），否则控制台无法打开
- 不设置 `trusted_proxies` 时，录像和日志中的来源地址都是代理的地址，所有用户也会共用登录限流的额度
- `trusted_proxies` 只填写自己的代理：其中的地址可以任意声明来源地址
- 供其他集群连入的端口须按 TCP 透传，不能由代理终止 TLS

## 数据与备份

数据分为两部分：

| 内容 | 保存位置 |
| --- | --- |
| 用户、角色、服务、集群连接、单点登录设置、集群证书、已信任的主机指纹、登录状态 | 数据库，默认为数据目录中的 `hopgate.db`（内置的 SQLite） |
| 会话录像 | 数据目录中的 `recordings/` |
| 操作日志 | 数据目录中的 `audit/`。其中的 `index.db` 是查询索引，会自动重建，不需要备份 |

数据目录由 `data_dir` 指定，容器中为 `/var/lib/hopgate`。**该目录必须持久化，其中包含凭据，请妥善保管。**

录像默认最多占用 10 GB，请为数据目录预留更多空间，见[保留策略](audit.md#保留策略)。

### 备份与恢复

`admin` 用户可在控制台的“备份与恢复”页面导出，须再次验证身份。也可使用 `export` 命令，两者的文件相同，都不需要停止服务：

```sh
hopgate -c config.yaml export backup.json                                    # 二进制文件
docker compose run --rm -T hopgate export - > backup.json                    # Docker
kubectl -n hopgate exec hopgate-0 -- \
  hopgate -c /etc/hopgate/config.yaml export - > backup.json                 # Kubernetes
```

**导出的文件未加密，包含全部凭据，请妥善保管。** 文件中不含登录状态、录像和操作日志，后两者需要时请直接复制对应的目录。

恢复时，用文件中的内容**替换**数据库中的全部内容。`admin` 用户可在“备份与恢复”页面选择文件恢复，须再次验证身份，完成后服务自动重启。迁移到新机器时，先用初始密码登录新机器的控制台，再恢复即可。

无法登录控制台时，可使用 `import` 命令，完成后须手动重启服务：

```sh
hopgate -c config.yaml import backup.json                                    # 二进制文件，然后重启

docker compose run --rm -T hopgate import - < backup.json                    # Docker
docker compose restart

kubectl -n hopgate exec -i hopgate-0 -- \
  hopgate -c /etc/hopgate/config.yaml import - < backup.json                 # Kubernetes
kubectl -n hopgate rollout restart statefulset hopgate
```

- 替换前的内容自动保存到数据目录中的 `before-import-<时间>.json`，确认无误后请删除
- 恢复后所有会话中断，用户须使用备份中的账号重新登录
- 替换前会先检查文件，无效或已损坏的文件不会造成任何更改

**迁移到其他机器**：在新机器上使用相同的配置文件，启动后恢复数据。`name` 须保持一致，否则其他集群无法识别；地址变更时，须在已连入的集群中修改连接地址。新旧两边不要同时运行。

### 使用 MySQL 或 PostgreSQL

默认的内置数据库适用于大多数情况。需要[主备](#主备)，或希望由现有的数据库统一备份时，可在配置文件中指定：

```yaml
database: postgres://hopgate:password@db.internal:5432/hopgate
# 或
database: mysql://hopgate:password@db.internal:3306/hopgate
```

- 须预先创建空的数据库和账号，数据表自动创建。支持 PostgreSQL 与 MySQL 8.0 或更高版本
- 每个集群使用各自的数据库
- 密码中的特殊字符须按 URL 编码，如 `@` 写作 `%40`
- 服务器支持 TLS 时自动加密，但不校验证书。需要校验时，在地址后添加 `?sslmode=verify-full`（PostgreSQL）或 `?tls=true`（MySQL）
- 内容加密后写入数据库，密钥为数据目录中的 `secret.key`。**密钥丢失后数据无法读取**，请同时备份该文件，或使用 `export` 命令备份
- 数据库中断期间，已登录的用户可继续使用服务，但无法登录或修改设置，恢复后自动继续
- 不要通过 HopGate 自身的服务连接该数据库：HopGate 启动时必须能直接访问它

**从内置数据库切换**：填写 `database` 后重启，数据自动迁移，原文件更名为 `hopgate.db.migrated-<时间>`。需要切换回来，或在 MySQL 与 PostgreSQL 之间切换时，先导出，修改配置后再导入。

### 从早期版本升级

早期版本把数据保存在 `users.json`、`cluster.json` 等文件中。升级后首次启动时自动迁移到数据库，原文件更名为 `*.migrated-<时间>`。这些文件包含凭据，确认运行正常后请删除。

## 命令行

```sh
hopgate -c config.yaml                            # 启动
hopgate -c config.yaml reset-password             # 为 admin 生成新的随机密码，并关闭其两步验证
hopgate -c config.yaml reset-host-key <服务名称>   # 清除已信任的 SSH 主机指纹，用于未启用控制台的集群，之后须重启
hopgate -c config.yaml reset-certificate          # 更换集群之间通信使用的证书，之后须重启，已加入的集群须重新加入
hopgate -c config.yaml token <集群名称>            # 查看该集群连入时使用的令牌，见“连接集群”
hopgate -c config.yaml export <文件>              # 导出数据，- 表示标准输出，见“备份与恢复”
hopgate -c config.yaml import <文件>              # 导入数据，- 表示标准输入，之后须重启
hopgate -version                                  # 查看版本
```

在 Docker 和 Kubernetes 中执行：

```sh
docker compose run --rm hopgate reset-password
kubectl -n hopgate exec hopgate-0 -- hopgate -c /etc/hopgate/config.yaml reset-password
```
