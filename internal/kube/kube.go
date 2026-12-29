// Package kube gives access to a Kubernetes API server with credentials that
// stay on this side.
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// Config says where the API server is and how to log in.
type Config struct {
	Server        *url.URL
	Dialer        *net.Dialer // optional
	tls           *tls.Config
	authorization func() (string, error) // header, may return ""

	once   sync.Once
	client *http.Client // see Do
}

type kubeconfig struct {
	CurrentContext string `yaml:"current-context"`
	Contexts       []struct {
		Name    string
		Context struct{ Cluster, User string }
	}
	Clusters []struct {
		Name    string
		Cluster struct {
			Server     string
			CA         string `yaml:"certificate-authority"`
			CAData     string `yaml:"certificate-authority-data"`
			Insecure   bool   `yaml:"insecure-skip-tls-verify"`
			ServerName string `yaml:"tls-server-name"`
		}
	}
	Users []struct {
		Name string
		User struct {
			Token, TokenFile, Username, Password string
			Cert                                 string `yaml:"client-certificate"`
			CertData                             string `yaml:"client-certificate-data"`
			Key                                  string `yaml:"client-key"`
			KeyData                              string `yaml:"client-key-data"`
			Exec                                 any
			AuthProvider                         any `yaml:"auth-provider"`
		}
	}
}

// Parse reads the current context of a kubeconfig. dir is where relative paths
// in it start; if empty, it must not refer to files.
func Parse(data []byte, dir string) (*Config, error) {
	var k kubeconfig
	if err := yaml.Unmarshal(data, &k); err != nil {
		return nil, errors.New("kubeconfig 格式无效，应为 YAML 格式")
	}
	name := k.CurrentContext
	if name == "" && len(k.Contexts) == 1 {
		name = k.Contexts[0].Name
	}
	var cluster, user string
	for _, c := range k.Contexts {
		if c.Name == name {
			cluster, user = c.Context.Cluster, c.Context.User
		}
	}
	if cluster == "" {
		return nil, errors.New("kubeconfig 中未设置有效的 current-context")
	}
	read := func(b64, file string) ([]byte, error) {
		if b64 != "" {
			return base64.StdEncoding.DecodeString(b64)
		}
		if file == "" {
			return nil, nil
		}
		if dir == "" {
			return nil, errors.New("kubeconfig 引用了本地文件，请先用 kubectl config view --minify --flatten --raw 导出")
		}
		if !filepath.IsAbs(file) {
			file = filepath.Join(dir, file)
		}
		return os.ReadFile(file)
	}

	out := &Config{tls: &tls.Config{MinVersion: tls.VersionTLS12}, authorization: func() (string, error) { return "", nil }}
	for _, c := range k.Clusters {
		if c.Name != cluster {
			continue
		}
		u, err := url.Parse(c.Cluster.Server)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return nil, errors.New("kubeconfig 中的 server 格式应为 https://主机:端口")
		}
		ca, err := read(c.Cluster.CAData, c.Cluster.CA)
		if err != nil {
			return nil, err
		}
		out.Server, out.tls.ServerName, out.tls.InsecureSkipVerify = u, c.Cluster.ServerName, c.Cluster.Insecure
		if err := out.trust(ca); err != nil {
			return nil, err
		}
	}
	if out.Server == nil {
		return nil, fmt.Errorf("kubeconfig 中不存在集群 %q", cluster)
	}
	for _, u := range k.Users {
		if u.Name != user {
			continue
		}
		cert, err := read(u.User.CertData, u.User.Cert)
		if err != nil {
			return nil, err
		}
		key, err := read(u.User.KeyData, u.User.Key)
		if err != nil {
			return nil, err
		}
		if len(cert) > 0 {
			pair, err := tls.X509KeyPair(cert, key)
			if err != nil {
				return nil, fmt.Errorf("kubeconfig 中的客户端证书无效：%w", err)
			}
			out.tls.Certificates = []tls.Certificate{pair}
		}
		switch {
		case u.User.Token != "":
			out.authorization = func() (string, error) { return "Bearer " + u.User.Token, nil }
		case u.User.TokenFile != "":
			if dir == "" {
				return nil, errors.New("kubeconfig 引用了本地文件，请直接填写 token")
			}
			out.authorization = tokenFile(u.User.TokenFile)
		case u.User.Username != "":
			basic := base64.StdEncoding.EncodeToString([]byte(u.User.Username + ":" + u.User.Password))
			out.authorization = func() (string, error) { return "Basic " + basic, nil }
		case len(cert) == 0 && (u.User.Exec != nil || u.User.AuthProvider != nil):
			return nil, errors.New("不支持依赖外部命令认证的 kubeconfig（如 EKS、GKE），请改用 ServiceAccount 的 token")
		}
	}
	return out, nil
}

