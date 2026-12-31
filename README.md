<div align="center">

<img src="docs/images/logo.svg" width="72" alt="">

# HopGate

**打开浏览器，安全访问内网资源**

网页、服务器、数据库、Kubernetes，一个入口统一访问。<br>
无需 VPN，内网无需开放端口，关键操作有据可查。

[![License](https://img.shields.io/badge/License-Apache_2.0-5b6fc7)](LICENSE)
![Go](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white)
![Vue](https://img.shields.io/badge/Vue-3-42b883?logo=vuedotjs&logoColor=white)
[![Docker](https://img.shields.io/badge/Docker-amd64_%7C_arm64-2496ED?logo=docker&logoColor=white)](#docker)
[![Helm](https://img.shields.io/badge/Kubernetes-Helm-326CE5?logo=kubernetes&logoColor=white)](#kubernetes)

[功能特性](#-功能特性) · [快速开始](#-快速开始) · [文档](#-文档) · [本地开发](#-本地开发) · [安全说明](docs/security.md)

<img src="docs/images/architecture.svg" alt="办公室和机房的 HopGate 主动连接云上的 HopGate，用户通过浏览器访问云上的 HopGate，即可使用各内网及云上的服务">

</div>

## ✨ 为什么选择 HopGate

- **打开浏览器即可使用**：无需安装客户端，也无需记住内网地址和服务器密码
- **内网不暴露**：由内网主动向外建立加密连接，无需公网 IP、端口映射或开放入站端口
- **只开放必要的访问**：按角色限定可用的服务和操作，而不是开放整个网络
- **操作可追溯**：会话自动录像，关键操作可检索、可回放
- **数据自主掌握**：完全自托管，单个程序即可运行，不依赖第三方服务

## 🎯 适用场景

| 场景 | 使用方式 |
| --- | --- |
| **远程办公** | 在外直接打开公司的 Wiki、GitLab、Grafana 等内部系统 |
| **多网络运维** | 办公室、机房、云上和客户现场的资源，集中在一个控制台中管理 |
| **外部协作** | 只向外包人员或供应商开放指定的服务，可随时停用账号，关键操作留有记录 |
| **日常排障** | 查日志、查数据、进容器，在同一个窗口的不同标签页中完成 |

## 🧩 功能特性

### 资源访问

- **Web 服务**：直接访问已有的内部系统，无需改造，可同时打开多个，支持 WebSocket、流式响应和大文件传输
- **终端**：在浏览器中登录 SSH 服务器和集群所在主机，自动核对服务器的主机指纹
- **文件管理**：在终端旁浏览、上传、下载和删除文件，支持拖放上传和整个目录打包下载
- **数据库**：浏览和查询 MySQL、PostgreSQL，支持执行计划、格式化和导出 CSV，拒绝执行没有 `WHERE` 条件的 `UPDATE` 和 `DELETE`
- **Kubernetes**：按分类查看和编辑各类资源，包括自定义资源；支持实时日志、容器终端、调整副本数和滚动重启
- **会话保持**：网络中断或刷新页面后，5 分钟内自动恢复终端、数据库和 Kubernetes 会话

### 互联与安全

- **集群互联**：通过加入令牌连接多个网络，连接使用 TLS 加密；经授权后，可在一个控制台中管理其他集群的服务
- **凭据保护**：服务器密码、私钥和 kubeconfig 只保存在服务所属的集群，不向使用者显示
- **身份认证**：支持本地账号、两步验证和标准 OIDC 单点登录，可将身份提供商的角色映射为本地角色
- **权限控制**：内置管理员、编辑和只读角色，支持自定义角色；可限定服务的使用者，并[分别控制查看、修改和删除](docs/users.md#权限)

### 审计

- **会话录像**：自动录制终端、数据库和 Kubernetes 会话，可从操作日志跳转到录像中的对应时刻
- **操作日志**：记录登录、访问、SQL、文件传输和配置变更，可按时间、用户和类型筛选

### 部署与使用

- **数据存储**：默认使用内置的 SQLite，也可使用 MySQL 或 PostgreSQL；支持在控制台中备份与恢复
- **高可用**：在 Kubernetes 中支持主备自动切换
- **界面**：支持中文和英文，提供深色和浅色主题

## 📸 界面预览

<table>
<tr>
<td width="50%" align="center"><img src="docs/images/terminal.webp" alt="Web 终端和文件面板"><br>终端与文件</td>
<td width="50%" align="center"><img src="docs/images/database.webp" alt="数据库查询"><br>数据库</td>
</tr>
<tr>
<td width="50%" align="center"><img src="docs/images/kubernetes.webp" alt="Kubernetes 资源管理"><br>Kubernetes</td>
<td width="50%" align="center"><img src="docs/images/replay.webp" alt="会话回放"><br>会话回放</td>
</tr>
</table>

## 🚀 快速开始

从以下三种方式中**任选一种**安装，完成后[登录控制台](#-登录控制台)：

- [Docker](#docker)：适合首次体验
- [Kubernetes](#kubernetes)：适合已有 Kubernetes 集群的环境
- [systemd](#systemd)：适合未安装 Docker 的 Linux 服务器

以上方式均在本机访问控制台，用于快速体验。用于正式环境时，请参阅[部署文档](docs/deployment.md)。

### Docker

```sh
docker run -d --name hopgate -p 127.0.0.1:8080:8080 \
  -v hopgate-data:/var/lib/hopgate ghcr.io/itmisx/hopgate
```

访问宿主机上的服务时，目标地址填写 `host.docker.internal`，Linux 环境[须添加启动参数](docs/deployment.md#docker)。长期运行建议使用 [Docker Compose](deploy/docker)。

### Kubernetes

需要 Helm 3.8 或更高版本，以及可用的默认存储类。`name` 为集群名称，在互联的集群中必须唯一。

```sh
helm install hopgate oci://ghcr.io/itmisx/charts/hopgate \
  -n hopgate --create-namespace --set name=office
kubectl -n hopgate rollout status statefulset/hopgate
```

安装完成后转发端口，访问控制台期间须保持该命令运行：

```sh
kubectl -n hopgate port-forward svc/hopgate 8080:80
```

通过域名访问、接受其他集群连入和主备部署，见 [Kubernetes 部署](docs/deployment.md#kubernetes)。

### systemd

需要 systemd 235 或更高版本。从 [Releases](https://github.com/itmisx/hopgate/releases) 下载对应架构的 Linux 压缩包，然后执行：

```sh
tar -xzf hopgate_*_linux_*.tar.gz
cd hopgate_*_linux_*/

sudo useradd --system --user-group --no-create-home \
  --home-dir /var/lib/hopgate --shell /usr/sbin/nologin hopgate
sudo install -m 0755 hopgate /usr/local/bin/hopgate
sudo install -d -m 0750 -o root -g hopgate /etc/hopgate
sudo install -m 0640 -o root -g hopgate config.example.yaml /etc/hopgate/config.yaml
sudo sed -i 's|^data_dir:.*|data_dir: /var/lib/hopgate|' /etc/hopgate/config.yaml
sudo install -m 0644 hopgate.service /etc/systemd/system/hopgate.service
sudo systemctl daemon-reload
sudo systemctl enable --now hopgate
```

从其他机器访问时，须将 `/etc/hopgate/config.yaml` 中的 `public_url` 改为实际访问地址，然后执行 `sudo systemctl restart hopgate`。升级、卸载和安全加固见 [systemd 部署](docs/deployment.md#systemd)。

## 🔑 登录控制台

初始密码在首次启动时随机生成，根据安装方式执行对应的命令查看：

```sh
docker logs hopgate 2>&1 | grep password=             # Docker
kubectl -n hopgate logs hopgate-0 | grep password=    # Kubernetes
sudo journalctl -u hopgate | grep password=           # systemd
```

打开 <http://localhost:8080>，使用账号 `admin` 和初始密码登录，然后在“服务”页面添加需要访问的网页、服务器或数据库。

> [!IMPORTANT]
> 初始密码会保留在日志中，登录后请立即修改。

## 🧭 后续步骤

- **[从公网访问内网](docs/getting-started.md)**：在两个网络中各运行一个 HopGate 并互联。仅在一个网络内使用时，运行一个即可
- **[正式部署](docs/deployment.md)**：配置域名、HTTPS、反向代理和备份

> [!IMPORTANT]
> 对公网开放前，请启用 HTTPS，并完成[部署检查清单](docs/security.md#部署检查清单)。

## 📚 文档

| 文档 | 内容 |
| --- | --- |
| [入门](docs/getting-started.md) | 连接两个网络，从公网访问内网 |
| [使用服务](docs/services.md) | Web、终端、文件、数据库和 Kubernetes |
| [连接集群](docs/clusters.md) | 集群互联和跨集群管理 |
| [用户与权限](docs/users.md) | 登录、单点登录、角色和权限 |
| [审计](docs/audit.md) | 会话录像、操作日志和保留策略 |
| [部署](docs/deployment.md) | Docker、Kubernetes、systemd、HTTPS、备份和命令行 |
| [安全说明](docs/security.md) | 安全设计和部署检查清单 |
| [配置示例](config.example.yaml) | 全部配置项及说明 |

## 💻 本地开发

**环境要求**：Go 1.26+、Node.js 20.19+、Python 3（用于演示网页）

```sh
git clone https://github.com/itmisx/hopgate.git
cd hopgate
make dev    # 构建并启动三个集群，按 Ctrl-C 停止
```

`make dev` 启动的集群用于调试集群互联，初始密码在启动完成后显示：

| 集群 | 控制台 | 说明 |
| --- | --- | --- |
| `cloud` | <http://localhost:17080> | 接受其他集群连入 |
| `office` | <http://localhost:17081> | 已连接到 `cloud`，包含示例服务 |
| `home` | <http://localhost:17082> | 未连接，用于测试通过令牌加入 |

<details>
<summary>常见问题</summary>

- **端口被占用**：指定其他起始端口，如 `PORT=27000 make dev`
- **修改代码后未生效**：重新执行 `make dev`
- **查看日志或清除数据**：数据和日志保存在 `.dev` 目录，停止后删除该目录即可重新开始

</details>

提交代码前请运行 `make test`。目录结构、界面文案和协议约定见[开发文档](docs/development.md)。

## 📄 许可证

Copyright 2026 itmisx

本项目采用 [Apache License 2.0](LICENSE) 许可证。
