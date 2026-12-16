package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// readGRPCFrame 读取一条标准 gRPC-over-HTTP/2 帧（1 字节压缩标志 + 4 字节大端长度 + payload）。
func readGRPCFrame(r io.Reader) ([]byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(hdr[1:5])
	if length > 16<<20 {
		return nil, fmt.Errorf("grpc frame too large: %d", length)
	}
	payload := make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return nil, err
		}
	}
	return payload, nil
}

// writeGRPCFrame 写出一条标准 gRPC-over-HTTP/2 帧（未压缩）。
func writeGRPCFrame(w io.Writer, payload []byte) error {
	var hdr [5]byte
	hdr[0] = 0 // compressed = 0
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

func newGRPCDemoHandler(modeLabel string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
		fmt.Printf("[%s] 收到请求: Proto=%s Method=%s Host=%s Path=%s Content-Type=%q\n",
			modeLabel, r.Proto, r.Method, r.Host, r.URL.Path, ct)

		// 非 gRPC 请求给一个友好的健康/状态响应，便于浏览器或 curl 确认端口活着
		if !strings.HasPrefix(ct, "application/grpc") {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = fmt.Fprintf(w, `{"ok":true,"mode":%q,"proto":%q,"path":%q,"tip":"请使用 gRPC 客户端或 simpleServer.exe <目标URL> grpc-test 发起双向流验证"}`,
				modeLabel, r.Proto, r.URL.Path)
			return
		}

		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()

		switch r.URL.Path {
		case "/samwaf.DemoService/Unary":
			msg, err := readGRPCFrame(r.Body)
			if err != nil {
				fmt.Printf("[%s] Unary 读取请求帧失败: %v\n", modeLabel, err)
				w.Header().Set("Grpc-Status", "13")
				w.Header().Set("Grpc-Message", "read_failed")
				return
			}
			fmt.Printf("[%s] Unary 收到: %q\n", modeLabel, string(msg))
			_ = writeGRPCFrame(w, []byte("unary-ok:"+string(msg)))
			flusher.Flush()
			w.Header().Set("Grpc-Status", "0")
			w.Header().Set("Grpc-Message", "")

		case "/samwaf.DemoService/BidiStream", "/signalexchange.SignalExchange/ConnectStream":
			// 1) 读第 1 帧（客户端此时不会发 EOF，模拟 NetBird ConnectStream 双向长流）
			first, err := readGRPCFrame(r.Body)
			if err != nil {
				fmt.Printf("[%s] BidiStream 读取首帧失败: %v\n", modeLabel, err)
				w.Header().Set("Grpc-Status", "13")
				w.Header().Set("Grpc-Message", "read_first_failed")
				return
			}
			fmt.Printf("[%s] BidiStream 收到首帧(流保持打开): %q\n", modeLabel, string(first))

			// 立刻主动推送 2 条消息，检验代理是否在未收 EOF 时就能实时双向透传
			p1 := []byte("ack1:" + string(first))
			_ = writeGRPCFrame(w, p1)
			flusher.Flush()
			fmt.Printf("[%s] BidiStream 已回推第1帧: %q\n", modeLabel, string(p1))

			time.Sleep(150 * time.Millisecond)
			p2 := []byte("server-push:" + string(first))
			_ = writeGRPCFrame(w, p2)
			flusher.Flush()
			fmt.Printf("[%s] BidiStream 已回推第2帧: %q\n", modeLabel, string(p2))

			// 2) 等待客户端收到推送后继续发第 2 帧
			second, err := readGRPCFrame(r.Body)
			if err != nil {
				fmt.Printf("[%s] BidiStream 读取第2帧失败: %v\n", modeLabel, err)
				w.Header().Set("Grpc-Status", "13")
				w.Header().Set("Grpc-Message", "read_second_failed")
				return
			}
			fmt.Printf("[%s] BidiStream 收到第2帧: %q\n", modeLabel, string(second))

			p3 := []byte("ack2:" + string(second))
			_ = writeGRPCFrame(w, p3)
			flusher.Flush()
			fmt.Printf("[%s] BidiStream 已回推第3帧并正常结束流 (Grpc-Status: 0)\n", modeLabel)

			w.Header().Set("Grpc-Status", "0")
			w.Header().Set("Grpc-Message", "")

		default:
			fmt.Printf("[%s] 未实现的方法: %s\n", modeLabel, r.URL.Path)
			w.Header().Set("Grpc-Status", "12")
			w.Header().Set("Grpc-Message", "unimplemented")
		}
	})
}

