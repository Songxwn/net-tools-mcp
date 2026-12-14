# net-tools-mcp

通过 MCP（stdio）调用两个网络查询：

- `ping`：执行系统 `ping`，解析主机名对应的 IP，并返回是否可达和往返时延。
- `ip_me`：以 `curl https://ip.me` 的方式获取本机出口公网 IP，再读取 [ip.me](https://ip.me/) 页面上的国家、城市、组织、ISP 和 ASN。传入 `ip` 时查询指定地址的归属。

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

## 在 Cursor 里启用

从 [Releases](https://github.com/Songxwn/net-tools-mcp/releases) 下载 Windows 可执行文件后，写入 MCP 配置：

```json
{
  "mcpServers": {
    "net-tools": {
      "command": "C:\\path\\to\\net-tools-mcp_v0.2.0_windows_amd64.exe"
    }
  }
}
```

标准输出只用于 MCP 协议。服务不会把日志写到 stdout。

## 在 LangBot 里启用

远程 MCP 填写 `http://<主机>:18421/mcp`，并把表单里的超时调大：

- `超时`（`timeout`）：设为 `60`。LangBot 把它同时用作 httpx 的 connect/read 超时，而服务端要等工具执行完才写出响应；后端默认 10 秒短于 `ping` 最坏 22 秒和 `ip_me` 10 秒，工具调用会被客户端超时拆掉整个会话。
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
