// net-tools-mcp 是一个通过 stdio 提供网络查询工具的 MCP 服务。
// 标准输出只承载 MCP 协议，日志写到标准错误。
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var version = "dev"

func main() {
	showVersion := flag.Bool("version", false, "print version and exit")
	listenFlag := flag.String("listen", "", "HTTP 监听地址，例如 :8080。设置后提供 Streamable HTTP，不再占用 stdio")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}

	log.SetOutput(os.Stderr)
	log.SetFlags(0)

	server := mcp.NewServer(&mcp.Implementation{
		Name:    "net-tools-mcp",
		Version: version,
	}, nil)
	registerTools(server)

	addr := os.Getenv("MCP_LISTEN")
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "listen" {
			addr = *listenFlag
		}
	})
	if addr == "" {
		if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := serveHTTP(server, addr); err != nil {
		log.Fatal(err)
	}
}

func serveHTTP(server *mcp.Server, addr string) error {
	// 无状态模式：不签发 Mcp-Session-Id，GET/DELETE 直接返回 405。
	// 这样不存在会话空闲过期、服务重启后 404 Session terminated，
	// 客户端也不会再挂一条空闲的 GET SSE 流被读超时反复掐断。
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{
		Stateless: true,
		Logger:    slog.New(slog.NewTextHandler(os.Stderr, nil)),
	})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.Handle("/mcp", mcpHandler)

	httpServer := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()

	log.Printf("MCP HTTP 监听 %s ，路径 /mcp", addr)
	err := httpServer.ListenAndServe()
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

func registerTools(server *mcp.Server) {
	hints := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(true)}

	mcp.AddTool(server, &mcp.Tool{
		Name:        "ping",
		Title:       "Ping 解析 IP",
		Description: "调用系统 ping，从应答中解析主机名对应的 IP，并返回是否可达与往返时延。",
		Annotations: hints,
	}, pingTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "ip_me",
		Title:       "公网 IP 归属",
		Description: "查询本机出口公网 IP 及归属。先请求 ip.me，失败或没有归属时并行尝试 ip.sb、ipinfo.io、ipwho.is、ifconfig.co、ident.me、ip-api.com，并按该优先级取结果。10 秒内必定返回。传入 ip 时查询该地址的归属。",
		Annotations: hints,
	}, ipMeTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "ping_pe",
		Title:       "ping.pe 全球 Ping",
		Description: "通过 ping.pe 从全球 170+ 节点同时 Ping 目标主机或 IP，返回整体可达性、按地区汇总以及节点丢包率和时延，可用 filter 按地区或运营商关键词过滤节点。",
		Annotations: hints,
	}, pingPePingTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "tcp_pe",
		Title:       "ping.pe 全球 TCP 端口检测",
		Description: "通过 ping.pe 从全球 170+ 节点测试目标主机 TCP 端口的连通性，返回成功/失败节点数量及建连时延，可用 filter 按地区或运营商关键词过滤节点。",
		Annotations: hints,
	}, pingPeTCPTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "dig_pe",
		Title:       "ping.pe 全球 DNS 解析",
		Description: "通过 ping.pe 从全球 170+ 节点执行 DNS 查询，按相同结果分组统计，用于检查各地解析一致性。支持 A、AAAA、CNAME、TXT、MX、NS、PTR、CAA、SOA 记录和自定义 IPv4 DNS 服务器。",
		Annotations: hints,
	}, pingPeDNSTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "mtr_pe",
		Title:       "ping.pe 全球 MTR 路由追踪",
		Description: "通过 ping.pe 从全球节点执行 MTR 路由追踪并返回报告文本。速度较慢，建议用 filter 指定地区或运营商关键词（如 CN,HK），并适当增大 wait_sec。",
		Annotations: hints,
	}, pingPeMTRTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "bgp_pe",
		Title:       "ping.pe BGP 路由查询",
		Description: "通过 ping.pe 实时 BGP 路由查询，支持 IP、CIDR 网段或域名，汇总 ping.pe 路由器和 RIPE RIS 路由收集器看到的通告前缀、起源 AS、AS Path 和 Communities，可用于排查路由、多线接入和劫持。可用 source 选择数据源，filter 按地区或运营商关键词过滤节点。",
		Annotations: hints,
	}, pingPeBGPTool)
}

func boolPtr(v bool) *bool { return &v }
