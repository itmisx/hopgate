# 开发

## 环境要求

- Go 1.26 或更高版本
- Node.js 20.19 或更高版本
- Python 3，`make dev` 用它提供演示网页
- 修改 `proto/tunnel.proto` 时，还需要 `protoc` 及其 Go 插件

## 本地调试

```sh
make dev
```

在本机启动三个集群，用于调试集群互联。启动后会显示各控制台的地址，数据保存在 `.dev` 目录。

## 常用命令

```sh
make build    # 生成 bin/hopgate
make test     # 运行 Go 检查和测试
make dist     # 生成各平台的程序包，保存在 dist 目录
make image    # 构建本机架构的镜像
make proto    # 重新生成 gRPC 代码
```

## 目录结构

| 目录 | 内容 |
| --- | --- |
| `cmd/hopgate` | 程序入口 |
| `internal/cluster` | 集群互联和服务管理 |
| `internal/web` | 控制台接口、Web 代理、登录和审计 |
| `internal/terminal`、`internal/database`、`internal/kube` | 终端、数据库和 Kubernetes |
| `internal/store` | 数据的保存、迁移、导出和导入 |
| `internal/guard` | 终端命令的识别和拦截 |
| `frontend` | 控制台界面，使用 Vue 3 和 TypeScript |
| `deploy` | Docker Compose 配置、Helm Chart 和 systemd 服务文件 |

## 界面文案

界面支持中文和英文。文案以中文写在代码中，英文译文位于 `frontend/src/en.ts`。新增文案（包括后端返回的提示）须同时补充译文，否则构建不通过。

## 集群间协议

协议位于 `proto/tunnel.proto`，修改后执行 `make proto`。不同版本的集群会同时运行，因此：

- 已发布的字段编号和含义不可更改，删除的字段用 `reserved` 保留编号
- `OpenConn`、`ManageRequest` 和服务设置（`cluster.Form`）包含未知字段时，对方会拒绝。新增的字段只在用到时才填写，`Form` 中须加 `omitempty`
- 需要接受方配合的服务限制，在 `Service.requires` 中注明，不支持的集群不会开放该服务
- 发送新的控制消息前，先检查对方的 `Register.features`

## 发布

推送 `v` 开头的标签：

```sh
git tag v0.1.0
git push origin v0.1.0
```

GitHub Actions 会运行测试，然后依次发布镜像、Helm Chart 和 GitHub Release，版本号与标签一致。Release 包含各平台的程序包、校验值和自动生成的更新说明。`v1.2.3-rc1` 等版本标记为预发布，不更新 `latest`。在 Actions 页面手动运行 `release` 时只构建，不发布。

产品需求见 [requirements.md](requirements.md)。