// startGRPCServer 启动 gRPC 验证源站：useTLS=false 为明文 h2c，useTLS=true 为 TLS HTTP/2 (grpcs)。
func startGRPCServer(port string, useTLS bool) {
	addr := ":" + port
	if _, _, err := net.SplitHostPort(port); err == nil {
		addr = port
	}

	modeLabel := "gRPC-h2c"
	if useTLS {
		modeLabel = "gRPCS-TLS-H2"
	}

	fmt.Printf("[%s] 启动验证源站监听 %s\n", modeLabel, addr)
	fmt.Printf("  支持方法 1 (Unary)     : /samwaf.DemoService/Unary\n")
	fmt.Printf("  支持方法 2 (双向长流)  : /samwaf.DemoService/BidiStream\n")
	fmt.Printf("  支持方法 3 (NetBird别名): /signalexchange.SignalExchange/ConnectStream\n")

	if useTLS {
		cache := newDynamicSNICertCache()
		tlsCfg := &tls.Config{
			MinVersion: tls.VersionTLS12,
			NextProtos: []string{"h2"},
			GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
				return cache.getOrIssue(hello.ServerName)
			},
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			fmt.Printf("[%s] 监听失败: %v\n", modeLabel, err)
			return
		}
		srv := &http.Server{
			Handler:   newGRPCDemoHandler(modeLabel),
			TLSConfig: tlsCfg,
		}
		if err := srv.Serve(tls.NewListener(ln, tlsCfg)); err != nil {
			fmt.Printf("[%s] 服务退出: %v\n", modeLabel, err)
		}
		return
	}

	var protos http.Protocols
	protos.SetHTTP1(true)
	protos.SetUnencryptedHTTP2(true)
	srv := &http.Server{
		Addr:      addr,
		Handler:   newGRPCDemoHandler(modeLabel),
		Protocols: &protos,
	}
	if err := srv.ListenAndServe(); err != nil {
		fmt.Printf("[%s] 服务退出: %v\n", modeLabel, err)
	}
}

// runGRPCTestClient 一键向指定地址（如 https://127.0.0.1:9443 或 http://127.0.0.1:50051）发起 gRPC 验收。
func runGRPCTestClient(target string) {
	baseURL := strings.TrimRight(strings.TrimSpace(target), "/")
	if !strings.HasPrefix(baseURL, "http://") && !strings.HasPrefix(baseURL, "https://") {
		baseURL = "https://" + baseURL
	}
	isHTTPS := strings.HasPrefix(baseURL, "https://")

	var h2Transport *http.Transport
	if isHTTPS {
		h2Transport = &http.Transport{
			ForceAttemptHTTP2: true,
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true,
				NextProtos:         []string{"h2"},
			},
		}
	} else {
		var p http.Protocols
		p.SetUnencryptedHTTP2(true)
		h2Transport = &http.Transport{
			Protocols: &p,
		}
	}
	h2Client := &http.Client{Transport: h2Transport}

	fmt.Println("================================================")
	fmt.Printf("  SamWaf gRPC 双向流一键验收客户端\n")
	fmt.Printf("  目标地址: %s\n", baseURL)
	fmt.Println("================================================")

	allOK := true

	// 用例 1：Unary 一问一答
	fmt.Print("\n[1/3] 测试 Unary (/samwaf.DemoService/Unary) ... ")
	if err := testGRPCUnary(h2Client, baseURL); err != nil {
		fmt.Printf("FAIL\n  原因: %v\n", err)
		allOK = false
	} else {
		fmt.Println("PASS")
	}

	// 用例 2：BidiStream 双向长流（核心：发首帧不发 EOF，等服务端回推 2 帧再续发第 2 帧）
	fmt.Print("\n[2/3] 测试 BidiStream 双向流 (/signalexchange.SignalExchange/ConnectStream) ... ")
	if err := testGRPCBidiStream(h2Client, baseURL); err != nil {
		fmt.Printf("FAIL\n  原因: %v\n", err)
		allOK = false
	} else {
		fmt.Println("PASS")
	}

	// 用例 3：HTTP/1.1 伪造 application/grpc 头夹带 SQLi（验证经 SamWaf 不会被绕过）
	fmt.Print("\n[3/3] 对照测试 HTTP/1.1 伪造 application/grpc + SQLi (/api/login) ... ")
	h1Client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			TLSNextProto:    make(map[string]func(string, *tls.Conn) http.RoundTripper),
		},
	}
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/login?id=1%27%20OR%201%3D1--", strings.NewReader("forged=1"))
	req.Header.Set("Content-Type", "application/grpc")
	resp, err := h1Client.Do(req)
	if err != nil {
		fmt.Printf("请求异常: %v\n", err)
	} else {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusForbidden {
			fmt.Printf("PASS (返回 403，WAF 正常拦截，未被伪造头绕过)\n")
		} else {
			fmt.Printf("INFO (返回状态码 %d；若直连 simpleServer 未过 SamWaf 属正常，若过 SamWaf 请确认已开启防御)\n", resp.StatusCode)
		}
	}

	fmt.Println("\n================================================")
	if allOK {
		fmt.Println("  总体结论: ✔ gRPC Unary + 双向长流 全部验证通过！")
	} else {
		fmt.Println("  总体结论: ✘ 存在失败项，请检查 SamWaf 站点/路径规则 gRPC 配置与后端日志。")
	}
	fmt.Println("================================================")
}

