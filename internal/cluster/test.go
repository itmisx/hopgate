package cluster

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"

	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/database"
	"github.com/itmisx/hopgate/internal/kube"
	"github.com/itmisx/hopgate/internal/terminal"
)

// TestService tries to use a service that need not have been added yet. It
// returns what was found, for the user.
func (c *Cluster) TestService(ctx context.Context, s config.Service) (string, error) {
	if err := s.Validate(); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	svc := c.newService(s)
	defer svc.cancel()
	found, err := c.testService(ctx, svc)
	if err != nil {
		if ctx.Err() != nil {
			err = context.DeadlineExceeded // whatever it broke
		}
		return "", explain(err)
	}
	return found, nil
}

func (c *Cluster) testService(ctx context.Context, svc *service) (string, error) {
	switch {
	case svc.Type == config.TypeShell:
		return "", errors.New("本机终端无需测试")
	case svc.IsDatabase():
		conn, err := database.Open(ctx, svc.Service, 0)
		if err != nil {
			return "", err
		}
		conn.Close()
		return "登录成功", nil
	case svc.Type == config.TypeSSH && svc.Username != "":
		keys, err := c.hostKeys()
		if err != nil {
			return "", err
		}
		fingerprint, err := terminal.TestSSH(ctx, svc.Service, keys)
		if err != nil {
			return "", err
		}
		return "登录成功，主机指纹 " + fingerprint, nil
	}

	conn, err := c.dialService(ctx, c.log.With("test", true), svc, 0)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	if svc.Type == config.TypeSSH {
		// Servers may send other lines first.
		lines := bufio.NewScanner(io.LimitReader(conn, 8<<10))
		for lines.Scan() {
			if strings.HasPrefix(lines.Text(), "SSH-") {
				return "连接成功，凭据由用户在连接时输入", nil
			}
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("端口可达，但目标不是 SSH 服务")
	}

	rt := &http.Transport{
		DialContext:       func(context.Context, string, string) (net.Conn, error) { return conn, nil },
		DisableKeepAlives: true,
	}
	if svc.Type == config.TypeK8s {
		version, err := kube.Version(ctx, rt, "http://kubernetes/version")
		if err != nil {
			return "", err
		}
		return strings.TrimSpace("连接成功 " + version), nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+svc.Addr()+"/", nil)
	if err != nil {
		return "", err
	}
	if svc.HostHeader != "" {
		req.Host = svc.HostHeader
	}
	res, err := rt.RoundTrip(req) // unlike a client, it doesn't follow redirects
	if err != nil {
		return "", fmt.Errorf("端口可达，但未收到有效的 HTTP 响应，请检查协议（http/https）是否正确：%w", err)
	}
	res.Body.Close()
	switch res.StatusCode {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusMisdirectedRequest:
		// The usual answers to a Host that the server doesn't know.
		return fmt.Sprintf("连接成功（HTTP %d）。如网页无法正常打开，请检查高级设置中的 Host 请求头", res.StatusCode), nil
	}
	return fmt.Sprintf("连接成功（HTTP %d）", res.StatusCode), nil
}

// explain says in the user's words what the usual mistakes lead to.
func explain(err error) error {
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var plain tls.RecordHeaderError
	switch {
	case errors.Is(err, config.ErrLocal):
		return config.ErrLocal
	case errors.As(err, &dns):
		return fmt.Errorf("无法解析主机 %s，请检查地址", dns.Name)
	case errors.Is(err, syscall.ECONNREFUSED):
		return errors.New("连接被拒绝，请检查端口以及服务是否已启动")
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return errors.New("目标地址不可达，请检查网络")
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("连接超时，请检查地址、端口和防火墙")
	case errors.As(err, &cert):
		return fmt.Errorf("证书校验失败，如使用自签名证书，请勾选“跳过证书校验”：%w", cert.Err)
	case errors.As(err, &plain):
		return errors.New("目标未使用 TLS，请将地址改为 http://")
	case strings.Contains(err.Error(), "unable to authenticate"):
		return errors.New("SSH 认证失败：用户名、密码或私钥不正确")
	}
	return err
}
