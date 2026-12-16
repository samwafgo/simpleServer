package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/andybalholm/brotli"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/xuri/excelize/v2"
)

// 全局变量：定时器间隔时间
var tickerInterval = 300 * time.Second

// TCP 服务器函数
func startTCPServer(port string) {
	listen, err := net.Listen("tcp", ":"+port)
	if err != nil {
		fmt.Printf("TCP服务器在端口 %s 启动失败: %v\n", port, err)
		return
	}
	defer listen.Close()

	fmt.Printf("在端口 %s 上启动 TCP 服务器\n", port)

	for {
		conn, err := listen.Accept()
		if err != nil {
			fmt.Printf("TCP连接接受失败: %v\n", err)
			continue
		}

		// 为每个连接启动一个goroutine
		go handleTCPConnection(conn)
	}
}

// 处理TCP连接
func handleTCPConnection(conn net.Conn) {
	defer conn.Close()

	clientAddr := conn.RemoteAddr().String()
	fmt.Printf("TCP客户端连接: %s\n", clientAddr)

	// 立即发送连接成功消息
	welcomeMessage := fmt.Sprintf("TCP连接成功! 欢迎 %s，服务器将每秒发送时间信息\n", clientAddr)
	_, err := conn.Write([]byte(welcomeMessage))
	if err != nil {
		fmt.Printf("TCP发送欢迎消息失败: %v\n", err)
		return
	}
	fmt.Printf("TCP发送欢迎消息给 %s: %s", clientAddr, welcomeMessage)

	// 每秒发送当前时间
	ticker := time.NewTicker(tickerInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			currentTime := time.Now().Format("2006-01-02 15:04:05")
			message := fmt.Sprintf("TCP时间: %s\n", currentTime)

			_, err := conn.Write([]byte(message))
			if err != nil {
				fmt.Printf("TCP发送失败，客户端 %s 断开连接: %v\n", clientAddr, err)
				return
			}

			fmt.Printf("TCP发送给 %s: %s", clientAddr, message)
		}
	}
}

// UDP 服务器函数
func startUDPServer(port string) {
	addr, err := net.ResolveUDPAddr("udp", ":"+port)
	if err != nil {
		fmt.Printf("UDP地址解析失败: %v\n", err)
		return
	}

	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		fmt.Printf("UDP服务器在端口 %s 启动失败: %v\n", port, err)
		return
	}
	defer conn.Close()

	fmt.Printf("在端口 %s 上启动 UDP 服务器\n", port)

	// 存储客户端地址
	clients := make(map[string]*net.UDPAddr)
	var clientsMutex sync.RWMutex

	// 启动定时发送goroutine
	go func() {
		ticker := time.NewTicker(tickerInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				currentTime := time.Now().Format("2006-01-02 15:04:05")
				message := fmt.Sprintf("UDP时间: %s", currentTime)

				clientsMutex.RLock()
				for clientKey, clientAddr := range clients {
					_, err := conn.WriteToUDP([]byte(message), clientAddr)
					if err != nil {
						fmt.Printf("UDP发送失败，客户端 %s: %v\n", clientKey, err)
					} else {
						fmt.Printf("UDP发送给 %s: %s\n", clientKey, message)
					}
				}
				clientsMutex.RUnlock()
			}
		}
	}()

	// 监听客户端消息
	buffer := make([]byte, 1024)
	for {
		n, clientAddr, err := conn.ReadFromUDP(buffer)
		if err != nil {
			fmt.Printf("UDP读取失败: %v\n", err)
			continue
		}

		clientKey := clientAddr.String()
		message := string(buffer[:n])

		// 检查是否为新客户端
		clientsMutex.Lock()
		isNewClient := false
		if _, exists := clients[clientKey]; !exists {
			clients[clientKey] = clientAddr
			isNewClient = true
			fmt.Printf("UDP新客户端连接: %s\n", clientKey)
		}
		clientsMutex.Unlock()

		// 如果是新客户端，立即发送欢迎消息
		if isNewClient {
			welcomeMessage := fmt.Sprintf("UDP连接成功! 欢迎 %s，服务器将每秒发送时间信息", clientKey)
			_, err := conn.WriteToUDP([]byte(welcomeMessage), clientAddr)
			if err != nil {
				fmt.Printf("UDP发送欢迎消息失败，客户端 %s: %v\n", clientKey, err)
			} else {
				fmt.Printf("UDP发送欢迎消息给 %s: %s\n", clientKey, welcomeMessage)
			}
		}

		fmt.Printf("UDP收到来自 %s 的消息: %s\n", clientKey, message)
	}
}

// ==================== 动态路由配置 ====================

// RouteConfig 单条路由配置项
type RouteConfig struct {
	Name        string                 `json:"name"`
	Method      string                 `json:"method"`
	Path        string                 `json:"path"`
	Status      int                    `json:"status"`
	Headers     map[string]string      `json:"headers"`
	Response    map[string]interface{} `json:"response"`
	RawResponse string                 `json:"rawResponse"`
}

// loadRoutes 从 routes.json 加载动态路由配置
func loadRoutes(configPath string) ([]RouteConfig, error) {
	data, err := ioutil.ReadFile(configPath)
	if err != nil {
		return nil, err
	}
	var routes []RouteConfig
	if err := json.Unmarshal(data, &routes); err != nil {
		return nil, err
	}
	return routes, nil
}