func testGRPCUnary(client *http.Client, baseURL string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var buf bytes.Buffer
	_ = writeGRPCFrame(&buf, []byte("ping-unary"))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/samwaf.DemoService/Unary", &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("Te", "trailers")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("http status=%d (want 200)", resp.StatusCode)
	}
	frame, err := readGRPCFrame(resp.Body)
	if err != nil {
		return fmt.Errorf("read frame: %w", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	grpcStatus := resp.Trailer.Get("Grpc-Status")
	if string(frame) != "unary-ok:ping-unary" {
		return fmt.Errorf("unexpected payload %q", string(frame))
	}
	if grpcStatus != "" && grpcStatus != "0" {
		return fmt.Errorf("grpc-status=%q", grpcStatus)
	}
	fmt.Printf("(收到=%q, Proto=%s, Grpc-Status=%q) ", string(frame), resp.Proto, grpcStatus)
	return nil
}

func testGRPCBidiStream(client *http.Client, baseURL string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	pr, pw := io.Pipe()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/signalexchange.SignalExchange/ConnectStream", pr)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("Te", "trailers")

	// 异步发第 1 帧后故意不 Close（不发 EOF），模拟 NetBird 双向流
	go func() {
		_ = writeGRPCFrame(pw, []byte("hello-netbird"))
	}()

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		_ = pw.Close()
		return fmt.Errorf("建流失败(可能被读体阻塞超时): %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = pw.Close()
		return fmt.Errorf("http status=%d (want 200)", resp.StatusCode)
	}

	br := bufio.NewReader(resp.Body)
	f1, err := readGRPCFrame(br)
	if err != nil {
		_ = pw.Close()
		return fmt.Errorf("读取服务端推送第1帧失败: %w", err)
	}
	f2, err := readGRPCFrame(br)
	if err != nil {
		_ = pw.Close()
		return fmt.Errorf("读取服务端推送第2帧失败: %w", err)
	}

	// 收到服务端 2 条推送后，客户端续发第 2 帧并关闭写端
	if err := writeGRPCFrame(pw, []byte("sync-ok")); err != nil {
		_ = pw.Close()
		return fmt.Errorf("发送第2帧失败: %w", err)
	}
	_ = pw.Close()

	f3, err := readGRPCFrame(br)
	if err != nil {
		return fmt.Errorf("读取服务端第3帧失败: %w", err)
	}
	_, _ = io.Copy(io.Discard, br)
	grpcStatus := resp.Trailer.Get("Grpc-Status")
	if string(f1) != "ack1:hello-netbird" || string(f2) != "server-push:hello-netbird" || string(f3) != "ack2:sync-ok" {
		return fmt.Errorf("帧内容不匹配: f1=%q f2=%q f3=%q", string(f1), string(f2), string(f3))
	}
	if grpcStatus != "0" {
		return fmt.Errorf("期望 Trailer Grpc-Status=0，实际=%q", grpcStatus)
	}
	fmt.Printf("(耗时=%dms, Proto=%s, 收到3帧 + Grpc-Status=0) ", time.Since(start).Milliseconds(), resp.Proto)
	return nil
}