func (c *Config) trust(ca []byte) error {
	if len(ca) == 0 {
		return nil
	}
	c.tls.RootCAs = x509.NewCertPool()
	if !c.tls.RootCAs.AppendCertsFromPEM(ca) {
		return errors.New("集群的 CA 证书格式无效")
	}
	return nil
}

func tokenFile(file string) func() (string, error) {
	return func() (string, error) { // Kubernetes renews it regularly
		b, err := os.ReadFile(file)
		return "Bearer " + strings.TrimSpace(string(b)), err
	}
}

const serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount/"

// InCluster uses the service account of the pod we run in.
func InCluster() (*Config, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" {
		return nil, errors.New("当前程序未运行于 Kubernetes 中，须提供 kubeconfig")
	}
	ca, err := os.ReadFile(serviceAccount + "ca.crt")
	if err != nil {
		return nil, err
	}
	c := &Config{
		Server:        &url.URL{Scheme: "https", Host: net.JoinHostPort(host, port)},
		tls:           &tls.Config{MinVersion: tls.VersionTLS12},
		authorization: tokenFile(serviceAccount + "token"),
	}
	return c, c.trust(ca)
}

// Namespace is that of the pod we run in.
func Namespace() (string, error) {
	b, err := os.ReadFile(serviceAccount + "namespace")
	return strings.TrimSpace(string(b)), err
}

// Do sends a single request of our own to the API server.
func (c *Config) Do(ctx context.Context, method, path, contentType string, body []byte) (status int, answer []byte, err error) {
	c.once.Do(func() { c.client = &http.Client{Transport: c.transport()} })
	req, err := http.NewRequestWithContext(ctx, method, c.Server.JoinPath(path).String(), bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	a, err := c.authorization()
	if err != nil {
		return 0, nil, err
	}
	if a != "" {
		req.Header.Set("Authorization", a)
	}
	res, err := c.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	answer, err = io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return res.StatusCode, answer, err
}

func (c *Config) transport() *http.Transport {
	d := net.Dialer{}
	if c.Dialer != nil {
		d = *c.Dialer
	}
	d.Timeout = 10 * time.Second
	return &http.Transport{
		DialContext:         d.DialContext,
		TLSClientConfig:     c.tls,
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     60 * time.Second,
		DisableCompression:  true,
	}
}

// Load picks the source: inline content, a file, or the pod's own account.
func Load(inline, file string) (*Config, error) {
	switch {
	case inline != "":
		return Parse([]byte(inline), "")
	case file != "":
		b, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		return Parse(b, filepath.Dir(file))
	}
	return InCluster()
}

// Handler forwards requests to the API server, logged in. Whatever login the
// request brings along is dropped.
func (c *Config) Handler() http.Handler {
	return &httputil.ReverseProxy{
		Transport: c.transport(),
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(c.Server)
			for h := range r.Out.Header {
				if strings.HasPrefix(h, "Impersonate-") {
					delete(r.Out.Header, h)
				}
			}
			for _, h := range []string{"Authorization", "Cookie", "Origin", "Referer"} {
				r.Out.Header.Del(h)
			}
			if a, err := c.authorization(); err == nil && a != "" {
				r.Out.Header.Set("Authorization", a)
			}
		},
		FlushInterval: -1, // logs should show up at once
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			http.Error(w, "无法连接 Kubernetes："+err.Error(), http.StatusBadGateway)
		},
	}
}

// Version asks the API server for its version, which also shows whether it
// accepts the login. It is empty if the server keeps it to itself.
func Version(ctx context.Context, rt http.RoundTripper, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	res, err := rt.RoundTrip(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return "", errors.New("Kubernetes 认证失败：凭证无效或已过期")
	case http.StatusForbidden:
		return "", nil
	default:
		return "", errors.New(strings.TrimSpace(string(b)))
	}
	var v struct{ GitVersion string }
	_ = json.Unmarshal(b, &v)
	return v.GitVersion, nil
}

// Serve answers HTTP requests on conn until it is closed.
func Serve(conn net.Conn, h http.Handler) {
	_ = (&http.Server{Handler: h, ReadHeaderTimeout: time.Minute}).Serve(&single{conn: conn})
}

// single is a listener with one connection.
type single struct{ conn net.Conn }

func (l *single) Accept() (net.Conn, error) {
	c := l.conn
	if c == nil {
		return nil, net.ErrClosed // connections that were accepted live on
	}
	l.conn = nil
	return c, nil
}
func (l *single) Close() error   { return nil }
func (l *single) Addr() net.Addr { return &net.TCPAddr{} }