// registerDynamicRoutes 将配置中的路由注册到 gin Engine
func registerDynamicRoutes(r *gin.Engine, routes []RouteConfig) {
	for _, route := range routes {
		route := route // capture loop variable
		handler := func(c *gin.Context) {
			// 写入自定义 Header
			for k, v := range route.Headers {
				c.Writer.Header().Set(k, v)
			}

			status := route.Status
			if status == 0 {
				status = 200
			}

			// 如果有 rawResponse，返回纯文本
			if route.RawResponse != "" {
				c.String(status, route.RawResponse)
				fmt.Printf("[动态路由] %s %s => %d (text)\n", route.Method, route.Path, status)
				return
			}

			// 否则返回 JSON
			c.JSON(status, route.Response)
			fmt.Printf("[动态路由] %s %s => %d\n", route.Method, route.Path, status)
		}

		method := strings.ToUpper(route.Method)
		switch method {
		case "GET":
			r.GET(route.Path, handler)
		case "POST":
			r.POST(route.Path, handler)
		case "PUT":
			r.PUT(route.Path, handler)
		case "PATCH":
			r.PATCH(route.Path, handler)
		case "DELETE":
			r.DELETE(route.Path, handler)
		case "HEAD":
			r.HEAD(route.Path, handler)
		case "OPTIONS":
			r.OPTIONS(route.Path, handler)
		default:
			fmt.Printf("[动态路由] 不支持的方法: %s，跳过路由: %s\n", method, route.Path)
		}
		fmt.Printf("[动态路由] 已注册: %-8s %s  (%s)\n", method, route.Path, route.Name)
	}
}

// maxLoggedBodyBytes 控制台最多打印多少请求体。
// 不能无脑全量打：AI 客户端(Codex 等)一条请求就带着完整对话+工具定义，动辄几十上百 KB，
// 全量刷到 Windows 控制台会把 handler 拖住甚至看起来像死机
// （控制台开了"快速编辑"又恰好被鼠标选中时，写操作会一直阻塞到按 Esc 为止）。
const maxLoggedBodyBytes = 1024

// truncateForLog 截断超长文本，附上原始长度。切点回退到 UTF-8 字符边界，避免输出半个汉字
func truncateForLog(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("... [已截断，共 %d 字节]", len(s))
}

const (
	uploadTestPath         = "/upload-test"
	uploadTestMaxBodyBytes = 1 << 30
	uploadTestForm         = `<!doctype html>
<html lang="zh-CN">
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>大文件上传校验</title>
<h1>大文件上传校验</h1>
<p>选择测试文件。上传后会返回实际接收的字节数、大小比对结果和 SHA-256。</p>
<form method="post" action="/upload-test" enctype="multipart/form-data">
  <label>测试文件 <input type="file" name="file" required></label>
  <button type="submit">上传并校验</button>
</form>
<script>
  const form = document.querySelector('form');
  form.addEventListener('submit', () => {
    form.action = '/upload-test?expected_bytes=' + form.elements.file.files[0].size;
  });
</script>
</html>`
)

func receiveTestUpload(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	expected := int64(-1)
	if value, exists := c.GetQuery("expected_bytes"); exists {
		var err error
		expected, err = strconv.ParseInt(value, 10, 64)
		if err != nil || expected < 0 || expected > uploadTestMaxBodyBytes {
			c.JSON(http.StatusBadRequest, gin.H{"error": "expected_bytes 必须是有效的文件字节数"})
			return
		}
	}

	writeReadError := func(err error) {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "请求体超过测试接口上限", "max_body_bytes": uploadTestMaxBodyBytes})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "multipart 请求体读取失败或不完整"})
	}

	req := c.Request
	if req.ContentLength > uploadTestMaxBodyBytes {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "请求体超过测试接口上限", "max_body_bytes": uploadTestMaxBodyBytes})
		return
	}
	req.Body = http.MaxBytesReader(c.Writer, req.Body, uploadTestMaxBodyBytes)
	form, err := req.MultipartReader()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请使用 multipart/form-data 上传 file 字段"})
		return
	}
	part, err := form.NextRawPart()
	if err != nil {
		writeReadError(err)
		return
	}
	if part.FormName() != "file" || part.FileName() == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请上传一个 file 文件字段"})
		return
	}

	hash := sha256.New()
	size, err := io.Copy(hash, part)
	if err != nil {
		writeReadError(err)
		return
	}
	if _, err := form.NextRawPart(); err != io.EOF {
		if err == nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "仅支持上传一个文件"})
			return
		}
		writeReadError(err)
		return
	}
	if _, err := io.Copy(io.Discard, req.Body); err != nil {
		writeReadError(err)
		return
	}

	digest := fmt.Sprintf("%x", hash.Sum(nil))
	result := gin.H{"received_bytes": size, "sha256": digest}
	status := http.StatusOK
	if expected >= 0 {
		result["expected_bytes"] = expected
		result["size_matches"] = size == expected
		if size != expected {
			status = http.StatusUnprocessableEntity
		}
	}
	fmt.Printf("[上传校验] status=%d received_bytes=%d sha256=%s\n", status, size, digest)
	c.JSON(status, result)
}

var requestLogSequence atomic.Uint64

func requestLoggerMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.FullPath() == uploadTestPath {
			c.Next()
			return
		}
		started := time.Now()
		requestID := requestLogSequence.Add(1)
		bodyBytes, _ := ioutil.ReadAll(c.Request.Body)
		c.Request.Body = ioutil.NopCloser(bytes.NewBuffer(bodyBytes))

		var entry strings.Builder
		fmt.Fprintf(&entry, "\n[Request #%d] %s  %s %s  %s  [%s]\n", requestID, started.Format("15:04:05.000"), c.Request.Method, c.Request.URL.RequestURI(), c.Request.Proto, c.ClientIP())
		fmt.Fprintf(&entry, "  %-24s: %s\n", "Host", truncateForLog(c.Request.Host, 256))
		keys := make([]string, 0, len(c.Request.Header))
		for key := range c.Request.Header {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			for _, value := range c.Request.Header[key] {
				fmt.Fprintf(&entry, "  %-24s: %s\n", key, truncateForLog(value, 256))
			}
		}
		if len(bodyBytes) > 0 {
			fmt.Fprintf(&entry, "  Body: %s\n", truncateForLog(strings.TrimSpace(string(bodyBytes)), maxLoggedBodyBytes))
		}
		// 整块写出，避免并发请求的头部交错。
		fmt.Print(entry.String())

		c.Next()

		fmt.Printf("[Response #%d] %d  %s  Host=%s\n", requestID, c.Writer.Status(), time.Since(started).Round(time.Microsecond), truncateForLog(c.Request.Host, 256))
	}
}

