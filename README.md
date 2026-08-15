# 演出票务候补服务

这是一个仅使用 Go 标准库的内存票务服务。它支持配置演出及座位档位、限时占座、库存不足时按进入顺序候补、占座过期或取消后的库存归还与递补、请求幂等去重，以及订单状态查询。服务重启后内存状态会清空，适合本地演示、行为验证和并发练习，不作为持久化生产系统。

## 本地运行

项目要求 `go.mod` 语言版本为 Go 1.21。容器内固定使用 Go 1.26.5，并设置 `GOTOOLCHAIN=local`。

```sh
go test ./... -count=1
go test -race ./... -count=1
go vet ./...
go build ./...
go run ./cmd/server
```

默认监听 `:8080`，可通过 `HTTP_ADDR` 修改。接口说明见 `docs/API.md`，调用示例见 `docs/EXAMPLES.md`，部署与容器说明见 `docs/DEPLOY.md`。

## Docker 双架构构建

Dockerfile 只有一个 `FROM`，逐字使用锁定摘要的 `golang:1.26.5-bookworm` 多架构基础镜像。它先复制 `go.mod` 和 `go.sum` 准备依赖层，再把完整源码复制到 `/workspace`；构建阶段从该目录复制一份源码到 `/tmp/source-check` 执行断网测试和构建，完成后删除临时副本。最终镜像继续保留 `/workspace` 源码、Go 工具链和 Bash，不使用 `scratch` 或其他运行时瘦身阶段。

```sh
./build_docker.sh ticketwait:local-amd64 linux/amd64
./build_docker.sh ticketwait:local-arm64 linux/arm64
```

脚本先确认固定基础镜像已经存在于本机，再以 `--network none` 构建。每个架构都会在无网络容器中核对 Go 版本、`GOOS/GOARCH`、`GOTOOLCHAIN=local`、`GOPROXY=off` 和 `GOSUMDB=off`，运行 `go test ./... -count=1`、`go build ./...` 与应用自检，比较宿主 Docker context 和容器 `/workspace` 的逐文件 SHA-256 清单，并确认默认 `CMD ["bash"]` 可启动。缓存齐全时无需访问网络；缺少基础镜像或构建缓存时脚本直接报告缺项并退出，不会联网拉取。生成的本地镜像为 `ticketwait:local-amd64` 和 `ticketwait:local-arm64`。

## 公开行为摘要

- 同一档位有可用库存且前面没有候补时，请求获得限时占座；否则进入候补。
- 候补严格按进入顺序递补。如果队首数量大于当前库存，不会跳过队首处理后续小订单。
- 占座到期后变为 `expired`，库存自动归还并触发递补。
- `held` 或 `confirmed` 订单取消后变为 `cancelled`，库存归还并触发递补。
- 预约、确认和取消请求都要求 `request_id`。相同键和相同输入重复调用不会重复修改库存；相同键用于不同输入时返回冲突。
- 场次 ID 必须是一个可公开寻址的 URL 单路径段：允许 Unicode 以及经 URL 转义后的 `%`、`?`、`#`，拒绝空白、`.`、`..`、斜杠、反斜杠和控制字符；每个创建成功的 ID 都能通过查询和预约接口原样使用。
- 幂等指纹使用固定结构 JSON 的 SHA-256，不依赖字符串分隔符；任何预约字段、订单或操作发生变化时，即使字段含 NUL 等字符，也不会误判为同一请求。
- 省略 `ttl_seconds` 使用默认占座时长；显式值必须是安全范围内的正整数秒，无效 TTL 在任何订单、库存或候补变化前被拒绝。
- 所有库存、订单和候补变化在同一互斥区内完成，并发请求不会超卖。
