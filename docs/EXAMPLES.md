# 调用示例

先创建一个含内场档位的演出：

```sh
curl -sS http://127.0.0.1:8080/v1/shows -H 'Content-Type: application/json' -d '{"id":"concert-1","name":"周末演唱会","starts_at":"2026-09-01T12:00:00Z","tiers":[{"name":"floor","capacity":2}]}'
```

申请一张票，库存足够时得到 `held`：

```sh
curl -sS http://127.0.0.1:8080/v1/orders -H 'Content-Type: application/json' -d '{"request_id":"reserve-001","show_id":"concert-1","tier":"floor","customer_id":"user-1","quantity":1,"ttl_seconds":120}'
```

使用返回的订单编号确认占座：

```sh
curl -sS http://127.0.0.1:8080/v1/orders/ord-00000001/confirm -H 'Content-Type: application/json' -d '{"request_id":"confirm-001"}'
```

查询订单当前状态：

```sh
curl -sS http://127.0.0.1:8080/v1/orders/ord-00000001
```

取消订单并归还库存：

```sh
curl -sS http://127.0.0.1:8080/v1/orders/ord-00000001/cancel -H 'Content-Type: application/json' -d '{"request_id":"cancel-001"}'
```
