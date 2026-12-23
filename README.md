# net-tools-mcp

通过 MCP（stdio 或 Streamable HTTP）提供网络查询工具：

- `ping`：执行系统 `ping`，解析主机名对应的 IP，并返回是否可达和往返时延。
- `ip_me`：以 `curl https://ip.me` 的方式获取本机出口公网 IP，再读取 [ip.me](https://ip.me/) 页面上的国家、城市、组织、ISP 和 ASN。传入 `ip` 时查询指定地址的归属。
- `ping_pe`、`tcp_pe`、`dig_pe`、`mtr_pe`、`bgp_pe`：调用 [ping.pe](https://ping.pe/) 做多地点 Ping、TCP 端口连通性检测、DNS 解析一致性查询、MTR 路由追踪和实时 BGP 路由查询。

请从 GitHub Release 下载对应系统的二进制，不要在本机执行 `go build`。

## 工具

### ping

| 参数 | 说明 |
| --- | --- |
| `host` | 主机名或 IP |
| `count` | 探测包数量，1–4，默认 1 |
| `timeout_sec` | 单包等待秒数，1–5，默认 2 |

主机名不可达时，只要 `ping` 输出里已经解析出地址，仍返回该 IP，并把 `reachable` 设为 false。

### ip_me

| 参数 | 说明 |
| --- | --- |
| `ip` | 可选。留空查询本机出口；填写则查询该公网地址 |

先查 ip.me。失败、被限流或没有归属时，同时查询 api.ip.sb、ipinfo.io、ipwho.is、ifconfig.co、ident.me、ip-api.com，按这个优先级返回第一个带国家、城市、组织、ISP 或 ASN 的结果。整次查询最长约 10 秒，超时也返回已拿到的 IP 或明确的失败说明。ident.me 只用于查询本机出口。

### ping_pe

| 参数 | 说明 |
| --- | --- |
| `host` | 要测试的主机名或 IP |
| `ipv6` | 可选，是否强制使用 IPv6，默认 false |
| `filter` | 可选，按节点 ID、地区或运营商关键词过滤，多个关键词逗号分隔、任一匹配，如 `CN,HK,Tencent` |
| `limit` | 可选，节点明细上限 1–200，默认 30 |
| `wait_sec` | 可选，等待结果的最长秒数 5–40，默认 15 |

从 ping.pe 全球节点同时 Ping 目标，返回整体可达性、按地区汇总（节点数、可达数、平均/最小/最大时延）和节点明细（丢包率、平均/最好/最差时延、抖动）。

### tcp_pe

| 参数 | 说明 |
| --- | --- |
| `host` | 目标主机名或 IP |
| `port` | 可选，目标端口 1–65535，默认 80 |
| `ipv6` | 可选，是否强制使用 IPv6，默认 false |
| `filter` | 可选，节点过滤关键词 |
| `limit` | 可选，节点明细上限 1–200，默认 50 |
| `wait_sec` | 可选，等待结果的最长秒数 5–40，默认 15 |

检测全球节点到目标端口的 TCP 连通性，返回成功/失败节点数和建连时延。

### dig_pe

| 参数 | 说明 |
| --- | --- |
| `host` | 要解析的域名或地址 |
| `record_type` | 可选，A、AAAA、CNAME、TXT、MX、NS、PTR、CAA、SOA，默认 A |
| `nameserver` | 可选，IPv4 DNS 服务器，默认 8.8.8.8 |
| `filter` | 可选，节点过滤关键词 |
| `limit` | 可选，不同解析结果上限 1–100，默认 20 |
| `wait_sec` | 可选，等待结果的最长秒数 5–40，默认 12 |

从全球节点查询 DNS，并把相同解析结果分组统计，便于发现各地解析差异。

### mtr_pe

| 参数 | 说明 |
| --- | --- |
| `host` | 目标主机名或 IP |
| `ipv6` | 可选，是否强制使用 IPv6，默认 false |
| `filter` | 可选，节点过滤关键词，建议指定地区如 `CN,HK` |
| `limit` | 可选，返回报告的节点数上限 1–20，默认 5 |
| `wait_sec` | 可选，等待 MTR 结果的最长秒数 5–45，默认 30 |

MTR 较慢，只返回最先完成且匹配 `filter` 的节点报告文本。

### bgp_pe

| 参数 | 说明 |
| --- | --- |
| `host` | 要查询的 IP、CIDR 网段（如 `8.8.8.0/24`）或域名 |
| `source` | 可选，`all`（默认，ping.pe 路由器加 RIPE RIS）、`pingpe`、`ripe` |
| `filter` | 可选，按路由节点 ID、地区或运营商关键词过滤，如 `US,Hurricane,NTT` |
| `limit` | 可选，路由明细上限 1–200，默认 30 |
| `wait_sec` | 可选，等待结果的最长秒数 5–40，默认 15 |

实时查询各路由节点看到的 BGP 路由：通告前缀、起源 AS、AS Path、Communities，并按“前缀 + 起源 AS”汇总节点数。失败或未返回路由的节点会附带原因（如 `Network not found`）。

## 在 Cursor 里启用

从 [Releases](https://github.com/Songxwn/net-tools-mcp/releases) 下载 Windows 可执行文件后，写入 MCP 配置：

```json
{
  "mcpServers": {
    "net-tools": {
      "command": "C:\\path\\to\\net-tools-mcp_v0.4.1_windows_amd64.exe"
    }
  }
}
```

标准输出只用于 MCP 协议。服务不会把日志写到 stdout。

## 在 LangBot 里启用

远程 MCP 填写 `http://<主机>:18421/mcp`，并把表单里的超时调大：

- `超时`（`timeout`）：设为 `60`。LangBot 把它同时用作 httpx 的 connect/read 超时，而服务端要等工具执行完才写出响应；后端默认 10 秒短于 `ping` 最坏 22 秒、`ip_me` 10 秒，以及 `mtr_pe` 最长等待 45 秒，工具调用会被客户端超时拆掉整个会话。
- `工具调用超时`（`tool_call_timeout_sec`）：保持 `300`。

HTTP 传输采用无状态 Streamable HTTP，不维护会话；如果连接一直显示失败，先确认容器已健康再点一次"测试"重新建立连接。

## 容器部署

推送到 `main` 或打 `v*` 标签后，GitHub Actions 会构建 Linux amd64 / arm64 镜像并推到 GHCR：

`ghcr.io/songxwn/net-tools-mcp:latest`

镜像里默认设置 `MCP_LISTEN=:8080`，提供 Streamable HTTP，MCP 路径是 `/mcp`，健康检查是 `/healthz`。镜像内已安装 `ping` 和 CA 证书。不要在本机 `docker build` 或 `go build`。

在仓库目录执行：

```bash
docker compose pull
docker compose up -d
```

`docker-compose.yml` 把容器的 8080 映射到宿主机 `18421`，监听所有网卡，并加上 `NET_RAW`。没有这个能力时，容器里的 `ping` 会失败，`ip_me` 仍然可用。

Cursor 使用 HTTP 地址（把主机换成部署机器的 IP）：

```json
{
  "mcpServers": {
    "net-tools": {
      "url": "http://192.0.2.10:18421/mcp"
    }
  }
}
```

如果仍要用 stdio 跑容器，清掉镜像里的监听地址：

```bash
docker run -i --rm -e MCP_LISTEN= --cap-add=NET_RAW ghcr.io/songxwn/net-tools-mcp:latest
```

这个服务会替调用方发 ping 和访问 ip.me。宿主机端口 `18421` 对所有来源 IP 开放。