// Web服务器函数
func startWebServer(port string, protocolType string, longTime bool) {
	// 创建设置Server头 + 全放行 CORS 的中间件
	setServerHeader := func() gin.HandlerFunc {
		return func(c *gin.Context) {
			c.Writer.Header().Set("Server", "SamWaf TestServer")
			c.Writer.Header().Set("X-Powered-By", "Net")
			c.Writer.Header().Set("SamTestHeader", "asdfadf")
			c.Writer.Header().Set("Access-Control-Allow-Origin", "*")
			c.Writer.Header().Set("Access-Control-Allow-Methods", "*")
			c.Writer.Header().Set("Access-Control-Allow-Headers", "*")
			c.Writer.Header().Set("Access-Control-Allow-Credentials", "true")
			if c.Request.Method == "OPTIONS" {
				c.AbortWithStatus(204)
				return
			}
			c.Next()
		}
	}

	// WebSocket升级器
	var upgrader = websocket.Upgrader{
		ReadBufferSize:  1024,
		WriteBufferSize: 1024,
		CheckOrigin: func(r *http.Request) bool {
			return true // 允许所有来源
		},
	}

	// 创建 Gin 路由
	r := gin.New()
	// 应用中间件
	r.Use(gin.Recovery(), requestLoggerMiddleware(), setServerHeader())

	// 路由描述表
	routeDesc := map[string]string{
		"GET /":                     "API 文档首页，列出所有路由",
		"POST /postdata":            "回显请求 Body 原文",
		"GET " + uploadTestPath:     "大文件上传校验页面",
		"POST " + uploadTestPath:    "流式接收 multipart 文件，返回字节数和 SHA-256",
		"GET /ws":                   "WebSocket 连接，每秒推送 'samwaf hello'",
		"POST /events":              "Server-Sent Events，每秒推送 'samwaf hello event-stream'",
		"POST /v1/responses":        "OpenAI Responses API（Codex 用这个），SSE 流式；复现 issue #954（?size=正文字节数&delta=小事件条数&gap=间隔ms）",
		"GET /v1/responses":         "同 POST /v1/responses，方便 curl -N 直接测",
		"POST /v1/chat/completions": "OpenAI Chat Completions，SSE 流式（?bigfinal=1 把全文塞进最后一个 chunk 用于复现截断）",
		"GET /v1/models":            "OpenAI 模型列表，供客户端探测",
		"GET /gettextgzip":          "返回 demo.txt（gzip 压缩）",
		"GET /gettext":              "返回 demo.txt（纯文本）",
		"GET /gettextbr":            "返回 demo.txt（Brotli 压缩）",
		"GET /gettextgbk":           "返回 demo.txt（GBK 编码，含 Set-Cookie/Transfer-Encoding 头）",
		"GET /getjsonnotcharset":    "返回 JSON，Content-Type 不含 charset",
		"GET /sensitiveinfo":        "返回模拟敏感信息（姓名/手机/邮箱/地址）",
		"GET /sleep":                "延迟 seconds 秒后返回随机数据（?seconds=3，最大300）",
		"GET /xls":                  "下载 Excel 文件（.xlsx）",
		"GET /error400":             "返回 400 Bad Request",
		"GET /error401":             "返回 401 Unauthorized（含 WWW-Authenticate 头）",
		"GET /error403":             "返回 403 Forbidden",
		"GET /error404":             "返回 404 Not Found",
		"GET /error429":             "返回 429 Too Many Requests（含 Retry-After 头）",
		"GET /error500":             "返回 500 Internal Server Error",
		"GET /error502":             "返回 502 Bad Gateway",
		"GET /error503":             "返回 503 Service Unavailable（含 Retry-After 头）",
		"GET /.well-known/acme-challenge/2NKiiETgQdPmmjlM88mH5uo6jM98PrgWwsDslaN8": "ACME 证书验证",
	}

	methodColor := map[string]string{
		"GET":     "#61affe",
		"POST":    "#49cc90",
		"PUT":     "#fca130",
		"PATCH":   "#50e3c2",
		"DELETE":  "#f93e3e",
		"HEAD":    "#9012fe",
		"OPTIONS": "#0d5aa7",
	}

	// 定义路由，展示所有已注册路由（API 文档）
	r.GET("/", func(c *gin.Context) {
		rows := ""
		for _, info := range r.Routes() {
			key := info.Method + " " + info.Path
			desc := routeDesc[key]
			if desc == "" {
				desc = "—"
			}
			color := methodColor[info.Method]
			if color == "" {
				color = "#888"
			}
			example := fmt.Sprintf("curl -X %s http://%s%s", info.Method, c.Request.Host, info.Path)
			if info.Method == "GET" {
				example = fmt.Sprintf(`<a href="%s" target="_blank">%s</a>`, info.Path, info.Path)
			}
			rows += fmt.Sprintf(
				`<tr>
				  <td><span class="badge" style="background:%s">%s</span></td>
				  <td><code>%s</code></td>
				  <td>%s</td>
				  <td class="ex">%s</td>
				</tr>`, color, info.Method, info.Path, desc, example)
		}

		html := fmt.Sprintf(`<!DOCTYPE html>
<html lang="zh">
<head>
<meta charset="UTF-8">
<title>API Routes — :%s</title>
<style>
  *{box-sizing:border-box}
  body{font-family:monospace;background:#1e1e1e;color:#d4d4d4;margin:0;padding:24px}
  h2{color:#569cd6;border-bottom:1px solid #444;padding-bottom:8px;margin-top:0}
  p{color:#888;margin:4px 0 16px}
  table{border-collapse:collapse;width:100%%;font-size:13px}
  th{background:#2d2d2d;color:#9cdcfe;text-align:left;padding:8px 12px;white-space:nowrap}
  td{padding:7px 12px;border-bottom:1px solid #2a2a2a;vertical-align:top}
  tr:hover td{background:#252526}
  .badge{display:inline-block;padding:2px 8px;border-radius:3px;font-weight:bold;color:#fff;font-size:11px;min-width:60px;text-align:center}
  code{color:#ce9178}
  .ex{color:#6a9955;font-size:12px}
  .ex a{color:#4ec9b0;text-decoration:none}
  .ex a:hover{text-decoration:underline}
</style>
</head>
<body>
<h2>SimpleServer — Port %s</h2>
<p>共 %%d 条路由 &nbsp;|&nbsp; 动态路由来自 routes.json（若存在）</p>
<table>
<tr>
  <th style="width:90px">Method</th>
  <th style="width:360px">Path</th>
  <th>说明</th>
  <th>示例 / 快捷访问</th>
</tr>
%s
</table>
</body>
</html>`, port, port, rows)

		total := len(r.Routes())
		html = fmt.Sprintf(html, total)

		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(200, html)
	})

	r.GET(uploadTestPath, func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(uploadTestForm))
	})
	r.POST(uploadTestPath, receiveTestUpload)

	// 添加支持POST的接口
	r.POST("/postdata", func(c *gin.Context) {
		bodyBytes, err := ioutil.ReadAll(c.Request.Body)
		if err != nil {
			c.JSON(500, gin.H{"error": "读取请求体失败", "details": err.Error()})
			return
		}
		c.String(200, string(bodyBytes))
	})

	// 如果是WebSocket协议，添加WebSocket处理路由
	if protocolType == "ws" {
		r.GET("/ws", func(c *gin.Context) {
			conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
			if err != nil {
				fmt.Printf("WebSocket升级失败: %v\n", err)
				return
			}
			defer conn.Close()

			fmt.Printf("WebSocket客户端已连接: %s\n", c.Request.RemoteAddr)

			// 创建一个定时器，每秒发送一次消息
			ticker := time.NewTicker(1 * time.Second)
			defer ticker.Stop()

			// 创建一个通道用于通知发送 goroutine 停止
			done := make(chan struct{})
			defer close(done)

			// 在另一个goroutine中处理发送消息
			go func() {
				for {
					select {
					case <-ticker.C:
						err := conn.WriteMessage(websocket.TextMessage, []byte("samwaf hello"))
						if err != nil {
							fmt.Printf("发送消息失败: %v\n", err)
							return
						}
						fmt.Printf("已向 %s 发送消息: samwaf hello\n", c.Request.RemoteAddr)
					case <-done:
						// 收到停止信号，结束 goroutine
						fmt.Printf("客户端 %s 断开连接，停止发送消息\n", c.Request.RemoteAddr)
						return
					}
				}
			}()

			// 保持连接并读取消息
			for {
				_, message, err := conn.ReadMessage()
				if err != nil {
					if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
						fmt.Printf("读取消息错误: %v\n", err)
					} else {
						fmt.Printf("客户端 %s 断开连接\n", c.Request.RemoteAddr)
					}
					break
				}
				fmt.Printf("收到消息: %s\n", message)
			}
		})
	}

	// 添加 Server-Sent Events (event-stream) 路由
	r.POST("/events", func(c *gin.Context) {
		// 设置响应头
		c.Writer.Header().Set("Content-Type", "text/event-stream")
		c.Writer.Header().Set("Cache-Control", "no-cache")
		c.Writer.Header().Set("Connection", "keep-alive")
		c.Writer.Header().Set("Access-Control-Allow-Origin", "*")

		// 清空缓冲区
		c.Writer.Flush()

		// 创建一个通道，用于检测客户端是否断开连接
		clientGone := c.Request.Context().Done()

		// 创建一个定时器，每秒发送一次消息
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()

		fmt.Printf("SSE 客户端已连接: %s\n", c.Request.RemoteAddr)

		// 循环发送事件
		for {
			select {
			case <-ticker.C:
				// 构建 SSE 消息格式
				// 格式: data: message\n\n
				fmt.Fprintf(c.Writer, "data: samwaf hello event-stream\n\n")
				c.Writer.Flush()
				fmt.Printf("已向 SSE 客户端 %s 发送消息: samwaf hello event-stream\n", c.Request.RemoteAddr)
			case <-clientGone:
				// 客户端断开连接
				fmt.Printf("SSE 客户端 %s 断开连接\n", c.Request.RemoteAddr)
				return
			}
		}
	})

	// OpenAI 兼容接口（/v1/responses、/v1/chat/completions、/v1/models）见 sse_openai.go
	registerOpenAIRoutes(r)

	// 添加新路由 /gettextgzip 用于加载 demo.txt 文件
	r.GET("/gettextgzip", func(c *gin.Context) {
		// 获取当前工作目录
		currentDir, err := os.Getwd()
		if err != nil {
			c.JSON(500, gin.H{"error": "无法获取当前工作目录", "details": err.Error()})
			return
		}

		// 构建 demo.txt 的完整路径
		filePath := filepath.Join(currentDir, "demo.txt")

		// 检查文件是否存在
		_, err = os.Stat(filePath)
		if os.IsNotExist(err) {
			c.JSON(404, gin.H{"error": "demo.txt 文件不存在"})
			return
		}

		// 读取文件内容
		content, err := ioutil.ReadFile(filePath)
		if err != nil {
			c.JSON(500, gin.H{"error": "无法读取文件", "details": err.Error()})
			return
		}

		// 使用gzip压缩内容
		var compressedData bytes.Buffer
		gzipWriter := gzip.NewWriter(&compressedData)
		_, err = gzipWriter.Write(content)
		if err != nil {
			c.JSON(500, gin.H{"error": "压缩内容失败", "details": err.Error()})
			return
		}
		err = gzipWriter.Close()
		if err != nil {
			c.JSON(500, gin.H{"error": "关闭gzip写入器失败", "details": err.Error()})
			return
		}

		// 设置响应头，表明内容已被gzip压缩
		c.Writer.Header().Set("Content-Encoding", "gzip")

		// 直接返回压缩后的内容
		c.Data(200, "text/plain", compressedData.Bytes())

		// 打印响应信息
		fmt.Printf("已读取文件 %s 并返回gzip压缩内容\n", filePath)
	})

	// 添加新路由 /gettext 用于加载 demo.txt 文件
	r.GET("/gettext", func(c *gin.Context) {
		// 获取当前工作目录
		currentDir, err := os.Getwd()
		if err != nil {
			c.JSON(500, gin.H{"error": "无法获取当前工作目录", "details": err.Error()})
			return
		}

		// 构建 demo.txt 的完整路径
		filePath := filepath.Join(currentDir, "demo.txt")

		// 检查文件是否存在
		_, err = os.Stat(filePath)
		if os.IsNotExist(err) {
			c.JSON(404, gin.H{"error": "demo.txt 文件不存在"})
			return
		}

		// 读取文件内容
		content, err := ioutil.ReadFile(filePath)
		if err != nil {
			c.JSON(500, gin.H{"error": "无法读取文件", "details": err.Error()})
			return
		}

		// 直接返回压缩后的内容
		c.Data(200, "text/plain", content)

		// 打印响应信息
		fmt.Printf("已读取文件 %s 并返回gzip压缩内容\n", filePath)
	})

	// 添加新路由 /gettextbr 用于加载 demo.txt 文件并使用 Brotli 压缩
	r.GET("/gettextbr", func(c *gin.Context) {
		// 获取当前工作目录
		currentDir, err := os.Getwd()
		if err != nil {
			c.JSON(500, gin.H{"error": "无法获取当前工作目录", "details": err.Error()})
			return
		}

		// 构建 demo.txt 的完整路径
		filePath := filepath.Join(currentDir, "demo.txt")

		// 检查文件是否存在
		_, err = os.Stat(filePath)
		if os.IsNotExist(err) {
			c.JSON(404, gin.H{"error": "demo.txt 文件不存在"})
			return
		}

		// 读取文件内容
		content, err := ioutil.ReadFile(filePath)
		if err != nil {
			c.JSON(500, gin.H{"error": "无法读取文件", "details": err.Error()})
			return
		}

		// 使用 Brotli 压缩内容
		var compressedData bytes.Buffer
		brotliWriter := brotli.NewWriter(&compressedData)
		_, err = brotliWriter.Write(content)
		if err != nil {
			c.JSON(500, gin.H{"error": "Brotli压缩内容失败", "details": err.Error()})
			return
		}
		err = brotliWriter.Close()
		if err != nil {
			c.JSON(500, gin.H{"error": "关闭Brotli写入器失败", "details": err.Error()})
			return
		}

		// 设置响应头，表明内容已被 Brotli 压缩
		c.Writer.Header().Set("Content-Encoding", "br")
		c.Writer.Header().Set("Content-Type", "text/html; charset=utf-8")
		// 直接返回压缩后的内容
		c.Data(200, "text/plain", compressedData.Bytes())

		// 打印响应信息
		fmt.Printf("已读取文件 %s 并返回Brotli压缩内容\n", filePath)
	})

	// 添加新路由 /gettextgbk 用于加载 demo.txt 文件并返回GBK编码
	r.GET("/gettextgbk", func(c *gin.Context) {
		// 获取当前工作目录
		currentDir, err := os.Getwd()
		if err != nil {
			c.JSON(500, gin.H{"error": "无法获取当前工作目录", "details": err.Error()})
			return
		}

		// 构建 demo.txt 的完整路径
		filePath := filepath.Join(currentDir, "demo.txt")

		// 检查文件是否存在
		_, err = os.Stat(filePath)
		if os.IsNotExist(err) {
			c.JSON(404, gin.H{"error": "demo.txt 文件不存在"})
			return
		}

		// 读取文件内容
		content, err := ioutil.ReadFile(filePath)
		if err != nil {
			c.JSON(500, gin.H{"error": "无法读取文件", "details": err.Error()})
			return
		}

		// 设置响应头
		c.Writer.Header().Set("Content-Type", "text/html; charset=GBK")
		c.Writer.Header().Set("Pragma", "no-cache")
		c.Writer.Header().Set("Cache-Control", "no-store")
		c.Writer.Header().Set("Set-Cookie", "JSESSIONID=1cpudox7br7hm16jsfo61gwmew;Path=/")
		c.Writer.Header().Set("Expires", "Thu, 01 Jan 1970 00:00:00 GMT")
		c.Writer.Header().Set("Transfer-Encoding", "chunked")

		// 直接返回原始内容
		c.Data(200, "", content)

		// 打印响应信息
		fmt.Printf("已读取文件 %s 并返回GBK编码内容\n", filePath)
	})
	// 添加新路由 /getjsonnotcharset  不包含 charset=utf-8
	r.GET("/getjsonnotcharset", func(c *gin.Context) {
		// 设置响应头
		c.Writer.Header().Set("Content-Type", "application/json")
		// 创建响应数据
		responseData := gin.H{
			"content": "你好test123",
		}
		// 手动编码为JSON
		jsonData, err := json.Marshal(responseData)
		if err != nil {
			c.JSON(500, gin.H{"error": "JSON编码失败", "details": err.Error()})
			return
		}

		// 直接返回JSON数据
		c.Writer.WriteHeader(200)
		c.Writer.Write(jsonData)

	})
	// 新增：访问敏感信息接口（模拟数据）
	r.GET("/sensitiveinfo", func(c *gin.Context) {
		data := gin.H{
			"姓名":  "张三",
			"手机号": "13800138000",
			"邮箱":  "zhangsan@example.com",
			"地址":  "北京市朝阳区建国路88号",
		}
		// 可选：标注敏感级别，便于测试审计/拦截
		c.Writer.Header().Set("X-Data-Classification", "sensitive")
		c.JSON(200, data)
		fmt.Printf("敏感信息访问: %+v\n", data)
	})
	// 新增：延迟接口 /sleep?seconds=N  延迟 N 秒后返回随机数据
	r.GET("/sleep", func(c *gin.Context) {
		// 读取 seconds 参数，默认 1 秒，非法值回退为 1
		secondsStr := c.DefaultQuery("seconds", "1")
		seconds, err := strconv.Atoi(secondsStr)
		if err != nil || seconds < 0 {
			seconds = 1
		}
		// 限制最大延迟，避免长时间占用连接
		if seconds > 300 {
			seconds = 300
		}

		fmt.Printf("/sleep 收到请求，将延迟 %d 秒...\n", seconds)
		time.Sleep(time.Duration(seconds) * time.Second)

		// 生成随机数据
		responseData := gin.H{
			"sleepSeconds": seconds,
			"randomInt":    rand.Intn(1000000),
			"randomFloat":  rand.Float64(),
			"randomStr":    randomString(16),
			"timestamp":    time.Now().Format("2006-01-02 15:04:05"),
		}
		c.JSON(200, responseData)
		fmt.Printf("/sleep 已延迟 %d 秒并返回随机数据: %+v\n", seconds, responseData)
	})
	// 添加新路由 /.well-known/acme-challenge/2NKiiETgQdPmmjlM88mH5uo6jM98PrgWwsDslaN8
	r.GET("/.well-known/acme-challenge/2NKiiETgQdPmmjlM88mH5uo6jM98PrgWwsDslaN8", func(c *gin.Context) {
		// 设置响应头
		c.Writer.Header().Set("Content-Type", "application/json")
		// 创建响应数据
		responseData := gin.H{
			"content": "这是验证",
		}
		// 手动编码为JSON
		jsonData, err := json.Marshal(responseData)
		if err != nil {
			c.JSON(500, gin.H{"error": "JSON编码失败", "details": err.Error()})
			return
		}

		// 直接返回JSON数据
		c.Writer.WriteHeader(200)
		c.Writer.Write(jsonData)

	})
	// 添加新路由 /xls 返回真正的 Excel 文件
	r.GET("/xls", func(c *gin.Context) {
		// 创建一个新的 Excel 文件
		f := excelize.NewFile()
		defer func() {
			if err := f.Close(); err != nil {
				fmt.Println(err)
			}
		}()

		// 设置工作表名称
		sheetName := "Sheet1"

		// 设置标题行
		f.SetCellValue(sheetName, "A1", "标题")
		f.SetCellValue(sheetName, "B1", "功能")

		// 设置内容行
		f.SetCellValue(sheetName, "A2", "测试内容")
		f.SetCellValue(sheetName, "B2", "测试功能")

		// 设置标题行样式
		style, err := f.NewStyle(&excelize.Style{
			Font: &excelize.Font{
				Bold: true,
				Size: 12,
			},
			Fill: excelize.Fill{
				Type:    "pattern",
				Color:   []string{"#E0E0E0"},
				Pattern: 1,
			},
		})
		if err != nil {
			c.JSON(500, gin.H{"error": "创建样式失败", "details": err.Error()})
			return
		}

		// 应用样式到标题行
		f.SetCellStyle(sheetName, "A1", "B1", style)

		// 设置列宽
		f.SetColWidth(sheetName, "A", "B", 15)

		// 将 Excel 文件保存到内存缓冲区
		buf, err := f.WriteToBuffer()
		if err != nil {
			c.JSON(500, gin.H{"error": "生成Excel文件失败", "details": err.Error()})
			return
		}

		// 获取文件大小
		fileSize := buf.Len()

		// 设置响应头
		c.Writer.Header().Set("Cache-Control", "no-cache, no-store, max-age=0, must-revalidate")
		c.Writer.Header().Set("Content-Disposition", "attachment;filename=%E5%B7%A5%E4%BD%9C%E7%B0%BF1.xlsx")
		c.Writer.Header().Set("Content-Length", strconv.Itoa(fileSize))
		c.Writer.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")

		// 返回 Excel 文件
		c.Data(200, "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", buf.Bytes())

		// 打印响应信息
		fmt.Printf("已返回 Excel 文件下载，文件大小: %d 字节\n", fileSize)
	})

	// 添加错误状态码测试路由
	// 500 内部服务器错误
	r.GET("/error500", func(c *gin.Context) {
		c.JSON(500, gin.H{"error": "内部服务器错误", "message": "这是一个测试用的500错误", "code": 500})
	})
	r.GET("/error404", func(c *gin.Context) {
		c.JSON(404, gin.H{"error": "资源未找到", "message": "这是一个测试用的404错误", "code": 404})
	})
	r.GET("/error400", func(c *gin.Context) {
		c.JSON(400, gin.H{"error": "错误请求", "message": "这是一个测试用的400错误", "code": 400})
	})
	r.GET("/error401", func(c *gin.Context) {
		c.Writer.Header().Set("WWW-Authenticate", "Basic realm=\"Test Realm\"")
		c.JSON(401, gin.H{"error": "未授权", "message": "这是一个测试用的401错误", "code": 401})
	})
	r.GET("/error403", func(c *gin.Context) {
		c.JSON(403, gin.H{"error": "禁止访问", "message": "这是一个测试用的403错误", "code": 403})
	})
	r.GET("/error502", func(c *gin.Context) {
		c.JSON(502, gin.H{"error": "网关错误", "message": "这是一个测试用的502错误", "code": 502})
	})
	r.GET("/error503", func(c *gin.Context) {
		c.Writer.Header().Set("Retry-After", "60")
		c.JSON(503, gin.H{"error": "服务不可用", "message": "这是一个测试用的503错误", "code": 503})
	})
	r.GET("/error429", func(c *gin.Context) {
		c.Writer.Header().Set("Retry-After", "60")
		c.JSON(429, gin.H{"error": "请求过多", "message": "这是一个测试用的429错误", "code": 429})
	})
	// 301/302 重定向死循环测试路由（模拟 ERR_TOO_MANY_REDIRECTS）
	// 默认 301，可通过 ?code=302 切换为 302
	r.GET("/redirect_loop", func(c *gin.Context) {
		code := http.StatusMovedPermanently
		if c.Query("code") == "302" {
			code = http.StatusFound
		}
		scheme := "http"
		if proto := strings.ToLower(strings.TrimSpace(c.GetHeader("X-Forwarded-Proto"))); proto == "https" {
			scheme = "https"
		} else if c.Request.TLS != nil {
			scheme = "https"
		}
		target := fmt.Sprintf("%s://%s%s", scheme, c.Request.Host, c.Request.URL.RequestURI())
		fmt.Printf("[/redirect_loop] %d -> %s\n", code, target)
		http.Redirect(c.Writer, c.Request, target, code)
	})
	// 客户端提前断开测试路由（配合浏览器点停止或 curl -m 2 触发 SamWaf 499 Client Closed Request）
	// 默认挂起 30 秒不返回响应头，可通过 ?seconds=N 自定义
	r.GET("/client_close", func(c *gin.Context) {
		seconds := 30
		if s := c.Query("seconds"); s != "" {
			if v, err := strconv.Atoi(s); err == nil && v > 0 {
				if v > 300 {
					v = 300
				}
				seconds = v
			}
		}
		fmt.Printf("[/client_close] 挂起等待客户端断开（最长 %d 秒）...\n", seconds)
		select {
		case <-c.Request.Context().Done():
			fmt.Printf("[/client_close] 客户端已主动断开: %v\n", c.Request.Context().Err())
			return
		case <-time.After(time.Duration(seconds) * time.Second):
			c.JSON(200, gin.H{"message": "客户端未在等待窗口内断开", "waitedSeconds": seconds})
		}
	})

	// 回源 SNI 实测回显路由（返回后端实际收到的 TLS SNI、选用证书 CN 与 HTTP Host）
	registerSNIEchoRoute(r, protocolType == "https-sni")

	// 加载 routes.json 动态路由（文件不存在则跳过，不影响内置路由）
	currentDir, _ := os.Getwd()
	routesFile := filepath.Join(currentDir, "routes.json")
	if dynamicRoutes, err := loadRoutes(routesFile); err == nil {
		fmt.Printf("已加载 routes.json，共 %d 条动态路由\n", len(dynamicRoutes))
		registerDynamicRoutes(r, dynamicRoutes)
	} else {
		fmt.Printf("未加载 routes.json（%v），仅使用内置路由\n", err)
	}

	// 启动服务器
	if longTime {
		fmt.Printf("在端口 %s 上启动 %s 服务器  [longtime模式: GET / 将延迟300秒响应]\n", port, strings.ToUpper(protocolType))
	} else {
		fmt.Printf("在端口 %s 上启动 %s 服务器\n", port, strings.ToUpper(protocolType))
	}
	addr := ":" + port
	if _, _, err := net.SplitHostPort(port); err == nil {
		addr = port
	}
	var err error
	if protocolType == "https" || protocolType == "https-sni" {
		requireSNI := protocolType == "https-sni"
		if requireSNI {
			fmt.Printf("  [HTTPS-SNI] 已开启 Require SNI 强校验（模拟 Windows IIS，无 SNI 将拒绝握手）\n")
		}
		fmt.Printf("  [HTTPS-SNI] 验收接口: https://127.0.0.1:%s/sni_echo\n", port)
		err = serveHTTPSWithSNI(addr, r, requireSNI)
	} else {
		err = r.Run(addr)
	}
	if err != nil {
		fmt.Printf("服务器在端口 %s 启动失败: %v\n", port, err)
	}
}

