# 入门：从公网访问内网

本文用两台机器完成一次完整的配置：登录公网的控制台，打开内网的网页。

- **公网服务器**：本文以 `203.0.113.10` 为例，命名为 `cloud`，须对外开放 8080 和 7000 端口
- **内网机器**：能够访问公网服务器即可，命名为 `office`，不需要对公网开放端口

两台机器均需安装 Docker。每个运行中的 HopGate 称为一个**集群**，它们使用相同的程序，区别只在配置。

## 1. 启动

在两台机器上分别获取部署文件：

```sh
git clone https://github.com/itmisx/hopgate.git
cd hopgate/deploy/docker
```

修改 `config.yaml` 中的两项，名称不能重复：

```yaml
name: cloud                                # 内网机器填写 office
http:
  public_url: http://203.0.113.10:8080     # 访问该机器控制台的地址，内网机器填写其内网地址
```

删除 `compose.yaml` 中的 `127.0.0.1:`，允许从其他机器访问控制台，然后启动，并从日志中查看初始密码：

```sh
docker compose up -d
docker compose logs hopgate | grep password=
```

打开上面填写的地址，使用 `admin` 和初始密码登录。

> [!IMPORTANT]
> HTTP 不加密，仅用于试用。正式使用前，请为公网服务器[启用 HTTPS](deployment.md#启用-https)。

## 2. 连接

1. 在 `cloud` 的“集群”页面点击“生成加入令牌”
2. 在 `office` 的“集群”页面点击“加入其他集群”，填写 `203.0.113.10:7000` 和令牌

连接是**单向**的：`cloud` 的用户可以访问 `office` 的服务，反过来不行。加入后，`cloud` 可以访问 `office` 的服务，因此请只加入信任的集群。

## 3. 添加服务

在 `office` 的“服务”页面点击“添加服务”，选择类型并填写内网地址，例如 `http://192.168.1.10:8080`。

保存后，该服务会立即出现在 `cloud` 的“服务”页面，点击“访问”即可打开。

## 接下来

- [启用 HTTPS](deployment.md#启用-https)
- [添加用户并分配角色](users.md)，或接入[单点登录](users.md#单点登录)
- 添加[终端](services.md#终端)、[数据库](services.md#数据库)和 [Kubernetes](services.md#kubernetes) 服务
- 使用[配置文件](clusters.md#使用配置文件)管理没有控制台的内网集群
