# 部署与容器说明

项目交付不依赖 compose 文件、外部入口脚本或私有配置。Dockerfile 只有一个固定摘要的 Go 基础镜像阶段，最终镜像在 `/workspace` 保留完整源码、Go 工具链和 Bash，不使用 `scratch` 或运行时瘦身阶段。唯一可选配置为 `HTTP_ADDR`，样例见仓库根目录的 `config.example.env`。

唯一 `FROM` 固定使用 `golang@sha256:53eeac89074db483fdf0ab3be1df32bf6e47562263d2d0d6baa7f26acb4957dd`，对应 Go 1.26.5。`build_docker.sh` 要求该镜像和 BuildKit 缓存已经预热，并以断网模式分别验证 `linux/amd64` 与 `linux/arm64` 的源码哈希、Go 环境、测试、构建、应用自检和 Bash 启动。

镜像默认进入 Bash；可手工启动服务：

```sh
docker run --rm -p 8080:8080 --env-file config.example.env ticketwait:local-amd64 bash -c 'go run ./cmd/server'
```

正式部署应在外层提供持久化、身份认证、限流和 TLS。本项目的内存状态不会跨进程保存。