// randomString 生成长度为 n 的随机字符串（字母+数字）
const letterBytes = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

func randomString(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = letterBytes[rand.Intn(len(letterBytes))]
	}
	return string(b)
}

func main() {
	gin.DisableConsoleColor()

	// 从命令行参数获取端口号
	if len(os.Args) < 2 {
		fmt.Println("请提供一个或多个端口号")
		fmt.Println("用法: ./simpleServer [端口号...] [longtime(可选)] [协议类型(可选,http/https/https-sni/ws/tcp/udp/grpc/grpcs/grpc-test,默认http)]")
		fmt.Println("gRPC 验收示例:")
		fmt.Println("  ./simpleServer 50051 grpc                         # 启动明文 h2c gRPC 双向流源站")
		fmt.Println("  ./simpleServer 50052 grpcs                        # 启动 TLS HTTP/2 gRPCS 双向流源站")
		fmt.Println("  ./simpleServer https://127.0.0.1:9443 grpc-test   # 一键验收 SamWaf gRPC 双向流透传")
		return
	}

	// 检查最后一个参数是否为协议类型
	args := os.Args[1:]
	protocolType := "http" // 默认为HTTP协议

	if len(args) > 0 && (args[len(args)-1] == "http" || args[len(args)-1] == "https" || args[len(args)-1] == "https-sni" || args[len(args)-1] == "ws" || args[len(args)-1] == "tcp" || args[len(args)-1] == "udp" || args[len(args)-1] == "grpc" || args[len(args)-1] == "grpcs" || args[len(args)-1] == "grpc-test") {
		protocolType = args[len(args)-1]
		args = args[:len(args)-1] // 移除协议类型参数
	}

	// 一键客户端验收模式：直接指向 SamWaf 或 gRPC 源站地址执行 Unary + 双向流 + 伪造头对照
	if protocolType == "grpc-test" {
		target := "https://127.0.0.1:9443"
		if len(args) > 0 {
			target = args[0]
		}
		runGRPCTestClient(target)
		return
	}

	// 提前扫描参数，检测 longtime 标志并剔除出端口列表（避免竞态条件）
	longTime := false
	var ports []string
	for _, arg := range args {
		if arg == "longtime" {
			longTime = true
		} else {
			ports = append(ports, arg)
		}
	}

	// 如果没有端口号，则显示错误
	if len(ports) == 0 {
		fmt.Println("请提供至少一个端口号")
		return
	}

	// 打印启动配置摘要
	fmt.Println("========== 服务器启动配置 ==========")
	fmt.Printf("  协议类型  : %s\n", strings.ToUpper(protocolType))
	fmt.Printf("  监听端口  : %s\n", strings.Join(ports, ", "))
	if longTime {
		fmt.Println("  longtime  : ✔ 已启用（GET / 请求将延迟 300 秒响应）")
	} else {
		fmt.Println("  longtime  : ✘ 未启用（正常响应）")
	}
	fmt.Println("====================================")

	var wg sync.WaitGroup

	// 为每个端口创建一个服务
	for _, port := range ports {
		wg.Add(1)
		go func(port string) {
			defer wg.Done()

			// 根据协议类型启动不同的服务器
			switch protocolType {
			case "tcp":
				startTCPServer(port)
			case "udp":
				startUDPServer(port)
			case "grpc":
				startGRPCServer(port, false)
			case "grpcs":
				startGRPCServer(port, true)
			default: // http 和 ws
				startWebServer(port, protocolType, longTime)
			}
		}(port)
	}

	// 等待所有 goroutine 完成
	wg.Wait()
}
