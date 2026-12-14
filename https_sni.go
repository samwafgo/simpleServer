package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// dynamicSNICertCache 按 SNI 动态签发并缓存内存自签名证书，模拟 IIS / Nginx 多虚拟主机多证书源站。
type dynamicSNICertCache struct {
	mu    sync.RWMutex
	certs map[string]*tls.Certificate
}

func newDynamicSNICertCache() *dynamicSNICertCache {
	return &dynamicSNICertCache{
		certs: make(map[string]*tls.Certificate),
	}
}

func (c *dynamicSNICertCache) getOrIssue(serverName string) (*tls.Certificate, error) {
	key := strings.ToLower(strings.TrimSpace(serverName))
	if key == "" {
		key = "default.localhost"
	}

	c.mu.RLock()
	if cert, ok := c.certs[key]; ok {
		c.mu.RUnlock()
		return cert, nil
	}
	c.mu.RUnlock()

	c.mu.Lock()
	defer c.mu.Unlock()
	if cert, ok := c.certs[key]; ok {
		return cert, nil
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	tmpl := x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   key,
			Organization: []string{"SimpleServer SNI Test Origin"},
		},
		NotBefore:   time.Now().Add(-time.Hour),
		NotAfter:    time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:    x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	if net.ParseIP(key) == nil {
		tmpl.DNSNames = []string{key}
	}

	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, err
	}
	leaf, _ := x509.ParseCertificate(der)
	cert := &tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
		Leaf:        leaf,
	}
	c.certs[key] = cert
	return cert, nil
}

// registerSNIEchoRoute 注册 /sni_echo 回显路由，供 SamWaf 回源 SNI 实测验收。
func registerSNIEchoRoute(r *gin.Engine, requireSNI bool) {
	r.Any("/sni_echo", func(c *gin.Context) {
		tlsSNI := ""
		certCN := ""
		isTLS := c.Request.TLS != nil
		if isTLS {
			tlsSNI = c.Request.TLS.ServerName
			if tlsSNI != "" {
				certCN = strings.ToLower(strings.TrimSpace(tlsSNI))
			} else {
				certCN = "default.localhost"
			}
		}
		fmt.Printf("[/sni_echo] TLS=%v | TLS_SNI=%q | CertCN=%q | HTTP_Host=%q | X-Forwarded-Proto=%q\n",
			isTLS, tlsSNI, certCN, c.Request.Host, c.GetHeader("X-Forwarded-Proto"))
		c.JSON(http.StatusOK, gin.H{
			"tls":               isTLS,
			"tls_sni":           tlsSNI,
			"cert_cn":           certCN,
			"http_host":         c.Request.Host,
			"remote_addr":       c.Request.RemoteAddr,
			"x_forwarded_proto": c.GetHeader("X-Forwarded-Proto"),
			"require_sni_mode":  requireSNI,
			"message":           "SimpleServer SNI 回源检测正常",
		})
	})
}

// serveHTTPSWithSNI 启动支持动态 SNI 证书与可选 Require SNI（模拟 Windows IIS）的 HTTPS 服务。
func serveHTTPSWithSNI(addr string, handler http.Handler, requireSNI bool) error {
	cache := newDynamicSNICertCache()
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			sni := strings.TrimSpace(hello.ServerName)
			if requireSNI && sni == "" {
				fmt.Printf("[HTTPS-SNI] ❌ 拒绝 TLS 握手（模拟 IIS Require SNI）：来源=%s 未携带 SNI\n", hello.Conn.RemoteAddr())
				return nil, fmt.Errorf("tls: unrecognized name (SNI required by origin)")
			}
			cert, err := cache.getOrIssue(sni)
			if err != nil {
				return nil, err
			}
			certName := "default.localhost"
			if cert.Leaf != nil {
				certName = cert.Leaf.Subject.CommonName
			}
			fmt.Printf("[HTTPS-SNI] ✅ TLS 握手成功：来源=%s | 收到 SNI=%q | 选用证书 CN=%q\n",
				hello.Conn.RemoteAddr(), sni, certName)
			return cert, nil
		},
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	tlsLn := tls.NewListener(ln, tlsCfg)
	srv := &http.Server{
		Addr:    addr,
		Handler: handler,
	}
	return srv.Serve(tlsLn)
}
